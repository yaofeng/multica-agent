#!/usr/bin/env bash
#
# Download everything the image needs, on the host, before `docker compose build`.
#
# The Dockerfile never touches the network: apt installs local .deb files with
# --network=none, and the CLIs come from the staged tree produced here.
#
# Usage:  ./scripts/prepare.sh [--force]
#
set -euo pipefail

cd "$(dirname "$0")/.."
ROOT="$PWD"
OFFLINE="$ROOT/offline"

# Locked versions shared with Dockerfile, start.sh and tests/verify-image.sh.
# shellcheck disable=SC1091
. "$ROOT/scripts/versions.env"

MULTICA_VERSION="${MULTICA_VERSION:-}"      # empty = resolve the latest release
GH_VERSION="${GH_VERSION:-2.107.0}"         # GitHub CLI release to bundle
NPM_PACKAGES=(
  "@anthropic-ai/claude-code"
  "@openai/codex"
  "@deepseek-ai/dsh"
  pnpm
)
# npm 11 blocks lifecycle scripts unless the packages are allow-listed.
NPM_ALLOW_SCRIPTS="--allow-scripts=@anthropic-ai/claude-code,pnpm,@deepseek-ai/dsh-subprocess-local,koffi,node-pty,protobufjs"
APT_MIRROR="${APT_MIRROR:-https://mirrors.ustc.edu.cn/ubuntu}"
APT_MIRROR_FROM="${APT_MIRROR_FROM:-http://archive.ubuntu.com/ubuntu}"

FORCE=0
[ "${1:-}" = "--force" ] && FORCE=1

info() { printf '\033[1;36m==>\033[0m %s\n' "$*"; }
ok()   { printf '\033[1;32m ✓\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m !\033[0m %s\n' "$*" >&2; }
die()  { printf '\033[1;31m ✗\033[0m %s\n' "$*" >&2; exit 1; }

RETRY_ATTEMPTS="${PREPARE_RETRY_ATTEMPTS:-4}"
RETRY_DELAY="${PREPARE_RETRY_DELAY:-2}"
case "$RETRY_ATTEMPTS" in ''|*[!0-9]*|0) RETRY_ATTEMPTS=4 ;; esac
case "$RETRY_DELAY" in ''|*[!0-9]*) RETRY_DELAY=2 ;; esac

retry() {
    local description="$1"
    shift
    local attempt=1 status=0
    while true; do
        status=0
        "$@" || status=$?
        if [ "$status" -eq 0 ]; then
            return 0
        fi
        if [ "$attempt" -ge "$RETRY_ATTEMPTS" ]; then
            warn "$description failed after ${attempt} attempt(s) (exit ${status})"
            return "$status"
        fi
        warn "$description failed (attempt ${attempt}/${RETRY_ATTEMPTS}, exit ${status}); retrying"
        if [ "$RETRY_DELAY" != 0 ]; then
            sleep "$RETRY_DELAY"
        fi
        attempt=$((attempt + 1))
    done
}

sha256_file() {
    sha256sum "$1" | awk '{print $1}'
}

# Fetches a checksum list with retries and stores the checksum for `filename`
# in CHECKSUM_VALUE. Command substitution is deliberately avoided at call
# sites so a network failure always reaches our explicit die message instead
# of silently tripping `set -e`.
CHECKSUM_VALUE=""
fetch_checksum_value() {
    local description="$1"
    local filename="$2"
    shift 2
    CHECKSUM_VALUE=""
    local tmp url found
    tmp="$(mktemp "${TMPDIR:-/tmp}/multica-checksum.XXXXXX")"
    for url in "$@"; do
        if retry "$description from $url" curl -fsSL -o "$tmp" "$url"; then
            found="$(awk -v f="$filename" '$2==f {print $1; exit}' "$tmp")"
            if [ -n "$found" ]; then
                CHECKSUM_VALUE="$found"
                rm -f "$tmp"
                return 0
            fi
            warn "$description from $url does not list ${filename}"
        fi
    done
    rm -f "$tmp"
    return 1
}

