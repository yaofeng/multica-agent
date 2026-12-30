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

# Capture custom gh and Multica CLI overrides before sourcing the defaults
# pinned by scripts/versions.env; the gh default architecture is always pinned.
GH_VERSION_ENV="${GH_VERSION:-}"
GH_SHA256_ENV="${GH_SHA256:-}"
MULTICA_VERSION_ENV="${MULTICA_VERSION:-}"

cd "$(dirname "$0")/.."
ROOT="$PWD"
OFFLINE="$ROOT/offline"

# Locked versions shared with Dockerfile, start.sh and tests/verify-image.sh.
# shellcheck disable=SC1091
. "$ROOT/scripts/versions.env"

GH_VERSION_LOCKED="$GH_VERSION"
GH_ARCH_LOCKED="$GH_ARCH"
GH_SHA256_LOCKED="$GH_SHA256"
if [ -n "$GH_VERSION_ENV" ]; then
    GH_VERSION="$GH_VERSION_ENV"
fi
GH_ARCH="$GH_ARCH_LOCKED"

MULTICA_VERSION_DEFAULT="$MULTICA_VERSION"
if [ -n "$MULTICA_VERSION_ENV" ]; then
    MULTICA_VERSION="$MULTICA_VERSION_ENV"
fi

info() { printf '\033[1;36m==>\033[0m %s\n' "$*"; }
ok()   { printf '\033[1;32m ✓\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m !\033[0m %s\n' "$*" >&2; }
die()  { printf '\033[1;31m ✗\033[0m %s\n' "$*" >&2; exit 1; }
normalize_sha256() { printf '%s' "$1" | tr 'A-F' 'a-f'; }
sha256_is_valid() {
    case "$1" in *[!0-9a-f]*) return 1 ;; esac
    [ "${#1}" -eq 64 ]
}
require_uint() {
    case "$2" in ''|*[!0-9]*) die "$1 must be a non-negative integer (got '$2')" ;; esac
}

NODE_SHA256="$(normalize_sha256 "$NODE_SHA256")"
GO_SHA256="$(normalize_sha256 "$GO_SHA256")"
GH_SHA256_LOCKED="$(normalize_sha256 "$GH_SHA256_LOCKED")"
sha256_is_valid "$NODE_SHA256" || die "NODE_SHA256 in scripts/versions.env is not a valid SHA-256"
sha256_is_valid "$GO_SHA256" || die "GO_SHA256 in scripts/versions.env is not a valid SHA-256"
sha256_is_valid "$GH_SHA256_LOCKED" || die "GH_SHA256 in scripts/versions.env is not a valid SHA-256"
case "$NODE_ARCH" in ''|*[!0-9A-Za-z_-]*) die "Invalid NODE_ARCH in scripts/versions.env" ;; esac
case "$GO_ARCH" in ''|*[!0-9A-Za-z_-]*) die "Invalid GO_ARCH in scripts/versions.env" ;; esac
case "$GH_ARCH" in ''|*[!0-9A-Za-z_-]*) die "Invalid GH_ARCH in scripts/versions.env" ;; esac
case "$GH_VERSION" in ''|*[!0-9A-Za-z._-]*) die "Invalid GH_VERSION '${GH_VERSION}'" ;; esac
case "$MULTICA_VERSION_DEFAULT" in ''|*[!0-9A-Za-z._-]*)
    die "MULTICA_VERSION in scripts/versions.env is missing or invalid (got '${MULTICA_VERSION_DEFAULT}')"
;; esac
case "$MULTICA_VERSION" in ''|*[!0-9A-Za-z._-]*) die "Invalid MULTICA_VERSION '${MULTICA_VERSION}'" ;; esac
case "$CLAUDE_CODE_VERSION" in ''|*[!0-9A-Za-z._-]*)
    die "CLAUDE_CODE_VERSION in scripts/versions.env is missing or invalid (got '${CLAUDE_CODE_VERSION}')"
;; esac
case "$DSH_VERSION" in ''|*[!0-9A-Za-z._-]*)
    die "DSH_VERSION in scripts/versions.env is missing or invalid (got '${DSH_VERSION}')"
;; esac

# Validate MULTICA_EXEC_CHECK early so a typo fails before any download or
# build work. Values are case-sensitive: auto, require, or skip.
MULTICA_EXEC_CHECK="${MULTICA_EXEC_CHECK:-auto}"
case "$MULTICA_EXEC_CHECK" in
    auto|require|skip) ;;
    *)
        die "Invalid MULTICA_EXEC_CHECK=${MULTICA_EXEC_CHECK}; expected auto, require, or skip"
        ;;
esac

GH_EXPLICIT_SHA256=""
if [ -n "$GH_SHA256_ENV" ]; then
    GH_EXPLICIT_SHA256="$(normalize_sha256 "$GH_SHA256_ENV")"
    sha256_is_valid "$GH_EXPLICIT_SHA256" \
        || die "GH_SHA256 must be a 64-character hexadecimal SHA-256 digest (got '${GH_SHA256_ENV}')"
fi

NPM_PACKAGES=(
  "@anthropic-ai/claude-code@${CLAUDE_CODE_VERSION}"
  "@openai/codex"
  "@deepseek-ai/dsh@${DSH_VERSION}"
  pnpm
)
# npm 11 blocks lifecycle scripts unless the packages are allow-listed.
NPM_ALLOW_SCRIPTS="--allow-scripts=@anthropic-ai/claude-code,pnpm,@deepseek-ai/dsh-subprocess-local,koffi,node-pty,protobufjs"
# CLIs copied into the runtime image by Dockerfile.
NPM_REQUIRED_BINS=(claude codex dsh pnpm)
NPM_FETCH_RETRIES="${NPM_FETCH_RETRIES:-5}"
NPM_FETCH_RETRY_MINTIMEOUT="${NPM_FETCH_RETRY_MINTIMEOUT:-10000}"
NPM_FETCH_RETRY_MAXTIMEOUT="${NPM_FETCH_RETRY_MAXTIMEOUT:-60000}"
NPM_FETCH_TIMEOUT="${NPM_FETCH_TIMEOUT:-600000}"
APT_MIRROR="${APT_MIRROR:-https://mirrors.ustc.edu.cn/ubuntu}"
APT_MIRROR_FROM="${APT_MIRROR_FROM:-http://archive.ubuntu.com/ubuntu}"
APT_RETRIES="${APT_RETRIES:-5}"
APT_TIMEOUT="${APT_TIMEOUT:-30}"
CURL_CONNECT_TIMEOUT="${CURL_CONNECT_TIMEOUT:-15}"
CURL_METADATA_MAX_TIME="${CURL_METADATA_MAX_TIME:-60}"
CURL_LOW_SPEED_LIMIT="${CURL_LOW_SPEED_LIMIT:-1024}"
CURL_LOW_SPEED_TIME="${CURL_LOW_SPEED_TIME:-60}"
require_uint NPM_FETCH_RETRIES "$NPM_FETCH_RETRIES"
require_uint NPM_FETCH_RETRY_MINTIMEOUT "$NPM_FETCH_RETRY_MINTIMEOUT"
require_uint NPM_FETCH_RETRY_MAXTIMEOUT "$NPM_FETCH_RETRY_MAXTIMEOUT"
require_uint NPM_FETCH_TIMEOUT "$NPM_FETCH_TIMEOUT"
require_uint APT_RETRIES "$APT_RETRIES"
require_uint APT_TIMEOUT "$APT_TIMEOUT"
require_uint CURL_CONNECT_TIMEOUT "$CURL_CONNECT_TIMEOUT"
require_uint CURL_METADATA_MAX_TIME "$CURL_METADATA_MAX_TIME"
require_uint CURL_LOW_SPEED_LIMIT "$CURL_LOW_SPEED_LIMIT"
require_uint CURL_LOW_SPEED_TIME "$CURL_LOW_SPEED_TIME"
CURL_FETCH_ARGS=(--max-time "$CURL_METADATA_MAX_TIME")
CURL_DOWNLOAD_ARGS=(--speed-limit "$CURL_LOW_SPEED_LIMIT" --speed-time "$CURL_LOW_SPEED_TIME")

FORCE=0
[ "${1:-}" = "--force" ] && FORCE=1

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

# Print the version reported by a staged Multica CLI binary. Exit status 0 with
# a version on stdout means it executed and reported a usable version; 126/127
# means this host cannot execute the binary (missing interpreter/loader, wrong
# architecture, or similar); any other non-zero status means it executed (or
# the probe failed) but did not report a usable version. Callers may fall back
# to the digest-verified stamp only for 126/127.
multica_bin_version() {
    local bin="$1" raw status=0 version
    raw="$("$bin" --version 2>/dev/null)" || status=$?
    if [ "$status" -ne 0 ]; then
        case "$status" in
            126|127) return "$status" ;;
            *) return 1 ;;
        esac
    fi
    version="$(printf '%s\n' "$raw" | awk 'NR == 1 { sub(/\r$/, "", $2); print $2 }')" || return 1
    [ -n "$version" ] || return 1
    printf '%s\n' "$version"
}

