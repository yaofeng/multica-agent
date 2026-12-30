#!/usr/bin/env bash
#
# Hermetic regression checks for scripts/install-standalone.sh upgrades.
#
# Reproduces the broken upgrade path where `current` is a symlink to a version
# directory: a plain `mv -f $tmp current` moved the new temporary link inside
# the old version directory and left `current` pointing at the old version.
# Verifies install v1 -> upgrade to v2 -> rollback to v1 switches `current`
# atomically, updates the runnable binary, and leaves no temporary links.
#
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
INSTALLER="$ROOT/scripts/install-standalone.sh"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/multica-install-standalone.XXXXXX")"
cleanup() { rm -rf "$TMP"; }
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

make_bundle() {
    local dir="$1" version="$2"
    mkdir -p "$dir/systemd"
    cp "$INSTALLER" "$dir/install-standalone.sh"
    chmod 0755 "$dir/install-standalone.sh"
    cat >"$dir/runtime-manager" <<EOF
#!/usr/bin/env bash
if [ "\${1:-}" = "web-init" ]; then
    exit 0
fi
printf '%s\n' "$version"
EOF
    chmod 0755 "$dir/runtime-manager"
    cat >"$dir/systemd/multica-web.service" <<EOF
unit $version
Environment=PATH=@HARNESS_BIN@:@BIN_DIR@:/usr/local/bin:/usr/bin:/bin
EOF
    cat >"$dir/systemd/multica-daemon@.service" <<EOF
unit $version
Environment=PATH=@HARNESS_BIN@:@BIN_DIR@:/usr/local/bin:/usr/bin:/bin
EOF
    printf '%s\n' "$version" >"$dir/VERSION"
    printf '# standalone %s\n' "$version" >"$dir/README.md"
    mkdir -p "$dir/dsh-bundle" "$dir/deps"
    printf 'dsh-bundle-%s\n' "$version" >"$dir/dsh-bundle/dsh-runtime.tgz"
    printf 'npm-bundle-%s\n' "$version" >"$dir/deps/npm.tgz"
    printf 'pnpm-bundle-%s\n' "$version" >"$dir/deps/pnpm.tgz"
}

run_install() {
    local bundle="$1" version="$2"
    HOME="$TMP/home" bash "$bundle/install-standalone.sh" \
        --version "$version" --skip-cli --no-start --install-dir "$TMP/base" \
        >"$TMP/install-$version.log" 2>&1
}

LIB_ROOT="$TMP/base/lib/multica-web"
BIN_DIR="$TMP/base/bin"

make_bundle "$TMP/bundle-v1" "0.1.0-v1"
make_bundle "$TMP/bundle-v2" "0.1.0-v2"

no_temp_links() {
    [ -z "$(find "$LIB_ROOT" "$BIN_DIR" -name '.*.tmp.*' -o -name '*current.tmp*' 2>/dev/null)" ]
}

# Compare readlink output of current without following it.
current_target() { readlink "$LIB_ROOT/current"; }
current_binary_version() { "$BIN_DIR/runtime-manager"; }

# 1. First install v1 creates the initial current symlink. Seed daemon.env
# first so we can verify the bundled DSH runtime bundle path is injected there
# as well as into the Web EnvironmentFile.
CONFIG_DIR="$TMP/home/.config/multica-web"
DATA_DIR="$TMP/home/.local/share/multica-web"
DSH_BUNDLE_DEST="$DATA_DIR/dsh-bundle/dsh-runtime.tgz"
DEPS_BUNDLE_DIR="$DATA_DIR/deps"
ENV_FILE="$CONFIG_DIR/env"
mkdir -p "$CONFIG_DIR"
cat >"$CONFIG_DIR/daemon.env" <<'EOF'
MULTICA_SERVER_URL=https://existing.example
PATH=/stale/bin:/usr/bin:/bin
EOF
chmod 0600 "$CONFIG_DIR/daemon.env"
check "initial install v1 succeeds" run_install "$TMP/bundle-v1" "0.1.0-v1"
check "current points to v1 after first install" \
    [ "$(current_target)" = "0.1.0-v1" ]
check "v1 binary runs through current" \
    [ "$(current_binary_version)" = "0.1.0-v1" ]
check "bin command symlink points at current" \
    [ "$(readlink "$BIN_DIR/runtime-manager")" = "../lib/multica-web/current/runtime-manager" ]
check "no temporary links after v1 install" no_temp_links
check "v1 install copies bundled DSH runtime bundle to stable data dir" \
    [ "$(cat "$DSH_BUNDLE_DEST" 2>/dev/null)" = "dsh-bundle-0.1.0-v1" ]
