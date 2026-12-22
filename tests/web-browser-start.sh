#!/usr/bin/env bash
#
# Start a disposable Web-mode deployment for browser (ego-lite) verification.
# It uses the product image and Compose files (including the dedicated
# web-init service) plus a temporary override created under TMPDIR; the host's
# real ~/.claude, ~/.codex, ~/.dsh and ~/workspace are never mounted. The
# deployment stays running after this script exits until
# tests/web-browser-stop.sh is run.
#
# Fixture ownership: Web directories are owned by image user ubuntu (1000:1000)
# with mode 0700 and generated files are 0600, matching production. On a host
# whose user is not uid 1000, read the generated password through a disposable
# same-image uid 1000 container (the printed WEB_BROWSER_PASSWORD_READ_CMD)
# rather than reading the 0600 host file directly; no sudo or permission
# widening is needed. Use that command only inside a controlled session to
# fill the login form or pipe it into a login client; do not copy the value
# into shell variables, command arguments, logs, screenshots or attachments.
# The parent directory stays traversable for the Compose client while the
# leaf directories remain 0700 owned by 1000:1000.
#
# Usage:
#   IMAGE=multica-runtime:<tag> tests/web-browser-start.sh
#   tests/web-browser-stop.sh
#
# Environment:
#   IMAGE            REQUIRED already-built image tag (this script never builds)
#   WEB_PORT         host loopback port (default: a free ephemeral port)
#   WEB_BIND_ADDR    host address the port is published on (default: 127.0.0.1).
#                    The admin server still accepts only loopback Host/SNI; the
#                    readiness probe connects to WEB_BIND_ADDR while sending
#                    127.0.0.1 as Host/SNI. Other machines must reach a loopback
#                    port through local/SSH forwarding (see README.md).
#   WEB_BROWSER_STATE state file written for stop (default: TMPDIR/multica-web-browser.state)
#   TMPDIR           parent for the temporary deployment directory
#
# Requires Docker (daemon and compose plugin), Python 3, curl and coreutils
# timeout.
#
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
IMAGE="${IMAGE:-}"
WEB_BIND_ADDR="${WEB_BIND_ADDR:-127.0.0.1}"
WEB_PORT="${WEB_PORT:-}"
STATE_FILE="${WEB_BROWSER_STATE:-${TMPDIR:-/tmp}/multica-web-browser.state}"
COMPOSE_FILE="$ROOT/docker-compose.yml"
WEB_COMPOSE_FILE="$ROOT/docker-compose.web.yml"
REAL_HOME="${HOME:-}"
REAL_DOCKER_CONFIG="${DOCKER_CONFIG:-}"
RUN_DIR=""
RUN_ID=""
PROJECT=""

usage() {
    awk 'NR == 1 { next } /^set / { exit } { sub(/^# ?/, ""); print }' "$0"
}

for arg in "$@"; do
    case "$arg" in
        -h|--help) usage; exit 0 ;;
        *) echo "unknown argument: $arg" >&2; usage >&2; exit 2 ;;
    esac
done

fail() { echo "FAIL: $*" >&2; exit 1; }
failure_detail() {
    local logfile="$1" line="$2" size="missing"
    if [ -f "$logfile" ]; then
        size="$(wc -c < "$logfile" 2>/dev/null | tr -d ' ')"
    fi
    printf 'assertion at web-browser-start.sh:%s; diagnostic log withheld (%s, %s bytes)' "$line" "$logfile" "$size"
}

[ -n "$IMAGE" ] || fail "IMAGE must be explicitly set to an already-built image tag"
command -v docker >/dev/null 2>&1 || fail "docker CLI not found"
docker info >/dev/null 2>&1 || fail "Docker daemon is not available"
docker compose version >/dev/null 2>&1 || fail "Docker Compose plugin is not available"
command -v python3 >/dev/null 2>&1 || fail "python3 is required"
command -v curl >/dev/null 2>&1 || fail "curl is required"
command -v timeout >/dev/null 2>&1 || fail "coreutils timeout is required"
docker image inspect "$IMAGE" >/dev/null 2>&1 || fail "image $IMAGE not found"

if [ -f "$STATE_FILE" ]; then
    old_project="$(sed -n 's/^PROJECT=//p' "$STATE_FILE" | head -n1)"
    if [ -n "$old_project" ] && docker ps -aq --filter "label=com.docker.compose.project=$old_project" 2>/dev/null | grep -q .; then
        fail "an existing browser deployment is still running ($old_project); run tests/web-browser-stop.sh first"
    fi
    rm -f "$STATE_FILE"