command -v docker >/dev/null || die "docker not found"
docker compose version >/dev/null || die "docker compose not found"
mkdir -p "$OFFLINE/debs" "$OFFLINE/bin" "$OFFLINE/go"

# ---------------------------------------------------------------------------
# 1. Base image (the only pull; build afterwards is fully offline)
# ---------------------------------------------------------------------------
if ! docker image inspect ubuntu:24.04 >/dev/null 2>&1 || [ "$FORCE" = 1 ]; then
    info "Pulling ubuntu:24.04"
    retry "pull ubuntu:24.04" docker pull ubuntu:24.04 \
        || die "Could not pull ubuntu:24.04 after retries; check Docker/network access or preload the image"
else
    ok "ubuntu:24.04 already present"
fi

# ---------------------------------------------------------------------------
# 2. Node.js tarball. The archive is downloaded to a temporary file and only
#    replaces the cache after its checksum matches SHASUMS256.txt. The cached
#    tarball is re-verified on every run.
# ---------------------------------------------------------------------------
NODE_ARCHIVE_NAME="node-${NODE_VERSION}-linux-x64.tar.xz"
NODE_TARBALL="$OFFLINE/${NODE_ARCHIVE_NAME}"
NODE_ARCHIVE_URLS=(
    "https://registry.npmmirror.com/-/binary/node/${NODE_VERSION}/${NODE_ARCHIVE_NAME}"
    "https://nodejs.org/dist/${NODE_VERSION}/${NODE_ARCHIVE_NAME}"
)
NODE_CHECKSUM_URLS=(
    "https://nodejs.org/dist/${NODE_VERSION}/SHASUMS256.txt"
    "https://registry.npmmirror.com/-/binary/node/${NODE_VERSION}/SHASUMS256.txt"
)
if ! fetch_checksum_value "Node checksum list" "$NODE_ARCHIVE_NAME" "${NODE_CHECKSUM_URLS[@]}"; then
    die "Could not obtain the Node checksum list for ${NODE_ARCHIVE_NAME} from ${NODE_CHECKSUM_URLS[*]} after retries; check network/proxy (HTTPS_PROXY/HTTP_PROXY) or manually download the archive to ${NODE_TARBALL} and retry"
fi
NODE_EXPECTED="$CHECKSUM_VALUE"
if [ ! -f "$NODE_TARBALL" ] || [ "$FORCE" = 1 ]; then
    info "Downloading Node ${NODE_VERSION}"
    NODE_TMP="$(mktemp "$OFFLINE/.node-download.XXXXXX")"
    node_downloaded=0
    for url in "${NODE_ARCHIVE_URLS[@]}"; do
        if retry "download Node ${NODE_VERSION} from $url" curl -fsSL -o "$NODE_TMP" "$url"; then
            node_downloaded=1
            break
        fi
    done
    if [ "$node_downloaded" != 1 ]; then
        rm -f "$NODE_TMP"
        die "Could not download Node ${NODE_VERSION} from ${NODE_ARCHIVE_URLS[*]} after retries; check network/proxy (HTTPS_PROXY/HTTP_PROXY) or manually download the archive to ${NODE_TARBALL}"
    fi
    actual="$(sha256_file "$NODE_TMP")"
    if [ "$actual" != "$NODE_EXPECTED" ]; then
        rm -f "$NODE_TMP"
        die "Node tarball checksum mismatch (expected ${NODE_EXPECTED}, got ${actual}) from ${NODE_ARCHIVE_URLS[*]}; keeping any existing cached tarball"
    fi
    if ! mv -f "$NODE_TMP" "$NODE_TARBALL"; then
        rm -f "$NODE_TMP"
        die "Could not install the verified Node tarball at ${NODE_TARBALL}"
    fi
    ok "Node tarball verified"