check "v1 install configures MULTICA_DSH_PROFILE_BUNDLE in Web env file" \
    grep -Fqx "MULTICA_DSH_PROFILE_BUNDLE=$DSH_BUNDLE_DEST" "$ENV_FILE"
check "v1 install injects MULTICA_DSH_PROFILE_BUNDLE into existing daemon.env" \
    grep -Fqx "MULTICA_DSH_PROFILE_BUNDLE=$DSH_BUNDLE_DEST" "$CONFIG_DIR/daemon.env"
check "v1 install copies bundled npm dependency bundle to stable data dir" \
    [ "$(cat "$DEPS_BUNDLE_DIR/npm.tgz" 2>/dev/null)" = "npm-bundle-0.1.0-v1" ]
check "v1 install copies bundled pnpm dependency bundle to stable data dir" \
    [ "$(cat "$DEPS_BUNDLE_DIR/pnpm.tgz" 2>/dev/null)" = "pnpm-bundle-0.1.0-v1" ]
check "bundled dependency directory is private" \
    [ "$(stat -c '%a' "$DEPS_BUNDLE_DIR" 2>/dev/null || stat -f '%Lp' "$DEPS_BUNDLE_DIR")" = "700" ]
check "bundle env file is private" \
    [ "$(stat -c '%a' "$ENV_FILE" 2>/dev/null || stat -f '%Lp' "$ENV_FILE")" = "600" ]

HARNESS_BIN="$TMP/home/.local/share/multica-harness/bin"
UNIT_DIR="$TMP/home/.config/systemd/user"
WANT_PATH_LINE="Environment=PATH=$HARNESS_BIN:$BIN_DIR:/usr/local/bin:/usr/bin:/bin"
for unit in multica-daemon@.service multica-web.service; do
    check "$unit renders unified Harness PATH" \
        grep -Fqx "$WANT_PATH_LINE" "$UNIT_DIR/$unit"
    check "$unit leaves no unresolved placeholders" \
        bash -c "! grep -Fq '@HARNESS_BIN@' '$UNIT_DIR/$unit' && ! grep -Fq '@BIN_DIR@' '$UNIT_DIR/$unit'"
done

# 2. Upgrading to v2 must replace the link, not move it into v1's directory,
# and must refresh a stale generated daemon.env so direct systemctl restarts
# do not keep overriding the new unit PATH/Claude path.
DAEMON_ENV="$TMP/home/.config/multica-web/daemon.env"
mkdir -p "$HARNESS_BIN"
printf '#!/usr/bin/env bash\necho "claude 2.1.0"\n' >"$HARNESS_BIN/claude"
chmod 0755 "$HARNESS_BIN/claude"
cat >"$DAEMON_ENV" <<'EOF'
MULTICA_SERVER_URL=https://old.example
MULTICA_WARM_POOL=0
PATH=/stale/bin:/usr/bin:/bin
MULTICA_CLAUDE_PATH=/stale/claude
EOF
chmod 0600 "$DAEMON_ENV"
daemon_env_mode() { stat -c '%a' "$DAEMON_ENV" 2>/dev/null || stat -f '%Lp' "$DAEMON_ENV"; }

check "upgrade install v2 succeeds" run_install "$TMP/bundle-v2" "0.1.0-v2"
check "current points to v2 after upgrade" \
    [ "$(current_target)" = "0.1.0-v2" ]
check "v2 binary runs through current" \
    [ "$(current_binary_version)" = "0.1.0-v2" ]
check "upgrade refreshes daemon.env PATH to harness-first canonical value" \
    grep -Fqx "PATH=$HARNESS_BIN:$BIN_DIR:/usr/local/bin:/usr/bin:/bin" "$DAEMON_ENV"
check "upgrade injects managed MULTICA_CLAUDE_PATH into daemon.env" \
    grep -Fqx "MULTICA_CLAUDE_PATH=$HARNESS_BIN/claude" "$DAEMON_ENV"
check "upgrade daemon.env preserves unrelated variables and drops stale overrides" \
    bash -c "grep -Fqx 'MULTICA_SERVER_URL=https://old.example' '$DAEMON_ENV' && grep -Fqx 'MULTICA_WARM_POOL=0' '$DAEMON_ENV' && ! grep -Fq '/stale/' '$DAEMON_ENV'"
check "refreshed daemon.env remains private" \
    [ "$(daemon_env_mode)" = "600" ]
check "no current.tmp link left inside the v1 directory" \
    [ -z "$(find "$LIB_ROOT/0.1.0-v1" -name '*current.tmp*' 2>/dev/null)" ]