# Print the version recorded in the staged Multica CLI version stamp, or return
# non-zero when the stamp is missing, unreadable, malformed, or not bound to
# the staged binary's SHA-256. The stamp is two lines: the version, then the
# lowercase SHA-256 digest of the staged binary. It is trusted only when this
# host cannot execute the staged linux-amd64 binary.
multica_stamp_version() {
    local stamp="$1" binary="$2" line1 line2 version digest actual_digest line_count
    [ -f "$stamp" ] && [ ! -L "$stamp" ] || return 1
    [ -f "$binary" ] && [ ! -L "$binary" ] || return 1
    line_count="$(wc -l < "$stamp" 2>/dev/null | tr -d '[:space:]')" || return 1
    [ "$line_count" = "2" ] || return 1
    line1="$(sed -n '1p' "$stamp" 2>/dev/null)" || return 1
    line2="$(sed -n '2p' "$stamp" 2>/dev/null)" || return 1
    version="$(printf '%s' "$line1" | tr -d '\r')"
    digest="$(printf '%s' "$line2" | tr -d '\r')"
    case "$version" in
        ''|*[[:space:]]*) return 1 ;;
    esac
    case "$digest" in
        ''|*[!0-9a-f]*) return 1 ;;
    esac
    [ "${#digest}" -eq 64 ] || return 1
    actual_digest="$(sha256_file "$binary")" || return 1
    [ "$digest" = "$actual_digest" ] || return 1
    printf '%s\n' "$version"
}

