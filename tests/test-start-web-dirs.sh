#!/usr/bin/env bash
#
# Hermetic regression checks for start.sh Web directory preparation.
#
# Runs start.sh in a temporary project with stubbed Docker/id/stat/chown log
# helpers. Simulates uid 0 by default so the root branch is exercised even
# when the test runs unprivileged, and START_UID=1001 exercises a non-root,
# non-container-uid host user. Verifies that pre-existing Web directories
# (including a foreign-owned shared secrets parent) keep their mode and owner
# and are never passed to chmod/chown, while newly created Web leaf directories
# are initialized to 0700 (and chown 1000:1000 under root), while a non-root
# non-UID-1000 creator keeps ownership, gets mode 0700, and is still warned.
#
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/multica-start-web-dirs.XXXXXX")"
cleanup() {
    chmod -R u+rwX "$TMP" 2>/dev/null || true
    rm -rf "$TMP"
}
trap cleanup EXIT

CHECKS=0
FAILURES=0
pass() { printf 'ok   %s\n' "$*"; CHECKS=$((CHECKS + 1)); }
fail() { printf 'FAIL %s\n' "$*"; CHECKS=$((CHECKS + 1)); FAILURES=$((FAILURES + 1)); }
check() {
    local label="$1"
    shift
    if "$@"; then pass "$label"; else fail "$label"; fi
}
file_has_line() { grep -Fqx -- "$2" "$1" 2>/dev/null; }
file_lacks_path() { ! grep -Fq -- "$2" "$1" 2>/dev/null; }
file_lacks_line() { ! grep -Fqx -- "$2" "$1" 2>/dev/null; }
file_lacks_regex() { ! grep -Eiq -- "$2" "$1" 2>/dev/null; }
file_has_token() { grep -Eq "(^|[[:space:]])$2([[:space:]]|[.;]|$)" "$1" 2>/dev/null; }
file_lacks_token() { ! file_has_token "$@"; }
warning_block_matching() {
    awk -v pat="$2" '
        /^WARNING: / { printing = index($0, pat) > 0; if (printing) print; next }
        printing && /^[[:space:]]/ { print; next }
        { printing = 0 }
    ' "$1"
}
mode_of() {
    python3 -c 'import os, stat, sys; print("%o" % stat.S_IMODE(os.stat(sys.argv[1]).st_mode))' "$1"
}
owner_of() {
    python3 -c 'import os, sys; st = os.stat(sys.argv[1]); print("%d:%d" % (st.st_uid, st.st_gid))' "$1"
}

REAL_STAT="$(command -v stat)"
REAL_ID="$(command -v id)"
REAL_CHMOD="$(command -v chmod)"
REAL_UNAME="$(command -v uname)"
REAL_MKDIR="$(command -v mkdir)"
STUBS="$TMP/stubs"
mkdir -p "$STUBS"

cat >"$STUBS/id" <<'STUB'
#!/usr/bin/env bash
case "${1:-}" in
    -u) printf '%s\n' "${STUB_UID:-0}"; exit 0 ;;
    -g) printf '%s\n' "${STUB_UID:-0}"; exit 0 ;;
esac
exec "$REAL_ID" "$@"
STUB
cat >"$STUBS/uname" <<'STUB'
#!/usr/bin/env bash
if [ "${1:-}" = "-s" ] && [ -n "${STUB_UNAME:-}" ]; then
    printf '%s\n' "$STUB_UNAME"
    exit 0
fi
exec "$REAL_UNAME" "$@"
STUB
cat >"$STUBS/stat" <<'STUB'
#!/usr/bin/env bash
fmt="${2:-}"
path="${3:-}"
if [ -n "${STAT_MAP:-}" ] && [ -f "$STAT_MAP" ]; then
    line="$(grep -F -- "$path" "$STAT_MAP" 2>/dev/null | head -n 1 || true)"
    if [ -n "$line" ]; then
        mode="$(printf '%s\n' "$line" | awk -F '\t' '{print $2}')"
        owner="$(printf '%s\n' "$line" | awk -F '\t' '{print $3}')"
        case "$fmt" in
            %a|%Lp) printf '%s\n' "$mode"; exit 0 ;;
            %u:%g) printf '%s\n' "$owner"; exit 0 ;;
        esac
    fi
fi
exec "$REAL_STAT" "$@"
STUB
cat >"$STUBS/chmod" <<'STUB'
#!/usr/bin/env bash
printf 'chmod %s\n' "$*" >>"$CHMOD_LOG"
exec "$REAL_CHMOD" "$@"
STUB
cat >"$STUBS/chown" <<'STUB'
#!/usr/bin/env bash
printf 'chown %s\n' "$*" >>"$CHOWN_LOG"
exit 0
STUB
cat >"$STUBS/mkdir" <<'STUB'
#!/usr/bin/env bash
if [ -n "${RACE_MKDIR:-}" ] && [ "$#" -eq 1 ] && [ "$1" = "$RACE_MKDIR" ]; then
    "$REAL_MKDIR" "$1"
    printf 'mkdir: cannot create directory %s: File exists\n' "$1" >&2
    exit 1