else
    actual="$(sha256_file "$NODE_TARBALL")"
    if [ "$actual" != "$NODE_EXPECTED" ]; then
        die "Cached Node tarball checksum mismatch (expected ${NODE_EXPECTED}, got ${actual}) for ${NODE_TARBALL}; rerun with --force to redownload"
    fi
    ok "Node tarball already present and verified"
fi

# ---------------------------------------------------------------------------
# 2a. Go toolchain (linux-amd64). The tarball is verified on every run, even
#     when reused from the cache; Dockerfile extracts it only in the build stage.
# ---------------------------------------------------------------------------
GO_TARBALL="$OFFLINE/go/go${GO_VERSION}.linux-amd64.tar.gz"
GO_ARCHIVE_URLS=(
    "https://go.dev/dl/go${GO_VERSION}.linux-amd64.tar.gz"
    "https://mirrors.aliyun.com/golang/go${GO_VERSION}.linux-amd64.tar.gz"
)
if [ ! -f "$GO_TARBALL" ] || [ "$FORCE" = 1 ]; then
    info "Downloading Go ${GO_VERSION} for linux-amd64"
    tmp="$(mktemp)"
    downloaded=0
    for url in "${GO_ARCHIVE_URLS[@]}"; do
        if retry "download Go ${GO_VERSION} from $url" curl -fsSL -o "$tmp" "$url"; then
            downloaded=1
            break
        fi
    done
    if [ "$downloaded" != 1 ]; then
        rm -f "$tmp"
        die "Could not download Go ${GO_VERSION} from ${GO_ARCHIVE_URLS[*]} after retries; check network/proxy (HTTPS_PROXY/HTTP_PROXY) or pre-place the verified tarball at ${GO_TARBALL}"
    fi
    # Verify before replacing the cached tarball so a corrupt download never
    # overwrites a previously verified package.
    downloaded_sha="$(sha256sum "$tmp" | awk '{print $1}')"
    if [ "$downloaded_sha" != "$GO_SHA256" ]; then
        rm -f "$tmp"
        die "Go tarball checksum mismatch (expected ${GO_SHA256}, got ${downloaded_sha}); keeping the existing Go tarball"
    fi
    if ! mv -f "$tmp" "$GO_TARBALL"; then
        rm -f "$tmp"
        die "Could not install the verified Go tarball"
    fi
fi
GO_ACTUAL="$(sha256sum "$GO_TARBALL" | awk '{print $1}')"
if [ "$GO_ACTUAL" != "$GO_SHA256" ]; then
    die "Go tarball checksum mismatch (expected ${GO_SHA256}, got ${GO_ACTUAL}); rerun with --force to redownload"
fi
ok "Go ${GO_VERSION} tarball verified"

