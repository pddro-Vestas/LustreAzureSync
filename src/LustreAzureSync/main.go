package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"

	"log/slog"

	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azdatalake/directory"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azdatalake/file"

	"github.com/edwardsp/LustreAzureSync/src/go-lustre/llapi"
)

var mountRoot string
var rootFid string
var archiveId uint

var containerName string
var ctx context.Context
var cred *azidentity.DefaultAzureCredential
var client *azblob.Client
var serviceUrl string
var usingHns bool
var autoRemove bool
var maxConcurrency int
var maxRetries int

var version = "dev"

type lfsent struct {
	name   string
	parent string
}

var dirLookup = make(map[string]lfsent)
var symlinkLookup = make(map[string]lfsent)

const maxPathDepth = 4096

func getPath(name string, fid string) (string, error) {
	path := name

	e, ok := dirLookup[fid]
	if !ok {
		msg := fmt.Sprintf("failed to find fid %s [ name='%s' ]", fid, name)
		return "", errors.New(msg)
	}
	// the depth limit guards against a parent cycle in dirLookup, which would otherwise loop forever
	for depth, f := 0, fid; f != rootFid; f = e.parent {
		if depth++; depth > maxPathDepth {
			msg := fmt.Sprintf("path too deep or cyclic for fid %s [ name='%s' ]", fid, name)
			return "", errors.New(msg)
		}
		e, ok = dirLookup[f]
		if !ok {
			msg := fmt.Sprintf("failed to find fid %s [ name='%s', path='%s' ]", fid, name, path)
			return "", errors.New(msg)
		}
		path = e.name + "/" + path
	}

	return path, nil
}

// blobURL returns the URL of a blob or ADLS path with each path segment escaped, so names
// containing %, ?, # or spaces address the intended object instead of being parsed as URL syntax.
func blobURL(name string) string {
	segments := strings.Split(name, "/")
	for i, s := range segments {
		segments[i] = url.PathEscape(s)
	}
	return fmt.Sprintf("%s/%s/%s", serviceUrl, containerName, strings.Join(segments, "/"))
}

func isNotFound(err error) bool {
	var respErr *azcore.ResponseError
	return errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound
}

func isSourcePathNotFound(err error) bool {
	var respErr *azcore.ResponseError
	return errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound && respErr.ErrorCode == "SourcePathNotFound"
}

func isDirectoryNotEmpty(err error) bool {
	var respErr *azcore.ResponseError
	return errors.As(err, &respErr) && respErr.ErrorCode == "DirectoryIsNotEmpty"
}

func get_meta(fname string) (_ map[string]*string, err error) {
	meta := make(map[string]*string)
	fileName := path.Join(mountRoot, fname)
	fileInfo, err := os.Lstat(fileName)
	if err != nil {
		return nil, err
	}

	isDir := fileInfo.IsDir()
	isSymlink := fileInfo.Mode()&os.ModeSymlink != 0

	if isDir {
		meta["hdi_isfolder"] = to.Ptr("true")
	}

	meta["modtime"] = to.Ptr(fileInfo.ModTime().Format("2006-01-02 15:04:05 -0700"))
	meta["owner"] = to.Ptr(fmt.Sprintf("%d", fileInfo.Sys().(*syscall.Stat_t).Uid))
	meta["group"] = to.Ptr(fmt.Sprintf("%d", fileInfo.Sys().(*syscall.Stat_t).Gid))

	// only add permissions if not a symlink
	if !isSymlink {
		permissions := uint32(fileInfo.Mode().Perm())
		if fileInfo.Mode()&os.ModeSticky != 0 {
			permissions |= syscall.S_ISVTX
		}
		meta["permissions"] = to.Ptr(fmt.Sprintf("%04o", permissions))
	}

	// add symlink target
	if isSymlink {
		link_target, err := os.Readlink(fileName)
		if err != nil {
			fmt.Printf("error: failed to read the symlink target for %s", fname)
		}
		meta["symlink"] = to.Ptr(link_target)
		meta["ftype"] = to.Ptr("LNK")
	}

	return meta, nil
}

// Retry function with backoff. A 404 is never retried because it will not change.
func retry(fn func() error) error {
	for i := 0; i < maxRetries; i++ {
		err := fn()
		if err == nil {
			return nil
		}
		if i == maxRetries-1 || isNotFound(err) || isDirectoryNotEmpty(err) {
			return err
		}
		backoff := time.Duration(i+1) * time.Second
		slog.Debug("Retrying after error", "error", err, "backoff", backoff)
		time.Sleep(backoff)
	}
	return nil
}