fi
exec "$REAL_MKDIR" "$@"
STUB
cat >"$STUBS/docker" <<'STUB'
#!/usr/bin/env bash
printf 'docker %s\n' "$*" >>"$DOCKER_LOG"
if [ "${DOCKER_FAIL_WEB_INIT:-0}" = 1 ]; then
    case " $* " in
        *" --profile web-init "*)
            echo "synthetic web-init failure" >&2
            exit 1
            ;;
    esac
fi
exit 0
STUB
chmod +x "$STUBS/id" "$STUBS/uname" "$STUBS/stat" "$STUBS/chmod" "$STUBS/chown" "$STUBS/mkdir" "$STUBS/docker"

setup_project() {
    local project="$1"
    mkdir -p "$project/scripts" \
        "$project/offline/bin" "$project/offline/gh" "$project/offline/npm-global" \
        "$project/offline/debs" "$project/offline/go" "$project/offline/node" \
        "$project/offline/vendor"
    cp "$ROOT/start.sh" "$project/start.sh"
    cp "$ROOT/scripts/versions.env" "$project/scripts/versions.env"
    printf 'MULTICA_WEB_MODE=1\n' >"$project/.env"
    (
        . "$ROOT/scripts/versions.env"
        : >"$project/offline/go/go${GO_VERSION}.linux-${GO_ARCH}.tar.gz"
        : >"$project/offline/node/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz"
    )
    : >"$project/offline/bin/multica"
    chmod +x "$project/offline/bin/multica"
    : >"$project/offline/gh/gh_test.deb"
    : >"$project/offline/vendor/modules.txt"
}

run_start() {
    local project="$1" log="$2"
    : >"$TMP/chmod.log"
    : >"$TMP/chown.log"
    : >"$TMP/docker.log"
    PATH="$STUBS:$PATH" \
        REAL_ID="$REAL_ID" REAL_STAT="$REAL_STAT" REAL_CHMOD="$REAL_CHMOD" \
        REAL_UNAME="$REAL_UNAME" REAL_MKDIR="$REAL_MKDIR" RACE_MKDIR="${START_RACE_MKDIR:-}" \
        STUB_UID="${START_UID:-0}" STUB_UNAME="${START_UNAME:-}" \
        STAT_MAP="${3:-}" CHMOD_LOG="$TMP/chmod.log" CHOWN_LOG="$TMP/chown.log" \
        DOCKER_LOG="$TMP/docker.log" DOCKER_FAIL_WEB_INIT="${FAIL_WEB_INIT:-0}" \
        "$project/start.sh" >"$log" 2>&1
}

printf '== Pre-existing foreign directories are reported and left untouched under root\n'
PROJECT_FOREIGN="$TMP/project-foreign"
setup_project "$PROJECT_FOREIGN"
mkdir -p \
    "$PROJECT_FOREIGN/secrets" \
    "$PROJECT_FOREIGN/data/web-host" \
    "$PROJECT_FOREIGN/secrets/web" \
    "$PROJECT_FOREIGN/secrets/web-tls" \
    "$PROJECT_FOREIGN/data/web"
declare -a DIRS=(
    "$PROJECT_FOREIGN/secrets"
    "$PROJECT_FOREIGN/data/web-host"
    "$PROJECT_FOREIGN/secrets/web"
    "$PROJECT_FOREIGN/secrets/web-tls"
    "$PROJECT_FOREIGN/data/web"
)
declare -a MODES=(751 750 755 700 711)
STAT_MAP_FILE="$TMP/stat-map.tsv"
: >"$STAT_MAP_FILE"
for i in 0 1 2 3 4; do
    chmod "${MODES[$i]}" "${DIRS[$i]}"
    printf '%s\t%s\t2000:2000\n' "${DIRS[$i]}" "${MODES[$i]}" >>"$STAT_MAP_FILE"
done
declare -a BEFORE_OWNERS=()
for i in 0 1 2 3 4; do
    BEFORE_OWNERS[$i]="$(owner_of "${DIRS[$i]}")"