# ---------------------------------------------------------------------------
# 2b. Vendor tree for the Go binaries. A throwaway Ubuntu 24.04 container
#     unpacks the toolchain outside the source tree, mounts the system CA and
#     the repository read-only, and writes only offline/vendor. Regenerated
#     when go.mod, go.sum or any Go source changes; --force always regenerates.
# ---------------------------------------------------------------------------
VENDOR_DIR="$OFFLINE/vendor"
VENDOR_STAMP="$OFFLINE/.vendor.sha256"
go_source_hash() {
    (
        cd "$ROOT"
        printf 'go-version=%s\n' "$GO_VERSION"
        find cmd internal -type f -name '*.go' -print0 \
            | LC_ALL=C sort -z \
            | xargs -0 sha256sum
        sha256sum go.mod go.sum
    ) | sha256sum | awk '{print $1}'
}
VENDOR_HASH="$(go_source_hash)"
if [ "$FORCE" = 1 ] || [ ! -f "$VENDOR_DIR/modules.txt" ] \
        || [ "$(cat "$VENDOR_STAMP" 2>/dev/null || true)" != "$VENDOR_HASH" ]; then
    info "Preparing Go module vendor tree"
    # Go 1.27's `go mod vendor` removes its output directory first, which fails
    # if that path is a Linux bind-mount point. Mount a writable temporary
    # parent at /offline and generate /offline/vendor as a child; only replace
    # the cached tree and stamp after the generation and validation succeed.
    VENDOR_TMP="$(mktemp -d "$OFFLINE/.vendor-tmp.XXXXXX")"
    if ! docker run --rm --network host \
        -u "$(id -u):$(id -g)" \
        -e HOME=/tmp/home \
        -e GOTOOLCHAIN=local \
        -e GOPROXY="${GOPROXY:-https://proxy.golang.org|https://goproxy.cn|direct}" \
        -e GOSUMDB="${GOSUMDB:-sum.golang.google.cn}" \
        -v /etc/ssl/certs:/etc/ssl/certs:ro \
        -v "$ROOT:/src:ro" \
        -v "$GO_TARBALL:/tmp/go.tar.gz:ro" \
        -v "$VENDOR_TMP:/offline" \
        ubuntu:24.04 bash -c '
            set -euo pipefail
            mkdir -p /tmp/home /tmp/goroot /tmp/gopath /tmp/gomodcache /tmp/gocache
            tar -xzf /tmp/go.tar.gz -C /tmp/goroot --strip-components=1
            export PATH=/tmp/goroot/bin:$PATH
            export HOME=/tmp/home GOPATH=/tmp/gopath GOMODCACHE=/tmp/gomodcache GOCACHE=/tmp/gocache
            if [ -f /etc/ssl/certs/ca-certificates.crt ]; then
                export SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt
            elif [ -f /etc/ssl/certs/cert.pem ]; then
                export SSL_CERT_FILE=/etc/ssl/certs/cert.pem
            fi
            cd /src
            go version
            go mod download
            go mod verify
            go mod vendor -o /offline/vendor
        '; then
        rm -rf "$VENDOR_TMP"
        die "go mod vendor container failed; keeping the existing vendor cache"
    fi
    if [ ! -f "$VENDOR_TMP/vendor/modules.txt" ]; then
        rm -rf "$VENDOR_TMP"
        die "go mod vendor did not produce modules.txt; keeping the existing vendor cache"
    fi
    VENDOR_STAMP_TMP="$(mktemp "$OFFLINE/.vendor.sha256.tmp.XXXXXX")"
    if ! printf '%s\n' "$VENDOR_HASH" > "$VENDOR_STAMP_TMP"; then
        rm -f "$VENDOR_STAMP_TMP"
        rm -rf "$VENDOR_TMP"
        die "could not write the temporary Go vendor stamp; keeping the existing vendor cache"
    fi
    if [ -d "$VENDOR_STAMP" ] || [ -L "$VENDOR_STAMP" ]; then
        rm -f "$VENDOR_STAMP_TMP"
        rm -rf "$VENDOR_TMP"
        die "Go vendor stamp path $VENDOR_STAMP is not a regular file; keeping the existing vendor cache"
    fi
    VENDOR_BACKUP=""
    if [ -e "$VENDOR_DIR" ] || [ -L "$VENDOR_DIR" ]; then
        VENDOR_BACKUP="$OFFLINE/.vendor-previous.$$"
        if ! mv "$VENDOR_DIR" "$VENDOR_BACKUP"; then
            rm -f "$VENDOR_STAMP_TMP"
            rm -rf "$VENDOR_TMP"
            die "could not move the existing Go vendor cache aside; keeping the existing vendor cache"
        fi
    fi
    restore_vendor_backup() {
        if [ -z "$VENDOR_BACKUP" ]; then
            if [ -e "$VENDOR_DIR" ] || [ -L "$VENDOR_DIR" ]; then
                if ! rm -rf "$VENDOR_DIR"; then
                    printf '\033[1;31m ✗\033[0m could not remove the failed Go vendor directory %s\n' "$VENDOR_DIR" >&2
                    return 1
                fi
            fi
            if [ -e "$VENDOR_DIR" ] || [ -L "$VENDOR_DIR" ]; then
                printf '\033[1;31m ✗\033[0m failed Go vendor directory %s still exists after cleanup\n' "$VENDOR_DIR" >&2
                return 1
            fi
            return 0
        fi
        if [ -e "$VENDOR_DIR" ] || [ -L "$VENDOR_DIR" ]; then
            if ! rm -rf "$VENDOR_DIR"; then
                printf '\033[1;31m ✗\033[0m could not clear failed Go vendor directory %s before restore; backup location: %s\n' "$VENDOR_DIR" "$VENDOR_BACKUP" >&2
                return 1
            fi
        fi
        if [ -e "$VENDOR_DIR" ] || [ -L "$VENDOR_DIR" ]; then
            printf '\033[1;31m ✗\033[0m failed Go vendor directory %s still exists after cleanup; refusing to move backup %s inside it\n' "$VENDOR_DIR" "$VENDOR_BACKUP" >&2
            return 1
        fi
        if ! mv "$VENDOR_BACKUP" "$VENDOR_DIR"; then
            printf '\033[1;31m ✗\033[0m could not restore the previous Go vendor cache; backup location: %s\n' "$VENDOR_BACKUP" >&2
            return 1
        fi
        if [ ! -e "$VENDOR_DIR" ] || [ -e "$VENDOR_BACKUP" ] || [ -L "$VENDOR_BACKUP" ]; then
            printf '\033[1;31m ✗\033[0m restore verification failed for Go vendor cache; backup location: %s\n' "$VENDOR_BACKUP" >&2
            return 1
        fi
        VENDOR_BACKUP=""
        return 0
    }
    fail_vendor_install() {
        local message="$1"
        rm -f "$VENDOR_STAMP_TMP" || true
        rm -rf "$VENDOR_TMP" || true
        if restore_vendor_backup; then
            die "$message; restored the previous Go vendor cache"
        fi
        if [ -n "$VENDOR_BACKUP" ]; then
            die "$message; could not restore the previous Go vendor cache; backup location: $VENDOR_BACKUP"
        fi
        die "$message; could not clean up the failed Go vendor directory"
    }
    if ! mv "$VENDOR_TMP/vendor" "$VENDOR_DIR"; then
        fail_vendor_install "could not install the new Go vendor tree"
    fi
    if ! mv -f "$VENDOR_STAMP_TMP" "$VENDOR_STAMP"; then
        fail_vendor_install "could not atomically replace the Go vendor stamp"
    fi
    rm -rf "$VENDOR_TMP"
    if [ -n "$VENDOR_BACKUP" ]; then
        rm -rf "$VENDOR_BACKUP"
    fi
    ok "Go vendor tree ready ($(du -sh "$VENDOR_DIR" | cut -f1))"
