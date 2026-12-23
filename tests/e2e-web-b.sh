#!/usr/bin/env bash
#
# End-to-end Web Multica B scenarios in isolated containers using the
# synthetic tests/fake-multica CLI.  The script never builds an image: the
# default tag is the candidate tag, and IMAGE can override it with any
# already-built tag.
#
# Covered scenarios:
#   - inherited mounted PAT auto-login and daemon start
#   - saving a new PAT enters need_login; old entry is blocked while Web holds
#     runtime.lock and remains blocked by the persistent takeover marker after
#     Web stops; both direct gate and one-shot old-entry daemon are checked
#   - address change with blank PAT is rejected with the precise reason, not a
#     path-suffix save
#   - takeover login three steps; bad credentials preserve profile bytes/mtime;
#     daemon start failure is retried separately and succeeds
#   - redirect after CONNECT rejected with 目标未获核准 and profile untouched
#   - rebuilding the Web container preserves saved connection/takeover mode
#     and auto-starts the daemon from the still-effective login
#   - clear disables Multica without stopping the running daemon; restore
#     returns to inherited and lets the old entry login again
#   - logs, state.json, pages and API responses contain no synthetic PATs
#   - fake-DOM frontend harness runs with node inside the runtime image and
#     covers confirmation-dialog races, bounded requests, expired tokens and
#     preview ordering; a missing node or failing scenario fails this script
#
# The fake CLI is mounted read-only into the temporary container override; it
# is never copied into, or expected in, the product image.
#
# Usage:
#   tests/e2e-web-b.sh
#   IMAGE=multica-runtime:<tag> tests/e2e-web-b.sh
#   tests/e2e-web-b.sh --self-test
#
# Environment:
#   IMAGE         already-built image tag (default multica-runtime:ppy56-candidate;
#                 this script never builds)
#   WEB_BIND_ADDR published host address (default 127.0.0.1)
#   WEB_PORT      host and container admin port (default: free ephemeral port)
#   E2E_KEEP_TMP  set to 1 to retain the temporary directory
#
# Requires Docker, Python 3 and curl (inside the image). --self-test runs only
# hermetic cleanup negative controls without Docker or an image.
#
set -uo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
IMAGE="${IMAGE:-multica-runtime:ppy56-candidate}"
WEB_BIND_ADDR="${WEB_BIND_ADDR:-127.0.0.1}"
WEB_PORT="${WEB_PORT:-}"
KEEP_TMP="${E2E_KEEP_TMP:-0}"
FAKE_MULTICA="$ROOT/tests/fake-multica"
FAKE_PAT="pat-e2e-synthetic-only-0123456789"
FAKE_PAT2="pat-e2e-synthetic-newonly-9876543210"
TARGET_PORT=19443

NAME="multica-web-b-e2e-$$"
TARGET_CONTAINER="$NAME-target"
NETWORK="$NAME-net"
VOLUME="$NAME-data"
LEGACY_RUNNING="$NAME-legacy-running"
LEGACY_STOPPED="$NAME-legacy-stopped"
LEGACY_RESTORED="$NAME-legacy-restored"
TMP=""
SELF_TEST=0
SELF_TEST_BIN=""
CLEANUP_DOCKER=0

usage() {
    awk 'NR == 1 { next } /^set / { exit } { sub(/^# ?/, ""); print }' "$0"
}

fail() {
    printf 'FAIL: %s\n' "$*" >&2
    exit 1
}

pass() {
    printf 'PASS: %s\n' "$*"
}

cleanup_container() {
    local name="$1" left="" ps_rc=0
    docker rm -f "$name" >/dev/null 2>&1 || true
    left="$(docker ps -aq --filter "name=^/${name}\$" 2>/dev/null)" || ps_rc=$?
    if [ "$ps_rc" -ne 0 ]; then
        printf 'FAIL: cleanup helper failed: docker ps for container %s could not confirm container cleanup\n' "$name" >&2
        return 1
    fi
    if [ -n "$left" ]; then
        printf 'FAIL: cleanup helper failed: container %s still exists after cleanup (%s)\n' "$name" "$left" >&2
        return 1
    fi
    return 0
}

cleanup_volume() {
    local left="" rc=0
    docker volume rm -f "$VOLUME" >/dev/null 2>&1 || true
    left="$(docker volume ls -q --filter "name=^${VOLUME}$" 2>/dev/null)" || rc=$?
    if [ "$rc" -ne 0 ]; then
        printf 'FAIL: cleanup helper failed: docker volume ls for volume %s could not confirm cleanup\n' "$VOLUME" >&2
        return 1
    fi
    if [ -n "$left" ]; then
        printf 'FAIL: cleanup helper failed: volume %s still exists after cleanup (%s)\n' "$VOLUME" "$left" >&2
        return 1
    fi
    return 0
}

cleanup_network() {
    local left="" rc=0
    docker network rm "$NETWORK" >/dev/null 2>&1 || true
    left="$(docker network ls -q --filter "name=^${NETWORK}$" 2>/dev/null)" || rc=$?
    if [ "$rc" -ne 0 ]; then
        printf 'FAIL: cleanup helper failed: docker network ls for network %s could not confirm cleanup\n' "$NETWORK" >&2
        return 1
    fi
    if [ -n "$left" ]; then
        printf 'FAIL: cleanup helper failed: network %s still exists after cleanup (%s)\n' "$NETWORK" "$left" >&2
        return 1
    fi
    return 0
}

cleanup_tmp() {
    if [ -z "${TMP:-}" ] || [ ! -e "$TMP" ]; then
        return 0
    fi
    if [ "${KEEP_TMP:-0}" = "1" ]; then
        printf 'kept temporary directory: %s\n' "$TMP" >&2
        return 0
    fi
    rm -rf "$TMP" 2>/dev/null || true
    if [ -e "$TMP" ]; then
        printf 'FAIL: temporary cleanup left residual path: %s\n' "$TMP" >&2
        return 1
    fi
    return 0
}