done
rc=0
run_start "$PROJECT_FOREIGN" "$TMP/foreign.log" "$STAT_MAP_FILE" || rc=$?
check "start.sh succeeds with pre-existing foreign Web directories" test "$rc" -eq 0
for i in 0 1 2 3 4; do
    check "pre-existing ${DIRS[$i]#$PROJECT_FOREIGN/} mode preserved" test "$(mode_of "${DIRS[$i]}")" = "${MODES[$i]}"
    check "pre-existing ${DIRS[$i]#$PROJECT_FOREIGN/} owner preserved" test "$(owner_of "${DIRS[$i]}")" = "${BEFORE_OWNERS[$i]}"
    check "pre-existing ${DIRS[$i]#$PROJECT_FOREIGN/} not passed to chmod" file_lacks_path "$TMP/chmod.log" "${DIRS[$i]}"
    check "pre-existing ${DIRS[$i]#$PROJECT_FOREIGN/} not passed to chown" file_lacks_path "$TMP/chown.log" "${DIRS[$i]}"
done
for i in 1 2 3 4; do
    check "warning reports pre-existing ${DIRS[$i]#$PROJECT_FOREIGN/}" grep -Fq "${DIRS[$i]}" "$TMP/foreign.log"
done
check "warnings state the directory is left unchanged" grep -Fq "leaving it unchanged" "$TMP/foreign.log"
check "root branch did not invoke chmod at all for pre-existing dirs" test ! -s "$TMP/chmod.log"
check "root branch did not invoke chown at all for pre-existing dirs" test ! -s "$TMP/chown.log"

printf '== Newly created Web leaf directories are initialized under root, shared parent untouched\n'
PROJECT_NEW="$TMP/project-new"
setup_project "$PROJECT_NEW"
: >"$TMP/stat-map.tsv"
rc=0
run_start "$PROJECT_NEW" "$TMP/new.log" "$TMP/stat-map.tsv" || rc=$?
check "start.sh succeeds with a fresh Web layout" test "$rc" -eq 0
for rel in data/web-host secrets/web secrets/web-tls data/web; do
    dir="$PROJECT_NEW/$rel"
    check "new $rel exists as a directory" test -d "$dir"
    check "new $rel has mode 0700" test "$(mode_of "$dir")" = "700"
    check "new $rel is chmodded by start.sh" file_has_line "$TMP/chmod.log" "chmod 700 $dir"
    check "new $rel is chowned to 1000:1000 under root" file_has_line "$TMP/chown.log" "chown 1000:1000 $dir"
done
check "shared secrets parent was not chmodded when newly created" file_lacks_line "$TMP/chmod.log" "chmod 700 $PROJECT_NEW/secrets"
check "shared secrets parent was not chowned when newly created" file_lacks_line "$TMP/chown.log" "chown 1000:1000 $PROJECT_NEW/secrets"
check "newly created secrets parent exists" test -d "$PROJECT_NEW/secrets"

printf '== Concurrent creation of a Web leaf directory is treated as pre-existing\n'
PROJECT_RACE="$TMP/project-race"
setup_project "$PROJECT_RACE"
RACE_DIR="$PROJECT_RACE/secrets/web"
: >"$TMP/stat-map.tsv"
rc=0
START_RACE_MKDIR="$RACE_DIR" run_start "$PROJECT_RACE" "$TMP/race.log" "$TMP/stat-map.tsv" || rc=$?
check "start.sh succeeds when another process creates a leaf directory concurrently" test "$rc" -eq 0
check "concurrently created secrets/web exists as a directory" test -d "$RACE_DIR"
check "concurrently created secrets/web is not chmodded by start.sh" file_lacks_line "$TMP/chmod.log" "chmod 700 $RACE_DIR"
check "concurrently created secrets/web is not chowned by start.sh" file_lacks_line "$TMP/chown.log" "chown 1000:1000 $RACE_DIR"
for rel in data/web-host secrets/web-tls data/web; do
    dir="$PROJECT_RACE/$rel"
    check "other new $rel is still chmodded to 0700" file_has_line "$TMP/chmod.log" "chmod 700 $dir"
    check "other new $rel is still chowned to 1000:1000" file_has_line "$TMP/chown.log" "chown 1000:1000 $dir"
done

printf '== Non-root non-UID-1000 newly created leaf dirs warn but still start\n'
PROJECT_UID1001="$TMP/project-uid1001"
setup_project "$PROJECT_UID1001"
rc=0
START_UID=1001 run_start "$PROJECT_UID1001" "$TMP/uid1001.log" || rc=$?
check "start.sh succeeds when UID 1001 creates Web leaf directories" test "$rc" -eq 0
for rel in data/web-host secrets/web secrets/web-tls data/web; do
    dir="$PROJECT_UID1001/$rel"
    check "UID 1001 newly created $rel exists" test -d "$dir"
    check "UID 1001 newly created $rel warning names the directory" grep -Fq "$dir" "$TMP/uid1001.log"
    check "UID 1001 newly created $rel is chmodded to 0700" file_has_line "$TMP/chmod.log" "chmod 700 $dir"
    check "UID 1001 newly created $rel is not passed to chown" file_lacks_path "$TMP/chown.log" "$dir"
    check "UID 1001 newly created $rel has mode 0700" test "$(mode_of "$dir")" = "700"
