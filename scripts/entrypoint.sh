#!/usr/bin/env bash
#
# Entrypoint for the Multica runtime container.
#
#   daemon  (default)  log in if needed, pick a workspace, run the daemon
#   login              only perform the login flow (and workspace selection)
#   shell               log in if needed, then open an interactive bash
#   <cmd...>            exec the command as-is
#
set -euo pipefail

PROFILE="${MULTICA_PROFILE:-main}"
SERVER_URL="${MULTICA_SERVER_URL:-https://multica.ai}"
WORKSPACES_ROOT="${MULTICA_WORKSPACES_ROOT:-/workspace/.multica-runs}"
TOKEN_FILE="${MULTICA_TOKEN_FILE:-/run/secrets/multica_pat}"

# Compose always materialises ${VAR:-} entries as empty strings. DSH treats an
# empty DEEPSEEK_BASE_URL as a real (broken) endpoint, so drop it when unset.
[ -n "${DEEPSEEK_BASE_URL:-}" ] || unset DEEPSEEK_BASE_URL
DEVICE_NAME="${MULTICA_DAEMON_DEVICE_NAME:-multica-docker}"

log()  { printf '\033[1;36m[multica-runtime]\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m[multica-runtime]\033[0m %s\n' "$*" >&2; }
die()  { printf '\033[1;31m[multica-runtime]\033[0m %s\n' "$*" >&2; exit 1; }

# gh reads GH_TOKEN from its own environment, but the daemon starts agent tasks
# with a trimmed environment that does not include it, so `gh` there reports
# "not logged in". Persisting the token to gh's config (~/.config/gh/hosts.yml,
# mode 600) makes `gh` and HTTPS git work in every process in the container.
# `--with-token` is non-interactive and idempotent; GH_TOKEN must be cleared
# for that child process or gh refuses to store it. A rejected token or a
# startup-time network failure only warns: it must not keep the container (and
# the daemon) from starting.
setup_gh_auth() {
    [ -n "${GH_TOKEN:-}" ] || return 0
    command -v gh >/dev/null 2>&1 || return 0

    if ! printf '%s' "$GH_TOKEN" | env -u GH_TOKEN -u GITHUB_TOKEN \
        gh auth login --with-token >/dev/null 2>&1; then
        warn "Could not store GH_TOKEN in gh's config; agent tasks may see gh as logged out."
    fi

    # Keep git's credential helper pointed at gh so HTTPS git operations
    # (clone/push) reuse the same token without an interactive login.
    gh auth setup-git >/dev/null 2>&1 \
        || warn "Could not configure git to use gh's credential helper."
}

# `multica auth status` always exits 0 (it only prints the state), so check the
# token the login flow persisted in the profile config instead.
is_logged_in() {
    local cfg="$HOME/.multica/profiles/${PROFILE}/config.json" token
    [ -r "$cfg" ] || return 1
    token="$(jq -r '.token // empty' "$cfg" 2>/dev/null || true)"
    [ -n "$token" ]
}

# Reads the personal access token from $MULTICA_TOKEN, a mounted secret file, or
# an interactive prompt (in that order) and signs the profile in.
do_login() {
    local prompt="${1:-never}"
    local token="${MULTICA_TOKEN:-}"
    if [ -z "$token" ] && [ -r "$TOKEN_FILE" ]; then
        token="$(cat "$TOKEN_FILE")"
    fi
    token="$(printf '%s' "$token" | tr -d '\r\n')"

    log "Signing in to ${SERVER_URL} (profile: ${PROFILE})"
    if [ -n "$token" ]; then
        printf '%s\n' "$token" | multica --profile "$PROFILE" login --token || { warn "Login failed (token rejected?)."; return 1; }
    elif [ "$prompt" = "prompt" ] && [ -t 0 ]; then
        multica --profile "$PROFILE" login --token || { warn "Login failed."; return 1; }
    else
        warn "Not signed in and no token available."
        warn "Set MULTICA_TOKEN in .env (create one at ${SERVER_URL}/settings?tab=tokens),"
        warn "or run: docker compose run --rm runtime login"
        return 1
    fi
    is_logged_in || { warn "Login did not persist."; return 1; }
}

# $1 = prompt|never (interactive token prompt allowed?)
# $2 = "required": propagate failure (used by the login command).
# Otherwise a missing/invalid login stops the container cleanly instead of
# tripping the restart policy in a loop. The daemon never prompts: `up -d`
# allocates a TTY but nothing reads it, so a prompt there would hang forever.
ensure_login() {
    local prompt="${1:-never}" required="${2:-}"
    if is_logged_in; then
        return 0
    fi
    if do_login "$prompt"; then
        return 0
    fi
    if [ "$required" = "required" ]; then
        return 1
    fi
    warn "Not starting the daemon; do the login step, then run 'docker compose up -d'."
    exit 0
}