else
    ok "Go vendor tree already present"
fi

# ---------------------------------------------------------------------------
# 3. Global npm CLIs (claude, codex, dsh, pnpm) staged into a prefix tree
# ---------------------------------------------------------------------------
if [ ! -x "$OFFLINE/npm-global/bin/dsh" ] || [ ! -x "$OFFLINE/npm-global/bin/claude" ] || [ "$FORCE" = 1 ]; then
    info "Installing npm CLIs into offline/npm-global (this may take a few minutes)"
    rm -rf "$OFFLINE/npm-global"
    npm install -g --prefix "$OFFLINE/npm-global" --no-audit --no-fund \
        $NPM_ALLOW_SCRIPTS "${NPM_PACKAGES[@]}"
    ok "Staged: $(ls "$OFFLINE/npm-global/bin" | paste -sd' ' -)"
else
    ok "npm CLIs already staged"
fi

# ---------------------------------------------------------------------------
# 4. Multica CLI binary (linux-amd64)
# ---------------------------------------------------------------------------
MULTICA_BIN="$OFFLINE/bin/multica"
if [ ! -x "$MULTICA_BIN" ] || [ "$FORCE" = 1 ]; then
    if [ -z "$MULTICA_VERSION" ]; then
        MULTICA_RELEASE_URL="https://github.com/multica-ai/multica/releases/latest"
        MULTICA_HEADERS="$(mktemp)"
        if ! retry "resolve latest Multica release from $MULTICA_RELEASE_URL" \
            curl -fsSI -o "$MULTICA_HEADERS" "$MULTICA_RELEASE_URL"; then
            rm -f "$MULTICA_HEADERS"
            die "Could not resolve the latest Multica release from ${MULTICA_RELEASE_URL} after retries; set MULTICA_VERSION=<version> or check network/proxy (HTTPS_PROXY/HTTP_PROXY)"
        fi
        MULTICA_VERSION="$(sed -n 's#^[Ll]ocation: .*/tag/v\{0,1\}##p' "$MULTICA_HEADERS" | tr -d '\r\n')" || true
        rm -f "$MULTICA_HEADERS"
        [ -n "$MULTICA_VERSION" ] || die "Could not resolve the latest Multica release from ${MULTICA_RELEASE_URL} (no Location tag); set MULTICA_VERSION=<version>"
    fi
    info "Downloading Multica CLI ${MULTICA_VERSION}"
    MULTICA_URL="https://github.com/multica-ai/multica/releases/download/v${MULTICA_VERSION}/multica-cli-${MULTICA_VERSION}-linux-amd64.tar.gz"
    tmp="$(mktemp -d)"
    trap 'rm -rf "$tmp"' EXIT
    if ! retry "download Multica CLI ${MULTICA_VERSION} from $MULTICA_URL" \
        curl -fsSL -o "$tmp/multica.tar.gz" "$MULTICA_URL"; then
        rm -rf "$tmp"
        trap - EXIT
        die "Could not download Multica CLI ${MULTICA_VERSION} from ${MULTICA_URL} after retries; set MULTICA_VERSION=<version> to try another release or check network/proxy (HTTPS_PROXY/HTTP_PROXY)"
    fi
    if ! tar -xzf "$tmp/multica.tar.gz" -C "$tmp" multica; then
        rm -rf "$tmp"
        trap - EXIT
        die "Could not extract Multica CLI ${MULTICA_VERSION} from ${MULTICA_URL}"
    fi
    if ! install -m 0755 "$tmp/multica" "$MULTICA_BIN"; then
        rm -rf "$tmp"
        trap - EXIT
        die "Could not install Multica CLI ${MULTICA_VERSION} to ${MULTICA_BIN}"
    fi
    rm -rf "$tmp"
    trap - EXIT
    ok "Multica CLI $( "$MULTICA_BIN" version | head -n 1 | awk '{print $2}' )"
