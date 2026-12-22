#!/usr/bin/env bash
# Exercises scripts/prepare.sh vendor install, Go tarball replacement, network
# retries, verified temp downloads and cache validation with fake commands in
# throwaway repositories. No Docker daemon or network needed.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/multica-prepare-test.XXXXXX")"
cleanup() { rm -rf "$WORK"; }
trap cleanup EXIT

# shellcheck disable=SC1091
. "$REPO_ROOT/scripts/versions.env"

SHA256() { sha256sum "$1" | awk '{print $1}'; }

TEST_NPM_PACKAGES=(
  "@anthropic-ai/claude-code"
  "@openai/codex"
  "@deepseek-ai/dsh"
  pnpm
)
TEST_NPM_ALLOW_SCRIPTS="--allow-scripts=@anthropic-ai/claude-code,pnpm,@deepseek-ai/dsh-subprocess-local,koffi,node-pty,protobufjs"
npm_stamp_hash() {
    {
        printf 'npm-cli-v1\n'
        printf '%s\n' "${TEST_NPM_PACKAGES[@]}"
        printf '%s\n' "$TEST_NPM_ALLOW_SCRIPTS"
    } | sha256sum | awk '{print $1}'
}

# Keep retry loops instantaneous in tests.
export PREPARE_RETRY_DELAY=0

FAKEBIN="$WORK/fakebin"
mkdir -p "$FAKEBIN"
REAL_MV="$(command -v mv)"
REAL_RM="$(command -v rm)"
export REAL_MV REAL_RM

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
        offline_host=""
        debs_host=""
        for arg in "$@"; do
            case "$arg" in
                *:/offline) offline_host="${arg%:/offline}" ;;
                *:/debs) debs_host="${arg%:/debs}" ;;
            esac
        done
        if [ -n "$offline_host" ]; then
            case "${FAKE_DOCKER_MODE:-success}" in
                success)
                    mkdir -p "$offline_host/vendor"
                    printf 'new-vendor\n' > "$offline_host/vendor/modules.txt"
                    printf 'new-file\n' > "$offline_host/vendor/new.txt"
                    exit 0
                    ;;
                fail)
                    mkdir -p "$offline_host/vendor"
                    printf 'partial-vendor\n' > "$offline_host/vendor/modules.txt"
                    exit 23
                    ;;
                *)
                    echo "unknown FAKE_DOCKER_MODE=${FAKE_DOCKER_MODE:-}" >&2
                    exit 64
                    ;;
            esac
        fi
        if [ -n "$debs_host" ]; then
            if [ -n "${FAKE_APT_STATE_DIR:-}" ]; then
                count=0
                if [ -f "$FAKE_APT_STATE_DIR/count" ]; then
                    count="$(cat "$FAKE_APT_STATE_DIR/count")"
                fi
                if [ "${FAKE_APT_FAIL_ALWAYS:-0}" = 1 ] || [ "$count" -lt "${FAKE_APT_FAIL_TIMES:-0}" ]; then
                    printf '%s\n' "$((count + 1))" > "$FAKE_APT_STATE_DIR/count"
                    if [ -n "${FAKE_APT_FAIL_PARTIAL:-}" ]; then
                        mkdir -p "$debs_host"
                        printf 'partial-deb\n' > "$debs_host/partial-001.deb"
                    fi
                    echo "fake docker: simulated apt download/index failure" >&2
                    exit 100
                fi
            fi
            mkdir -p "$debs_host"
            count="${FAKE_APT_COUNT:-100}"
            i=1
            while [ "$i" -le "$count" ]; do
                if [ "${FAKE_APT_EMPTY_DEB:-0}" = 1 ] && [ "$i" = 1 ]; then
                    : > "$debs_host/new-$(printf '%03d' "$i").deb"
                else
                    printf 'new-deb-%s\n' "$i" > "$debs_host/new-$(printf '%03d' "$i").deb"
                fi
                i=$((i + 1))
            done
            exit 0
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
# A restore move is from the backup directory back to offline/vendor.
for arg in "$@"; do
    case "$arg" in
        */.vendor-previous.*|*/.vendor-backup.*)
            prev="$arg"
            ;;
    esac
done
if [ -n "$prev" ] && [ "${last##*/}" = "vendor" ]; then
    if [ "${FAKE_MV_FAIL_RESTORE:-0}" = 1 ]; then
        echo "fake mv: refusing vendor backup restore" >&2
        exit 1
    fi
    if [ "${FAKE_MV_NOOP_RESTORE:-0}" = 1 ]; then
        echo "fake mv: pretending vendor backup restore succeeded" >&2
        exit 0
    fi
fi
exec "$REAL_MV" "$@"
MV

cat > "$FAKEBIN/rm" <<'RM'
#!/usr/bin/env bash
set -euo pipefail
last=""
for arg in "$@"; do
    last="$arg"
done
if [ "${last##*/}" = "vendor" ] && [[ "$last" == *"/offline/vendor" ]]; then
    if [ "${FAKE_RM_FAIL_VENDOR:-0}" = 1 ]; then
        echo "fake rm: refusing to remove $last" >&2
        exit 1
    fi
    if [ "${FAKE_RM_NOOP_VENDOR:-0}" = 1 ]; then
        exit 0
    fi
fi
exec "$REAL_RM" "$@"
RM

cat > "$FAKEBIN/git" <<'GIT'
#!/usr/bin/env bash
set -euo pipefail
if [ "${1:-}" = clone ]; then
    if [ -n "${FAKE_GIT_STATE_DIR:-}" ]; then
        count=0
        if [ -f "$FAKE_GIT_STATE_DIR/count" ]; then
            count="$(cat "$FAKE_GIT_STATE_DIR/count")"
        fi
        if [ "${FAKE_GIT_FAIL_ALWAYS:-0}" = 1 ] || [ "$count" -lt "${FAKE_GIT_FAIL_TIMES:-0}" ]; then
            printf '%s\n' "$((count + 1))" > "$FAKE_GIT_STATE_DIR/count"
            echo "fake git: simulated clone failure" >&2
            exit 128
        fi
    fi
    dest=""
    for arg in "$@"; do
        dest="$arg"
    done
    rm -rf "$dest"
    mkdir -p "$dest"
    printf '{"name":"fake-dsh-runtime"}\n' > "$dest/package.json"
    exit 0
fi
echo "fake git: unexpected arguments: $*" >&2
exit 64
GIT

cat > "$FAKEBIN/npm" <<'NPM'
#!/usr/bin/env bash
set -euo pipefail
if [ -n "${FAKE_NPM_LOG:-}" ]; then
    printf 'npm %s\n' "$*" >> "$FAKE_NPM_LOG"
fi
prefix=""
while [ $# -gt 0 ]; do
    case "$1" in
        --prefix)
            prefix="$2"
            shift 2
            ;;
        --prefix=*)
            prefix="${1#--prefix=}"
            shift
            ;;
        *)
            shift
            ;;
    esac
done
if [ -n "${FAKE_NPM_STATE_DIR:-}" ]; then
    count=0
    if [ -f "$FAKE_NPM_STATE_DIR/count" ]; then
        count="$(cat "$FAKE_NPM_STATE_DIR/count")"
    fi
    if [ "${FAKE_NPM_FAIL_ALWAYS:-0}" = 1 ] || [ "$count" -lt "${FAKE_NPM_FAIL_TIMES:-0}" ]; then
        printf '%s\n' "$((count + 1))" > "$FAKE_NPM_STATE_DIR/count"
        if [ -n "$prefix" ]; then
            mkdir -p "$prefix/bin"
            printf 'partial\n' > "$prefix/bin/partial-cli"
        fi
        echo "fake npm: simulated install failure" >&2
        exit 1
    fi
fi
if [ -z "$prefix" ]; then
    echo "fake npm: missing --prefix" >&2
    exit 64
fi
mkdir -p "$prefix/bin"
for bin in claude codex dsh pnpm; do
    if [ "${FAKE_NPM_MISSING_BIN:-}" = "$bin" ]; then
        continue
    fi
    printf '#!/bin/sh\nexit 0\n' > "$prefix/bin/$bin"
    chmod +x "$prefix/bin/$bin"
done
mkdir -p "$prefix/lib/node_modules"
printf 'fake npm prefix\n' > "$prefix/lib/node_modules/.fake-npm-install"
exit 0
NPM

