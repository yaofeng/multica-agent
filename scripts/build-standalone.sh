#!/usr/bin/env bash
#
# Build the offline linux standalone tarball for the native systemd --user
# deployment. No network access is required when offline/vendor and
# offline/bin/multica are already prepared by scripts/prepare.sh.
set -euo pipefail

die() { echo "build-standalone: $*" >&2; exit 1; }
info() { echo "build-standalone: $*"; }

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
VERSION="${VERSION:-dev}"
ARCH="${ARCH:-amd64}"
OUTPUT_DIR="$ROOT/dist"
OFFLINE_DIR="$ROOT/offline"
WITH_MULTICA="auto"
WITH_DSH_BUNDLE="auto"
WITH_DEPS="auto"
while [ $# -gt 0 ]; do
    case "$1" in
        --version) [ $# -ge 2 ] || die "--version requires a value"; VERSION="$2"; shift 2 ;;
        --version=*) VERSION="${1#*=}"; shift ;;
        --arch) [ $# -ge 2 ] || die "--arch requires a value"; ARCH="$2"; shift 2 ;;
        --arch=*) ARCH="${1#*=}"; shift ;;
        --output-dir) [ $# -ge 2 ] || die "--output-dir requires a value"; OUTPUT_DIR="$2"; shift 2 ;;
        --output-dir=*) OUTPUT_DIR="${1#*=}"; shift ;;
        --offline-dir) [ $# -ge 2 ] || die "--offline-dir requires a value"; OFFLINE_DIR="$2"; shift 2 ;;
        --offline-dir=*) OFFLINE_DIR="${1#*=}"; shift ;;
        --with-multica) WITH_MULTICA=1; shift ;;
        --no-multica) WITH_MULTICA=0; shift ;;
        --with-dsh-bundle) WITH_DSH_BUNDLE=1; shift ;;
        --no-dsh-bundle) WITH_DSH_BUNDLE=0; shift ;;
        --with-deps) WITH_DEPS=1; shift ;;
        --no-deps) WITH_DEPS=0; shift ;;
        -h|--help)
            echo "usage: build-standalone.sh [--version VERSION] [--arch amd64|arm64] [--output-dir DIR] [--offline-dir DIR] [--with-multica|--no-multica] [--with-dsh-bundle|--no-dsh-bundle] [--with-deps|--no-deps]"
            exit 0 ;;
        *) die "unknown argument: $1" ;;
    esac
done
case "$VERSION" in
    ''|*[!0-9A-Za-z._-]*) die "invalid version: $VERSION" ;;
esac
case "$ARCH" in
    amd64|arm64) ;;
    *) die "unsupported arch: $ARCH (expected amd64 or arm64)" ;;
esac
GO_BIN="${GO:-go}"
command -v "$GO_BIN" >/dev/null 2>&1 || die "Go toolchain not found (set GO=/path/to/go)"

WORK="$(mktemp -d "${TMPDIR:-/tmp}/multica-standalone.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT
BUILD_SRC="$ROOT"
VENDOR_DIR=""
if [ -f "$ROOT/vendor/modules.txt" ]; then
    VENDOR_DIR="$ROOT/vendor"
elif [ -f "$OFFLINE_DIR/vendor/modules.txt" ]; then
    VENDOR_DIR="$OFFLINE_DIR/vendor"
    BUILD_SRC="$WORK/src"
    mkdir -p "$BUILD_SRC"
    cp -R "$ROOT/cmd" "$ROOT/internal" "$ROOT/go.mod" "$ROOT/go.sum" "$BUILD_SRC/"
    cp -R "$OFFLINE_DIR/vendor" "$BUILD_SRC/vendor"
fi