done
check "UID 1001 warning says the directory is owned by the current user" grep -Fq "owned by the current user" "$TMP/uid1001.log"
check "UID 1001 warning says ownership is unchanged and mode has been set to 0700" grep -Fq "ownership is unchanged and mode has been set to 0700" "$TMP/uid1001.log"
check "UID 1001 warning explains container UID 1000 may not write on Linux" grep -Fq "container uid 1000 may not be able to write" "$TMP/uid1001.log"
check "UID 1001 warning points to the administrator prepare command" grep -Fq "install -d -o 1000 -g 1000 -m 0700" "$TMP/uid1001.log"
check "UID 1001 warning points to README.md" grep -Fq "README.md" "$TMP/uid1001.log"
check "UID 1001 created-directory path chmods all four directories to 0700" test "$(grep -Fc -- 'chmod 700 ' "$TMP/chmod.log" 2>/dev/null || true)" -eq 4
check "UID 1001 created-directory path does not invoke chown at all" test ! -s "$TMP/chown.log"
check "UID 1001 newly created empty directories still trigger automatic first init" grep -Fq -- '--profile web-init' "$TMP/docker.log"

printf '== Automatic first web-init failure includes permission troubleshooting\n'
PROJECT_INIT_FAIL="$TMP/project-init-fail"
setup_project "$PROJECT_INIT_FAIL"
rc=0
FAIL_WEB_INIT=1 run_start "$PROJECT_INIT_FAIL" "$TMP/init-fail.log" || rc=$?
check "start.sh exits nonzero when automatic web-init fails" test "$rc" -ne 0
check "automatic web-init failure keeps the existing recovery message" grep -Fq "ERROR: web-init failed. Fix the reported problem, then run the explicit web-init command from README.md." "$TMP/init-fail.log"
check "automatic web-init failure appends permission troubleshooting" grep -Fq "permission" "$TMP/init-fail.log"
check "automatic web-init failure appends the administrator prepare command" grep -Fq "install -d -o 1000 -g 1000 -m 0700" "$TMP/init-fail.log"
check "automatic web-init failure permission hint points to README.md" grep -Fq "README.md" "$TMP/init-fail.log"

