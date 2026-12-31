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
#   - Magpie connection/key query/model refresh over a private-CA HTTPS fake
#     gateway: /me suggestion, root and /v1 normalization, takeover save,
#     non-zero usage, read-only and exhausted limits, empty data, failure
#     classes without raw body or key leakage, memory-only results, address
#     change confirmation/clearing, clear/restore and marker/state consistency
#
# The fake CLI is mounted read-only into the temporary container override; it
# is never copied into, or expected in, the product image. The fake Magpie
# gateway and fixtures are mounted read-only into the target container only.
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
# Requires Docker, Python 3, curl (inside the image) and openssl on the host.
# --self-test runs only hermetic cleanup negative controls without Docker or
# an image.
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
FAKE_MAGPIE_KEY="sk-e2e-magpie-synthetic-key-0123456789"
FAKE_MAGPIE_KEY2="sk-e2e-magpie-synthetic-key2-9876543210"
FAKE_MAGPIE_GATEWAY="$ROOT/tests/fake-magpie-gateway"
TARGET_PORT=19443
MAGPIE_PORT=19444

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
MAGPIE_TARGET="https://${TARGET_CONTAINER}:${MAGPIE_PORT}"
MAGPIE_SCENARIOS="readonly exhausted empty empty-model-list unauthorized forbidden rate-limited missing html malformed redirect oversize models-fail"
MAGPIE_ALLOWED_TARGETS="$MAGPIE_TARGET"
for _magpie_scenario in $MAGPIE_SCENARIOS; do
    MAGPIE_ALLOWED_TARGETS="$MAGPIE_ALLOWED_TARGETS,$MAGPIE_TARGET/$_magpie_scenario"