check "no temporary links after v2 upgrade" no_temp_links
check "v2 upgrade refreshes stable DSH runtime bundle" \
    [ "$(cat "$DSH_BUNDLE_DEST" 2>/dev/null)" = "dsh-bundle-0.1.0-v2" ]
check "v2 upgrade keeps the single bundled env entry" \
    [ "$(grep -Fc "MULTICA_DSH_PROFILE_BUNDLE=" "$ENV_FILE")" = "1" ]
check "v2 upgrade refreshes bundled offline npm dependency bundle" \
    [ "$(cat "$DEPS_BUNDLE_DIR/npm.tgz" 2>/dev/null)" = "npm-bundle-0.1.0-v2" ]
check "v2 upgrade refreshes bundled offline pnpm dependency bundle" \
    [ "$(cat "$DEPS_BUNDLE_DIR/pnpm.tgz" 2>/dev/null)" = "pnpm-bundle-0.1.0-v2" ]

# 3. Rolling back by reinstalling v1 switches current back correctly, and
# removes MULTICA_CLAUDE_PATH when the managed Claude install is gone.
rm -f "$HARNESS_BIN/claude"
check "rollback install v1 succeeds" run_install "$TMP/bundle-v1" "0.1.0-v1"
check "current points to v1 after rollback" \
    [ "$(current_target)" = "0.1.0-v1" ]
check "v1 binary runs through current after rollback" \
    [ "$(current_binary_version)" = "0.1.0-v1" ]
check "rollback removes stale MULTICA_CLAUDE_PATH when managed claude is absent" \
    bash -c "! grep -Fq 'MULTICA_CLAUDE_PATH=' '$DAEMON_ENV' && grep -Fqx 'PATH=$HARNESS_BIN:$BIN_DIR:/usr/local/bin:/usr/bin:/bin' '$DAEMON_ENV'"
check "no temporary links after rollback" no_temp_links
check "v1 rollback restores stable DSH runtime bundle content" \
    [ "$(cat "$DSH_BUNDLE_DEST" 2>/dev/null)" = "dsh-bundle-0.1.0-v1" ]

# 4. A preconfigured MULTICA_DSH_PROFILE_BUNDLE must never be overwritten by
# the installer, while the bundled tgz is still copied for later use.
HOME_CUSTOM="$TMP/home-custom"
CUSTOM_CONFIG="$HOME_CUSTOM/.config/multica-web"
CUSTOM_DATA="$HOME_CUSTOM/.local/share/multica-web"
mkdir -p "$CUSTOM_CONFIG"
printf 'MULTICA_DSH_PROFILE_BUNDLE=/opt/custom/dsh-runtime.tgz\n# operator note\n' >"$CUSTOM_CONFIG/env"
if HOME="$HOME_CUSTOM" bash "$TMP/bundle-v2/install-standalone.sh" \
    --version "0.1.0-v2" --skip-cli --no-start --install-dir "$TMP/base-custom" \
    >"$TMP/install-custom.log" 2>&1; then
    pass "custom bundle env install succeeds"
else
    fail "custom bundle env install succeeds"
fi
check "custom MULTICA_DSH_PROFILE_BUNDLE is preserved" \
    grep -Fqx 'MULTICA_DSH_PROFILE_BUNDLE=/opt/custom/dsh-runtime.tgz' "$CUSTOM_CONFIG/env"
check "custom env file keeps operator notes and no duplicate bundle entry" \
    bash -c "grep -Fqx '# operator note' '$CUSTOM_CONFIG/env' && [ \"\$(grep -Fc 'MULTICA_DSH_PROFILE_BUNDLE=' '$CUSTOM_CONFIG/env')\" = '1' ]"
check "bundled tgz is still staged for custom-env install" \
    [ "$(cat "$CUSTOM_DATA/dsh-bundle/dsh-runtime.tgz" 2>/dev/null)" = "dsh-bundle-0.1.0-v2" ]
check "bundled offline dependency bundles are staged for custom-env install" \
    bash -c "[ \"\$(cat '$CUSTOM_DATA/deps/npm.tgz' 2>/dev/null)\" = 'npm-bundle-0.1.0-v2' ] && [ \"\$(cat '$CUSTOM_DATA/deps/pnpm.tgz' 2>/dev/null)\" = 'pnpm-bundle-0.1.0-v2' ]"

echo
if [ "$FAILURES" -eq 0 ]; then
    printf 'SUMMARY: %d passed, 0 failed\n' "$CHECKS"
    exit 0
fi
printf 'SUMMARY: %d passed, %d failed\n' "$((CHECKS - FAILURES))" "$FAILURES"
exit 1