// Function to delete a blob
func delete_blob(path string) {
	if _, err := os.Stat(mountRoot + "/" + path); os.IsNotExist(err) {
		err := retry(func() error {
			_, err := client.DeleteBlob(ctx, containerName, path, nil)
			return err
		})
		if err != nil {
			if isNotFound(err) {
				slog.Debug("Object already absent from storage", "path", path)
			} else if isDirectoryNotEmpty(err) {
				// File blobs are removed later by Robinhood (lhsm_remove) unless -autoremove is used,
				// so retry the directory once they are gone.
				slog.Debug("Directory is not empty in storage, retrying later", "path", path)
				defer_dir_delete(path)
			} else {
				slog.Warn("Failed to delete object", "path", path, "error", err)
			}
		}
	}
}

type pendingDir struct {
	since   time.Time
	lastTry time.Time
}

var (
	pendingDirsMu   sync.Mutex
	pendingDirs     = make(map[string]pendingDir)
	pendingDirsFull bool
)

const (
	pendingDirRetryInterval = time.Minute
	pendingDirMaxAge        = 24 * time.Hour
	// Bounds memory and storage/MDT load when a huge tree is deleted. Directories beyond
	// the limit are not retried and may remain as empty directories in storage.
	pendingDirMaxEntries = 100000
	pendingDirBatchSize  = 500
)

func defer_dir_delete(path string) {
	pendingDirsMu.Lock()
	defer pendingDirsMu.Unlock()
	if _, ok := pendingDirs[path]; ok {
		return
	}
	if len(pendingDirs) >= pendingDirMaxEntries {
		if !pendingDirsFull {
			pendingDirsFull = true
			slog.Warn("Too many directory deletes waiting for storage, not retrying further ones", "limit", pendingDirMaxEntries)
		}
		return
	}
	pendingDirs[path] = pendingDir{since: time.Now()}
}

func finish_pending_dir(path string) {
	pendingDirsMu.Lock()
	defer pendingDirsMu.Unlock()
	delete(pendingDirs, path)
	if len(pendingDirs) == 0 {
		// a Go map never gives back the buckets of deleted entries, so start afresh
		pendingDirs = make(map[string]pendingDir)
	}
	if len(pendingDirs) < pendingDirMaxEntries {
		pendingDirsFull = false
	}
}

// next_pending_dirs returns up to pendingDirBatchSize directories that were tried least
// recently, deepest first, so children are tried before their parents.
func next_pending_dirs() []string {
	pendingDirsMu.Lock()
	defer pendingDirsMu.Unlock()
	paths := make([]string, 0, len(pendingDirs))
	for p := range pendingDirs {
		paths = append(paths, p)
	}
	sort.Slice(paths, func(i, j int) bool {
		a, b := pendingDirs[paths[i]], pendingDirs[paths[j]]
		if !a.lastTry.Equal(b.lastTry) {
			return a.lastTry.Before(b.lastTry)
		}
		return len(paths[i]) > len(paths[j])
	})
	if len(paths) > pendingDirBatchSize {
		paths = paths[:pendingDirBatchSize]
	}
	now := time.Now()
	for _, p := range paths {
		e := pendingDirs[p]
		e.lastTry = now
		pendingDirs[p] = e
	}
	return paths
}

// retry_pending_dirs retries directory deletes that failed because blobs were still below them.
func retry_pending_dirs() {
	for _, p := range next_pending_dirs() {
		pendingDirsMu.Lock()
		since := pendingDirs[p].since
		pendingDirsMu.Unlock()

		if _, err := os.Lstat(mountRoot + "/" + p); err == nil {
			// created again on Lustre, so it must stay
			finish_pending_dir(p)
			continue
		}
		_, err := client.DeleteBlob(ctx, containerName, p, nil)
		switch {
		case err == nil:
			slog.Info("Deleted directory that was not empty earlier", "path", p)
			finish_pending_dir(p)
		case isNotFound(err):
			finish_pending_dir(p)
		case time.Since(since) > pendingDirMaxAge:
			slog.Warn("Giving up deleting directory", "path", p, "error", err)
			finish_pending_dir(p)
		}
	}
}

func pending_dir_loop() {
	ticker := time.NewTicker(pendingDirRetryInterval)
	defer ticker.Stop()
	for range ticker.C {
		retry_pending_dirs()
	}
}
func create_symlink(name string) {
	meta, err := get_meta(name)
	if err != nil {
		slog.Warn("Failed to get metadata for slink", "name", name)
	} else {
		// only create in blob storage if it is a symlink on the filesystem
		if _, ok := meta["symlink"]; ok {
			err := retry(func() error {
				_, err := client.UploadBuffer(ctx, containerName, name, []byte(*meta["symlink"]), &azblob.UploadBufferOptions{
					Metadata: meta,
				})
				return err
			})
			if err != nil {
				slog.Warn("Failed to create symlink", "name", name, "error", err)
			}
		} else {
			slog.Warn("Not a symlink on the filesystem anymore, not creating", "name", name)
		}
	}
}