else
    ok "Multica CLI already present ($( "$MULTICA_BIN" version | head -n 1 | awk '{print $2}' ))"
fi

# ---------------------------------------------------------------------------
# 4a. GitHub CLI (gh). The official Debian package is downloaded and verified
#     on the host; the Dockerfile installs it locally with apt, so the build
#     stays offline.
# ---------------------------------------------------------------------------
GH_DEB_NAME="gh_${GH_VERSION}_linux_amd64.deb"
GH_DEB="$OFFLINE/gh/${GH_DEB_NAME}"
GH_ARCHIVE_URL="https://github.com/cli/cli/releases/download/v${GH_VERSION}/${GH_DEB_NAME}"
GH_CHECKSUM_URL="https://github.com/cli/cli/releases/download/v${GH_VERSION}/gh_${GH_VERSION}_checksums.txt"
if ! fetch_checksum_value "gh ${GH_VERSION} checksum list" "$GH_DEB_NAME" "$GH_CHECKSUM_URL"; then
    die "Could not obtain the gh ${GH_VERSION} checksum list from ${GH_CHECKSUM_URL} after retries; set GH_VERSION=<version> to try another release or check network/proxy (HTTPS_PROXY/HTTP_PROXY)"
fi
GH_EXPECTED="$CHECKSUM_VALUE"
if [ ! -f "$GH_DEB" ] || [ "$FORCE" = 1 ]; then
    info "Downloading GitHub CLI ${GH_VERSION} (.deb)"
    mkdir -p "$OFFLINE/gh"
    GH_TMP="$(mktemp "$OFFLINE/gh/.gh-download.XXXXXX")"
    if ! retry "download gh ${GH_VERSION} from $GH_ARCHIVE_URL" \
        curl -fsSL -o "$GH_TMP" "$GH_ARCHIVE_URL"; then
        rm -f "$GH_TMP"
        die "Could not download gh ${GH_VERSION} from ${GH_ARCHIVE_URL} after retries; set GH_VERSION=<version> to try another release or check network/proxy (HTTPS_PROXY/HTTP_PROXY)"
    fi
    actual="$(sha256_file "$GH_TMP")"
    if [ "$actual" != "$GH_EXPECTED" ]; then
        rm -f "$GH_TMP"
        die "gh .deb checksum mismatch (expected ${GH_EXPECTED}, got ${actual}) from ${GH_ARCHIVE_URL}; keeping any existing cached .deb"
    fi
    if ! mv -f "$GH_TMP" "$GH_DEB"; then
        rm -f "$GH_TMP"
        die "Could not install the verified gh .deb at ${GH_DEB}"
    fi
    for old_deb in "$OFFLINE"/gh/gh_*.deb; do
        [ "$old_deb" = "$GH_DEB" ] || rm -f "$old_deb"
    done
    rm -f "$OFFLINE"/gh/gh_*.tar.gz "$OFFLINE/bin/gh"
    ok "GitHub CLI .deb verified"
