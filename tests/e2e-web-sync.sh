#!/usr/bin/env bash
#
# End-to-end Web tool-sync scenarios in isolated containers using the image
# under test, the synthetic fake-multica CLI and the synthetic fake Magpie
# gateway.  The script never builds an image: the default tag is the candidate
# tag and IMAGE can override it with any already-built tag.
#
# Covered scenarios:
#   - initial no-key sync page and overview/Magpie entry states without any
#     "去同步" link; saving takeover mode through the Magpie connection API
#   - cached query/model results stay memory-only across a Web restart; the
#     first sync entry preselects nothing and keeps the scope note hidden
#   - preview writes nothing (files, mtimes, directories and state.json stay
#     unchanged), never contacts the gateway and never returns raw file text
#     or credential values; "核对写入范围" recheck rotates the token (old one is canceled) while
#     files are unchanged
#   - applying DSH, Codex and Claude Code with explicit Claude consent writes
#     all selected files and verifies readback, preserved user entries,
#     environment references, plaintext Claude credentials, modes and state;
#     server-formatted MM-DD HH:MM times, per-row description/next_step and
#     Claude's plaintext-file result copy are returned by the API and page
#   - repeating the same selection reports every tool as up to date (no token,
#     no mtime changes); MCP-only leaves model settings and unselected tools
#     untouched; default-model validation errors are rejected
#   - a corrupt Codex config.toml is reported as "暂不能写入" (对 parse 类) while
#     the other selected tool remains unblocked and the corrupt file is not
#     touched
#   - a read-only key blocks preview with the 只读密钥 failure class and shows
#     the read-only entry page; a connection change makes 待同步 visible on
#     the overview tile and sync title while the last sync line remains
#   - runtime.lock held by another entry shows the page_readonly lock page,
#     rejects preview with 运行锁占用 and hides "去同步"
#   - state.json carries the new sync/last_sync fields without key material or
#     key hashes; every captured page and log is checked for synthetic keys;
#     captured /sync pages pass assert_no_external_resource_requests
#   - the fake-DOM frontend harness runs with node inside the runtime image
#
# The fake CLI is mounted read-only into the temporary container override; it
# is never copied into, or expected in, the product image. The fake Magpie
# gateway and fixtures are mounted read-only into the target container only.
#
# Usage:
#   tests/e2e-web-sync.sh
#   IMAGE=multica-runtime:<tag> tests/e2e-web-sync.sh
#   tests/e2e-web-sync.sh --self-test
#
# Environment:
#   IMAGE         already-built image tag (default multica-runtime:ppy56-candidate;
#                 this script never builds)
#   WEB_BIND_ADDR published host address (default 127.0.0.1)
#   WEB_PORT      host and container admin port (default: free ephemeral port)
#   E2E_KEEP_TMP  set to 1 to retain the temporary directory
#
# Requires Docker, Python 3, curl (inside the image), node (inside the image
# for the frontend harness) and openssl on the host. --self-test runs only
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
FAKE_MAGPIE_KEY="sk-e2e-magpie-synthetic-key-0123456789"
FAKE_MAGPIE_KEY2="sk-e2e-magpie-synthetic-key2-9876543210"
FAKE_MAGPIE_GATEWAY="$ROOT/tests/fake-magpie-gateway"
DEFAULT_MODEL="group/glm-5.3-flash"
TARGET_PORT=19443
MAGPIE_PORT=19444

NAME="multica-web-sync-e2e-$$"
TARGET_CONTAINER="$NAME-target"
NETWORK="$NAME-net"
VOLUME="$NAME-data"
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

assert_no_external_resource_requests() {
    local desc="$1" file="$2" found=""
    if [ ! -f "$file" ] || [ ! -r "$file" ]; then
        fail "$desc: missing page file: $file"
        return 1
    fi
    if found="$(python3 - "$file" <<'PY'
import sys
from html.parser import HTMLParser

REQUEST_ATTRS = {
    "script": "src",
    "link": "href",
    "img": "src",
    "iframe": "src",
    "source": "src",
}

class ExternalRequestParser(HTMLParser):
    def __init__(self):
        super().__init__(convert_charrefs=True)
        self.found = []

    def handle_starttag(self, tag, attrs):
        attr_name = REQUEST_ATTRS.get(tag.lower())
        if not attr_name:
            return
        for name, value in attrs:
            if name.lower() != attr_name or value is None:
                continue
            value = value.translate({9: None, 10: None, 13: None}).strip().lower()
            if value.startswith("http://") or value.startswith("https://") or value.startswith("//"):
                self.found.append(f"<{tag} {attr_name}={value!r}>")

parser = ExternalRequestParser()
with open(sys.argv[1], encoding="utf-8", errors="replace") as handle:
    parser.feed(handle.read())
    parser.close()
if parser.found:
    print("; ".join(parser.found))
    sys.exit(1)
PY
)"; then
        pass "$desc"
    else
        fail "$desc: external resource requests: ${found:-unknown}"
    fi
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

    local external_bad="$TMP/self-test-external-bad.html"
    local external_good="$TMP/self-test-external-good.html"
    printf '<script src="ht&#10;tps://example.invalid/app.js"></script>\n' >"$external_bad"
    printf '<script src="/static/app.js"></script>\n' >"$external_good"
    local external_bad_out="" external_good_out="" external_bad_rc=0 external_good_rc=0
    external_bad_out="$(assert_no_external_resource_requests "external resource negative control" "$external_bad" 2>&1)" || external_bad_rc=$?
    external_good_out="$(assert_no_external_resource_requests "external resource positive control" "$external_good" 2>&1)" || external_good_rc=$?
    if [ "$external_bad_rc" -ne 0 ] && [ "$external_good_rc" -eq 0 ] \
        && case "$external_bad_out" in *"FAIL: external resource negative control"*) true ;; *) false ;; esac \
        && case "$external_good_out" in *"PASS: external resource positive control"*) true ;; *) false ;; esac; then
        pass "[self-test] external resource assertion rejects embedded newlines and allows local assets"
    else
        fail "external resource assertion self-test failed: bad_rc=$external_bad_rc good_rc=$external_good_rc"
    fi
    rm -f "$external_bad" "$external_good" 2>/dev/null || true

    local sim_log="$TMP/self-test-docker.log"
    local ok_dir="$TMP/self-test-cleanup-ok"
    mkdir -p "$ok_dir" || fail "self-test could not create cleanup fixture"
    printf 'cleanup\n' >"$ok_dir/file"

    local rc=0 out=""
    out="$(
        export PATH="$SELF_TEST_BIN:$PATH" DOCKER_STUB_LOG="$sim_log" CLEANUP_DOCKER=1
        export TMP="$ok_dir" NAME="self-test-ok" TARGET_CONTAINER="" \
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

    local missing_tmpdir="$TMP/nonexistent-tmpdir"
    local tmpdir_log="$TMP/tmpdir-failure.log"
    rc=0
    TMPDIR="$missing_tmpdir" "$ROOT/tests/e2e-web-sync.sh" --self-test >"$tmpdir_log" 2>&1 || rc=$?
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
if ! TMP="$(mktemp -d "${TMPDIR:-/tmp}/multica-e2e-web-sync.XXXXXX")"; then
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
for name in "$NAME" "$TARGET_CONTAINER"; do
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
MAGPIE_RO_TARGET="${MAGPIE_TARGET}/readonly"
MAGPIE_ALLOWED_TARGETS="${MAGPIE_TARGET},${MAGPIE_RO_TARGET}"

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
    local wait_daemon="${1:-1}"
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
    if [ "$wait_daemon" = "1" ]; then
        for _ in $(seq 1 150); do
            if ! docker exec -u ubuntu "$NAME" test -e /tmp/e2e/fake-daemon.running; then
                daemon_stopped=1
                break
            fi
            sleep 0.1
        done
        [ "$daemon_stopped" = 1 ] || fail "daemon marker remained after Web stop"
    fi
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

