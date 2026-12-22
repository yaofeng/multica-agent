#!/usr/bin/env bash
#
# Stop the disposable Web-mode deployment created by tests/web-browser-start.sh.
# Only the project and temporary directory recorded in the state file are
# removed; the project name and directory marker are validated first.
#
# Usage:
#   tests/web-browser-stop.sh [state-file]
#
# Environment:
#   WEB_BROWSER_STATE state file used by start (default: TMPDIR/multica-web-browser.state)
#
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
STATE_FILE="${WEB_BROWSER_STATE:-${TMPDIR:-/tmp}/multica-web-browser.state}"
if [ "$#" -gt 0 ]; then
    case "$1" in
        -h|--help)
            awk 'NR == 1 { next } /^set / { exit } { sub(/^# ?/, ""); print }' "$0"
            exit 0
            ;;
        *) STATE_FILE="$1" ;;
    esac
fi

fail() { echo "FAIL: $*" >&2; exit 1; }

[ -f "$STATE_FILE" ] || fail "no browser deployment state file: $STATE_FILE"
PROJECT="$(sed -n 's/^PROJECT=//p' "$STATE_FILE" | head -n1)"
RUN_DIR="$(sed -n 's/^RUN_DIR=//p' "$STATE_FILE" | head -n1)"
PORT="$(sed -n 's/^PORT=//p' "$STATE_FILE" | head -n1)"
BIND_ADDR="$(sed -n 's/^BIND_ADDR=//p' "$STATE_FILE" | head -n1)"
IMAGE="$(sed -n 's/^IMAGE=//p' "$STATE_FILE" | head -n1)"
case "$PROJECT" in
    multica-web-browser-*) ;;
    *) fail "refusing project name not created by web-browser-start.sh: $PROJECT" ;;
esac
case "$RUN_DIR" in
    */multica-web-browser.*) ;;
    *) fail "refusing unexpected run directory: $RUN_DIR" ;;
esac
[ -d "$RUN_DIR" ] || fail "deployment directory missing: $RUN_DIR"
marker="$(cat "$RUN_DIR/.web-browser-project" 2>/dev/null || true)"
[ "$marker" = "$PROJECT" ] || fail "run directory marker does not match project $PROJECT"

if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1 && docker compose version >/dev/null 2>&1; then
    if [ -f "$RUN_DIR/compose.override.yml" ]; then
        env HOME="$RUN_DIR/home" \
            WORKSPACE_DIR="$RUN_DIR/workspace" \
            COMPOSE_PROJECT_NAME="$PROJECT" \
            MULTICA_WEB_MODE=1 \
            MULTICA_WEB_PORT="$PORT" \
            MULTICA_TOKEN="" GH_TOKEN="" DEEPSEEK_API_KEY="" DEEPSEEK_BASE_URL="" \
            MAGPIE_BASE_URL="" MAGPIE_API_KEY="" MAGPIE_DEFAULT_MODEL="" \
            docker compose \
            --project-directory "$RUN_DIR/project" \
            --env-file "$RUN_DIR/empty.env" \
            -p "$PROJECT" \
            -f "$ROOT/docker-compose.yml" \
            -f "$ROOT/docker-compose.web.yml" \
            -f "$RUN_DIR/compose.override.yml" \
            down --timeout 10 --remove-orphans >/dev/null 2>&1 || true
    fi
    # Remove only containers labelled with this exact project (handles a
    # missing override or interrupted compose down).
    containers="$(docker ps -aq --filter "label=com.docker.compose.project=$PROJECT" 2>/dev/null || true)"
    if [ -n "$containers" ]; then
        # shellcheck disable=SC2086
        docker rm -f $containers >/dev/null 2>&1 || true
    fi
fi

remove_run_dir() {
    # Web fixture directories are 0700 owned by image uid 1000. On a host whose
    # test user is not 1000, remove the tree in a disposable same-image root
    # container so stop works without sudo or permission widening.
    if [ -n "$IMAGE" ] && command -v docker >/dev/null 2>&1 && docker image inspect "$IMAGE" >/dev/null 2>&1; then
        if [ -n "$(command -v timeout || true)" ]; then
            timeout -k 5 60 docker run --rm --user 0:0 --entrypoint /bin/sh \
                -v "$RUN_DIR:/cleanup-target" "$IMAGE" \
                -c 'rm -rf /cleanup-target/* /cleanup-target/.[!.]* /cleanup-target/..?*' \
                >/dev/null 2>&1 || true
        else
            docker run --rm --user 0:0 --entrypoint /bin/sh \
                -v "$RUN_DIR:/cleanup-target" "$IMAGE" \
                -c 'rm -rf /cleanup-target/* /cleanup-target/.[!.]* /cleanup-target/..?*' \
                >/dev/null 2>&1 || true
        fi
    fi
    if [ -d "$RUN_DIR" ]; then
        chmod -R u+rwX "$RUN_DIR" 2>/dev/null || true
        rm -rf "$RUN_DIR" 2>/dev/null || true
    fi
    if [ -d "$RUN_DIR" ]; then
        fail "could not remove temporary deployment directory: $RUN_DIR"
    fi
}
remove_run_dir
rm -f "$STATE_FILE"
printf 'Stopped browser deployment %s\n' "$PROJECT"