else
    actual="$(sha256_file "$GH_DEB")"
    if [ "$actual" != "$GH_EXPECTED" ]; then
        die "Cached gh .deb checksum mismatch (expected ${GH_EXPECTED}, got ${actual}) for ${GH_DEB} (GH_VERSION=${GH_VERSION}); rerun with --force to redownload"
    fi
    ok "GitHub CLI .deb already present and verified"
fi

# ---------------------------------------------------------------------------
# 4b. DSH Multica runtime bundle. Built on the host from the public repo and
#     baked into the image; the daemon installs it into ~/.dsh/profiles/multica
#     on the first start (MULTICA_DSH_PROFILE_BUNDLE points at it).
# ---------------------------------------------------------------------------
BUNDLE_TGZ="$OFFLINE/dsh-bundle/dsh-runtime.tgz"
DSH_BUNDLE_URL="https://github.com/multica-ai/dsh-multica-runtime.git"
if [ ! -f "$BUNDLE_TGZ" ] || [ "$FORCE" = 1 ]; then
    info "Building DSH runtime bundle"
    mkdir -p "$OFFLINE/dsh-bundle"
    tmp="$(mktemp -d)"
    clone_bundle_repo() {
        rm -rf "$tmp/src"
        git clone --depth 1 "$DSH_BUNDLE_URL" "$tmp/src"
    }
    if ! retry "clone DSH runtime bundle from $DSH_BUNDLE_URL" clone_bundle_repo; then
        rm -rf "$tmp"
        die "Could not clone DSH runtime bundle from ${DSH_BUNDLE_URL} after retries; check network/proxy (HTTPS_PROXY/HTTP_PROXY) and rerun"
    fi
    mkdir -p "$tmp/packed"
    if ! (
        cd "$tmp/src"
        # koffi's build script is a dev-only dependency; pnpm's strict
        # dep-build check would otherwise fail the install.
        "$OFFLINE/npm-global/bin/pnpm" install --frozen-lockfile --config.strict-dep-builds=false
        "$OFFLINE/npm-global/bin/pnpm" build
        "$OFFLINE/npm-global/bin/pnpm" pack --pack-destination "$tmp/packed" >/dev/null
    ); then
        rm -rf "$tmp"
        die "Could not build DSH runtime bundle from ${DSH_BUNDLE_URL}; existing bundle cache preserved"
    fi
    packed="$(find "$tmp/packed" -maxdepth 1 -type f -name 'multica-ai-dsh-runtime-*.tgz' -print -quit)"
    if [ -z "$packed" ] || [ ! -f "$packed" ]; then
        rm -rf "$tmp"
        die "DSH bundle build from ${DSH_BUNDLE_URL} did not produce a .tgz; existing bundle cache preserved"
    fi
    if ! mv -f "$packed" "$BUNDLE_TGZ"; then
        rm -rf "$tmp"
        die "Could not install the DSH runtime bundle at ${BUNDLE_TGZ}"
    fi
    rm -rf "$tmp"
    ok "DSH bundle built ($(du -h "$BUNDLE_TGZ" | cut -f1))"