func set_metadata(name string) {
	meta, err := get_meta(name)
	if err != nil {
		slog.Warn("Failed to get metadata for file", "name", name, "error", err)
		return
	} else {
		_, isDir := meta["hdi_isfolder"]
		if usingHns == true {
			// delete hdi_isfolder from meta if it exists
			delete(meta, "hdi_isfolder")
		}

		blobUrl := blobURL(name)
		blobClient, err := blob.NewClient(blobUrl, cred, nil)
		if err != nil {
			slog.Warn("Failed to get blobClient", "name", name, "error", err)
			return
		}
		_, err = blobClient.SetMetadata(ctx, meta, nil)
		if isNotFound(err) {
			if isDir {
				// the directory was never created in storage, e.g. it existed before the sync started
				slog.Debug("Directory not in storage yet, creating it", "name", name)
				create_dir(name)
			} else {
				// archived blobs are created by the copytool, so there is nothing to update yet
				slog.Debug("Blob not in storage yet, not updating metadata", "name", name)
			}
		} else if err != nil {
			slog.Warn("Failed to set metadata", "name", name, "error", err)
		}
	}
}

func slink(rec *llapi.ChangelogRecord) {
	tname, err := getPath(rec.Name(), rec.ParentFid().String())
	if err != nil {
		slog.Warn("slink: Failed to get path", "name", rec.Name(), "error", err)
		return
	}
	symlinkLookup[rec.TargetFid().String()] = lfsent{rec.Name(), rec.ParentFid().String()}

	slog.Info("slink", "idx", rec.Index(), "type", rec.Type(), "targetfid", rec.TargetFid(), "tname", tname, "rec.SourceName()", rec.SourceName(), "rec.Name()", rec.Name(), "rec.JobID", rec.JobID())
	create_symlink(tname)
}

// only handle symlinks here
func unlnk(rec *llapi.ChangelogRecord) {
	// if the target is in symlinkLookup we need to delete it
	if _, ok := symlinkLookup[rec.TargetFid().String()]; ok {
		tname, err := getPath(rec.Name(), rec.ParentFid().String())
		if err != nil {
			slog.Warn("unlnk: Failed to get path", "name", rec.Name(), "error", err)
			return
		}

		if tname == "" {
			slog.Warn("Cannot unlink", "name", rec.Name())
			return
		}

		delete(symlinkLookup, rec.TargetFid().String())

		slog.Info("unlnk symlink", "targetfid", rec.TargetFid(), "tname", tname)
		delete_blob(tname)
	} else {
		if autoRemove == true {
			tname, err := getPath(rec.Name(), rec.ParentFid().String())
			if err != nil {
				slog.Warn("unlnk: Failed to get path", "name", rec.Name(), "error", err)
				return
			}

			if tname == "" {
				slog.Warn("Cannot unlink", "name", rec.Name())
				return
			}

			slog.Info("unlnk file", "targetfid", rec.TargetFid(), "tname", tname)
			delete_blob(tname)
		}
	}
}

func create_dir(name string) {
	meta, err := get_meta(name)
	if errors.Is(err, fs.ErrNotExist) {
		// typically a temporary directory that was renamed before this record was processed
		slog.Debug("Directory no longer exists, not creating", "name", name)
	} else if err != nil {
		slog.Warn("Failed to get metadata for directory", "name", name, "error", err)
	} else {
		// only create in blob storage if it is a directory on the filesystem
		if _, ok := meta["hdi_isfolder"]; !ok {
			slog.Warn("Not a directory on the filesystem anymore, not creating", "name", name)
		} else {
			err := retry(func() error {
				_, err := client.UploadBuffer(ctx, containerName, name, nil, &azblob.UploadBufferOptions{
					Metadata: meta,
				})
				return err
			})
			if err != nil {
				slog.Warn("Failed to create directory", "name", name, "error", err)
			}
		}
	}
}