cleanup() {
    local status=$? cleanup_status=0
    trap - EXIT INT TERM
    if [ "${CLEANUP_DOCKER:-0}" = "1" ]; then
        if [ -n "${NAME:-}" ]; then
            cleanup_container "$NAME" || cleanup_status=1
        fi
        if [ -n "${TARGET_CONTAINER:-}" ]; then
            cleanup_container "$TARGET_CONTAINER" || cleanup_status=1
        fi
        if [ -n "${LEGACY_RUNNING:-}" ]; then
            cleanup_container "$LEGACY_RUNNING" || cleanup_status=1
        fi
        if [ -n "${LEGACY_STOPPED:-}" ]; then
            cleanup_container "$LEGACY_STOPPED" || cleanup_status=1
        fi
        if [ -n "${LEGACY_RESTORED:-}" ]; then
            cleanup_container "$LEGACY_RESTORED" || cleanup_status=1
        fi
        if [ -n "${NETWORK:-}" ]; then
            cleanup_network || cleanup_status=1
        fi
        if [ -n "${VOLUME:-}" ]; then
            cleanup_volume || cleanup_status=1
        fi
    fi
    cleanup_tmp || cleanup_status=1
    if [ "$cleanup_status" -ne 0 ]; then
        status=1
    fi
    exit "$status"
}

prepare_self_test_docker_stub() {
    SELF_TEST_BIN="$TMP/self-test-bin"
    mkdir -p "$SELF_TEST_BIN" || fail "self-test could not create docker stub directory: $SELF_TEST_BIN"
    cat >"$SELF_TEST_BIN/docker" <<'STUB'
#!/bin/sh
printf '%s\n' "$*" >>"${DOCKER_STUB_LOG:?}"
case "$1" in
    rm)
        exit "${DOCKER_STUB_RM_RC:-0}"
        ;;
    ps)
        [ "${DOCKER_STUB_PS_RC:-0}" = 0 ] || exit "${DOCKER_STUB_PS_RC:-0}"
        printf '%s' "${DOCKER_STUB_PS_OUT:-}"
        exit 0
        ;;
    volume)
        if [ "${2:-}" = "ls" ]; then
            [ "${DOCKER_STUB_VOLUME_LS_RC:-0}" = 0 ] || exit "${DOCKER_STUB_VOLUME_LS_RC:-0}"
            printf '%s' "${DOCKER_STUB_VOLUME_LS_OUT:-}"
            exit 0
        fi
        exit "${DOCKER_STUB_VOLUME_RM_RC:-0}"
        ;;
    network)
        if [ "${2:-}" = "ls" ]; then
            [ "${DOCKER_STUB_NETWORK_LS_RC:-0}" = 0 ] || exit "${DOCKER_STUB_NETWORK_LS_RC:-0}"
            printf '%s' "${DOCKER_STUB_NETWORK_LS_OUT:-}"
            exit 0
        fi
        exit "${DOCKER_STUB_NETWORK_RM_RC:-0}"
        ;;
    *)
        exit 0
        ;;
esac
STUB
    chmod 0755 "$SELF_TEST_BIN/docker" || fail "self-test could not make docker stub executable"
    PATH="$SELF_TEST_BIN:$PATH" command -v docker | grep -Fq "$SELF_TEST_BIN/docker" \
        || fail "self-test docker stub is not first on PATH"
}

# startupAuto holds the process write mutex during daemon.Start's start grace
# window, after the daemon marker appears. Probe with a retry limited to the
# exact busy wording (10 seconds is only this busy-state retry window, not a
# bound on the whole wait: login and each request have their own timeout) until
# a harmless daemon/start call returns 409 daemon 已在运行。 A 200 means the
# probe itself started the daemon and changed the scene, so it must fail, as
# must any other response. Never rely on a fixed sleep.
wait_startup_write_lock() {
    docker exec -i -u ubuntu "$NAME" env WEB_PORT="$WEB_PORT" python3 - <<'PY'
import os
import sys
import time

sys.path.insert(0, os.environ.get("E2E_API_DIR", "/tmp/e2e"))
import api_lib

BUSY = "另一个运行写操作正在进行；请稍后重试。"
RUNNING = "daemon 已在运行。"
client = api_lib.login_client()
deadline = time.monotonic() + 10
last = None
while True:
    code, payload, _ = client.api("POST", "/api/multica/daemon/start", None)
    error = payload.get("error") if isinstance(payload, dict) else None
    if code == 409 and error == RUNNING:
        sys.exit(0)
    if code == 200:
        print(
            f"startup write lock probe changed the scene by starting the daemon: status={code} payload={payload}",
            file=sys.stderr,
        )
        sys.exit(1)
    if code != 409 or error != BUSY:
        print(
            f"startup write lock probe changed the scene or received an unexpected response: status={code} payload={payload}",
            file=sys.stderr,
        )
        sys.exit(1)
    last = error
    if time.monotonic() >= deadline:
        print(f"timed out waiting for startupAuto write lock: {last}", file=sys.stderr)
        sys.exit(1)
    time.sleep(0.05)
PY
}