done
unset _magpie_scenario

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
    local magpie_base="${1:-}" magpie_key="${2:-}" magpie_model="${3:-}"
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
        MULTICA_WEB_ALLOWED_TARGETS="$TARGET,$MAGPIE_ALLOWED_TARGETS" \
        MULTICA_WEB_MAGPIE_CA_FILE=/tmp/e2e/magpie-certs/ca.crt \
        SSL_CERT_FILE=/tmp/e2e/magpie-certs/ca.crt \
        MAGPIE_BASE_URL="$magpie_base" \
        MAGPIE_API_KEY="$magpie_key" \
        MAGPIE_DEFAULT_MODEL="$magpie_model" \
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
    docker exec -u ubuntu "$NAME" mkdir -p /tmp/e2e/internal/web/templates \
        || fail "create frontend templates directory in $NAME"
    local template name
    for template in "$ROOT"/internal/web/templates/*.html; do
        name="$(basename "$template")"
        docker exec -i -u ubuntu "$NAME" sh -c 'cat > "$1"' sh "/tmp/e2e/internal/web/templates/$name" \
            < "$template" || fail "copy frontend template $name into $NAME"
    done
    docker exec -u ubuntu "$NAME" sh -c '
        command -v node >/dev/null 2>&1 || { echo "node is required for frontend harness" >&2; exit 127; }
        cd /tmp/e2e && node /tmp/e2e/frontend_confirm_harness.js /tmp/e2e/frontend_app.js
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
    -v "$VOLUME:/tmp/e2e" \
    -v "$ROOT/tests/fixtures:/opt/e2e/fixtures:ro" \
    -v "$FAKE_MAGPIE_GATEWAY:/opt/e2e/fake-magpie-gateway:ro" \
    --entrypoint /bin/sleep "$IMAGE" 3600 >/dev/null || fail "start target container $TARGET_CONTAINER"
start_target_listener
run_main_container
generate_magpie_tls() {
    local dir="$TMP/magpie-tls"
    mkdir -p "$dir" || fail "could not create Magpie TLS directory"
    openssl req -x509 -newkey rsa:2048 -nodes \
        -keyout "$dir/ca.key" -out "$dir/ca.crt" -days 2 \
        -subj "/CN=Multica E2E Magpie CA" >/dev/null 2>&1 \
        || fail "could not generate Magpie test CA"
    openssl req -newkey rsa:2048 -nodes \
        -keyout "$dir/server.key" -out "$dir/server.csr" \
        -subj "/CN=$TARGET_CONTAINER" >/dev/null 2>&1 \
        || fail "could not generate Magpie test server key"
    printf 'subjectAltName=DNS:%s\n' "$TARGET_CONTAINER" >"$dir/ext.cnf" \
        || fail "could not write Magpie certificate SAN config"
    openssl x509 -req -in "$dir/server.csr" -CA "$dir/ca.crt" -CAkey "$dir/ca.key" \
        -CAcreateserial -out "$dir/server.crt" -days 2 -extfile "$dir/ext.cnf" \
        >/dev/null 2>&1 || fail "could not sign Magpie test server certificate"
    docker exec -u ubuntu "$NAME" mkdir -p /tmp/e2e/magpie-certs \
        || fail "could not create Magpie certificate directory in container"
    local file
    for file in ca.crt server.crt server.key; do
        docker exec -i -u ubuntu "$NAME" sh -c "cat > /tmp/e2e/magpie-certs/$file && chmod 600 /tmp/e2e/magpie-certs/$file" \
            < "$dir/$file" || fail "could not copy Magpie TLS file $file into container"
    done
}

start_magpie_gateway() {
    docker exec -d -u ubuntu "$TARGET_CONTAINER" sh -c "exec python3 /opt/e2e/fake-magpie-gateway --listen 0.0.0.0:${MAGPIE_PORT} --fixtures /opt/e2e/fixtures --log /tmp/e2e/magpie-gateway.log --tls-cert /tmp/e2e/magpie-certs/server.crt --tls-key /tmp/e2e/magpie-certs/server.key --fail-models-file /tmp/e2e/magpie-fail > /tmp/e2e/magpie-gateway.out 2> /tmp/e2e/magpie-gateway.err" \
        || fail "start fake Magpie gateway"
    local ready=0
    for _ in $(seq 1 100); do
        if docker exec -u ubuntu "$NAME" sh -c 'test -s /tmp/e2e/magpie-gateway.out'; then
            ready=1
            break
        fi
        sleep 0.05
    done
    if [ "$ready" != 1 ]; then
        docker exec -u ubuntu "$NAME" sh -c 'cat /tmp/e2e/magpie-gateway.err 2>/dev/null || true' >&2 || true
        fail "fake Magpie gateway did not start"
    fi
}

generate_magpie_tls
start_magpie_gateway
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
SECRETS = [os.environ[k] for k in ("FAKE_PAT", "FAKE_PAT2", "FAKE_MAGPIE_KEY", "FAKE_MAGPIE_KEY2") if os.environ.get(k)]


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
            assert secret not in raw, f"secret leaked in response to {method} {path}"
        assert "SYNTHETIC_GATEWAY_RAW" not in raw, f"raw gateway body leaked in response to {method} {path}"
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
    assert 'class="shell"' in page and 'id="overview-multica-card"' in page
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

MAGPIE_TOTAL_RESET_PREFIX="$(python3 - "$ROOT/tests/fixtures/magpie-me-exhausted.json" <<'PY'
import json
import sys

data = json.load(open(sys.argv[1], encoding="utf-8"))
total = next(item for item in data.get("limits", []) if item.get("isTotal") or item.get("period") == "total")
reset = total.get("resetAt") or ""
date_part, sep, rest = reset.partition("T")
if not sep or len(rest) < 8:
    raise SystemExit("fixture total resetAt missing ISO time: %r" % reset)
print("重置时间 %s %s" % (date_part, rest[:8]))
PY
)" || fail "read total reset timestamp from Magpie fixture"
if ! docker exec -i -u ubuntu "$NAME" env \
    WEB_PORT="$WEB_PORT" \
    MAGPIE_TARGET="$MAGPIE_TARGET" \
    FAKE_MAGPIE_KEY="$FAKE_MAGPIE_KEY" \
    FAKE_MAGPIE_KEY2="$FAKE_MAGPIE_KEY2" \
    MAGPIE_TOTAL_RESET_PREFIX="$MAGPIE_TOTAL_RESET_PREFIX" \
    python3 - "magpie-c1" <<'PY'
import json
import os
import re
import sys

sys.path.insert(0, "/tmp/e2e")
import api_lib

target = os.environ["MAGPIE_TARGET"]
key = os.environ["FAKE_MAGPIE_KEY"]
key2 = os.environ["FAKE_MAGPIE_KEY2"]
state_path = "/tmp/e2e/data/state.json"
marker_path = "/tmp/e2e/home/.multica/web-runtime/takeover.json"
gateway_log = "/tmp/e2e/magpie-gateway.log"
NO_SYNC = "已接管 Magpie。目前还没有已确认的同步范围，工具配置不会被改动。"
ADDRESS_CHANGE = "保存后，原来的密钥不再使用，查询结果和模型列表会被清除。"
CLEAR = "删除页面保存的 Magpie 地址和密钥，并停止管理 Magpie。已经写入工具配置的内容不会被改动，之后启动时不再自动配置工具。"
RESTORE = "改回使用容器环境变量里的 Magpie 地址和密钥。恢复后会立即按环境变量自动配置工具，Claude 的密钥除外。"
READONLY_NOTE = "只读密钥只能查看信息和用量，不能用于同步"


def read_json(path):
    with open(path, encoding="utf-8") as handle:
        return json.load(handle)


def gateway_lines():
    if not os.path.exists(gateway_log):
        return []
    with open(gateway_log, encoding="utf-8") as handle:
        lines = [line.strip() for line in handle if line.strip()]
    for line in lines:
        assert re.match(r"^(GET|HEAD|POST|PUT|DELETE|PATCH) /\S*$", line), line
        assert key not in line and key2 not in line and "Bearer" not in line, line
    return lines


def get_magpie(client):
    code, page, text = client.api("GET", "/api/magpie")
    assert code == 200, (code, page, text)
    return page


def page_html(client):
    code, html = client.request("GET", "/magpie")
    assert code == 200, (code, html[:200])
    return html


def preview(client, raw_target):
    code, payload, text = client.api("POST", "/api/magpie/connection/preview", {"target": raw_target})
    assert code == 200, (code, payload, text)
    return payload


def save_target(client, raw_target, api_key, expected_target):
    p = preview(client, raw_target)
    assert p.get("target_valid") is True, p
    assert p.get("normalized_after") == expected_target, p
    token = p.get("confirm_token", "")
    if p.get("address_changed"):
        assert token, p
        assert p.get("message") == ADDRESS_CHANGE, p
        code, err, _ = client.api("POST", "/api/magpie/connection/save", {
            "target": raw_target, "api_key": "", "confirm_token": token,
        })
        assert code == 400, (code, err)
        code, page, text = client.api("POST", "/api/magpie/connection/save", {
            "target": raw_target, "api_key": api_key, "confirm_token": token,
        })
    else:
        code, page, text = client.api("POST", "/api/magpie/connection/save", {
            "target": raw_target, "api_key": api_key,
        })
    assert code == 200, (code, page, text)
    assert page["status"]["state"] == "takeover" and page["status"]["label"] == "已接管", page["status"]
    assert page["target"] == expected_target, page
    assert page.get("no_sync_scope_text") == NO_SYNC, page
    assert page.get("key_configured") is True, page
    assert not page.get("query") and not page.get("models"), page
    return page


client = api_lib.login_client()
page = get_magpie(client)
assert page["status"]["state"] == "unconfigured", page["status"]
assert page["status"]["label"] == "未配置 Magpie", page["status"]
assert page.get("target") in ("", None) and page.get("key_configured") is False, page
html = page_html(client)
assert "未配置 Magpie" in html and 'id="magpie-query-button"' in html and ">刷新</button>" in html and "尚未开放" not in html
assert "配置密钥后才能查询用量与额度。" in html
assert "配置密钥后才能显示模型目录。" in html
assert "还没有配置 Magpie 密钥" not in html
assert 'id="magpie-top-models"' not in html
assert '<b id="magpie-gateway-version">尚未查询</b>' in html
for needle in ['class="shell"', 'id="open-magpie-edit"', 'id="magpie-edit-drawer"', 'id="magpie-model-search"', 'id="magpie-confirm-cancel" autofocus']:
    assert needle in html, needle
assert "去同步" not in html
assert key not in html and key2 not in html
assert read_json(state_path)["connections"]["magpie"]["mode"] == "inherited"
assert gateway_lines() == []

unapproved = preview(client, "https://10.255.255.1")
assert unapproved.get("target_valid") is False, unapproved
assert unapproved.get("error") == "目标不受信任：默认只允许公网 HTTPS 地址；如确需此目标，请部署者在核准名单中逐字列出。", unapproved
loopback = preview(client, "https://127.0.0.1")
assert loopback.get("target_valid") is False, loopback
assert loopback.get("error") == "回环或未指定地址（127.0.0.1、::1、0.0.0.0、::、localhost）无法由 Web 登录出口代理约束，已拒绝；请部署者改用可经代理访问的地址。", loopback
assert gateway_lines() == []

bad = target + "/me"
p = preview(client, bad)
assert p.get("target_valid") is False, p
assert p.get("error") == "请改填服务根地址。", p
assert p.get("suggestion") == target, p
code, err, _ = client.api("POST", "/api/magpie/connection/save", {"target": bad, "api_key": key})
assert code == 400 and err.get("error") == "请改填服务根地址。" and err.get("suggestion") == target, (code, err)
assert gateway_lines() == []

page = save_target(client, target + "/v1/", key, target)
html_before_query = page_html(client)
assert 'id="magpie-top-models"' not in html_before_query
assert '<b id="magpie-gateway-version">尚未查询</b>' in html_before_query
marker = read_json(marker_path)
assert marker["services"]["magpie"]["mode"] == "takeover", marker
assert marker["services"]["multica"]["mode"] == "inherited", marker

code, bad, _ = client.api("POST", "/api/magpie/connection/save", {
    "target": target, "api_key": key, "default_model": "demo/base",
})
assert code == 400, (code, bad)
saved_state = read_json(state_path)["connections"]["magpie"]["saved"]
assert saved_state["target"]["scheme"] == "https", saved_state

before_state = open(state_path, "rb").read()
code, result, text = client.api("POST", "/api/magpie/key/query", {})
assert code == 200 and result.get("ok") is True, result
q = result["query"]
assert q["name"] == "测***" and q["version"] == "v1.0-e2e" and q["read_only"] is False, q
assert q["status"] == "查询成功" and re.match(r"^\d{4}-\d{2}-\d{2} \d{2}:\d{2} UTC(?:[+-]\d{1,2}(?::\d{2})?)?$", q["at"]), q
assert q["usage"][0]["calls"] == "2" and q["usage"][0]["errors"] == "1", q["usage"]
assert q["usage"][0]["total"] == "37" and q["usage"][1]["total"] == "160" and q["usage"][2]["total"] == "260", q["usage"]
for needle in [
    "查询成功", "测***", "v1.0-e2e", "2 次", "37 tokens", "0.00",
    '<div class="table-wrap"><table class="tbl magpie-usage-breakdown">',
    '<thead><tr><th>构成</th><th class="num" data-magpie-period="today">今天</th><th class="num" data-magpie-period="7d">近 7 天</th><th class="num" data-magpie-period="30d">近 30 天</th></tr></thead>',
    '<tr data-magpie-metric="input"><th scope="row">输入</th><td class="num">10</td><td class="num">64</td><td class="num">90</td></tr>',
    '<tr data-magpie-metric="output"><th scope="row">输出</th><td class="num">20</td><td class="num">76</td><td class="num">130</td></tr>',
    '<tr data-magpie-metric="cache_read"><th scope="row">缓存读取</th><td class="num">3</td><td class="num">8</td><td class="num">20</td></tr>',
    '<tr data-magpie-metric="cache_write"><th scope="row">缓存写入</th><td class="num">4</td><td class="num">12</td><td class="num">20</td></tr>',
    '<tr data-magpie-metric="errors"><th scope="row">错误</th><td class="num">1</td><td class="num">0</td><td class="num">2</td></tr>',
    '<tr data-magpie-period="today"><td><b>今天</b></td><td class="num">2 次</td><td class="num">37 tokens</td><td class="num">0.00</td></tr>',
    "近 7 天", "160 tokens", "近 30 天", "260 tokens",
    "demo/base", "demo/pro", "账户已用 12.5%", "停止线 80%",
]:
    assert needle in result["query_html"], (needle, result["query_html"])
for period in ("today", "7d", "30d"):
    assert result["query_html"].count('data-magpie-period="%s"' % period) == 2, (period, result["query_html"])
assert '<article class="card magpie-more" id="magpie-more">' in result["query_html"], result["query_html"]
assert '<section class="magpie-more-block magpie-top-models" id="magpie-top-models">' in result["query_html"], result["query_html"]
assert '<section class="magpie-more-block magpie-limits" id="magpie-limits">' in result["query_html"], result["query_html"]
assert '<div class="grid g2">' in result["query_html"], result["query_html"]
assert '<div id="magpie-top-models-content">' in result["query_html"], result["query_html"]
assert '<ul class="bars top">' in result["query_html"], result["query_html"]
assert "近 30 天常用" in result["query_html"], result["query_html"]
assert "unpriced" not in result["query_html"], result["query_html"]
assert open(state_path, "rb").read() == before_state, "query changed state.json"
assert gateway_lines() == ["GET /v1/magpie/me"], gateway_lines()
html_after_query = page_html(client)
assert '<article class="card magpie-more" id="magpie-more">' in html_after_query
assert '<b id="magpie-gateway-version">v1.0-e2e</b>' in html_after_query

code, result, text = client.api("POST", "/api/magpie/models/refresh", {})
assert code == 200 and result.get("ok") is True, result
models = result["models"]["models"]
assert len(models) == 3, models
first = [item for item in models if item["id"] == "group/deepseek-v4.1-flash"][0]
assert first["context"] == "1024K" and first["max_output"] == "384K", first
assert first["modalities"] == "文本、图像", first
second = [item for item in models if item["id"] == "group/glm-5.3-flash"][0]
assert second["label"] == "GLM 5.3 Flash" and second["modalities"] == "文本、图像", second
third = [item for item in models if item["id"] == "nanogpt/z-ai/glm-5.3-uncensored"][0]
assert third["context"] == "1024K" and third["modalities"] == "文本", third
for needle in ["刷新成功", "<th>模型ID</th><th>模型名称</th>", "上下文 1024K", "最大输出 384K", "文本、图像", "GLM 5.3 Flash"]:
    assert needle in result["models_html"], (needle, result["models_html"])
assert open(state_path, "rb").read() == before_state, "refresh changed state.json"
assert gateway_lines() == ["GET /v1/magpie/me", "GET /v1/models"], gateway_lines()
page = get_magpie(client)
assert page["query"]["status"] == "查询成功" and page["models"]["status"] == "刷新成功", page
html = page_html(client)
assert "查询成功" in html and "刷新成功" in html and "上下文 1024K" in html
assert "近 30 天常用" in html
assert '<article class="card magpie-more" id="magpie-more">' in html
assert "密钥模型与档位" not in html
assert key not in html and key2 not in html

readonly = target + "/readonly"
p = preview(client, readonly)
assert p.get("target_valid") is True and p.get("address_changed") is True, p
assert p.get("normalized_before") == target and p.get("normalized_after") == readonly, p
assert p.get("requires_key") is True and p.get("confirm_token"), p
assert p.get("message") == ADDRESS_CHANGE, p
save_target(client, readonly, key2, readonly)
code, result, text = client.api("POST", "/api/magpie/key/query", {})
assert code == 200 and result.get("ok") is True, result
q = result["query"]
assert q["read_only"] is True and q["name"] == "只***", q
view = result["view"]
assert view.get("read_only_tag") == "只读" and view.get("read_only_note") == READONLY_NOTE, view
assert READONLY_NOTE in result["query_html"], result["query_html"]
page = get_magpie(client)
assert page.get("read_only_tag") == "只读" and page.get("read_only_note") == READONLY_NOTE, page
html = page_html(client)
assert READONLY_NOTE in html and "只读" in html
assert gateway_lines()[-1] == "GET /readonly/v1/magpie/me", gateway_lines()

exhausted = target + "/exhausted"
save_target(client, exhausted, key, exhausted)
code, result, text = client.api("POST", "/api/magpie/key/query", {})
assert code == 200 and result.get("ok") is True, result
limits = result["query"]["limits"]
today = [item for item in limits if item["period"] == "今天"][0]
total = [item for item in limits if item["total"] is True][0]
assert today["exhausted"] == "已耗尽" and today["model"] == "demo/base", today
assert today["reset_at"] == "2026-12-24 00:32:00 UTC+8", today
assert total["model"] == "" and total["exhausted"] == "未耗尽", total
assert total["reset_at"] == "未知", total
for needle in [
    "已耗尽", "重置时间 2026-12-24 00:32:00 UTC+8",
    "tokens 500 / 1,000", "0.20 / 1.00", "账户已用 50%", "停止线 95%",
    "<b>总额</b> · 未耗尽",
]:
    assert needle in result["query_html"], (needle, result["query_html"])
total_reset_prefix = os.environ["MAGPIE_TOTAL_RESET_PREFIX"]
assert total_reset_prefix not in result["query_html"], result["query_html"]
assert result["query_html"].count("重置时间") == 1, result["query_html"]
assert "总额 · 未知" not in result["query_html"], result["query_html"]

empty = target + "/empty"
save_target(client, empty, key2, empty)
code, result, text = client.api("POST", "/api/magpie/key/query", {})
assert code == 200 and result.get("ok") is True, result
q = result["query"]
assert q["name"] == "空***" and not q.get("limits") and not q.get("models") and not q.get("top_models"), q
for item in q["usage"]:
    assert item["total"] == "未知", item
for needle in ["未设额度限制", "近 30 天暂无模型使用记录。"]:
    assert needle in result["query_html"], (needle, result["query_html"])
assert "key_models_html" not in result, result
assert "密钥模型与档位" not in result["query_html"], result["query_html"]
code, result, text = client.api("POST", "/api/magpie/models/refresh", {})
assert code == 200 and result.get("ok") is True, result
assert not result["models"].get("models"), result["models"]
assert "网关没有返回任何模型。" in result["models_html"], result["models_html"]

modfail = target + "/models-fail"
save_target(client, modfail, key, modfail)
code, result, text = client.api("POST", "/api/magpie/key/query", {})
assert code == 200 and result.get("ok") is True, result
assert result["query"]["name"] == "测***", result["query"]
code, result, text = client.api("POST", "/api/magpie/models/refresh", {})
assert code == 200 and result.get("ok") is False, result
assert result["failure"]["class"] == "服务端错误", result["failure"]
assert result.get("models") is None, result
assert result["view"]["query"]["name"] == "测***", result["view"]
assert "重试" in result["models_html"] and "服务端错误" in result["models_html"], result["models_html"]
assert "SYNTHETIC_GATEWAY_RAW" not in text
page = get_magpie(client)
assert page["query"]["name"] == "测***" and page["models_failure"]["class"] == "服务端错误", page
html = page_html(client)
assert "测***" in html and "服务端错误" in html and "重试" in html


def check_query_failure(raw_target, api_key, expected_class, reason_part):
    save_target(client, raw_target, api_key, raw_target)
    code, result, text = client.api("POST", "/api/magpie/key/query", {})
    assert code == 200 and result.get("ok") is False, result
    failure = result["failure"]
    assert failure["class"] == expected_class, failure
    assert reason_part in failure["reason"], failure
    assert result.get("query") is None, result
    view = result["view"]
    assert not view.get("query") and not view.get("models"), view
    assert view["query_failure"]["class"] == expected_class, view
    assert "重试" in result["query_html"], result["query_html"]
    assert '<div class="magpie-gateway-version-src" hidden>查询失败</div>' in result["query_html"], result["query_html"]
    assert "SYNTHETIC_GATEWAY_RAW" not in text
    page = get_magpie(client)
    assert not page.get("query") and page["query_failure"]["class"] == expected_class, page
    html = page_html(client)
    assert expected_class in html and "重试" in html
    assert '<b id="magpie-gateway-version">查询失败</b>' in html
    assert '<div class="magpie-gateway-version-src" hidden>查询失败</div>' in html
    assert "尚未查询" not in html
    return result


check_query_failure(target + "/unauthorized", key2, "凭据被拒", "拒绝")
check_query_failure(target + "/html", key, "响应无效", "网页")
check_query_failure(target + "/malformed", key2, "响应无效", "格式异常")
check_query_failure(target + "/redirect", key, "响应无效", "重定向")
check_query_failure(target + "/oversize", key2, "响应过大", "8 MiB")

code, confirm, _ = client.api("POST", "/api/magpie/connection/clear/confirm", {})
assert code == 200 and confirm.get("message") == CLEAR and confirm.get("confirm_token"), (code, confirm)
code, cancelled, _ = client.api("POST", "/api/magpie/confirm/cancel", {"confirm_token": confirm["confirm_token"]})
assert code == 200, (code, cancelled)
code, err, _ = client.api("POST", "/api/magpie/connection/clear", {"confirm_token": confirm["confirm_token"]})
assert code in (403, 409), (code, err)
assert get_magpie(client)["status"]["state"] in ("takeover", "manual_recovery"), get_magpie(client)["status"]
code, confirm, _ = client.api("POST", "/api/magpie/connection/clear/confirm", {})
assert code == 200 and confirm.get("message") == CLEAR and confirm.get("confirm_token"), (code, confirm)
code, page, text = client.api("POST", "/api/magpie/connection/clear", {"confirm_token": confirm["confirm_token"]})
assert code == 200 and page["status"]["state"] == "disabled", (code, page)
assert page["status"]["label"] == "已停用", page["status"]
assert not page["saved"]["configured"], page["saved"]
assert read_json(marker_path)["services"]["magpie"]["mode"] == "disabled"
code, result, _ = client.api("POST", "/api/magpie/key/query", {})
assert code == 200 and result.get("ok") is False and result["failure"]["class"] == "已停用", result
assert read_json(state_path)["credentials"] == {}

code, confirm, _ = client.api("POST", "/api/magpie/connection/restore/confirm", {})
assert code == 200 and confirm.get("message") == RESTORE and confirm.get("confirm_token"), (code, confirm)
code, page, text = client.api("POST", "/api/magpie/connection/restore", {"confirm_token": confirm["confirm_token"]})
assert code == 200 and page["status"]["mode"] == "inherited", (code, page)
assert page["status"]["state"] == "unconfigured" and page["status"]["label"] == "未配置 Magpie", page["status"]
assert read_json(marker_path)["services"]["magpie"]["mode"] == "inherited"
assert read_json(state_path)["connections"]["magpie"]["mode"] == "inherited"
assert read_json(state_path)["credentials"] == {}
code, result, _ = client.api("POST", "/api/magpie/key/query", {})
assert code == 200 and result.get("ok") is False and result["failure"]["class"] == "未配置", result
html = page_html(client)
assert "未配置 Magpie" in html and "已接管" not in html
assert key not in html and key2 not in html

lines = gateway_lines()
for expected in [
    "GET /v1/magpie/me", "GET /v1/models",
    "GET /readonly/v1/magpie/me", "GET /exhausted/v1/magpie/me",
    "GET /empty/v1/magpie/me", "GET /empty/v1/models",
    "GET /models-fail/v1/magpie/me", "GET /models-fail/v1/models",
    "GET /unauthorized/v1/magpie/me", "GET /html/v1/magpie/me",
    "GET /malformed/v1/magpie/me", "GET /redirect/v1/magpie/me",
    "GET /oversize/v1/magpie/me",
]:
    assert expected in lines, (expected, lines)
for path in [
    "/tmp/e2e/magpie-gateway.log", "/tmp/e2e/magpie-gateway.out",
    "/tmp/e2e/magpie-gateway.err", "/tmp/e2e/serve.log",
    "/tmp/e2e/data/state.json", "/tmp/e2e/init.log",
]:
    if os.path.exists(path):
        content = open(path, encoding="utf-8", errors="replace").read()
        assert key not in content and key2 not in content, f"Magpie key leaked in {path}"
        assert "SYNTHETIC_GATEWAY_RAW" not in content, f"gateway raw body leaked in {path}"
print("PASS: Magpie C-1 page/API/TLS/key/query/models/limits/failures/clear/restore")
PY
then
    fail "phase magpie-c1 API flow failed"
fi

if ! docker exec -i -u ubuntu "$NAME" env WEB_PORT="$WEB_PORT" TARGET="$TARGET" \
    FAKE_PAT="$FAKE_PAT" FAKE_PAT2="$FAKE_PAT2" python3 - "initial-save" <<'PY'
import json
import os
import re
import sys

sys.path.insert(0, "/tmp/e2e")
import api_lib

target = os.environ["TARGET"]
pat = os.environ["FAKE_PAT"]
pat2 = os.environ["FAKE_PAT2"]
profile_path = "/tmp/e2e/home/.multica/profiles/main/config.json"
ADMIN_TIME = r'<time title="\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2} [^"]+" datetime="\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:Z|[+-]\d{2}:\d{2}|&#43;\d{2}:\d{2})">(?:[0-9]{4}-)?[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}</time>'

client = api_lib.login_client()
page = api_lib.get_page(client)
assert page["status"]["mode"] == "inherited", page["status"]
assert page["status"]["state"] == "running", page["status"]
assert page["last_login"]["status"] == "成功", page.get("last_login")
code, multica_html = client.request("GET", "/multica")
assert code == 200, (code, multica_html[:200])
assert len(re.findall(ADMIN_TIME, multica_html)) >= 1, multica_html[:2000]
code, overview_html = client.request("GET", "/")
assert code == 200, (code, overview_html[:200])
assert len(re.findall(ADMIN_TIME, overview_html)) >= 2, overview_html[:2000]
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


# ---- C-2: inherited startup auto-render, Claude skip, partial/retry, takeover restart ----
docker exec -u ubuntu "$NAME" sh -c '
set -e
mkdir -p /tmp/e2e/home/.claude /tmp/e2e/home/.codex /tmp/e2e/home/.dsh
printf "{\n  \"env\": {\"KEEP_ME\": \"yes\", \"ANTHROPIC_AUTH_TOKEN\": \"keep-plaintext\"}\n}\n" > /tmp/e2e/home/.claude/settings.json
chmod 600 /tmp/e2e/home/.claude/settings.json
printf "{\n  \"mcpServers\": {\"user-mcp\": {\"type\": \"stdio\", \"command\": \"user-mcp\"}}\n}\n" > /tmp/e2e/home/.claude.json
chmod 600 /tmp/e2e/home/.claude.json
printf "{\n  \"models\": [\n    {\"slug\": \"user/current\", \"display_name\": \"User Current\"}\n  ]\n}\n" > /tmp/e2e/home/.codex/models.json
rm -f /tmp/e2e/home/.codex/config.toml /tmp/e2e/home/.dsh/cordis.patch.yml /tmp/e2e/c2-before.json
' || fail "prepare C-2 tool fixtures"
docker exec -u ubuntu "$NAME" touch /tmp/e2e/magpie-fail || fail "enable fake gateway models failure"
start_web "$MAGPIE_TARGET" "$FAKE_MAGPIE_KEY" "group/deepseek-v4.1-flash"
wait_api_ready

if ! docker exec -i -u ubuntu "$NAME" env \
    WEB_PORT="$WEB_PORT" \
    MAGPIE_TARGET="$MAGPIE_TARGET" \
    FAKE_MAGPIE_KEY="$FAKE_MAGPIE_KEY" \
    python3 - "magpie-c2-retry" <<'PY'
import hashlib
import json
import os
import re
import sys
import time

sys.path.insert(0, "/tmp/e2e")
import api_lib

target = os.environ["MAGPIE_TARGET"]
key = os.environ["FAKE_MAGPIE_KEY"]
CLAUDE_SKIP = "启动时的自动配置没有写入 Claude 的密钥，因为它会以明文保存。需要时请在配置同步中预览并确认写入。"
CLAUDE_PREFIX = "启动时的自动配置没有写入 Claude 的密钥，因为它会以明文保存。需要时请在"
CLAUDE_SUFFIX = "中预览并确认写入。"
PARTIAL_SUMMARY = "DSH、Codex 已配置；模型列表没有取到，可用模型清单没有更新。"
PARTIAL_NEXT = "工具已可使用。请检查 Magpie 网关的地址、密钥与模型列表接口后重试，重试不会重复写入。"
settings_before = open("/tmp/e2e/home/.claude/settings.json", "rb").read()
user_before = open("/tmp/e2e/home/.claude.json", "rb").read()

client = api_lib.login_client()


def wait_startup(client, want):
    last = None
    for _ in range(200):
        code, page, _ = client.api("GET", "/api/magpie")
        assert code == 200, (code, page)
        last = page
        sr = page.get("startup_render") or {}
        if sr.get("status") == want:
            return page
        time.sleep(0.1)
    raise AssertionError(f"startup render never reached {want}: {last.get('startup_render')}")


page = wait_startup(client, "partial")
assert page["status"]["state"] == "inherited" and page["status"]["label"] == "使用环境配置", page["status"]
assert page.get("claude_startup_skipped") is True and page.get("claude_startup_text") == CLAUDE_SKIP, page
sr = page["startup_render"]
assert sr["status"] == "partial" and sr.get("failure"), sr
assert sr["failure"]["class"] == "模型列表没有取到", sr
assert sr["failure"]["reason"].startswith(PARTIAL_SUMMARY + "\n详情："), sr
assert sr["failure"]["next_step"] == PARTIAL_NEXT, sr
assert "SYNTHETIC_GATEWAY_RAW" not in json.dumps(page), page
INLINE_CLAUDE = CLAUDE_PREFIX + '<a href="/harness/sync">配置同步</a>' + CLAUDE_SUFFIX
code, html = client.request("GET", "/magpie")
assert code == 200
for needle in [INLINE_CLAUDE, "部分完成", PARTIAL_SUMMARY, PARTIAL_NEXT, "详情：", 'data-magpie-retry="startup"', "重试", '<div class="warn" role="status" data-magpie-startup="partial">']:
    assert needle in html, (needle, html[:2000])
assert '<div class="error" role="alert" data-magpie-startup="partial">' not in html, html[:2000]
assert CLAUDE_SKIP not in html, "Magpie page embedded the full skip sentence outside its inline link"
assert "SYNTHETIC_GATEWAY_RAW" not in html and key not in html

code, overview = client.request("GET", "/")
assert code == 200
for needle in ['data-magpie-card', 'data-magpie-state="inherited"', "使用环境配置", "部分完成", PARTIAL_SUMMARY, 'data-overview-magpie-retry="startup"', "重试", '<div class="warn" role="status" data-overview-magpie-startup-panel="partial">']:
    assert needle in overview, (needle, overview[:2000])
assert '<div class="error" role="alert" data-overview-magpie-startup-panel="partial">' not in overview, overview[:2000]
assert "SYNTHETIC_GATEWAY_RAW" not in overview and key not in overview
assert open("/tmp/e2e/home/.claude/settings.json", "rb").read() == settings_before
assert open("/tmp/e2e/home/.claude.json", "rb").read() == user_before

os.remove("/tmp/e2e/magpie-fail")
# Startup auto-render may still hold the write lock right after the status
# flips to partial; wait for that same 409 lock response instead of failing.
for _ in range(60):
    code, payload, text = client.api("POST", "/api/magpie/startup-render/retry", {})
    if code == 409 and isinstance(payload, dict) and payload.get("error") == "另一个操作正在进行，请稍后重试。":
        time.sleep(0.5)
        continue
    break
assert code == 200 and payload.get("ok") is True and payload.get("failure") is None, (code, payload)
assert payload["startup_render"]["status"] == "success", payload
assert "已按环境变量自动配置工具" in payload["card_html"], payload["card_html"]
assert "data-overview-magpie-retry" not in payload["card_html"], payload["card_html"]
assert "data-magpie-retry" not in payload["status_html"], payload["status_html"]
assert key not in text and "SYNTHETIC_GATEWAY_RAW" not in text

page = client.api("GET", "/api/magpie")[1]
assert page["startup_render"]["status"] == "success" and not page["startup_render"].get("failure"), page
html = client.request("GET", "/magpie")[1]
for needle in [INLINE_CLAUDE, "已按环境变量自动配置工具"]:
    assert needle in html, needle
assert CLAUDE_SKIP not in html
assert 'data-magpie-retry="startup"' not in html
overview = client.request("GET", "/")[1]
assert "已按环境变量自动配置工具" in overview and 'data-overview-magpie-retry' not in overview
assert "SYNTHETIC_GATEWAY_RAW" not in html + overview and key not in html + overview

codex_config = open("/tmp/e2e/home/.codex/config.toml", encoding="utf-8").read()
assert target in codex_config, codex_config
dsh_patch = open("/tmp/e2e/home/.dsh/cordis.patch.yml", encoding="utf-8").read()
assert target in dsh_patch and "magpie-web-search" in dsh_patch, dsh_patch
settings_after = open("/tmp/e2e/home/.claude/settings.json", "rb").read()
user_after = open("/tmp/e2e/home/.claude.json", "rb").read()
assert settings_after == settings_before and user_after == user_before, "startup auto-render touched Claude files"

overview_page = client.request("GET", "/")[1]
csrf = re.search(r'name="csrf-token" content="([^"]+)"', overview_page).group(1)
client.csrf = csrf
code, page, text = client.api("POST", "/api/magpie/connection/save", {"target": target, "api_key": key})
assert code == 200 and page["status"]["state"] == "takeover", (code, page)
assert key not in text
snapshot = {"gateway_lines": len(open("/tmp/e2e/magpie-gateway.log", encoding="utf-8").read().splitlines())}
for rel in [".codex/config.toml", ".codex/models.json", ".dsh/cordis.patch.yml", ".claude/settings.json", ".claude.json"]:
    path = "/tmp/e2e/home/" + rel
    info = os.stat(path)
    snapshot[rel] = {
        "sha256": hashlib.sha256(open(path, "rb").read()).hexdigest(),
        "mtime_ns": info.st_mtime_ns,
    }
with open("/tmp/e2e/c2-before.json", "w", encoding="utf-8") as handle:
    json.dump(snapshot, handle)
print("PASS: Magpie C-2 startup render failure/retry, Claude skip, and takeover save")
PY
then
    fail "phase magpie-c2 startup retry failed"
fi

stop_web
start_web "$MAGPIE_TARGET" "$FAKE_MAGPIE_KEY" "group/deepseek-v4.1-flash"
wait_api_ready

if ! docker exec -i -u ubuntu "$NAME" env \
    WEB_PORT="$WEB_PORT" \
    MAGPIE_TARGET="$MAGPIE_TARGET" \
    FAKE_MAGPIE_KEY="$FAKE_MAGPIE_KEY" \
    python3 - "magpie-c2-takeover" <<'PY'
import hashlib
import json
import os
import sys
import time

sys.path.insert(0, "/tmp/e2e")
import api_lib

target = os.environ["MAGPIE_TARGET"]
key = os.environ["FAKE_MAGPIE_KEY"]
NO_SYNC = "已接管 Magpie。目前还没有已确认的同步范围，工具配置不会被改动。"
CLAUDE_SKIP = "启动时的自动配置没有写入 Claude 的密钥，因为它会以明文保存。需要时请在配置同步中预览并确认写入。"
before = json.load(open("/tmp/e2e/c2-before.json", encoding="utf-8"))
client = api_lib.login_client()
time.sleep(1.0)
code, page, _ = client.api("GET", "/api/magpie")
assert code == 200 and page["status"]["state"] == "takeover" and page["status"]["label"] == "已接管", page
assert page.get("no_sync_scope_text") == NO_SYNC, page
assert not page.get("claude_startup_skipped") and not page.get("startup_render"), page
html = client.request("GET", "/magpie")[1]
assert NO_SYNC in html and CLAUDE_SKIP not in html, html[:2000]
overview = client.request("GET", "/")[1]
for needle in ['data-magpie-card', 'data-magpie-state="takeover"', "已接管", "密钥已配置", NO_SYNC]:
    assert needle in overview, needle
assert "已按环境变量自动配置工具" not in overview and "data-overview-magpie-retry" not in overview
lines = open("/tmp/e2e/magpie-gateway.log", encoding="utf-8").read().splitlines()
assert len(lines) == before["gateway_lines"], (lines, before["gateway_lines"])
for rel in [".codex/config.toml", ".codex/models.json", ".dsh/cordis.patch.yml", ".claude/settings.json", ".claude.json"]:
    path = "/tmp/e2e/home/" + rel
    info = os.stat(path)
    assert hashlib.sha256(open(path, "rb").read()).hexdigest() == before[rel]["sha256"], rel
    assert info.st_mtime_ns == before[rel]["mtime_ns"], rel
assert key not in html + overview and key not in "\n".join(lines)
print("PASS: Magpie C-2 takeover restart skipped gateway and tool writes")
PY
then
    fail "phase magpie-c2 takeover skip failed"
fi
stop_web

echo "PASS: e2e-web-b complete"