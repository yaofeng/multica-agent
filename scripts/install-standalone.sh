#!/usr/bin/env bash
#
# Install the Multica Web standalone native (systemd --user) distribution.
# The bundle directory is this script's directory unless --source-dir is given.
set -euo pipefail

die() { echo "install-standalone: $*" >&2; exit 1; }
info() { echo "install-standalone: $*"; }
warn() { echo "install-standalone: warning: $*" >&2; }

# Replace $2 with $1. GNU mv -T and BSD mv -h operate on the destination link
# itself instead of moving the source inside the directory a symlink points to.
# A plain `mv -f $tmp current` silently moves $tmp into the version directory
# referenced by $current while returning 0, leaving current unchanged.
move_replace() {
    local src="$1" dest="$2"
    if [ -d "$dest" ] && [ ! -L "$dest" ]; then
        return 1
    fi
    if ! mv -Tf "$src" "$dest" 2>/dev/null; then
        if ! mv -fh "$src" "$dest" 2>/dev/null; then
            rm -f "$dest" || return 1
            mv -f "$src" "$dest" || return 1
        fi
    fi
}

# Atomically point the symlink at $2 to $1 using a unique temporary link in the
# same directory, cleaning the temporary link up on every outcome.
replace_symlink() {
    local target="$1" dest="$2" dir base tmp_link
    dir="$(dirname "$dest")"
    base="$(basename "$dest")"
    tmp_link="$dir/.${base}.tmp.$$"
    rm -f "$tmp_link"
    if ! ln -s "$target" "$tmp_link"; then
        rm -f "$tmp_link"
        return 1
    fi
    if ! move_replace "$tmp_link" "$dest"; then
        rm -f "$tmp_link"
        return 1
    fi
    rm -f "$tmp_link"
}

usage() {
    cat <<'USAGE'
usage: install-standalone.sh [--version VERSION] [--source-dir DIR] [--install-dir DIR]
                             [--profile PROFILE] [--offline] [--skip-cli] [--no-start]

Installs runtime-manager into ~/.local/lib/multica-web/<version>, switches the
current symlink, creates ~/.local/bin command symlinks, runs web-init (only
fills missing secrets), installs any bundled @multica-ai/dsh-runtime bundle
into the stable data directory and configures MULTICA_DSH_PROFILE_BUNDLE when
unset, stages bundled offline npm/pnpm dependency tarballs into the stable
data directory for automatic repair, installs systemd --user unit files and
enables multica-web.service.
--offline also installs the bundled verified multica CLI without network
access. --skip-cli keeps the host CLI untouched.
USAGE
}

VERSION=""
SOURCE_DIR=""
INSTALL_BASE_OVERRIDE=""
PROFILE="main"
OFFLINE=0
SKIP_CLI=0
NO_START=0
while [ $# -gt 0 ]; do
    case "$1" in
        --version) [ $# -ge 2 ] || die "--version requires a value"; VERSION="$2"; shift 2 ;;
        --version=*) VERSION="${1#*=}"; shift ;;
        --source-dir) [ $# -ge 2 ] || die "--source-dir requires a value"; SOURCE_DIR="$2"; shift 2 ;;
        --source-dir=*) SOURCE_DIR="${1#*=}"; shift ;;
        --install-dir) [ $# -ge 2 ] || die "--install-dir requires a value"; INSTALL_BASE_OVERRIDE="$2"; shift 2 ;;
        --install-dir=*) INSTALL_BASE_OVERRIDE="${1#*=}"; shift ;;
        --profile) [ $# -ge 2 ] || die "--profile requires a value"; PROFILE="$2"; shift 2 ;;
        --profile=*) PROFILE="${1#*=}"; shift ;;
        --offline) OFFLINE=1; shift ;;
        --skip-cli) SKIP_CLI=1; shift ;;
        --no-start) NO_START=1; shift ;;
        -h|--help) usage; exit 0 ;;
        *) die "unknown argument: $1 (try --help)" ;;
    esac
done

[ -n "${HOME:-}" ] || die "HOME is not set"
if [ -z "$SOURCE_DIR" ]; then
    SOURCE_DIR="$(cd "$(dirname "$0")" && pwd)"
fi
[ -d "$SOURCE_DIR" ] || die "source directory not found: $SOURCE_DIR"
if [ -z "$VERSION" ]; then
    [ -f "$SOURCE_DIR/VERSION" ] || die "--version is required (no VERSION file in bundle)"
    VERSION="$(tr -d ' \r\n' < "$SOURCE_DIR/VERSION")"