func mkdir(rec *llapi.ChangelogRecord) {
	//var recno int64 = 0
	//var linkno int = 0
	//tname, _ := llapi.Fid2Path(mdtname, rec.TargetFid(), &recno, &linkno)
	tname, err := getPath(rec.Name(), rec.ParentFid().String())
	if err != nil {
		slog.Warn("mkdir: Failed to get path", "name", rec.Name(), "error", err)
		return
	}

	if tname == "" {
		slog.Warn("Cannot mkdir", "name", rec.Name())
		return
	}

	dirLookup[rec.TargetFid().String()] = lfsent{rec.Name(), rec.ParentFid().String()}

	slog.Info("mkdir", "idx", rec.Index(), "type", rec.Type(), "targetfid", rec.TargetFid(), "tname", tname, "rec.SourceName()", rec.SourceName(), "rec.Name()", rec.Name(), "rec.JobID", rec.JobID())
	create_dir(tname)
}

func rmdir(rec *llapi.ChangelogRecord) {
	// forget the directory even if its path cannot be resolved, otherwise the entry leaks
	delete(dirLookup, rec.TargetFid().String())

	tname, err := getPath(rec.Name(), rec.ParentFid().String())
	if err != nil {
		slog.Warn("rmdir: Failed to get target path", "name", rec.Name(), "error", err)
		return
	}

	if tname == "" {
		slog.Warn("Cannot rmdir", "name", rec.Name())
		return
	}

	slog.Info("rmdir", "idx", rec.Index(), "type", rec.Type(), "targetfid", rec.TargetFid(), "tname", tname, "rec.SourceName()", rec.SourceName(), "rec.Name()", rec.Name(), "rec.JobID", rec.JobID())
	delete_blob(tname)
}

func update_dirLookup(rec *llapi.ChangelogRecord) {
	if _, ok := dirLookup[rec.SourceFid().String()]; ok {
		sfid := rec.SourceFid()
		ent := dirLookup[sfid.String()]
		ent.name = rec.Name()
		ent.parent = rec.ParentFid().String()
		dirLookup[sfid.String()] = ent

		//fmt.Printf("sfid=%s name=%s parent=%s\n", sfid, dirLookup[sfid.String()], dirLookup[dirLookup[sfid.String()].parent])
	}
}

func update_symlinkLookup(rec *llapi.ChangelogRecord) {
	// if sfid is in symlinkLookup change the name (i.e. it is symlink)
	if _, ok := symlinkLookup[rec.SourceFid().String()]; ok {
		sfid := rec.SourceFid()
		ent := symlinkLookup[sfid.String()]
		ent.name = rec.Name()
		ent.parent = rec.ParentFid().String()
		symlinkLookup[sfid.String()] = ent
		//fmt.Printf("sfid=%s name=%s parent=%s\n", sfid, dirLookup[sfid.String()], dirLookup[dirLookup[sfid.String()].parent])
	}
}

func renme_adls(rec *llapi.ChangelogRecord) error {
	tname, err := getPath(rec.Name(), rec.ParentFid().String())
	if err != nil {
		return err
	}
	sname, err := getPath(rec.SourceName(), rec.SourceParentFid().String())
	if err != nil {
		return err
	}
	if tname == sname {
		return errors.New("Source and target have the same name")
	}

	_, isDir := dirLookup[rec.SourceFid().String()]
	path := blobURL(sname)
	if isDir {
		client, err := directory.NewClient(path, cred, nil)
		if err != nil {
			return errors.New("Unable to create directory client")
		}
		_, err = client.Rename(ctx, tname, nil)
		if isNotFound(err) {
			// The source was never created in storage, e.g. a temporary directory that was
			// renamed before its mkdir was processed. Make sure the target exists instead.
			slog.Debug("Rename source not in storage, creating target", "source", sname, "target", tname)
			create_dir(tname)
			update_dirLookup(rec)
			update_symlinkLookup(rec)
			return nil
		}
		if err != nil {
			return fmt.Errorf("unable to rename directory: %w", err)
		}

	} else {
		client, err := file.NewClient(path, cred, nil)
		if err != nil {
			return errors.New("Unable to create file client")
		}
		_, err = client.Rename(ctx, tname, nil)
		if isSourcePathNotFound(err) {
			// The file was never archived (or synced), so storage has nothing to rename;
			// it will be archived under its new name.
			slog.Debug("Rename source not in storage", "source", sname, "target", tname)
		} else if err != nil {
			return fmt.Errorf("unable to rename file: %w", err)
		}
	}

	update_dirLookup(rec)
	update_symlinkLookup(rec)

	return nil
}