run_self_test() {
    pass "[self-test] temporary root created and isolated Docker stub prepared"
    prepare_self_test_docker_stub

    local sim_log="$TMP/self-test-docker.log"
    local ok_dir="$TMP/self-test-cleanup-ok"
    mkdir -p "$ok_dir" || fail "self-test could not create cleanup fixture"
    printf 'cleanup\n' >"$ok_dir/file"

    local rc=0 out=""
    out="$(
        export PATH="$SELF_TEST_BIN:$PATH" DOCKER_STUB_LOG="$sim_log" CLEANUP_DOCKER=1
        export TMP="$ok_dir" NAME="self-test-ok" TARGET_CONTAINER="" \
            LEGACY_RUNNING="" LEGACY_STOPPED="" LEGACY_RESTORED="" \
            NETWORK="self-test-net" VOLUME="self-test-vol" KEEP_TMP=0
        cleanup 2>&1
    )" || rc=$?
    if [ "$rc" -ne 0 ]; then
        fail "self-test cleanup success path returned $rc; output: $out"
    fi
    if [ -e "$ok_dir" ]; then
        fail "self-test cleanup success path left temporary tree"
    fi
    if grep -Fq 'rm -f self-test-ok' "$sim_log" \
        && grep -Fq 'volume rm -f self-test-vol' "$sim_log" \
        && grep -Fq 'network rm self-test-net' "$sim_log"; then
        pass "[self-test] cleanup removes container, volume, network and temporary tree"
    else
        fail "self-test cleanup did not issue expected Docker removals: $(cat "$sim_log" 2>/dev/null || true)"
    fi

    local ps_dir="$TMP/self-test-cleanup-ps"
    mkdir -p "$ps_dir" || fail "self-test could not create ps failure fixture"
    rc=0 out=""
    out="$(
        export PATH="$SELF_TEST_BIN:$PATH" DOCKER_STUB_LOG="$sim_log" DOCKER_STUB_PS_RC=1 CLEANUP_DOCKER=1
        export TMP="$ps_dir" NAME="self-test-ps" TARGET_CONTAINER="" \
            LEGACY_RUNNING="" LEGACY_STOPPED="" LEGACY_RESTORED="" \
            NETWORK="" VOLUME="" KEEP_TMP=1
        cleanup 2>&1
    )" || rc=$?
    if [ "$rc" -eq 0 ]; then
        fail "self-test cleanup returned success when docker ps could not confirm cleanup"
    fi
    case "$out" in
        *"FAIL: cleanup helper failed: docker ps"*"could not confirm container cleanup"*)
            pass "[self-test] cleanup fails and reports when docker ps cannot confirm container cleanup"
            ;;
        *)
            fail "self-test cleanup ps failure diagnostic missing: $out"
            ;;
    esac
    rm -rf "$ps_dir" 2>/dev/null || true

    local residual_dir="$TMP/self-test-cleanup-residual"
    mkdir -p "$residual_dir" || fail "self-test could not create residual fixture"
    rc=0 out=""
    out="$(
        export PATH="$SELF_TEST_BIN:$PATH" DOCKER_STUB_LOG="$sim_log" DOCKER_STUB_PS_OUT=leftover-id CLEANUP_DOCKER=1
        export TMP="$residual_dir" NAME="self-test-residual" TARGET_CONTAINER="" \
            LEGACY_RUNNING="" LEGACY_STOPPED="" LEGACY_RESTORED="" \
            NETWORK="" VOLUME="" KEEP_TMP=1
        cleanup 2>&1
    )" || rc=$?
    if [ "$rc" -eq 0 ]; then
        fail "self-test cleanup returned success with a residual container"
    fi
    case "$out" in
        *"still exists after cleanup"*)
            pass "[self-test] cleanup fails when a container remains after docker rm -f"
            ;;
        *)
            fail "self-test residual container diagnostic missing: $out"
            ;;
    esac
    rm -rf "$residual_dir" 2>/dev/null || true

    local probe_api="$TMP/self-test-probe-api"
    mkdir -p "$probe_api" || fail "self-test could not create probe fixture"
    cat >"$probe_api/api_lib.py" <<'PY'
import os


class _Client:
    def api(self, method, path, body):
        status = int(os.environ.get("PROBE_STATUS", "409"))
        if status == 200:
            return 200, {"daemon": {"running": True}}, ""
        return status, {"error": os.environ.get("PROBE_ERROR", "")}, ""


def login_client():
    return _Client()
PY
    rc=0 out=""
    out="$(
        (
            export E2E_API_DIR="$probe_api" PROBE_STATUS=200 PROBE_ERROR=""
            docker() {
                python3 - "$@"
            }
            wait_startup_write_lock
        ) 2>&1
    )" || rc=$?
    if [ "$rc" -eq 0 ]; then
        fail "self-test startup write lock probe accepted status 200"
    fi
    case "$out" in
        *"probe changed the scene"*)
            pass "[self-test] startup write lock probe fails when it gets 200 and starts daemon itself"
            ;;
        *)
            fail "self-test startup write lock probe 200 diagnostic missing: $out"
            ;;
    esac
    rm -rf "$probe_api" 2>/dev/null || true

    local missing_tmpdir="$TMP/nonexistent-tmpdir"
    local tmpdir_log="$TMP/tmpdir-failure.log"
    rc=0
    TMPDIR="$missing_tmpdir" "$ROOT/tests/e2e-web-b.sh" --self-test >"$tmpdir_log" 2>&1 || rc=$?
    if [ "$rc" -eq 0 ]; then
        fail "self-test temporary root failure returned success"
    fi
    if ! grep -Fq "FAIL: could not create temporary directory" "$tmpdir_log"; then
        fail "self-test temporary root failure diagnostic missing"
    fi
    if grep -Fq "PASS: [self-test]" "$tmpdir_log"; then
        fail "self-test temporary root failure ran the stub tests"
    fi
    if [ -e "$missing_tmpdir" ]; then
        fail "self-test temporary root failure created the missing parent"
    fi
    pass "[self-test] temporary root failure exits nonzero without running stubs"
    pass "[self-test] complete"
}

for arg in "$@"; do
    case "$arg" in
        -h|--help) usage; exit 0 ;;
        --self-test) SELF_TEST=1 ;;
        *) echo "unknown argument: $arg" >&2; usage >&2; exit 2 ;;
    esac
done

command -v python3 >/dev/null 2>&1 || fail "python3 is required by this test"
if ! TMP="$(mktemp -d "${TMPDIR:-/tmp}/multica-e2e-web-b.XXXXXX")"; then
    TMP=""
    echo "FAIL: could not create temporary directory under ${TMPDIR:-/tmp}" >&2
    exit 1
fi
if [ -z "$TMP" ] || [ ! -d "$TMP" ]; then
    TMP=""
    echo "FAIL: could not create temporary directory under ${TMPDIR:-/tmp}" >&2
    exit 1
fi
chmod 0755 "$TMP"
trap cleanup EXIT INT TERM

if [ "$SELF_TEST" = "1" ]; then
    run_self_test
    exit 0
fi

command -v docker >/dev/null 2>&1 || fail "docker CLI not found"
if ! docker info >/dev/null 2>&1; then
    fail "Docker daemon is not available"
fi
if ! docker image inspect "$IMAGE" >/dev/null 2>&1; then
    fail "image $IMAGE not found; build it first or pass IMAGE=<tag> (this test never builds)"
fi
if docker run --rm --entrypoint /bin/sh "$IMAGE" -c 'test -e /tmp/fake-multica || test -e /usr/local/bin/fake-multica' 2>/dev/null; then
    fail "tests/fake-multica must not be present in the image"
fi
[ -x "$FAKE_MULTICA" ] || fail "tests/fake-multica must be executable"
for name in "$NAME" "$TARGET_CONTAINER" "$LEGACY_RUNNING" "$LEGACY_STOPPED" "$LEGACY_RESTORED"; do
    if docker ps -aq --filter "name=^/${name}\$" 2>/dev/null | grep -q .; then
        fail "container name already exists: $name"
    fi
done

if [ -z "$WEB_PORT" ]; then
    WEB_PORT="$(python3 - "$WEB_BIND_ADDR" <<'PY'