fi
case "$VERSION" in
    ''|*[!0-9A-Za-z._-]*) die "invalid version: $VERSION" ;;
esac
case "$PROFILE" in
    ''|*[!0-9A-Za-z._-]*) die "invalid profile: $PROFILE" ;;
esac
[ -f "$SOURCE_DIR/runtime-manager" ] || die "bundle is missing runtime-manager"
[ -d "$SOURCE_DIR/systemd" ] || die "bundle is missing systemd unit templates"
[ -f "$SOURCE_DIR/install-standalone.sh" ] || die "bundle is missing install-standalone.sh"

HOME_DIR="$HOME"
LIB_ROOT="${INSTALL_BASE_OVERRIDE:-$HOME_DIR/.local/lib/multica-web}"
if [ -n "$INSTALL_BASE_OVERRIDE" ]; then
    BIN_DIR="$INSTALL_BASE_OVERRIDE/bin"
    LIB_ROOT="$INSTALL_BASE_OVERRIDE/lib/multica-web"
else
    BIN_DIR="${MULTICA_CLI_INSTALL_DIR:-$HOME_DIR/.local/bin}"
fi
CONFIG_DIR="$HOME_DIR/.config/multica-web"
DATA_DIR="$HOME_DIR/.local/share/multica-web"
HARNESS_DIR="${MULTICA_HARNESS_DIR:-$HOME_DIR/.local/share/multica-harness}"
HARNESS_BIN="$HARNESS_DIR/bin"
UNIT_DIR="$HOME_DIR/.config/systemd/user"
VERSION_DIR="$LIB_ROOT/$VERSION"
DAEMON_UNIT="multica-daemon@${PROFILE}.service"

mkdir -p "$LIB_ROOT" "$VERSION_DIR" "$BIN_DIR" "$CONFIG_DIR" "$UNIT_DIR"
# Secrets, TLS and state directories are created by web-init with 0700; do not
# pre-populate the host directory before its pristine-deployment check.
chmod 0700 "$CONFIG_DIR" 2>/dev/null || true

# Install runtime-manager atomically into the version directory.
tmp_bin="$VERSION_DIR/.runtime-manager.tmp.$$"
cp "$SOURCE_DIR/runtime-manager" "$tmp_bin"
chmod 0755 "$tmp_bin"
move_replace "$tmp_bin" "$VERSION_DIR/runtime-manager" \
    || { rm -f "$tmp_bin"; die "failed to install runtime-manager into $VERSION_DIR"; }
if [ -f "$SOURCE_DIR/README.md" ]; then
    cp "$SOURCE_DIR/README.md" "$VERSION_DIR/README.md"
    chmod 0644 "$VERSION_DIR/README.md"
fi

replace_symlink "$VERSION" "$LIB_ROOT/current" \
    || die "failed to switch $LIB_ROOT/current to $VERSION"
for name in runtime-manager render-config multica-codex-wrapper multica-dsh-wrapper; do
    replace_symlink "../lib/multica-web/current/runtime-manager" "$BIN_DIR/$name" \
        || die "failed to link $BIN_DIR/$name"
done

# Initialize administrator password, secrets, TLS material and state directory.
# web-init only fills missing files and never overwrites existing secrets.
MULTICA_NATIVE_MODE=1 MULTICA_DEPLOY_MODE=native "$VERSION_DIR/runtime-manager" web-init \
    --host-dir "$CONFIG_DIR" \
    --secrets-dir "$CONFIG_DIR/secrets" \
    --tls-dir "$CONFIG_DIR/tls" \
    --state-dir "$DATA_DIR" >/dev/null

