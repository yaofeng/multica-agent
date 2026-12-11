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

NODE_VERSION="${NODE_VERSION:-v24.24.0}"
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
die()  { printf '\033[1;31m ✗\033[0m %s\n' "$*" >&2; exit 1; }

command -v docker >/dev/null || die "docker not found"
docker compose version >/dev/null || die "docker compose not found"
mkdir -p "$OFFLINE/debs" "$OFFLINE/bin"

# ---------------------------------------------------------------------------
# 1. Base image (the only pull; build afterwards is fully offline)
# ---------------------------------------------------------------------------
if ! docker image inspect ubuntu:24.04 >/dev/null 2>&1 || [ "$FORCE" = 1 ]; then
    info "Pulling ubuntu:24.04"
    docker pull ubuntu:24.04
else
    ok "ubuntu:24.04 already present"
fi

# ---------------------------------------------------------------------------
# 2. Node.js tarball
# ---------------------------------------------------------------------------
NODE_TARBALL="$OFFLINE/node-${NODE_VERSION}-linux-x64.tar.xz"
if [ ! -f "$NODE_TARBALL" ] || [ "$FORCE" = 1 ]; then
    info "Downloading Node ${NODE_VERSION}"
    curl -fL --retry 3 -o "$NODE_TARBALL" \
        "https://registry.npmmirror.com/-/binary/node/${NODE_VERSION}/node-${NODE_VERSION}-linux-x64.tar.xz"
    expected="$(curl -fsSL --retry 2 "https://nodejs.org/dist/${NODE_VERSION}/SHASUMS256.txt" \
        | awk -v f="node-${NODE_VERSION}-linux-x64.tar.xz" '$2==f {print $1}')"
    if [ -z "$expected" ]; then
        expected="$(curl -fsSL --retry 2 "https://registry.npmmirror.com/-/binary/node/${NODE_VERSION}/SHASUMS256.txt" \
            | awk -v f="node-${NODE_VERSION}-linux-x64.tar.xz" '$2==f {print $1}')"
    fi
    [ -n "$expected" ] || die "Could not obtain the Node checksum list"
    actual="$(sha256sum "$NODE_TARBALL" | awk '{print $1}')"
    [ "$expected" = "$actual" ] || die "Node tarball checksum mismatch"
    ok "Node tarball verified"
else
    ok "Node tarball already present"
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
        MULTICA_VERSION="$(curl -sI https://github.com/multica-ai/multica/releases/latest \
            | sed -n 's#^[Ll]ocation: .*/tag/v\{0,1\}##p' | tr -d '\r\n')"
        [ -n "$MULTICA_VERSION" ] || die "Could not resolve the latest Multica release"
    fi
    info "Downloading Multica CLI ${MULTICA_VERSION}"
    tmp="$(mktemp -d)"
    trap 'rm -rf "$tmp"' EXIT
    curl -fL --retry 3 -o "$tmp/multica.tar.gz" \
        "https://github.com/multica-ai/multica/releases/download/v${MULTICA_VERSION}/multica-cli-${MULTICA_VERSION}-linux-amd64.tar.gz"
    tar -xzf "$tmp/multica.tar.gz" -C "$tmp" multica
    install -m 0755 "$tmp/multica" "$MULTICA_BIN"
    rm -rf "$tmp"
    trap - EXIT
    ok "Multica CLI $( "$MULTICA_BIN" version | head -n 1 | awk '{print $2}' )"
else
    ok "Multica CLI already present ($( "$MULTICA_BIN" version | head -n 1 | awk '{print $2}' ))"
fi

# ---------------------------------------------------------------------------
# 4a. GitHub CLI (gh). Downloaded from the official release on the host; the
#     Dockerfile only copies the binary in, so the build stays offline.
# ---------------------------------------------------------------------------
GH_BIN="$OFFLINE/bin/gh"
if [ ! -x "$GH_BIN" ] || [ "$FORCE" = 1 ]; then
    info "Downloading GitHub CLI ${GH_VERSION}"
    mkdir -p "$OFFLINE/gh"
    GH_TARBALL="$OFFLINE/gh/gh_${GH_VERSION}_linux_amd64.tar.gz"
    curl -fL --retry 3 -o "$GH_TARBALL" \
        "https://github.com/cli/cli/releases/download/v${GH_VERSION}/gh_${GH_VERSION}_linux_amd64.tar.gz"
    expected="$(curl -fsSL --retry 2 "https://github.com/cli/cli/releases/download/v${GH_VERSION}/gh_${GH_VERSION}_checksums.txt" \
        | awk -v f="gh_${GH_VERSION}_linux_amd64.tar.gz" '$2==f {print $1}')"
    [ -n "$expected" ] || die "Could not obtain the gh checksum"
    actual="$(sha256sum "$GH_TARBALL" | awk '{print $1}')"
    [ "$expected" = "$actual" ] || die "gh tarball checksum mismatch"
    tar -xzf "$GH_TARBALL" -C "$OFFLINE/gh" --strip-components=2 \
        "gh_${GH_VERSION}_linux_amd64/bin/gh"
    install -m 0755 "$OFFLINE/gh/gh" "$GH_BIN"
    rm -f "$OFFLINE/gh/gh" "$GH_TARBALL"
    ok "GitHub CLI $( "$GH_BIN" version | head -n 1 | awk '{print $3}' )"
else
    ok "GitHub CLI already present ($( "$GH_BIN" version | head -n 1 | awk '{print $3}' ))"
fi

# ---------------------------------------------------------------------------
# 4b. DSH Multica runtime bundle. Built on the host from the public repo and
#     baked into the image; the daemon installs it into ~/.dsh/profiles/multica
#     on the first start (MULTICA_DSH_PROFILE_BUNDLE points at it).
# ---------------------------------------------------------------------------
BUNDLE_TGZ="$OFFLINE/dsh-bundle/dsh-runtime.tgz"
if [ ! -f "$BUNDLE_TGZ" ] || [ "$FORCE" = 1 ]; then
    info "Building DSH runtime bundle"
    mkdir -p "$OFFLINE/dsh-bundle"
    tmp="$(mktemp -d)"
    rm -f "$OFFLINE"/dsh-bundle/*.tgz
    git clone --depth 1 https://github.com/multica-ai/dsh-multica-runtime.git "$tmp/src"
    (
        cd "$tmp/src"
        # koffi's build script is a dev-only dependency; pnpm's strict
        # dep-build check would otherwise fail the install.
        "$OFFLINE/npm-global/bin/pnpm" install --frozen-lockfile --config.strict-dep-builds=false
        "$OFFLINE/npm-global/bin/pnpm" build
        "$OFFLINE/npm-global/bin/pnpm" pack --pack-destination "$OFFLINE/dsh-bundle" >/dev/null
    )
    mv "$OFFLINE/dsh-bundle"/multica-ai-dsh-runtime-*.tgz "$BUNDLE_TGZ"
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
# package (e.g. python3-yaml) from the image.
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