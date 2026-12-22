#!/usr/bin/env bash
# Exercises scripts/prepare.sh vendor install and Go tarball replacement with
# fake commands in throwaway repositories. No Docker daemon or network needed.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/multica-prepare-test.XXXXXX")"
cleanup() { rm -rf "$WORK"; }
trap cleanup EXIT

# shellcheck disable=SC1091
. "$REPO_ROOT/scripts/versions.env"

SHA256() { sha256sum "$1" | awk '{print $1}'; }

FAKEBIN="$WORK/fakebin"
mkdir -p "$FAKEBIN"
REAL_MV="$(command -v mv)"
export REAL_MV

cat > "$FAKEBIN/docker" <<'DOCKER'
#!/usr/bin/env bash
set -euo pipefail
if [ -n "${FAKE_DOCKER_LOG:-}" ]; then
    printf 'docker %s\n' "$*" >> "$FAKE_DOCKER_LOG"
fi
case "${1:-}" in
    compose|image|pull)
        exit 0
        ;;
    run)
        host=""
        for arg in "$@"; do
            case "$arg" in
                *:/offline) host="${arg%:/offline}" ;;
            esac
        done
        if [ -n "$host" ]; then
            case "${FAKE_DOCKER_MODE:-success}" in
                success)
                    mkdir -p "$host/vendor"
                    printf 'new-vendor\n' > "$host/vendor/modules.txt"
                    printf 'new-file\n' > "$host/vendor/new.txt"
                    exit 0
                    ;;
                fail)
                    mkdir -p "$host/vendor"
                    printf 'partial-vendor\n' > "$host/vendor/modules.txt"
                    exit 23
                    ;;
                *)
                    echo "unknown FAKE_DOCKER_MODE=${FAKE_DOCKER_MODE:-}" >&2
                    exit 64
                    ;;
            esac
        fi
        exit 0
        ;;
esac
exit 0
DOCKER

cat > "$FAKEBIN/mv" <<'MV'
#!/usr/bin/env bash
set -euo pipefail
last=""
prev=""
for arg in "$@"; do
    last="$arg"
done
if [ "${FAKE_MV_FAIL_STAMP:-0}" = 1 ] && [ "${last##*/}" = ".vendor.sha256" ]; then
    echo "fake mv: refusing stamp replacement" >&2
    exit 1
fi
if [ "${FAKE_MV_FAIL_RESTORE:-0}" = 1 ]; then
    # A restore move is from the backup directory back to offline/vendor.
    for arg in "$@"; do
        case "$arg" in
            */.vendor-previous.*|*/.vendor-backup.*)
                prev="$arg"
                ;;
        esac
    done
    if [ -n "$prev" ] && [ "${last##*/}" = "vendor" ]; then
        echo "fake mv: refusing vendor backup restore" >&2
        exit 1
    fi
fi
exec "$REAL_MV" "$@"
MV

cat > "$FAKEBIN/curl" <<'CURL'
#!/usr/bin/env bash
set -euo pipefail
out=""
url=""
while [ $# -gt 0 ]; do
    case "$1" in
        -o)
            out="$2"
            shift 2
            ;;
        --retry)
            shift 2
            ;;
        -*)
            shift
            ;;
        *)
            url="$1"
            shift
            ;;
    esac
done
case "$url" in
    *SHASUMS256.txt)
        printf '%s  %s\n' "${FAKE_NODE_SHA:?}" "node-${FAKE_NODE_VERSION:?}-linux-x64.tar.xz"
        ;;
    *node-*-linux-x64.tar.xz)
        printf 'new-node-tarball\n' > "$out"
        ;;
    *go*.linux-amd64.tar.gz)
        printf 'bad-go-tarball\n' > "$out"
        ;;
    *)
        echo "unexpected curl URL: $url" >&2
        exit 64
        ;;
esac
CURL
chmod +x "$FAKEBIN/docker" "$FAKEBIN/mv" "$FAKEBIN/curl"