# Install the release-bundled @multica-ai/dsh-runtime tgz into a stable data
# directory (survives version switches) and point MULTICA_DSH_PROFILE_BUNDLE at
# it unless the operator already configured the variable. This keeps fresh
# standalone installs working offline without asking users to build the bundle
# from GitHub themselves.
DSH_BUNDLE_SRC="$SOURCE_DIR/dsh-bundle/dsh-runtime.tgz"
DSH_BUNDLE_DIR="$DATA_DIR/dsh-bundle"
DSH_BUNDLE_DEST="$DSH_BUNDLE_DIR/dsh-runtime.tgz"
DSH_BUNDLE_DEFAULT_ENV=0
ENV_FILE="$CONFIG_DIR/env"
if [ -f "$DSH_BUNDLE_SRC" ]; then
    mkdir -p "$DSH_BUNDLE_DIR"
    chmod 0700 "$DSH_BUNDLE_DIR" 2>/dev/null || true
    tmp_bundle="$DSH_BUNDLE_DIR/.dsh-runtime.tgz.tmp.$$"
    cp "$DSH_BUNDLE_SRC" "$tmp_bundle" || { rm -f "$tmp_bundle"; die "failed to stage DSH runtime bundle"; }
    chmod 0644 "$tmp_bundle" || { rm -f "$tmp_bundle"; die "failed to set DSH runtime bundle permissions"; }
    move_replace "$tmp_bundle" "$DSH_BUNDLE_DEST" \
        || { rm -f "$tmp_bundle"; die "failed to install DSH runtime bundle at $DSH_BUNDLE_DEST"; }
    if [ -f "$ENV_FILE" ] && grep -Eq '^[[:space:]]*(export[[:space:]]+)?MULTICA_DSH_PROFILE_BUNDLE=' "$ENV_FILE"; then
        info "installed bundled DSH runtime bundle; preserving existing MULTICA_DSH_PROFILE_BUNDLE in $ENV_FILE"
    else
        if [ -f "$ENV_FILE" ] && [ -s "$ENV_FILE" ] && [ -n "$(tail -c 1 "$ENV_FILE" 2>/dev/null || true)" ]; then
            printf '\n' >> "$ENV_FILE"
        fi
        (
            umask 077
            printf '# Installed from the standalone release; override or remove to disable automatic DSH profile setup.\nMULTICA_DSH_PROFILE_BUNDLE=%s\n' "$DSH_BUNDLE_DEST" >> "$ENV_FILE"
        )
        DSH_BUNDLE_DEFAULT_ENV=1
        info "installed bundled DSH runtime bundle at $DSH_BUNDLE_DEST"
    fi
fi

# Stage release-bundled offline npm/pnpm tarballs in the stable data directory.
# Web uses them automatically for root-free dependency repair when no explicit
# MULTICA_NPM_BUNDLE / MULTICA_PNPM_BUNDLE override is configured.
DEPS_BUNDLE_DIR="$DATA_DIR/deps"
for dep_name in npm pnpm; do
    dep_src="$SOURCE_DIR/deps/$dep_name.tgz"
    [ -f "$dep_src" ] || continue
    mkdir -p "$DEPS_BUNDLE_DIR"
    chmod 0700 "$DEPS_BUNDLE_DIR" 2>/dev/null || true
    dep_tmp="$DEPS_BUNDLE_DIR/.$dep_name.tgz.tmp.$$"
    cp "$dep_src" "$dep_tmp" || { rm -f "$dep_tmp"; die "failed to stage offline $dep_name dependency bundle"; }
    chmod 0644 "$dep_tmp" || { rm -f "$dep_tmp"; die "failed to set offline $dep_name bundle permissions"; }
    move_replace "$dep_tmp" "$DEPS_BUNDLE_DIR/$dep_name.tgz" \
        || { rm -f "$dep_tmp"; die "failed to install offline $dep_name dependency bundle at $DEPS_BUNDLE_DIR/$dep_name.tgz"; }
    info "installed bundled offline $dep_name dependency bundle at $DEPS_BUNDLE_DIR/$dep_name.tgz"
done

# Optionally install the bundled verified multica CLI into ~/.local/bin.
if [ "$SKIP_CLI" = "0" ]; then
    if [ -f "$SOURCE_DIR/multica" ]; then
        cli_version=""
        if [ -f "$SOURCE_DIR/multica.version" ]; then
            cli_version="$(head -n 1 "$SOURCE_DIR/multica.version" | tr -d ' \r\n')"
        fi
        if [ -z "$cli_version" ]; then
            cli_version="${MULTICA_VERSION:-0.17.1}"
        fi
        "$VERSION_DIR/runtime-manager" install-cli \
            --version "$cli_version" \
            --install-dir "$BIN_DIR" \
            --offline-dir "$SOURCE_DIR"
    elif [ "$OFFLINE" = "1" ]; then
        die "offline bundle is missing the bundled multica binary (use --skip-cli to install without it)"
    else
        warn "bundle has no bundled multica binary; keeping existing host CLI"
    fi
fi