import socket
import sys
s = socket.socket()
s.bind((sys.argv[1], 0))
print(s.getsockname()[1])
s.close()
PY
)" || fail "could not choose a free host port on $WEB_BIND_ADDR"
fi
case "$WEB_PORT" in
    ''|*[!0-9]*) fail "WEB_PORT must be numeric: $WEB_PORT" ;;
esac

TARGET="https://${TARGET_CONTAINER}:${TARGET_PORT}/"

start_target_listener() {
    docker exec -d -u ubuntu "$TARGET_CONTAINER" python3 -c '
import socket, sys, threading
s = socket.socket()
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind(("", int(sys.argv[1])))
s.listen(64)
def handle(c):
    try:
        c.settimeout(2)
        c.recv(4096)
    except Exception:
        pass
    finally:
        c.close()
while True:
    c, _ = s.accept()
    threading.Thread(target=handle, args=(c,), daemon=True).start()
' "$TARGET_PORT" || fail "start fake target listener"
    local ready=0
    for _ in $(seq 1 50); do
        if docker exec -u ubuntu "$TARGET_CONTAINER" python3 -c '
import socket, sys
s = socket.create_connection(("127.0.0.1", int(sys.argv[1])), 1)
s.close()
' "$TARGET_PORT" >/dev/null 2>&1; then
            ready=1
            break
        fi
        sleep 0.1
    done
    [ "$ready" = 1 ] || fail "fake target listener did not start"
}

run_main_container() {
    docker run -d --name "$NAME" --network "$NETWORK" \
        -v "$VOLUME:/tmp/e2e" \
        -v "$FAKE_MULTICA:/opt/e2e/fake-multica:ro" \
        -p "${WEB_BIND_ADDR}:${WEB_PORT}:${WEB_PORT}" \
        --entrypoint /bin/sleep "$IMAGE" 3600 >/dev/null || fail "start container $NAME"
    docker exec -u 0 "$NAME" sh -c 'chown 1000:1000 /tmp/e2e && chmod 755 /tmp/e2e' \
        || fail "prepare volume ownership for $NAME"
    docker exec -u ubuntu "$NAME" test -x /opt/e2e/fake-multica \
        || fail "mounted tests/fake-multica is not executable by ubuntu"
}

wait_api_ready() {
    local ready=0
    for _ in $(seq 1 80); do
        if docker exec -u ubuntu "$NAME" curl -sk --max-time 2 "https://127.0.0.1:${WEB_PORT}/" >/dev/null 2>&1; then
            ready=1
            break
        fi
        sleep 0.25
    done
    [ "$ready" = 1 ] || fail "admin listener did not start on port $WEB_PORT"
}

start_web() {
    docker exec -u ubuntu "$NAME" rm -f /tmp/e2e/serve.pid >/dev/null 2>&1 || true
    docker exec -d -u ubuntu "$NAME" env \
        HOME=/tmp/e2e/home \
        MULTICA_WEB_DATA_DIR=/tmp/e2e/data \
        MULTICA_WEB_LISTEN=":${WEB_PORT}" \
        MULTICA_WEB_CERT_FILE=/tmp/e2e/tls/admin.crt \
        MULTICA_WEB_KEY_FILE=/tmp/e2e/tls/admin.key \
        MULTICA_WEB_ADMIN_DIGEST_FILE=/tmp/e2e/secrets/web_admin_digest \
        MULTICA_WEB_MASTER_KEY_FILE=/tmp/e2e/secrets/web_master \
        MULTICA_CLI_PATH=/opt/e2e/fake-multica \
        FAKE_MULTICA_LOG=/tmp/e2e/cli.log \
        FAKE_LOGIN_MODE_FILE=/tmp/e2e/fake-login-mode \
        FAKE_WORKSPACE_LIST='[]' \
        FAKE_DAEMON_RUNNING=/tmp/e2e/fake-daemon.running \
        FAKE_DAEMON_FAIL_FILE=/tmp/e2e/fake-daemon-fail \
        MULTICA_SERVER_URL="$TARGET" \
        MULTICA_TOKEN_FILE=/tmp/e2e/secrets/multica_pat \
        MULTICA_TOKEN= \
        MULTICA_WEB_ALLOWED_TARGETS="$TARGET" \
        MULTICA_DEBUG=1 \
        MULTICA_WORKSPACE_ID=should-be-stripped \
        /bin/sh -c 'echo $$ > /tmp/e2e/serve.pid; exec /usr/local/bin/runtime-manager serve >>/tmp/e2e/serve.log 2>&1' \
        || fail "start runtime-manager serve"
    wait_api_ready
}

stop_web() {
    local pid="" stopped=0 daemon_stopped=0
    pid="$(docker exec -u ubuntu "$NAME" sh -c 'cat /tmp/e2e/serve.pid 2>/dev/null || true' | tr -d '[:space:]')"
    [ -n "$pid" ] || fail "serve.pid is missing before stopping Web"
    docker exec -u ubuntu "$NAME" sh -c "kill -TERM $pid" >/dev/null 2>&1 || true
    for _ in $(seq 1 150); do
        if ! docker exec -u ubuntu "$NAME" sh -c "kill -0 $pid 2>/dev/null"; then
            stopped=1
            break
        fi
        sleep 0.1
    done
    [ "$stopped" = 1 ] || fail "runtime-manager did not stop after SIGTERM"
    docker exec -u ubuntu "$NAME" rm -f /tmp/e2e/serve.pid >/dev/null 2>&1 || true
    for _ in $(seq 1 150); do
        if ! docker exec -u ubuntu "$NAME" test -e /tmp/e2e/fake-daemon.running; then
            daemon_stopped=1
            break
        fi
        sleep 0.1
    done
    [ "$daemon_stopped" = 1 ] || fail "daemon marker remained after Web stop"
}

wait_inherited_startup() {
    local done=0
    for _ in $(seq 1 100); do
        if docker exec -u ubuntu "$NAME" sh -c '
            test -f /tmp/e2e/home/.multica/profiles/main/config.json &&
            test -f /tmp/e2e/fake-daemon.running
        '; then
            done=1
            break
        fi
        sleep 0.2
    done
    [ "$done" = 1 ] || fail "inherited startup login/daemon did not finish"
    wait_startup_write_lock
}