make_repo() {
    local root="$1"
    mkdir -p "$root/scripts" "$root/cmd/demo" "$root/internal/demo" \
        "$root/offline/node" "$root/offline/go" "$root/offline/bin" \
        "$root/offline/npm-global/bin" "$root/offline/gh" \
        "$root/offline/dsh-bundle" "$root/offline/debs" "$root/data/multica"
    cp "$REPO_ROOT/scripts/prepare.sh" "$root/scripts/prepare.sh"
    cp "$REPO_ROOT/scripts/versions.env" "$root/scripts/versions.env"
    cp "$REPO_ROOT/scripts/packages.txt" "$root/scripts/packages.txt"
    chmod +x "$root/scripts/prepare.sh"
    printf 'module example.test/demo\n\ngo 1.22\n' > "$root/go.mod"
    : > "$root/go.sum"
    printf 'package demo\n' > "$root/cmd/demo/main.go"
    printf 'package demo\n' > "$root/internal/demo/demo.go"

    # Dummy cached assets satisfy every stage after Go/vendor without network.
    printf 'node\n' > "$root/offline/node-${NODE_VERSION}-linux-x64.tar.xz"
    printf 'fake-go-tarball\n' > "$root/offline/go/go${GO_VERSION}.linux-amd64.tar.gz"
    GO_FAKE_SHA="$(SHA256 "$root/offline/go/go${GO_VERSION}.linux-amd64.tar.gz")"
    sed "s/^GO_SHA256=.*/GO_SHA256=\"${GO_FAKE_SHA}\"/" \
        "$REPO_ROOT/scripts/versions.env" > "$root/scripts/versions.env"
    printf '#!/bin/sh\nexit 0\n' > "$root/offline/npm-global/bin/dsh"
    printf '#!/bin/sh\nexit 0\n' > "$root/offline/npm-global/bin/claude"
    chmod +x "$root/offline/npm-global/bin/dsh" "$root/offline/npm-global/bin/claude"
    printf '#!/bin/sh\necho "multica 0.0.0"\n' > "$root/offline/bin/multica"
    chmod +x "$root/offline/bin/multica"
    printf 'gh-deb\n' > "$root/offline/gh/gh_${GH_VERSION:-2.107.0}_linux_amd64.deb"
    printf 'dsh-bundle\n' > "$root/offline/dsh-bundle/dsh-runtime.tgz"
    local i
    i=1
    while [ "$i" -le 100 ]; do
        printf 'deb-%s\n' "$i" > "$root/offline/debs/pkg-$(printf '%03d' "$i").deb"
        i=$((i + 1))
    done
    printf '%s\n' "$(SHA256 "$root/scripts/packages.txt")" > "$root/offline/debs/.packages.sha256"
}

seed_old_vendor() {
    local root="$1"
    mkdir -p "$root/offline/vendor"
    printf 'old-vendor\n' > "$root/offline/vendor/modules.txt"
    printf 'old-extra\n' > "$root/offline/vendor/old.txt"
    printf 'old-stamp\n' > "$root/offline/.vendor.sha256"
}

run_prepare() {
    local root="$1" logfile="$2"
    shift 2
    local status=0
    if ! (cd "$root" && env PATH="$FAKEBIN:$PATH" "$@" \
        bash scripts/prepare.sh >"$logfile" 2>&1); then
        status=1
    fi
    return "$status"
}

assert_no_vendor_leftovers() {
    local root="$1"
    local leftovers
    leftovers="$(find "$root/offline" -maxdepth 1 \( \
        -name '.vendor-tmp.*' -o -name '.vendor-backup.*' -o \
        -name '.vendor-previous.*' -o -name '.vendor.sha256.tmp.*' \) -print)"
    if [ -n "$leftovers" ]; then
        echo "unexpected vendor leftovers:" >&2
        echo "$leftovers" >&2
        return 1
    fi
}