else
    ok "DSH bundle already present"
fi

# ---------------------------------------------------------------------------
# 5. Ubuntu .deb packages
#
# A throwaway ubuntu:24.04 container resolves the dependency closure against
# the exact base image (not against the host's installed packages) and writes
# the .debs to offline/debs. Host network + host CA certs are used so the
# container can reach the mirror with the host's trust store.
# ---------------------------------------------------------------------------
DEB_COUNT="$(find "$OFFLINE/debs" -maxdepth 1 -name '*.deb' | wc -l)"
# Re-download when packages.txt changed: a stale set would silently omit a new
# package (or keep a removed one) from the image.
PKG_STAMP="$OFFLINE/debs/.packages.sha256"
PKG_HASH="$(sha256sum "$ROOT/scripts/packages.txt" | awk '{print $1}')"
if [ "$DEB_COUNT" -lt 100 ] || [ "$FORCE" = 1 ] || [ "$(cat "$PKG_STAMP" 2>/dev/null || true)" != "$PKG_HASH" ]; then
    info "Downloading .deb packages via ${APT_MIRROR}"
    rm -f "$OFFLINE"/debs/*.deb
    docker run --rm --network host \
        -v /etc/ssl/certs:/etc/ssl/certs:ro \
        -v "$OFFLINE/debs:/debs" \
        -v "$ROOT/scripts/packages.txt:/packages.txt:ro" \
        -e APT_MIRROR="$APT_MIRROR" -e APT_MIRROR_FROM="$APT_MIRROR_FROM" \
        ubuntu:24.04 bash -c '
            set -euo pipefail
            sed -i "s@${APT_MIRROR_FROM}@${APT_MIRROR}@g; s@http://security.ubuntu.com/ubuntu@${APT_MIRROR}@g" \
                /etc/apt/sources.list.d/ubuntu.sources
            apt-get update -qq
            apt-get install -y --no-install-recommends --download-only \
                -o Dir::Cache::archives=/debs $(cat /packages.txt)
            # apt leaves a root/_apt-owned 0700 "partial" dir the host build
            # context cannot read; it is not needed after the download.
            rm -rf /debs/partial
        '
    DEB_COUNT="$(find "$OFFLINE/debs" -maxdepth 1 -name '*.deb' | wc -l)"
    [ "$DEB_COUNT" -ge 100 ] || die "Only ${DEB_COUNT} .deb files downloaded"
    printf '%s\n' "$PKG_HASH" > "$PKG_STAMP"
    ok "${DEB_COUNT} .deb packages ($(du -sh "$OFFLINE/debs" | cut -f1))"
else
    ok "${DEB_COUNT} .deb packages already present"
fi

mkdir -p "$ROOT/data/multica"
# Root-owned leftovers from an earlier compose run would break the login write.
if [ ! -w "$ROOT/data/multica" ]; then
    docker run --rm -v "$ROOT/data:/data" ubuntu:24.04 \
        chown -R "$(id -u):$(id -g)" /data/multica
fi
ok "Offline assets ready ($(du -sh "$OFFLINE" | cut -f1)). Next: docker compose build"