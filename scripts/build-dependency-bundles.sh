#!/usr/bin/env bash
#
# Pack self-contained npm and pnpm package tarballs for offline, root-free
# runtime dependency repair. The standalone release bundles these files under
# deps/{npm,pnpm}.tgz; Web extracts them into the user-writable Harness prefix
# and never needs npm/network/root to repair a missing package manager.
#
# pnpm 12 packs a shell launcher that downloads a native binary on first run
# when the optional native package is absent, so pin the last pure-JS pnpm 10
# release from scripts/versions.env instead of packing the registry's latest.
#
# Usage: scripts/build-dependency-bundles.sh [--output-dir DIR]
set -euo pipefail

die() { echo "build-dependency-bundles: $*" >&2; exit 1; }
info() { echo "build-dependency-bundles: $*"; }

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
OUTPUT_DIR="$ROOT/offline/deps"
while [ $# -gt 0 ]; do
    case "$1" in
        --output-dir) [ $# -ge 2 ] || die "--output-dir requires a value"; OUTPUT_DIR="$2"; shift 2 ;;
        --output-dir=*) OUTPUT_DIR="${1#*=}"; shift ;;
        -h|--help)
            echo "usage: build-dependency-bundles.sh [--output-dir DIR]"
            exit 0 ;;
        *) die "unknown argument: $1" ;;
    esac
done

command -v node >/dev/null 2>&1 || die "node is required to pack/validate dependency bundles"
command -v npm >/dev/null 2>&1 || die "npm is required to pack dependency bundles"

if [ -z "${PNPM_OFFLINE_VERSION:-}" ] && [ -f "$ROOT/scripts/versions.env" ]; then
    # shellcheck disable=SC1091
    . "$ROOT/scripts/versions.env"
fi
PNPM_OFFLINE_VERSION="${PNPM_OFFLINE_VERSION:-10.34.10}"
NPM_OFFLINE_VERSION="${NPM_OFFLINE_VERSION:-$(npm --version)}"
for value in "$NPM_OFFLINE_VERSION" "$PNPM_OFFLINE_VERSION"; do
    case "$value" in
        ''|*[!0-9A-Za-z._-]*) die "invalid npm/pnpm version: $value" ;;
    esac
done

WORK="$(mktemp -d "${TMPDIR:-/tmp}/multica-deps-bundles.XXXXXX")"
trap 'rm -rf "$WORK"' EXIT
mkdir -p "$WORK/npm" "$WORK/pnpm" "$WORK/check"

# npm pack prints a long file listing; keep successful logs quiet and show them
# only when packing fails. Locate the single tarball instead of parsing output.
pack_dependency() {
    local label="$1" spec="$2" dest="$3"
    local log="$WORK/${label}-pack.log"
    if ! npm pack "$spec" --pack-destination "$dest" >"$log" 2>&1; then
        cat "$log" >&2
        die "npm pack $spec failed"
    fi
}
pack_dependency npm "npm@${NPM_OFFLINE_VERSION}" "$WORK/npm"
pack_dependency pnpm "pnpm@${PNPM_OFFLINE_VERSION}" "$WORK/pnpm"
npm_tgz="$(find "$WORK/npm" -maxdepth 1 -type f -name 'npm-*.tgz' -print -quit)"
pnpm_tgz="$(find "$WORK/pnpm" -maxdepth 1 -type f -name 'pnpm-*.tgz' -print -quit)"
[ -s "$npm_tgz" ] || die "npm pack did not produce an npm tarball"
[ -s "$pnpm_tgz" ] || die "npm pack did not produce a pnpm tarball"

validate_bundle() {
    local label="$1" tgz="$2" expected_name="$3" expected_bin="$4"
    local dir="$WORK/check/$label"
    rm -rf "$dir"
    mkdir -p "$dir"
    tar -xzf "$tgz" -C "$dir" package/package.json "$expected_bin" \
        || die "$label tarball is missing package/package.json or $expected_bin"
    node -e '
      const fs = require("fs");
      const pkg = JSON.parse(fs.readFileSync(process.argv[1], "utf8"));
      if (pkg.name !== process.argv[2]) {
        console.error(`package name ${JSON.stringify(pkg.name)} != ${process.argv[2]}`);
        process.exit(1);
      }
      const bin = typeof pkg.bin === "string" ? pkg.bin : (pkg.bin || {})[pkg.name];
      if (!bin) {
        console.error(`package ${pkg.name} has no bin entry ${pkg.name}`);
        process.exit(1);
      }
      console.log(`${pkg.name}@${pkg.version} -> ${bin}`);
    ' "$dir/package/package.json" "$expected_name" || die "$label tarball validation failed"
}

validate_bundle npm "$npm_tgz" npm package/bin/npm-cli.js
validate_bundle pnpm "$pnpm_tgz" pnpm package/bin/pnpm.cjs

mkdir -p "$OUTPUT_DIR"
cp "$npm_tgz" "$OUTPUT_DIR/.npm.tgz.tmp.$$"
mv -f "$OUTPUT_DIR/.npm.tgz.tmp.$$" "$OUTPUT_DIR/npm.tgz"
cp "$pnpm_tgz" "$OUTPUT_DIR/.pnpm.tgz.tmp.$$"
mv -f "$OUTPUT_DIR/.pnpm.tgz.tmp.$$" "$OUTPUT_DIR/pnpm.tgz"
chmod 0644 "$OUTPUT_DIR/npm.tgz" "$OUTPUT_DIR/pnpm.tgz"
info "wrote $OUTPUT_DIR/npm.tgz (npm@${NPM_OFFLINE_VERSION}) and $OUTPUT_DIR/pnpm.tgz (pnpm@${PNPM_OFFLINE_VERSION})"