# 1. Success: old cached tree is replaced, stamp is updated, second run reuses it.
repo="$WORK/success"
make_repo "$repo"
seed_old_vendor "$repo"
log="$WORK/success.log"
run_prepare "$repo" "$log" FAKE_DOCKER_MODE=success FAKE_DOCKER_LOG="$WORK/success.docker.log" || {
    cat "$log" >&2
    echo "FAIL success: prepare failed" >&2
    exit 1
}
[ "$(cat "$repo/offline/vendor/modules.txt")" = "new-vendor" ] || { cat "$log" >&2; echo "FAIL success: new vendor not installed" >&2; exit 1; }
[ -f "$repo/offline/vendor/new.txt" ] || { echo "FAIL success: new vendor file missing" >&2; exit 1; }
[ ! -e "$repo/offline/vendor/old.txt" ] || { echo "FAIL success: old vendor file survived" >&2; exit 1; }
[ "$(cat "$repo/offline/.vendor.sha256")" != "old-stamp" ] || { echo "FAIL success: stamp not updated" >&2; exit 1; }
assert_no_vendor_leftovers "$repo" || exit 1
cp "$repo/offline/.vendor.sha256" "$WORK/stamp-after-success"
run_prepare "$repo" "$WORK/success-second.log" FAKE_DOCKER_MODE=success FAKE_DOCKER_LOG="$WORK/success-second.docker.log" || {
    cat "$WORK/success-second.log" >&2
    echo "FAIL success: second prepare failed" >&2
    exit 1
}
if grep -q ':/offline' "$WORK/success-second.docker.log" 2>/dev/null; then
    cat "$WORK/success-second.docker.log" >&2
    echo "FAIL success: cached vendor tree was regenerated on second run" >&2
    exit 1
fi
echo "PASS success: vendor replaced and stamp verified"

# 2. Container failure: old tree and stamp are kept; a later run recovers.
repo="$WORK/container-fail"
make_repo "$repo"
seed_old_vendor "$repo"
log="$WORK/container-fail.log"
if run_prepare "$repo" "$log" FAKE_DOCKER_MODE=fail; then
    cat "$log" >&2
    echo "FAIL container: prepare unexpectedly succeeded" >&2
    exit 1
fi
[ "$(cat "$repo/offline/vendor/modules.txt")" = "old-vendor" ] || { cat "$log" >&2; echo "FAIL container: old vendor lost after container failure" >&2; exit 1; }
[ -f "$repo/offline/vendor/old.txt" ] || { echo "FAIL container: old vendor file lost" >&2; exit 1; }
[ "$(cat "$repo/offline/.vendor.sha256")" = "old-stamp" ] || { echo "FAIL container: old stamp changed" >&2; exit 1; }
assert_no_vendor_leftovers "$repo" || exit 1
run_prepare "$repo" "$WORK/container-recover.log" FAKE_DOCKER_MODE=success || {
    cat "$WORK/container-recover.log" >&2
    echo "FAIL container: recovery run failed" >&2
    exit 1
}
[ "$(cat "$repo/offline/vendor/modules.txt")" = "new-vendor" ] || { echo "FAIL container: recovery did not install new vendor" >&2; exit 1; }
echo "PASS container-failure: old cache preserved and recovery succeeds"

# 3. Stamp replacement failure: old tree is restored even though the new tree
#    was already moved into place.
repo="$WORK/stamp-fail"
make_repo "$repo"
seed_old_vendor "$repo"
# A non-writable directory at the stamp path makes the atomic stamp replace fail.
rm -f "$repo/offline/.vendor.sha256"
mkdir -p "$repo/offline/.vendor.sha256"
chmod 0555 "$repo/offline/.vendor.sha256"
log="$WORK/stamp-fail.log"
if run_prepare "$repo" "$log" FAKE_DOCKER_MODE=success; then
    chmod 0755 "$repo/offline/.vendor.sha256" 2>/dev/null || true
    cat "$log" >&2
    echo "FAIL stamp: prepare unexpectedly succeeded" >&2
    exit 1
fi
[ "$(cat "$repo/offline/vendor/modules.txt")" = "old-vendor" ] || { chmod 0755 "$repo/offline/.vendor.sha256" 2>/dev/null || true; cat "$log" >&2; echo "FAIL stamp: old vendor was not restored after stamp write failure" >&2; exit 1; }
[ -f "$repo/offline/vendor/old.txt" ] || { chmod 0755 "$repo/offline/.vendor.sha256" 2>/dev/null || true; cat "$log" >&2; echo "FAIL stamp: old vendor file was not restored" >&2; exit 1; }
chmod 0755 "$repo/offline/.vendor.sha256" 2>/dev/null || true
assert_no_vendor_leftovers "$repo" || exit 1
echo "PASS stamp-failure: old vendor tree restored"