# Refuse a symlinked cache root or symlinked cache parent before any cleanup or
# replacement. Every temporary path lives under the exclusive staging root
# inside offline/, which is checked here as well. Only the documented macOS
# root-level /var and /tmp platform links are exempt; any other root-level link
# or user-controlled parent component is not.
assert_cache_path_safe() {
    local target="$1" cur rest component trimmed
    if [ -L "$ROOT" ]; then
        die "Refusing to use cache because repository root ${ROOT} is a symbolic link; use a real directory, run \`cd -P .\` from the repository path, and rerun"
    fi
    rest="${ROOT#/}"
    cur=""
    while [ -n "$rest" ]; do
        case "$rest" in
            */*)
                component="${rest%%/*}"
                rest="${rest#*/}"
                ;;
            *)
                component="$rest"
                rest=""
                ;;
        esac
        [ -n "$component" ] || continue
        cur="${cur}/${component}"
        if [ -L "$cur" ]; then
            trimmed="${cur#/}"
            case "$trimmed" in
                */*)
                    die "Refusing to use cache because repository parent directory ${cur} is a symbolic link; use a real directory path, run \`cd -P .\` from the repository path, and rerun"
                    ;;
                var|tmp)
                    if [ "$(uname -s)" != "Darwin" ]; then
                        die "Refusing to use cache because repository parent directory ${cur} is a symbolic link; only macOS root-level /var and /tmp platform links are allowed; use a real directory path, run \`cd -P .\` from the repository path, and rerun"
                    fi
                    ;;
                *)
                    die "Refusing to use cache because repository parent directory ${cur} is a symbolic link; only macOS root-level /var and /tmp platform links are allowed; use a real directory path, run \`cd -P .\` from the repository path, and rerun"
                    ;;
            esac
        fi
    done
    case "$target" in
        "$OFFLINE"|"$OFFLINE"/*) ;;
        *) die "Refusing to modify path outside ${OFFLINE}: ${target}" ;;
    esac
    cur="$target"
    while true; do
        if [ -L "$cur" ]; then
            die "Refusing to use cache path ${cur}: symbolic links are not allowed for the cache root, cache path, or its parent directories; replace it with a real directory, run \`cd -P .\` from the repository path, and rerun"
        fi
        [ "$cur" = "$OFFLINE" ] && break
        cur="$(dirname "$cur")"
        case "$cur" in
            "$OFFLINE"|"$OFFLINE"/*) ;;
            *) die "Refusing to access path outside ${OFFLINE}: ${cur}" ;;
        esac
    done
}

assert_file_target() {
    assert_cache_path_safe "$1"
    if [ -d "$1" ]; then
        die "Cache file path $1 is a directory; remove it and retry"
    fi
}

STAGE_ROOT=""
cleanup_stage_root() {
    local status=$?
    trap - EXIT
    if [ -n "${STAGE_ROOT:-}" ] && { [ -e "$STAGE_ROOT" ] || [ -L "$STAGE_ROOT" ]; }; then
        if [ -L "$STAGE_ROOT" ] || [ -L "$OFFLINE" ]; then
            warn "Refusing to remove staging directory ${STAGE_ROOT}: symbolic link detected"
        else
            case "$STAGE_ROOT" in
                "$OFFLINE"/.prepare-stage.*)
                    rm -rf -- "$STAGE_ROOT" || warn "Could not remove staging directory ${STAGE_ROOT}"
                    ;;
                *)
                    warn "Refusing to remove staging directory outside ${OFFLINE}: ${STAGE_ROOT}"
                    ;;
            esac
        fi
    fi
    exit "$status"
}

# Shared directory rollback helpers used by swap_cache_dir and the vendor
# replacement. They clear a failed target, move the backup back only after
# verifying the target is gone, and verify the restore before the caller may
# delete the backup.
clear_cache_dir_for_restore() {
    local target="$1" label="$2" backup="${3:-}"
    if [ -e "$target" ] || [ -L "$target" ]; then
        if ! rm -rf -- "$target"; then
            if [ -n "$backup" ]; then
                warn "could not clear failed ${label} directory ${target} before restore; backup location: ${backup}"
            else
                warn "could not remove failed ${label} directory ${target}"
            fi
            return 1
        fi
    fi
    if [ -e "$target" ] || [ -L "$target" ]; then
        if [ -n "$backup" ]; then
            warn "failed ${label} directory ${target} still exists after cleanup; refusing to move backup ${backup} inside it"
        else
            warn "failed ${label} directory ${target} still exists after cleanup"
        fi
        return 1
    fi
    return 0
}

restore_cache_dir_backup() {
    local backup="$1" target="$2" label="$3"
    if [ ! -e "$backup" ] && [ ! -L "$backup" ]; then
        warn "previous ${label} backup is missing at ${backup}; cannot restore ${target}"
        return 1
    fi
    if ! clear_cache_dir_for_restore "$target" "$label" "$backup"; then
        return 1
    fi
    if ! mv "$backup" "$target"; then
        warn "could not restore the previous ${label}; backup location: ${backup}"
        return 1
    fi
    if [ ! -e "$target" ] || [ -e "$backup" ] || [ -L "$backup" ]; then
        warn "restore verification failed for ${label}; backup location: ${backup}"
        return 1
    fi
    return 0
}

# Move a verified directory into its final cache path. The backup of the
# previous directory lives directly under offline/ (not in the auto-cleaned
# staging root) and is kept until this single swap succeeds or is verified
# restored. It is deleted after this swap succeeds, so a failure in a later
# stage does not roll back an earlier successful swap.
swap_cache_dir() {
    local new_dir="$1" final_dir="$2" label="$3"
    local backup_dir="$OFFLINE/.swap-previous-$(basename "$final_dir").$$"
    local had_old=0 install_failed=0
    assert_cache_path_safe "$new_dir"
    assert_cache_path_safe "$final_dir"
    assert_cache_path_safe "$backup_dir"
    if [ -L "$final_dir" ]; then
        die "Refusing to replace symlinked ${label} path ${final_dir}; replace it with a real directory"
    fi
    if [ -e "$backup_dir" ] || [ -L "$backup_dir" ]; then
        die "Refusing to reuse existing swap backup path ${backup_dir}; remove it and retry"
    fi
    if [ -e "$final_dir" ]; then
        if ! mv "$final_dir" "$backup_dir"; then
            die "Could not move the existing ${label} aside; keeping it unchanged"
        fi
        if [ ! -e "$backup_dir" ] || [ -e "$final_dir" ] || [ -L "$final_dir" ]; then
            die "Could not move the existing ${label} aside; keeping it unchanged"
        fi
        had_old=1
    fi
    if ! mv "$new_dir" "$final_dir"; then
        install_failed=1
    elif [ ! -e "$final_dir" ] || [ -L "$final_dir" ] || [ -e "$new_dir" ]; then
        # Detect a no-op/silent move that claimed success without installing.
        install_failed=1
    fi
    if [ "$install_failed" = 1 ]; then
        if [ "$had_old" = 1 ]; then
            if ! restore_cache_dir_backup "$backup_dir" "$final_dir" "$label"; then
                die "Could not install the new ${label} and could not restore the previous one; backup location: ${backup_dir}"
            fi
            die "Could not install the new ${label}; restored the previous one"
        fi
        if ! clear_cache_dir_for_restore "$final_dir" "$label" ""; then
            die "Could not install the new ${label} and could not clean up the failed directory"
        fi
        die "Could not install the new ${label}"
    fi
    if [ "$had_old" = 1 ]; then
        if ! rm -rf -- "$backup_dir"; then
            warn "Could not remove the previous ${label} backup at ${backup_dir}"
        elif [ -e "$backup_dir" ] || [ -L "$backup_dir" ]; then
            warn "Could not verify removal of the previous ${label} backup at ${backup_dir}"
        fi
    fi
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
    tmp="$(mktemp "$STAGE_ROOT/checksum.XXXXXX")" || return 1
    for url in "$@"; do
        rm -f "$tmp"
        if retry "$description from $url" curl -fsSL --connect-timeout "$CURL_CONNECT_TIMEOUT" "${CURL_FETCH_ARGS[@]}" -o "$tmp" "$url"; then
            found="$(awk -v f="$filename" '$2==f {print $1; exit}' "$tmp")"
            if [ -n "$found" ]; then
                CHECKSUM_VALUE="$(normalize_sha256 "$found")"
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

assert_cache_path_safe "$OFFLINE"
if [ -e "$OFFLINE" ] && [ ! -d "$OFFLINE" ]; then
    die "Cache path ${OFFLINE} is not a directory"
fi
mkdir -p "$OFFLINE" || die "Could not create cache directory ${OFFLINE}"
assert_cache_path_safe "$OFFLINE"
for cache_dir in debs bin go gh node npm-global vendor dsh-bundle deps build-inputs; do
    assert_cache_path_safe "$OFFLINE/$cache_dir"
done
mkdir -p "$OFFLINE/debs" "$OFFLINE/bin" "$OFFLINE/go" "$OFFLINE/gh" "$OFFLINE/node" \
    "$OFFLINE/dsh-bundle" "$OFFLINE/deps" "$OFFLINE/build-inputs" \
    || die "Could not create cache directories under ${OFFLINE}"
STAGE_ROOT="$(mktemp -d "$OFFLINE/.prepare-stage.XXXXXX")" \
    || die "Could not create exclusive staging directory under ${OFFLINE}"
trap cleanup_stage_root EXIT

# Remove tarballs from earlier toolchain versions once the current one is
# verified, so Docker bind-mount inputs stay narrow and cache keys only change
# when the tool itself changes.
remove_stale_tarballs() {
    local dir="$1" pattern="$2" keep="$3" stale
    for stale in "$dir"/$pattern; do
        [ -e "$stale" ] || continue
        [ "$stale" = "$keep" ] && continue
        if [ -L "$stale" ] || [ ! -f "$stale" ]; then
            warn "Leaving unexpected non-regular file in ${dir}: ${stale}"
            continue
        fi
        if ! rm -f -- "$stale"; then
            warn "Could not remove stale tarball ${stale}"
        fi
    done
}

# Dockerfile copies only the per-tool build input it needs, so upgrading an
# unrelated tool version in scripts/versions.env does not invalidate other
# stages. The input names the exact tarball staged by this run.
write_build_input() {
    local tool="$1" target="$2" content="$3" tmp
    assert_file_target "$target"
    tmp="$(mktemp "$STAGE_ROOT/build-input-${tool}.XXXXXX")" \
        || die "Could not create a temporary file for the ${tool} build input"
    if ! printf '%s\n' "$content" > "$tmp"; then
        rm -f -- "$tmp"
        die "Could not write the ${tool} build input ${target}"
    fi
    if ! mv -f "$tmp" "$target"; then
        rm -f -- "$tmp"
        die "Could not install the ${tool} build input at ${target}"
    fi
}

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
# 2. Node.js tarball. Version, architecture and SHA-256 are locked in
#    scripts/versions.env, so a cached tarball is verified locally without
#    touching the network. New downloads go to the offline staging directory
#    and replace the cache only after verification.
# ---------------------------------------------------------------------------
NODE_ARCHIVE_NAME="node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz"
NODE_DIR="$OFFLINE/node"
NODE_TARBALL="$NODE_DIR/${NODE_ARCHIVE_NAME}"
LEGACY_NODE_TARBALL="$OFFLINE/${NODE_ARCHIVE_NAME}"
NODE_ARCHIVE_URLS=(
    "https://registry.npmmirror.com/-/binary/node/${NODE_VERSION}/${NODE_ARCHIVE_NAME}"
    "https://nodejs.org/dist/${NODE_VERSION}/${NODE_ARCHIVE_NAME}"
)
NODE_EXPECTED="$NODE_SHA256"
assert_file_target "$NODE_TARBALL"
# Older layouts kept the Node tarball at the root of offline/. Move it into the
# per-tool directory after verifying its digest so existing caches stay usable.
if [ ! -f "$NODE_TARBALL" ] && { [ -e "$LEGACY_NODE_TARBALL" ] || [ -L "$LEGACY_NODE_TARBALL" ]; }; then
    assert_file_target "$LEGACY_NODE_TARBALL"
    legacy_node_actual="$(sha256_file "$LEGACY_NODE_TARBALL")"
    if [ "$legacy_node_actual" = "$NODE_EXPECTED" ]; then
        info "Moving verified Node tarball into offline/node/"
        if ! mv -f "$LEGACY_NODE_TARBALL" "$NODE_TARBALL"; then
            die "Could not move the existing Node tarball from ${LEGACY_NODE_TARBALL} to ${NODE_TARBALL}"
        fi
        ok "Node tarball moved to ${NODE_TARBALL}"
    fi
fi
if [ ! -f "$NODE_TARBALL" ] || [ "$FORCE" = 1 ]; then
    info "Downloading Node ${NODE_VERSION}"
    NODE_TMP="$(mktemp "$STAGE_ROOT/node-download.XXXXXX")" \
        || die "Could not create a staging file for the Node tarball"
    node_downloaded=0
    for url in "${NODE_ARCHIVE_URLS[@]}"; do
        if retry "download Node ${NODE_VERSION} from $url" \
            curl -fsSL --connect-timeout "$CURL_CONNECT_TIMEOUT" "${CURL_DOWNLOAD_ARGS[@]}" \
                -o "$NODE_TMP" "$url"; then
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
remove_stale_tarballs "$NODE_DIR" 'node-*-linux-*.tar.xz' "$NODE_TARBALL"
write_build_input node "$OFFLINE/build-inputs/node.env" "$(printf '%s\n' \
    '# Generated by scripts/prepare.sh from scripts/versions.env. Do not edit.' \
    "NODE_VERSION='${NODE_VERSION}'" \
    "NODE_ARCH='${NODE_ARCH}'" \
    "NODE_TARBALL='${NODE_ARCHIVE_NAME}'")"

# ---------------------------------------------------------------------------
# 2a. Go toolchain (linux-${GO_ARCH}). The tarball is verified on every run,
#     even when reused from the cache; Dockerfile extracts it only in the
#     build stage.
# ---------------------------------------------------------------------------
GO_DIR="$OFFLINE/go"
GO_ARCHIVE_NAME="go${GO_VERSION}.linux-${GO_ARCH}.tar.gz"
GO_TARBALL="$GO_DIR/${GO_ARCHIVE_NAME}"
GO_ARCHIVE_URLS=(
    "https://go.dev/dl/go${GO_VERSION}.linux-${GO_ARCH}.tar.gz"
    "https://mirrors.aliyun.com/golang/go${GO_VERSION}.linux-${GO_ARCH}.tar.gz"
)
assert_file_target "$GO_TARBALL"
if [ ! -f "$GO_TARBALL" ] || [ "$FORCE" = 1 ]; then
    info "Downloading Go ${GO_VERSION} for linux-${GO_ARCH}"
    tmp="$(mktemp "$STAGE_ROOT/go-download.XXXXXX")" \
        || die "Could not create a staging file for the Go tarball"
    downloaded=0
    for url in "${GO_ARCHIVE_URLS[@]}"; do
        if retry "download Go ${GO_VERSION} from $url" \
            curl -fsSL --connect-timeout "$CURL_CONNECT_TIMEOUT" "${CURL_DOWNLOAD_ARGS[@]}" \
                -o "$tmp" "$url"; then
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
remove_stale_tarballs "$GO_DIR" 'go*.linux-*.tar.gz' "$GO_TARBALL"
write_build_input go "$OFFLINE/build-inputs/go.env" "$(printf '%s\n' \
    '# Generated by scripts/prepare.sh from scripts/versions.env. Do not edit.' \
    "GO_VERSION='${GO_VERSION}'" \
    "GO_ARCH='${GO_ARCH}'" \
    "GO_TARBALL='${GO_ARCHIVE_NAME}'")"

# ---------------------------------------------------------------------------
# 2b. Vendor tree for the Go binaries. A throwaway Ubuntu 24.04 container
#     unpacks the toolchain outside the source tree, mounts the system CA and
#     the repository read-only, and writes only offline/vendor. The cache key
#     covers GO_VERSION, go.mod/go.sum and the deduplicated static import-path
#     set from cmd/ and internal/ Go files (including _test.go): vendor output
#     depends only on those inputs, so body/test/copy changes hit the cache.
#     Missing vendored imports fail explicitly in go build -mod=vendor under
#     --network=none. --force always regenerates.
# ---------------------------------------------------------------------------
VENDOR_DIR="$OFFLINE/vendor"
VENDOR_STAMP="$OFFLINE/.vendor.sha256"
assert_cache_path_safe "$VENDOR_STAMP"
go_source_hash() {
    (
        cd "$ROOT"
        printf 'go-version=%s\n' "$GO_VERSION"
        sha256sum go.mod go.sum
        find cmd internal -type f -name '*.go' -print0 \
            | LC_ALL=C sort -z \
            | xargs -0 awk '
                FNR == 1 {
                    in_comment = 0
                    in_raw = 0
                    in_import_block = 0
                    expect_import = 0
                    expect_spec = 0
                    after_spec = 0
                }
                function go_str(path) {
                    if (path == "") return
                    if (in_import_block) {
                        if (expect_spec) {
                            print path
                            expect_spec = 0
                            after_spec = 1
                        }
                    } else if (expect_import) {
                        print path
                        expect_import = 0
                        after_spec = 1
                    }
                }
                function go_word(word) {
                    if (in_import_block) return
                    if (!after_spec && word == "import") {
                        expect_import = 1
                    }
                }
                function go_lparen() {
                    if (!in_import_block && expect_import) {
                        in_import_block = 1
                        expect_import = 0
                        expect_spec = 1
                        after_spec = 0
                    }
                }
                function go_rparen() {
                    if (in_import_block) {
                        in_import_block = 0
                        expect_spec = 0
                        after_spec = 1
                    }
                }
                function go_semi() {
                    if (in_import_block) {
                        expect_spec = 1
                        after_spec = 0
                    } else {
                        expect_import = 0
                        after_spec = 0
                    }
                }
                {
                    line = $0
                    sub(/\r$/, "", line)
                    n = length(line)
                    if (in_import_block) {
                        expect_spec = 1
                        after_spec = 0
                    } else {
                        after_spec = 0
                    }
                    i = 1
                    while (i <= n) {
                        c = substr(line, i, 1)
                        if (in_comment) {
                            if (c == "*" && substr(line, i + 1, 1) == "/") {
                                in_comment = 0
                                i += 2
                            } else {
                                i++
                            }
                            continue
                        }
                        if (in_raw) {
                            if (c == "`") {
                                in_raw = 0
                            }
                            i++
                            continue
                        }
                        if (c == "/" && substr(line, i + 1, 1) == "/") {
                            break
                        }
                        if (c == "/" && substr(line, i + 1, 1) == "*") {
                            in_comment = 1
                            i += 2
                            continue
                        }
                        if (c == "\"") {
                            j = i + 1
                            val = ""
                            closed = 0
                            while (j <= n) {
                                cj = substr(line, j, 1)
                                if (cj == "\\") {
                                    val = val substr(line, j, 2)
                                    j += 2
                                    continue
                                }
                                if (cj == "\"") {
                                    closed = 1
                                    break
                                }
                                val = val cj
                                j++
                            }
                            if (closed) {
                                go_str(val)
                                i = j + 1
                            } else {
                                i = n + 1
                            }
                            continue
                        }
                        if (c == "`") {
                            j = i + 1
                            val = ""
                            closed = 0
                            while (j <= n) {
                                cj = substr(line, j, 1)
                                if (cj == "`") {
                                    closed = 1
                                    break
                                }
                                val = val cj
                                j++
                            }
                            if (closed) {
                                go_str(val)
                                i = j + 1
                            } else {
                                in_raw = 1
                                i = n + 1
                            }
                            continue
                        }
                        if (c == ";") {
                            go_semi()
                            i++
                            continue
                        }
                        if (c == "(") {
                            go_lparen()
                            i++
                            continue
                        }
                        if (c == ")") {
                            go_rparen()
                            i++
                            continue
                        }
                        if (c == ".") {
                            i++
                            continue
                        }
                        if (c ~ /[A-Za-z_]/) {
                            j = i + 1
                            while (j <= n && substr(line, j, 1) ~ /[A-Za-z0-9_]/) {
                                j++
                            }
                            go_word(substr(line, i, j - i))
                            i = j
                            continue
                        }
                        i++
                    }
                }
            ' \
            | LC_ALL=C sort -u \
            | sha256sum \
            | awk '{print "imports=" $1}'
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
    VENDOR_STAMP_TMP="$(mktemp "$VENDOR_TMP/.vendor-stamp.XXXXXX")"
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
        assert_cache_path_safe "$VENDOR_BACKUP"
        if ! mv "$VENDOR_DIR" "$VENDOR_BACKUP"; then
            rm -f "$VENDOR_STAMP_TMP"
            rm -rf "$VENDOR_TMP"
            die "could not move the existing Go vendor cache aside; keeping the existing vendor cache"
        fi
    fi
    restore_vendor_backup() {
        if [ -z "$VENDOR_BACKUP" ]; then
            clear_cache_dir_for_restore "$VENDOR_DIR" "Go vendor" ""
            return $?
        fi
        if restore_cache_dir_backup "$VENDOR_BACKUP" "$VENDOR_DIR" "Go vendor cache"; then
            VENDOR_BACKUP=""
            return 0
        fi
        return 1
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
# 3. Global npm CLIs (claude, codex, dsh, pnpm) staged into a prefix tree.
#    The previous prefix stays in place until npm succeeds into an isolated
#    staging prefix, all required CLIs exist, and the stamp has been written.
# ---------------------------------------------------------------------------
NPM_STAMP_NAME=".multica-npm.sha256"
npm_stamp_value() {
    {
        printf 'npm-cli-v1\n'
        printf '%s\n' "${NPM_PACKAGES[@]}"
        printf '%s\n' "$NPM_ALLOW_SCRIPTS"
    } | sha256sum | awk '{print $1}'
}
NPM_HASH="$(npm_stamp_value)"
NPM_PREFIX="$OFFLINE/npm-global"
NPM_STAGE="$STAGE_ROOT/npm-global"
npm_prefix_ready() {
    local prefix="$1" bin
    [ ! -L "$prefix" ] || return 1
    # The stamp must be a regular file owned by this prefix; never follow a
    # symlink before reading it. Required bins may legitimately be npm's own
    # relative symlinks into lib/node_modules, so only executable target
    # resolution is checked for them.
    [ -f "$prefix/$NPM_STAMP_NAME" ] && [ ! -L "$prefix/$NPM_STAMP_NAME" ] || return 1
    [ "$(cat "$prefix/$NPM_STAMP_NAME" 2>/dev/null || true)" = "$NPM_HASH" ] || return 1
    for bin in "${NPM_REQUIRED_BINS[@]}"; do
        [ -x "$prefix/bin/$bin" ] || return 1
    done
    return 0
}
install_npm_cli_into_stage() {
    rm -rf "$NPM_STAGE"
    mkdir -p "$NPM_STAGE" || return 1
    npm install -g --prefix "$NPM_STAGE" --no-audit --no-fund \
        --fetch-retries="$NPM_FETCH_RETRIES" \
        --fetch-retry-mintimeout="$NPM_FETCH_RETRY_MINTIMEOUT" \
        --fetch-retry-maxtimeout="$NPM_FETCH_RETRY_MAXTIMEOUT" \
        --fetch-timeout="$NPM_FETCH_TIMEOUT" \
        $NPM_ALLOW_SCRIPTS "${NPM_PACKAGES[@]}" || return $?
    local bin
    for bin in "${NPM_REQUIRED_BINS[@]}"; do
        if [ ! -x "$NPM_STAGE/bin/$bin" ]; then
            warn "npm prefix is missing required CLI bin/$bin"
            return 1
        fi
    done
    return 0
}
assert_cache_path_safe "$NPM_PREFIX"
if [ "$FORCE" = 1 ] || ! npm_prefix_ready "$NPM_PREFIX"; then
    info "Installing npm CLIs into offline/npm-global (this may take a few minutes)"
    if ! retry "install npm CLIs" install_npm_cli_into_stage; then
        die "Could not install npm CLIs (${NPM_PACKAGES[*]}) after retries; keeping the existing npm-global prefix; check network/proxy (HTTPS_PROXY/HTTP_PROXY)"
    fi
    if ! printf '%s\n' "$NPM_HASH" > "$NPM_STAGE/$NPM_STAMP_NAME"; then
        die "Could not write the npm CLI stamp; keeping the existing npm-global prefix"
    fi
    swap_cache_dir "$NPM_STAGE" "$NPM_PREFIX" "npm CLI prefix"
    ok "Staged: $(ls "$NPM_PREFIX/bin" | paste -sd' ' -)"
else
    ok "npm CLIs already staged"
fi

# ---------------------------------------------------------------------------
# 4. Multica CLI binary (linux-amd64)
#
# The default version is pinned in scripts/versions.env and must stay in sync
# with internal/web/multica_types.go VerifiedMulticaCLIVersions and the
# verified list in tests/verify-image.sh. An explicit MULTICA_VERSION=<version>
# overrides the default; there is no implicit latest-release lookup.
# A cached binary is reused only when its reported version matches the
# requested version. When this host cannot execute the staged linux-amd64
# binary (no execute bit, or probe exit 126/127), the version stamp written
# alongside it is compared instead, but only after its second line matches the
# binary's SHA-256. A binary that executes but reports no usable version never
# falls back to the stamp. A mismatch, unreadable executed binary, or missing
# stamp re-downloads it. Installing writes the version and binary digest.
#
# A freshly downloaded binary that exits 126/127 is checked according to
# MULTICA_EXEC_CHECK: auto (default) treats inability to execute as an error on
# Linux x86_64 and warns elsewhere; require always errors; skip always warns.
# A strict failure leaves the existing binary and version stamp untouched and
# is never bypassed by --force.
# ---------------------------------------------------------------------------
MULTICA_BIN="$OFFLINE/bin/multica"
MULTICA_VERSION_STAMP="$OFFLINE/bin/multica.version"
multica_exec_check_required() {
    case "$MULTICA_EXEC_CHECK" in
        require) return 0 ;;
        skip) return 1 ;;
        *)
            [ "$(uname -s 2>/dev/null || true)" = "Linux" ] &&
                [ "$(uname -m 2>/dev/null || true)" = "x86_64" ]
            ;;
    esac
}
assert_file_target "$MULTICA_BIN"
assert_file_target "$MULTICA_VERSION_STAMP"
cached_multica_version=""
cached_multica_version_source=""
cached_multica_unreadable=0
if [ -f "$MULTICA_BIN" ]; then
    if [ -x "$MULTICA_BIN" ]; then
        cached_probe_status=0
        cached_multica_version="$(multica_bin_version "$MULTICA_BIN")" || cached_probe_status=$?
        if [ "$cached_probe_status" -eq 0 ] && [ -n "$cached_multica_version" ]; then
            cached_multica_version_source="binary"
        else
            cached_multica_version=""
            case "$cached_probe_status" in
                126|127)
                    ;;
                *)
                    cached_multica_unreadable=1
                    ;;
            esac
        fi
    fi
    if [ -z "$cached_multica_version" ] && [ "$cached_multica_unreadable" = 0 ]; then
        cached_multica_version="$(multica_stamp_version "$MULTICA_VERSION_STAMP" "$MULTICA_BIN" || true)"
        if [ -n "$cached_multica_version" ]; then
            cached_multica_version_source="stamp"
        fi
    fi
fi
if [ "$FORCE" = 1 ] || [ ! -f "$MULTICA_BIN" ] || [ "$cached_multica_version" != "$MULTICA_VERSION" ]; then
    if [ "$FORCE" = 0 ] && [ -f "$MULTICA_BIN" ]; then
        if [ -n "$cached_multica_version" ]; then
            info "Cached Multica CLI version ${cached_multica_version} (from ${cached_multica_version_source}) differs from requested ${MULTICA_VERSION}; re-downloading"
        elif [ "$cached_multica_unreadable" = 1 ]; then
            warn "Could not read cached Multica CLI version from ${MULTICA_BIN}; re-downloading ${MULTICA_VERSION}"
        elif [ ! -x "$MULTICA_BIN" ]; then
            warn "Cached Multica CLI is not executable and has no matching version stamp; re-downloading ${MULTICA_VERSION}"
        else
            warn "Cached Multica CLI cannot execute on this host and has no matching version stamp; re-downloading ${MULTICA_VERSION}"
        fi
    fi
    MULTICA_STAGE="$STAGE_ROOT/multica"
    mkdir -p "$MULTICA_STAGE" || die "Could not create a staging directory for the Multica CLI"
    info "Downloading Multica CLI ${MULTICA_VERSION} (set MULTICA_VERSION=<version> to override default ${MULTICA_VERSION_DEFAULT})"
    MULTICA_URL="https://github.com/multica-ai/multica/releases/download/v${MULTICA_VERSION}/multica-cli-${MULTICA_VERSION}-linux-amd64.tar.gz"
    if ! retry "download Multica CLI ${MULTICA_VERSION} from $MULTICA_URL" \
        curl -fsSL --connect-timeout "$CURL_CONNECT_TIMEOUT" "${CURL_DOWNLOAD_ARGS[@]}" \
            -o "$MULTICA_STAGE/multica.tar.gz" "$MULTICA_URL"; then
        die "Could not download Multica CLI ${MULTICA_VERSION} from ${MULTICA_URL} after retries; set MULTICA_VERSION=<version> to try another release (default ${MULTICA_VERSION_DEFAULT}) or check network/proxy (HTTPS_PROXY/HTTP_PROXY)"
    fi
    if ! tar -xzf "$MULTICA_STAGE/multica.tar.gz" -C "$MULTICA_STAGE" multica; then
        die "Could not extract Multica CLI ${MULTICA_VERSION} from ${MULTICA_URL}"
    fi
    if ! install -m 0755 "$MULTICA_STAGE/multica" "$MULTICA_STAGE/multica.install"; then
        die "Could not install Multica CLI ${MULTICA_VERSION} to ${MULTICA_BIN}"
    fi
    # Re-check the downloaded binary before replacing the staged cache. If it
    # executes and reports a version, that must be the requested version; a
    # different version or no usable version aborts and leaves the previous
    # binary and version stamp untouched. Exit 126/127 (this host cannot
    # execute it) errors under auto on Linux x86_64 and under require, and
    # warns only under skip or auto on other hosts; --force never bypasses it.
    downloaded_probe_status=0
    downloaded_multica_version="$(multica_bin_version "$MULTICA_STAGE/multica.install")" || downloaded_probe_status=$?
    if [ "$downloaded_probe_status" -eq 0 ] && [ -n "$downloaded_multica_version" ]; then
        if [ "$downloaded_multica_version" != "$MULTICA_VERSION" ]; then
            die "Downloaded Multica CLI reports version ${downloaded_multica_version}, expected ${MULTICA_VERSION}; keeping existing ${MULTICA_BIN} unchanged"
        fi
    elif [ "$downloaded_probe_status" -eq 126 ] || [ "$downloaded_probe_status" -eq 127 ]; then
        if multica_exec_check_required; then
            die "Downloaded Multica CLI could not be executed on this host (probe exit ${downloaded_probe_status}); possible causes: noexec mount, missing dynamic loader or glibc too old, or restricted sandbox. Set MULTICA_EXEC_CHECK=skip to accept the download without executing it (auto is the default and requires execution on Linux x86_64; require always requires execution); keeping existing ${MULTICA_BIN} and version stamp unchanged"
        fi
        warn "Could not execute the downloaded Multica CLI to verify its version on this host; keeping requested ${MULTICA_VERSION}"
    else
        die "Downloaded Multica CLI did not report a usable version on this host (expected ${MULTICA_VERSION}); keeping existing ${MULTICA_BIN} unchanged"
    fi
    if ! staged_multica_sha="$(sha256_file "$MULTICA_STAGE/multica.install")"; then
        die "Could not compute SHA-256 for downloaded Multica CLI at ${MULTICA_STAGE}/multica.install"
    fi
    if ! printf '%s\n%s\n' "$MULTICA_VERSION" "$staged_multica_sha" > "$MULTICA_STAGE/multica.version"; then
        die "Could not write the Multica CLI version stamp at ${MULTICA_VERSION_STAMP}"
    fi
    if ! mv -f "$MULTICA_STAGE/multica.install" "$MULTICA_BIN"; then
        die "Could not install Multica CLI ${MULTICA_VERSION} to ${MULTICA_BIN}"
    fi
    if ! mv -f "$MULTICA_STAGE/multica.version" "$MULTICA_VERSION_STAMP"; then
        die "Could not install the Multica CLI version stamp at ${MULTICA_VERSION_STAMP}"
    fi
    installed_multica_version="$(multica_bin_version "$MULTICA_BIN" || true)"
    if [ -z "$installed_multica_version" ]; then
        installed_multica_version="$MULTICA_VERSION"
    fi
    ok "Multica CLI ${installed_multica_version}"
else
    if [ "$cached_multica_version_source" = "stamp" ]; then
        ok "Multica CLI already present (${cached_multica_version}; 来自版本戳，本机未执行)"
    else
        ok "Multica CLI already present (${cached_multica_version})"
    fi
fi

# ---------------------------------------------------------------------------
# 4a. GitHub CLI (gh). The official Debian package is downloaded and verified
#     on the host; the Dockerfile installs it locally with apt, so the build
#     stays offline. The default release uses the SHA-256 locked in
#     scripts/versions.env, so cache hits never touch the network. Custom
#     GH_VERSION values use either an explicit GH_SHA256 or the official
#     checksum list fetched once and saved bound to version and architecture.
# ---------------------------------------------------------------------------
GH_DEB_NAME="gh_${GH_VERSION}_linux_${GH_ARCH}.deb"
GH_DEB="$OFFLINE/gh/$GH_DEB_NAME"
GH_ARCHIVE_URL="https://github.com/cli/cli/releases/download/v${GH_VERSION}/${GH_DEB_NAME}"
GH_CHECKSUM_URL="https://github.com/cli/cli/releases/download/v${GH_VERSION}/gh_${GH_VERSION}_checksums.txt"
GH_DIGEST_FILE="$OFFLINE/gh/.gh-${GH_VERSION}-linux-${GH_ARCH}.sha256"
assert_file_target "$GH_DEB"
assert_file_target "$GH_DIGEST_FILE"

gh_digest_file_value() {
    local file="$1" digest
    [ -f "$file" ] && [ ! -L "$file" ] || return 1
    digest="$(awk -v f="$GH_DEB_NAME" 'NF>=2 && $2==f {print $1; exit}' "$file" 2>/dev/null || true)"
    digest="$(normalize_sha256 "$digest")"
    sha256_is_valid "$digest" || return 1
    printf '%s' "$digest"
}

save_gh_digest_atomic() {
    local digest="$1" existing="" tmp
    existing="$(gh_digest_file_value "$GH_DIGEST_FILE" 2>/dev/null || true)"
    if [ "$existing" = "$digest" ]; then
        return 0
    fi
    assert_cache_path_safe "$GH_DIGEST_FILE"
    tmp="$(mktemp "$STAGE_ROOT/gh-digest.XXXXXX")" || return 1
    if ! printf '%s  %s\n' "$digest" "$GH_DEB_NAME" > "$tmp"; then
        rm -f "$tmp"
        return 1
    fi
    if ! mv -f "$tmp" "$GH_DIGEST_FILE"; then
        rm -f "$tmp"
        return 1
    fi
    return 0
}

# gh backups live directly under offline/, outside the auto-cleaned staging
# root, so a backup that still needs manual recovery survives EXIT cleanup.
# Each backup is removed only after its move-back (or verified rollback) succeeds.
clear_gh_file_for_restore() {
    local target="$1" label="$2" backup="${3:-}"
    if [ -e "$target" ] || [ -L "$target" ]; then
        if ! rm -f -- "$target"; then
            if [ -n "$backup" ]; then
                warn "could not clear failed ${label} ${target}; backup location: ${backup}"
            else
                warn "could not clear failed ${label} ${target}"
            fi
            return 1
        fi
    fi
    if [ -e "$target" ] || [ -L "$target" ]; then
        if [ -n "$backup" ]; then
            warn "failed ${label} ${target} still exists after cleanup; backup location: ${backup}"
        else
            warn "failed ${label} ${target} still exists after cleanup"
        fi
        return 1
    fi
    return 0
}

restore_gh_file_backup() {
    local backup="$1" target="$2" label="$3"
    if [ ! -f "$backup" ] || [ -L "$backup" ]; then
        warn "previous ${label} backup is missing at ${backup}; cannot restore ${target}"
        return 1
    fi
    if ! clear_gh_file_for_restore "$target" "$label" "$backup"; then
        return 1
    fi
    if ! mv "$backup" "$target"; then
        warn "could not restore the previous ${label}; backup location: ${backup}"
        return 1
    fi
    if [ ! -f "$target" ] || [ -L "$target" ] || [ -e "$backup" ] || [ -L "$backup" ]; then
        warn "restore verification failed for ${label}; backup location: ${backup}"
        return 1
    fi
    return 0
}

# Installs a verified staged .deb and updates the saved digest together,
# restoring the previous .deb and digest if any step fails. Backups remain
# outside STAGE_ROOT until the rollback (or the successful install) is verified.
install_gh_candidate() {
    local digest="$1" existing_digest="" digest_tmp=""
    local active_deb=0 old_deb=0 old_digest=0 install_failed=0 digest_failed=0
    local backup_deb="$OFFLINE/.gh-previous-deb.$$"
    local backup_digest="$OFFLINE/.gh-previous-digest.$$"
    existing_digest="$(gh_digest_file_value "$GH_DIGEST_FILE" 2>/dev/null || true)"
    if [ "$existing_digest" != "$digest" ]; then
        active_deb=1
        assert_cache_path_safe "$GH_DIGEST_FILE"
        digest_tmp="$(mktemp "$STAGE_ROOT/gh-digest.XXXXXX")" \
            || die "Could not create a staging file for the gh checksum digest"
        if ! printf '%s  %s\n' "$digest" "$GH_DEB_NAME" > "$digest_tmp"; then
            rm -f "$digest_tmp" || true
            die "Could not write the temporary gh checksum digest; keeping the existing gh cache"
        fi
    fi
    assert_cache_path_safe "$backup_deb"
    assert_cache_path_safe "$backup_digest"
    if [ -e "$backup_deb" ] || [ -L "$backup_deb" ] || [ -e "$backup_digest" ] || [ -L "$backup_digest" ]; then
        [ -n "$digest_tmp" ] && rm -f "$digest_tmp" || true
        die "Refusing to reuse existing gh backup path under ${OFFLINE}; remove the stale backup and retry"
    fi
    if [ -e "$GH_DEB" ]; then
        if ! mv "$GH_DEB" "$backup_deb"; then
            [ -n "$digest_tmp" ] && rm -f "$digest_tmp" || true
            die "Could not move the existing gh .deb aside; keeping the existing gh cache"
        fi
        if [ ! -f "$backup_deb" ] || [ -e "$GH_DEB" ] || [ -L "$GH_DEB" ]; then
            [ -n "$digest_tmp" ] && rm -f "$digest_tmp" || true
            die "Could not move the existing gh .deb aside; keeping the existing gh cache"
        fi
        old_deb=1
    fi
    if [ "$active_deb" = 1 ] && [ -e "$GH_DIGEST_FILE" ]; then
        if ! cp -p "$GH_DIGEST_FILE" "$backup_digest" \
                || [ ! -f "$backup_digest" ] || [ -L "$backup_digest" ]; then
            rm -f "$backup_digest" || true
            if [ "$old_deb" = 1 ]; then
                if ! restore_gh_file_backup "$backup_deb" "$GH_DEB" "gh .deb"; then
                    [ -n "$digest_tmp" ] && rm -f "$digest_tmp" || true
                    die "Could not back up the existing gh checksum digest and could not restore the previous gh .deb; backup location: ${backup_deb}"
                fi
            fi
            [ -n "$digest_tmp" ] && rm -f "$digest_tmp" || true
            die "Could not back up the existing gh checksum digest; keeping the existing gh cache"
        fi
        old_digest=1
    fi
    if ! mv -f "$GH_TMP" "$GH_DEB"; then
        install_failed=1
    elif [ ! -f "$GH_DEB" ] || [ -L "$GH_DEB" ] || [ -e "$GH_TMP" ]; then
        # Detect a silent/no-op install that returned success.
        install_failed=1
    fi
    if [ "$install_failed" = 1 ]; then
        if [ "$old_deb" = 1 ]; then
            if ! restore_gh_file_backup "$backup_deb" "$GH_DEB" "gh .deb"; then
                [ -n "$digest_tmp" ] && rm -f "$digest_tmp" || true
                if [ "$old_digest" = 1 ]; then
                    die "Could not install the verified gh .deb at ${GH_DEB} and could not restore the previous gh .deb; backup locations: ${backup_deb} ${backup_digest}"
                fi
                die "Could not install the verified gh .deb at ${GH_DEB} and could not restore the previous gh .deb; backup location: ${backup_deb}"
            fi
        else
            if [ -e "$GH_DEB" ] || [ -L "$GH_DEB" ]; then
                if ! clear_gh_file_for_restore "$GH_DEB" "gh .deb" ""; then
                    [ -n "$digest_tmp" ] && rm -f "$digest_tmp" || true
                    die "Could not install the verified gh .deb at ${GH_DEB} and could not clear the failed file"
                fi
            fi
        fi
        if [ "$old_digest" = 1 ]; then
            if [ "$(gh_digest_file_value "$GH_DIGEST_FILE" 2>/dev/null || true)" = "$existing_digest" ]; then
                rm -f "$backup_digest" || true
            elif ! restore_gh_file_backup "$backup_digest" "$GH_DIGEST_FILE" "digest"; then
                [ -n "$digest_tmp" ] && rm -f "$digest_tmp" || true
                die "Could not install the verified gh .deb at ${GH_DEB}; restored the previous gh .deb but could not restore the previous digest; backup location: ${backup_digest}"
            fi
        fi
        [ -n "$digest_tmp" ] && rm -f "$digest_tmp" || true
        die "Could not install the verified gh .deb at ${GH_DEB}; restored the previous gh cache"
    fi
    if [ "$active_deb" = 1 ]; then
        digest_failed=0
        if ! mv -f "$digest_tmp" "$GH_DIGEST_FILE"; then
            digest_failed=1
        elif [ -e "$digest_tmp" ] || [ -L "$digest_tmp" ] \
                || [ "$(gh_digest_file_value "$GH_DIGEST_FILE" 2>/dev/null || true)" != "$digest" ]; then
            digest_failed=1
        fi
        if [ "$digest_failed" = 1 ]; then
            local deb_restore_failed=0 digest_restore_failed=0
            if [ "$old_deb" = 1 ]; then
                if ! restore_gh_file_backup "$backup_deb" "$GH_DEB" "gh .deb"; then
                    deb_restore_failed=1
                fi
            else
                if [ -e "$GH_DEB" ] || [ -L "$GH_DEB" ]; then
                    if ! clear_gh_file_for_restore "$GH_DEB" "gh .deb" "$backup_digest"; then
                        deb_restore_failed=1
                    fi
                fi
            fi
            if [ "$old_digest" = 1 ]; then
                if ! restore_gh_file_backup "$backup_digest" "$GH_DIGEST_FILE" "digest"; then
                    digest_restore_failed=1
                fi
            else
                if [ -e "$GH_DIGEST_FILE" ] || [ -L "$GH_DIGEST_FILE" ]; then
                    if ! clear_gh_file_for_restore "$GH_DIGEST_FILE" "gh digest" ""; then
                        digest_restore_failed=1
                    fi
                fi
            fi
            [ -n "$digest_tmp" ] && rm -f "$digest_tmp" || true
            if [ "$deb_restore_failed" = 0 ] && [ "$digest_restore_failed" = 0 ]; then
                die "Could not atomically save the gh checksum digest at ${GH_DIGEST_FILE}; restored the previous gh cache"
            fi
            if [ "$deb_restore_failed" = 1 ] && [ "$digest_restore_failed" = 1 ]; then
                local backup_locations=""
                if [ "$old_deb" = 1 ]; then
                    backup_locations="${backup_deb}"
                fi
                if [ "$old_digest" = 1 ]; then
                    backup_locations="${backup_locations:+${backup_locations} }${backup_digest}"
                fi
                die "Could not atomically save the gh checksum digest and could not restore the previous gh cache; backup locations: ${backup_locations}"
            fi
            if [ "$deb_restore_failed" = 1 ]; then
                die "Could not atomically save the gh checksum digest and could not restore the previous gh .deb; backup location: ${backup_deb}"
            fi
            if [ "$old_digest" = 1 ]; then
                die "Could not atomically save the gh checksum digest and could not restore the previous digest; backup location: ${backup_digest}"
            fi
            die "Could not atomically save the gh checksum digest and could not clear the failed gh digest file"
        fi
    fi
    if [ "$old_deb" = 1 ]; then
        if ! rm -f -- "$backup_deb"; then
            warn "Could not remove the previous gh .deb backup at ${backup_deb}"
        fi
    fi
    if [ "$old_digest" = 1 ]; then
        if ! rm -f -- "$backup_digest"; then
            warn "Could not remove the previous gh checksum digest backup at ${backup_digest}"
        fi
    fi
    return 0
}

GH_TRUSTED_DIGEST=""
GH_TRUSTED_SOURCE=""
if [ -n "$GH_EXPLICIT_SHA256" ]; then
    GH_TRUSTED_DIGEST="$GH_EXPLICIT_SHA256"
    GH_TRUSTED_SOURCE="explicit GH_SHA256"
elif [ "$GH_VERSION" = "$GH_VERSION_LOCKED" ] && [ "$GH_ARCH" = "$GH_ARCH_LOCKED" ]; then
    GH_TRUSTED_DIGEST="$GH_SHA256_LOCKED"
    GH_TRUSTED_SOURCE="scripts/versions.env"
else
    saved_gh_digest="$(gh_digest_file_value "$GH_DIGEST_FILE" 2>/dev/null || true)"
    if [ -n "$saved_gh_digest" ]; then
        GH_TRUSTED_DIGEST="$saved_gh_digest"
        GH_TRUSTED_SOURCE="saved digest ${GH_DIGEST_FILE}"
    fi
fi

GH_EXPECTED=""
GH_CACHE_PRESENT=0
if [ -f "$GH_DEB" ]; then
    GH_CACHE_PRESENT=1
fi
GH_CACHE_DONE=0
if [ -n "$GH_TRUSTED_DIGEST" ]; then
    GH_EXPECTED="$GH_TRUSTED_DIGEST"
    if [ "$GH_CACHE_PRESENT" = 1 ] && [ "$FORCE" != 1 ]; then
        actual="$(sha256_file "$GH_DEB")"
        if [ "$actual" != "$GH_EXPECTED" ]; then
            die "Cached gh .deb checksum mismatch (expected ${GH_EXPECTED}, got ${actual}) for ${GH_DEB} (GH_VERSION=${GH_VERSION}); rerun with --force to redownload"
        fi
        if ! save_gh_digest_atomic "$GH_EXPECTED"; then
            die "Could not atomically save the gh checksum digest at ${GH_DIGEST_FILE}; keeping the cached gh .deb"
        fi
        ok "GitHub CLI .deb already present and verified (${GH_TRUSTED_SOURCE})"
        GH_CACHE_DONE=1
    fi
else
    if ! fetch_checksum_value "gh ${GH_VERSION} checksum list" "$GH_DEB_NAME" "$GH_CHECKSUM_URL"; then
        die "Could not obtain the gh ${GH_VERSION} checksum list from ${GH_CHECKSUM_URL} after retries; set GH_VERSION=<version> to try another release or check network/proxy (HTTPS_PROXY/HTTP_PROXY)"
    fi
    GH_EXPECTED="$CHECKSUM_VALUE"
    if ! sha256_is_valid "$GH_EXPECTED"; then
        die "gh ${GH_VERSION} checksum list from ${GH_CHECKSUM_URL} did not contain a valid SHA-256 digest for ${GH_DEB_NAME}"
    fi
    if [ "$GH_CACHE_PRESENT" = 1 ] && [ "$FORCE" != 1 ]; then
        actual="$(sha256_file "$GH_DEB")"
        if [ "$actual" != "$GH_EXPECTED" ]; then
            die "Cached gh .deb checksum mismatch (expected ${GH_EXPECTED}, got ${actual}) for ${GH_DEB} (GH_VERSION=${GH_VERSION}); rerun with --force to redownload"
        fi
        if ! save_gh_digest_atomic "$GH_EXPECTED"; then
            die "Could not atomically save the gh checksum digest at ${GH_DIGEST_FILE}; keeping the cached gh .deb"
        fi
        ok "GitHub CLI .deb already present and verified (saved digest from official checksum list)"
        GH_CACHE_DONE=1
    fi
fi

if [ "$GH_CACHE_DONE" != 1 ]; then
    info "Downloading GitHub CLI ${GH_VERSION} (.deb)"
    GH_TMP="$(mktemp "$STAGE_ROOT/gh-download.XXXXXX")" \
        || die "Could not create a staging file for the gh .deb"
    if ! retry "download gh ${GH_VERSION} from $GH_ARCHIVE_URL" \
        curl -fsSL --connect-timeout "$CURL_CONNECT_TIMEOUT" "${CURL_DOWNLOAD_ARGS[@]}" \
            -o "$GH_TMP" "$GH_ARCHIVE_URL"; then
        rm -f "$GH_TMP"
        die "Could not download gh ${GH_VERSION} from ${GH_ARCHIVE_URL} after retries; set GH_VERSION=<version> to try another release or check network/proxy (HTTPS_PROXY/HTTP_PROXY)"
    fi
    actual="$(sha256_file "$GH_TMP")"
    if [ "$actual" != "$GH_EXPECTED" ]; then
        rm -f "$GH_TMP"
        die "gh .deb checksum mismatch (expected ${GH_EXPECTED}, got ${actual}) from ${GH_ARCHIVE_URL}; keeping any existing cached .deb"
    fi
    install_gh_candidate "$GH_EXPECTED"
    for old_deb in "$OFFLINE"/gh/gh_*.deb; do
        [ "$old_deb" = "$GH_DEB" ] || rm -f "$old_deb"
    done
    rm -f "$OFFLINE"/gh/gh_*.tar.gz "$OFFLINE/bin/gh"
    ok "GitHub CLI .deb verified"
fi

# ---------------------------------------------------------------------------
# 4b. DSH Multica runtime bundle. Built on the host from the public repo and
#     baked into the image; the daemon installs it into ~/.dsh/profiles/multica
#     on the first start (MULTICA_DSH_PROFILE_BUNDLE points at it).
# ---------------------------------------------------------------------------
BUNDLE_TGZ="$OFFLINE/dsh-bundle/dsh-runtime.tgz"
DSH_BUNDLE_URL="https://github.com/multica-ai/dsh-multica-runtime.git"
assert_file_target "$BUNDLE_TGZ"
if [ ! -f "$BUNDLE_TGZ" ] || [ "$FORCE" = 1 ]; then
    info "Building DSH runtime bundle"
    DSH_STAGE="$STAGE_ROOT/dsh"
    mkdir -p "$DSH_STAGE" || die "Could not create a staging directory for the DSH bundle"
    clone_bundle_repo() {
        rm -rf "$DSH_STAGE/src"
        git clone --depth 1 "$DSH_BUNDLE_URL" "$DSH_STAGE/src"
    }
    if ! retry "clone DSH runtime bundle from $DSH_BUNDLE_URL" clone_bundle_repo; then
        die "Could not clone DSH runtime bundle from ${DSH_BUNDLE_URL} after retries; check network/proxy (HTTPS_PROXY/HTTP_PROXY) and rerun"
    fi
    mkdir -p "$DSH_STAGE/packed"
    if ! (
        cd "$DSH_STAGE/src"
        # koffi's build script is a dev-only dependency; pnpm's strict
        # dep-build check would otherwise fail the install.
        "$OFFLINE/npm-global/bin/pnpm" install --frozen-lockfile --config.strict-dep-builds=false
        "$OFFLINE/npm-global/bin/pnpm" build
        "$OFFLINE/npm-global/bin/pnpm" pack --pack-destination "$DSH_STAGE/packed" >/dev/null
    ); then
        die "Could not build DSH runtime bundle from ${DSH_BUNDLE_URL}; existing bundle cache preserved"
    fi
    packed="$(find "$DSH_STAGE/packed" -maxdepth 1 -type f -name 'multica-ai-dsh-runtime-*.tgz' -print -quit)"
    if [ -z "$packed" ] || [ ! -f "$packed" ]; then
        die "DSH bundle build from ${DSH_BUNDLE_URL} did not produce a .tgz; existing bundle cache preserved"
    fi
    if ! mv -f "$packed" "$BUNDLE_TGZ"; then
        die "Could not install the DSH runtime bundle at ${BUNDLE_TGZ}"
    fi
    ok "DSH bundle built ($(du -h "$BUNDLE_TGZ" | cut -f1))"
else
    ok "DSH bundle already present"
fi

# ---------------------------------------------------------------------------
# 4c. Offline npm/pnpm dependency bundles for standalone hosts. Web extracts
#     these into ~/.local/share/multica-harness without root or network when
#     Node/npm/pnpm confirmation finds a missing or unusable package manager.
# ---------------------------------------------------------------------------
DEPS_DIR="$OFFLINE/deps"
assert_file_target "$DEPS_DIR/npm.tgz"
assert_file_target "$DEPS_DIR/pnpm.tgz"
if [ ! -s "$DEPS_DIR/npm.tgz" ] || [ ! -s "$DEPS_DIR/pnpm.tgz" ] || [ "$FORCE" = 1 ]; then
    info "Packing offline npm/pnpm dependency bundles"
    if ! "$ROOT/scripts/build-dependency-bundles.sh" --output-dir "$DEPS_DIR"; then
        die "Could not build offline npm/pnpm dependency bundles; existing cache preserved"
    fi
    [ -s "$DEPS_DIR/npm.tgz" ] && [ -s "$DEPS_DIR/pnpm.tgz" ] \
        || die "Offline dependency bundle build did not produce deps/npm.tgz and deps/pnpm.tgz"
    ok "Offline dependency bundles ready: $(du -h "$DEPS_DIR/npm.tgz" "$DEPS_DIR/pnpm.tgz" | awk '{print $2 " (" $1 ")"}' | paste -sd', ' -)"
else
    ok "Offline dependency bundles already present"
fi

# ---------------------------------------------------------------------------
# 5. Ubuntu .deb packages
#
# A throwaway ubuntu:24.04 container resolves the dependency closure against
# the exact base image (not against the host's installed packages) and writes
# the .debs into an isolated staging directory. Host network + host CA certs
# are used so the container can reach the mirror with the host's trust store.
# The previous package directory and its stamp stay in place until the new
# set has been verified and is swapped in together with its stamp.
# ---------------------------------------------------------------------------
PKG_STAMP="$OFFLINE/debs/.packages.sha256"
PKG_HASH="$(sha256sum "$ROOT/scripts/packages.txt" | awk '{print $1}')"
APT_STAGE="$STAGE_ROOT/debs"
assert_cache_path_safe "$OFFLINE/debs"
assert_cache_path_safe "$PKG_STAMP"
deb_cache_ready() {
    local dir="$1" count empties
    [ ! -L "$dir" ] || return 1
    [ ! -e "$dir/partial" ] && [ ! -L "$dir/partial" ] || return 1
    [ -f "$dir/.packages.sha256" ] && [ ! -L "$dir/.packages.sha256" ] || return 1
    [ "$(cat "$dir/.packages.sha256" 2>/dev/null || true)" = "$PKG_HASH" ] || return 1
    count="$(find "$dir" -maxdepth 1 -name '*.deb' | wc -l | tr -d ' ')"
    [ "$count" -ge 100 ] || return 1
    empties="$(find "$dir" -maxdepth 1 -name '*.deb' -size 0 | wc -l | tr -d ' ')"
    [ "$empties" -eq 0 ] || return 1
    return 0
}
clean_apt_stage() {
    local stage="$1"
    if [ -e "$stage" ] || [ -L "$stage" ]; then
        if ! rm -rf -- "$stage"; then
            warn "Could not clear apt staging directory ${stage}; refusing to reuse dirty staging directory"
            return 1
        fi
    fi
    if [ -e "$stage" ] || [ -L "$stage" ]; then
        warn "Apt staging directory ${stage} still exists after cleanup; refusing to reuse dirty staging directory"
        return 1
    fi
    return 0
}
apt_stage_non_owner_entries() {
    local stage="$1"
    local output status=0
    output="$(find "$stage" ! -user "$(id -u)" -print)" || status=$?
    if [ "$status" -ne 0 ]; then
        return "$status"
    fi
    printf '%s' "$output"
}
run_apt_download() {
    # Every attempt starts from a completely fresh directory. If the previous
    # attempt or a failed cleanup left root-owned partial data behind, refuse
    # to run docker against it instead of silently reusing the dirty stage.
    if ! clean_apt_stage "$APT_STAGE"; then
        return 1
    fi
    if ! mkdir -p "$APT_STAGE"; then
        warn "Could not create apt staging directory ${APT_STAGE}"
        return 1
    fi
    if [ ! -d "$APT_STAGE" ] || [ -L "$APT_STAGE" ]; then
        warn "Apt staging directory ${APT_STAGE} is not a real directory"
        return 1
    fi
    if ! docker run --rm --network host \
        -v /etc/ssl/certs:/etc/ssl/certs:ro \
        -v "$APT_STAGE:/debs" \
        -v "$ROOT/scripts/packages.txt:/packages.txt:ro" \
        -e APT_MIRROR="$APT_MIRROR" -e APT_MIRROR_FROM="$APT_MIRROR_FROM" \
        -e APT_RETRIES="$APT_RETRIES" -e APT_TIMEOUT="$APT_TIMEOUT" \
        ubuntu:24.04 bash -c '
            set -euo pipefail
            cleanup_apt_stage_entries() {
                mount_uid="$(stat -c "%u" /debs)" || return 1
                mount_gid="$(stat -c "%g" /debs)" || return 1
                rm -rf /debs/partial /debs/lock || return 1
                if [ -e /debs/partial ] || [ -L /debs/partial ] || [ -e /debs/lock ] || [ -L /debs/lock ]; then
                    echo "prepare: could not remove /debs/partial or /debs/lock" >&2
                    return 1
                fi
                offender="$(find /debs -mindepth 1 ! -user "${mount_uid}" -print)" || return 1
                if [ -n "$offender" ]; then
                    chown -R -- "${mount_uid}:${mount_gid}" /debs || return 1
                    offender="$(find /debs -mindepth 1 ! -user "${mount_uid}" -print)" || return 1
                    if [ -n "$offender" ]; then
                        echo "prepare: /debs still contains entries not owned by mount uid ${mount_uid}: ${offender}" >&2
                        return 1
                    fi
                fi
                return 0
            }
            on_apt_exit() {
                status=$?
                trap - EXIT
                if ! cleanup_apt_stage_entries; then
                    echo "prepare: failed to clean /debs or restore ownership on exit" >&2
                    status=1
                fi
                exit "$status"
            }
            trap on_apt_exit EXIT
            printf "Acquire::Retries \"%s\";\nAcquire::http::Timeout \"%s\";\nAcquire::https::Timeout \"%s\";\nAPT::Update::Error-Mode \"any\";\n" \
                "$APT_RETRIES" "$APT_TIMEOUT" "$APT_TIMEOUT" \
                > /etc/apt/apt.conf.d/99multica-retries
            sed -i "s@${APT_MIRROR_FROM}@${APT_MIRROR}@g; s@http://security.ubuntu.com/ubuntu@${APT_MIRROR}@g" \
                /etc/apt/sources.list.d/ubuntu.sources
            if ! apt-get update -qq -o APT::Update::Error-Mode=any; then
                echo "prepare: apt-get update failed for ${APT_MIRROR}" >&2
                exit 1
            fi
            if ! apt-get install -y --no-install-recommends --download-only \
                -o Dir::Cache::archives=/debs $(cat /packages.txt); then
                echo "prepare: apt-get download failed for ${APT_MIRROR}" >&2
                exit 1
            fi
            # apt leaves root/_apt-owned entries ("partial" and "lock") the
            # host user cannot read and downloaded .debs owned by root; clear
            # both entries, restore ownership to the mount directory owner and
            # verify on every exit path (the EXIT trap covers update/download
            # failures as well).
            if ! cleanup_apt_stage_entries; then
                echo "prepare: could not clean /debs or restore ownership" >&2
                exit 1
            fi
            count=0
            for deb in /debs/*.deb; do
                [ -f "$deb" ] || continue
                dpkg-deb --info "$deb" >/dev/null
                count=$((count + 1))
            done
            if [ "$count" -lt 100 ]; then
                echo "prepare: only $count .deb files downloaded" >&2
                exit 1
            fi
        '; then
        # Best-effort host cleanup for the next retry; it will still verify a
        # clean stage before invoking docker again.
        clean_apt_stage "$APT_STAGE" || true
        return 1
    fi
    if [ -e "$APT_STAGE/partial" ] || [ -L "$APT_STAGE/partial" ]; then
        warn "Apt staging directory still contains partial after container exit; refusing package set"
        clean_apt_stage "$APT_STAGE" || true
        return 1
    fi
    if [ -e "$APT_STAGE/lock" ] || [ -L "$APT_STAGE/lock" ]; then
        warn "Apt staging directory still contains lock after container exit; refusing package set"
        clean_apt_stage "$APT_STAGE" || true
        return 1
    fi
    local non_owner first_entry
    if ! non_owner="$(apt_stage_non_owner_entries "$APT_STAGE")"; then
        warn "Could not inspect apt staging directory ownership in ${APT_STAGE}; refusing package set"
        clean_apt_stage "$APT_STAGE" || true
        return 1
    fi
    if [ -n "$non_owner" ]; then
        first_entry="${non_owner%%$'\n'*}"
        warn "Apt staging directory contains entries not owned by the current user ($(id -u)): ${first_entry}; refusing package set"
        clean_apt_stage "$APT_STAGE" || true
        return 1
    fi
    return 0
}
if [ "$FORCE" = 1 ] || ! deb_cache_ready "$OFFLINE/debs"; then
    info "Downloading .deb packages via ${APT_MIRROR}"
    if ! retry "download .deb packages via $APT_MIRROR" run_apt_download; then
        die "Could not download .deb packages via ${APT_MIRROR} after retries; keeping the existing package directory and stamp; check network/proxy (HTTPS_PROXY/HTTP_PROXY)"
    fi
    if [ -e "$APT_STAGE/partial" ] || [ -L "$APT_STAGE/partial" ]; then
        die "Apt staging directory ${APT_STAGE} still contains partial; keeping the existing package directory and stamp"
    fi
    if [ -e "$APT_STAGE/lock" ] || [ -L "$APT_STAGE/lock" ]; then
        die "Apt staging directory ${APT_STAGE} still contains lock; keeping the existing package directory and stamp"
    fi
    if ! NON_OWNER_ENTRIES="$(apt_stage_non_owner_entries "$APT_STAGE")"; then
        die "Could not inspect apt staging directory ${APT_STAGE} entries for ownership; keeping the existing package directory and stamp"
    fi
    if [ -n "$NON_OWNER_ENTRIES" ]; then
        FIRST_NON_OWNER="${NON_OWNER_ENTRIES%%$'\n'*}"
        die "Apt staging directory ${APT_STAGE} contains entries not owned by the current user ($(id -u)): ${FIRST_NON_OWNER}; keeping the existing package directory and stamp"
    fi
    DEB_COUNT="$(find "$APT_STAGE" -maxdepth 1 -name '*.deb' | wc -l | tr -d ' ')"
    [ "$DEB_COUNT" -ge 100 ] || die "Only ${DEB_COUNT} .deb files downloaded; keeping the existing package directory and stamp"
    EMPTY_DEBS="$(find "$APT_STAGE" -maxdepth 1 -name '*.deb' -size 0 | wc -l | tr -d ' ')"
    [ "$EMPTY_DEBS" -eq 0 ] || die "Downloaded .deb set contains ${EMPTY_DEBS} empty file(s); keeping the existing package directory and stamp"
    if ! printf '%s\n' "$PKG_HASH" > "$APT_STAGE/.packages.sha256"; then
        die "Could not write the .deb package stamp; keeping the existing package directory and stamp"
    fi
    swap_cache_dir "$APT_STAGE" "$OFFLINE/debs" "apt package cache"
    ok "${DEB_COUNT} .deb packages ($(du -sh "$OFFLINE/debs" | cut -f1))"
else
    DEB_COUNT="$(find "$OFFLINE/debs" -maxdepth 1 -name '*.deb' | wc -l | tr -d ' ')"
    ok "${DEB_COUNT} .deb packages already present"
fi

mkdir -p "$ROOT/data/multica"
# Root-owned leftovers from an earlier compose run would break the login write.
if [ ! -w "$ROOT/data/multica" ]; then
    docker run --rm -v "$ROOT/data:/data" ubuntu:24.04 \
        chown -R "$(id -u):$(id -g)" /data/multica
fi
ok "Offline assets ready ($(du -sh "$OFFLINE" | cut -f1)). Next: docker compose build"
