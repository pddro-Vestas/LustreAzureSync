#!/bin/bash
#
# Manual end-to-end test for LustreAzureSync.
#
# Creates files, directories and symlinks with awkward names on a Lustre mount, archives
# them with HSM, then renames, moves and deletes them while LustreAzureSync is running, and
# checks that the Azure blob container follows every change.
#
# See README.md in this directory for prerequisites and how to read the results.

set -u

UNIT_FILE=/lib/systemd/system/lustremetasync.service
AZCOPY=${AZCOPY:-/usr/local/bin/azcopy}
BASE_DIR=""
WAIT=180
POLL=5
KEEP=0
RISKY=0
EXTREME=0
CLEAN_BLOBS=0
DO_LOGIN=1
TMP_REPEATS=20

# Settings read from the service unit (see read_unit)
MOUNT_ROOT=/lustre
ACCOUNT=""
CONTAINER=""
SUFFIX="blob.core.windows.net"
ARCHIVE_ID=1
AUTOREMOVE=0
HNS=0
SERVICE_LOG=""

usage() {
    cat <<EOF
Usage: $0 [options]

The storage account, container, mount root and the -hns, -autoremove, -suffix and
-archiveid flags are read from the ExecStart line of the LustreAzureSync service unit.
The test stops immediately if the unit file is missing or incomplete.

Options:
  -u FILE       service unit file                          [default: $UNIT_FILE]
  -d DIR        directory under the mount root to create the test folder in [default: the mount root]
  -w SECONDS    how long to wait for each sync step        [default: $WAIT]
  -R            also test risky names (?, *, <>|)
  -X            also test names that Azure rewrites (backslash, trailing dot); these are expected to fail
  -r N          number of temporary-directory renames to repeat [default: $TMP_REPEATS]
  -k            keep the test directory on Lustre when finished
  -C            delete the test blobs from the container when finished
  -L            skip 'azcopy login --identity' (already logged in)
  -h            this help
EOF
}

die() { echo "ERROR: $*" >&2; exit 2; }

# Reads the LustreAzureSync settings from the unit file and exits at once if they are not usable.
read_unit() {
    [ -r "$UNIT_FILE" ] || die "service unit '$UNIT_FILE' not found or not readable"

    local line cmd tok name val hasval i
    # Join continuation lines and keep the last ExecStart.
    line=$(sed -e ':a' -e '/\\$/N' -e 's/\\\n//' -e 'ta' "$UNIT_FILE" | grep -E '^[[:space:]]*ExecStart=' | tail -n 1)
    [ -n "$line" ] || die "no ExecStart= line in $UNIT_FILE"
    cmd=${line#*ExecStart=}
    cmd=${cmd#[-@:+!]}

    # xargs removes the quotes around values such as -mountroot "/ifs"
    local -a T
    mapfile -t T < <(printf '%s\n' "$cmd" | xargs -n1 2>/dev/null)
    [ "${#T[@]}" -gt 0 ] || die "cannot parse the ExecStart line in $UNIT_FILE: $cmd"
    [[ ${T[0]##*/} == LustreAzureSync* ]] || die "ExecStart in $UNIT_FILE does not run LustreAzureSync: ${T[0]}"

    for ((i = 1; i < ${#T[@]}; i++)); do
        tok=${T[i]}
        [[ $tok == -* ]] || continue
        name=${tok#-}; name=${name#-}
        hasval=0; val=""
        if [[ $name == *=* ]]; then hasval=1; val=${name#*=}; name=${name%%=*}; fi
        case $name in
            hns|autoremove)
                [ "$hasval" -eq 1 ] || val=true
                ;;
            mountroot|account|container|suffix|archiveid|mdt|userid|maxretries)
                if [ "$hasval" -eq 0 ]; then val=${T[i + 1]-}; i=$((i + 1)); fi
                ;;
            *) continue ;;
        esac
        case $name in
            mountroot) MOUNT_ROOT=${val%/} ;;
            account) ACCOUNT=$val ;;
            container) CONTAINER=$val ;;
            suffix) SUFFIX=$val ;;
            archiveid) ARCHIVE_ID=$val ;;
            hns) [ "$val" = true ] && HNS=1 ;;
            autoremove) [ "$val" = true ] && AUTOREMOVE=1 ;;
        esac
    done

    [ -n "$ACCOUNT" ] || die "no -account in the ExecStart line of $UNIT_FILE"
    [ -n "$CONTAINER" ] || die "no -container in the ExecStart line of $UNIT_FILE"
    [ -n "$MOUNT_ROOT" ] || die "empty -mountroot in $UNIT_FILE"

    SERVICE_LOG=$(grep -E '^[[:space:]]*Standard(Output|Error)=(append|file|truncate):' "$UNIT_FILE" | head -n 1 | sed 's/^[^:]*://')
}