fi

if [ -z "$WEB_PORT" ]; then
    WEB_PORT="$(python3 - "$WEB_BIND_ADDR" <<'PY'
import socket
import sys
addr = sys.argv[1]
s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind((addr, 0))
print(s.getsockname()[1])
s.close()
PY
)"
fi

RUN_ID="$(date +%Y%m%d%H%M%S)-$$"
PROJECT="multica-web-browser-$RUN_ID"
RUN_DIR="$(mktemp -d "${TMPDIR:-/tmp}/multica-web-browser.XXXXXX")"
chmod 0755 "$RUN_DIR"
PROJECT_DIR="$RUN_DIR/project"
HOME_DIR="$RUN_DIR/home"
WORKSPACE_DIR="$RUN_DIR/workspace"
WEB_DIR="$PROJECT_DIR/data/web"
WEB_HOST_DIR="$PROJECT_DIR/data/web-host"
SECRETS_WEB_DIR="$PROJECT_DIR/secrets/web"
TLS_DIR="$PROJECT_DIR/secrets/web-tls"
mkdir -p \
    "$PROJECT_DIR/data/multica" \
    "$WEB_DIR" \
    "$WEB_HOST_DIR" \
    "$SECRETS_WEB_DIR" \
    "$TLS_DIR" \
    "$HOME_DIR/.multica" \
    "$HOME_DIR/.claude" \
    "$HOME_DIR/.codex" \
    "$HOME_DIR/.dsh" \
    "$WORKSPACE_DIR"
chmod 0755 "$RUN_DIR" "$PROJECT_DIR" "$PROJECT_DIR/data" "$PROJECT_DIR/secrets" "$HOME_DIR"
chmod 0700 "$PROJECT_DIR/data/multica" "$WEB_DIR" "$WEB_HOST_DIR" "$SECRETS_WEB_DIR" "$TLS_DIR" \
    "$HOME_DIR/.multica" "$HOME_DIR/.claude" "$HOME_DIR/.codex" "$HOME_DIR/.dsh" "$WORKSPACE_DIR"
: >"$RUN_DIR/empty.env"
printf '%s\n' "$PROJECT" >"$RUN_DIR/.web-browser-project"
chmod 0600 "$RUN_DIR/.web-browser-project"

cat >"$RUN_DIR/compose.override.yml" <<YAML
services:
  runtime:
    image: "${IMAGE}"
    container_name: "${PROJECT}-runtime"
    hostname: "multica-docker"
    restart: "no"
    stdin_open: false
    tty: false
    ports: !override
      - "${WEB_BIND_ADDR}:${WEB_PORT}:8443"
    environment:
      HOME: "/home/ubuntu"
      MULTICA_WEB_MODE: "1"
      MULTICA_WEB_LISTEN: ":8443"
      MULTICA_PROFILE: "main"
      MULTICA_DEVICE_NAME: "multica-docker"
      MULTICA_WORKSPACE: ""
      MULTICA_WORKSPACES_ROOT: "/workspace/.multica-runs"
      MULTICA_TOKEN: ""
      GH_TOKEN: ""
      DEEPSEEK_API_KEY: ""
      DEEPSEEK_BASE_URL: ""
      MAGPIE_BASE_URL: ""
      MAGPIE_API_KEY: ""
      MAGPIE_DEFAULT_MODEL: ""
    volumes:
      - type: bind
        source: "${WORKSPACE_DIR}"
        target: "/workspace"
      - type: bind
        source: "${PROJECT_DIR}/data/multica"
        target: "/home/ubuntu/.multica"
      - type: bind
        source: "${HOME_DIR}/.claude"
        target: "/home/ubuntu/.claude"
      - type: bind
        source: "${HOME_DIR}/.codex"
        target: "/home/ubuntu/.codex"
      - type: bind
        source: "${HOME_DIR}/.dsh"
        target: "/home/ubuntu/.dsh"
      - type: bind
        source: "${WEB_DIR}"
        target: "/var/lib/multica-web"
        bind:
          create_host_path: false
      - type: bind
        source: "${SECRETS_WEB_DIR}"
        target: "/run/secrets"
        read_only: true
        bind:
          create_host_path: false
      - type: bind
        source: "${TLS_DIR}"
        target: "/run/web-tls"
        read_only: true
        bind:
          create_host_path: false
  web-init:
    image: "${IMAGE}"
    volumes:
      - type: bind
        source: "${WEB_HOST_DIR}"
        target: /host-web
        bind:
          create_host_path: false
      - type: bind
        source: "${SECRETS_WEB_DIR}"
        target: /host-secrets
        bind:
          create_host_path: false
      - type: bind
        source: "${TLS_DIR}"
        target: /host-tls
        bind:
          create_host_path: false
      - type: bind
        source: "${WEB_DIR}"
        target: /host-state
        bind:
          create_host_path: false
