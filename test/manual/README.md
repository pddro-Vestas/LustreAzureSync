# Manual end-to-end test

[`lustre_blob_sync_test.sh`](lustre_blob_sync_test.sh) checks, on a live system, that LustreAzureSync keeps the Azure blob container in step with a Lustre file system. It creates files, directories and symlinks with awkward names, archives them with HSM, then renames, moves and deletes them on Lustre, and reports whether the container followed each change.

It is a manual test: run it yourself on a host that has the Lustre mount, with LustreAzureSync and the HSM copytool running.

## Prerequisites

- A Lustre client host with the file system mounted and LustreAzureSync installed as a systemd service. The test reads its settings from the unit file, `/lib/systemd/system/lustremetasync.service` by default, for example:

  ```ini
  ExecStart=/sbin/LustreAzureSync -mountroot "/ifs" -account "amlfsvtsprdstrg" -container "lustre" -mdt lustrefs-MDT0000 -userid cl2 -maxretries 1 -hns
  StandardOutput=append:/var/log/lustremetasync.log
  ```

  It takes `-mountroot`, `-account`, `-container`, `-suffix`, `-archiveid`, `-hns` and `-autoremove` from the `ExecStart` line, and the log file from `StandardOutput=append:`. **The script stops immediately, before touching anything, if the unit file is missing or unreadable, if `ExecStart` does not run LustreAzureSync, if `-account` or `-container` is missing, if the mount root is not a directory on this host, or if the service is not active.**
- The HSM copytool running for that container. File blobs are written by the copytool, not by LustreAzureSync, so without it the test cannot archive files.
- `lfs` and `curl` in `PATH` and `azcopy` at `/usr/local/bin/azcopy` (set the `AZCOPY` environment variable to use another location, for example `AZCOPY=/opt/azcopy/azcopy ./lustre_blob_sync_test.sh`). The script runs `azcopy login --identity` by default (use `-L` if you have already logged in another way). The identity needs read access to the container, plus delete access if you use `-C`. `azcopy ls` does not list empty directories, so those are checked with a HEAD request that uses a token from the VM's managed identity endpoint (the same identity). Without a token the empty-directory check fails.
- Write access to the mount root, and read access to the service log if you want LustreAzureSync warnings included in the result.

Run the test against a non-production container if you can. It creates a few hundred small files and one 8 MiB file under a unique folder (`lasync_test_<timestamp>_<pid>`) and, with `-C`, removes only that folder's blobs.

## Running it

```bash
cd test/manual
./lustre_blob_sync_test.sh
```

The settings from the unit decide the expectations: with `-autoremove` in the unit, deleted files must disappear from the container, without it their blobs are expected to remain. Options:

| Option | Meaning |
|---|---|
| `-u FILE` | service unit file to read (default `/lib/systemd/system/lustremetasync.service`) |
| `-d DIR` | create the test folder under this directory instead of the mount root |
| `-R` | also test risky names: `?`, `*`, `<>\|` |
| `-X` | also test names that Azure rewrites: a backslash in a file or directory name, and a trailing dot. These are expected to fail (see below) |
| `-w SECONDS` | how long to wait for each step (default 180) |
| `-r N` | repetitions of the temporary-directory rename pattern (default 20) |
| `-k` | keep the test folder on Lustre |
| `-C` | delete the test blobs from the container at the end |
| `-L` | skip `azcopy login --identity` |

A typical run with risky names and cleanup afterwards:

```bash
./lustre_blob_sync_test.sh -R -C
```

Results are written to `lasync_test_results_<timestamp>/` in the current directory. The script exits with status 0 only if every check passed, every Lustre command succeeded, and the service log has no warnings or errors that mention the test folder. Exit status 2 means it stopped before starting because of a configuration problem.
## What it does

**Phase 1 - create.** Under the test folder it creates:

- 13 files with awkward names: spaces, repeated spaces, non-ASCII letters (accents, CJK, Cyrillic), a leading dash, a leading dot, `# % & + = @ ! $ ~ ( ) [ ] { } ' , ;`, names that look percent-encoded (`%41`, `%2F`), embedded double quotes, a `::TMPNAME:D:...%...` name like the one in the production log, and a 200-character name. It also creates an empty file and an 8 MiB file.
- 6 directories with awkward names, each holding one file.
- A small nested tree, an empty directory, and 3 symlinks (relative, with a space in the name, and dangling).

It archives all files with `lfs hsm_archive` and waits until HSM reports them archived and not dirty. Then it checks that every directory, file (with the correct size) and symlink exists as a blob.