func move_blob(sourcePath string, targetPath string, checkSourceExists bool) {
	targetBlobUrl := blobURL(targetPath)
	targetBlobClient, err := blob.NewClient(targetBlobUrl, cred, nil)
	if err != nil {
		slog.Warn("Failed to get targetBlobClient", "targetBlobUrl", targetBlobUrl, "error", err)
		return
	}

	sourceBlobUrl := blobURL(sourcePath)
	sourceBlobClient, err := blob.NewClient(sourceBlobUrl, cred, nil)
	if err != nil {
		slog.Warn("Failed to get sourceBlobClient", "sourceBlobUrl", sourceBlobUrl, "error", err)
		return
	}

	if checkSourceExists {
		_, err := sourceBlobClient.GetProperties(ctx, &blob.GetPropertiesOptions{})
		if err != nil {
			slog.Debug("Source blob does not exist", "sourceBlobUrl", sourceBlobUrl, "error", err)
			return
		}

	}

	// copy in blob (async)
	retry(func() error {
		_, err = targetBlobClient.StartCopyFromURL(ctx, sourceBlobClient.URL(), nil)
		return err
	})
	if err != nil {
		slog.Warn("Failed to copy blob", "sourceBlobUrl", sourceBlobUrl, "targetBlobUrl", targetBlobUrl, "error", err)
		return
	}
	// wait for copy to complete
	for {
		props, err := targetBlobClient.GetProperties(ctx, &blob.GetPropertiesOptions{})
		if err != nil {
			slog.Warn("Failed to get blob properties", "targetBlobUrl", targetBlobUrl, "error", err)
			return
		}
		if props.CopyStatus == nil {
			slog.Warn("CopyStatus is nil on the blob properties, retrying after 1 second", "targetBlobUrl", targetBlobUrl)
			time.Sleep(time.Second)
			continue
		}
		if *props.CopyStatus == blob.CopyStatusTypePending {
			time.Sleep(time.Second)
			continue
		}
		if *props.CopyStatus == blob.CopyStatusTypeSuccess {
			break
		}
		if *props.CopyStatus == blob.CopyStatusTypeFailed {
			slog.Warn("Copy failed", "targetBlobUrl", targetBlobUrl)
			return
		}
		if *props.CopyStatus == blob.CopyStatusTypeAborted {
			slog.Warn("Copy aborted", "targetBlobUrl", targetBlobUrl)
			return
		}
	}

	delete_blob(sourcePath)
}

func renme_copyblob(rec *llapi.ChangelogRecord) {
	tname, err := getPath(rec.Name(), rec.ParentFid().String())
	if err != nil {
		slog.Warn("renme_copyblob: Failed to get target path", "name", rec.Name(), "source", rec.SourceName(), "error", err)
		return
	}
	sname, err := getPath(rec.SourceName(), rec.SourceParentFid().String())
	if err != nil {
		slog.Warn("renme_copyblob: Failed to get source path", "name", rec.Name(), "source", rec.SourceName(), "error", err)
		return
	}
	slog.Info("Renaming", "idx", rec.Index(), "source", sname, "target", tname)
	if tname == sname {
		slog.Warn("Source and target have the same name", "source", sname, "target", tname)
		return
	}

	_, isDir := dirLookup[rec.SourceFid().String()]

	if !isDir {
		move_blob(sname, tname, true)
	} else {
		semaphore := make(chan struct{}, maxConcurrency)
		var wg sync.WaitGroup

		slog.Info("Moving archived files in BLOB storage")
		// move the directory marker if it exists, then make sure the target marker exists
		// (the source marker is missing for directories that were never synced, such as
		// temporary directories that were renamed before their mkdir was processed)
		move_blob(sname, tname, true)
		create_dir(tname)
		dirprefix := sname + "/"
		counter := 0
		pager := client.NewListBlobsFlatPager(containerName, &azblob.ListBlobsFlatOptions{
			Include: container.ListBlobsInclude{Deleted: false, Metadata: true, Versions: false},
			Prefix:  &dirprefix,
		})
		for pager.More() {
			resp, err := pager.NextPage(ctx)
			if err != nil {
				slog.Warn("Error getting next page", "error", err)
				break
			}
			for _, blobItem := range resp.Segment.BlobItems {
				counter++
				if counter%10000 == 0 {
					slog.Info("Moving archived files in BLOB storage", "count", counter)
				}

				sourcePath := *blobItem.Name
				targetPath := strings.Replace(sourcePath, sname, tname, 1)
				slog.Info("Moving archived file in BLOB storage", "sourcePath", sourcePath, "targetPath", targetPath)

				wg.Add(1)
				semaphore <- struct{}{}

				go func() {
					defer wg.Done()
					defer func() { <-semaphore }()
					move_blob(sourcePath, targetPath, false)
				}() // go func
			}
		}
		slog.Info("Moved all archived files from BLOB storage", "count", counter)
		wg.Wait()
		close(semaphore)
	}

	slog.Info("Move complete")

	update_dirLookup(rec)
	update_symlinkLookup(rec)

}