# Switches the profile's default workspace. Optional: the daemon registers
# runtimes for every workspace the account may connect, the default only
# affects CLI commands and new-issue attribution.
select_workspace() {
    if [ -n "${MULTICA_WORKSPACE:-}" ]; then
        log "Switching to workspace: ${MULTICA_WORKSPACE}"
        multica --profile "$PROFILE" workspace switch "$MULTICA_WORKSPACE" \
            || warn "Could not switch to workspace '${MULTICA_WORKSPACE}'."
        return 0
    fi

    local json slugs count
    json="$(multica --profile "$PROFILE" workspace list --output json 2>/dev/null || true)"
    slugs="$(printf '%s' "$json" \
        | jq -r '[.. | objects | .slug? // empty] | unique | .[]' 2>/dev/null || true)"
    count="$(printf '%s\n' "$slugs" | grep -c . || true)"

    if [ "$count" = "1" ]; then
        log "Selecting the only workspace: ${slugs}"
        multica --profile "$PROFILE" workspace switch "$slugs" >/dev/null \
            || warn "Could not switch to workspace '${slugs}'."
    elif [ "$count" -gt 1 ] 2>/dev/null; then
        if [ -t 0 ]; then
            printf 'Available workspaces:\n%s\n' "$slugs"
            read -r -p "Workspace slug: " answer
            [ -n "$answer" ] && multica --profile "$PROFILE" workspace switch "$answer"
        else
            warn "Multiple workspaces found; set MULTICA_WORKSPACE in .env to pick one."
            warn "Available: $(printf '%s' "$slugs" | paste -sd, -)"
        fi
    fi
}

print_versions() {
    local v
    for v in multica claude codex dsh pnpm gh; do
        printf '  %-8s %s\n' "$v" "$("$v" --version 2>&1 | head -n 1 || true)"
    done
}

is_web_mode() {
    case "${MULTICA_WEB_MODE:-}" in
        1|[Tt][Rr][Uu][Ee]) return 0 ;;
        *) return 1 ;;
    esac
}

# Web mode only cleans up empty Compose placeholders. Non-empty inherited
# values remain available to later segments (inherited state uses the
# environment); the web service never copies them into state.json.
cleanup_web_env() {
    local name
    for name in MULTICA_TOKEN MULTICA_WORKSPACE GH_TOKEN GITHUB_TOKEN \
                DEEPSEEK_API_KEY DEEPSEEK_BASE_URL MAGPIE_BASE_URL \
                MAGPIE_API_KEY MAGPIE_DEFAULT_MODEL; do
        if [ -z "${!name:-}" ]; then
            unset "$name"
        fi
    done
}

cmd="${1:-daemon}"

# Harness tools resolve through the user-writable directory first so daemon,
# terminal, wrappers and Web admin all pick the same version. The image's
# preinstalled CLIs remain available under /opt/multica-harness/initial as the
# offline-restorable initial version. Selection state lives in this directory
# and is persisted by the compose volume across container rebuilds.
HARNESS_DIR="${MULTICA_HARNESS_DIR:-$HOME/.local/share/multica-harness}"
HARNESS_BIN="${HARNESS_DIR}/bin"
filtered_path=""
IFS=':' read -r -a path_parts <<< "${PATH:-}"
for part in "${path_parts[@]}"; do
    [ "$part" = "$HARNESS_BIN" ] && continue
    filtered_path="${filtered_path:+${filtered_path}:}${part}"
done
export PATH="${HARNESS_BIN}${filtered_path:+:${filtered_path}}"
if command -v runtime-manager >/dev/null 2>&1; then
    runtime-manager harness-init >/dev/null 2>&1 \
        || warn "Harness initialization failed; preinstalled CLI versions remain available."
fi

# Web mode is an explicit, separate entry path: it runs first and never
# renders tool configuration, logs in, starts the daemon or dispatches the
# old command modes. It only cleans up the environment, initializes gh auth
# and hands the admin service to tini.
if is_web_mode; then
    cleanup_web_env
    setup_gh_auth
    log "Starting Multica web admin (profile: ${PROFILE})"
    exec tini -- runtime-manager serve
fi