BIN_OUT="$WORK/out/runtime-manager"
mkdir -p "$WORK/out"
if [ -n "$VENDOR_DIR" ]; then
    info "building runtime-manager for linux/$ARCH with Go vendor tree"
    (cd "$BUILD_SRC" && CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" "$GO_BIN" build -mod=vendor -trimpath -ldflags "-s -w -X github.com/yaofeng/multica-agent/internal/web.BuildVersion=${VERSION}" -o "$BIN_OUT" ./cmd/runtime-manager)
else
    info "building runtime-manager for linux/$ARCH (no vendor tree found; module cache or network required)"
    (cd "$BUILD_SRC" && CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" "$GO_BIN" build -trimpath -ldflags "-s -w -X github.com/yaofeng/multica-agent/internal/web.BuildVersion=${VERSION}" -o "$BIN_OUT" ./cmd/runtime-manager)
fi

NAME="multica-web-standalone-linux-${ARCH}-${VERSION}"
STAGE="$WORK/stage/$NAME"
mkdir -p "$STAGE/systemd"
cp "$BIN_OUT" "$STAGE/runtime-manager"
chmod 0755 "$STAGE/runtime-manager"
cp "$ROOT/scripts/install-standalone.sh" "$STAGE/install-standalone.sh"
chmod 0755 "$STAGE/install-standalone.sh"
cp "$ROOT/scripts/systemd/multica-web.service" "$STAGE/systemd/multica-web.service"
cp "$ROOT/scripts/systemd/multica-daemon@.service" "$STAGE/systemd/multica-daemon@.service"
chmod 0644 "$STAGE/systemd/"*.service
printf '%s\n' "$VERSION" > "$STAGE/VERSION"
if [ -f "$ROOT/docs/standalone.md" ]; then
    cp "$ROOT/docs/standalone.md" "$STAGE/README.md"
fi

BUNDLED_MULTICA="$OFFLINE_DIR/bin/multica"
if [ "$WITH_MULTICA" = "0" ]; then
    :
elif [ -f "$BUNDLED_MULTICA" ]; then
    if [ "$ARCH" != "amd64" ]; then
        info "skipping bundled linux-amd64 multica CLI for arch $ARCH"
    else
        cp "$BUNDLED_MULTICA" "$STAGE/multica"
        chmod 0755 "$STAGE/multica"
        if [ -f "$OFFLINE_DIR/bin/multica.version" ]; then
            cp "$OFFLINE_DIR/bin/multica.version" "$STAGE/multica.version"
            chmod 0644 "$STAGE/multica.version"
        fi
    fi
elif [ "$WITH_MULTICA" = "1" ]; then
    die "--with-multica requested but $BUNDLED_MULTICA is missing"
else
    info "no offline/bin/multica found; bundle will not include the CLI binary"
fi

BUNDLED_DSH_BUNDLE="$OFFLINE_DIR/dsh-bundle/dsh-runtime.tgz"
if [ "$WITH_DSH_BUNDLE" = "0" ]; then
    :
elif [ -f "$BUNDLED_DSH_BUNDLE" ]; then
    mkdir -p "$STAGE/dsh-bundle"
    cp "$BUNDLED_DSH_BUNDLE" "$STAGE/dsh-bundle/dsh-runtime.tgz"
    chmod 0644 "$STAGE/dsh-bundle/dsh-runtime.tgz"
    info "bundling DSH runtime bundle from $BUNDLED_DSH_BUNDLE"
elif [ "$WITH_DSH_BUNDLE" = "1" ]; then
    die "--with-dsh-bundle requested but $BUNDLED_DSH_BUNDLE is missing (run scripts/prepare.sh or scripts/build-dsh-bundle.sh first)"
else
    info "no offline/dsh-bundle/dsh-runtime.tgz found; standalone package will not include the DSH runtime bundle"
fi

if [ "$WITH_DEPS" = "0" ]; then
    :
else
    MISSING_DEPS=0
    for dep_file in npm.tgz pnpm.tgz; do
        src="$OFFLINE_DIR/deps/$dep_file"
        if [ -f "$src" ]; then
            mkdir -p "$STAGE/deps"
            cp "$src" "$STAGE/deps/$dep_file"
            chmod 0644 "$STAGE/deps/$dep_file"
        else
            MISSING_DEPS=1
        fi
    done
    if [ "$MISSING_DEPS" = "1" ]; then
        if [ "$WITH_DEPS" = "1" ]; then
            die "--with-deps requested but $OFFLINE_DIR/deps/npm.tgz and pnpm.tgz are required (run scripts/prepare.sh or scripts/build-dependency-bundles.sh first)"
        fi
        info "no complete offline/deps bundle found; standalone package will not include offline npm/pnpm repair bundles"
    else
        info "bundling offline npm/pnpm dependency bundles from $OFFLINE_DIR/deps"
    fi
fi

sha256_file() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$1" | awk '{print $1}'
    elif command -v shasum >/dev/null 2>&1; then
        shasum -a 256 "$1" | awk '{print $1}'
    else
        die "no sha256sum or shasum available"
    fi
}
(
    cd "$STAGE"
    : > SHA256SUMS
    for file in runtime-manager install-standalone.sh VERSION systemd/multica-web.service systemd/multica-daemon@.service dsh-bundle/dsh-runtime.tgz deps/npm.tgz deps/pnpm.tgz; do
        [ -f "$file" ] || continue
        printf '%s  %s\n' "$(sha256_file "$file")" "$file" >> SHA256SUMS
    done
    if [ -f multica ]; then
        printf '%s  %s\n' "$(sha256_file multica)" "multica" >> SHA256SUMS
    fi
    if [ -f multica.version ]; then
        printf '%s  %s\n' "$(sha256_file multica.version)" "multica.version" >> SHA256SUMS
    fi
    if [ -f README.md ]; then
        printf '%s  %s\n' "$(sha256_file README.md)" "README.md" >> SHA256SUMS
    fi
)
mkdir -p "$OUTPUT_DIR"
ARCHIVE="$OUTPUT_DIR/${NAME}.tar.gz"
COPYFILE_DISABLE=1 tar -czf "$ARCHIVE" -C "$WORK/stage" "$NAME"
printf '%s  %s\n' "$(sha256_file "$ARCHIVE")" "$(basename "$ARCHIVE")" > "$ARCHIVE.sha256"
info "wrote $ARCHIVE"
info "wrote $ARCHIVE.sha256"