while getopts "u:d:w:r:RXkCLh" opt; do
    case $opt in
        u) UNIT_FILE=$OPTARG ;;
        d) BASE_DIR=${OPTARG%/} ;;
        w) WAIT=$OPTARG ;;
        r) TMP_REPEATS=$OPTARG ;;
        R) RISKY=1 ;;
        X) EXTREME=1 ;;
        k) KEEP=1 ;;
        C) CLEAN_BLOBS=1 ;;
        L) DO_LOGIN=0 ;;
        h) usage; exit 0 ;;
        *) usage; exit 2 ;;
    esac
done

read_unit

for cmd in lfs curl stat sha256sum find xargs timeout; do
    command -v "$cmd" >/dev/null 2>&1 || die "'$cmd' not found in PATH"
done
[ -x "$AZCOPY" ] || die "azcopy not found at $AZCOPY (set the AZCOPY environment variable to its location)"
[ -d "$MOUNT_ROOT" ] || die "mount root '$MOUNT_ROOT' from $UNIT_FILE is not a directory on this host"
UNIT_NAME=$(basename "$UNIT_FILE")
if command -v systemctl >/dev/null 2>&1; then
    systemctl is-active --quiet "$UNIT_NAME" || die "service $UNIT_NAME is not running (start it first)"
fi