// we only need to update the layout for a directory
func update_layout(rec *llapi.ChangelogRecord) {
	tfid := rec.TargetFid()

	recno := int64(0)
	linkno := 0
	target_name, err := llapi.Fid2Path(mountRoot, tfid, &recno, &linkno)
	if err != nil {
		slog.Warn("update_layout: Failed to get path", "name", rec.Name(), "error", err)
		return
	}

	if target_name == "" {
		slog.Info("Cannot update Lustre mount metadata")
		return
	}

	if _, ok := dirLookup[tfid.String()]; ok {
		set_metadata(target_name)
	}
}

func update_metadata(rec *llapi.ChangelogRecord) {
	tfid := rec.TargetFid()

	recno := int64(0)
	linkno := 0
	target_name, err := llapi.Fid2Path(mountRoot, tfid, &recno, &linkno)
	if err != nil {
		if rec.Name() == "" {
			// this can happen when the file is deleted before we get to it
			return
		}
		slog.Warn("update_metadata: Failed to get path", "name", rec.Name(), "error", err)
		return
	}

	if target_name == "" {
		slog.Info("Cannot update Lustre mount metadata")
		return
	}

	// if it is a directory, just update, don't try and get hsm status
	if _, ok := dirLookup[tfid.String()]; ok {
		set_metadata(target_name)
		return
	}

	// if it is a symlink, just update, don't try and get hsm status
	if _, ok := symlinkLookup[tfid.String()]; ok {
		set_metadata(target_name)
		return
	}

	// rec is a file, so we need to get the hsm status and only update if not dirty anyway
	state, _, err := llapi.GetHsmFileStatus(mountRoot + "/" + target_name)
	if err != nil {
		slog.Warn("Failed to get HSM file status", "path", target_name, "error", err)
		return
	}
	// if the file exists and is not dirty, update the metadata
	if state.HasFlag(llapi.HsmFileExists) && !state.HasFlag(llapi.HsmFileDirty) {
		set_metadata(target_name)
	}
}

func create_file_dict(path string, root string, isDir bool, isSymlink bool) (map[string]string, error) {
	fileDict := make(map[string]string)
	fileDict["isDir"] = fmt.Sprintf("%t", isDir)
	fileDict["isSymlink"] = fmt.Sprintf("%t", isSymlink)
	fileDict["name"] = filepath.Base(path)
	fileDict["parent"] = filepath.Dir(path)

	f, err := llapi.Path2Fid(path)
	var fid string
	var pfid string = ""

	if err == nil {
		fid = f.String()
	} else {
		slog.Error("failed to get fid", "path", path, "error", err)
		return fileDict, err
	}

	if path != root {
		f, err := llapi.Path2Fid(fileDict["parent"])
		if err == nil {
			pfid = f.String()
		} else {
			slog.Error("failed to get fid", "parent", fileDict["parent"], "error", err)
			return fileDict, err
		}
	}
	fileDict["fid"] = fid
	fileDict["parentFid"] = pfid

	return fileDict, nil
}

// walk the filesystem and put all paths into a map
// NOTE: all errors are written to the error log but the walk will continue
func walk_filesystem(root string, messages chan map[string]string) {

	var nEntries, nSymlinks, nDirectories atomic.Int64

	sem := make(chan struct{}, 64)
	var wg sync.WaitGroup

	filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		// Log errors and continue rather than stopping entirely.
		if err != nil {
			slog.Error("Error accessing path", "path", path, "error", err)
			return nil
		}
		if d == nil {
			return nil
		}

		n := nEntries.Add(1)
		if n%10000 == 0 {
			slog.Info("Walking filesystem", "total_entries", n, "total_dirs", nDirectories.Load(), "total_symlinks", nSymlinks.Load())
		}

		// only directories and symlinks are tracked; the entry type comes
		// from the directory read so no extra stat is needed
		var isDir, isSymlink bool
		switch {
		case d.IsDir():
			isDir = true
			nDirectories.Add(1)
		case d.Type()&fs.ModeSymlink != 0:
			isSymlink = true
			nSymlinks.Add(1)
		default:
			return nil
		}

		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()

			fileDict, err := create_file_dict(path, root, isDir, isSymlink)
			if err != nil {
				slog.Warn("Failed to create file dict", "path", path, "error", err)
				return
			}
			messages <- fileDict
		}()

		return nil
	})

	wg.Wait()
	close(messages)

}