run_frontend_harness() {
    docker exec -i -u ubuntu "$NAME" sh -c 'cat > /tmp/e2e/frontend_confirm_harness.js' \
        < "$ROOT/tests/frontend_confirm_harness.js" \
        || fail "copy frontend confirmation harness into $NAME"
    docker exec -i -u ubuntu "$NAME" sh -c 'cat > /tmp/e2e/frontend_app.js' \
        < "$ROOT/internal/web/static/app.js" \
        || fail "copy frontend app.js into $NAME"
    docker exec -u ubuntu "$NAME" sh -c '
        command -v node >/dev/null 2>&1 || { echo "node is required for frontend harness" >&2; exit 127; }
        node /tmp/e2e/frontend_confirm_harness.js /tmp/e2e/frontend_app.js
    ' || fail "frontend confirmation harness failed"
    pass "frontend confirmation harness scenarios"
}

wait_takeover_daemon() {
    local done=0
    for _ in $(seq 1 150); do
        if docker exec -u ubuntu "$NAME" test -e /tmp/e2e/fake-daemon.running; then
            done=1
            break
        fi
        sleep 0.2
    done
    [ "$done" = 1 ] || fail "takeover startup did not auto-start daemon"
    wait_startup_write_lock
}

assert_no_container() {
    local name="$1" desc="$2" left=""
    for _ in $(seq 1 30); do
        if ! left="$(docker ps -aq --filter "name=^/${name}\$" 2>/dev/null)"; then
            fail "$desc: docker ps failed for container $name"
        fi
        if [ -z "$left" ]; then
            return 0
        fi
        sleep 0.1
    done
    fail "$desc: container $name still exists ($left)"
}

run_legacy_container() {
    local name="$1" cmd="$2" log_file="$3" rc=0
    docker run --rm --name "$name" --network "$NETWORK" \
        -v "$VOLUME:/tmp/e2e" \
        -v "$FAKE_MULTICA:/opt/e2e/fake-multica:ro" \
        -e HOME=/tmp/e2e/home \
        -e MULTICA_PROFILE=main \
        -e MULTICA_WEB_MODE=0 \
        -e MULTICA_WORKSPACE=test \
        -e MULTICA_SERVER_URL="$TARGET" \
        -e MULTICA_TOKEN= \
        -e MULTICA_TOKEN_FILE= \
        -e MAGPIE_BASE_URL= \
        -e PATH=/tmp/e2e/bin:/usr/local/bin:/usr/bin:/bin \
        "$IMAGE" "$cmd" >"$log_file" 2>&1 || rc=$?
    return "$rc"
}

CLEANUP_DOCKER=1
docker network create "$NETWORK" >/dev/null || fail "create Docker network $NETWORK"
docker volume create "$VOLUME" >/dev/null || fail "create Docker volume $VOLUME"
docker run -d --name "$TARGET_CONTAINER" --network "$NETWORK" \
    --entrypoint /bin/sleep "$IMAGE" 3600 >/dev/null || fail "start target container $TARGET_CONTAINER"
start_target_listener
run_main_container
run_frontend_harness

docker exec -u ubuntu "$NAME" sh -c '
set -e
mkdir -p /tmp/e2e/host /tmp/e2e/secrets /tmp/e2e/tls /tmp/e2e/data /tmp/e2e/home /tmp/e2e/bin
chmod 700 /tmp/e2e/host /tmp/e2e/secrets /tmp/e2e/tls /tmp/e2e/data /tmp/e2e/home
chmod 755 /tmp/e2e/bin
/usr/local/bin/runtime-manager web-init \
    --host-dir /tmp/e2e/host \
    --secrets-dir /tmp/e2e/secrets \
    --tls-dir /tmp/e2e/tls \
    --state-dir /tmp/e2e/data >/tmp/e2e/init.log 2>&1
' || fail "web-init inside container"
printf '%s' "$FAKE_PAT" | docker exec -i -u ubuntu "$NAME" sh -c '
cat > /tmp/e2e/secrets/multica_pat && chmod 600 /tmp/e2e/secrets/multica_pat
' || fail "write inherited PAT secret"
docker exec -i -u ubuntu "$NAME" sh -c '
cat > /tmp/e2e/bin/multica && chmod 755 /tmp/e2e/bin/multica
' <<'WRAPPER'
#!/bin/sh
printf '%s\n' "$*" >> /tmp/e2e/unexpected-multica.log
exit 0
WRAPPER
docker exec -i -u ubuntu "$NAME" sh -c '
cat > /tmp/e2e/api_lib.py && chmod 644 /tmp/e2e/api_lib.py
' <<'PY'
import json
import os
import re
import ssl
import time
import urllib.error
import urllib.parse
import urllib.request

BASE = f"https://127.0.0.1:{os.environ['WEB_PORT']}"
CTX = ssl._create_unverified_context()
SECRETS = [os.environ[k] for k in ("FAKE_PAT", "FAKE_PAT2") if os.environ.get(k)]


class Client:
    def __init__(self):
        self.opener = urllib.request.build_opener(
            urllib.request.HTTPCookieProcessor(),
            urllib.request.HTTPSHandler(context=CTX),
        )
        self.csrf = ""

    def request(self, method, path, body=None, form=None):
        data = None
        headers = {}
        if form is not None:
            data = urllib.parse.urlencode(form).encode()
            headers["Content-Type"] = "application/x-www-form-urlencoded"
        elif body is not None:
            data = json.dumps(body).encode()
            headers["Content-Type"] = "application/json"
        if method != "GET":
            headers["Origin"] = BASE
        if self.csrf and path.startswith("/api/"):
            headers["X-CSRF-Token"] = self.csrf
        req = urllib.request.Request(BASE + path, data=data, headers=headers, method=method)
        try:
            with self.opener.open(req, timeout=15) as resp:
                code, raw = resp.status, resp.read().decode()
        except urllib.error.HTTPError as exc:
            code, raw = exc.code, exc.read().decode()
        for secret in SECRETS:
            assert secret not in raw, f"PAT leaked in response to {method} {path}"
        return code, raw

    def api(self, method, path, body=None):
        code, text = self.request(method, path, body=body)
        try:
            payload = json.loads(text) if text else {}
        except Exception:
            payload = {"_raw": text}
        return code, payload, text