STAMP=$(date +%Y%m%d_%H%M%S)
TEST_NAME="lasync_test_${STAMP}_$$"
TEST_DIR="${BASE_DIR:-$MOUNT_ROOT}/$TEST_NAME"
case "$TEST_DIR" in
    "$MOUNT_ROOT"/*) ;;
    *) die "$TEST_DIR is not under the mount root $MOUNT_ROOT" ;;
esac
REL=${TEST_DIR#"$MOUNT_ROOT"/}
CONTAINER_URL="https://${ACCOUNT}.${SUFFIX}/${CONTAINER}"
# azcopy rm on the blob endpoint cannot delete the directories of a hierarchical-namespace account
# (they fail while their files are being deleted); the dfs endpoint removes the tree recursively.
CLEAN_URL=$CONTAINER_URL
[ "$HNS" -eq 1 ] && CLEAN_URL="https://${ACCOUNT}.${SUFFIX/blob/dfs}/${CONTAINER}"

RESULTS_DIR="$PWD/lasync_test_results_${STAMP}"
mkdir -p "$RESULTS_DIR" || exit 2
LOG="$RESULTS_DIR/test.log"
LIST="$RESULTS_DIR/blob_listing.tsv"

PASS=0
FAIL=0
OPS_FAILED=0

if [ -t 1 ]; then
    GREEN=$'\e[32m'; RED=$'\e[31m'; YELLOW=$'\e[33m'; OFF=$'\e[0m'
else
    GREEN=""; RED=""; YELLOW=""; OFF=""
fi

say() { echo "$@" | tee -a "$LOG"; }
pass() { PASS=$((PASS + 1)); say "  ${GREEN}PASS${OFF} $*"; }
fail() { FAIL=$((FAIL + 1)); say "  ${RED}FAIL${OFF} $*"; }
note() { say "  ${YELLOW}NOTE${OFF} $*"; }

# Run a command on Lustre and log it; a failing command is counted but does not stop the test.
op() {
    say "  \$ $*"
    "$@" >>"$LOG" 2>&1 || { OPS_FAILED=$((OPS_FAILED + 1)); say "  ${RED}!! command failed:${OFF} $*"; }
}

# ---------------------------------------------------------------------------
# Blob listing and checks
# ---------------------------------------------------------------------------

LIST_WARNED=0

# Writes "<name relative to the test folder><TAB><size>" for every blob under the test folder.
list_blobs() {
    local raw="$RESULTS_DIR/azcopy_raw.txt" rc
    "$AZCOPY" ls "$CONTAINER_URL/$REL" --machine-readable >"$raw" 2>>"$LOG"
    rc=$?
    # Depending on the azcopy version and URL, lines are "INFO: name;  Content Length: N" or "name; Content Length: N".
    sed -nE 's#^(INFO: )?(.*);[[:space:]]+Content Length: ([0-9]+)$#\2\t\3#p' "$raw" \
        | awk -F'\t' -v p="$REL/" '{ n = $1; if (index(n, p) == 1) n = substr(n, length(p) + 1); print n "\t" $2 }' \
        > "$LIST"
    if [ "$LIST_WARNED" -eq 0 ]; then
        if [ "$rc" -ne 0 ]; then
            LIST_WARNED=1
            note "azcopy ls exited with status $rc, see $LOG"
        elif [ ! -s "$LIST" ] && [ -s "$raw" ]; then
            LIST_WARNED=1
            note "azcopy ls produced output that was not understood; first lines:"
            head -n 5 "$raw" | tee -a "$LOG"
        fi
    fi
}

declare -A SIZE
declare -A PFX
TOKEN=""
TOKEN_WARNED=0

# Managed identity token for the storage account. azcopy ls does not list directories that
# have no blobs below them, so empty directories are checked with a HEAD request instead.
get_token() {
    TOKEN=$(curl -s --max-time 10 -H Metadata:true \
        "http://169.254.169.254/metadata/identity/oauth2/token?api-version=2018-02-01&resource=https%3A%2F%2Fstorage.azure.com%2F" 2>/dev/null \
        | sed -n 's/.*"access_token" *: *"\([^"]*\)".*/\1/p')
}