**Phase 2 - rename and move.**

- rename a file in the same directory, and move a file to another directory
- rename a directory, move a directory with content into another directory, and move a nested directory
- rename a symlink
- rename a file over an existing file
- rename a file that was released with `lfs hsm_release`, then read it back. The read triggers an HSM restore, which proves the blob was moved to the name the copytool looks up
- the temporary-directory pattern used by the application that produced the `.::TMPNAME:D:...` entries: make a temporary directory, make the final directory, rename the temporary one over it, and then write a file. It is repeated `-r` times

It then checks that the old names are gone, the new names exist with the same sizes, and that no `via_tmp/.::TMPNAME` blob is left behind.

**Phase 3 - delete.**

- Removing a symlink and an empty directory must remove their blobs.
- If the unit uses `-autoremove`, removing a regular file and a populated directory (`rm -r`) must remove their blobs.
- Without `-autoremove`, a deleted regular file's blob is expected to remain. In a flat-namespace account (no `-hns` in the unit) a populated directory is removed with `rm -r` and only its marker blob must disappear, with its file blobs staying. With `-hns` that populated-directory case is skipped. Robinhood's `lhsm_remove` policy deletes those file blobs later (5 minutes after the delete plus its 5-minute trigger interval), and until then the storage account refuses to delete the directory (`409 DirectoryIsNotEmpty`). LustreAzureSync retries such directory deletes every minute for up to 24 hours, so the empty directory disappears shortly after Robinhood has removed its files.

## Reading the results

Each check prints `PASS` or `FAIL`. After each phase the script polls the container until all checks pass or the wait expires, so a `FAIL` means the container still did not match after that time.

Files in the results folder:

- `test.log` - everything printed, plus command output and azcopy errors
- `listing_*.tsv` - the blob listing at the end of each phase (`name<TAB>size`, relative to the test folder)
- `blob_listing_final.tsv` and `lustre_tree_final.txt` - final state of the container and of Lustre
- `service_log_test_lines.log` and `service_log_warnings.log` - lines the LustreAzureSync service log wrote about the test folder while the test ran, and the WARN/ERROR subset (any line there fails the test)

The script collects the service log lines itself. With the current code the temporary-directory pattern should log only `mkdir` lines, with no warnings; `Failed to ...` warnings for the test folder indicate a real problem. Warnings that do not mention the test folder (for example from other activity on the file system) are ignored.

Common causes of failure:

| Symptom | Likely cause |
|---|---|
| files "not archived after Ns" | the HSM copytool is not running, or the unit has a different `-archiveid`. The script requests the archive itself with `lfs hsm_archive`, so it does not depend on Robinhood's schedule |
| the test stops after Phase 1 with "nothing under the test folder is visible" | the listing itself is broken (azcopy login or permissions, URL, unexpected output format). Directories and symlinks are made by LustreAzureSync, not by HSM, so none of them being visible is not an archive delay. The first lines of `azcopy ls` output are in `test.log` and `azcopy_raw.txt` |
| directories exist but files are missing | file blobs come from the copytool; check its log |
| renamed items missing at the new name | LustreAzureSync is not running, is behind on the changelog, or logged a warning for that rename |
| only the `-X` names fail | expected. In a hierarchical-namespace account Azure rewrites these names (a backslash is treated as a path separator and a trailing dot is dropped), so the blob does not exist under the literal name that Lustre uses. Check the listing for the rewritten name |
| only the `-R` names fail | the name is not representable as a blob name; check whether LustreAzureSync logged an error and decide whether you need to support it |
| `azcopy rm did not finish cleanly` at the end | with `-C` the script cleans up through the `dfs` endpoint on a hierarchical-namespace account. If it still fails, the failed paths are printed; the cause is a permission problem or a blob under a name Azure rewrote (`-X`). Remove the folder by hand with the printed command |
| names appear percent-encoded in `listing_*.tsv` | `azcopy ls` escapes them; the comparison then reports a mismatch even though the blob is right |
| a deleted file's blob remains | expected unless LustreAzureSync runs with `-autoremove` (the script follows the unit, so check the unit file) |

## Cleaning up

Without `-k` the Lustre test folder is deleted at the end. Without `-C` the test blobs stay in the container. Remove them with the command the script prints, for example (in a hierarchical-namespace account use the `dfs` endpoint as shown; `azcopy rm` on the `blob` endpoint deletes the files but fails on the directories):

```bash
azcopy rm 'https://<account>.dfs.core.windows.net/<container>/lasync_test_<timestamp>_<pid>' --recursive
```