func pretty_print_changelog_record(rec *llapi.ChangelogRecord) {
	fmt.Println("Changelog record: " + rec.Type())
	fmt.Printf("  Index=%d\n", rec.Index())
	//fmt.Println("  IsLastRename=("+string(rec.IsLastRename()))
	//fmt.Println("  IsLastUnlink="+rec.IsLastUnlink())
	//fmt.Println("  IsRename="+rec.IsRename())
	fmt.Println("  JobID=" + rec.JobID())
	fmt.Println("  Name=" + rec.Name())
	fmt.Println("  ParentFid=" + rec.ParentFid().String())
	fmt.Println("  SourceFid=" + rec.SourceFid().String())
	fmt.Println("  SourceName=" + rec.SourceName())
	fmt.Println("  SourceParentFid=" + rec.SourceParentFid().String())
	fmt.Println("  String=" + rec.String())
	fmt.Println("  TargetFid=" + rec.TargetFid().String())
	fmt.Println("  Time=" + rec.Time().String())
	fmt.Println("  Type=" + rec.Type())
	fmt.Printf("  TypeCode=%d\n", rec.TypeCode())
}

const (
	changelogClearEvery    = 1000
	changelogClearInterval = 5 * time.Minute
)

// shouldClearChangelog tells when the records up to lastidx, which are all processed, should be
// cleared: after enough new records, or after a while so a restart replays little on a quiet system.
func shouldClearChangelog(lastidx, lastCleared int64, sinceLastClear time.Duration) bool {
	return lastidx > lastCleared && (lastidx-lastCleared >= changelogClearEvery || sinceLastClear >= changelogClearInterval)
}

func process_changelog(mdtname string, userid string) {
	follow := true
	cl, err := llapi.ChangelogStart(mdtname, 0, follow)
	if err != nil {
		slog.Error("failed to start changelog", "error", err)
		return
	}

	var lastidx int64 = 0
	var lastCleared int64 = 0
	lastClearTime := time.Now()

	for {
		rec, err := llapi.ChangelogRecv(cl)

		if err != nil {
			if err.Error() == "EOF" {
				break
			}

			slog.Error("failed to get changelog record", "error", err)
			slog.Info("Trying to reconnect to the changelog at last index", "lastidx", lastidx)
			cl, err = llapi.ChangelogStart(mdtname, lastidx, follow)
			if err != nil {
				slog.Error("failed to restart changelog", "error", err)
				return
			}
			rec, err = llapi.ChangelogRecv(cl)
			if err != nil {
				slog.Error("failed to get changelog record (again)", "error", err)
				return
			}
			slog.Info("Restarted changelog", "startingIndex", rec.Index())
			time.Sleep(time.Second * 10)
			continue
		}

		lastidx = rec.Index()
		rectypeid := rec.TypeCode()
		switch {
		case rectypeid == llapi.OpMkdir:
			slog.Debug("ChangelogEntry", "type", rec.Type(), "idx", rec.Index(), "type", rec.Type(), "Name", rec.Name(), "SourceName", rec.SourceName())
			mkdir(rec)
		case rectypeid == llapi.OpRmdir:
			slog.Debug("ChangelogEntry", "type", rec.Type(), "idx", rec.Index(), "type", rec.Type(), "Name", rec.Name(), "SourceName", rec.SourceName())
			rmdir(rec)
		case rectypeid == llapi.OpRename:
			slog.Debug("ChangelogEntry", "type", rec.Type(), "idx", rec.Index(), "type", rec.Type(), "Name", rec.Name(), "SourceName", rec.SourceName())
			if usingHns == true {
				err := renme_adls(rec)
				if err != nil {
					slog.Warn("Failed to rename with adls", "error", err)
					renme_copyblob(rec)
				}
			} else {
				renme_copyblob(rec)
			}
		case rectypeid == llapi.OpSetattr:
			slog.Debug("ChangelogEntry", "type", rec.Type(), "idx", rec.Index(), "type", rec.Type(), "Name", rec.Name(), "SourceName", rec.SourceName())
			update_metadata(rec)
		case rectypeid == llapi.OpSoftlink:
			slog.Debug("ChangelogEntry", "type", rec.Type(), "idx", rec.Index(), "type", rec.Type(), "Name", rec.Name(), "SourceName", rec.SourceName())
			slink(rec)
		case rectypeid == llapi.OpUnlink:
			slog.Debug("ChangelogEntry", "type", rec.Type(), "idx", rec.Index(), "type", rec.Type(), "Name", rec.Name(), "SourceName", rec.SourceName())
			unlnk(rec)
		default:
			slog.Debug("ChangelogEntry", "type", rec.Type(), "idx", rec.Index(), "type", rec.Type(), "Name", rec.Name(), "SourceName", rec.SourceName())
		}
		//slog.Info("Map sizes", "dirLookup", len(dirLookup), "symlinkLookup", len(symlinkLookup))

		if shouldClearChangelog(lastidx, lastCleared, time.Since(lastClearTime)) {
			fmt.Printf("Clearing changelog up to index %d\n", lastidx)
			if err := llapi.ChangelogClear(mdtname, userid, lastidx); err != nil {
				slog.Warn("Failed to clear changelog", "lastidx", lastidx, "error", err)
			} else {
				lastCleared = lastidx
				lastClearTime = time.Now()
			}
		}
	}

	fmt.Printf("Last index = %d\n", lastidx)
}