urlencode_path() {
    local LC_ALL=C s=$1 out="" c hex i
    for ((i = 0; i < ${#s}; i++)); do
        c=${s:i:1}
        case $c in
            [a-zA-Z0-9._~/-]) out+=$c ;;
            *) printf -v hex '%%%02X' "'$c"; out+=$hex ;;
        esac
    done
    printf '%s' "$out"
}

# HTTP status of a HEAD request on a blob or directory; empty if no token is available.
blob_status() {
    [ -n "$TOKEN" ] || return 0
    curl -s --max-time 20 -o /dev/null -w '%{http_code}' -I \
        -H "Authorization: Bearer $TOKEN" -H "x-ms-version: 2021-08-06" \
        "$CONTAINER_URL/$(urlencode_path "$REL/$1")"
}

load_listing() {
    SIZE=()
    PFX=()
    local name size p key
    while IFS=$'\t' read -r name size; do
        [ -z "$name" ] && continue
        key="k:$name"
        SIZE[$key]=$size
        p=$name
        while [[ $p == */* ]]; do
            p=${p%/*}
            key="k:$p"
            PFX[$key]=1
        done
    done < "$LIST"
}

# eval_check <kind> <path> [size]
#   file    blob exists (with the given size, if provided)
#   dir     a directory exists: a directory blob, or blobs below the path
#   absent  no blob and nothing below the path
#   gone    no blob with exactly this name (blobs below it are ignored)
#   nomatch no blob name contains the text
eval_check() {
    local kind=$1 path=$2 size=${3:-} key="k:$2" k
    case $kind in
        file)
            [[ -n ${SIZE[$key]+x} ]] || return 1
            [ -z "$size" ] || [ "${SIZE[$key]}" = "$size" ]
            ;;
        dir)
            [[ -n ${SIZE[$key]+x} || -n ${PFX[$key]+x} ]] && return 0
            [ "$(blob_status "$path")" = 200 ]
            ;;
        absent)
            [[ -z ${SIZE[$key]+x} && -z ${PFX[$key]+x} ]] || return 1
            [ "$(blob_status "$path")" != 200 ]
            ;;
        gone)
            [[ -z ${SIZE[$key]+x} ]] || return 1
            [ "$(blob_status "$path")" != 200 ]
            ;;
        nomatch)
            for k in "${!SIZE[@]}"; do
                [[ $k == *"$path"* ]] && return 1
            done
            return 0
            ;;
    esac
}

CHECK_KIND=()
CHECK_PATH=()
CHECK_SIZE=()
add_check() { CHECK_KIND+=("$1"); CHECK_PATH+=("$2"); CHECK_SIZE+=("${3:-}"); }
# The expected size is taken from the file on Lustre, which a rename does not change.
add_file() { add_check file "$1" "$(stat -c %s "$TEST_DIR/$1")"; }
add_dir() { add_check dir "$1"; }
add_absent() { add_check absent "$1"; }
add_nomatch() { add_check nomatch "$1"; }

run_checks() {
    local title=$1 deadline i pending kind path size what key
    deadline=$(( $(date +%s) + WAIT ))
    say ""
    say "== $title (waiting up to ${WAIT}s for the blob container to catch up)"
    get_token
    if [ -z "$TOKEN" ] && [ "$TOKEN_WARNED" -eq 0 ]; then
        TOKEN_WARNED=1
        note "no managed identity token: empty directories cannot be verified and may show as failures"
    fi
    while :; do
        list_blobs
        load_listing
        pending=0
        for i in "${!CHECK_KIND[@]}"; do
            eval_check "${CHECK_KIND[$i]}" "${CHECK_PATH[$i]}" "${CHECK_SIZE[$i]}" || pending=$((pending + 1))
        done
        [ "$pending" -eq 0 ] && break
        [ "$(date +%s)" -ge "$deadline" ] && break
        sleep "$POLL"
    done
    for i in "${!CHECK_KIND[@]}"; do
        kind=${CHECK_KIND[$i]}; path=${CHECK_PATH[$i]}; size=${CHECK_SIZE[$i]}
        case $kind in
            file) what="blob exists: $path${size:+ (size $size)}" ;;
            dir) what="directory exists: $path" ;;
            absent) what="removed: $path" ;;
            gone) what="blob removed: $path" ;;
            nomatch) what="no blob name contains: $path" ;;
        esac
        if eval_check "$kind" "$path" "$size"; then
            pass "$what"
        else
            key="k:$path"
            if [ "$kind" = file ] && [[ -n ${SIZE[$key]+x} ]]; then
                what="$what - found with size ${SIZE[$key]}"
            fi
            fail "$what"
        fi
    done
    cp "$LIST" "$RESULTS_DIR/listing_$(echo "$title" | tr -c 'A-Za-z0-9' '_').tsv" 2>/dev/null
    CHECK_KIND=(); CHECK_PATH=(); CHECK_SIZE=()
}

# ---------------------------------------------------------------------------
# HSM helpers
# ---------------------------------------------------------------------------

archive_files() {
    [ "$#" -gt 0 ] || return 0
    printf '%s\0' "$@" | xargs -0 -r -n 100 lfs hsm_archive --archive "$ARCHIVE_ID" >>"$LOG" 2>&1 \
        || { OPS_FAILED=$((OPS_FAILED + 1)); say "  ${RED}!! lfs hsm_archive failed${OFF}"; }
}

hsm_is_archived() {
    local st
    st=$(lfs hsm_state "$1" 2>/dev/null)
    [[ $st == *archived* && $st != *dirty* ]]
}

wait_archived() {
    local deadline pending f
    deadline=$(( $(date +%s) + WAIT ))
    while :; do
        pending=0
        for f in "$@"; do
            hsm_is_archived "$f" || pending=$((pending + 1))
        done
        [ "$pending" -eq 0 ] && { say "  all $# files are archived"; return 0; }
        if [ "$(date +%s)" -ge "$deadline" ]; then
            fail "$pending of $# files not archived after ${WAIT}s (is the HSM copytool running?)"
            return 1
        fi
        sleep "$POLL"
    done
}

# ---------------------------------------------------------------------------
# Test data
# ---------------------------------------------------------------------------

FILE_NAMES=(
    "plain.txt"
    "with space.txt"
    "multiple   spaces  .txt"
    "unicode_é_ñ_ü_日本語_Привет.txt"
    "UPPER_and_lower.TXT"
    "dots.in.name.tar.gz"
    ".hiddenfile"
    "-leading-dash.txt"
    "symbols_#_%_&_+_=_@_!_\$_~_(_)_[_]_{_}_'_,_;.txt"
    "percent_%41_%2F_%25.txt"
    "quote_\"double\".txt"
    "::TMPNAME:D:2:2812952%13911836969011847971:colon_name"
    "$(printf 'L%.0s' $(seq 1 200)).txt"
)
DIR_NAMES=(
    "dir with spaces"
    "dir_é_日本語"
    "dir#%&+=@"
    ".hiddendir"
    "dir.with.dots"
    "-dashdir"
)
if [ "$RISKY" -eq 1 ]; then
    FILE_NAMES+=(
        "question?mark.txt"
        "star*.txt"
        "pipe|and<angle>.txt"
    )
    DIR_NAMES+=("dir?question")
fi
if [ "$EXTREME" -eq 1 ]; then
    FILE_NAMES+=('back\slash.txt' "trailing_dot.")
    DIR_NAMES+=('dir\backslash')
fi

make_file() { # make_file <path> <size>
    if [ "$2" -eq 0 ]; then : > "$1"; else head -c "$2" /dev/urandom > "$1"; fi
}

say "LustreAzureSync manual test"
say "  settings from  : $UNIT_FILE"
say "  account        : $ACCOUNT   container: $CONTAINER   suffix: $SUFFIX"
say "  mount root     : $MOUNT_ROOT   hns: $HNS   autoremove: $AUTOREMOVE   archive id: $ARCHIVE_ID"
say "  test directory : $TEST_DIR"
say "  blob prefix    : $CONTAINER_URL/$REL"
say "  results        : $RESULTS_DIR"
say "  risky names    : $RISKY   rewritten names (-X): $EXTREME"

if [ -n "$SERVICE_LOG" ] && [ -r "$SERVICE_LOG" ]; then
    SERVICE_LOG_START=$(stat -c %s "$SERVICE_LOG")
    say "  service log    : $SERVICE_LOG (warnings for this test are collected at the end)"
else
    SERVICE_LOG=""
    note "service log not readable, LustreAzureSync warnings will not be collected"
fi
if [ "$DO_LOGIN" -eq 1 ]; then
    "$AZCOPY" login --identity >>"$LOG" 2>&1 || note "azcopy login --identity failed (use -L if already logged in)"
fi

# ---------------------------------------------------------------------------
# Phase 1: create
# ---------------------------------------------------------------------------
say ""
say "== Phase 1: create files, directories and symlinks on Lustre"
op mkdir -p "$TEST_DIR/crazy_files" "$TEST_DIR/crazy_dirs" "$TEST_DIR/tree/a/b/c" "$TEST_DIR/links" "$TEST_DIR/empty_dir" "$TEST_DIR/overwrite"

i=0
for name in "${FILE_NAMES[@]}"; do
    i=$((i + 1))
    make_file "$TEST_DIR/crazy_files/$name" $((100 + i * 37)) || OPS_FAILED=$((OPS_FAILED + 1))
done
make_file "$TEST_DIR/crazy_files/empty.bin" 0
make_file "$TEST_DIR/crazy_files/big.bin" $((8 * 1024 * 1024))
for name in "${DIR_NAMES[@]}"; do
    mkdir -p "$TEST_DIR/crazy_dirs/$name" && make_file "$TEST_DIR/crazy_dirs/$name/inner.txt" 321 || OPS_FAILED=$((OPS_FAILED + 1))
done
make_file "$TEST_DIR/tree/a/sibling.txt" 111
make_file "$TEST_DIR/tree/a/b/c/deep.txt" 222
ln -s "../crazy_files/plain.txt" "$TEST_DIR/links/symlink_to_file"
ln -s "../crazy_files/with space.txt" "$TEST_DIR/links/link with space"
ln -s "/nonexistent/target" "$TEST_DIR/links/dangling_link"
say "  created $(find "$TEST_DIR" -type f | wc -l) files, $(find "$TEST_DIR" -type d | wc -l) directories, $(find "$TEST_DIR" -type l | wc -l) symlinks"

mapfile -d '' ALL_FILES < <(find "$TEST_DIR" -type f -print0)
archive_files "${ALL_FILES[@]}"
wait_archived "${ALL_FILES[@]}"
say "  sample HSM state: $(lfs hsm_state "${ALL_FILES[0]}" 2>&1)"

for name in "${FILE_NAMES[@]}"; do add_file "crazy_files/$name"; done
add_file "crazy_files/empty.bin"
add_file "crazy_files/big.bin"
for name in "${DIR_NAMES[@]}"; do add_dir "crazy_dirs/$name"; add_file "crazy_dirs/$name/inner.txt"; done
add_dir "tree/a/b/c"; add_file "tree/a/sibling.txt"; add_file "tree/a/b/c/deep.txt"
add_dir "empty_dir"
add_check file "links/symlink_to_file"
add_check file "links/link with space"
add_check file "links/dangling_link"
run_checks "Phase 1 results: created items are in the container"

if [ ! -s "$LIST" ]; then
    say ""
    say "${RED}Stopping:${OFF} nothing under the test folder is visible in the container, so the later phases cannot be judged."
    say "  Directories and symlinks are created by LustreAzureSync from changelog events, so an empty listing"
    say "  points at the listing itself (azcopy login or permissions, URL, listing format), not at HSM."
    say "  Check: $AZCOPY ls '$CONTAINER_URL/$REL' --machine-readable"
    say "  The test folder was left on Lustre: $TEST_DIR"
    say "Summary: ${GREEN}$PASS passed${OFF}, ${RED}$FAIL failed${OFF}, $OPS_FAILED Lustre command(s) failed"
    exit 1
fi

# ---------------------------------------------------------------------------
# Phase 2: rename and move
# ---------------------------------------------------------------------------
say ""
say "== Phase 2: rename and move on Lustre"

# a file that is released before it is renamed, to prove HSM restore still finds it afterwards
RELEASED_SRC="$TEST_DIR/crazy_files/-leading-dash.txt"
RELEASED_SUM=$(sha256sum "$RELEASED_SRC" | cut -d' ' -f1)
op lfs hsm_release "$RELEASED_SRC"

op mv "$TEST_DIR/crazy_files/with space.txt" "$TEST_DIR/crazy_files/renamed with space (1).txt"
op mv "$TEST_DIR/crazy_files/unicode_é_ñ_ü_日本語_Привет.txt" "$TEST_DIR/tree/a/b/moved_unicode_é.txt"
op mv "$TEST_DIR/crazy_files/-leading-dash.txt" "$TEST_DIR/crazy_files/released_and_renamed.txt"
op mv "$TEST_DIR/crazy_dirs/dir with spaces" "$TEST_DIR/crazy_dirs/dir renamed ü ñ"
op mv "$TEST_DIR/crazy_dirs/dir_é_日本語" "$TEST_DIR/tree/a/moved_dir_é_日本語"
op mv "$TEST_DIR/tree/a/b/c" "$TEST_DIR/crazy_dirs/moved_c"
op mv "$TEST_DIR/links/symlink_to_file" "$TEST_DIR/links/renamed_link"

# rename over an existing file
make_file "$TEST_DIR/overwrite/a.txt" 1001
make_file "$TEST_DIR/overwrite/b.txt" 2002
archive_files "$TEST_DIR/overwrite/a.txt" "$TEST_DIR/overwrite/b.txt"
wait_archived "$TEST_DIR/overwrite/a.txt" "$TEST_DIR/overwrite/b.txt"
op mv -f "$TEST_DIR/overwrite/a.txt" "$TEST_DIR/overwrite/b.txt"

# applications that create a temporary directory, then rename it to its final name
say "  temporary-directory pattern x $TMP_REPEATS: mkdir .::TMPNAME..., mkdir final, rename temporary over final"
mkdir -p "$TEST_DIR/via_tmp"
TMP_FILES=()
for n in $(seq 1 "$TMP_REPEATS"); do
    tmpdir="$TEST_DIR/via_tmp/.::TMPNAME:D:2:2812952%13911836969011847971:final_$n"
    mkdir "$tmpdir" && mkdir "$TEST_DIR/via_tmp/final_$n" && mv -T "$tmpdir" "$TEST_DIR/via_tmp/final_$n" \
        || OPS_FAILED=$((OPS_FAILED + 1))
    make_file "$TEST_DIR/via_tmp/final_$n/data.bin" $((500 + n))
    TMP_FILES+=("$TEST_DIR/via_tmp/final_$n/data.bin")
done
archive_files "${TMP_FILES[@]}"
wait_archived "${TMP_FILES[@]}"

# the released file must still be restorable from its new name
say "  restoring the released file under its new name (reading it triggers the HSM restore)"
RESTORED_SUM=$(timeout "$WAIT" sha256sum "$TEST_DIR/crazy_files/released_and_renamed.txt" 2>>"$LOG" | cut -d' ' -f1)
if [ "$RESTORED_SUM" = "$RELEASED_SUM" ]; then
    pass "released file restored after rename with identical content"
else
    fail "released file could not be restored after rename (expected $RELEASED_SUM, got '${RESTORED_SUM}')"
fi

add_absent "crazy_files/with space.txt"
add_file "crazy_files/renamed with space (1).txt"
add_absent "crazy_files/unicode_é_ñ_ü_日本語_Привет.txt"
add_file "tree/a/b/moved_unicode_é.txt"
add_absent "crazy_files/-leading-dash.txt"
add_file "crazy_files/released_and_renamed.txt"
add_absent "crazy_dirs/dir with spaces"
add_dir "crazy_dirs/dir renamed ü ñ"
add_file "crazy_dirs/dir renamed ü ñ/inner.txt"
add_absent "crazy_dirs/dir_é_日本語"
add_dir "tree/a/moved_dir_é_日本語"
add_file "tree/a/moved_dir_é_日本語/inner.txt"
add_absent "tree/a/b/c"
add_dir "crazy_dirs/moved_c"
add_file "crazy_dirs/moved_c/deep.txt"
add_absent "links/symlink_to_file"
add_check file "links/renamed_link"
add_absent "overwrite/a.txt"
add_file "overwrite/b.txt"
for n in $(seq 1 "$TMP_REPEATS"); do
    add_dir "via_tmp/final_$n"
    add_file "via_tmp/final_$n/data.bin"
done
add_nomatch "via_tmp/.::TMPNAME"
run_checks "Phase 2 results: renamed and moved items followed in the container"

# ---------------------------------------------------------------------------
# Phase 3: delete
# ---------------------------------------------------------------------------
say ""
say "== Phase 3: delete on Lustre"
op rm "$TEST_DIR/links/renamed_link"
op rmdir "$TEST_DIR/empty_dir"
op rm "$TEST_DIR/crazy_files/plain.txt"
add_absent "links/renamed_link"
add_absent "empty_dir"
if [ "$AUTOREMOVE" -eq 1 ]; then
    op rm -r "$TEST_DIR/crazy_dirs/moved_c"
    add_absent "crazy_files/plain.txt"
    add_absent "crazy_dirs/moved_c"
elif [ "$HNS" -eq 0 ]; then
    # a flat namespace has no non-empty directory rule, so the directory marker goes at once
    say "  without -autoremove the blobs of deleted regular files are expected to stay;"
    say "  flat namespace: removing a populated directory deletes only its marker blob"
    op rm -r "$TEST_DIR/crazy_dirs/moved_c"
    add_check file "crazy_files/plain.txt"
    add_check gone "crazy_dirs/moved_c"
    add_check file "crazy_dirs/moved_c/deep.txt"
else
    say "  without -autoremove the blob of a deleted regular file is expected to stay;"
    say "  recursive removal of a populated directory is only tested when the unit uses -autoremove or has no -hns"
    add_check file "crazy_files/plain.txt"
fi
run_checks "Phase 3 results: deletions followed in the container"

# ---------------------------------------------------------------------------
# Wrap up
# ---------------------------------------------------------------------------
say ""
say "== Final state"
find "$TEST_DIR" -mindepth 1 | sed "s#^$TEST_DIR/##" | sort > "$RESULTS_DIR/lustre_tree_final.txt"
list_blobs
cp "$LIST" "$RESULTS_DIR/blob_listing_final.tsv"
say "  Lustre tree : $RESULTS_DIR/lustre_tree_final.txt"
say "  Blob listing: $RESULTS_DIR/blob_listing_final.tsv"

if [ -n "$SERVICE_LOG" ]; then
    sleep "$POLL"
    tail -c +"$((SERVICE_LOG_START + 1))" "$SERVICE_LOG" 2>/dev/null | grep -F "$TEST_NAME" > "$RESULTS_DIR/service_log_test_lines.log"
    grep -E ' (WARN|ERROR) ' "$RESULTS_DIR/service_log_test_lines.log" > "$RESULTS_DIR/service_log_warnings.log"
    WARNINGS=$(wc -l < "$RESULTS_DIR/service_log_warnings.log")
    if [ "$WARNINGS" -eq 0 ]; then
        pass "LustreAzureSync logged no warnings or errors for the test folder"
    else
        fail "LustreAzureSync logged $WARNINGS warning/error lines for the test folder (see $RESULTS_DIR/service_log_warnings.log)"
    fi
fi
if [ "$KEEP" -eq 0 ]; then
    say "  removing $TEST_DIR from Lustre (use -k to keep it)"
    rm -rf "$TEST_DIR"
fi
if [ "$CLEAN_BLOBS" -eq 1 ]; then
    say "  removing test blobs from the container"
    sleep "$POLL"
    if ! RM_OUT=$("$AZCOPY" rm "$CLEAN_URL/$REL" --recursive 2>&1); then
        note "azcopy rm did not finish cleanly (output saved in $LOG)"
        echo "$RM_OUT" >> "$LOG"
        echo "$RM_OUT" | grep -E 'Number of .*(Failed|Skipped)|Final Job Status|Total Number of Transfers' | grep -v ': 0$' | tee -a "$LOG"
        RM_JOB=$(echo "$RM_OUT" | sed -n 's/^Job \([0-9a-fA-F-]*\) has started.*/\1/p' | head -n 1)
        if [ -n "$RM_JOB" ]; then
            say "  blobs azcopy could not delete (job $RM_JOB):"
            "$AZCOPY" jobs show "$RM_JOB" --with-status=Failed 2>&1 | tail -n 25 | tee -a "$LOG"
        fi
    fi
else
    note "test blobs remain under $CONTAINER_URL/$REL (rerun with -C or: $AZCOPY rm '$CLEAN_URL/$REL' --recursive)"
fi

say ""
say "Summary: ${GREEN}$PASS passed${OFF}, ${RED}$FAIL failed${OFF}, $OPS_FAILED Lustre command(s) failed"
[ "$FAIL" -eq 0 ] && [ "$OPS_FAILED" -eq 0 ]