cat > "$FAKEBIN/curl" <<'CURL'
#!/usr/bin/env bash
set -euo pipefail
if [ -n "${FAKE_CURL_LOG:-}" ]; then
    printf 'curl %s\n' "$*" >> "$FAKE_CURL_LOG"
fi
out=""
url=""
head=0
while [ $# -gt 0 ]; do
    case "$1" in
        -o)
            out="$2"
            shift 2
            ;;
        --connect-timeout|--max-time|--speed-limit|--speed-time|--retry|--retry-delay|--retry-max-time)
            shift 2
            ;;
        -I|--head)
            head=1
            shift
            ;;
        -*)
            case "$1" in
                *I*) head=1 ;;
            esac
            shift
            ;;
        *)
            url="$1"
            shift
            ;;
    esac
done
if [ "${FAKE_CURL_FAIL_ALL:-0}" = 1 ]; then
    printf 'fake curl: network disabled for test (%s)\n' "$url" >&2
    exit 56
fi
if [ -n "${FAKE_CURL_STATE_DIR:-}" ] && [ -n "${FAKE_CURL_FAIL_MATCH:-}" ] \
        && [[ "$url" == *"$FAKE_CURL_FAIL_MATCH"* ]]; then
    count=0
    if [ -f "$FAKE_CURL_STATE_DIR/count" ]; then
        count="$(cat "$FAKE_CURL_STATE_DIR/count")"
    fi
    if [ "${FAKE_CURL_FAIL_ALWAYS:-0}" = 1 ] || [ "$count" -lt "${FAKE_CURL_FAIL_TIMES:-0}" ]; then
        printf '%s\n' "$((count + 1))" > "$FAKE_CURL_STATE_DIR/count"
        printf 'fake curl: simulated network error 56 for %s\n' "$url" >&2
        exit 56
    fi
fi
if [ "$head" = 1 ]; then
    case "$url" in
        */releases/latest)
            if [ -n "${FAKE_MULTICA_LATEST:-}" ]; then
                printf 'HTTP/2 302\r\nlocation: https://github.com/multica-ai/multica/releases/tag/v%s\r\n\r\n' \
                    "$FAKE_MULTICA_LATEST" > "$out"
                exit 0
            fi
            ;;
    esac
    echo "fake curl: unexpected HEAD URL: $url" >&2
    exit 64
fi
case "$url" in
    *SHASUMS256.txt)
        version="${url%/SHASUMS256.txt}"
        version="${version##*/}"
        name="node-${version}-linux-x64.tar.xz"
        sha="${FAKE_NODE_SHA:-}"
        if [ -z "$sha" ] && [ -f "offline/$name" ]; then
            sha="$(sha256sum "offline/$name" | awk '{print $1}')"
        fi
        if [ -z "$sha" ]; then
            echo "fake curl: no checksum available for $name" >&2
            exit 64
        fi
        printf '%s  %s\n' "$sha" "$name" > "$out"
        ;;
    *node-*-linux-*.tar.xz)
        printf '%s\n' "${FAKE_NODE_DOWNLOAD_BODY:-new-node-tarball}" > "$out"
        ;;
    *gh_*_checksums.txt)
        base="${url##*/}"
        version="${base#gh_}"
        version="${version%_checksums.txt}"
        name="gh_${version}_linux_${GH_ARCH:-amd64}.deb"
        sha="${FAKE_GH_SHA:-}"
        if [ -z "$sha" ] && [ -f "offline/gh/$name" ]; then
            sha="$(sha256sum "offline/gh/$name" | awk '{print $1}')"
        fi
        if [ -z "$sha" ]; then
            echo "fake curl: no checksum available for $name" >&2
            exit 64
        fi
        printf '%s  %s\n' "$sha" "$name" > "$out"
        ;;
    *gh_*_linux_*.deb)
        printf '%s\n' "${FAKE_GH_DOWNLOAD_BODY:-new-gh-deb}" > "$out"
        ;;
    *multica-cli-*-linux-amd64.tar.gz)
        if [ -n "${FAKE_MULTICA_TARBALL:-}" ]; then
            cp "$FAKE_MULTICA_TARBALL" "$out"
        else
            printf 'fake-multica-archive\n' > "$out"
        fi
        ;;
    *go*.linux-*.tar.gz)
        printf '%s\n' "${FAKE_GO_DOWNLOAD_BODY:-bad-go-tarball}" > "$out"
        ;;
    *)
        echo "unexpected curl URL: $url" >&2
        exit 64
        ;;
esac
CURL
chmod +x "$FAKEBIN/docker" "$FAKEBIN/mv" "$FAKEBIN/rm" "$FAKEBIN/git" "$FAKEBIN/npm" "$FAKEBIN/curl"

make_repo() {
    local root="$1"
    mkdir -p "$root/scripts" "$root/cmd/demo" "$root/internal/demo" \
        "$root/offline/node" "$root/offline/go" "$root/offline/bin" \
        "$root/offline/npm-global/bin" "$root/offline/npm-global/lib/node_modules" \
        "$root/offline/gh" "$root/offline/dsh-bundle" "$root/offline/debs" \
        "$root/offline/vendor" "$root/data/multica"
    cp "$REPO_ROOT/scripts/prepare.sh" "$root/scripts/prepare.sh"
    cp "$REPO_ROOT/scripts/versions.env" "$root/scripts/versions.env"
    cp "$REPO_ROOT/scripts/packages.txt" "$root/scripts/packages.txt"
    chmod +x "$root/scripts/prepare.sh"
    printf 'module example.test/demo\n\ngo 1.22\n' > "$root/go.mod"
    : > "$root/go.sum"
    printf 'package demo\n' > "$root/cmd/demo/main.go"
    printf 'package demo\n' > "$root/internal/demo/demo.go"

    # Dummy cached assets satisfy every stage without network, with the locked
    # digests in this throwaway repository rewritten to match the fixtures.
    printf 'node\n' > "$root/offline/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz"
    printf 'fake-go-tarball\n' > "$root/offline/go/go${GO_VERSION}.linux-${GO_ARCH}.tar.gz"
    printf 'gh-deb\n' > "$root/offline/gh/gh_${GH_VERSION}_linux_${GH_ARCH}.deb"
    local node_sha go_sha gh_sha
    node_sha="$(SHA256 "$root/offline/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz")"
    go_sha="$(SHA256 "$root/offline/go/go${GO_VERSION}.linux-${GO_ARCH}.tar.gz")"
    gh_sha="$(SHA256 "$root/offline/gh/gh_${GH_VERSION}_linux_${GH_ARCH}.deb")"
    sed -e "s/^NODE_SHA256=.*/NODE_SHA256=\"${node_sha}\"/" \
        -e "s/^GO_SHA256=.*/GO_SHA256=\"${go_sha}\"/" \
        -e "s/^GH_SHA256=.*/GH_SHA256=\"${gh_sha}\"/" \
        "$REPO_ROOT/scripts/versions.env" > "$root/scripts/versions.env"
    printf '%s  %s\n' "$gh_sha" "gh_${GH_VERSION}_linux_${GH_ARCH}.deb" \
        > "$root/offline/gh/.gh-${GH_VERSION}-linux-${GH_ARCH}.sha256"

    local bin
    for bin in claude codex dsh pnpm; do
        printf '#!/bin/sh\nexit 0\n' > "$root/offline/npm-global/bin/$bin"
        chmod +x "$root/offline/npm-global/bin/$bin"
    done
    printf '%s\n' "$(npm_stamp_hash)" > "$root/offline/npm-global/.multica-npm.sha256"

    printf '#!/bin/sh\necho "multica 0.0.0"\n' > "$root/offline/bin/multica"
    chmod +x "$root/offline/bin/multica"
    printf 'dsh-bundle\n' > "$root/offline/dsh-bundle/dsh-runtime.tgz"
    local i
    i=1
    while [ "$i" -le 100 ]; do
        printf 'deb-%s\n' "$i" > "$root/offline/debs/pkg-$(printf '%03d' "$i").deb"
        i=$((i + 1))
    done
    printf '%s\n' "$(SHA256 "$root/scripts/packages.txt")" > "$root/offline/debs/.packages.sha256"

    # Seed a vendor tree whose stamp matches the source hash so cache-hit
    # tests never invoke Docker. Vendor tests overwrite it with seed_old_vendor.
    printf 'cached-vendor\n' > "$root/offline/vendor/modules.txt"
    printf 'cached-vendor-extra\n' > "$root/offline/vendor/extra.txt"
    printf '%s\n' "$(vendor_source_hash "$root")" > "$root/offline/.vendor.sha256"
}

