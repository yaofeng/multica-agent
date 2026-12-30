#!/usr/bin/env bash
#
# Build the @multica-ai/dsh-runtime bundle tgz on a networked build host.
# The same artifact is baked into the Docker image by scripts/prepare.sh and
# shipped inside the standalone Linux release package so a fresh standalone
# host can initialize the multica DSH profile without GitHub or compiler tools.
set -euo pipefail

die() { echo "build-dsh-bundle: $*" >&2; exit 1; }
info() { echo "build-dsh-bundle: $*"; }

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
SOURCE_URL="${DSH_BUNDLE_URL:-https://github.com/multica-ai/dsh-multica-runtime.git}"
OUTPUT_FILE="$ROOT/offline/dsh-bundle/dsh-runtime.tgz"
PNPM_BIN="${PNPM:-}"
FORCE=0
RETRIES="${DSH_BUNDLE_RETRIES:-3}"

while [ $# -gt 0 ]; do
    case "$1" in
        --source-url) [ $# -ge 2 ] || die "--source-url requires a value"; SOURCE_URL="$2"; shift 2 ;;
        --source-url=*) SOURCE_URL="${1#*=}"; shift ;;
        --output-file) [ $# -ge 2 ] || die "--output-file requires a value"; OUTPUT_FILE="$2"; shift 2 ;;
        --output-file=*) OUTPUT_FILE="${1#*=}"; shift ;;
        --pnpm) [ $# -ge 2 ] || die "--pnpm requires a value"; PNPM_BIN="$2"; shift 2 ;;
        --pnpm=*) PNPM_BIN="${1#*=}"; shift ;;
        --force) FORCE=1; shift ;;
        -h|--help)
            echo "usage: build-dsh-bundle.sh [--source-url URL] [--output-file FILE] [--pnpm PATH] [--force]"
            exit 0 ;;
        *) die "unknown argument: $1" ;;
    esac
done

if [ -f "$OUTPUT_FILE" ] && [ "$FORCE" != 1 ]; then
    info "DSH runtime bundle already present at $OUTPUT_FILE"
    exit 0
fi

if [ -z "$PNPM_BIN" ]; then
    if [ -x "$ROOT/offline/npm-global/bin/pnpm" ]; then
        PNPM_BIN="$ROOT/offline/npm-global/bin/pnpm"
    elif command -v pnpm >/dev/null 2>&1; then
        PNPM_BIN="$(command -v pnpm)"
    fi
fi
[ -n "$PNPM_BIN" ] || die "pnpm not found; install pnpm or pass --pnpm /path/to/pnpm"
command -v git >/dev/null 2>&1 || die "git not found"
command -v tar >/dev/null 2>&1 || die "tar not found"

WORK="$(mktemp -d "${TMPDIR:-/tmp}/multica-dsh-bundle.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT
SRC="$WORK/src"
PACKED="$WORK/packed"
mkdir -p "$PACKED"

attempt=1
while :; do
    rm -rf "$SRC"
    if git clone --depth 1 "$SOURCE_URL" "$SRC"; then
        break
    fi
    if [ "$attempt" -ge "$RETRIES" ]; then
        die "could not clone DSH runtime bundle from $SOURCE_URL after $RETRIES attempts"
    fi
    info "clone failed (attempt $attempt/$RETRIES), retrying..."
    attempt=$((attempt + 1))
    sleep 2
done

info "building @multica-ai/dsh-runtime from $SOURCE_URL"
if ! (
    cd "$SRC"
    export npm_config_update_notifier=false
    "$PNPM_BIN" install --frozen-lockfile --config.strict-dep-builds=false
    "$PNPM_BIN" build
    "$PNPM_BIN" pack --pack-destination "$PACKED" >/dev/null
); then
    die "could not build DSH runtime bundle from $SOURCE_URL; existing bundle preserved"
fi

packed="$(find "$PACKED" -maxdepth 1 -type f -name 'multica-ai-dsh-runtime-*.tgz' -print -quit)"
[ -n "$packed" ] && [ -f "$packed" ] || die "build did not produce a multica-ai-dsh-runtime-*.tgz; existing bundle preserved"
manifest="$(tar -xOzf "$packed" package/package.json 2>/dev/null || true)"
printf '%s' "$manifest" | grep -Eq '"name"[[:space:]]*:[[:space:]]*"@multica-ai/dsh-runtime"' \
    || die "built bundle package.json does not declare name @multica-ai/dsh-runtime; existing bundle preserved"

out_dir="$(dirname "$OUTPUT_FILE")"
mkdir -p "$out_dir"
tmp="$out_dir/.dsh-runtime.tgz.tmp.$$"
cleanup_tmp() { rm -f "$tmp"; }
trap 'cleanup_tmp; rm -rf "$WORK"' EXIT
cp "$packed" "$tmp" || { cleanup_tmp; die "could not stage DSH bundle at $OUTPUT_FILE"; }
chmod 0644 "$tmp"
mv -f "$tmp" "$OUTPUT_FILE" || { cleanup_tmp; die "could not install DSH bundle at $OUTPUT_FILE"; }
info "wrote $OUTPUT_FILE"