# Legacy login/workspace/daemon paths run behind the shared runtime gate so
# the Web owner and legacy entry cannot race on runtime.lock. tini stays PID 1
# (reaping orphaned descendants); the gate acquires runtime.lock first, then
# reads the per-service pending journal/marker and renders Magpie inside that
# lock before deciding Multica login/daemon. Custom commands use the gate's
# render-only mode under the same lock (lock contention only skips rendering
# with a warning; the custom command still executes).
#
# Re-entry is trusted only when the gate passes an open descriptor referring
# to runtime.lock (its fd number arrives in MULTICA_RUNTIME_GATED_FD). Verify
# it, close it immediately, and drop the variable so later children cannot
# inherit a re-entry marker.
runtime_gate_reentry_fd() {
    local fd="${1:-}" lock_file fd_path fd_stat lock_stat
    case "$fd" in
        ''|*[!0-9]*) return 1 ;;
    esac
    [ "$fd" -ge 3 ] || return 1
    lock_file="$HOME/.multica/web-runtime/runtime.lock"
    [ -e "$lock_file" ] || return 1
    if [ -e "/dev/fd/$fd" ]; then
        fd_path="/dev/fd/$fd"
    elif [ -e "/proc/self/fd/$fd" ]; then
        fd_path="/proc/self/fd/$fd"
    else
        return 1
    fi
    if fd_stat="$(stat -L -c '%d:%i' "$fd_path" 2>/dev/null)"; then
        lock_stat="$(stat -L -c '%d:%i' "$lock_file" 2>/dev/null || true)"
        [ -n "$lock_stat" ] && [ "$fd_stat" = "$lock_stat" ] || return 1
    else
        # macOS /dev/fd reports a different st_dev than the target file; the
        # inode still matches the opened runtime.lock.
        fd_stat="$(stat -L -f '%i' "$fd_path" 2>/dev/null || true)"
        lock_stat="$(stat -L -f '%i' "$lock_file" 2>/dev/null || true)"
        [ -n "$fd_stat" ] && [ "$fd_stat" = "$lock_stat" ] || return 1
    fi
    printf '%s' "$fd"
}

# Capture the re-entry marker and unconditionally remove it from the
# environment before any validation or child process can observe it. Only a
# descriptor that verifies as runtime.lock is closed and trusted.
inherited_gate_fd="${MULTICA_RUNTIME_GATED_FD:-}"
unset MULTICA_RUNTIME_GATED_FD
gated=0
if gate_fd="$(runtime_gate_reentry_fd "$inherited_gate_fd")"; then
    gated=1
    eval "exec ${gate_fd}<&-"
fi

needs_gate=0
case "$cmd" in
    daemon|login|shell) needs_gate=1 ;;
    bash) [ "$#" -le 1 ] && needs_gate=1 ;;
esac
if [ "$needs_gate" = "1" ] && [ "$gated" != "1" ]; then
    blocked_exit=1
    [ "$cmd" = "daemon" ] && blocked_exit=0
    self="${BASH_SOURCE[0]:-$0}"
    render_args=()
    if [ -n "${MAGPIE_BASE_URL:-}" ]; then
        rm_path="$(command -v runtime-manager || true)"
        [ -n "$rm_path" ] && render_args=(--render-command "$rm_path")
    fi
    exec tini -- runtime-manager runtime-gate --blocked-exit-code "$blocked_exit" \
        --service multica --profile "$PROFILE" ${render_args[@]+"${render_args[@]}"} -- "$self" "$@"
fi

# Custom commands render Magpie only through the lock-aware render-only gate;
# blocked/failed rendering never blocks the command itself.
if [ "$needs_gate" = "0" ] && [ "$gated" != "1" ] && [ -n "${MAGPIE_BASE_URL:-}" ]; then
    rm_path="$(command -v runtime-manager || true)"
    if [ -n "$rm_path" ]; then
        runtime-manager runtime-gate --render-only --service magpie --profile "$PROFILE" \
            --render-command "$rm_path" || true
    fi
fi

case "$cmd" in
    daemon)
        setup_gh_auth
        ensure_login never
        select_workspace
        mkdir -p "$WORKSPACES_ROOT"
        log "Starting Multica daemon (profile: ${PROFILE}, workspaces root: ${WORKSPACES_ROOT})"
        print_versions
        exec multica --profile "$PROFILE" daemon start --foreground --no-auto-update \
            --workspaces-root "$WORKSPACES_ROOT" --device-name "$DEVICE_NAME"
        ;;
    login)
        setup_gh_auth
        ensure_login prompt required || exit 1
        select_workspace
        log "Login complete."
        ;;
    shell)
        setup_gh_auth
        ensure_login prompt
        select_workspace
        exec bash -l
        ;;
    bash)
        # Pass through `bash -lc '...'`; only a bare `bash` gets the login flow.
        if [ "$#" -gt 1 ]; then
            exec "$@"
        fi
        setup_gh_auth
        ensure_login prompt
        select_workspace
        exec bash -l
        ;;
    *)
        exec "$@"
        ;;
esac