def login_client():
    client = Client()
    code, page = client.request("GET", "/")
    assert code == 200, code
    raw = open("/tmp/e2e/host/admin-password.txt", "rb").read().strip()
    assert raw, "admin password is empty"
    password = raw.decode("utf-8")
    match = re.search(r'name="csrf_token" value="([^"]+)"', page)
    assert match, "login csrf missing"
    code, body = client.request("POST", "/login", form={"csrf_token": match.group(1), "password": password})
    assert code in (200, 302, 303), code
    code, page = client.request("GET", "/")
    assert code == 200 and "Multica" in page
    match = re.search(r'name="csrf-token" content="([^"]+)"', page)
    assert match, "session csrf missing"
    client.csrf = match.group(1)
    return client


def get_page(client):
    code, page, _ = client.api("GET", "/api/multica")
    assert code == 200, (code, page)
    return page


def wait_op(client, op_id):
    final = None
    for _ in range(160):
        code, op, _ = client.api("GET", "/api/multica/operations/" + urllib.parse.quote(op_id))
        assert code == 200, (code, op)
        if op.get("status") in ("success", "failed", "conflict"):
            final = op
            break
        time.sleep(0.1)
    assert final is not None, f"operation {op_id} did not finish"
    return final


def run_login(client, interrupt=False, only_step1=False):
    payload = {"interrupt_daemon": interrupt, "only_step1": only_step1}
    code, confirm, _ = client.api("POST", "/api/multica/login/confirm", payload)
    assert code == 200, (code, confirm)
    token = confirm.get("confirm_token")
    assert token, confirm
    code, started, _ = client.api("POST", "/api/multica/login", {
        "confirm_token": token,
        "interrupt_daemon": interrupt,
        "only_step1": only_step1,
    })
    assert code == 202, (code, started)
    assert started.get("operation_id"), started
    return wait_op(client, started["operation_id"])
PY

start_web
wait_inherited_startup

if ! docker exec -i -u ubuntu "$NAME" env WEB_PORT="$WEB_PORT" TARGET="$TARGET" \
    FAKE_PAT="$FAKE_PAT" FAKE_PAT2="$FAKE_PAT2" python3 - "initial-save" <<'PY'
import json
import os
import sys

sys.path.insert(0, "/tmp/e2e")
import api_lib

target = os.environ["TARGET"]
pat = os.environ["FAKE_PAT"]
pat2 = os.environ["FAKE_PAT2"]
profile_path = "/tmp/e2e/home/.multica/profiles/main/config.json"

client = api_lib.login_client()
page = api_lib.get_page(client)
assert page["status"]["mode"] == "inherited", page["status"]
assert page["status"]["state"] == "running", page["status"]
assert page["sources"]["secret_file"] is True, page["sources"]
assert page["sources_view"]["secret_file"] == "已配置", page["sources_view"]
with open("/tmp/e2e/cli.log", encoding="utf-8") as fh:
    cli_log = fh.read()
assert "sub=login proxy=yes" in cli_log and "args=--token" in cli_log, cli_log
with open(profile_path, encoding="utf-8") as fh:
    profile = json.load(fh)
assert profile.get("token") == pat and profile.get("server_url") == target, profile
assert set(profile.keys()) == {"server_url", "token"}, profile
assert page["effective"]["active"] and page["effective"]["source_key"] == "profile", page["effective"]
assert page["daemon"]["running"], page["daemon"]
profile_before = open(profile_path, "rb").read()
profile_stat_before = os.stat(profile_path)

code, page, _ = client.api("POST", "/api/multica/connection/save", {"target": target, "pat": pat2})
assert code == 200, (code, page)
assert page["saved"]["configured"] and page["saved"]["credential"] == "已配置", page["saved"]
assert page["saved"]["target"] == target, page["saved"]
assert page["status"]["state"] == "need_login" and page["status"]["label"] == "待登录", page["status"]
reason = page["status"].get("reason", "")
assert "旧登录" in reason and "daemon" in reason, page["status"]
assert page["daemon"]["running"], page["daemon"]
assert open(profile_path, "rb").read() == profile_before, "save wrote profile"
profile_stat_after = os.stat(profile_path)
assert profile_stat_after.st_mode == profile_stat_before.st_mode
assert profile_stat_after.st_mtime_ns == profile_stat_before.st_mtime_ns

# A legal address change that actually changes host/port must require a new
# PAT and must report the precise reason instead of saving a path suffix.
code, changed, _ = client.api("POST", "/api/multica/connection/save", {
    "target": "https://other.example/",
    "pat": "",
})
assert code in (400, 409), (code, changed)
assert "地址已变化，请重新输入 PAT；旧 PAT 不会发送到新目标。" in changed.get("error", ""), changed
page = api_lib.get_page(client)
assert page["saved"]["target"] == target, page["saved"]
assert page["status"]["state"] == "need_login", page["status"]
print("PASS: initial inherited login, save -> need_login, address-change rejection")
PY
then
    fail "phase initial-save API flow failed"
fi

docker exec -u ubuntu "$NAME" sh -c 'grep -q "\"mode\":\"takeover\"" /tmp/e2e/home/.multica/web-runtime/takeover.json' \
    || fail "takeover marker was not persisted after save"
pass "saved connection persists takeover marker"

docker exec -u ubuntu "$NAME" rm -f /tmp/e2e/unexpected-multica.log >/dev/null 2>&1 || true

rc=0
docker exec -u ubuntu "$NAME" env HOME=/tmp/e2e/home \
    /usr/local/bin/runtime-manager runtime-gate --service multica --profile main \
    --blocked-exit-code 1 -- /bin/sh -c 'echo ran > /tmp/e2e/old-direct-running-ran' \
    >"$TMP/old-direct-running.log" 2>&1 || rc=$?
if [ "$rc" -ne 1 ]; then
    fail "old direct gate while Web running: expected exit 1, got $rc"
fi
grep -Fq "另一个入口持有运行锁" "$TMP/old-direct-running.log" \
    || fail "old direct gate while Web running: missing lock-busy warning"
if docker exec -u ubuntu "$NAME" test -e /tmp/e2e/old-direct-running-ran; then
    fail "old direct gate while Web running executed the command"
fi
pass "old direct gate blocked with exit 1 while Web holds runtime.lock"

rc=0
run_legacy_container "$LEGACY_RUNNING" daemon "$TMP/legacy-running.log" || rc=$?
if [ "$rc" -ne 0 ]; then
    fail "one-shot old entry daemon while Web running: expected exit 0, got $rc"
fi
grep -Fq "另一个入口持有运行锁" "$TMP/legacy-running.log" \
    || fail "one-shot old entry daemon while Web running: missing lock-busy warning"