func main() {
	//go func() {
	//	log.Println(http.ListenAndServe("localhost:6060", nil))
	//}()

	var accountName, accountSuffix string
	var mdtname, userid string
	var debug, showVersion bool

	flag.StringVar(&accountName, "account", "", "Azure storage account name [required]")
	flag.StringVar(&accountSuffix, "suffix", "blob.core.windows.net", "Azure storage account suffix")
	flag.StringVar(&containerName, "container", "", "Azure storage container name [required]")
	flag.StringVar(&mdtname, "mdt", "", "MDT name [required]")
	flag.StringVar(&userid, "userid", "", "The Lustre changlelog User ID [required]")
	flag.StringVar(&mountRoot, "mountroot", "/lustre", "The lustre mount root")
	flag.BoolVar(&usingHns, "hns", false, "Use hierarchical namespace")
	flag.UintVar(&archiveId, "archiveid", 1, "The archive ID to use")
	flag.BoolVar(&autoRemove, "autoremove", false, "Automatically remove files from archive")
	flag.BoolVar(&debug, "debug", false, "Enable debug logging")
	flag.IntVar(&maxConcurrency, "maxconcurrency", 16, "Maximum concurrency for blob operations")
	flag.IntVar(&maxRetries, "maxretries", 3, "Maximum retries for blob operations")
	flag.BoolVar(&showVersion, "version", false, "Print version and exit")

	flag.Parse()

	if debug {
		opts := &slog.HandlerOptions{
			Level: slog.LevelDebug,
		}
		logger := slog.New(slog.NewTextHandler(os.Stdout, opts))
		slog.SetDefault(logger)
	}

	if maxRetries < 1 {
		slog.Info("Setting max retries to 1")
		maxRetries = 1
	}

	if showVersion {
		fmt.Printf("Version: %s\n", version)
		os.Exit(0)
	}

	if len(accountName) == 0 {
		slog.Error("missing required account argument")
		os.Exit(1)
	}
	if len(containerName) == 0 {
		slog.Error("missing required container argument")
		os.Exit(1)
	}
	if len(mdtname) == 0 {
		slog.Error("missing required mdt argument")
		os.Exit(1)
	}
	if len(userid) == 0 {
		slog.Error("missing required userid argument")
		os.Exit(1)
	}

	var err error
	cred, err = azidentity.NewDefaultAzureCredential(nil)
	if err != nil {
		slog.Error("unable to get credential")
		os.Exit(1)
	}
	serviceUrl = fmt.Sprintf("https://%s.%s", accountName, strings.TrimPrefix(accountSuffix, "dfs."))
	slog.Info("serviceUrl", "serviceUrl", serviceUrl)
	ctx = context.Background()
	client, err = azblob.NewClient(serviceUrl, cred, nil)
	if err != nil {
		slog.Error("unable to create new client")
		os.Exit(1)
	}

	// set the global rootFid
	rf, err := llapi.Path2Fid(mountRoot)
	if err != nil {
		slog.Error("Failed to get root fid", "mountRoot", mountRoot)
		os.Exit(1)
	}
	rootFid = rf.String()

	if usingHns {
		slog.Info("Feature enabled: Hierarchical Namespace")
	}
	if autoRemove {
		slog.Info("Feature enabled: Auto Remove")
	}

	slog.Info("Initialising")

	messages := make(chan map[string]string, 1024)
	startTime := time.Now()
	go func() { walk_filesystem(mountRoot, messages) }()
	for {
		j, more := <-messages
		if more {
			if j["isDir"] == "true" {
				dirLookup[j["fid"]] = lfsent{name: j["name"], parent: j["parentFid"]}
			} else {
				symlinkLookup[j["fid"]] = lfsent{name: j["name"], parent: j["parentFid"]}
			}

		} else {
			slog.Info("Processed all files")
			break
		}
	}
	stopTime := time.Now()
	slog.Info("Finished walking filesystem", "duration", stopTime.Sub(startTime))

	slog.Info("Ready - starting changelog processing")
	go pending_dir_loop()
	process_changelog(mdtname, userid)
}