# 4. Stamp atomic replace failure with a valid existing stamp, plus a failed
#    restore reporting the backup location.
repo="$WORK/stamp-atomic-fail"
make_repo "$repo"
seed_old_vendor "$repo"
log="$WORK/stamp-atomic-fail.log"
if run_prepare "$repo" "$log" FAKE_DOCKER_MODE=success FAKE_MV_FAIL_STAMP=1; then
    cat "$log" >&2
    echo "FAIL stamp-atomic: prepare unexpectedly succeeded" >&2
    exit 1
fi
[ "$(cat "$repo/offline/vendor/modules.txt")" = "old-vendor" ] || { cat "$log" >&2; echo "FAIL stamp-atomic: old vendor was not restored" >&2; exit 1; }
[ "$(cat "$repo/offline/.vendor.sha256")" = "old-stamp" ] || { echo "FAIL stamp-atomic: existing stamp changed on failed replace" >&2; exit 1; }
assert_no_vendor_leftovers "$repo" || exit 1
echo "PASS stamp-atomic-failure: existing stamp and vendor tree preserved"

repo="$WORK/restore-fail"
make_repo "$repo"
seed_old_vendor "$repo"
log="$WORK/restore-fail.log"
if run_prepare "$repo" "$log" FAKE_DOCKER_MODE=success FAKE_MV_FAIL_STAMP=1 FAKE_MV_FAIL_RESTORE=1; then
    cat "$log" >&2
    echo "FAIL restore: prepare unexpectedly succeeded" >&2
    exit 1
fi
backup_path="$(sed -n 's/.*backup[^:]*: *\(.*vendor-previous[^ ]*\).*/\1/p' "$log" | head -n 1)"
if [ -z "$backup_path" ] || [ ! -f "$backup_path/modules.txt" ]; then
    cat "$log" >&2
    echo "FAIL restore: output did not report preserved backup location" >&2
    exit 1
fi
[ "$(cat "$backup_path/modules.txt")" = "old-vendor" ] || { echo "FAIL restore: backup tree does not contain old vendor" >&2; exit 1; }
echo "PASS restore-failure: backup location reported and backup preserved"

# 5. Forced Go download checksum failure must keep the existing cached tarball.
repo="$WORK/go-download"
make_repo "$repo"
mkdir -p "$repo/.tmp"
go_tar="$repo/offline/go/go${GO_VERSION}.linux-amd64.tar.gz"
printf 'old-go-tarball\n' > "$go_tar"
OLD_GO_SHA="$(SHA256 "$go_tar")"
sed "s/^GO_SHA256=.*/GO_SHA256=\"${OLD_GO_SHA}\"/" \
    "$REPO_ROOT/scripts/versions.env" > "$repo/scripts/versions.env"
log="$WORK/go-download.log"
node_sha="$(printf 'new-node-tarball\n' | sha256sum | awk '{print $1}')"
# A forced run downloads Node first; fake curl supplies matching Node data and
# a corrupt Go tarball to a temporary path.
if (cd "$repo" && env PATH="$FAKEBIN:$PATH" FAKE_DOCKER_MODE=success \
    TMPDIR="$repo/.tmp" FAKE_NODE_SHA="$node_sha" FAKE_NODE_VERSION="$NODE_VERSION" \
    bash scripts/prepare.sh --force >"$log" 2>&1); then
    cat "$log" >&2
    echo "FAIL go-download: prepare unexpectedly succeeded" >&2
    exit 1
fi
[ "$(cat "$go_tar")" = "old-go-tarball" ] || { cat "$log" >&2; echo "FAIL go-download: corrupt download overwrote existing Go tarball" >&2; exit 1; }
if ! grep -q 'Go tarball checksum mismatch' "$log"; then
    cat "$log" >&2
    echo "FAIL go-download: expected Go checksum mismatch error" >&2
    exit 1
fi
echo "PASS go-download: checksum failure preserved existing tarball"

echo "All prepare tests passed."