if docker exec -u ubuntu "$NAME" test -e /tmp/e2e/unexpected-multica.log; then
    fail "one-shot old entry daemon while Web running invoked the multica CLI"
fi
assert_no_container "$LEGACY_RUNNING" "one-shot old entry daemon while Web running"
pass "one-shot old entry daemon blocked with exit 0 and no CLI invocation while Web runs"

stop_web
pass "Web stopped gracefully and stopped its daemon"

if ! docker exec -u ubuntu "$NAME" sh -c 'grep -q "\"mode\":\"takeover\"" /tmp/e2e/home/.multica/web-runtime/takeover.json'; then
    fail "takeover marker did not persist after Web stop"
fi

rc=0
docker exec -u ubuntu "$NAME" env HOME=/tmp/e2e/home \
    /usr/local/bin/runtime-manager runtime-gate --service multica --profile main \
    --blocked-exit-code 1 -- /bin/sh -c 'echo ran > /tmp/e2e/old-direct-marker-ran' \
    >"$TMP/old-direct-marker.log" 2>&1 || rc=$?
if [ "$rc" -ne 1 ]; then
    fail "old direct gate after Web stop: expected exit 1, got $rc"
fi
grep -Fq "已由 Web 接管" "$TMP/old-direct-marker.log" \
    || fail "old direct gate after Web stop: missing takeover warning"
if docker exec -u ubuntu "$NAME" test -e /tmp/e2e/old-direct-marker-ran; then
    fail "old direct gate after Web stop executed the command"
fi
pass "persistent takeover marker blocks old direct gate with exit 1 after Web stops"

docker exec -u ubuntu "$NAME" rm -f /tmp/e2e/unexpected-multica.log >/dev/null 2>&1 || true
rc=0
run_legacy_container "$LEGACY_STOPPED" daemon "$TMP/legacy-stopped.log" || rc=$?
if [ "$rc" -ne 0 ]; then
    fail "one-shot old entry daemon after Web stop: expected exit 0, got $rc"
fi
grep -Fq "已由 Web 接管" "$TMP/legacy-stopped.log" \
    || fail "one-shot old entry daemon after Web stop: missing takeover warning"
if docker exec -u ubuntu "$NAME" test -e /tmp/e2e/unexpected-multica.log; then
    fail "one-shot old entry daemon after Web stop invoked the multica CLI"
fi
assert_no_container "$LEGACY_STOPPED" "one-shot old entry daemon after Web stop"
pass "persistent takeover marker blocks one-shot old entry daemon with exit 0 after Web stops"

start_web

if ! docker exec -i -u ubuntu "$NAME" env WEB_PORT="$WEB_PORT" TARGET="$TARGET" \
    FAKE_PAT="$FAKE_PAT" FAKE_PAT2="$FAKE_PAT2" python3 - "bad-creds-daemon-retry" <<'PY'
import json
import os
import sys

sys.path.insert(0, "/tmp/e2e")
import api_lib

target = os.environ["TARGET"]
pat2 = os.environ["FAKE_PAT2"]
profile_path = "/tmp/e2e/home/.multica/profiles/main/config.json"

client = api_lib.login_client()
page = api_lib.get_page(client)
assert page["status"]["mode"] == "takeover", page["status"]
assert page["status"]["state"] == "need_login", page["status"]
assert not page["daemon"]["running"], page["daemon"]

before_bytes = open(profile_path, "rb").read()
before_stat = os.stat(profile_path)
open("/tmp/e2e/fake-login-mode", "w", encoding="utf-8").write("401\n")
failed = api_lib.run_login(client)
os.remove("/tmp/e2e/fake-login-mode")
assert failed["status"] == "failed", failed
step1 = failed["steps"][0]
assert step1["status"] == "failed" and step1["failure"]["class"] == "凭据被拒", step1
assert "synthetic body" not in json.dumps(failed), failed
assert open(profile_path, "rb").read() == before_bytes, "profile changed on bad credentials"
after_stat = os.stat(profile_path)
assert after_stat.st_mode == before_stat.st_mode and after_stat.st_mtime_ns == before_stat.st_mtime_ns
page = api_lib.get_page(client)
assert not page["daemon"]["running"], page["daemon"]

open("/tmp/e2e/fake-daemon-fail", "w", encoding="utf-8").write("fail\n")
failed = api_lib.run_login(client)
os.remove("/tmp/e2e/fake-daemon-fail")
assert failed["status"] == "failed", failed
assert len(failed["steps"]) >= 3, failed
assert failed["steps"][0]["status"] == "success", failed
assert failed["steps"][1]["status"] == "success", failed
assert failed["steps"][2]["status"] == "failed", failed
message = failed.get("message", "")
assert "登录已成功并保留" in message and "单独重试" in message, failed
with open(profile_path, encoding="utf-8") as fh:
    profile = json.load(fh)
assert profile.get("token") == pat2 and profile.get("server_url") == target, profile
assert set(profile.keys()) == {"server_url", "token"}, profile
page = api_lib.get_page(client)
assert not page["daemon"]["running"], page["daemon"]
code, page, _ = client.api("POST", "/api/multica/daemon/start", None)
assert code == 200, (code, page)
assert page["daemon"]["running"] and page["status"]["state"] == "running", (page["status"], page["daemon"])

before_bytes = open(profile_path, "rb").read()
before_stat = os.stat(profile_path)
open("/tmp/e2e/fake-login-mode", "w", encoding="utf-8").write("other-port\n")
failed = api_lib.run_login(client)
os.remove("/tmp/e2e/fake-login-mode")
assert failed["status"] == "failed", failed
step1 = failed["steps"][0]
assert step1["status"] == "failed" and step1["failure"]["class"] == "目标未获核准", step1
assert "synthetic body" not in json.dumps(failed) and "other.example" not in json.dumps(failed), failed
assert open(profile_path, "rb").read() == before_bytes, "profile changed on rejected redirect"
after_stat = os.stat(profile_path)
assert after_stat.st_mode == before_stat.st_mode and after_stat.st_mtime_ns == before_stat.st_mtime_ns
page = api_lib.get_page(client)
assert page["daemon"]["running"], page["daemon"]
print("PASS: bad credentials, daemon retry, and rejected redirect handling")
PY
then
    fail "phase bad-creds-daemon-retry API flow failed"
fi

