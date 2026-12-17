package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
)

func TestRetryDoesNotRepeatNotFound(t *testing.T) {
	maxRetries = 3
	calls := 0
	err := retry(func() error {
		calls++
		return &azcore.ResponseError{StatusCode: http.StatusNotFound}
	})
	if !isNotFound(err) {
		t.Fatalf("expected a not found error, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected 1 call for a 404, got %d", calls)
	}
}

func TestGetPathCycleReturnsError(t *testing.T) {
	rootFid = "root"
	dirLookup = map[string]lfsent{
		"a": {name: "a", parent: "b"},
		"b": {name: "b", parent: "a"},
	}
	if _, err := getPath("x", "a"); err == nil {
		t.Fatal("expected an error for a cyclic parent chain")
	}
}

func TestGetPathResolvesNestedDirs(t *testing.T) {
	rootFid = "root"
	dirLookup = map[string]lfsent{
		"root": {name: "", parent: ""},
		"a":    {name: "a", parent: "root"},
		"b":    {name: "b", parent: "a"},
	}
	got, err := getPath("f", "b")
	if err != nil || got != "a/b/f" {
		t.Fatalf("got %q, err=%v", got, err)
	}
}

func TestBlobURLKeepsSpecialCharactersInThePath(t *testing.T) {
	serviceUrl = "https://acct.blob.core.windows.net"
	containerName = "lustre"
	name := "dir with space/.::TMPNAME:D:2:28%13911#?x&y=z+é/file.txt"

	u, err := url.Parse(blobURL(name))
	if err != nil {
		t.Fatal(err)
	}
	if u.Fragment != "" || u.RawQuery != "" {
		t.Fatalf("name leaked into fragment/query: %q %q", u.Fragment, u.RawQuery)
	}
	if want := "/lustre/" + name; u.Path != want {
		t.Fatalf("got path %q, want %q", u.Path, want)
	}
}

func TestRetryDoesNotRepeatDirectoryNotEmpty(t *testing.T) {
	maxRetries = 3
	calls := 0
	err := retry(func() error {
		calls++
		return &azcore.ResponseError{StatusCode: http.StatusConflict, ErrorCode: "DirectoryIsNotEmpty"}
	})
	if !isDirectoryNotEmpty(err) || calls != 1 {
		t.Fatalf("expected 1 call and a DirectoryIsNotEmpty error, got %d calls, err=%v", calls, err)
	}
}

func resetPendingDirs() {
	pendingDirsMu.Lock()
	defer pendingDirsMu.Unlock()
	pendingDirs = make(map[string]pendingDir)
	pendingDirsFull = false
}

func TestPendingDirsAreBounded(t *testing.T) {
	resetPendingDirs()
	for i := 0; i < pendingDirMaxEntries+50; i++ {
		defer_dir_delete("d/" + strconv.Itoa(i))
	}
	if len(pendingDirs) != pendingDirMaxEntries {
		t.Fatalf("expected %d entries, got %d", pendingDirMaxEntries, len(pendingDirs))
	}
	finish_pending_dir("d/0")
	if pendingDirsFull {
		t.Fatal("expected room for new entries after one finished")
	}
	resetPendingDirs()
}

func TestPendingDirBatchesRotate(t *testing.T) {
	resetPendingDirs()
	for i := 0; i < 2*pendingDirBatchSize+10; i++ {
		defer_dir_delete("d/" + strconv.Itoa(i))
	}
	first := next_pending_dirs()
	second := next_pending_dirs()
	if len(first) != pendingDirBatchSize || len(second) != pendingDirBatchSize {
		t.Fatalf("expected batches of %d, got %d and %d", pendingDirBatchSize, len(first), len(second))
	}
	seen := map[string]bool{}
	for _, p := range first {
		seen[p] = true
	}
	for _, p := range second {
		if seen[p] {
			t.Fatalf("%s was retried before untried entries", p)
		}
	}
	resetPendingDirs()
}

func TestPendingDirDeleteIsDroppedWhenDirectoryIsRecreated(t *testing.T) {
	resetPendingDirs()
	mountRoot = t.TempDir()
	if err := os.Mkdir(mountRoot+"/again", 0o755); err != nil {
		t.Fatal(err)
	}
	defer_dir_delete("again")
	defer_dir_delete("again")
	if len(pendingDirs) != 1 {
		t.Fatalf("expected one pending entry, got %d", len(pendingDirs))
	}
	// the directory exists on Lustre again, so no storage call is made (client is nil here)
	retry_pending_dirs()
	if len(pendingDirs) != 0 {
		t.Fatalf("expected the pending entry to be dropped, got %d", len(pendingDirs))
	}
}

func TestIsSourcePathNotFound(t *testing.T) {
	notFound := &azcore.ResponseError{StatusCode: http.StatusNotFound, ErrorCode: "SourcePathNotFound"}
	if !isSourcePathNotFound(notFound) || !isSourcePathNotFound(fmt.Errorf("wrapped: %w", notFound)) {
		t.Fatal("expected SourcePathNotFound to be detected, also when wrapped")
	}
	other := &azcore.ResponseError{StatusCode: http.StatusNotFound, ErrorCode: "FilesystemNotFound"}
	if isSourcePathNotFound(other) || isSourcePathNotFound(nil) {
		t.Fatal("other 404s and nil must not count as a missing source")
	}
}

func TestShouldClearChangelog(t *testing.T) {
	cases := []struct {
		last, cleared int64
		since         time.Duration
		want          bool
	}{
		{466337467, 0, 0, true},
		{1500, 1000, time.Second, false},
		{2000, 1000, time.Second, true},
		{1001, 1000, 6 * time.Minute, true},
		{1000, 1000, time.Hour, false},
	}
	for _, c := range cases {
		if got := shouldClearChangelog(c.last, c.cleared, c.since); got != c.want {
			t.Errorf("shouldClearChangelog(%d, %d, %v) = %v, want %v", c.last, c.cleared, c.since, got, c.want)
		}
	}
}

func TestRetryRepeatsOtherErrors(t *testing.T) {
	maxRetries = 2
	calls := 0
	err := retry(func() error {
		calls++
		return errors.New("transient")
	})
	if err == nil || calls != 2 {
		t.Fatalf("expected 2 calls and an error, got %d calls, err=%v", calls, err)
	}
}