generate_magpie_tls() {
    local dir="$TMP/magpie-tls"
    mkdir -p "$dir" || fail "could not create Magpie TLS directory"
    openssl req -x509 -newkey rsa:2048 -nodes \
        -keyout "$dir/ca.key" -out "$dir/ca.crt" -days 2 \
        -subj "/CN=Multica E2E Sync CA" >/dev/null 2>&1 \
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
generate_magpie_tls
start_magpie_gateway
run_frontend_harness

docker exec -u ubuntu "$NAME" sh -c '
set -e
mkdir -p /tmp/e2e/host /tmp/e2e/secrets /tmp/e2e/tls /tmp/e2e/data /tmp/e2e/home /tmp/e2e/bin /tmp/e2e/pages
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
PY

docker exec -i -u ubuntu "$NAME" python3 - <<'PY'
import json
import os

home = "/tmp/e2e/home"
for sub in (".dsh", ".codex", ".claude"):
    path = os.path.join(home, sub)
    os.makedirs(path, mode=0o700, exist_ok=True)
    os.chmod(path, 0o700)
settings = {
    "env": {"KEEP_ME": "keep-me-marker-7f3a"},
}
with open(os.path.join(home, ".claude", "settings.json"), "w", encoding="utf-8") as handle:
    json.dump(settings, handle, ensure_ascii=False, indent=2)
    handle.write("\n")
os.chmod(os.path.join(home, ".claude", "settings.json"), 0o600)
claude_config = {
    "mcpServers": {
        "user-mcp": {"type": "stdio", "command": "user-mcp-command-marker-7f3a"}
    },
    "theme": "dark",
}
with open(os.path.join(home, ".claude.json"), "w", encoding="utf-8") as handle:
    json.dump(claude_config, handle, ensure_ascii=False, indent=2)
    handle.write("\n")
os.chmod(os.path.join(home, ".claude.json"), 0o600)
catalog = {"models": [{"slug": "user/custom-model", "display_name": "User Custom"}]}
with open(os.path.join(home, ".codex", "models.json"), "w", encoding="utf-8") as handle:
    json.dump(catalog, handle, ensure_ascii=False, indent=2)
    handle.write("\n")
PY

start_web "" "" ""
wait_inherited_startup

if ! docker exec -i -u ubuntu "$NAME" env \
    WEB_PORT="$WEB_PORT" \
    TARGET_CONTAINER="$TARGET_CONTAINER" \
    MAGPIE_PORT="$MAGPIE_PORT" \
    MAGPIE_TARGET="$MAGPIE_TARGET" \
    MAGPIE_RO_TARGET="$MAGPIE_RO_TARGET" \
    FAKE_PAT="$FAKE_PAT" \
    FAKE_MAGPIE_KEY="$FAKE_MAGPIE_KEY" \
    FAKE_MAGPIE_KEY2="$FAKE_MAGPIE_KEY2" \
    python3 - "initial-no-key-and-save" <<'PY'
import json
import os
import re
import sys

sys.path.insert(0, "/tmp/e2e")
import api_lib

TARGET = os.environ["MAGPIE_TARGET"]
RO_TARGET = os.environ["MAGPIE_RO_TARGET"]
KEY = os.environ["FAKE_MAGPIE_KEY"]
KEY2 = os.environ["FAKE_MAGPIE_KEY2"]
STATE_PATH = "/tmp/e2e/data/state.json"
MARKER_PATH = "/tmp/e2e/home/.multica/web-runtime/takeover.json"
GATEWAY_LOG = "/tmp/e2e/magpie-gateway.log"
PAGES = "/tmp/e2e/pages"
NO_SYNC = "已接管 Magpie。目前还没有已确认的同步范围，工具配置不会被改动。"
ADDRESS_CHANGE = "保存后，原来的密钥不再使用，查询结果和模型列表会被清除。"


def read_json(path):
    with open(path, encoding="utf-8") as handle:
        return json.load(handle)


def save_page(name, text):
    with open(os.path.join(PAGES, name), "w", encoding="utf-8") as handle:
        handle.write(text)


def gateway_lines():
    if not os.path.exists(GATEWAY_LOG):
        return []
    with open(GATEWAY_LOG, encoding="utf-8") as handle:
        lines = [line.strip() for line in handle if line.strip()]
    for line in lines:
        assert re.match(r"^(GET|HEAD|POST|PUT|DELETE|PATCH) /\S*$", line), line
        assert KEY not in line and KEY2 not in line and "Bearer" not in line, line
    return lines


def get_magpie(client):
    code, page, text = client.api("GET", "/api/magpie")
    assert code == 200, (code, page, text)
    return page


def get_overview(client):
    code, page, text = client.api("GET", "/api/overview")
    assert code == 200, (code, page, text)
    return page


def get_page(client, path):
    code, html = client.request("GET", path)
    assert code == 200, (path, code)
    return html


def preview_target(client, raw_target):
    code, payload, text = client.api("POST", "/api/magpie/connection/preview", {"target": raw_target})
    assert code == 200, (code, payload, text)
    return payload


client = api_lib.login_client()

# No key configured yet: /sync must show the blocking entry page, no stepper,
# no confirm dialog and no 去同步 links anywhere.
sync_view = client.api("GET", "/api/sync")[1]
assert sync_view["entry"]["kind"] == "no_key" and not sync_view["entry"]["ready"], sync_view["entry"]
assert sync_view["entry"]["blocked"] is True and sync_view["entry"]["go_sync"] is False, sync_view["entry"]
assert sync_view["source"]["key_configured"] is False and sync_view["source"]["query_ready"] is False, sync_view["source"]
assert sync_view["source"]["models_ready"] is False and sync_view["scope_confirmed"] is False, sync_view
assert sync_view.get("confirmed_scope") is None and sync_view.get("last_sync") is None, sync_view
assert sync_view["pending_sync"] is False, sync_view
magpie_view = get_magpie(client)
assert magpie_view["status"]["state"] == "unconfigured", magpie_view["status"]
assert magpie_view["status"]["label"] == "未配置 Magpie", magpie_view["status"]
assert magpie_view.get("key_configured") is False and not magpie_view.get("go_sync"), magpie_view
assert not magpie_view.get("query") and not magpie_view.get("models"), magpie_view
sync_no_key = get_page(client, "/harness/sync")
save_page("sync-no-key.html", sync_no_key)
for needle in [
    'data-entry-kind="no_key"',
    'data-sync-entry="no_key"',
    "还没有配置 Magpie 密钥",
    "配置 Magpie 连接后，才能把模型和 MCP 写入工具配置。",
    "去配置 Magpie →",
    'data-scope-confirmed="false"',
    'data-pending-sync="false"',
]:
    assert needle in sync_no_key, needle
for unwanted in ["sync-stepper", "sync-confirm-dialog", "去同步", "sync-step-scope"]:
    assert unwanted not in sync_no_key, unwanted
overview_no_key = get_page(client, "/")
save_page("overview-no-key.html", overview_no_key)
assert 'id="overview-go-sync"' not in overview_no_key
assert "data-sync-tile" in overview_no_key and "尚未同步" in overview_no_key
assert "暂无记录 · 未选择工具" in overview_no_key
magpie_no_key = get_page(client, "/magpie")
save_page("magpie-no-key.html", magpie_no_key)
assert 'id="magpie-go-sync"' not in magpie_no_key
assert "未配置 Magpie" in magpie_no_key
assert gateway_lines() == []
state_text = open(STATE_PATH, encoding="utf-8").read()
assert read_json(STATE_PATH)["connections"]["magpie"]["mode"] == "inherited"
assert KEY not in state_text and KEY2 not in state_text

# Save takeover mode. The first save on an unconfigured connection needs no
# address-change token.
initial_preview = preview_target(client, TARGET)
assert initial_preview.get("target_valid") is True, initial_preview
assert initial_preview.get("normalized_after") == TARGET, initial_preview
assert initial_preview.get("address_changed") is False, initial_preview
assert initial_preview.get("requires_key") is True, initial_preview
assert not initial_preview.get("confirm_token"), initial_preview
code, saved_page, text = client.api("POST", "/api/magpie/connection/save", {
    "target": TARGET, "api_key": KEY,
})
assert code == 200, (code, saved_page, text)
assert saved_page["status"]["state"] == "takeover" and saved_page["status"]["label"] == "已接管", saved_page["status"]
assert saved_page["target"] == TARGET, saved_page
assert saved_page.get("no_sync_scope_text") == NO_SYNC, saved_page
assert saved_page.get("key_configured") is True and not saved_page.get("query") and not saved_page.get("models"), saved_page

marker = read_json(MARKER_PATH)
assert marker["services"]["magpie"]["mode"] == "takeover", marker
assert marker["services"]["multica"]["mode"] == "inherited", marker
state = read_json(STATE_PATH)
assert state["connections"]["magpie"]["mode"] == "takeover", state["connections"]["magpie"]
saved = state["connections"]["magpie"]["saved"]
assert saved["target"] == {
    "scheme": "https",
    "host": os.environ["TARGET_CONTAINER"],
    "port": int(os.environ["MAGPIE_PORT"]),
    "path_prefix": "/",
}, saved
assert saved["target"]["scheme"] == "https" and saved["credential_version"] > 0, saved
main_version = saved["credential_version"]

# Immediately after takeover save, query is still missing: the form page is
# available, 去同步 is shown on both entry points and no selection is checked.
sync_view = client.api("GET", "/api/sync")[1]
assert sync_view["entry"]["kind"] == "form" and sync_view["entry"]["go_sync"] is True, sync_view["entry"]
assert sync_view["entry"]["failure"]["class"] == "尚未查询", sync_view["entry"]
assert sync_view["entry"]["ready"] is False and sync_view["entry"]["blocked"] is True, sync_view["entry"]
assert sync_view["source"]["mode"] == "takeover" and sync_view["source"]["target"] == TARGET, sync_view["source"]
assert sync_view["source"]["key_configured"] is True and sync_view["source"]["query_ready"] is False, sync_view["source"]
sync_before_query = get_page(client, "/harness/sync")
save_page("sync-before-query.html", sync_before_query)
for needle in [
    'data-entry-kind="form"',
    'data-mode="takeover"',
    'data-target="' + TARGET + '"',
    'data-query-ready="false"',
    'data-models-ready="false"',
    'data-key-configured="true"',
    'data-key-read-only="false"',
    'id="sync-stepper"',
    'id="sync-confirm-dialog"',
    'id="sync-scope-note" hidden',
    'id="sync-preview-button" disabled',
    "请至少选择一款工具。",
]:
    assert needle in sync_before_query, needle
for elem_id in ["sync-target-dsh", "sync-target-codex", "sync-target-claude", "sync-content-models", "sync-content-mcp", "sync-change-default"]:
    match = re.search(r'<input\b[^>]*\bid="%s"[^>]*>' % elem_id, sync_before_query)
    assert match, elem_id
    assert " checked" not in match.group(0), match.group(0)
assert " id=\"sync-scope-note\" hidden>" in sync_before_query
overview_before_query = get_page(client, "/")
save_page("overview-before-query.html", overview_before_query)
assert 'id="overview-go-sync"' in overview_before_query
assert NO_SYNC in overview_before_query
assert "data-sync-tile" in overview_before_query and "尚未同步" in overview_before_query
magpie_before_query = get_page(client, "/magpie")
save_page("magpie-before-query.html", magpie_before_query)
assert 'id="magpie-go-sync"' in magpie_before_query
assert NO_SYNC in magpie_before_query
overview = get_overview(client)
assert overview["magpie"]["state"] == "takeover" and overview["magpie"].get("go_sync") is True, overview["magpie"]
assert overview["magpie"].get("no_sync_scope_text") == NO_SYNC, overview["magpie"]
assert overview["sync"]["label"] == "尚未同步" and not overview["sync"].get("pending_sync"), overview["sync"]
assert gateway_lines() == []
print("PASS: sync initial no-key page, takeover save and 去同步 entry states")
PY
then
    fail "phase sync-initial no-key/save failed"
fi

stop_web
start_web "" "$FAKE_MAGPIE_KEY" ""
wait_inherited_startup

if ! docker exec -i -u ubuntu "$NAME" env \
    WEB_PORT="$WEB_PORT" \
    TARGET_CONTAINER="$TARGET_CONTAINER" \
    MAGPIE_TARGET="$MAGPIE_TARGET" \
    MAGPIE_RO_TARGET="$MAGPIE_RO_TARGET" \
    TARGET_PORT="$TARGET_PORT" \
    MAGPIE_PORT="$MAGPIE_PORT" \
    FAKE_PAT="$FAKE_PAT" \
    FAKE_PAT2="$FAKE_PAT2" \
    FAKE_MAGPIE_KEY="$FAKE_MAGPIE_KEY" \
    FAKE_MAGPIE_KEY2="$FAKE_MAGPIE_KEY2" \
    DEFAULT_MODEL="$DEFAULT_MODEL" \
    python3 - "sync-flow" <<'PY'
import hashlib
import json
import os
import re
import shutil
import stat
import sys
import time
import urllib.parse

sys.path.insert(0, "/tmp/e2e")
import api_lib

TARGET = os.environ["MAGPIE_TARGET"]
RO_TARGET = os.environ["MAGPIE_RO_TARGET"]
KEY = os.environ["FAKE_MAGPIE_KEY"]
KEY2 = os.environ["FAKE_MAGPIE_KEY2"]
DEFAULT_MODEL = os.environ["DEFAULT_MODEL"]
HOME = "/tmp/e2e/home"
STATE_PATH = "/tmp/e2e/data/state.json"
GATEWAY_LOG = "/tmp/e2e/magpie-gateway.log"
PAGES = "/tmp/e2e/pages"
NO_SYNC = "已接管 Magpie。目前还没有已确认的同步范围，工具配置不会被改动。"
ADDRESS_CHANGE = "保存后，原来的密钥不再使用，查询结果和模型列表会被清除。"
READONLY_NOTE = "只读密钥只能查看信息和用量，不能用于同步"
KEEP_MARKER = "keep-me-marker-7f3a"
MCP_MARKER = "user-mcp-command-marker-7f3a"
NO_CHANGES = "所选工具都已是最新，没有需要写入的变化。"


def read_json(path):
    with open(path, encoding="utf-8") as handle:
        return json.load(handle)


def read_text(path):
    with open(path, encoding="utf-8") as handle:
        return handle.read()


def read_bytes(path):
    with open(path, "rb") as handle:
        return handle.read()


def save_page(name, text):
    with open(os.path.join(PAGES, name), "w", encoding="utf-8") as handle:
        handle.write(text)


def state_raw():
    return read_bytes(STATE_PATH)


def gateway_lines():
    if not os.path.exists(GATEWAY_LOG):
        return []
    with open(GATEWAY_LOG, encoding="utf-8") as handle:
        lines = [line.strip() for line in handle if line.strip()]
    for line in lines:
        assert re.match(r"^(GET|HEAD|POST|PUT|DELETE|PATCH) /\S*$", line), line
        assert KEY not in line and KEY2 not in line and "Bearer" not in line, line
    return lines


def get_magpie(client):
    code, page, text = client.api("GET", "/api/magpie")
    assert code == 200, (code, page, text)
    return page


def get_overview(client):
    code, page, text = client.api("GET", "/api/overview")
    assert code == 200, (code, page, text)
    return page


def get_sync(client):
    code, page, text = client.api("GET", "/api/sync")
    assert code == 200, (code, page, text)
    return page


def get_page(client, path):
    code, html = client.request("GET", path)
    assert code == 200, (path, code)
    return html


def file_digest(path):
    digest = hashlib.sha256()
    with open(path, "rb") as handle:
        for chunk in iter(lambda: handle.read(65536), b""):
            digest.update(chunk)
    return digest.hexdigest()


def snapshot_tool_paths(roots):
    out = {}
    for rel in roots:
        path = os.path.join(HOME, rel)
        if not os.path.lexists(path):
            continue
        info = os.lstat(path)
        if stat.S_ISDIR(info.st_mode):
            out[rel] = ("dir", stat.S_IMODE(info.st_mode), info.st_mtime_ns)
            for root, dirs, files in os.walk(path):
                dirs.sort()
                files.sort()
                for name in dirs:
                    p = os.path.join(root, name)
                    st = os.lstat(p)
                    key = os.path.relpath(p, HOME)
                    out[key] = ("dir", stat.S_IMODE(st.st_mode), st.st_mtime_ns)
                for name in files:
                    p = os.path.join(root, name)
                    st = os.lstat(p)
                    key = os.path.relpath(p, HOME)
                    out[key] = ("file", stat.S_IMODE(st.st_mode), st.st_mtime_ns, st.st_size, file_digest(p))
        else:
            out[rel] = ("file", stat.S_IMODE(info.st_mode), info.st_mtime_ns, info.st_size, file_digest(path))
    return out


def assert_snapshot_unchanged(before, after, label):
    if before != after:
        changed = []
        for key in sorted(set(before) | set(after)):
            if before.get(key) != after.get(key):
                changed.append(key)
        raise AssertionError(f"{label}: tool paths changed: {changed}")


def input_tag(html, elem_id):
    match = re.search(r'<input\b[^>]*\bid="%s"[^>]*>' % re.escape(elem_id), html)
    assert match, f"missing input {elem_id}"
    return match.group(0)


def assert_checked(html, elem_id, want):
    tag = input_tag(html, elem_id)
    has = " checked" in tag
    assert has == want, f"{elem_id} checked={has}, want {want}: {tag}"


def sync_tile(html):
    match = re.search(r'<article class="tile" data-sync-tile[^>]*>.*?</article>', html, re.S)
    assert match, "sync tile missing"
    return match.group(0)


def tile_attr_value(tile, name):
    match = re.search(r'\b%s="([^"]*)"' % re.escape(name), tile)
    return match.group(1) if match else ""


def wait_sync_op(client, op_id):
    final = None
    for _ in range(200):
        code, op, _ = client.api("GET", "/api/sync/operations/" + urllib.parse.quote(op_id))
        assert code == 200, (code, op)
        if op.get("status") != "running":
            final = op
            break
        time.sleep(0.05)
    assert final is not None, f"sync operation {op_id} did not finish"
    return final


def preview_target(client, raw_target):
    code, payload, text = client.api("POST", "/api/magpie/connection/preview", {"target": raw_target})
    assert code == 200, (code, payload, text)
    return payload


def apply_sync(client, token, consent=False):
    body = {"confirm_token": token}
    if consent:
        body["claude_consent"] = True
    code, payload, text = client.api("POST", "/api/sync/apply", body)
    assert code == 200, (code, payload, text)
    op_id = payload.get("operation_id", "")
    assert op_id, payload
    op = wait_sync_op(client, op_id)
    assert op.get("status") == "done", op
    return op


def sync_preview(client, targets, contents, default_model=""):
    body = {"targets": targets, "contents": contents}
    if default_model:
        body["default_model"] = default_model
    code, payload, text = client.api("POST", "/api/sync/preview", body)
    return code, payload, text


client = api_lib.login_client()

# A Web restart keeps the takeover connection but clears memory-only query and
# model caches.
magpie = get_magpie(client)
assert magpie["status"]["state"] == "takeover", magpie["status"]
assert magpie.get("target") == TARGET and magpie.get("key_configured") is True, magpie
assert not magpie.get("query") and not magpie.get("models"), magpie
assert magpie.get("no_sync_scope_text") == NO_SYNC and magpie.get("go_sync") is True, magpie
sync_view = get_sync(client)
assert sync_view["entry"]["kind"] == "form" and sync_view["entry"]["go_sync"] is True, sync_view["entry"]
assert sync_view["entry"]["failure"]["class"] == "尚未查询", sync_view["entry"]
assert sync_view["source"]["query_ready"] is False and sync_view["source"]["models_ready"] is False, sync_view["source"]
assert sync_view["source"]["mode"] == "takeover" and sync_view["source"]["target"] == TARGET, sync_view["source"]
assert sync_view["scope_confirmed"] is False and sync_view["pending_sync"] is False, sync_view

before_cache_state = state_raw()
code, query_result, text = client.api("POST", "/api/magpie/key/query", {})
assert code == 200 and query_result.get("ok") is True, (code, query_result, text)
assert query_result["query"]["read_only"] is False, query_result["query"]
assert query_result["query"]["version"] == "v1.0-e2e", query_result["query"]
assert state_raw() == before_cache_state, "key query changed state.json"
code, models_result, text = client.api("POST", "/api/magpie/models/refresh", {})
assert code == 200 and models_result.get("ok") is True, (code, models_result, text)
model_items = models_result["models"]["models"]
assert len(model_items) == 3, model_items
model_ids = [item["id"] for item in model_items]
assert "group/deepseek-v4.1-flash" in model_ids and DEFAULT_MODEL in model_ids, model_ids
assert "nanogpt/z-ai/glm-5.3-uncensored" in model_ids, model_ids
glm = [item for item in model_items if item["id"] == DEFAULT_MODEL][0]
assert glm["label"] == "GLM 5.3 Flash", glm
assert state_raw() == before_cache_state, "model refresh changed state.json"
lines = gateway_lines()
assert lines == ["GET /v1/magpie/me", "GET /v1/models"], lines
assert "刷新成功" in models_result["models_html"]

sync_view = get_sync(client)
assert sync_view["entry"]["ready"] is True and sync_view["entry"]["blocked"] is False, sync_view["entry"]
assert sync_view["entry"]["go_sync"] is True, sync_view["entry"]
assert sync_view["source"]["key_configured"] is True and sync_view["source"]["query_ready"] is True, sync_view["source"]
assert sync_view["source"]["models_ready"] is True and sync_view["source"]["models_count"] == 3, sync_view["source"]
assert sync_view["source"]["address_valid"] is True and sync_view["source"]["key_read_only"] is False, sync_view["source"]
for field in ("query_at_text", "models_at_text"):
    assert re.fullmatch(r"\d{2}-\d{2} \d{2}:\d{2}", sync_view["source"].get(field, "")), sync_view["source"]
for field in ("query_at_datetime", "models_at_datetime"):
    assert re.match(r"\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}", sync_view["source"].get(field, "")), sync_view["source"]
assert sync_view["dsh_profiles"] == ["multica"] and sync_view["dsh_profiles_available"] is True, sync_view
option_ids = [item["id"] for item in sync_view.get("models", [])]
assert DEFAULT_MODEL in option_ids and "group/deepseek-v4.1-flash" in option_ids, option_ids

sync_ready = get_page(client, "/harness/sync")
save_page("sync-ready.html", sync_ready)
for needle in [
    'data-entry-kind="form"',
    'data-scope-confirmed="false"',
    'data-pending-sync="false"',
    'data-query-ready="true"',
    'data-models-ready="true"',
    'data-key-configured="true"',
    'data-key-read-only="false"',
    'data-target="' + TARGET + '"',
    'data-mode="takeover"',
    'data-dsh-profiles-available="true"',
    'id="sync-stepper"',
    'id="sync-confirm-dialog"',
    'id="sync-scope-note" hidden',
    'id="sync-source-target">' + TARGET + '<',
    "3 个模型",
    "可调用",
    "请至少选择一款工具。",
    "profile：<code>multica</code>",
]:
    assert needle in sync_ready, needle
for elem_id in ["sync-target-dsh", "sync-target-codex", "sync-target-claude", "sync-content-models", "sync-content-mcp", "sync-change-default"]:
    assert_checked(sync_ready, elem_id, False)
assert 'id="sync-preview-button" disabled' in sync_ready, sync_ready[:2000]
assert '<option value="' + DEFAULT_MODEL + '">' in sync_ready
assert re.search(r'可调用 · <time [^>]*datetime="[^"]+"[^>]*>\d{2}-\d{2} \d{2}:\d{2}</time> 查询', sync_ready), "sync source rendered server-formatted query time"
assert re.search(r'3 个模型 · <time [^>]*datetime="[^"]+"[^>]*>\d{2}-\d{2} \d{2}:\d{2}</time> 更新', sync_ready), "sync source rendered server-formatted models time"

overview_before_sync = get_page(client, "/")
save_page("overview-before-sync.html", overview_before_sync)
assert 'id="overview-go-sync"' in overview_before_sync
assert NO_SYNC in overview_before_sync
assert "data-sync-tile" in overview_before_sync and "尚未同步" in overview_before_sync
magpie_before_sync = get_page(client, "/magpie")
save_page("magpie-before-sync.html", magpie_before_sync)
assert 'id="magpie-go-sync"' in magpie_before_sync
assert NO_SYNC in magpie_before_sync
overview = get_overview(client)
assert overview["magpie"].get("go_sync") is True and overview["magpie"].get("no_sync_scope_text") == NO_SYNC, overview["magpie"]
assert overview["sync"]["label"] == "尚未同步" and not overview["sync"].get("pending_sync"), overview["sync"]

# Default model validation errors.
code, err, _ = client.api("POST", "/api/sync/preview", {
    "targets": ["dsh"], "contents": ["mcp"], "default_model": DEFAULT_MODEL,
})
assert code == 400 and err.get("error") == "仅同步 MCP 时不能切换默认模型。", (code, err)
code, err, _ = client.api("POST", "/api/sync/preview", {
    "targets": ["dsh"], "contents": ["models"], "default_model": "not/a-model",
})
assert code == 400 and err.get("error") == "默认模型不在当前模型清单中，请重新选择或刷新模型。", (code, err)
# Initial query/refresh plus the models preview's /v1/models re-fetch.
assert gateway_lines() == ["GET /v1/magpie/me"] + ["GET /v1/models"] * 2, gateway_lines()

# Full preview: no writes, no raw file text or key material; model preview refetches /v1/models.
all_roots = [".dsh", ".codex", ".claude", ".claude.json"]
snapshot_before_preview = snapshot_tool_paths(all_roots)
before_preview_state = state_raw()
full_selection = {"targets": ["dsh", "codex", "claude"], "contents": ["models", "mcp"], "default_model": DEFAULT_MODEL}
code, preview_payload, preview_text = client.api("POST", "/api/sync/preview", full_selection)
assert code == 200, (code, preview_payload, preview_text)
token = preview_payload.get("confirm_token", "")
assert token, preview_payload
preview = preview_payload["preview"]
assert preview["has_changes"] is True and preview["changes"] > 0 and preview["blocked"] is False, preview
assert preview["blocked"] is False and preview["total_files"] > 0, preview
assert preview["key_status"] == "verification_required", preview
assert preview["selection"] == {"targets": ["dsh", "codex", "claude"], "contents": ["models", "mcp"], "default_model": DEFAULT_MODEL, "change_default_model": True}, preview["selection"]
assert preview["source"]["target"] == TARGET and preview["source"]["mode"] == "takeover", preview["source"]
assert len(preview["targets"]) == 3, preview["targets"]
by_tool = {target["tool"]: target for target in preview["targets"]}
assert list(by_tool.keys()) == ["dsh", "codex", "claude"], by_tool.keys()
for tool in ("dsh", "codex", "claude"):
    target = by_tool[tool]
    assert target.get("blocked", False) is False and target["changed_files"] > 0, target
    if tool in ("dsh", "codex"):
        assert target["key_status"] == "verification_required", target
for unwanted in [KEY, KEY2, KEEP_MARKER, MCP_MARKER]:
    assert unwanted not in preview_text, f"preview response leaked {unwanted}"
assert_snapshot_unchanged(snapshot_before_preview, snapshot_tool_paths(all_roots), "preview")
assert state_raw() == before_preview_state, "preview changed state.json"
# The full preview re-fetches /v1/models once.
assert gateway_lines() == ["GET /v1/magpie/me"] + ["GET /v1/models"] * 3, gateway_lines()

# 核对写入范围: recheck with the preview token and unchanged files returns
# unchanged: true and rotates to a fresh token; the old token is canceled.
recheck_body = dict(full_selection)
recheck_body["confirm_token"] = token
code, recheck_payload, _ = client.api("POST", "/api/sync/preview", recheck_body)
assert code == 200, (code, recheck_payload)
assert recheck_payload.get("unchanged") is True, recheck_payload
recheck_token = recheck_payload.get("confirm_token", "")
assert recheck_token and recheck_token != token, recheck_payload
assert recheck_payload["preview"]["has_changes"] is True, recheck_payload["preview"]
assert_snapshot_unchanged(snapshot_before_preview, snapshot_tool_paths(all_roots), "recheck preview")
assert state_raw() == before_preview_state, "recheck preview changed state.json"
code, err, _ = client.api("POST", "/api/sync/apply", {"confirm_token": token})
assert code == 403 and err.get("code") == "confirm_invalid" and err.get("error") == "确认已失效，请重新预览。", (code, err)
assert state_raw() == before_preview_state, "canceled token apply changed state.json"

# Apply all three tools with explicit Claude consent using the rotated token.
op = apply_sync(client, recheck_token, consent=True)
result = op.get("result") or {}
assert result.get("status") == "written", result
result_targets = result.get("targets") or []
assert [item["tool"] for item in result_targets] == ["dsh", "codex", "claude"], result_targets
for item in result_targets:
    assert item["result"] == "written", item
assert op.get("steps") and [step["tool"] for step in op["steps"]] == ["dsh", "codex", "claude"], op.get("steps")
assert all(step["status"] == "written" for step in op["steps"]), op["steps"]

dsh_global = read_text(os.path.join(HOME, ".dsh", "cordis.patch.yml"))
dsh_profile = read_text(os.path.join(HOME, ".dsh", "profiles", "multica", "cordis.patch.yml"))
dsh_combined = dsh_global + "\n" + dsh_profile
for needle in [
    "magpie-web-search", "magpie-image-gen", "magpie-vision", "magpie-hub",
    TARGET + "/mcp/magpie/web-search", TARGET + "/mcp/magpie/image",
    TARGET + "/mcp/magpie/vision", TARGET + "/mcp/magpie/hub",
    "MAGPIE_API_KEY",
    "id: llm-pi-ai", "apiKeyEnv: MAGPIE_API_KEY", "baseURL: " + TARGET,
    "id: agent-default-model", "model: " + DEFAULT_MODEL,
]:
    assert needle in dsh_combined, needle
assert "process.env.MAGPIE_API_KEY" in dsh_combined
assert KEY not in dsh_combined and KEY2 not in dsh_combined

codex_config = read_text(os.path.join(HOME, ".codex", "config.toml"))
for needle in [
    'model = "' + DEFAULT_MODEL + '"', 'model_provider = "magpie"',
    "[model_providers.magpie]", 'base_url = "' + TARGET + '/v1"',
    'env_key = "MAGPIE_API_KEY"', 'wire_api = "responses"', 'requires_openai_auth = false',
    "magpie-web-search", "magpie-image-gen", "magpie-vision", "magpie-hub",
    'url = "' + TARGET + '/mcp/magpie/web-search"',
    'bearer_token_env_var = "MAGPIE_API_KEY"',
]:
    assert needle in codex_config, needle
assert KEY not in codex_config and KEY2 not in codex_config
codex_models_raw = read_text(os.path.join(HOME, ".codex", "models.json"))
for needle in ["user/custom-model", "group/deepseek-v4.1-flash", DEFAULT_MODEL, "nanogpt/z-ai/glm-5.3-uncensored"]:
    assert needle in codex_models_raw, needle
assert KEY not in codex_models_raw and KEY2 not in codex_models_raw

claude_settings_raw = read_text(os.path.join(HOME, ".claude", "settings.json"))
claude_settings = json.loads(claude_settings_raw)
assert claude_settings["env"]["KEEP_ME"] == KEEP_MARKER, claude_settings
assert claude_settings["env"]["ANTHROPIC_BASE_URL"] == TARGET, claude_settings
assert claude_settings["env"]["ANTHROPIC_AUTH_TOKEN"] == KEY, claude_settings
for alias in [
    "ANTHROPIC_MODEL", "ANTHROPIC_DEFAULT_OPUS_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL",
    "ANTHROPIC_DEFAULT_HAIKU_MODEL", "ANTHROPIC_DEFAULT_FABLE_MODEL",
]:
    assert claude_settings["env"][alias] == DEFAULT_MODEL, (alias, claude_settings)
claude_picker = claude_settings.get("modelPicker")
assert claude_picker and claude_picker.get("replaceBuiltInOptions") is True, claude_picker
assert "behavesAs" not in claude_settings and "behavesAs" not in claude_picker, claude_settings
claude_picker_options = claude_picker.get("options")
assert claude_picker_options and len(claude_picker_options) == 3, claude_picker_options
for option, expected_model, expected_label in zip(
    claude_picker_options,
    ["group/deepseek-v4.1-flash", DEFAULT_MODEL, "nanogpt/z-ai/glm-5.3-uncensored"],
    ["group/deepseek-v4.1-flash", "GLM 5.3 Flash", "nanogpt/z-ai/glm-5.3-uncensored"],
):
    assert option == {
        "model": expected_model,
        "label": expected_label,
        "description": "via Magpie",
    }, option
assert stat.S_IMODE(os.stat(os.path.join(HOME, ".claude", "settings.json")).st_mode) == 0o600
claude_config_raw = read_text(os.path.join(HOME, ".claude.json"))
claude_config = json.loads(claude_config_raw)
assert claude_config["mcpServers"]["user-mcp"]["command"] == MCP_MARKER, claude_config
assert claude_config["theme"] == "dark", claude_config
for name, path in [
    ("magpie-web-search", "/mcp/magpie/web-search"),
    ("magpie-image-gen", "/mcp/magpie/image"),
    ("magpie-vision", "/mcp/magpie/vision"),
    ("magpie-hub", "/mcp/magpie/hub"),
]:
    entry = claude_config["mcpServers"][name]
    assert entry["type"] == "http" and entry["url"] == TARGET + path, (name, entry)
    assert entry["headers"]["Authorization"] == "Bearer " + KEY, (name, entry)
assert stat.S_IMODE(os.stat(os.path.join(HOME, ".claude.json")).st_mode) == 0o600
assert KEY in claude_settings_raw and KEY in claude_config_raw, "Claude files should contain the plaintext key"
assert KEY2 not in claude_settings_raw and KEY2 not in claude_config_raw

state = read_json(STATE_PATH)
sync_state = state["sync"]
assert sync_state["targets"] == ["dsh", "codex", "claude"], sync_state
assert sync_state["contents"] == ["models", "mcp"], sync_state
assert sync_state.get("change_default_model") is True and sync_state.get("default_model") == DEFAULT_MODEL, sync_state
assert sync_state.get("confirmed_at"), sync_state
connection = sync_state["connection"]
assert set(connection.keys()) == {"mode", "target", "credential_version"}, connection
assert connection["mode"] == "takeover", connection
assert connection["target"] == {
    "scheme": "https", "host": os.environ["TARGET_CONTAINER"], "port": int(os.environ["MAGPIE_PORT"]), "path_prefix": "/",
}, connection
assert connection["credential_version"] == state["connections"]["magpie"]["saved"]["credential_version"], connection
main_version = connection["credential_version"]
last_sync = state["last_sync"]
assert last_sync["status"] == "written" and not last_sync.get("pending"), last_sync
assert last_sync.get("at"), last_sync
assert last_sync["targets"] == ["dsh", "codex", "claude"], last_sync
assert last_sync["contents"] == ["models", "mcp"], last_sync
assert len(last_sync["items"]) == 3, last_sync
items_by_tool = {item["tool"]: item for item in last_sync["items"]}
for tool in ("dsh", "codex", "claude"):
    item = items_by_tool[tool]
    assert item["result"] == "written" and item.get("files"), item
    assert item.get("description"), item
    assert item.get("next_step", "") == "", item
assert "回读通过 · 配置已写入。任务密钥可用。" in items_by_tool["dsh"]["description"], items_by_tool["dsh"]
claude_item = items_by_tool["claude"]
assert "回读通过 · 生效未验证。" in claude_item["description"], claude_item
assert "已写入明文 Key：~/.claude/settings.json、~/.claude.json。" in claude_item["description"], claude_item
assert "容器内的 MCP 文件在容器重建后会丢失。" in claude_item["description"], claude_item
assert "任务密钥可用" not in claude_item["description"], claude_item
dsh_files = " ".join(items_by_tool["dsh"]["files"])
assert ".dsh/cordis.patch.yml" in dsh_files and ".dsh/profiles/multica/cordis.patch.yml" in dsh_files, dsh_files
codex_files = " ".join(items_by_tool["codex"]["files"])
assert ".codex/config.toml" in codex_files and ".codex/models.json" in codex_files, codex_files
claude_files = " ".join(items_by_tool["claude"]["files"])
assert ".claude/settings.json" in claude_files and ".claude.json" in claude_files, claude_files
for tool in ("dsh", "codex"):
    assert items_by_tool[tool].get("key_status") == "available", items_by_tool[tool]
state_text = read_text(STATE_PATH)
for unwanted in [KEY, KEY2, "key_hash", "keyHash"]:
    assert unwanted not in state_text, f"state.json leaked {unwanted}"

sync_view = get_sync(client)
assert sync_view["scope_confirmed"] is True and sync_view["pending_sync"] is False, sync_view
assert sync_view["entry"]["go_sync"] is False, sync_view["entry"]
assert sync_view["confirmed_scope"]["targets"] == ["dsh", "codex", "claude"], sync_view["confirmed_scope"]
assert sync_view["confirmed_scope"]["contents"] == ["models", "mcp"], sync_view["confirmed_scope"]
assert sync_view["confirmed_scope"]["change_default_model"] is True, sync_view["confirmed_scope"]
assert sync_view["confirmed_scope"]["default_model"] == DEFAULT_MODEL, sync_view["confirmed_scope"]
assert sync_view["last_sync"]["status"] == "written" and sync_view["last_sync"]["written_count"] == 3, sync_view["last_sync"]
assert len(sync_view["last_sync"]["items"]) == 3, sync_view["last_sync"]
assert re.fullmatch(r"\d{2}-\d{2} \d{2}:\d{2}", sync_view["last_sync"].get("at_text", "")), sync_view["last_sync"]
assert re.match(r"\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}", sync_view["last_sync"].get("at_datetime", "")), sync_view["last_sync"]

overview_after_apply = get_page(client, "/")
save_page("overview-after-apply.html", overview_after_apply)
assert 'id="overview-go-sync"' not in overview_after_apply
assert NO_SYNC not in overview_after_apply
tile = sync_tile(overview_after_apply)
assert tile_attr_value(tile, "data-sync-status") == "written", tile
assert "3 款已写入" in tile and "DSH、Codex、Claude Code" in tile, tile
assert "查看结果" not in tile, tile
assert "data-sync-pending" not in tile, tile
magpie_after_apply = get_page(client, "/magpie")
save_page("magpie-after-apply.html", magpie_after_apply)
assert 'id="magpie-go-sync"' not in magpie_after_apply
assert NO_SYNC not in magpie_after_apply
overview = get_overview(client)
assert not overview["magpie"].get("go_sync") and not overview["magpie"].get("no_sync_scope_text"), overview["magpie"]
assert overview["sync"]["label"] == "3 款已写入" and overview["sync"]["last_status"] == "written", overview["sync"]
assert overview["sync"].get("written_count") == 3 and overview["sync"].get("targets") == ["dsh", "codex", "claude"], overview["sync"]
magpie = get_magpie(client)
assert not magpie.get("go_sync") and not magpie.get("no_sync_scope_text"), magpie

sync_after_apply = get_page(client, "/harness/sync")
save_page("sync-after-apply.html", sync_after_apply)
for needle in [
    'data-entry-kind="form"',
    'data-scope-confirmed="true"',
    'data-pending-sync="false"',
    'id="sync-scope-note">取消选择只影响之后的同步，不会删除已经写入的配置。</p>',
    "3 款已写入",
    "取消选择只影响之后的同步，不会删除已经写入的配置。",
    '<option value="' + DEFAULT_MODEL + '" selected>',
    "GLM 5.3 Flash",
]:
    assert needle in sync_after_apply, needle
assert ' id="sync-scope-note" hidden>' not in sync_after_apply
for elem_id in ["sync-target-dsh", "sync-target-codex", "sync-target-claude", "sync-content-models", "sync-content-mcp", "sync-change-default"]:
    assert_checked(sync_after_apply, elem_id, True)

sync_result = get_page(client, "/harness/sync?result=1")
save_page("sync-result.html", sync_result)
for needle in [
    'data-step="result"',
    'id="sync-result-table"',
    'data-sync-result-tool="dsh"',
    'data-sync-result-tool="codex"',
    'data-sync-result-tool="claude"',
    'class="badge ok">已写入</span>',
    "回读通过 · 配置已写入。任务密钥可用。",
    "回读通过 · 生效未验证。",
    "已写入明文 Key：~/.claude/settings.json、~/.claude.json。",
    "容器内的 MCP 文件在容器重建后会丢失。",
    "DSH 已写入；Codex 已写入；Claude Code 已写入",
    'id="sync-result-restore-failed" class="error" role="alert" hidden',
]:
    assert needle in sync_result, needle
assert re.search(r'上次同步 <time [^>]*datetime="[^"]+"[^>]*>\d{2}-\d{2} \d{2}:\d{2}</time>', sync_result), "result page rendered server-formatted last sync time"
assert KEY not in sync_result and KEY2 not in sync_result

# Repeating the same selection is a no-op: no token, no file or mtime change.
snapshot_after_apply = snapshot_tool_paths(all_roots)
before_repeat_state = state_raw()
code, repeat_payload, repeat_text = client.api("POST", "/api/sync/preview", full_selection)
assert code == 200, (code, repeat_payload, repeat_text)
assert not repeat_payload.get("confirm_token"), repeat_payload
assert repeat_payload.get("unchanged") is not True, repeat_payload
repeat_preview = repeat_payload["preview"]
assert repeat_preview["has_changes"] is False and repeat_preview["changes"] == 0, repeat_preview
assert repeat_preview["blocked"] is False, repeat_preview
for target in repeat_preview["targets"]:
    assert target.get("blocked", False) is False and target["changed_files"] == 0, target
    for file_plan in target["files"]:
        assert file_plan["changed"] is False, file_plan
assert_snapshot_unchanged(snapshot_after_apply, snapshot_tool_paths(all_roots), "repeat preview")
assert state_raw() == before_repeat_state, "repeat preview changed state.json"
# Initial refresh, invalid/full/recheck/repeat previews each re-fetch /v1/models.
assert gateway_lines() == ["GET /v1/magpie/me"] + ["GET /v1/models"] * 5, gateway_lines()

# MCP-only for Codex: model settings and unselected tools stay untouched.
codex_config_path = os.path.join(HOME, ".codex", "config.toml")
codex_text = read_text(codex_config_path)
assert 'model = "' + DEFAULT_MODEL + '"' in codex_text, codex_text
codex_text = re.sub(r'(?m)^model = .*$', 'model = "user/keep"', codex_text, count=1)
codex_text = re.sub(r'(?m)^model_provider = .*$', 'model_provider = "user"', codex_text, count=1)
old_mcp_url = TARGET + "/mcp/magpie/web-search"
assert old_mcp_url in codex_text
codex_text = codex_text.replace(old_mcp_url, "https://stale.example/mcp/magpie/web-search", 1)
with open(codex_config_path, "w", encoding="utf-8") as handle:
    handle.write(codex_text)
codex_config_before_mcp = read_text(codex_config_path)
snapshot_unselected = snapshot_tool_paths([".dsh", ".claude", ".claude.json", ".codex/models.json"])
before_mcp_state = state_raw()
mcp_selection = {"targets": ["codex"], "contents": ["mcp"]}
code, mcp_preview_payload, mcp_preview_text = client.api("POST", "/api/sync/preview", mcp_selection)
assert code == 200, (code, mcp_preview_payload, mcp_preview_text)
mcp_token = mcp_preview_payload.get("confirm_token", "")
assert mcp_token, mcp_preview_payload
mcp_preview = mcp_preview_payload["preview"]
assert mcp_preview["has_changes"] is True and mcp_preview["blocked"] is False, mcp_preview
assert mcp_preview["selection"]["targets"] == ["codex"] and mcp_preview["selection"]["contents"] == ["mcp"], mcp_preview["selection"]
assert not mcp_preview["selection"].get("change_default_model"), mcp_preview["selection"]
assert not mcp_preview["selection"].get("default_model"), mcp_preview["selection"]
assert len(mcp_preview["targets"]) == 1 and mcp_preview["targets"][0]["tool"] == "codex", mcp_preview["targets"]
assert mcp_preview["targets"][0].get("blocked", False) is False and mcp_preview["targets"][0]["changed_files"] > 0, mcp_preview["targets"][0]
assert "user/keep" not in mcp_preview_text, "MCP-only preview leaked raw model text"
assert_snapshot_unchanged(snapshot_unselected, snapshot_tool_paths([".dsh", ".claude", ".claude.json", ".codex/models.json"]), "MCP-only preview")
assert read_text(codex_config_path) == codex_config_before_mcp
assert state_raw() == before_mcp_state, "MCP-only preview changed state.json"

op = apply_sync(client, mcp_token, consent=False)
result = op.get("result") or {}
assert result.get("status") == "written", result
assert [item["tool"] for item in result.get("targets", [])] == ["codex"], result.get("targets")
assert result["targets"][0]["result"] == "written", result["targets"]
assert result["targets"][0].get("key_status") == "available", result["targets"]
codex_after_mcp = read_text(codex_config_path)
assert 'model = "user/keep"' in codex_after_mcp and 'model_provider = "user"' in codex_after_mcp, codex_after_mcp
assert 'url = "' + TARGET + '/mcp/magpie/web-search"' in codex_after_mcp, codex_after_mcp
assert "https://stale.example/mcp/magpie/web-search" not in codex_after_mcp, codex_after_mcp
for server in ("magpie-web-search", "magpie-image-gen", "magpie-vision", "magpie-hub"):
    assert "mcp_servers." + server in codex_after_mcp, (server, codex_after_mcp)
assert "bearer_token_env_var" in codex_after_mcp
assert KEY not in codex_after_mcp and KEY2 not in codex_after_mcp
assert_snapshot_unchanged(snapshot_unselected, snapshot_tool_paths([".dsh", ".claude", ".claude.json", ".codex/models.json"]), "MCP-only apply")
state = read_json(STATE_PATH)
sync_state = state["sync"]
assert sync_state["targets"] == ["codex"] and sync_state["contents"] == ["mcp"], sync_state
assert not sync_state.get("change_default_model") and not sync_state.get("default_model"), sync_state
assert sync_state["connection"]["credential_version"] == main_version, sync_state["connection"]
assert state["last_sync"]["targets"] == ["codex"] and state["last_sync"]["contents"] == ["mcp"], state["last_sync"]
assert state["last_sync"]["status"] == "written", state["last_sync"]
assert len(state["last_sync"]["items"]) == 1 and state["last_sync"]["items"][0]["tool"] == "codex", state["last_sync"]
state_text = read_text(STATE_PATH)
assert KEY not in state_text and KEY2 not in state_text and "key_hash" not in state_text and "keyHash" not in state_text

overview_after_mcp = get_page(client, "/")
save_page("overview-after-mcp.html", overview_after_mcp)
assert 'id="overview-go-sync"' not in overview_after_mcp
tile = sync_tile(overview_after_mcp)
assert tile_attr_value(tile, "data-sync-status") == "written", tile
assert "1 款已写入" in tile and "Codex" in tile, tile
assert "data-sync-pending" not in tile, tile
sync_after_mcp = get_page(client, "/harness/sync")
save_page("sync-after-mcp.html", sync_after_mcp)
for needle in [
    'data-scope-confirmed="true"',
    'data-pending-sync="false"',
    'id="sync-default-row" hidden',
    'id="sync-scope-note">取消选择只影响之后的同步，不会删除已经写入的配置。</p>',
    "1 款已写入",
]:
    assert needle in sync_after_mcp, needle
assert_checked(sync_after_mcp, "sync-target-dsh", False)
assert_checked(sync_after_mcp, "sync-target-codex", True)
assert_checked(sync_after_mcp, "sync-target-claude", False)
assert_checked(sync_after_mcp, "sync-content-models", False)
assert_checked(sync_after_mcp, "sync-content-mcp", True)

# Corrupt config.toml: Codex is "暂不能写入" with refusal class parse while DSH
# stays unblocked; preview writes nothing and creates no token.
codex_backup = read_bytes(codex_config_path)
safe_mode = stat.S_IMODE(os.stat(codex_config_path).st_mode)
with open(codex_config_path, "w", encoding="utf-8") as handle:
    handle.write("model = [\n")
corrupt_raw = read_bytes(codex_config_path)
corrupt_state = state_raw()
code, bad_payload, bad_text = client.api("POST", "/api/sync/preview", {
    "targets": ["dsh", "codex"], "contents": ["models", "mcp"], "default_model": DEFAULT_MODEL,
})
assert code == 200, (code, bad_payload, bad_text)
bad_preview = bad_payload["preview"]
assert bad_preview["blocked"] is True, bad_preview
assert bad_preview["has_changes"] is False and bad_preview["changes"] == 0, bad_preview
assert not bad_payload.get("confirm_token"), bad_payload
bad_by_tool = {target["tool"]: target for target in bad_preview["targets"]}
assert bad_by_tool["dsh"].get("blocked", False) is False and bad_by_tool["dsh"]["changed_files"] == 0, bad_by_tool["dsh"]
codex_bad = bad_by_tool["codex"]
assert codex_bad["blocked"] is True and codex_bad["blocked_class"] == "parse", codex_bad
assert codex_bad["blocked_path"] == codex_config_path, codex_bad
assert codex_bad.get("blocked_reason") and "cannot parse" in codex_bad["blocked_reason"], codex_bad
assert codex_bad.get("refusals") and codex_bad["refusals"][0]["class"] == "parse", codex_bad
assert codex_bad["changed_files"] == 0, codex_bad
assert read_bytes(codex_config_path) == corrupt_raw, "preview modified corrupt config.toml"
assert state_raw() == corrupt_state, "corrupt preview changed state.json"
with open(codex_config_path, "wb") as handle:
    handle.write(codex_backup)
os.chmod(codex_config_path, safe_mode)
assert read_bytes(codex_config_path) == codex_backup

# Read-only key: switching the saved target to /readonly requires address
# confirmation and key2. Preview is then rejected with 只读密钥 and the page
# shows the read-only entry; the confirmed scope now shows 待同步 while the
# last sync line remains.
ro_preview = preview_target(client, RO_TARGET)
assert ro_preview.get("target_valid") is True and ro_preview.get("normalized_after") == RO_TARGET, ro_preview
assert ro_preview.get("address_changed") is True and ro_preview.get("requires_key") is True, ro_preview
assert ro_preview.get("normalized_before") == TARGET, ro_preview
ro_token = ro_preview.get("confirm_token", "")
assert ro_token and ro_preview.get("message") == ADDRESS_CHANGE, ro_preview
code, ro_err, _ = client.api("POST", "/api/magpie/connection/save", {
    "target": RO_TARGET, "api_key": "", "confirm_token": ro_token,
})
assert code == 400 and "地址已变化" in ro_err.get("error", ""), (code, ro_err)
code, ro_saved, text = client.api("POST", "/api/magpie/connection/save", {
    "target": RO_TARGET, "api_key": KEY2, "confirm_token": ro_token,
})
assert code == 200, (code, ro_saved, text)
assert ro_saved["status"]["state"] == "takeover" and ro_saved["target"] == RO_TARGET, ro_saved
assert not ro_saved.get("no_sync_scope_text"), ro_saved
assert not ro_saved.get("query") and not ro_saved.get("models"), ro_saved
lines_before_ro_query = gateway_lines()

code, ro_query, text = client.api("POST", "/api/magpie/key/query", {})
assert code == 200 and ro_query.get("ok") is True, (code, ro_query, text)
assert ro_query["query"]["read_only"] is True and ro_query["query"]["name"] == "只***", ro_query["query"]
assert ro_query["view"].get("read_only_tag") == "只读" and ro_query["view"].get("read_only_note") == READONLY_NOTE, ro_query["view"]
assert READONLY_NOTE in ro_query["query_html"]
lines = gateway_lines()
assert lines[-1] == "GET /readonly/v1/magpie/me" and len(lines) == len(lines_before_ro_query) + 1, lines
magpie = get_magpie(client)
assert magpie["status"]["state"] == "takeover" and magpie.get("target") == RO_TARGET, magpie
assert magpie.get("read_only_tag") == "只读" and magpie.get("read_only_note") == READONLY_NOTE, magpie
assert not magpie.get("go_sync") and not magpie.get("no_sync_scope_text"), magpie

sync_view = get_sync(client)
assert sync_view["entry"]["kind"] == "readonly", sync_view["entry"]
assert sync_view["entry"]["blocked"] is True and sync_view["entry"]["go_sync"] is False, sync_view["entry"]
assert sync_view["entry"]["key_read_only"] is True, sync_view["entry"]
assert sync_view["entry"]["failure"]["class"] == "只读密钥", sync_view["entry"]
assert sync_view["entry"]["failure"]["reason"] == "当前密钥只读，不能用于同步工具配置。", sync_view["entry"]
assert sync_view["entry"]["failure"]["next_step"] == "请更换为可写入的密钥并重新查询。", sync_view["entry"]
assert sync_view["source"]["target"] == RO_TARGET and sync_view["source"]["key_read_only"] is True, sync_view["source"]
assert sync_view["scope_confirmed"] is True, sync_view
assert sync_view["pending_sync"] is True and sync_view.get("pending_sync_text") == "待同步", sync_view
assert sync_view["confirmed_scope"]["targets"] == ["codex"] and sync_view["confirmed_scope"]["contents"] == ["mcp"], sync_view["confirmed_scope"]
assert sync_view["last_sync"]["status"] == "written" and sync_view["last_sync"]["written_count"] == 1, sync_view["last_sync"]
assert sync_view["last_sync"]["targets"] == ["codex"], sync_view["last_sync"]

sync_readonly = get_page(client, "/harness/sync")
save_page("sync-readonly.html", sync_readonly)
for needle in [
    'data-entry-kind="readonly"',
    'data-sync-entry="readonly"',
    'data-scope-confirmed="true"',
    'data-pending-sync="true"',
    'data-key-read-only="true"',
    'data-target="' + RO_TARGET + '"',
    "密钥为只读",
    "只读密钥只能查看信息和用量，不能用于同步。",
    "更换密钥 →",
    "data-sync-pending",
    "<strong>待同步</strong>",
    "上次同步",
    "1 款已写入",
]:
    assert needle in sync_readonly, needle
for unwanted in ["sync-stepper", "sync-confirm-dialog", "sync-step-scope", "去同步", "取消选择只影响之后的同步"]:
    assert unwanted not in sync_readonly, unwanted
assert KEY not in sync_readonly and KEY2 not in sync_readonly

overview_readonly = get_page(client, "/")
save_page("overview-readonly.html", overview_readonly)
assert 'id="overview-go-sync"' not in overview_readonly
assert NO_SYNC not in overview_readonly
ro_tile = sync_tile(overview_readonly)
assert tile_attr_value(ro_tile, "data-sync-pending") == "true", ro_tile
assert tile_attr_value(ro_tile, "data-sync-status") == "written", ro_tile
assert "待同步" in ro_tile and "Codex" in ro_tile, ro_tile
assert "查看结果" not in ro_tile, ro_tile
magpie_readonly = get_page(client, "/magpie")
save_page("magpie-readonly.html", magpie_readonly)
assert 'id="magpie-go-sync"' not in magpie_readonly
assert NO_SYNC not in magpie_readonly
assert READONLY_NOTE in magpie_readonly
overview = get_overview(client)
assert overview["sync"]["label"] == "待同步" and overview["sync"].get("pending_sync") is True, overview["sync"]
assert overview["sync"]["last_status"] == "written" and overview["sync"].get("written_count") == 1, overview["sync"]
assert overview["sync"].get("targets") == ["codex"], overview["sync"]
assert not overview["magpie"].get("go_sync") and not overview["magpie"].get("no_sync_scope_text"), overview["magpie"]

code, ro_preview_err, text = client.api("POST", "/api/sync/preview", {"targets": ["codex"], "contents": ["mcp"]})
assert code == 409, (code, ro_preview_err, text)
assert ro_preview_err.get("error") == "当前密钥只读，不能用于同步工具配置。", ro_preview_err
failure = ro_preview_err.get("failure") or {}
assert failure.get("class") == "只读密钥", failure
assert failure.get("reason") == "当前密钥只读，不能用于同步工具配置。", failure
assert failure.get("next_step") == "请更换为可写入的密钥并重新查询。", failure
assert gateway_lines() == lines, "read-only preview contacted gateway"

state = read_json(STATE_PATH)
saved = state["connections"]["magpie"]["saved"]
assert state["connections"]["magpie"]["mode"] == "takeover", state["connections"]["magpie"]
assert saved["target"]["path_prefix"] == "/readonly", saved
ro_version = saved["credential_version"]
assert ro_version > main_version, (ro_version, main_version)
assert state["sync"]["connection"]["credential_version"] == main_version, state["sync"]["connection"]
assert state["sync"]["connection"]["target"]["path_prefix"] == "/", state["sync"]["connection"]
state_text = read_text(STATE_PATH)
assert KEY not in state_text and KEY2 not in state_text and "key_hash" not in state_text and "keyHash" not in state_text
print("PASS: sync preview/apply/repeat/MCP-only/corrupt/readonly flows and state fields")
PY
then
    fail "phase sync-flow failed"
fi

stop_web
docker exec -i -u ubuntu "$NAME" sh -c 'cat > /tmp/e2e/lock_holder.py && chmod 644 /tmp/e2e/lock_holder.py' <<'PY'
import fcntl
import os
import time

path = "/tmp/e2e/home/.multica/web-runtime/runtime.lock"
os.makedirs(os.path.dirname(path), exist_ok=True)
handle = open(path, "a+")
fcntl.flock(handle, fcntl.LOCK_EX)
with open("/tmp/e2e/lock_holder.pid", "w", encoding="utf-8") as pid_file:
    pid_file.write(str(os.getpid()))
with open("/tmp/e2e/lock_holder.ready", "w", encoding="utf-8") as ready_file:
    ready_file.write("ready")
time.sleep(300)
PY
docker exec -u ubuntu "$NAME" rm -f /tmp/e2e/lock_holder.ready /tmp/e2e/lock_holder.pid >/dev/null 2>&1 || true
docker exec -d -u ubuntu "$NAME" python3 /tmp/e2e/lock_holder.py || fail "start runtime.lock holder"
holder_ready=0
for _ in $(seq 1 100); do
    if docker exec -u ubuntu "$NAME" test -s /tmp/e2e/lock_holder.ready; then
        holder_ready=1
        break
    fi
    sleep 0.05
done
[ "$holder_ready" = 1 ] || fail "runtime.lock holder did not become ready"

start_web "" "$FAKE_MAGPIE_KEY" ""

if ! docker exec -i -u ubuntu "$NAME" env \
    WEB_PORT="$WEB_PORT" \
    MAGPIE_TARGET="$MAGPIE_TARGET" \
    MAGPIE_RO_TARGET="$MAGPIE_RO_TARGET" \
    FAKE_PAT="$FAKE_PAT" \
    FAKE_PAT2="$FAKE_PAT2" \
    FAKE_MAGPIE_KEY="$FAKE_MAGPIE_KEY" \
    FAKE_MAGPIE_KEY2="$FAKE_MAGPIE_KEY2" \
    python3 - "lock-phase" <<'PY'
import json
import os
import sys

sys.path.insert(0, "/tmp/e2e")
import api_lib

TARGET = os.environ["MAGPIE_TARGET"]
RO_TARGET = os.environ["MAGPIE_RO_TARGET"]
KEY = os.environ["FAKE_MAGPIE_KEY"]
KEY2 = os.environ["FAKE_MAGPIE_KEY2"]
PAGES = "/tmp/e2e/pages"
LOCK_REASON = "另一个入口持有运行锁，当前不能同步工具配置。"
LOCK_NEXT = "请等待另一个入口结束后重启服务。"


def save_page(name, text):
    with open(os.path.join(PAGES, name), "w", encoding="utf-8") as handle:
        handle.write(text)


def get_page(client, path):
    code, html = client.request("GET", path)
    assert code == 200, (path, code)
    return html


def sync_tile(html):
    import re
    match = re.search(r'<article class="tile" data-sync-tile[^>]*>.*?</article>', html, re.S)
    assert match, "sync tile missing"
    return match.group(0)


def tile_attr(tile, name):
    import re
    match = re.search(r'\b%s="([^"]*)"' % re.escape(name), tile)
    return match.group(1) if match else ""


client = api_lib.login_client()

code, payload, text = client.api("GET", "/api/sync")
assert code == 200, (code, payload, text)
assert payload["entry"]["kind"] == "page_readonly", payload["entry"]
assert payload["entry"]["blocked"] is True and payload["entry"]["go_sync"] is False, payload["entry"]
assert payload["entry"]["failure"]["class"] == "运行锁占用", payload["entry"]
assert payload["entry"]["failure"]["reason"] == LOCK_REASON, payload["entry"]
assert payload["entry"]["failure"]["next_step"] == LOCK_NEXT, payload["entry"]
assert payload["pending_sync"] is True and payload["pending_sync_text"] == "待同步", payload
assert payload.get("confirmed_scope") and payload["confirmed_scope"]["targets"] == ["codex"], payload["confirmed_scope"]
assert payload.get("last_sync") and payload["last_sync"]["written_count"] == 1, payload["last_sync"]

sync_locked = get_page(client, "/harness/sync")
save_page("sync-locked.html", sync_locked)
for needle in [
    'data-entry-kind="page_readonly"',
    'data-sync-entry="page_readonly"',
    'data-pending-sync="true"',
    "<strong>另一个入口持有运行锁</strong><span>当前页面只读，不会写入工具配置。请等待另一个入口结束后重启服务。</span>",
    "data-sync-pending",
    "<strong>待同步</strong>",
    "上次同步",
    "1 款已写入",
]:
    assert needle in sync_locked, needle
for unwanted in ["sync-stepper", "sync-confirm-dialog", "sync-step-scope", "去同步"]:
    assert unwanted not in sync_locked, unwanted
assert KEY not in sync_locked and KEY2 not in sync_locked

code, preview_err, text = client.api("POST", "/api/sync/preview", {
    "targets": ["codex"], "contents": ["mcp"],
})
assert code == 409, (code, preview_err, text)
assert preview_err.get("error") == LOCK_REASON, preview_err
failure = preview_err.get("failure") or {}
assert failure.get("class") == "运行锁占用", failure
assert failure.get("reason") == LOCK_REASON and failure.get("next_step") == LOCK_NEXT, failure

overview_locked = get_page(client, "/")
save_page("overview-locked.html", overview_locked)
assert 'id="overview-go-sync"' not in overview_locked
tile = sync_tile(overview_locked)
assert tile_attr(tile, "data-sync-pending") == "true" and "待同步" in tile, tile
magpie_locked = get_page(client, "/magpie")
save_page("magpie-locked.html", magpie_locked)
assert 'id="magpie-go-sync"' not in magpie_locked
assert "另一个入口持有运行锁" in magpie_locked
code, overview, _ = client.api("GET", "/api/overview")
assert code == 200, overview
assert overview["sync"]["label"] == "待同步" and overview["sync"].get("pending_sync") is True, overview["sync"]
assert not overview["magpie"].get("go_sync"), overview["magpie"]
code, magpie, _ = client.api("GET", "/api/magpie")
assert code == 200, magpie
assert magpie["status"]["lock_held"] is True and magpie["status"]["blocked"] is True, magpie["status"]
assert not magpie.get("go_sync"), magpie
print("PASS: sync runtime.lock page_readonly state and 409 failure class")
PY
then
    fail "phase sync-lock failed"
fi

if ! docker exec -i -u ubuntu "$NAME" env \
    FAKE_PAT="$FAKE_PAT" \
    FAKE_PAT2="$FAKE_PAT2" \
    FAKE_MAGPIE_KEY="$FAKE_MAGPIE_KEY" \
    FAKE_MAGPIE_KEY2="$FAKE_MAGPIE_KEY2" \
    python3 - <<'PY'
import os

PAGES = "/tmp/e2e/pages"
secrets = [
    os.environ["FAKE_PAT"],
    os.environ["FAKE_PAT2"],
    os.environ["FAKE_MAGPIE_KEY"],
    os.environ["FAKE_MAGPIE_KEY2"],
]
paths = []
for name in sorted(os.listdir(PAGES)):
    paths.append(os.path.join(PAGES, name))
for path in [
    "/tmp/e2e/serve.log",
    "/tmp/e2e/magpie-gateway.log",
    "/tmp/e2e/magpie-gateway.out",
    "/tmp/e2e/magpie-gateway.err",
    "/tmp/e2e/init.log",
    "/tmp/e2e/cli.log",
    "/tmp/e2e/data/state.json",
    "/tmp/e2e/home/.multica/web-runtime/takeover.json",
]:
    if os.path.exists(path):
        paths.append(path)
for path in paths:
    content = open(path, encoding="utf-8", errors="replace").read()
    for secret in secrets:
        assert secret not in content, f"synthetic secret leaked in {path}"
    assert "SYNTHETIC_GATEWAY_RAW" not in content, f"raw gateway body leaked in {path}"

state_path = "/tmp/e2e/data/state.json"
state_text = open(state_path, encoding="utf-8").read()
for marker in ["key_hash", "keyHash"]:
    assert marker not in state_text, f"state.json contains {marker}"

home = "/tmp/e2e/home"
for rel in [
    ".dsh/cordis.patch.yml",
    ".dsh/profiles/multica/cordis.patch.yml",
    ".codex/config.toml",
    ".codex/models.json",
]:
    text = open(os.path.join(home, rel), encoding="utf-8").read()
    assert os.environ["FAKE_MAGPIE_KEY"] not in text, f"key leaked in {rel}"
    assert os.environ["FAKE_MAGPIE_KEY2"] not in text, f"key2 leaked in {rel}"

for rel in [".claude/settings.json", ".claude.json"]:
    path = os.path.join(home, rel)
    text = open(path, encoding="utf-8").read()
    assert os.environ["FAKE_MAGPIE_KEY"] in text, f"Claude plaintext key missing in {rel}"
    assert os.environ["FAKE_MAGPIE_KEY2"] not in text, f"key2 leaked in {rel}"
    mode = os.stat(path).st_mode & 0o777
    assert mode == 0o600, f"{rel} mode={oct(mode)}"
print("PASS: pages, logs, state.json and tool files contain only expected secret placements")
PY
then
    fail "final secret placement assertions failed"
fi

mkdir -p "$TMP/pages" || fail "create host page directory"
page_list="$(docker exec -u ubuntu "$NAME" sh -c 'ls -1 /tmp/e2e/pages' | tr -d '\r')" || fail "list captured pages"
[ -n "$page_list" ] || fail "no captured pages found"
for required in sync-no-key.html sync-before-query.html sync-ready.html sync-after-apply.html sync-result.html sync-after-mcp.html sync-readonly.html sync-locked.html; do
    if ! printf '%s\n' "$page_list" | grep -Fxq "$required"; then
        fail "required captured page missing: $required"
    fi
done
for page in $page_list; do
    case "$page" in
        *.html) ;;
        *) fail "unexpected captured page file: $page" ;;
    esac
    docker exec -u ubuntu "$NAME" cat "/tmp/e2e/pages/$page" > "$TMP/pages/$page" \
        || fail "copy captured page $page"
    assert_no_external_resource_requests "captured page $page has no external resource requests" "$TMP/pages/$page"
done

stop_web 0
docker exec -u ubuntu "$NAME" sh -c '
p="$(cat /tmp/e2e/lock_holder.pid 2>/dev/null || true)"
if [ -n "$p" ]; then kill -TERM "$p" 2>/dev/null || true; fi
' >/dev/null 2>&1 || true

pass "all sync Web e2e scenarios passed"