stop_web
docker rm -f "$NAME" >/dev/null || fail "remove Web container for rebuild"
run_main_container
start_web
wait_takeover_daemon
pass "rebuilt container retained takeover login and auto-started daemon"

if ! docker exec -i -u ubuntu "$NAME" env WEB_PORT="$WEB_PORT" TARGET="$TARGET" \
    FAKE_PAT="$FAKE_PAT" FAKE_PAT2="$FAKE_PAT2" python3 - "after-rebuild-clear-restore" <<'PY'
import json
import os
import sys

sys.path.insert(0, "/tmp/e2e")
import api_lib

target = os.environ["TARGET"]
pat2 = os.environ["FAKE_PAT2"]
profile_path = "/tmp/e2e/home/.multica/profiles/main/config.json"

client = api_lib.login_client()
page = api_lib.get_page(client)
assert page["status"]["mode"] == "takeover", page["status"]
assert page["status"]["state"] == "running", page["status"]
assert page["saved"]["configured"] and page["saved"]["target"] == target, page["saved"]
assert page["effective"]["active"] and page["effective"]["target"] == target, page["effective"]
assert page["daemon"]["running"], page["daemon"]
with open(profile_path, encoding="utf-8") as fh:
    profile = json.load(fh)
assert profile.get("token") == pat2 and profile.get("server_url") == target, profile
assert set(profile.keys()) == {"server_url", "token"}, profile

code, preview, _ = client.api("POST", "/api/multica/connection/clear/preview", {})
assert code == 200 and preview.get("daemon_running"), (code, preview)
code, confirm, _ = client.api("POST", "/api/multica/connection/clear/confirm", {"remove_profile_login": False})
assert code == 200 and confirm.get("confirm_token"), (code, confirm)
code, page, _ = client.api("POST", "/api/multica/connection/clear", {
    "confirm_token": confirm["confirm_token"],
    "remove_profile_login": False,
})
assert code == 200 and page["status"]["state"] == "disabled", (code, page)
assert page["daemon"]["running"], "clear auto-stopped daemon"
with open(profile_path, encoding="utf-8") as fh:
    assert json.load(fh).get("token") == pat2, "profile changed despite remove_profile_login=false"

code, confirm, _ = client.api("POST", "/api/multica/connection/restore/confirm", {})
assert code == 200 and confirm.get("confirm_token"), (code, confirm)
code, page, _ = client.api("POST", "/api/multica/connection/restore", {
    "confirm_token": confirm["confirm_token"],
})
assert code == 200 and page["status"]["mode"] == "inherited", (code, page)
assert page.get("inherited_note"), page
with open(profile_path, encoding="utf-8") as fh:
    assert json.load(fh).get("token") == pat2, "profile changed on restore"
print("PASS: rebuild state, clear disabled, and restore inherited")
PY
then
    fail "phase after-rebuild-clear-restore API flow failed"
fi

stop_web
docker exec -u ubuntu "$NAME" rm -f /tmp/e2e/unexpected-multica.log >/dev/null 2>&1 || true
rc=0
run_legacy_container "$LEGACY_RESTORED" login "$TMP/legacy-restored.log" || rc=$?
if [ "$rc" -ne 0 ]; then
    fail "one-shot old entry login after restore: expected exit 0, got $rc"
fi
if grep -Fq "已由 Web 接管" "$TMP/legacy-restored.log"; then
    fail "one-shot old entry login after restore was still blocked by takeover marker"
fi
docker exec -u ubuntu "$NAME" sh -c 'grep -q "workspace switch test" /tmp/e2e/unexpected-multica.log' \
    || fail "one-shot old entry login after restore did not invoke multica CLI"
assert_no_container "$LEGACY_RESTORED" "one-shot old entry login after restore"
docker exec -u ubuntu "$NAME" rm -f /tmp/e2e/unexpected-multica.log >/dev/null 2>&1 || true
pass "restore inherited allows old entry login after Web stops"

if docker exec -u ubuntu "$NAME" env FAKE_PAT="$FAKE_PAT" FAKE_PAT2="$FAKE_PAT2" sh -c '
    grep -q "sub=login proxy=yes debug=yes workspace_id=no token_env=no" /tmp/e2e/cli.log &&
    grep -q "sub=workspace .*debug=yes workspace_id=no token_env=no" /tmp/e2e/cli.log &&
    grep -q "sub=daemon .*debug=yes .*args=status --output json" /tmp/e2e/cli.log &&
    grep -q "sub=daemon .*debug=no .*args=start --foreground" /tmp/e2e/cli.log &&
    ! grep -Eq "sub=(login|workspace) .*debug=no" /tmp/e2e/cli.log &&
    ! grep -Eq "sub=daemon .*debug=no .*args=status" /tmp/e2e/cli.log &&
    ! grep -Eq "sub=daemon .*debug=yes .*args=start" /tmp/e2e/cli.log &&
    ! grep -q "forbidden_daemon_action" /tmp/e2e/cli.log &&
    ! grep -q "body=" /tmp/e2e/cli.log /tmp/e2e/serve.log &&
    ! grep -q "$FAKE_PAT" /tmp/e2e/cli.log /tmp/e2e/serve.log /tmp/e2e/init.log /tmp/e2e/data/state.json &&
    ! grep -q "$FAKE_PAT2" /tmp/e2e/cli.log /tmp/e2e/serve.log /tmp/e2e/init.log /tmp/e2e/data/state.json &&
    ! test -e /tmp/e2e/unexpected-multica.log
'; then
    pass "fake CLI used proxy, debug markers aligned, no response body or PAT in logs/state"
else
    fail "fake CLI log, state or secrecy assertions failed"
fi

if ! docker exec -i -u ubuntu "$NAME" env FAKE_PAT2="$FAKE_PAT2" TARGET="$TARGET" python3 - <<'PY'
import json
import os
import stat

path = "/tmp/e2e/home/.multica/profiles/main/config.json"
info = os.stat(path)
assert stat.S_IMODE(info.st_mode) == 0o600, oct(stat.S_IMODE(info.st_mode))
with open(path, encoding="utf-8") as fh:
    profile = json.load(fh)
assert profile.get("token") == os.environ["FAKE_PAT2"], "profile token changed"
assert profile.get("server_url") == os.environ["TARGET"], "profile target changed"
assert set(profile.keys()) == {"server_url", "token"}, profile
print("PASS: profile mode and final token checks")
PY
then
    fail "profile mode or final token check failed"
fi

echo "PASS: e2e-web-b complete"