sed_escape() { printf '%s' "$1" | sed -e 's/[\\&|]/\\&/g'; }
render_unit() {
    local src="$1" dst="$2"
    local h p hst du bd hb
    h="$(sed_escape "$HOME_DIR")"
    p="$(sed_escape "$PROFILE")"
    hst="$(sed_escape "$(hostname 2>/dev/null || echo multica-host)")"
    du="$(sed_escape "$DAEMON_UNIT")"
    bd="$(sed_escape "$BIN_DIR")"
    hb="$(sed_escape "$HARNESS_BIN")"
    sed -e "s|@HOME@|$h|g" \
        -e "s|@PROFILE@|$p|g" \
        -e "s|@HOSTNAME@|$hst|g" \
        -e "s|@DAEMON_UNIT@|$du|g" \
        -e "s|@BIN_DIR@|$bd|g" \
        -e "s|@HARNESS_BIN@|$hb|g" \
        "$src" > "$dst.tmp.$$"
    chmod 0644 "$dst.tmp.$$"
    move_replace "$dst.tmp.$$" "$dst" || { rm -f "$dst.tmp.$$"; die "failed to install unit file $dst"; }
}
render_unit "$SOURCE_DIR/systemd/multica-web.service" "$UNIT_DIR/multica-web.service"
render_unit "$SOURCE_DIR/systemd/multica-daemon@.service" "$UNIT_DIR/multica-daemon@.service"

# EnvironmentFile is loaded after Environment=, so an old generated daemon.env
# would otherwise override the refreshed unit PATH (and keep a stale managed
# Claude path) when the daemon is restarted directly with systemctl. Update only
# the generated PATH/MULTICA_CLAUDE_PATH lines and preserve every other variable.
refresh_daemon_env_file() {
    local env_file="$CONFIG_DIR/daemon.env"
    [ -f "$env_file" ] || return 0
    local tmp="$env_file.tmp.$$"
    local canonical_path line has_dsh_bundle=0
    canonical_path="$HARNESS_BIN:$BIN_DIR:/usr/local/bin:/usr/bin:/bin"
    : > "$tmp"
    chmod 0600 "$tmp" 2>/dev/null || true
    while IFS= read -r line || [ -n "$line" ]; do
        case "$line" in
            PATH=*|MULTICA_CLAUDE_PATH=*) continue ;;
            MULTICA_DSH_PROFILE_BUNDLE=*) has_dsh_bundle=1 ;;
        esac
        printf '%s\n' "$line" >> "$tmp"
    done < "$env_file"
    printf 'PATH=%s\n' "$canonical_path" >> "$tmp"
    if [ -x "$HARNESS_BIN/claude" ]; then
        printf 'MULTICA_CLAUDE_PATH=%s\n' "$HARNESS_BIN/claude" >> "$tmp"
    fi
    if [ "$DSH_BUNDLE_DEFAULT_ENV" = "1" ] && [ "$has_dsh_bundle" = "0" ]; then
        printf 'MULTICA_DSH_PROFILE_BUNDLE=%s\n' "$DSH_BUNDLE_DEST" >> "$tmp"
    fi
    if ! move_replace "$tmp" "$env_file"; then
        rm -f "$tmp"
        die "failed to refresh daemon environment file $env_file"
    fi
    chmod 0600 "$env_file" 2>/dev/null || true
}
refresh_daemon_env_file

if [ "$NO_START" = "1" ]; then
    info "installed version $VERSION at $VERSION_DIR (service start skipped)"
    exit 0
fi

SYSTEMCTL="${SYSTEMCTL:-systemctl}"
if command -v "$SYSTEMCTL" >/dev/null 2>&1; then
    if "$SYSTEMCTL" --user daemon-reload; then
        if "$SYSTEMCTL" --user enable --now multica-web.service; then
            info "enabled and started multica-web.service"
        else
            warn "could not enable/start multica-web.service; run: systemctl --user enable --now multica-web.service"
        fi
    else
        warn "systemd --user is not available; run manually after login: systemctl --user daemon-reload && systemctl --user enable --now multica-web.service"
    fi
else
    warn "systemctl not found; enable multica-web.service manually on a systemd host"
fi
cat <<INFO
install-standalone: installed version $VERSION at $VERSION_DIR
install-standalone: admin password file: $CONFIG_DIR/admin-password.txt (read it locally; keep it private)
install-standalone: Web console: http://127.0.0.1:18443 (use SSH port forwarding if remote)
install-standalone: for headless hosts run: sudo loginctl enable-linger $(id -un 2>/dev/null || echo user)
install-standalone: start the managed daemon from the Web page or: systemctl --user enable --now $DAEMON_UNIT
INFO