vendor_source_hash() {
    local root="$1"
    (
        cd "$root"
        printf 'go-version=%s\n' "$GO_VERSION"
        find cmd internal -type f -name '*.go' -print0 \
            | LC_ALL=C sort -z \
            | xargs -0 sha256sum
        sha256sum go.mod go.sum
    ) | sha256sum | awk '{print $1}'
}

set_versions_digest() {
    local root="$1" name="$2" value="$3" tmp
    tmp="$root/scripts/versions.env.new"
    sed "s/^${name}=.*/${name}=\"${value}\"/" "$root/scripts/versions.env" > "$tmp"
    mv -f "$tmp" "$root/scripts/versions.env"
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

run_prepare_force() {
    local root="$1" logfile="$2"
    shift 2
    local status=0
    if ! (cd "$root" && env PATH="$FAKEBIN:$PATH" "$@" \
        bash scripts/prepare.sh --force >"$logfile" 2>&1); then
        status=1
    fi
    return "$status"
}

assert_no_asset_leftovers() {
    local root="$1"
    local leftovers
    leftovers="$(find "$root/offline" -maxdepth 2 \( \
        -name '.prepare-stage.*' -o -name '.node-download.*' -o \
        -name '.gh-download.*' -o -name 'go-download.*' -o \
        -name 'gh-digest.*' -o -name 'checksum.*' -o -name '.swap-previous.*' \) -print)"
    if [ -n "$leftovers" ]; then
        echo "unexpected staging/download leftovers:" >&2
        echo "$leftovers" >&2
        return 1
    fi
    if [ -d "$root/.tmp" ] && find "$root/.tmp" -mindepth 1 -print | grep -q .; then
        echo "unexpected temp files in TMPDIR:" >&2
        find "$root/.tmp" -mindepth 1 -print >&2
        return 1
    fi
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
go_tar="$repo/offline/go/go${GO_VERSION}.linux-${GO_ARCH}.tar.gz"
printf 'old-go-tarball\n' > "$go_tar"
OLD_GO_SHA="$(SHA256 "$go_tar")"
set_versions_digest "$repo" GO_SHA256 "$OLD_GO_SHA"
log="$WORK/go-download.log"
# A forced run downloads Node first; fake curl supplies matching Node data and
# a corrupt Go tarball to a temporary path.
if (cd "$repo" && env PATH="$FAKEBIN:$PATH" FAKE_DOCKER_MODE=success \
    TMPDIR="$repo/.tmp" FAKE_NODE_DOWNLOAD_BODY="node" \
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
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS go-download: checksum failure preserved existing tarball"

# 6. Network failure handling: retries, explicit die messages, temp downloads,
#    cached-file validation, and old-cache preservation.
node_good_sha="$(printf 'new-node-tarball\n' | sha256sum | awk '{print $1}')"

# 6a. Latest Multica release resolution retries transient failures, then succeeds.
mkdir -p "$WORK/multica-src"
cat > "$WORK/multica-src/multica" <<'MULTICA'
#!/bin/sh
echo "multica 9.9.9"
MULTICA
chmod +x "$WORK/multica-src/multica"
tar -czf "$WORK/multica-test.tar.gz" -C "$WORK/multica-src" multica
repo="$WORK/resolve-retry"
make_repo "$repo"
rm -f "$repo/offline/bin/multica"
mkdir -p "$repo/.tmp" "$WORK/resolve-retry-state"
log="$WORK/resolve-retry.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_CURL_LOG="$WORK/resolve-retry.curl.log" \
    FAKE_CURL_STATE_DIR="$WORK/resolve-retry-state" \
    FAKE_CURL_FAIL_MATCH="releases/latest" FAKE_CURL_FAIL_TIMES=2 \
    FAKE_MULTICA_LATEST=9.9.9 FAKE_MULTICA_TARBALL="$WORK/multica-test.tar.gz" || {
    cat "$log" >&2
    echo "FAIL resolve-retry: prepare failed after transient errors" >&2
    exit 1
}
grep -q 'resolve latest Multica release from https://github.com/multica-ai/multica/releases/latest.*retrying' "$log" || { cat "$log" >&2; echo "FAIL resolve-retry: retry warning missing" >&2; exit 1; }
grep -q -- '--connect-timeout' "$WORK/resolve-retry.curl.log" || { cat "$WORK/resolve-retry.curl.log" >&2; echo "FAIL resolve-retry: curl connect timeout missing" >&2; exit 1; }
grep -q -- '--max-time' "$WORK/resolve-retry.curl.log" || { cat "$WORK/resolve-retry.curl.log" >&2; echo "FAIL resolve-retry: metadata timeout missing" >&2; exit 1; }
[ "$("$repo/offline/bin/multica" version)" = "multica 9.9.9" ] || { cat "$log" >&2; echo "FAIL resolve-retry: resolved binary not installed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS resolve-retry: version resolution retried and succeeded"

# 6b. Latest Multica release resolution permanent failure names URL and alternative.
repo="$WORK/resolve-fail"
make_repo "$repo"
rm -f "$repo/offline/bin/multica"
mkdir -p "$repo/.tmp" "$WORK/resolve-fail-state"
log="$WORK/resolve-fail.log"
if run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_CURL_STATE_DIR="$WORK/resolve-fail-state" \
    FAKE_CURL_FAIL_MATCH="releases/latest" FAKE_CURL_FAIL_ALWAYS=1; then
    cat "$log" >&2
    echo "FAIL resolve-fail: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'https://github.com/multica-ai/multica/releases/latest' "$log" || { cat "$log" >&2; echo "FAIL resolve-fail: URL missing from error" >&2; exit 1; }
grep -q 'MULTICA_VERSION' "$log" || { cat "$log" >&2; echo "FAIL resolve-fail: MULTICA_VERSION hint missing" >&2; exit 1; }
grep -q 'after retries' "$log" || { cat "$log" >&2; echo "FAIL resolve-fail: explicit retry failure message missing" >&2; exit 1; }
grep -q 'failed after 4 attempt(s)' "$log" || { cat "$log" >&2; echo "FAIL resolve-fail: attempt count missing" >&2; exit 1; }
[ ! -e "$repo/offline/bin/multica" ] || { cat "$log" >&2; echo "FAIL resolve-fail: partial multica binary left behind" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS resolve-fail: URL and MULTICA_VERSION reported, no partial binary"

# 6c. Node archive download retries transient failures, then verifies and replaces.
#     The trusted digest is locked locally, so no SHA256SUMS request is made.
repo="$WORK/node-retry"
make_repo "$repo"
node_tar="$repo/offline/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz"
rm -f "$node_tar"
set_versions_digest "$repo" NODE_SHA256 "$node_good_sha"
mkdir -p "$repo/.tmp" "$WORK/node-retry-state"
log="$WORK/node-retry.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_CURL_LOG="$WORK/node-retry.curl.log" \
    FAKE_CURL_STATE_DIR="$WORK/node-retry-state" \
    FAKE_CURL_FAIL_MATCH="node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz" \
    FAKE_CURL_FAIL_TIMES=2 || {
    cat "$log" >&2
    echo "FAIL node-retry: prepare failed after transient errors" >&2
    exit 1
}
grep -q "retrying" "$log" || { cat "$log" >&2; echo "FAIL node-retry: retry warning missing" >&2; exit 1; }
grep -q "node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz" "$log" || { cat "$log" >&2; echo "FAIL node-retry: URL missing from warning" >&2; exit 1; }
grep -q -- '--connect-timeout' "$WORK/node-retry.curl.log" || { cat "$WORK/node-retry.curl.log" >&2; echo "FAIL node-retry: curl connect timeout missing" >&2; exit 1; }
grep -q -- '--speed-limit' "$WORK/node-retry.curl.log" || { cat "$WORK/node-retry.curl.log" >&2; echo "FAIL node-retry: curl low-speed limit missing" >&2; exit 1; }
grep -q -- '--speed-time' "$WORK/node-retry.curl.log" || { cat "$WORK/node-retry.curl.log" >&2; echo "FAIL node-retry: curl low-speed time missing" >&2; exit 1; }
if grep -q 'SHASUMS256.txt' "$WORK/node-retry.curl.log"; then
    cat "$WORK/node-retry.curl.log" >&2
    echo "FAIL node-retry: Node download fetched a checksum list despite the locked digest" >&2
    exit 1
fi
[ "$(cat "$node_tar")" = "new-node-tarball" ] || { cat "$log" >&2; echo "FAIL node-retry: verified tarball not installed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS node-retry: archive download retried and installed without checksum-list network"

# 6d. Node archive permanent failure preserves old cache, leaves no partial file
#     when there was no cache, and reports URL/proxy hint.
for mode in old none; do
    repo="$WORK/node-always-$mode"
    make_repo "$repo"
    node_tar="$repo/offline/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz"
    if [ "$mode" = old ]; then
        printf 'old-node-tarball\n' > "$node_tar"
    else
        rm -f "$node_tar"
    fi
    mkdir -p "$repo/.tmp" "$WORK/node-always-$mode-state"
    log="$WORK/node-always-$mode.log"
    failed=0
    if [ "$mode" = old ]; then
        run_prepare_force "$repo" "$log" TMPDIR="$repo/.tmp" \
            FAKE_CURL_STATE_DIR="$WORK/node-always-$mode-state" \
            FAKE_CURL_FAIL_MATCH="node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz" \
            FAKE_CURL_FAIL_ALWAYS=1 || failed=1
    else
        run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
            FAKE_CURL_STATE_DIR="$WORK/node-always-$mode-state" \
            FAKE_CURL_FAIL_MATCH="node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz" \
            FAKE_CURL_FAIL_ALWAYS=1 || failed=1
    fi
    if [ "$failed" = 0 ]; then
        cat "$log" >&2
        echo "FAIL node-always-$mode: prepare unexpectedly succeeded" >&2
        exit 1
    fi
    grep -q 'Could not download Node' "$log" || { cat "$log" >&2; echo "FAIL node-always-$mode: explicit download error missing" >&2; exit 1; }
    grep -q 'nodejs.org/dist' "$log" || { cat "$log" >&2; echo "FAIL node-always-$mode: fallback URL missing" >&2; exit 1; }
    grep -q 'network/proxy' "$log" || { cat "$log" >&2; echo "FAIL node-always-$mode: recovery hint missing" >&2; exit 1; }
    grep -q 'failed after 4 attempt(s)' "$log" || { cat "$log" >&2; echo "FAIL node-always-$mode: retry exhaustion message missing" >&2; exit 1; }
    if [ "$mode" = old ]; then
        [ "$(cat "$node_tar")" = "old-node-tarball" ] || { cat "$log" >&2; echo "FAIL node-always-old: old cache was overwritten" >&2; exit 1; }
    else
        [ ! -e "$node_tar" ] || { cat "$log" >&2; echo "FAIL node-always-none: partial tarball left at final path" >&2; exit 1; }
    fi
    assert_no_asset_leftovers "$repo" || exit 1
done
echo "PASS node-always: old cache preserved and no partial tarball"

# 6e. Node download returning content with the wrong checksum is rejected.
repo="$WORK/node-mismatch"
make_repo "$repo"
node_tar="$repo/offline/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz"
printf 'old-node-tarball\n' > "$node_tar"
set_versions_digest "$repo" NODE_SHA256 "$node_good_sha"
mkdir -p "$repo/.tmp" "$WORK/node-mismatch-state"
log="$WORK/node-mismatch.log"
if run_prepare_force "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_NODE_DOWNLOAD_BODY="tampered-node-tarball"; then
    cat "$log" >&2
    echo "FAIL node-mismatch: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Node tarball checksum mismatch' "$log" || { cat "$log" >&2; echo "FAIL node-mismatch: checksum error missing" >&2; exit 1; }
grep -q "$node_good_sha" "$log" || { cat "$log" >&2; echo "FAIL node-mismatch: expected checksum missing" >&2; exit 1; }
[ "$(cat "$node_tar")" = "old-node-tarball" ] || { cat "$log" >&2; echo "FAIL node-mismatch: old cache was overwritten" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS node-mismatch: checksum mismatch kept old cache and left no partial file"

# 6f. Every run re-validates the cached Node tarball and cached gh .deb locally.
repo="$WORK/node-cache-bad"
make_repo "$repo"
node_tar="$repo/offline/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz"
printf 'corrupt-node-cache\n' > "$node_tar"
corrupt_node_sha="$(SHA256 "$node_tar")"
good_node_sha="$(printf 'node\n' | sha256sum | awk '{print $1}')"
mkdir -p "$repo/.tmp"
log="$WORK/node-cache-bad.log"
if run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" FAKE_CURL_LOG="$WORK/node-cache-bad.curl.log"; then
    cat "$log" >&2
    echo "FAIL node-cache-bad: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Cached Node tarball checksum mismatch' "$log" || { cat "$log" >&2; echo "FAIL node-cache-bad: cached mismatch error missing" >&2; exit 1; }
grep -q "$good_node_sha" "$log" || { cat "$log" >&2; echo "FAIL node-cache-bad: expected checksum missing" >&2; exit 1; }
grep -q "$corrupt_node_sha" "$log" || { cat "$log" >&2; echo "FAIL node-cache-bad: actual checksum missing" >&2; exit 1; }
[ ! -e "$WORK/node-cache-bad.curl.log" ] || { cat "$WORK/node-cache-bad.curl.log" >&2; echo "FAIL node-cache-bad: cache validation used the network" >&2; exit 1; }
[ "$(cat "$node_tar")" = "corrupt-node-cache" ] || { cat "$log" >&2; echo "FAIL node-cache-bad: cached file was modified" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/gh-cache-bad"
make_repo "$repo"
gh_deb="$repo/offline/gh/gh_${GH_VERSION}_linux_${GH_ARCH}.deb"
printf 'corrupt-gh-cache\n' > "$gh_deb"
corrupt_gh_sha="$(SHA256 "$gh_deb")"
good_gh_sha="$(printf 'gh-deb\n' | sha256sum | awk '{print $1}')"
mkdir -p "$repo/.tmp"
log="$WORK/gh-cache-bad.log"
if run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" FAKE_CURL_LOG="$WORK/gh-cache-bad.curl.log"; then
    cat "$log" >&2
    echo "FAIL gh-cache-bad: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Cached gh \.deb checksum mismatch' "$log" || { cat "$log" >&2; echo "FAIL gh-cache-bad: cached mismatch error missing" >&2; exit 1; }
grep -q "$good_gh_sha" "$log" || { cat "$log" >&2; echo "FAIL gh-cache-bad: expected checksum missing" >&2; exit 1; }
grep -q "$corrupt_gh_sha" "$log" || { cat "$log" >&2; echo "FAIL gh-cache-bad: actual checksum missing" >&2; exit 1; }
[ ! -e "$WORK/gh-cache-bad.curl.log" ] || { cat "$WORK/gh-cache-bad.curl.log" >&2; echo "FAIL gh-cache-bad: cache validation used the network" >&2; exit 1; }
[ "$(cat "$gh_deb")" = "corrupt-gh-cache" ] || { cat "$log" >&2; echo "FAIL gh-cache-bad: cached file was modified" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS cache-validation: cached Node tarball and gh .deb verified locally on every run"

# 6g. A custom GH_VERSION without a trusted digest must fetch the official
#     checksum list; failure there is explicit and preserves the old cache.
repo="$WORK/gh-checksum-fail"
make_repo "$repo"
gh_default="$GH_VERSION"
gh_deb="$repo/offline/gh/gh_${gh_default}_linux_${GH_ARCH}.deb"
gh_new_version="2.999.0"
mkdir -p "$repo/.tmp" "$WORK/gh-checksum-state"
log="$WORK/gh-checksum-fail.log"
if run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" GH_VERSION="$gh_new_version" \
    FAKE_CURL_STATE_DIR="$WORK/gh-checksum-state" \
    FAKE_CURL_FAIL_MATCH="gh_${gh_new_version}_checksums.txt" FAKE_CURL_FAIL_ALWAYS=1; then
    cat "$log" >&2
    echo "FAIL gh-checksum-fail: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Could not obtain the gh .* checksum list' "$log" || { cat "$log" >&2; echo "FAIL gh-checksum-fail: explicit error missing" >&2; exit 1; }
grep -q "gh_${gh_new_version}_checksums.txt" "$log" || { cat "$log" >&2; echo "FAIL gh-checksum-fail: checksum URL missing" >&2; exit 1; }
grep -q 'GH_VERSION' "$log" || { cat "$log" >&2; echo "FAIL gh-checksum-fail: GH_VERSION hint missing" >&2; exit 1; }
grep -q 'after retries' "$log" || { cat "$log" >&2; echo "FAIL gh-checksum-fail: explicit retry failure missing" >&2; exit 1; }
[ "$(cat "$gh_deb")" = "gh-deb" ] || { cat "$log" >&2; echo "FAIL gh-checksum-fail: old gh cache changed" >&2; exit 1; }
[ ! -e "$repo/offline/gh/gh_${gh_new_version}_linux_${GH_ARCH}.deb" ] || { cat "$log" >&2; echo "FAIL gh-checksum-fail: partial new gh .deb left behind" >&2; exit 1; }
[ ! -e "$repo/offline/gh/.gh-${gh_new_version}-linux-${GH_ARCH}.sha256" ] || { cat "$log" >&2; echo "FAIL gh-checksum-fail: digest saved without verification" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS checksum-list-failure: explicit errors and cached files preserved"

# 6h. Custom gh download: first fetch official list, verify, save digest bound
#     to version+arch, retry transient errors, then reuse offline. A mismatch
#     leaves no target file, no digest, and preserves older cached .deb files.
repo="$WORK/gh-retry"
make_repo "$repo"
gh_new_body_sha="$(printf 'new-gh-deb\n' | sha256sum | awk '{print $1}')"
mkdir -p "$repo/.tmp" "$WORK/gh-retry-state"
log="$WORK/gh-retry.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" GH_VERSION="$gh_new_version" \
    FAKE_GH_SHA="$gh_new_body_sha" FAKE_CURL_STATE_DIR="$WORK/gh-retry-state" \
    FAKE_CURL_LOG="$WORK/gh-retry.curl.log" \
    FAKE_CURL_FAIL_MATCH="gh_${gh_new_version}_linux_${GH_ARCH}.deb" FAKE_CURL_FAIL_TIMES=2 || {
    cat "$log" >&2
    echo "FAIL gh-retry: prepare failed after transient errors" >&2
    exit 1
}
grep -q 'retrying' "$log" || { cat "$log" >&2; echo "FAIL gh-retry: retry warning missing" >&2; exit 1; }
grep -q "gh_${gh_new_version}_linux_${GH_ARCH}.deb" "$log" || { cat "$log" >&2; echo "FAIL gh-retry: URL missing from warning" >&2; exit 1; }
grep -q -- '--speed-limit' "$WORK/gh-retry.curl.log" || { cat "$WORK/gh-retry.curl.log" >&2; echo "FAIL gh-retry: curl low-speed limit missing" >&2; exit 1; }
[ "$(cat "$repo/offline/gh/gh_${gh_new_version}_linux_${GH_ARCH}.deb")" = "new-gh-deb" ] || { cat "$log" >&2; echo "FAIL gh-retry: verified .deb not installed" >&2; exit 1; }
gh_digest_file="$repo/offline/gh/.gh-${gh_new_version}-linux-${GH_ARCH}.sha256"
[ -f "$gh_digest_file" ] || { cat "$log" >&2; echo "FAIL gh-retry: checksum digest not saved" >&2; exit 1; }
grep -q "$gh_new_body_sha" "$gh_digest_file" || { cat "$gh_digest_file" >&2; echo "FAIL gh-retry: saved digest missing expected hash" >&2; exit 1; }
grep -q "gh_${gh_new_version}_linux_${GH_ARCH}.deb" "$gh_digest_file" || { cat "$gh_digest_file" >&2; echo "FAIL gh-retry: saved digest not bound to filename" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
log2="$WORK/gh-retry-offline.log"
run_prepare "$repo" "$log2" TMPDIR="$repo/.tmp" GH_VERSION="$gh_new_version" \
    FAKE_CURL_LOG="$WORK/gh-retry-offline.curl.log" FAKE_CURL_FAIL_ALL=1 || {
    cat "$log2" >&2
    echo "FAIL gh-retry: offline second run with saved digest failed" >&2
    exit 1
}
[ ! -e "$WORK/gh-retry-offline.curl.log" ] || { cat "$WORK/gh-retry-offline.curl.log" >&2; echo "FAIL gh-retry: saved digest run used the network" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/gh-mismatch"
make_repo "$repo"
gh_old="$repo/offline/gh/gh_${gh_default}_linux_${GH_ARCH}.deb"
mkdir -p "$repo/.tmp"
log="$WORK/gh-mismatch.log"
if run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" GH_VERSION="$gh_new_version" \
    FAKE_GH_SHA="$gh_new_body_sha" FAKE_GH_DOWNLOAD_BODY="tampered-gh-deb"; then
    cat "$log" >&2
    echo "FAIL gh-mismatch: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'gh \.deb checksum mismatch' "$log" || { cat "$log" >&2; echo "FAIL gh-mismatch: checksum error missing" >&2; exit 1; }
grep -q "$gh_new_body_sha" "$log" || { cat "$log" >&2; echo "FAIL gh-mismatch: expected checksum missing" >&2; exit 1; }
[ ! -e "$repo/offline/gh/gh_${gh_new_version}_linux_${GH_ARCH}.deb" ] || { cat "$log" >&2; echo "FAIL gh-mismatch: partial .deb left at final path" >&2; exit 1; }
[ ! -e "$repo/offline/gh/.gh-${gh_new_version}-linux-${GH_ARCH}.sha256" ] || { cat "$log" >&2; echo "FAIL gh-mismatch: digest saved for rejected download" >&2; exit 1; }
[ "$(cat "$gh_old")" = "gh-deb" ] || { cat "$log" >&2; echo "FAIL gh-mismatch: older cached .deb was removed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS gh-network: download retried, digest saved atomically, mismatch rejected, cache preserved"

# 6i. Explicit GH_SHA256 covers a custom version offline and backfills a missing
#     version/arch digest for an old cache.
repo="$WORK/gh-explicit"
make_repo "$repo"
mkdir -p "$repo/.tmp"
printf 'new-gh-deb\n' > "$repo/offline/gh/gh_${gh_new_version}_linux_${GH_ARCH}.deb"
gh_explicit_digest="$repo/offline/gh/.gh-${gh_new_version}-linux-${GH_ARCH}.sha256"
rm -f "$gh_explicit_digest"
log="$WORK/gh-explicit.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" GH_VERSION="$gh_new_version" \
    GH_SHA256="$gh_new_body_sha" FAKE_CURL_LOG="$WORK/gh-explicit.curl.log" FAKE_CURL_FAIL_ALL=1 || {
    cat "$log" >&2
    echo "FAIL gh-explicit: explicit digest cache hit failed offline" >&2
    exit 1
}
[ ! -e "$WORK/gh-explicit.curl.log" ] || { cat "$WORK/gh-explicit.curl.log" >&2; echo "FAIL gh-explicit: explicit digest run used the network" >&2; exit 1; }
[ -f "$gh_explicit_digest" ] || { cat "$log" >&2; echo "FAIL gh-explicit: digest file not backfilled" >&2; exit 1; }
grep -q "$gh_new_body_sha" "$gh_explicit_digest" || { cat "$gh_explicit_digest" >&2; echo "FAIL gh-explicit: backfilled digest missing expected hash" >&2; exit 1; }
grep -q "gh_${gh_new_version}_linux_${GH_ARCH}.deb" "$gh_explicit_digest" || { cat "$gh_explicit_digest" >&2; echo "FAIL gh-explicit: backfilled digest not bound to filename" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS gh-explicit: explicit digest validated offline and backfilled cache digest"

repo="$WORK/gh-custom-backfill"
make_repo "$repo"
mkdir -p "$repo/.tmp"
printf 'new-gh-deb\n' > "$repo/offline/gh/gh_${gh_new_version}_linux_${GH_ARCH}.deb"
gh_custom_digest="$repo/offline/gh/.gh-${gh_new_version}-linux-${GH_ARCH}.sha256"
rm -f "$gh_custom_digest"
log="$WORK/gh-custom-backfill.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" GH_VERSION="$gh_new_version" \
    FAKE_GH_SHA="$gh_new_body_sha" FAKE_CURL_LOG="$WORK/gh-custom-backfill.curl.log" || {
    cat "$log" >&2
    echo "FAIL gh-custom-backfill: cached custom version failed checksum-list validation" >&2
    exit 1
}
grep -q "gh_${gh_new_version}_checksums.txt" "$WORK/gh-custom-backfill.curl.log" || { cat "$WORK/gh-custom-backfill.curl.log" >&2; echo "FAIL gh-custom-backfill: official checksum list not fetched" >&2; exit 1; }
if grep -q "gh_${gh_new_version}_linux_${GH_ARCH}.deb" "$WORK/gh-custom-backfill.curl.log"; then
    cat "$WORK/gh-custom-backfill.curl.log" >&2
    echo "FAIL gh-custom-backfill: verified cached .deb was downloaded again" >&2
    exit 1
fi
[ -f "$gh_custom_digest" ] || { cat "$log" >&2; echo "FAIL gh-custom-backfill: verified cache digest not saved" >&2; exit 1; }
grep -q "$gh_new_body_sha" "$gh_custom_digest" || { echo "FAIL gh-custom-backfill: saved digest mismatch" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
log2="$WORK/gh-custom-backfill-offline.log"
run_prepare "$repo" "$log2" TMPDIR="$repo/.tmp" GH_VERSION="$gh_new_version" \
    FAKE_CURL_LOG="$WORK/gh-custom-backfill-offline.curl.log" FAKE_CURL_FAIL_ALL=1 || {
    cat "$log2" >&2
    echo "FAIL gh-custom-backfill: offline run after backfill failed" >&2
    exit 1
}
[ ! -e "$WORK/gh-custom-backfill-offline.curl.log" ] || { cat "$WORK/gh-custom-backfill-offline.curl.log" >&2; echo "FAIL gh-custom-backfill: backfilled digest still needed network" >&2; exit 1; }

repo="$WORK/gh-invalid-digest"
make_repo "$repo"
mkdir -p "$repo/.tmp"
log="$WORK/gh-invalid-digest.log"
if run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" GH_VERSION="$gh_new_version" \
    GH_SHA256="not-a-sha256" FAKE_CURL_LOG="$WORK/gh-invalid-digest.curl.log" FAKE_CURL_FAIL_ALL=1; then
    cat "$log" >&2
    echo "FAIL gh-invalid-digest: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'GH_SHA256 must be a 64-character' "$log" || { cat "$log" >&2; echo "FAIL gh-invalid-digest: explicit digest validation message missing" >&2; exit 1; }
[ ! -e "$WORK/gh-invalid-digest.curl.log" ] || { cat "$WORK/gh-invalid-digest.curl.log" >&2; echo "FAIL gh-invalid-digest: invalid digest still hit network" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS gh-custom-backfill: missing custom digest validated via official list then offline"

# 6j. Offline cache hit: all validated caches succeed with network disabled,
#     and a locked default gh cache missing its digest backfills it locally.
repo="$WORK/offline-cache"
make_repo "$repo"
mkdir -p "$repo/.tmp"
rm -f "$repo/offline/gh/.gh-${GH_VERSION}-linux-${GH_ARCH}.sha256"
before_node="$(SHA256 "$repo/offline/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz")"
before_gh="$(SHA256 "$repo/offline/gh/gh_${GH_VERSION}_linux_${GH_ARCH}.deb")"
before_debs="$(cat "$repo/offline/debs/.packages.sha256")"
log="$WORK/offline-cache.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_CURL_LOG="$WORK/offline-cache.curl.log" FAKE_CURL_FAIL_ALL=1 \
    FAKE_DOCKER_LOG="$WORK/offline-cache.docker.log" || {
    cat "$log" >&2
    echo "FAIL offline-cache: prepare failed with network disabled" >&2
    exit 1
}
[ ! -e "$WORK/offline-cache.curl.log" ] || { cat "$WORK/offline-cache.curl.log" >&2; echo "FAIL offline-cache: cache hit invoked curl" >&2; exit 1; }
if [ -f "$WORK/offline-cache.docker.log" ] && grep -q '^docker run' "$WORK/offline-cache.docker.log"; then
    cat "$WORK/offline-cache.docker.log" >&2
    echo "FAIL offline-cache: cache hit invoked a container" >&2
    exit 1
fi
[ "$(SHA256 "$repo/offline/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz")" = "$before_node" ] || { echo "FAIL offline-cache: Node cache changed" >&2; exit 1; }
[ "$(SHA256 "$repo/offline/gh/gh_${GH_VERSION}_linux_${GH_ARCH}.deb")" = "$before_gh" ] || { echo "FAIL offline-cache: gh cache changed" >&2; exit 1; }
[ "$(cat "$repo/offline/debs/.packages.sha256")" = "$before_debs" ] || { echo "FAIL offline-cache: apt stamp changed" >&2; exit 1; }
[ -f "$repo/offline/gh/.gh-${GH_VERSION}-linux-${GH_ARCH}.sha256" ] || { cat "$log" >&2; echo "FAIL offline-cache: locked gh cache digest not backfilled" >&2; exit 1; }
grep -q "$before_gh" "$repo/offline/gh/.gh-${GH_VERSION}-linux-${GH_ARCH}.sha256" || { echo "FAIL offline-cache: backfilled locked gh digest wrong" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS offline-cache: cache hit succeeds without network and backfills gh digest"

# 6k. npm staging: retry config is passed, transient failure recovers, success
#     replaces the old prefix with a verified stamp; persistent failure or a
#     missing required CLI preserves the old prefix and stamp.
repo="$WORK/npm-retry"
make_repo "$repo"
printf 'old-stamp\n' > "$repo/offline/npm-global/.multica-npm.sha256"
printf 'old-marker\n' > "$repo/offline/npm-global/old-marker"
mkdir -p "$WORK/npm-retry-state"
log="$WORK/npm-retry.log"
run_prepare "$repo" "$log" \
    FAKE_NPM_LOG="$WORK/npm-retry.npm.log" \
    FAKE_NPM_STATE_DIR="$WORK/npm-retry-state" FAKE_NPM_FAIL_TIMES=1 || {
    cat "$log" >&2
    echo "FAIL npm-retry: prepare failed after transient npm failure" >&2
    exit 1
}
grep -q 'install npm CLIs.*retrying' "$log" || { cat "$log" >&2; echo "FAIL npm-retry: npm retry warning missing" >&2; exit 1; }
grep -q -- '--fetch-retries=5' "$WORK/npm-retry.npm.log" || { cat "$WORK/npm-retry.npm.log" >&2; echo "FAIL npm-retry: npm fetch retries config missing" >&2; exit 1; }
grep -q -- '--fetch-retry-mintimeout=' "$WORK/npm-retry.npm.log" || { cat "$WORK/npm-retry.npm.log" >&2; echo "FAIL npm-retry: npm retry min timeout missing" >&2; exit 1; }
grep -q -- '--fetch-timeout=' "$WORK/npm-retry.npm.log" || { cat "$WORK/npm-retry.npm.log" >&2; echo "FAIL npm-retry: npm fetch timeout missing" >&2; exit 1; }
for bin in claude codex dsh pnpm; do
    [ -x "$repo/offline/npm-global/bin/$bin" ] || { cat "$log" >&2; echo "FAIL npm-retry: required CLI $bin missing after install" >&2; exit 1; }
done
[ ! -e "$repo/offline/npm-global/old-marker" ] || { cat "$log" >&2; echo "FAIL npm-retry: old prefix marker survived replacement" >&2; exit 1; }
[ "$(cat "$repo/offline/npm-global/.multica-npm.sha256")" = "$(npm_stamp_hash)" ] || { echo "FAIL npm-retry: npm stamp mismatch" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS npm-retry: transient failure recovered and verified prefix replaced"

repo="$WORK/npm-fail"
make_repo "$repo"
printf 'old-stamp\n' > "$repo/offline/npm-global/.multica-npm.sha256"
printf 'old-marker\n' > "$repo/offline/npm-global/old-marker"
old_claude_copy="$repo/offline/npm-global/bin/claude"
old_claude_sha="$(SHA256 "$old_claude_copy")"
mkdir -p "$WORK/npm-fail-state"
log="$WORK/npm-fail.log"
if run_prepare "$repo" "$log" \
    FAKE_NPM_STATE_DIR="$WORK/npm-fail-state" FAKE_NPM_FAIL_ALWAYS=1; then
    cat "$log" >&2
    echo "FAIL npm-fail: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Could not install npm CLIs' "$log" || { cat "$log" >&2; echo "FAIL npm-fail: explicit npm error missing" >&2; exit 1; }
grep -q 'failed after 4 attempt(s)' "$log" || { cat "$log" >&2; echo "FAIL npm-fail: retry exhaustion message missing" >&2; exit 1; }
[ -f "$repo/offline/npm-global/old-marker" ] || { cat "$log" >&2; echo "FAIL npm-fail: old prefix was removed" >&2; exit 1; }
[ "$(cat "$repo/offline/npm-global/.multica-npm.sha256")" = "old-stamp" ] || { echo "FAIL npm-fail: old stamp changed" >&2; exit 1; }
[ "$(SHA256 "$old_claude_copy")" = "$old_claude_sha" ] || { echo "FAIL npm-fail: old CLI changed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/npm-missing-bin"
make_repo "$repo"
printf 'old-stamp\n' > "$repo/offline/npm-global/.multica-npm.sha256"
printf 'old-marker\n' > "$repo/offline/npm-global/old-marker"
log="$WORK/npm-missing-bin.log"
if run_prepare "$repo" "$log" FAKE_NPM_MISSING_BIN=codex; then
    cat "$log" >&2
    echo "FAIL npm-missing-bin: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'missing required CLI bin/codex' "$log" || { cat "$log" >&2; echo "FAIL npm-missing-bin: missing CLI reason absent" >&2; exit 1; }
grep -q 'Could not install npm CLIs' "$log" || { cat "$log" >&2; echo "FAIL npm-missing-bin: explicit npm error missing" >&2; exit 1; }
[ -f "$repo/offline/npm-global/old-marker" ] || { cat "$log" >&2; echo "FAIL npm-missing-bin: old prefix was removed" >&2; exit 1; }
[ "$(cat "$repo/offline/npm-global/.multica-npm.sha256")" = "old-stamp" ] || { echo "FAIL npm-missing-bin: old stamp changed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS npm-fail: persistent failure and missing CLI preserve old prefix and stamp"

# 6l. apt staging: Acquire::Retries configured, transient container failure
#     recovers, complete set with stamp replaces old cache; persistent failure
#     or incomplete/empty set preserves old debs and stamp.
repo="$WORK/apt-retry"
make_repo "$repo"
printf 'old-stamp\n' > "$repo/offline/debs/.packages.sha256"
printf 'old-marker\n' > "$repo/offline/debs/old-marker.deb"
mkdir -p "$WORK/apt-retry-state"
log="$WORK/apt-retry.log"
run_prepare "$repo" "$log" \
    FAKE_DOCKER_LOG="$WORK/apt-retry.docker.log" \
    FAKE_APT_STATE_DIR="$WORK/apt-retry-state" \
    FAKE_APT_FAIL_TIMES=1 FAKE_APT_FAIL_PARTIAL=1 || {
    cat "$log" >&2
    echo "FAIL apt-retry: prepare failed after transient apt failure" >&2
    exit 1
}
grep -q 'download .deb packages.*retrying' "$log" || { cat "$log" >&2; echo "FAIL apt-retry: apt retry warning missing" >&2; exit 1; }
grep -q 'Acquire::Retries' "$WORK/apt-retry.docker.log" || { cat "$WORK/apt-retry.docker.log" >&2; echo "FAIL apt-retry: Acquire::Retries config missing" >&2; exit 1; }
grep -q 'apt-get update' "$WORK/apt-retry.docker.log" || { cat "$WORK/apt-retry.docker.log" >&2; echo "FAIL apt-retry: apt-get update step missing" >&2; exit 1; }
grep -q 'Dir::Cache::archives=/debs' "$WORK/apt-retry.docker.log" || { cat "$WORK/apt-retry.docker.log" >&2; echo "FAIL apt-retry: apt archives dir missing" >&2; exit 1; }
[ ! -e "$repo/offline/debs/old-marker.deb" ] || { cat "$log" >&2; echo "FAIL apt-retry: old package dir marker survived replacement" >&2; exit 1; }
[ ! -e "$repo/offline/debs/partial-001.deb" ] || { cat "$log" >&2; echo "FAIL apt-retry: partial failed-attempt deb survived" >&2; exit 1; }
[ "$(find "$repo/offline/debs" -maxdepth 1 -name 'new-*.deb' | wc -l | tr -d ' ')" = "100" ] || { cat "$log" >&2; echo "FAIL apt-retry: new package set not installed" >&2; exit 1; }
[ "$(cat "$repo/offline/debs/.packages.sha256")" = "$(SHA256 "$repo/scripts/packages.txt")" ] || { echo "FAIL apt-retry: apt stamp mismatch" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS apt-retry: transient failure recovered and complete package set replaced"

repo="$WORK/apt-fail"
make_repo "$repo"
printf 'old-stamp\n' > "$repo/offline/debs/.packages.sha256"
printf 'old-marker\n' > "$repo/offline/debs/old-marker.deb"
mkdir -p "$WORK/apt-fail-state"
log="$WORK/apt-fail.log"
if run_prepare "$repo" "$log" \
    FAKE_APT_STATE_DIR="$WORK/apt-fail-state" FAKE_APT_FAIL_ALWAYS=1; then
    cat "$log" >&2
    echo "FAIL apt-fail: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Could not download .deb packages' "$log" || { cat "$log" >&2; echo "FAIL apt-fail: explicit apt error missing" >&2; exit 1; }
grep -q 'failed after 4 attempt(s)' "$log" || { cat "$log" >&2; echo "FAIL apt-fail: retry exhaustion message missing" >&2; exit 1; }
[ -f "$repo/offline/debs/old-marker.deb" ] || { cat "$log" >&2; echo "FAIL apt-fail: old package dir changed" >&2; exit 1; }
[ "$(find "$repo/offline/debs" -maxdepth 1 -name 'pkg-*.deb' | wc -l | tr -d ' ')" = "100" ] || { cat "$log" >&2; echo "FAIL apt-fail: old package set changed" >&2; exit 1; }
[ "$(cat "$repo/offline/debs/.packages.sha256")" = "old-stamp" ] || { echo "FAIL apt-fail: old stamp changed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/apt-short"
make_repo "$repo"
printf 'old-stamp\n' > "$repo/offline/debs/.packages.sha256"
printf 'old-marker\n' > "$repo/offline/debs/old-marker.deb"
log="$WORK/apt-short.log"
if run_prepare "$repo" "$log" FAKE_APT_COUNT=10; then
    cat "$log" >&2
    echo "FAIL apt-short: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Only 10 \.deb files downloaded' "$log" || { cat "$log" >&2; echo "FAIL apt-short: incomplete package set error missing" >&2; exit 1; }
[ -f "$repo/offline/debs/old-marker.deb" ] || { cat "$log" >&2; echo "FAIL apt-short: old package dir changed" >&2; exit 1; }
[ "$(cat "$repo/offline/debs/.packages.sha256")" = "old-stamp" ] || { echo "FAIL apt-short: old stamp changed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/apt-empty"
make_repo "$repo"
printf 'old-stamp\n' > "$repo/offline/debs/.packages.sha256"
printf 'old-marker\n' > "$repo/offline/debs/old-marker.deb"
log="$WORK/apt-empty.log"
if run_prepare "$repo" "$log" FAKE_APT_EMPTY_DEB=1; then
    cat "$log" >&2
    echo "FAIL apt-empty: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'empty file' "$log" || { cat "$log" >&2; echo "FAIL apt-empty: empty package error missing" >&2; exit 1; }
[ -f "$repo/offline/debs/old-marker.deb" ] || { cat "$log" >&2; echo "FAIL apt-empty: old package dir changed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS apt-fail: persistent and incomplete downloads preserve old debs and stamp"

# 7. Second-failure restore path: cleanup errors and unverified restores must not
#    embed the backup inside a leftover vendor directory or claim success.
run_restore_cleanup_case() {
    local name="$1"
    shift
    local repo="$WORK/restore-$name"
    make_repo "$repo"
    seed_old_vendor "$repo"
    local log="$WORK/restore-$name.log"
    if run_prepare "$repo" "$log" FAKE_DOCKER_MODE=success FAKE_MV_FAIL_STAMP=1 "$@"; then
        cat "$log" >&2
        echo "FAIL restore-$name: prepare unexpectedly succeeded" >&2
        return 1
    fi
    local backup_path
    backup_path="$(sed -n 's/.*backup[^:]*: *\(.*vendor-previous[^ ]*\).*/\1/p' "$log" | head -n 1)"
    if [ -z "$backup_path" ] || [ ! -f "$backup_path/modules.txt" ]; then
        cat "$log" >&2
        echo "FAIL restore-$name: output did not report preserved backup location" >&2
        return 1
    fi
    [ "$(cat "$backup_path/modules.txt")" = "old-vendor" ] || { cat "$log" >&2; echo "FAIL restore-$name: backup does not contain old vendor" >&2; return 1; }
    if [ -d "$repo/offline/vendor" ] && find "$repo/offline/vendor" -name '.vendor-previous.*' -print | grep -q .; then
        cat "$log" >&2
        echo "FAIL restore-$name: backup was embedded inside leftover vendor directory" >&2
        return 1
    fi
    return 0
}
run_restore_cleanup_case "rm-fail" FAKE_RM_FAIL_VENDOR=1 || exit 1
run_restore_cleanup_case "rm-noop" FAKE_RM_NOOP_VENDOR=1 || exit 1
run_restore_cleanup_case "mv-noop" FAKE_MV_NOOP_RESTORE=1 || exit 1
grep -q 'still exists after cleanup' "$WORK/restore-rm-noop.log" || { cat "$WORK/restore-rm-noop.log" >&2; echo "FAIL restore-rm-noop: leftover detection message missing" >&2; exit 1; }
grep -q 'restore verification failed' "$WORK/restore-mv-noop.log" || { cat "$WORK/restore-mv-noop.log" >&2; echo "FAIL restore-mv-noop: restore verification message missing" >&2; exit 1; }
echo "PASS restore-cleanup-failure: cleanup errors and silent no-op restores detected"

# 8. git clone for the DSH bundle retries transient failures and reports the
#    URL explicitly on permanent failure.
make_fake_pnpm() {
    local repo="$1"
    cat > "$repo/offline/npm-global/bin/pnpm" <<'PNPM'
#!/usr/bin/env bash
set -euo pipefail
case "${1:-}" in
    pack)
        dest=""
        prev=""
        for arg in "$@"; do
            if [ "$prev" = "--pack-destination" ]; then
                dest="$arg"
            fi
            prev="$arg"
        done
        mkdir -p "$dest"
        printf 'new-bundle-tgz\n' > "$dest/multica-ai-dsh-runtime-1.0.0.tgz"
        ;;
esac
PNPM
    chmod +x "$repo/offline/npm-global/bin/pnpm"
}

repo="$WORK/bundle-clone-retry"
make_repo "$repo"
make_fake_pnpm "$repo"
rm -f "$repo/offline/dsh-bundle/dsh-runtime.tgz"
mkdir -p "$repo/.tmp" "$WORK/bundle-clone-retry-state"
log="$WORK/bundle-clone-retry.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_GIT_STATE_DIR="$WORK/bundle-clone-retry-state" FAKE_GIT_FAIL_TIMES=2 || {
    cat "$log" >&2
    echo "FAIL bundle-clone-retry: prepare failed after transient clone errors" >&2
    exit 1
}
grep -q 'clone DSH runtime bundle from https://github.com/multica-ai/dsh-multica-runtime.git.*retrying' "$log" || { cat "$log" >&2; echo "FAIL bundle-clone-retry: clone retry warning missing" >&2; exit 1; }
[ "$(cat "$repo/offline/dsh-bundle/dsh-runtime.tgz")" = "new-bundle-tgz" ] || { cat "$log" >&2; echo "FAIL bundle-clone-retry: bundle not installed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/bundle-clone-fail"
make_repo "$repo"
make_fake_pnpm "$repo"
rm -f "$repo/offline/dsh-bundle/dsh-runtime.tgz"
mkdir -p "$repo/.tmp" "$WORK/bundle-clone-fail-state"
log="$WORK/bundle-clone-fail.log"
if run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_GIT_STATE_DIR="$WORK/bundle-clone-fail-state" FAKE_GIT_FAIL_ALWAYS=1; then
    cat "$log" >&2
    echo "FAIL bundle-clone-fail: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Could not clone DSH runtime bundle from https://github.com/multica-ai/dsh-multica-runtime.git after retries' "$log" || { cat "$log" >&2; echo "FAIL bundle-clone-fail: explicit clone error missing" >&2; exit 1; }
grep -q 'failed after 4 attempt(s)' "$log" || { cat "$log" >&2; echo "FAIL bundle-clone-fail: retry exhaustion message missing" >&2; exit 1; }
[ ! -e "$repo/offline/dsh-bundle/dsh-runtime.tgz" ] || { cat "$log" >&2; echo "FAIL bundle-clone-fail: partial bundle left behind" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS bundle-clone: git clone retried and explicit errors reported"

# 9. Symlinked cache root or cache parent directories are refused before any
#    cleanup or replacement, so an rm/mv can never escape offline/.
repo="$WORK/symlink-root"
make_repo "$repo"
real_offline="$WORK/symlink-root-real-offline"
mv "$repo/offline" "$real_offline"
ln -s "$real_offline" "$repo/offline"
mkdir -p "$repo/.tmp"
root_node_sha="$(SHA256 "$real_offline/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz")"
root_deb_sha="$(SHA256 "$real_offline/debs/pkg-001.deb")"
root_stamp="$(cat "$real_offline/debs/.packages.sha256")"
log="$WORK/symlink-root.log"
if run_prepare "$repo" "$log" FAKE_CURL_FAIL_ALL=1; then
    cat "$log" >&2
    echo "FAIL symlink-root: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'symbolic link' "$log" || { cat "$log" >&2; echo "FAIL symlink-root: symlink refusal message missing" >&2; exit 1; }
[ "$(SHA256 "$real_offline/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz")" = "$root_node_sha" ] || { cat "$log" >&2; echo "FAIL symlink-root: symlink target Node cache changed" >&2; exit 1; }
[ "$(SHA256 "$real_offline/debs/pkg-001.deb")" = "$root_deb_sha" ] || { cat "$log" >&2; echo "FAIL symlink-root: symlink target deb changed" >&2; exit 1; }
[ "$(cat "$real_offline/debs/.packages.sha256")" = "$root_stamp" ] || { echo "FAIL symlink-root: symlink target apt stamp changed" >&2; exit 1; }
[ -z "$(find "$real_offline" -maxdepth 1 -name '.prepare-stage.*' -print)" ] || { cat "$log" >&2; echo "FAIL symlink-root: staging directory created through symlink" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/symlink-subdir"
make_repo "$repo"
real_debs="$WORK/symlink-subdir-real-debs"
mv "$repo/offline/debs" "$real_debs"
ln -s "$real_debs" "$repo/offline/debs"
sub_deb_sha="$(SHA256 "$real_debs/pkg-001.deb")"
sub_stamp="$(cat "$real_debs/.packages.sha256")"
log="$WORK/symlink-subdir.log"
if run_prepare "$repo" "$log" FAKE_CURL_FAIL_ALL=1; then
    cat "$log" >&2
    echo "FAIL symlink-subdir: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'symbolic link' "$log" || { cat "$log" >&2; echo "FAIL symlink-subdir: symlink refusal message missing" >&2; exit 1; }
[ "$(SHA256 "$real_debs/pkg-001.deb")" = "$sub_deb_sha" ] || { cat "$log" >&2; echo "FAIL symlink-subdir: symlinked deb target changed" >&2; exit 1; }
[ "$(cat "$real_debs/.packages.sha256")" = "$sub_stamp" ] || { echo "FAIL symlink-subdir: symlinked apt stamp changed" >&2; exit 1; }
[ -z "$(find "$repo/offline" -maxdepth 1 -name '.prepare-stage.*' -print)" ] || { cat "$log" >&2; echo "FAIL symlink-subdir: staging directory created despite symlinked cache parent" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS symlink-safety: symlinked cache root and parent directories refused before cleanup"


echo "All prepare tests passed."