YAML
chmod 0600 "$RUN_DIR/compose.override.yml"

# Give the fixture the production ownership (image ubuntu 1000:1000, 0700
# directories) using a disposable root container so this works on hosts whose
# test user is not uid 1000. HOME_DIR and the data/secrets parents stay
# host-owned 0755 so Compose can resolve the bind sources.
if ! timeout -k 5 60 docker run --rm --user 0:0 --entrypoint /bin/sh \
    -v "$RUN_DIR:/fixture" "$IMAGE" -c '
set -e
chown 1000:1000 \
  /fixture/project/data/multica \
  /fixture/project/data/web \
  /fixture/project/data/web-host \
  /fixture/project/secrets/web \
  /fixture/project/secrets/web-tls \
  /fixture/home/.multica /fixture/home/.claude \
  /fixture/home/.codex /fixture/home/.dsh \
  /fixture/workspace
chmod 700 \
  /fixture/project/data/multica \
  /fixture/project/data/web \
  /fixture/project/data/web-host \
  /fixture/project/secrets/web \
  /fixture/project/secrets/web-tls \
  /fixture/home/.multica /fixture/home/.claude \
  /fixture/home/.codex /fixture/home/.dsh \
  /fixture/workspace
' >/dev/null 2>&1; then
    fail "could not prepare fixture ownership for image uid 1000"
fi

compose_cmd() {
    local -a env_args=(
        env
        HOME="$HOME_DIR"
        WORKSPACE_DIR="$WORKSPACE_DIR"
        COMPOSE_PROJECT_NAME="$PROJECT"
        MULTICA_WEB_MODE=1
        MULTICA_WEB_PORT="$WEB_PORT"
        MULTICA_PROFILE=main
        MULTICA_DEVICE_NAME=multica-docker
        MULTICA_WORKSPACE=""
        MULTICA_TOKEN=""
        GH_TOKEN=""
        DEEPSEEK_API_KEY=""
        DEEPSEEK_BASE_URL=""
        MAGPIE_BASE_URL=""
        MAGPIE_API_KEY=""
        MAGPIE_DEFAULT_MODEL=""
    )
    if [ -n "$REAL_DOCKER_CONFIG" ]; then
        env_args+=(DOCKER_CONFIG="$REAL_DOCKER_CONFIG")
    elif [ -n "$REAL_HOME" ] && [ -d "$REAL_HOME/.docker" ]; then
        env_args+=(DOCKER_CONFIG="$REAL_HOME/.docker")
    fi
    "${env_args[@]}" docker compose \
        --project-directory "$PROJECT_DIR" \
        --env-file "$RUN_DIR/empty.env" \
        -p "$PROJECT" \
        -f "$COMPOSE_FILE" \
        -f "$WEB_COMPOSE_FILE" \
        -f "$RUN_DIR/compose.override.yml" \
        "$@"
}

remove_run_dir() {
    [ -n "$RUN_DIR" ] && [ -d "$RUN_DIR" ] || return 0
    if docker image inspect "$IMAGE" >/dev/null 2>&1 \
        && timeout -k 5 60 docker run --rm --user 0:0 --entrypoint /bin/sh \
            -v "$RUN_DIR:/cleanup-target" "$IMAGE" \
            -c 'rm -rf /cleanup-target/* /cleanup-target/.[!.]* /cleanup-target/..?*' \
            >/dev/null 2>&1; then
        rmdir "$RUN_DIR" 2>/dev/null || true
        return 0
    fi
    chmod -R u+rwX "$RUN_DIR" 2>/dev/null || true
    rm -rf "$RUN_DIR" 2>/dev/null || true
}