file_fingerprint() {
    python3 -c 'import hashlib, os, sys; st = os.stat(sys.argv[1]); print(hashlib.sha256(open(sys.argv[1], "rb").read()).hexdigest(), st.st_mtime_ns)' "$1"
}
make_web_dirs() {
    local project="$1"
    mkdir -p "$project/secrets" "$project/data/web-host" "$project/secrets/web" "$project/secrets/web-tls" "$project/data/web"
}
write_leaf_stat_map() {
    local project="$1" map="$2" mode="$3" owner="$4" rel
    : >"$map"
    for rel in data/web-host secrets/web secrets/web-tls data/web; do
        printf '%s\t%s\t%s\n' "$project/$rel" "$mode" "$owner" >>"$map"
    done
}
write_unreadable_bash_env() {
    local file="$1"
    cat >"$file" <<'ENVFILE'
[() {
    local neg=0 arg1="${1:-}" arg2="${2:-}" arg3="${3:-}" target=""
    if [[ "$arg1" == "!" ]]; then
        neg=1
        arg1="$arg2"
        arg2="$arg3"
    fi
    if [[ "$arg1" == "-r" || "$arg1" == "-x" ]]; then
        target="${arg2:-}"
        if [ -n "$target" ] && [ -n "${UNREADABLE_DIRS:-}" ]; then
            case ":$UNREADABLE_DIRS:" in
                *":$target:"*)
                    if [ "$neg" = 1 ]; then return 0; else return 1; fi
                    ;;
            esac
        fi
    fi
    builtin [ "$@"
}
ENVFILE
}

printf '== Existing directories owned by current UID 1001 warn only on Linux\n'
PROJECT_OWN_UID1001="$TMP/project-existing-own-uid1001"
setup_project "$PROJECT_OWN_UID1001"
make_web_dirs "$PROJECT_OWN_UID1001"
write_leaf_stat_map "$PROJECT_OWN_UID1001" "$TMP/stat-map.tsv" 700 "1001:1001"
rc=0
START_UID=1001 START_UNAME=Linux run_start "$PROJECT_OWN_UID1001" "$TMP/existing-own-linux.log" "$TMP/stat-map.tsv" || rc=$?
check "start.sh succeeds with UID 1001 own 0700 dirs on Linux" test "$rc" -eq 0
check "UID 1001 own 0700 dir warns on Linux that container UID 1000 may not write" grep -Fq "container uid 1000 may not be able to write" "$TMP/existing-own-linux.log"
check "UID 1001 own 0700 dir Linux warning points to the prepare command" grep -Fq "install -d -o 1000 -g 1000 -m 0700" "$TMP/existing-own-linux.log"
rc=0
START_UID=1001 START_UNAME=Darwin run_start "$PROJECT_OWN_UID1001" "$TMP/existing-own-darwin.log" "$TMP/stat-map.tsv" || rc=$?
check "start.sh succeeds with UID 1001 own 0700 dirs on non-Linux" test "$rc" -eq 0
check "UID 1001 own 0700 dir does not warn on non-Linux" file_lacks_path "$TMP/existing-own-darwin.log" "WARNING: pre-existing"

printf '== Existing directories with root owner warn under root\n'
PROJECT_ROOT_OWNER="$TMP/project-existing-root-owner"
setup_project "$PROJECT_ROOT_OWNER"
make_web_dirs "$PROJECT_ROOT_OWNER"
write_leaf_stat_map "$PROJECT_ROOT_OWNER" "$TMP/stat-map.tsv" 700 "0:0"
rc=0
START_UID=0 START_UNAME=Linux run_start "$PROJECT_ROOT_OWNER" "$TMP/existing-root-owner.log" "$TMP/stat-map.tsv" || rc=$?
check "start.sh succeeds with root-owned 0700 dirs under root" test "$rc" -eq 0
check "root owner 0:0 warning reports the pre-existing owner" grep -Fq "owned by 0:0 (uid:gid)" "$TMP/existing-root-owner.log"
check "root owner 0:0 warning requires ownership 1000:1000" grep -Fq "owned by 1000:1000" "$TMP/existing-root-owner.log"

printf '== Existing directories with third-party owner warn for non-root users\n'
PROJECT_THIRD_PARTY="$TMP/project-existing-third-party"
setup_project "$PROJECT_THIRD_PARTY"
make_web_dirs "$PROJECT_THIRD_PARTY"
write_leaf_stat_map "$PROJECT_THIRD_PARTY" "$TMP/stat-map.tsv" 700 "2000:2000"
rc=0
START_UID=1001 START_UNAME=Darwin run_start "$PROJECT_THIRD_PARTY" "$TMP/existing-third-party.log" "$TMP/stat-map.tsv" || rc=$?
check "start.sh succeeds with third-party-owned 0700 dirs" test "$rc" -eq 0
check "third-party owner warning reports the pre-existing owner" grep -Fq "owned by 2000:2000 (uid:gid)" "$TMP/existing-third-party.log"
check "third-party owner warning asks the host administrator to prepare ownership" grep -Fq "host administrator prepare it as 1000:1000" "$TMP/existing-third-party.log"

printf '== Existing directories with mode 0755 warn only about mode\n'
PROJECT_MODE_0755="$TMP/project-existing-mode0755"
setup_project "$PROJECT_MODE_0755"
make_web_dirs "$PROJECT_MODE_0755"
write_leaf_stat_map "$PROJECT_MODE_0755" "$TMP/stat-map.tsv" 755 "1000:1000"
rc=0
START_UID=1001 START_UNAME=Darwin run_start "$PROJECT_MODE_0755" "$TMP/existing-mode0755.log" "$TMP/stat-map.tsv" || rc=$?
check "start.sh succeeds with 0755 1000:1000 dirs" test "$rc" -eq 0
check "mode 0755 warning reports the mode" grep -Fq "has mode 755" "$TMP/existing-mode0755.log"
check "mode 0755 warning requires mode 0700" grep -Fq "mode 0700" "$TMP/existing-mode0755.log"
check "mode 0755 warning does not mention ownership when owner is 1000:1000" file_lacks_path "$TMP/existing-mode0755.log" "owned by"
check "mode 0755 leaves chmod/chown logs empty" test ! -s "$TMP/chmod.log" -a ! -s "$TMP/chown.log"

printf '== Mode and ownership mismatches both warn independently\n'
PROJECT_BOTH="$TMP/project-existing-both"
setup_project "$PROJECT_BOTH"
make_web_dirs "$PROJECT_BOTH"
write_leaf_stat_map "$PROJECT_BOTH" "$TMP/stat-map.tsv" 755 "2000:2000"
rc=0
START_UID=1001 START_UNAME=Darwin run_start "$PROJECT_BOTH" "$TMP/existing-both.log" "$TMP/stat-map.tsv" || rc=$?
check "start.sh succeeds with 0755 third-party-owned dirs" test "$rc" -eq 0
warning_block_matching "$TMP/existing-both.log" "has mode 755" >"$TMP/existing-both-mode.log"
warning_block_matching "$TMP/existing-both.log" "owned by 2000:2000" >"$TMP/existing-both-owner.log"
check "dual mismatch emits mode warnings" test -s "$TMP/existing-both-mode.log"
check "dual mismatch emits ownership warnings" test -s "$TMP/existing-both-owner.log"
check "mode warning does not mention ownership" file_lacks_regex "$TMP/existing-both-mode.log" 'owner|owned|ownership'
check "owner warning does not mention mode" file_lacks_regex "$TMP/existing-both-owner.log" 'mode'
check "dual mismatch leaves chmod/chown logs empty" test ! -s "$TMP/chmod.log" -a ! -s "$TMP/chown.log"

printf '== Existing 1000:1000 0700 directories do not warn\n'
PROJECT_NORMAL="$TMP/project-existing-normal"
setup_project "$PROJECT_NORMAL"
make_web_dirs "$PROJECT_NORMAL"
write_leaf_stat_map "$PROJECT_NORMAL" "$TMP/stat-map.tsv" 700 "1000:1000"
rc=0
START_UID=1001 START_UNAME=Linux run_start "$PROJECT_NORMAL" "$TMP/existing-normal.log" "$TMP/stat-map.tsv" || rc=$?
check "start.sh succeeds with 1000:1000 0700 dirs" test "$rc" -eq 0
check "1000:1000 0700 dirs produce no pre-existing directory warning" file_lacks_path "$TMP/existing-normal.log" "WARNING: pre-existing"

printf '== Regular multica_pat file is optional and still allows automatic first init\n'
PROJECT_PAT_FILE="$TMP/project-pat-file"
setup_project "$PROJECT_PAT_FILE"
make_web_dirs "$PROJECT_PAT_FILE"
printf 'synthetic-pat-value\n' >"$PROJECT_PAT_FILE/secrets/web/multica_pat"
chmod 600 "$PROJECT_PAT_FILE/secrets/web/multica_pat"
PAT_BEFORE="$(file_fingerprint "$PROJECT_PAT_FILE/secrets/web/multica_pat")"
rc=0
run_start "$PROJECT_PAT_FILE" "$TMP/pat-file.log" || rc=$?
check "start.sh succeeds with a regular multica_pat file" test "$rc" -eq 0
check "regular multica_pat is ignored for the first-init decision" grep -Fq -- '--profile web-init' "$TMP/docker.log"
check "regular multica_pat bytes and mtime are preserved" test "$(file_fingerprint "$PROJECT_PAT_FILE/secrets/web/multica_pat")" = "$PAT_BEFORE"

printf '== multica_pat directory is existing content: no automatic web-init\n'
PROJECT_PAT_DIR="$TMP/project-pat-dir"
setup_project "$PROJECT_PAT_DIR"
make_web_dirs "$PROJECT_PAT_DIR"
mkdir -p "$PROJECT_PAT_DIR/secrets/web/multica_pat"
printf 'synthetic-pat-dir-content\n' >"$PROJECT_PAT_DIR/secrets/web/multica_pat/inner"
INNER_BEFORE="$(file_fingerprint "$PROJECT_PAT_DIR/secrets/web/multica_pat/inner")"
rc=0
run_start "$PROJECT_PAT_DIR" "$TMP/pat-dir.log" || rc=$?
check "start.sh still starts runtime with a multica_pat directory" test "$rc" -eq 0
check "multica_pat directory does not trigger automatic web-init" file_lacks_path "$TMP/docker.log" "--profile web-init"
check "multica_pat directory warning names the exact entry" grep -Fq "$PROJECT_PAT_DIR/secrets/web/multica_pat" "$TMP/pat-dir.log"
check "multica_pat directory warning says regular file required" grep -Fq "not a regular file" "$TMP/pat-dir.log"
check "multica_pat directory still exists" test -d "$PROJECT_PAT_DIR/secrets/web/multica_pat"
check "multica_pat directory content is preserved" test "$(file_fingerprint "$PROJECT_PAT_DIR/secrets/web/multica_pat/inner")" = "$INNER_BEFORE"
check "refused multica_pat directory did not create password" test ! -e "$PROJECT_PAT_DIR/data/web-host/admin-password.txt"
check "refused multica_pat directory did not create digest" test ! -e "$PROJECT_PAT_DIR/secrets/web/web_admin_digest"

printf '== multica_pat symlink is existing content: no automatic web-init\n'
PROJECT_PAT_LINK="$TMP/project-pat-link"
setup_project "$PROJECT_PAT_LINK"
make_web_dirs "$PROJECT_PAT_LINK"
printf 'synthetic-outside-pat\n' >"$TMP/outside-pat"
OUTSIDE_BEFORE="$(file_fingerprint "$TMP/outside-pat")"
ln -s "$TMP/outside-pat" "$PROJECT_PAT_LINK/secrets/web/multica_pat"
rc=0
run_start "$PROJECT_PAT_LINK" "$TMP/pat-link.log" || rc=$?
check "start.sh still starts runtime with a multica_pat symlink" test "$rc" -eq 0
check "multica_pat symlink does not trigger automatic web-init" file_lacks_path "$TMP/docker.log" "--profile web-init"
check "multica_pat symlink warning names the exact entry" grep -Fq "$PROJECT_PAT_LINK/secrets/web/multica_pat" "$TMP/pat-link.log"
check "multica_pat symlink is preserved" test -L "$PROJECT_PAT_LINK/secrets/web/multica_pat"
check "multica_pat symlink target is unchanged" test "$(python3 -c 'import os, sys; print(os.readlink(sys.argv[1]))' "$PROJECT_PAT_LINK/secrets/web/multica_pat")" = "$TMP/outside-pat"
check "multica_pat symlink target content is preserved" test "$(file_fingerprint "$TMP/outside-pat")" = "$OUTSIDE_BEFORE"
check "refused multica_pat symlink did not create password" test ! -e "$PROJECT_PAT_LINK/data/web-host/admin-password.txt"

printf '== Interrupted first-init lock file stays exempt and does not block auto-init\n'
PROJECT_LOCK="$TMP/project-lock"
setup_project "$PROJECT_LOCK"
make_web_dirs "$PROJECT_LOCK"
printf '' >"$PROJECT_LOCK/data/web-host/.web-init.lock"
chmod 600 "$PROJECT_LOCK/data/web-host/.web-init.lock"
LOCK_BEFORE="$(file_fingerprint "$PROJECT_LOCK/data/web-host/.web-init.lock")"
rc=0
run_start "$PROJECT_LOCK" "$TMP/lock.log" || rc=$?
check "start.sh succeeds with a leftover regular lock file" test "$rc" -eq 0
check "leftover regular lock file still allows automatic first init" grep -Fq -- '--profile web-init' "$TMP/docker.log"
check "leftover lock file is preserved" test "$(file_fingerprint "$PROJECT_LOCK/data/web-host/.web-init.lock")" = "$LOCK_BEFORE"

printf '== Unreadable Web directory prints explicit first-init command\n'
PROJECT_UNREADABLE="$TMP/project-unreadable"
setup_project "$PROJECT_UNREADABLE"
make_web_dirs "$PROJECT_UNREADABLE"
UNREADABLE_DIR="$PROJECT_UNREADABLE/secrets/web"
chmod 000 "$UNREADABLE_DIR"
write_unreadable_bash_env "$TMP/unreadable-bash-env"
rc=0
BASH_ENV="$TMP/unreadable-bash-env" UNREADABLE_DIRS="$UNREADABLE_DIR" \
    run_start "$PROJECT_UNREADABLE" "$TMP/unreadable.log" || rc=$?
check "start.sh succeeds with an unreadable Web directory" test "$rc" -eq 0
check "unreadable Web directory skips automatic web-init" file_lacks_path "$TMP/docker.log" "--profile web-init"
check "unreadable branch warns that directories cannot be inspected" grep -Fq "cannot inspect" "$TMP/unreadable.log"
grep -F "cannot inspect" "$TMP/unreadable.log" >"$TMP/unreadable-warning.log" || true
check "unreadable branch names the actual uninspectable directory" file_has_token "$TMP/unreadable-warning.log" "secrets/web"
check "unreadable branch omits data/web" file_lacks_token "$TMP/unreadable-warning.log" "data/web"
check "unreadable branch omits data/web-host" file_lacks_token "$TMP/unreadable-warning.log" "data/web-host"
check "unreadable branch omits secrets/web-tls" file_lacks_token "$TMP/unreadable-warning.log" "secrets/web-tls"
check "unreadable branch does not attribute a foreign owner" file_lacks_regex "$TMP/unreadable-warning.log" 'owned by|another user'
check "unreadable branch prints the explicit first-init command directly" grep -Fqx "  docker compose -f docker-compose.yml -f docker-compose.web.yml --profile web-init run --rm --no-deps web-init" "$TMP/unreadable.log"
check "unreadable branch prints the explicit rotation command" grep -Fq -- "web-init --rotate-admin-password" "$TMP/unreadable.log"
check "unreadable Web directory mode is left unchanged" test "$(mode_of "$UNREADABLE_DIR")" = "0"
check "unreadable Web directory does not create password" test ! -e "$PROJECT_UNREADABLE/data/web-host/admin-password.txt"

printf '== Multiple uninspectable Web directories are all listed in the warning\n'
PROJECT_UNREADABLE_MULTI="$TMP/project-unreadable-multi"
setup_project "$PROJECT_UNREADABLE_MULTI"
make_web_dirs "$PROJECT_UNREADABLE_MULTI"
write_unreadable_bash_env "$TMP/unreadable-multi-bash-env"
rc=0
BASH_ENV="$TMP/unreadable-multi-bash-env" \
    UNREADABLE_DIRS="$PROJECT_UNREADABLE_MULTI/data/web-host:$PROJECT_UNREADABLE_MULTI/data/web" \
    run_start "$PROJECT_UNREADABLE_MULTI" "$TMP/unreadable-multi.log" || rc=$?
check "start.sh succeeds with multiple unreadable Web directories" test "$rc" -eq 0
check "multiple unreadable Web directories skip automatic web-init" file_lacks_path "$TMP/docker.log" "--profile web-init"
grep -F "cannot inspect" "$TMP/unreadable-multi.log" >"$TMP/unreadable-multi-warning.log" || true
check "multiple-unreadable warning names data/web-host" file_has_token "$TMP/unreadable-multi-warning.log" "data/web-host"
check "multiple-unreadable warning names data/web" file_has_token "$TMP/unreadable-multi-warning.log" "data/web"
check "multiple-unreadable warning omits readable secrets/web" file_lacks_token "$TMP/unreadable-multi-warning.log" "secrets/web"
check "multiple-unreadable warning omits readable secrets/web-tls" file_lacks_token "$TMP/unreadable-multi-warning.log" "secrets/web-tls"
check "multiple-unreadable warning does not attribute a foreign owner" file_lacks_regex "$TMP/unreadable-multi-warning.log" 'owned by|another user'
check "multiple-unreadable warning leaves chmod/chown logs empty" test ! -s "$TMP/chmod.log" -a ! -s "$TMP/chown.log"

printf '== Current-user own unreadable directory is listed without foreign-owner attribution\n'
PROJECT_OWN_UNREADABLE="$TMP/project-own-unreadable"
setup_project "$PROJECT_OWN_UNREADABLE"
make_web_dirs "$PROJECT_OWN_UNREADABLE"
write_leaf_stat_map "$PROJECT_OWN_UNREADABLE" "$TMP/stat-map.tsv" 700 "1001:1001"
OWN_UNREADABLE_DIR="$PROJECT_OWN_UNREADABLE/data/web"
OWN_UNREADABLE_MODE="$(mode_of "$OWN_UNREADABLE_DIR")"
write_unreadable_bash_env "$TMP/own-unreadable-bash-env"
rc=0
BASH_ENV="$TMP/own-unreadable-bash-env" UNREADABLE_DIRS="$OWN_UNREADABLE_DIR" \
    START_UID=1001 START_UNAME=Darwin \
    run_start "$PROJECT_OWN_UNREADABLE" "$TMP/own-unreadable.log" "$TMP/stat-map.tsv" || rc=$?
check "start.sh succeeds with a current-user-owned unreadable directory" test "$rc" -eq 0
check "current-user unreadable directory skips automatic web-init" file_lacks_path "$TMP/docker.log" "--profile web-init"
grep -F "cannot inspect" "$TMP/own-unreadable.log" >"$TMP/own-unreadable-warning.log" || true
check "current-user unreadable warning names the actual data/web directory" file_has_token "$TMP/own-unreadable-warning.log" "data/web"
check "current-user unreadable warning omits readable directories" file_lacks_regex "$TMP/own-unreadable-warning.log" 'web-host|secrets/web'
check "current-user unreadable warning does not claim another owner" file_lacks_regex "$TMP/own-unreadable-warning.log" 'owned by|another user'
check "current-user unreadable directory emits no pre-existing directory warning" file_lacks_path "$TMP/own-unreadable.log" "WARNING: pre-existing"
check "current-user unreadable directory mode is left unchanged" test "$(mode_of "$OWN_UNREADABLE_DIR")" = "$OWN_UNREADABLE_MODE"
check "current-user unreadable directory is not chmodded or chowned" test ! -s "$TMP/chmod.log" -a ! -s "$TMP/chown.log"

printf '== Existing init artifact suppresses automatic web-init\n'
PROJECT_EXISTING="$TMP/project-existing"
setup_project "$PROJECT_EXISTING"
make_web_dirs "$PROJECT_EXISTING"
printf '{"synthetic":"state"}\n' >"$PROJECT_EXISTING/data/web/state.json"
STATE_BEFORE="$(file_fingerprint "$PROJECT_EXISTING/data/web/state.json")"
rc=0
run_start "$PROJECT_EXISTING" "$TMP/existing.log" || rc=$?
check "start.sh still starts runtime with an existing init artifact" test "$rc" -eq 0
check "existing state artifact suppresses automatic web-init" file_lacks_path "$TMP/docker.log" "--profile web-init"
check "existing state artifact is preserved" test "$(file_fingerprint "$PROJECT_EXISTING/data/web/state.json")" = "$STATE_BEFORE"
check "existing artifact warning lists missing credentials" grep -Fq "Web initialization is incomplete" "$TMP/existing.log"

printf 'SUMMARY: %d passed, %d failed\n' "$CHECKS" "$FAILURES"
if [ "$FAILURES" -ne 0 ]; then
    exit 1
fi
exit 0