cleanup_on_failure() {
    local status=$?
    if [ "$status" -ne 0 ]; then
        if [ -n "$PROJECT" ] && [ -d "$RUN_DIR" ]; then
            compose_cmd down --timeout 10 --remove-orphans >/dev/null 2>&1 || true
            containers="$(docker ps -aq --filter "label=com.docker.compose.project=$PROJECT" 2>/dev/null || true)"
            if [ -n "$containers" ]; then
                # shellcheck disable=SC2086
                timeout -k 5 15 docker rm -f $containers >/dev/null 2>&1 || true
            fi
        fi
        rm -f "$STATE_FILE"
        remove_run_dir
    fi
    exit "$status"
}
trap cleanup_on_failure EXIT

compose_cmd --profile web-init run --rm --no-deps web-init \
    >"$RUN_DIR/init.log" 2>&1 \
    || fail "web-init failed ($(failure_detail "$RUN_DIR/init.log" "$LINENO"))"

compose_cmd up -d --no-build >"$RUN_DIR/up.log" 2>&1 \
    || fail "docker compose up failed ($(failure_detail "$RUN_DIR/up.log" "$LINENO"))"

URL="https://127.0.0.1:${WEB_PORT}/"
PUBLISH_URL="https://${WEB_BIND_ADDR}:${WEB_PORT}/"
# Connect to the address where Compose actually published the port, while
# keeping loopback Host and TLS SNI so the admin Host whitelist and the
# certificate's loopback SANs stay unchanged.
probe_web() {
    curl -sk --resolve "127.0.0.1:${WEB_PORT}:${WEB_BIND_ADDR}" "$@"
}
status="000"
for _ in $(seq 1 120); do
    status="$(probe_web --max-time 2 -o /dev/null -w '%{http_code}' "$URL" || true)"
    if [ "$status" = "200" ]; then
        break
    fi
    sleep 0.5
done
if [ "$status" != "200" ]; then
    compose_cmd logs --no-color runtime >"$RUN_DIR/startup-failure.log" 2>&1 || true
    fail "web admin did not become ready at $URL via $WEB_BIND_ADDR:${WEB_PORT} (last HTTP status: $status; $(failure_detail "$RUN_DIR/startup-failure.log" "$LINENO"))"
fi

PASSWORD_FILE="$WEB_HOST_DIR/admin-password.txt"
PASSWORD_READ_CMD="docker run --rm --log-driver none --user 1000:1000 --entrypoint /bin/cat -v ${WEB_HOST_DIR}:/host-web:ro ${IMAGE} /host-web/admin-password.txt"
{
    printf 'PROJECT=%s\n' "$PROJECT"
    printf 'RUN_DIR=%s\n' "$RUN_DIR"
    printf 'PORT=%s\n' "$WEB_PORT"
    printf 'BIND_ADDR=%s\n' "$WEB_BIND_ADDR"
    printf 'IMAGE=%s\n' "$IMAGE"
} >"$STATE_FILE.tmp"
chmod 0600 "$STATE_FILE.tmp"
mv "$STATE_FILE.tmp" "$STATE_FILE"

printf 'WEB_BROWSER_PROJECT=%s\n' "$PROJECT"
printf 'WEB_BROWSER_STATE=%s\n' "$STATE_FILE"
printf 'WEB_BROWSER_URL=%s\n' "$URL"
printf 'WEB_BROWSER_PUBLISH_URL=%s\n' "$PUBLISH_URL"
printf 'WEB_BROWSER_PUBLISH_ADDR=%s\n' "${WEB_BIND_ADDR}:${WEB_PORT}"
printf 'WEB_BROWSER_PASSWORD_FILE=%s\n' "$PASSWORD_FILE"
printf 'WEB_BROWSER_PASSWORD_READ_CMD=%s\n' "$PASSWORD_READ_CMD"
printf 'WEB_BROWSER_CERT_FILE=%s\n' "$TLS_DIR/admin.crt"
printf 'WEB_BROWSER_RUN_DIR=%s\n' "$RUN_DIR"
printf 'WEB_BROWSER_URL is the loopback address a browser opens (Host/SNI must stay loopback; other Host values return 421).\n'
printf 'WEB_BROWSER_PUBLISH_URL/%s is where the port is actually published; from another machine forward this host loopback port to it and use SSH local forwarding (see README.md).\n' "WEB_BROWSER_PUBLISH_ADDR"
printf 'Password files are 0600 owned by image uid 1000; on a host whose user is not 1000 run the PASSWORD_READ_CMD above (no sudo, no permission widening). Use it only in a controlled session to fill the login form or pipe into a client; never pass the password in arguments, logs or attachments.\n'
printf 'Stop with: tests/web-browser-stop.sh\n'
