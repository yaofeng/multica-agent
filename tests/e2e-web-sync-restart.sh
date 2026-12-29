#!/usr/bin/env bash
#
# End-to-end restart recovery and Claude MCP loss scenarios in an isolated
# Compose project using the image under test.
#
# Covered scenarios:
#   - takeover page confirmation writes DSH, Codex and Claude and persists a
#     non-secret ModelsSnapshot in state.json; after corrupting Codex managed
#     entries and restarting the service container, startup reconcile repairs
#     DSH/Codex offline, leaves Claude files byte/mtime unchanged, writes no
#     gateway traffic and shows the success summary on the sync source card
#   - force-recreating the isolated Web container keeps the bind-mounted
#     ./data and home directories but resets the writable ~/.claude.json
#     layer; the persisted marker detects the missing MCP configuration and
#     shows the yellow hint and 去预览 without any auto-write, then an explicit
#     preview + Claude consent + confirm restores the file and clears the hint
#   - changing the effective Magpie credential binding makes startup reconcile
#     skip with the exact re-preview reason/action, write nothing, and show
#     the reason and 去预览 on the source card
#
# The script is isolated: it uses its own Compose project, temporary project
# directory and temporary home under TMPDIR, never mounts or modifies the
# host's real ~/.claude, ~/.codex, ~/.dsh, ~/workspace or Docker state, and
# never touches the product docker-compose.yml. The admin password is read
# only inside a throwaway runtime process from a read-only bind mount; it is
# never stored in host variables, argv, logs or artifacts. Synthetic Magpie
# keys are used only in temporary fixtures and checked for absence from pages,
# state, non-Claude tool files and logs.
#
# Usage:
#   tests/e2e-web-sync-restart.sh
#   IMAGE=multica-runtime:<tag> tests/e2e-web-sync-restart.sh
#   tests/e2e-web-sync-restart.sh --self-test
#
# Environment:
#   IMAGE         already-built image tag (default multica-runtime:ppy56-candidate;
#                 this script never builds)
#   WEB_BIND_ADDR published host address (default 127.0.0.1)
#   WEB_PORT      host and container admin port (default: free ephemeral port)
#   E2E_KEEP_TMP  set to 1 to retain the temporary directory
#
# Requires Docker (daemon and compose plugin), Python 3 inside the image,
# openssl on the host and a free loopback port. --self-test runs only
# hermetic helper and cleanup negative controls without Docker or an image.
#
set -uo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
IMAGE="${IMAGE:-multica-runtime:ppy56-candidate}"
WEB_BIND_ADDR="${WEB_BIND_ADDR:-127.0.0.1}"
WEB_PORT="${WEB_PORT:-}"
KEEP_TMP="${E2E_KEEP_TMP:-0}"
COMPOSE_FILE="$ROOT/docker-compose.yml"
WEB_COMPOSE_FILE="$ROOT/docker-compose.web.yml"
FAKE_MAGPIE_GATEWAY="$ROOT/tests/fake-magpie-gateway"
FIXTURES_DIR="$ROOT/tests/fixtures"
FAKE_MAGPIE_KEY="sk-e2e-restart-magpie-synthetic-key-0123456789"
FAKE_MAGPIE_KEY2="sk-e2e-restart-magpie-synthetic-key2-9876543210"
DEFAULT_MODEL="group/glm-5.3-flash"
MAGPIE_PORT=19444
REAL_HOME="${HOME:-}"
REAL_DOCKER_CONFIG="${DOCKER_CONFIG:-}"
TMP=""
PROJECT="multica-e2e-web-sync-restart-$$"
PROJECT_DIR=""
HOME_DIR=""
WORKSPACE_DIR=""
WEB_DIR=""
WEB_HOST_DIR=""
SECRETS_WEB_DIR=""
TLS_DIR=""
GATEWAY_DIR=""
MAGPIE_TLS_DIR=""
PAGES_DIR=""
OVERRIDE_FILE=""
GATEWAY_CONTAINER=""
GATEWAY_IP=""
MAGPIE_TARGET=""
GATEWAY_READY=0
CLEANUP_DOCKER=0
SELF_TEST=0
SELF_TEST_BIN=""
SELFTEST_PASS=0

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

# Pure helper: reject external script/stylesheet/image/frame references in a
# captured page, including values containing embedded newlines or tabs.
assert_no_external_resource_requests() {
    local desc="$1" file="$2" found=""
    if [ ! -f "$file" ] || [ ! -r "$file" ]; then
        printf 'FAIL: %s: missing page file: %s\n' "$desc" "$file" >&2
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
        printf 'FAIL: %s: external resource requests: %s\n' "$desc" "${found:-unknown}" >&2
        return 1
    fi
}

# Pure helper: assert a synthetic token is absent from every listed file
# without echoing the token or file contents in diagnostics.
assert_files_omit_secret() {
    local desc="$1" secret="$2" file=""
    shift 2
    if [ -z "$secret" ]; then
        printf 'FAIL: %s: empty secret control\n' "$desc" >&2
        return 1
    fi
    for file in "$@"; do
        if [ ! -f "$file" ] || [ ! -r "$file" ]; then
            printf 'FAIL: %s: missing file: %s\n' "$desc" "$file" >&2
            return 1
        fi
        if grep -Fq -- "$secret" "$file"; then
            printf 'FAIL: %s: synthetic secret leaked in %s\n' "$desc" "$(basename "$file")" >&2
            return 1
        fi
    done
    pass "$desc"
}

remove_tmp_tree() {
    local target="${1:-$TMP}"
    if [ -z "$target" ] || [ ! -e "$target" ]; then
        return 0
    fi
    chmod -R u+rwX "$target" 2>/dev/null || true
    rm -rf -- "$target" 2>/dev/null || true
    if [ -e "$target" ] || [ -L "$target" ]; then
        if [ -n "${IMAGE:-}" ] && command -v docker >/dev/null 2>&1; then
            docker run --rm --user 0:0 --entrypoint /bin/sh \
                -v "$target:/cleanup-target" "$IMAGE" \
                -c 'rm -rf /cleanup-target/* /cleanup-target/.[!.]* /cleanup-target/..?*' \
                >/dev/null 2>&1 || true
        fi
        rmdir "$target" 2>/dev/null || true
    fi
    if [ -e "$target" ] || [ -L "$target" ]; then
        printf 'FAIL: temporary cleanup left residual path: %s\n' "$target" >&2
        return 1
    fi
    return 0
}

handle_tmp_cleanup() {
    local target="${1:-$TMP}" keep="${2:-${KEEP_TMP:-0}}"
    if [ "$keep" = "1" ]; then
        if [ -e "$target" ] || [ -L "$target" ]; then
            printf 'kept temporary directory: %s\n' "$target"
            return 0
        fi
        printf 'FAIL: temporary directory missing before keep: %s\n' "$target" >&2
        return 1
    fi
    remove_tmp_tree "$target"
}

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
        --env-file "$TMP/empty.env" \
        -p "$PROJECT" \
        -f "$COMPOSE_FILE" \
        -f "$WEB_COMPOSE_FILE" \
        -f "$OVERRIDE_FILE" \
        "$@"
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

cleanup() {
    local status=$? cleanup_status=0 containers="" ps_rc=0
    trap - EXIT INT TERM
    if [ "${CLEANUP_DOCKER:-0}" = "1" ]; then
        if [ -n "${OVERRIDE_FILE:-}" ] && [ -f "$OVERRIDE_FILE" ] && [ -d "${PROJECT_DIR:-}" ]; then
            if ! compose_cmd down --timeout 10 --remove-orphans >/dev/null 2>&1; then
                printf 'FAIL: cleanup helper failed: docker compose down for project %s\n' "$PROJECT" >&2
                cleanup_status=1
            fi
        fi
        if [ -n "${GATEWAY_CONTAINER:-}" ]; then
            cleanup_container "$GATEWAY_CONTAINER" || cleanup_status=1
        fi
        if [ -n "${PROJECT:-}" ]; then
            containers="$(docker ps -aq --filter "label=com.docker.compose.project=$PROJECT" 2>/dev/null)" || ps_rc=$?
            if [ "$ps_rc" -ne 0 ]; then
                printf 'FAIL: cleanup helper failed: docker ps for project %s could not confirm containers were cleaned up\n' "$PROJECT" >&2
                cleanup_status=1
            elif [ -n "$containers" ]; then
                # shellcheck disable=SC2086
                if ! docker rm -f $containers >/dev/null 2>&1; then
                    printf 'FAIL: cleanup helper failed: docker rm -f containers for project %s\n' "$PROJECT" >&2
                    cleanup_status=1
                fi
            fi
        fi
    fi
    if ! handle_tmp_cleanup; then
        cleanup_status=1
    fi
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
case "${1:-}" in
    compose)
        exit "${DOCKER_STUB_COMPOSE_RC:-0}"
        ;;
    ps)
        if [ "${DOCKER_STUB_PS_RC:-0}" != "0" ]; then
            exit "${DOCKER_STUB_PS_RC}"
        fi
        printf '%s' "${DOCKER_STUB_PS_OUT:-}"
        exit 0
        ;;
    rm)
        exit "${DOCKER_STUB_RM_RC:-0}"
        ;;
    run)
        exit 0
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

run_self_test() {
    pass "[self-test] temporary root created and isolated Docker stub prepared"
    prepare_self_test_docker_stub

    local external_bad="$TMP/self-test-external-bad.html"
    local external_good="$TMP/self-test-external-good.html"
    printf '<script src="ht&#10;tps://example.invalid/app.js"></script>\n' >"$external_bad"
    printf '<script src="/static/app.js"></script>\n' >"$external_good"
    local bad_out="" good_out="" bad_rc=0 good_rc=0
    bad_out="$(assert_no_external_resource_requests "external resource negative control" "$external_bad" 2>&1)" || bad_rc=$?
    good_out="$(assert_no_external_resource_requests "external resource positive control" "$external_good" 2>&1)" || good_rc=$?
    if [ "$bad_rc" -ne 0 ] && [ "$good_rc" -eq 0 ] \
        && case "$bad_out" in *"FAIL: external resource negative control"*) true ;; *) false ;; esac \
        && case "$good_out" in *"PASS: external resource positive control"*) true ;; *) false ;; esac; then
        pass "[self-test] external resource assertion rejects embedded newlines and allows local assets"
    else
        fail "external resource assertion self-test failed: bad_rc=$bad_rc good_rc=$good_rc"
    fi
    rm -f "$external_bad" "$external_good" 2>/dev/null || true

    local leak_file="$TMP/self-test-leak.txt"
    local clean_file="$TMP/self-test-clean.txt"
    printf 'prefix synthetic-token-xyz suffix\n' >"$leak_file"
    printf 'nothing secret here\n' >"$clean_file"
    local leak_out="" leak_rc=0 clean_out="" clean_rc=0
    leak_out="$(assert_files_omit_secret "secret negative control" "synthetic-token-xyz" "$leak_file" 2>&1)" || leak_rc=$?
    clean_out="$(assert_files_omit_secret "secret positive control" "synthetic-token-xyz" "$clean_file" 2>&1)" || clean_rc=$?
    if [ "$leak_rc" -ne 0 ] && [ "$clean_rc" -eq 0 ] \
        && case "$leak_out" in *"FAIL: secret negative control: synthetic secret leaked"*) true ;; *) false ;; esac \
        && case "$leak_out" in *"synthetic-token-xyz"*) false ;; *) true ;; esac \
        && case "$clean_out" in *"PASS: secret positive control"*) true ;; *) false ;; esac; then
        pass "[self-test] secret assertion detects leaks without echoing the token"
    else
        fail "secret assertion self-test failed: leak_rc=$leak_rc clean_rc=$clean_rc"
    fi
    rm -f "$leak_file" "$clean_file" 2>/dev/null || true

    local sim_log="$TMP/self-test-docker.log"
    local ok_dir="$TMP/self-test-cleanup-ok"
    mkdir -p "$ok_dir/project" || fail "self-test could not create cleanup fixture"
    printf 'services: {}\n' >"$ok_dir/override.yml"
    : >"$sim_log"
    local rc=0 out=""
    out="$(
        export PATH="$SELF_TEST_BIN:$PATH" DOCKER_STUB_LOG="$sim_log" CLEANUP_DOCKER=1
        export TMP="$ok_dir" KEEP_TMP=0 PROJECT="self-test-project"
        export PROJECT_DIR="$ok_dir/project" OVERRIDE_FILE="$ok_dir/override.yml"
        export GATEWAY_CONTAINER="self-test-gateway"
        export HOME_DIR="$ok_dir/home" WORKSPACE_DIR="$ok_dir/workspace" WEB_PORT="1"
        export IMAGE="self-test-image" REAL_HOME="" REAL_DOCKER_CONFIG=""
        cleanup 2>&1
    )" || rc=$?
    if [ "$rc" -ne 0 ] || [ -e "$ok_dir" ]; then
        fail "self-test cleanup success path failed: rc=$rc output=$out"
    fi
    if grep -Fq 'compose --project-directory' "$sim_log" \
        && grep -Fq 'down --timeout 10 --remove-orphans' "$sim_log" \
        && grep -Fq 'rm -f self-test-gateway' "$sim_log" \
        && grep -Fq 'ps -aq --filter name=^/self-test-gateway$' "$sim_log" \
        && grep -Fq 'ps -aq --filter label=com.docker.compose.project=self-test-project' "$sim_log"; then
        pass "[self-test] cleanup records compose down, gateway removal, and project cleanup verification"
    else
        fail "self-test cleanup did not record expected Docker calls"
    fi

    local ps_dir="$TMP/self-test-cleanup-ps"
    mkdir -p "$ps_dir/project" || fail "self-test could not create ps failure fixture"
    printf 'services: {}\n' >"$ps_dir/override.yml"
    rc=0 out=""
    out="$(
        export PATH="$SELF_TEST_BIN:$PATH" DOCKER_STUB_LOG="$sim_log" DOCKER_STUB_PS_RC=1 CLEANUP_DOCKER=1
        export TMP="$ps_dir" KEEP_TMP=1 PROJECT="self-test-ps"
        export PROJECT_DIR="$ps_dir/project" OVERRIDE_FILE="$ps_dir/override.yml"
        export GATEWAY_CONTAINER="self-test-gateway"
        export HOME_DIR="$ps_dir/home" WORKSPACE_DIR="$ps_dir/workspace" WEB_PORT="1"
        export IMAGE="self-test-image" REAL_HOME="" REAL_DOCKER_CONFIG=""
        cleanup 2>&1
    )" || rc=$?
    if [ "$rc" -eq 0 ]; then
        fail "self-test cleanup returned success when docker ps could not confirm cleanup"
    fi
    case "$out" in
        *"could not confirm container cleanup"*|*"could not confirm containers were cleaned up"*)
            pass "[self-test] cleanup fails and reports when docker ps cannot confirm cleanup"
            ;;
        *)
            fail "self-test cleanup ps failure diagnostic missing"
            ;;
    esac
    rm -rf "$ps_dir" 2>/dev/null || true

    local residual_dir="$TMP/self-test-cleanup-residual"
    mkdir -p "$residual_dir/project" || fail "self-test could not create residual fixture"
    printf 'services: {}\n' >"$residual_dir/override.yml"
    rc=0 out=""
    out="$(
        export PATH="$SELF_TEST_BIN:$PATH" DOCKER_STUB_LOG="$sim_log" DOCKER_STUB_PS_OUT=leftover-id CLEANUP_DOCKER=1
        export TMP="$residual_dir" KEEP_TMP=1 PROJECT="self-test-residual"
        export PROJECT_DIR="$residual_dir/project" OVERRIDE_FILE="$residual_dir/override.yml"
        export GATEWAY_CONTAINER="self-test-gateway"
        export HOME_DIR="$residual_dir/home" WORKSPACE_DIR="$residual_dir/workspace" WEB_PORT="1"
        export IMAGE="self-test-image" REAL_HOME="" REAL_DOCKER_CONFIG=""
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
            fail "self-test residual container diagnostic missing"
            ;;
    esac
    rm -rf "$residual_dir" 2>/dev/null || true

    local compose_dir="$TMP/self-test-cleanup-compose"
    mkdir -p "$compose_dir/project" || fail "self-test could not create compose failure fixture"
    printf 'services: {}\n' >"$compose_dir/override.yml"
    rc=0 out=""
    out="$(
        export PATH="$SELF_TEST_BIN:$PATH" DOCKER_STUB_LOG="$sim_log" DOCKER_STUB_COMPOSE_RC=9 CLEANUP_DOCKER=1
        export TMP="$compose_dir" KEEP_TMP=1 PROJECT="self-test-compose"
        export PROJECT_DIR="$compose_dir/project" OVERRIDE_FILE="$compose_dir/override.yml"
        export GATEWAY_CONTAINER=""
        export HOME_DIR="$compose_dir/home" WORKSPACE_DIR="$compose_dir/workspace" WEB_PORT="1"
        export IMAGE="self-test-image" REAL_HOME="" REAL_DOCKER_CONFIG=""
        cleanup 2>&1
    )" || rc=$?
    if [ "$rc" -eq 0 ]; then
        fail "self-test cleanup returned success when compose down failed"
    fi
    case "$out" in
        *"docker compose down for project self-test-compose"*)
            pass "[self-test] cleanup reports a compose down failure and still attempts verification"
            ;;
        *)
            fail "self-test compose down failure diagnostic missing"
            ;;
    esac
    rm -rf "$compose_dir" 2>/dev/null || true

    local missing_tmpdir="$TMP/nonexistent-tmpdir"
    local tmpdir_log="$TMP/tmpdir-failure.log"
    rc=0
    TMPDIR="$missing_tmpdir" "$ROOT/tests/e2e-web-sync-restart.sh" --self-test >"$tmpdir_log" 2>&1 || rc=$?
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
if ! TMP="$(mktemp -d "${TMPDIR:-/tmp}/multica-e2e-web-sync-restart.XXXXXX")"; then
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
if ! docker compose version >/dev/null 2>&1; then
    fail "Docker Compose plugin is not available"
fi
if ! docker image inspect "$IMAGE" >/dev/null 2>&1; then
    fail "image $IMAGE not found; build it first or pass IMAGE=<tag> (this test never builds)"
fi
command -v openssl >/dev/null 2>&1 || fail "openssl is required by this test"
[ -x "$FAKE_MAGPIE_GATEWAY" ] || fail "tests/fake-magpie-gateway must be executable"
if docker run --rm --log-driver none --entrypoint /bin/sh "$IMAGE" -c 'test -e /tmp/fake-multica || test -e /usr/local/bin/fake-multica' 2>/dev/null; then
    fail "tests/fake-multica must not be present in the image"
fi

PROJECT_DIR="$TMP/project"
HOME_DIR="$TMP/home"
WORKSPACE_DIR="$TMP/workspace"
WEB_DIR="$PROJECT_DIR/data/web"
WEB_HOST_DIR="$PROJECT_DIR/data/web-host"
SECRETS_WEB_DIR="$PROJECT_DIR/secrets/web"
TLS_DIR="$PROJECT_DIR/secrets/web-tls"
GATEWAY_DIR="$TMP/gateway"
MAGPIE_TLS_DIR="$TMP/magpie-tls"
PAGES_DIR="$TMP/pages"
OVERRIDE_FILE="$TMP/compose.override.yml"
GATEWAY_CONTAINER="${PROJECT}-gateway"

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

if docker ps -aq --filter "name=^/${GATEWAY_CONTAINER}\$" 2>/dev/null | grep -q .; then
    fail "container name already exists: $GATEWAY_CONTAINER"
fi
if docker ps -aq --filter "label=com.docker.compose.project=$PROJECT" 2>/dev/null | grep -q .; then
    fail "compose project already exists: $PROJECT"
fi

write_api_lib() {
    cat >"$TMP/api_lib.py" <<'PY'
import hashlib
import json
import os
import re
import ssl
import stat
import time
import urllib.error
import urllib.parse
import urllib.request

BASE = "https://127.0.0.1:8443"
CTX = ssl._create_unverified_context()
PASSWORD_PATH = "/run/e2e-password/admin-password.txt"
PAGES = "/tmp/e2e-pages"
STATE_PATH = "/var/lib/multica-web/state.json"
GATEWAY_LOG = "/run/e2e-gateway/magpie-gateway.log"
HOME = "/home/ubuntu"
SECRETS = [os.environ[k] for k in ("FAKE_MAGPIE_KEY", "FAKE_MAGPIE_KEY2") if os.environ.get(k)]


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
            with self.opener.open(req, timeout=20) as resp:
                code, raw = resp.status, resp.read().decode()
        except urllib.error.HTTPError as exc:
            code, raw = exc.code, exc.read().decode()
        for secret in SECRETS:
            assert secret not in raw, f"synthetic secret leaked in response to {method} {path}"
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
    raw = open(PASSWORD_PATH, "rb").read().strip()
    assert raw, "admin password is empty"
    password = raw.decode("utf-8")
    match = re.search(r'name="csrf_token" value="([^"]+)"', page)
    assert match, "login csrf missing"
    code, body = client.request("POST", "/login", form={"csrf_token": match.group(1), "password": password})
    assert password not in body, "password echoed by login response"
    assert code in (200, 302, 303), code
    code, page = client.request("GET", "/")
    assert code == 200 and 'class="shell"' in page and 'id="overview-multica-card"' in page, "admin page missing after login"
    match = re.search(r'name="csrf-token" content="([^"]+)"', page)
    assert match, "session csrf missing"
    client.csrf = match.group(1)
    return client


def read_json(path):
    with open(path, encoding="utf-8") as handle:
        return json.load(handle)


def read_text(path):
    with open(path, encoding="utf-8") as handle:
        return handle.read()


def read_bytes(path):
    with open(path, "rb") as handle:
        return handle.read()


def state_raw():
    return read_bytes(STATE_PATH)


def save_page(name, text):
    path = os.path.join(PAGES, name)
    with open(path, "w", encoding="utf-8") as handle:
        handle.write(text)
    os.chmod(path, 0o644)


def get_page(client, path):
    code, html = client.request("GET", path)
    assert code == 200, (path, code)
    return html


def get_sync(client):
    code, payload, text = client.api("GET", "/api/sync")
    assert code == 200, (code, payload, text)
    return payload


def wait_reconcile(client, previous_at="", timeout=45):
    deadline = time.monotonic() + timeout
    last = None
    while True:
        view = get_sync(client)
        record = view.get("reconcile") or {}
        last = record
        at = record.get("at", "")
        if (
            record.get("status") != "running"
            and not record.get("running")
            and at
            and (not previous_at or at != previous_at)
        ):
            return view
        if time.monotonic() >= deadline:
            raise AssertionError(f"startup reconcile did not finish: {last}")
        time.sleep(0.2)


def wait_sync_op(client, op_id):
    final = None
    for _ in range(300):
        code, op, _ = client.api("GET", "/api/sync/operations/" + urllib.parse.quote(op_id))
        assert code == 200, (code, op)
        if op.get("status") != "running":
            final = op
            break
        time.sleep(0.05)
    assert final is not None, f"sync operation {op_id} did not finish"
    return final


def gateway_lines():
    if not os.path.exists(GATEWAY_LOG):
        return []
    with open(GATEWAY_LOG, encoding="utf-8") as handle:
        lines = [line.strip() for line in handle if line.strip()]
    for line in lines:
        assert re.match(r"^(GET|HEAD|POST|PUT|DELETE|PATCH) /\S*$", line), line
        for secret in SECRETS:
            assert secret not in line and "Bearer" not in line, line
    return lines


def snapshot_paths(paths):
    out = {}
    for rel in paths:
        path = os.path.join(HOME, rel)
        if not os.path.lexists(path):
            out[rel] = None
            continue
        info = os.lstat(path)
        if stat.S_ISDIR(info.st_mode):
            entries = {".": ("dir", stat.S_IMODE(info.st_mode), info.st_mtime_ns)}
            for root, dirs, files in os.walk(path):
                dirs.sort()
                files.sort()
                for name in dirs:
                    p = os.path.join(root, name)
                    st = os.lstat(p)
                    entries[os.path.relpath(p, path)] = ("dir", stat.S_IMODE(st.st_mode), st.st_mtime_ns)
                for name in files:
                    p = os.path.join(root, name)
                    st = os.lstat(p)
                    entries[os.path.relpath(p, path)] = (
                        "file", stat.S_IMODE(st.st_mode), st.st_mtime_ns, st.st_size,
                        hashlib.sha256(read_bytes(p)).hexdigest(),
                    )
            out[rel] = entries
        else:
            out[rel] = (
                "file", stat.S_IMODE(info.st_mode), info.st_mtime_ns, info.st_size,
                hashlib.sha256(read_bytes(path)).hexdigest(),
            )
    return out


def _normalize_json(obj):
    if isinstance(obj, tuple):
        return [_normalize_json(item) for item in obj]
    if isinstance(obj, list):
        return [_normalize_json(item) for item in obj]
    if isinstance(obj, dict):
        return {key: _normalize_json(value) for key, value in obj.items()}
    return obj


def save_json(name, value):
    path = os.path.join(PAGES, name)
    with open(path, "w", encoding="utf-8") as handle:
        json.dump(_normalize_json(value), handle, ensure_ascii=False, sort_keys=True)
        handle.write("\n")
    os.chmod(path, 0o644)


def load_json_page(name):
    return read_json(os.path.join(PAGES, name))


def previous_reconcile_at(client):
    view = get_sync(client)
    return ((view.get("reconcile") or {}).get("at") or "")


def save_previous_reconcile_at(value):
    save_json("previous-reconcile.json", {"at": value})


def _as_jsonable(obj):
    if isinstance(obj, tuple):
        return [_as_jsonable(item) for item in obj]
    if isinstance(obj, list):
        return [_as_jsonable(item) for item in obj]
    if isinstance(obj, dict):
        return {key: _as_jsonable(value) for key, value in obj.items()}
    return obj


def assert_claude_files_unchanged(before, label):
    after = _as_jsonable(snapshot_paths([".claude", ".claude.json"]))
    assert before == after, f"{label}: Claude files changed"


def preview_and_apply(client, targets, contents, default_model="", consent=False):
    body = {"targets": targets, "contents": contents}
    if default_model:
        body["default_model"] = default_model
    code, preview_payload, text = client.api("POST", "/api/sync/preview", body)
    assert code == 200, (code, preview_payload, text)
    token = preview_payload.get("confirm_token", "")
    assert token, preview_payload
    recheck = dict(body)
    recheck["confirm_token"] = token
    code, recheck_payload, text = client.api("POST", "/api/sync/preview", recheck)
    assert code == 200, (code, recheck_payload, text)
    token = recheck_payload.get("confirm_token", "")
    assert token, recheck_payload
    apply_body = {"confirm_token": token}
    if consent:
        apply_body["claude_consent"] = True
    code, applied, text = client.api("POST", "/api/sync/apply", apply_body)
    assert code == 200, (code, applied, text)
    op_id = applied.get("operation_id", "")
    assert op_id, applied
    op = wait_sync_op(client, op_id)
    assert op.get("status") == "done", op
    return preview_payload, recheck_payload, op
PY
    chmod 0644 "$TMP/api_lib.py"
}

write_override() {
    local path="$1"
    cat >"$path" <<YAML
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
      MULTICA_SERVER_URL: "https://multica.ai"
      MULTICA_TOKEN_FILE: "/run/secrets/multica_pat_not_provided"
      MULTICA_CLI_PATH: ""
      MULTICA_WEB_ALLOWED_TARGETS: "${MAGPIE_TARGET}"
      MULTICA_WEB_MAGPIE_CA_FILE: "/run/e2e-magpie-certs/ca.crt"
      SSL_CERT_FILE: "/run/e2e-magpie-certs/ca.crt"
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
      - type: bind
        source: "${WEB_HOST_DIR}"
        target: "/run/e2e-password"
        read_only: true
        bind:
          create_host_path: false
      - type: bind
        source: "${MAGPIE_TLS_DIR}"
        target: "/run/e2e-magpie-certs"
        read_only: true
        bind:
          create_host_path: false
      - type: bind
        source: "${GATEWAY_DIR}"
        target: "/run/e2e-gateway"
        read_only: true
        bind:
          create_host_path: false
      - type: bind
        source: "${PAGES_DIR}"
        target: "/tmp/e2e-pages"
        bind:
          create_host_path: false
      - type: bind
        source: "${TMP}/api_lib.py"
        target: "/tmp/api_lib.py"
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
    chmod 0600 "$path"
}

prepare_fixture_ownership() {
    docker run --rm --log-driver none --user 0:0 --entrypoint /bin/sh \
        -v "$TMP:/fixture" "$IMAGE" -c '
set -e
chown 1000:1000 \
  /fixture/project/data/multica \
  /fixture/project/data/web \
  /fixture/project/data/web-host \
  /fixture/project/secrets/web \
  /fixture/project/secrets/web-tls \
  /fixture/home \
  /fixture/home/.claude \
  /fixture/home/.codex \
  /fixture/home/.dsh \
  /fixture/workspace \
  /fixture/gateway \
  /fixture/pages
chmod 755 /fixture/pages
chmod 700 \
  /fixture/project/data/multica \
  /fixture/project/data/web \
  /fixture/project/data/web-host \
  /fixture/project/secrets/web \
  /fixture/project/secrets/web-tls \
  /fixture/home \
  /fixture/home/.claude \
  /fixture/home/.codex \
  /fixture/home/.dsh \
  /fixture/workspace \
  /fixture/gateway
' >/dev/null 2>&1
}

wait_runtime_ready() {
    local i=0
    for i in $(seq 1 120); do
        if compose_cmd exec -T runtime python3 -c '
import ssl, urllib.request
ctx = ssl._create_unverified_context()
req = urllib.request.Request("https://127.0.0.1:8443/", headers={"Host": "127.0.0.1:8443"})
with urllib.request.urlopen(req, context=ctx, timeout=2) as resp:
    assert resp.status == 200
' >/dev/null 2>&1; then
            return 0
        fi
        sleep 0.5
    done
    return 1
}

restart_runtime() {
    local label="$1"
    compose_cmd restart runtime >"$TMP/restart-$label.log" 2>&1 \
        || fail "docker compose restart runtime ($label)"
    wait_runtime_ready || fail "admin endpoint not ready after restart ($label)"
}

recreate_runtime() {
    local label="$1"
    compose_cmd up -d --no-build --force-recreate runtime >"$TMP/recreate-$label.log" 2>&1 \
        || fail "docker compose force-recreate runtime ($label)"
    wait_runtime_ready || fail "admin endpoint not ready after force-recreate ($label)"
}

write_api_lib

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
    "$WORKSPACE_DIR" \
    "$GATEWAY_DIR" \
    "$MAGPIE_TLS_DIR" \
    "$PAGES_DIR"
chmod 0755 "$TMP" "$PROJECT_DIR" "$PROJECT_DIR/data" "$PROJECT_DIR/secrets" "$HOME_DIR" "$MAGPIE_TLS_DIR"
: >"$TMP/empty.env"
if ! prepare_fixture_ownership; then
    fail "fixture ownership preparation failed"
fi

# Initial non-Claude tool fixtures live in bind mounts and must survive
# container recreation; ~/.claude.json intentionally lives only in the
# container writable layer.
if ! docker run --rm --log-driver none --user 1000:1000 --entrypoint python3 \
    -v "$HOME_DIR:/home/ubuntu" "$IMAGE" - <<'PY' >"$TMP/initial-fixture.log" 2>&1
import json
import os

home = "/home/ubuntu"
os.makedirs(os.path.join(home, ".claude"), mode=0o700, exist_ok=True)
os.makedirs(os.path.join(home, ".codex"), mode=0o700, exist_ok=True)
os.makedirs(os.path.join(home, ".dsh"), mode=0o700, exist_ok=True)
settings = {"env": {"KEEP_ME": "restart-keep-marker-7f3a"}}
with open(os.path.join(home, ".claude", "settings.json"), "w", encoding="utf-8") as handle:
    json.dump(settings, handle, ensure_ascii=False, indent=2)
    handle.write("\n")
os.chmod(os.path.join(home, ".claude", "settings.json"), 0o600)
catalog = {"models": [{"slug": "user/custom-restart", "display_name": "User Custom Restart"}]}
with open(os.path.join(home, ".codex", "models.json"), "w", encoding="utf-8") as handle:
    json.dump(catalog, handle, ensure_ascii=False, indent=2)
    handle.write("\n")
os.chmod(os.path.join(home, ".codex", "models.json"), 0o600)
PY
then
    fail "initial tool fixture creation failed"
fi

CLEANUP_DOCKER=1
docker run -d --name "$GATEWAY_CONTAINER" --network bridge \
    -v "$FIXTURES_DIR:/opt/e2e/fixtures:ro" \
    -v "$FAKE_MAGPIE_GATEWAY:/opt/e2e/fake-magpie-gateway:ro" \
    -v "$GATEWAY_DIR:/tmp/e2e" \
    -v "$MAGPIE_TLS_DIR:/tmp/e2e/magpie-certs" \
    --entrypoint /bin/sleep "$IMAGE" 3600 >/dev/null || fail "start gateway container $GATEWAY_CONTAINER"
GATEWAY_IP="$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$GATEWAY_CONTAINER" 2>/dev/null | tr -d '[:space:]')"
case "$GATEWAY_IP" in
    ''|*[!0-9.]*) fail "gateway container did not get an IPv4 address" ;;
esac
MAGPIE_TARGET="https://${GATEWAY_IP}:${MAGPIE_PORT}"

mkdir -p "$MAGPIE_TLS_DIR"
openssl req -x509 -newkey rsa:2048 -nodes \
    -keyout "$MAGPIE_TLS_DIR/ca.key" -out "$MAGPIE_TLS_DIR/ca.crt" -days 2 \
    -subj "/CN=Multica E2E Sync Restart CA" >/dev/null 2>&1 \
    || fail "could not generate Magpie test CA"
openssl req -newkey rsa:2048 -nodes \
    -keyout "$MAGPIE_TLS_DIR/server.key" -out "$MAGPIE_TLS_DIR/server.csr" \
    -subj "/CN=multica-magpie-e2e" >/dev/null 2>&1 \
    || fail "could not generate Magpie test server key"
printf 'subjectAltName=IP:%s\n' "$GATEWAY_IP" >"$MAGPIE_TLS_DIR/ext.cnf" \
    || fail "could not write Magpie certificate SAN config"
openssl x509 -req -in "$MAGPIE_TLS_DIR/server.csr" -CA "$MAGPIE_TLS_DIR/ca.crt" \
    -CAkey "$MAGPIE_TLS_DIR/ca.key" -CAcreateserial -out "$MAGPIE_TLS_DIR/server.crt" \
    -days 2 -extfile "$MAGPIE_TLS_DIR/ext.cnf" >/dev/null 2>&1 \
    || fail "could not sign Magpie test server certificate"
docker run --rm --log-driver none --user 0:0 --entrypoint /bin/sh \
    -v "$MAGPIE_TLS_DIR:/tls" "$IMAGE" -c '
chown -R 1000:1000 /tls
chmod 700 /tls
chmod 600 /tls/ca.crt /tls/ca.key /tls/server.crt /tls/server.key /tls/server.csr /tls/ext.cnf
' >/dev/null 2>&1 || fail "could not prepare Magpie TLS ownership"
rm -f "$MAGPIE_TLS_DIR/ca.key" "$MAGPIE_TLS_DIR/server.csr" "$MAGPIE_TLS_DIR/ext.cnf" "$MAGPIE_TLS_DIR/ca.srl" 2>/dev/null || true

docker exec -d -u ubuntu "$GATEWAY_CONTAINER" sh -c "exec python3 /opt/e2e/fake-magpie-gateway --listen 0.0.0.0:${MAGPIE_PORT} --fixtures /opt/e2e/fixtures --log /tmp/e2e/magpie-gateway.log --tls-cert /tmp/e2e/magpie-certs/server.crt --tls-key /tmp/e2e/magpie-certs/server.key > /tmp/e2e/magpie-gateway.out 2> /tmp/e2e/magpie-gateway.err" \
    || fail "start fake Magpie gateway"
GATEWAY_READY=0
for _ in $(seq 1 100); do
    if docker exec -u ubuntu "$GATEWAY_CONTAINER" sh -c 'test -s /tmp/e2e/magpie-gateway.out'; then
        GATEWAY_READY=1
        break
    fi
    sleep 0.05
done
if [ "$GATEWAY_READY" != 1 ]; then
    docker exec -u ubuntu "$GATEWAY_CONTAINER" sh -c 'cat /tmp/e2e/magpie-gateway.err 2>/dev/null || true' >&2 || true
    fail "fake Magpie gateway did not start"
fi

write_override "$OVERRIDE_FILE"
if ! compose_cmd --profile web-init run --rm --no-deps web-init >"$TMP/init.log" 2>&1; then
    fail "web-init inside isolated compose project failed"
fi
if ! compose_cmd up -d --no-build runtime >"$TMP/up.log" 2>&1; then
    fail "docker compose up runtime failed"
fi
if ! wait_runtime_ready; then
    fail "admin endpoint did not become ready"
fi

# ---------------------------------------------------------------------------
# Scenario 1: takeover page confirmation, corrupt Codex entries, graceful
# container restart preserving the writable layer, startup reconcile repair.
# ---------------------------------------------------------------------------
if ! compose_cmd exec -T \
    -e MAGPIE_TARGET="$MAGPIE_TARGET" \
    -e DEFAULT_MODEL="$DEFAULT_MODEL" \
    -e FAKE_MAGPIE_KEY="$FAKE_MAGPIE_KEY" \
    -e FAKE_MAGPIE_KEY2="$FAKE_MAGPIE_KEY2" \
    runtime python3 - "phase-1-setup" <<'PY'
import json
import os
import sys

sys.path.insert(0, "/tmp")
import api_lib

TARGET = os.environ["MAGPIE_TARGET"]
KEY = os.environ["FAKE_MAGPIE_KEY"]
KEY2 = os.environ["FAKE_MAGPIE_KEY2"]
DEFAULT_MODEL = os.environ["DEFAULT_MODEL"]
HOME = api_lib.HOME

client = api_lib.login_client()
code, saved, text = client.api("POST", "/api/magpie/connection/save", {"target": TARGET, "api_key": KEY})
assert code == 200, (code, saved, text)
assert saved["status"]["state"] == "takeover", saved["status"]
code, queried, text = client.api("POST", "/api/magpie/key/query", {})
assert code == 200 and queried.get("ok") is True, (code, queried, text)
code, models, text = client.api("POST", "/api/magpie/models/refresh", {})
assert code == 200 and models.get("ok") is True, (code, models, text)
lines_before = api_lib.gateway_lines()
assert len(lines_before) >= 2, lines_before

preview, recheck, op = api_lib.preview_and_apply(
    client, ["dsh", "codex", "claude"], ["models", "mcp"], DEFAULT_MODEL, consent=True
)
preview_obj = preview.get("preview") or {}
assert preview_obj.get("has_changes") is True and preview_obj.get("blocked") is False, preview_obj
result = op.get("result") or {}
assert [item["tool"] for item in result.get("targets", [])] == ["dsh", "codex", "claude"], result
for item in result.get("targets", []):
    assert item.get("result") == "written", item

state = api_lib.read_json(api_lib.STATE_PATH)
state_text = api_lib.state_raw().decode("utf-8")
for marker in [KEY, KEY2, "key_hash", "keyHash"]:
    assert marker not in state_text, f"state.json contains {marker}"
snapshot = state["sync"].get("models_snapshot") or []
snapshot_ids = [item.get("ID", item.get("id")) for item in snapshot]
assert DEFAULT_MODEL in snapshot_ids, snapshot_ids
assert state["sync"].get("claude_mcp_synced") is True, state["sync"]
assert state["sync"].get("claude_mcp_base_url") == TARGET, state["sync"]
expected_models = sorted(snapshot_ids)
api_lib.save_json("models-expected.json", expected_models)

claude_config_path = os.path.join(HOME, ".claude.json")
assert os.path.exists(claude_config_path), ".claude.json not written"
claude_config = api_lib.read_json(claude_config_path)
servers = claude_config.get("mcpServers") or {}
for name, suffix in [
    ("magpie-web-search", "/mcp/magpie/web-search"),
    ("magpie-image-gen", "/mcp/magpie/image"),
    ("magpie-vision", "/mcp/magpie/vision"),
    ("magpie-hub", "/mcp/magpie/hub"),
]:
    entry = servers.get(name) or {}
    assert entry.get("url") == TARGET + suffix, (name, entry)
api_lib.save_json("claude-before.json", api_lib.snapshot_paths([".claude", ".claude.json"]))
api_lib.save_json("gateway-before.json", {"lines": len(api_lib.gateway_lines())})
api_lib.save_previous_reconcile_at(api_lib.previous_reconcile_at(client))

# Corrupt Codex managed configuration and remove snapshot models from the
# managed catalog while preserving the user's custom model.
with open(os.path.join(HOME, ".codex", "config.toml"), "w", encoding="utf-8") as handle:
    handle.write(
        'model = "user/custom-restart"\n\n'
        '[mcp_servers.magpie-web-search]\n'
        'url = "https://stale.invalid/mcp"\n'
        'bearer_token_env_var = "MAGPIE_API_KEY"\n'
    )
os.chmod(os.path.join(HOME, ".codex", "config.toml"), 0o600)
catalog = {"models": [{"slug": "user/custom-restart", "display_name": "User Custom Restart"}]}
with open(os.path.join(HOME, ".codex", "models.json"), "w", encoding="utf-8") as handle:
    json.dump(catalog, handle, ensure_ascii=False, indent=2)
    handle.write("\n")
os.chmod(os.path.join(HOME, ".codex", "models.json"), 0o600)
print("PASS: takeover page confirmation wrote DSH/Codex/Claude and persisted ModelsSnapshot")
PY
then
    fail "phase 1 setup failed"
fi

restart_runtime "scenario1"

if ! compose_cmd exec -T \
    -e MAGPIE_TARGET="$MAGPIE_TARGET" \
    -e DEFAULT_MODEL="$DEFAULT_MODEL" \
    -e FAKE_MAGPIE_KEY="$FAKE_MAGPIE_KEY" \
    -e FAKE_MAGPIE_KEY2="$FAKE_MAGPIE_KEY2" \
    runtime python3 - "phase-1-verify" <<'PY'
import json
import os
import re
import sys

sys.path.insert(0, "/tmp")
import api_lib

TARGET = os.environ["MAGPIE_TARGET"]
KEY = os.environ["FAKE_MAGPIE_KEY"]
KEY2 = os.environ["FAKE_MAGPIE_KEY2"]
DEFAULT_MODEL = os.environ["DEFAULT_MODEL"]
HOME = api_lib.HOME

client = api_lib.login_client()
previous_at = api_lib.load_json_page("previous-reconcile.json")["at"]
view = api_lib.wait_reconcile(client, previous_at)
record = view.get("reconcile") or {}
assert record.get("status") == "ok", record
assert record.get("trigger") == "startup", record
assert record.get("summary") == "DSH 已是最新，Codex 已补齐变更", record
assert record.get("action") in (None, ""), record
assert re.fullmatch(r"\d{2}-\d{2} \d{2}:\d{2}", record.get("at_text", "")), record
assert record.get("at_datetime", "").startswith("20"), record
items = record.get("items") or []
assert [(item["tool"], item["result"]) for item in items] == [("dsh", "unchanged"), ("codex", "written")], items

html = api_lib.get_page(client, "/harness/sync")
api_lib.save_page("sync-after-restart.html", html)
for needle in [
    'id="sync-reconcile"',
    'data-reconcile-status="ok"',
    "重启自动核对",
    "DSH 已是最新，Codex 已补齐变更",
    "<time ",
    'datetime="',
]:
    assert needle in html, needle
assert KEY not in html and KEY2 not in html

dsh_combined = ""
for rel in (".dsh/cordis.patch.yml", ".dsh/profiles/multica/cordis.patch.yml"):
    path = os.path.join(HOME, rel)
    if os.path.exists(path):
        dsh_combined += "\n" + api_lib.read_text(path)
for needle in [
    "magpie-web-search", "magpie-image-gen", "magpie-vision", "magpie-hub",
    TARGET + "/mcp/magpie/web-search", TARGET + "/mcp/magpie/image",
    TARGET + "/mcp/magpie/vision", TARGET + "/mcp/magpie/hub",
    "MAGPIE_API_KEY", "baseURL: " + TARGET, "model: " + DEFAULT_MODEL,
]:
    assert needle in dsh_combined, needle
assert KEY not in dsh_combined and KEY2 not in dsh_combined

codex_config = api_lib.read_text(os.path.join(HOME, ".codex", "config.toml"))
for needle in [
    'model = "' + DEFAULT_MODEL + '"',
    "model_provider = \"magpie\"",
    "[model_providers.magpie]",
    'base_url = "' + TARGET + '/v1"',
    'env_key = "MAGPIE_API_KEY"',
    "magpie-web-search", "magpie-image-gen", "magpie-vision", "magpie-hub",
    'url = "' + TARGET + '/mcp/magpie/web-search"',
    'bearer_token_env_var = "MAGPIE_API_KEY"',
]:
    assert needle in codex_config, needle
assert "stale.invalid" not in codex_config, codex_config
assert KEY not in codex_config and KEY2 not in codex_config

catalog = api_lib.read_json(os.path.join(HOME, ".codex", "models.json"))
slugs = sorted(item["slug"] for item in catalog.get("models", []))
expected = api_lib.load_json_page("models-expected.json")
assert "user/custom-restart" in slugs, slugs
assert slugs == sorted(set(["user/custom-restart"] + expected)), slugs

api_lib.assert_claude_files_unchanged(api_lib.load_json_page("claude-before.json"), "startup reconcile")
api_lib.save_previous_reconcile_at(api_lib.previous_reconcile_at(client))
lines_before = api_lib.load_json_page("gateway-before.json")["lines"]
assert len(api_lib.gateway_lines()) == lines_before, "startup reconcile contacted the gateway"
state = api_lib.read_json(api_lib.STATE_PATH)
assert state["sync"].get("claude_mcp_synced") is True, state["sync"]
assert state["sync"].get("claude_mcp_base_url") == TARGET, state["sync"]
assert state["sync"].get("last_reconcile", {}).get("trigger") == "startup", state["sync"]
state_text = api_lib.state_raw().decode("utf-8")
assert KEY not in state_text and KEY2 not in state_text and "key_hash" not in state_text
print("PASS: startup reconcile repaired Codex offline and left Claude untouched")
PY
then
    fail "phase 1 verify failed"
fi

# ---------------------------------------------------------------------------
# Scenario 2: recreate the isolated runtime container. Bind mounts persist,
# but ~/.claude.json in the writable layer disappears -> loss hint -> explicit
# preview + consent + confirm restores it.
# ---------------------------------------------------------------------------
recreate_runtime "scenario2"

if ! compose_cmd exec -T \
    -e MAGPIE_TARGET="$MAGPIE_TARGET" \
    -e DEFAULT_MODEL="$DEFAULT_MODEL" \
    -e FAKE_MAGPIE_KEY="$FAKE_MAGPIE_KEY" \
    -e FAKE_MAGPIE_KEY2="$FAKE_MAGPIE_KEY2" \
    runtime python3 - "phase-2-claude-mcp" <<'PY'
import os
import re
import sys

sys.path.insert(0, "/tmp")
import api_lib

TARGET = os.environ["MAGPIE_TARGET"]
KEY = os.environ["FAKE_MAGPIE_KEY"]
KEY2 = os.environ["FAKE_MAGPIE_KEY2"]
HOME = api_lib.HOME
LOST = "容器重建后，Claude Code 的容器内 MCP 配置已丢失，需要重新同步。"
NEXT = "勾选 Claude Code 的 MCP 并重新预览确认。"

client = api_lib.login_client()
previous_at = api_lib.load_json_page("previous-reconcile.json")["at"]
view = api_lib.wait_reconcile(client, previous_at)
# Container recreation clears the in-memory key query result; the loss flow
# starts only after the operator explicitly queries the persisted connection.
code, queried, text = client.api("POST", "/api/magpie/key/query", {})
assert code == 200 and queried.get("ok") is True, (code, queried, text)
previous_at = api_lib.load_json_page("previous-reconcile.json")["at"]
view = api_lib.wait_reconcile(client, previous_at)
record = view.get("reconcile") or {}
assert record.get("status") == "unchanged", record
assert record.get("summary") == "已完成，无需变更", record
claude_view = view.get("claude_mcp") or {}
assert claude_view.get("synced") is True and claude_view.get("lost") is True, claude_view
assert claude_view.get("message") == LOST and claude_view.get("next_step") == NEXT, claude_view
assert claude_view.get("action") == "preview", claude_view
source_claude = (view.get("source") or {}).get("claude_mcp") or {}
assert source_claude.get("lost") is True and source_claude.get("message") == LOST, source_claude
assert not os.path.exists(os.path.join(HOME, ".claude.json")), ".claude.json survived force-recreate"
assert os.path.exists(os.path.join(HOME, ".claude", "settings.json")), "settings bind mount missing"

html = api_lib.get_page(client, "/harness/sync")
api_lib.save_page("sync-claude-loss.html", html)
for needle in [
    'data-claude-mcp-lost="true"',
    LOST,
    NEXT,
    'id="sync-claude-warning-top"',
    'id="sync-claude-warning"',
    'id="sync-claude-preview-top"',
    'id="sync-claude-preview"',
    "去预览",
]:
    assert needle in html, needle
assert re.search(r'id="sync-claude-warning-top"[^>]*\bhidden\b', html) is None, "top loss warning hidden"
assert KEY not in html and KEY2 not in html
state = api_lib.read_json(api_lib.STATE_PATH)
assert state["sync"].get("claude_mcp_synced") is True, state["sync"]
assert state["sync"].get("claude_mcp_base_url") == TARGET, state["sync"]

lines_before = api_lib.gateway_lines()
code, preview_payload, text = client.api("POST", "/api/sync/preview", {
    "targets": ["claude"], "contents": ["mcp"],
})
assert code == 200, (code, preview_payload, text)
preview = preview_payload.get("preview") or {}
assert preview.get("has_changes") is True and preview.get("blocked") is False, preview
assert preview_payload.get("confirm_token"), preview_payload
code, applied, text = client.api("POST", "/api/sync/apply", {
    "confirm_token": preview_payload["confirm_token"], "claude_consent": True,
})
assert code == 200, (code, applied, text)
op = api_lib.wait_sync_op(client, applied.get("operation_id", ""))
assert op.get("status") == "done", op
result = op.get("result") or {}
targets = result.get("targets") or []
assert targets and targets[0]["tool"] == "claude" and targets[0]["result"] == "written", targets
assert len(api_lib.gateway_lines()) == len(lines_before), "Claude sync contacted gateway"

config_path = os.path.join(HOME, ".claude.json")
assert os.path.exists(config_path), ".claude.json not restored"
config = api_lib.read_json(config_path)
servers = config.get("mcpServers") or {}
for name, suffix in [
    ("magpie-web-search", "/mcp/magpie/web-search"),
    ("magpie-image-gen", "/mcp/magpie/image"),
    ("magpie-vision", "/mcp/magpie/vision"),
    ("magpie-hub", "/mcp/magpie/hub"),
]:
    entry = servers.get(name) or {}
    assert entry.get("url") == TARGET + suffix, (name, entry)
view = api_lib.get_sync(client)
assert (view.get("claude_mcp") or {}).get("lost") is False, view.get("claude_mcp")
html = api_lib.get_page(client, "/harness/sync")
api_lib.save_page("sync-claude-restored.html", html)
assert 'data-claude-mcp-lost="false"' in html, "loss attr not cleared"
assert LOST not in html, "loss warning still rendered"
assert NEXT not in html, "loss next step still rendered"
state = api_lib.read_json(api_lib.STATE_PATH)
assert state["sync"].get("claude_mcp_synced") is True, state["sync"]
assert state["sync"].get("claude_mcp_base_url") == TARGET, state["sync"]
print("PASS: force-recreate loss hint and explicit Claude MCP resync restore flow")
PY
then
    fail "phase 2 Claude MCP loss flow failed"
fi

# ---------------------------------------------------------------------------
# Scenario 3: binding changed -> startup reconcile skips without writing and
# points to preview.
# ---------------------------------------------------------------------------
if ! compose_cmd exec -T \
    -e MAGPIE_TARGET="$MAGPIE_TARGET" \
    -e DEFAULT_MODEL="$DEFAULT_MODEL" \
    -e FAKE_MAGPIE_KEY="$FAKE_MAGPIE_KEY" \
    -e FAKE_MAGPIE_KEY2="$FAKE_MAGPIE_KEY2" \
    runtime python3 - "phase-3-prepare" <<'PY'
import json
import os
import sys

sys.path.insert(0, "/tmp")
import api_lib

TARGET = os.environ["MAGPIE_TARGET"]
KEY2 = os.environ["FAKE_MAGPIE_KEY2"]
HOME = api_lib.HOME

client = api_lib.login_client()
code, saved, text = client.api("POST", "/api/magpie/connection/save", {"target": TARGET, "api_key": KEY2})
assert code == 200, (code, saved, text)
state = api_lib.read_json(api_lib.STATE_PATH)
saved_version = state["connections"]["magpie"]["saved"]["credential_version"]
sync_version = state["sync"]["connection"]["credential_version"]
assert saved_version == sync_version, (saved_version, sync_version)

# Same-target key rotation keeps the verified binding and updates the sync
# credential version. A real binding change (new target) is what makes startup
# reconcile skip and point to preview.
code, preview_payload, text = client.api("POST", "/api/magpie/connection/preview", {
    "target": "https://binding-changed.invalid",
})
assert code == 200, (code, preview_payload, text)
confirm_token = preview_payload.get("confirm_token", "")
assert confirm_token, preview_payload
code, saved, text = client.api("POST", "/api/magpie/connection/save", {
    "target": "https://binding-changed.invalid", "api_key": KEY2, "confirm_token": confirm_token,
})
assert code == 200, (code, saved, text)
state = api_lib.read_json(api_lib.STATE_PATH)
saved_version = state["connections"]["magpie"]["saved"]["credential_version"]
sync_version = state["sync"]["connection"]["credential_version"]
assert saved_version > sync_version, (saved_version, sync_version)

with open(os.path.join(HOME, ".codex", "config.toml"), "w", encoding="utf-8") as handle:
    handle.write(
        'model = "user/custom-restart"\n\n'
        '[mcp_servers.magpie-web-search]\n'
        'url = "https://binding-changed.invalid/mcp"\n'
        'bearer_token_env_var = "MAGPIE_API_KEY"\n'
    )
os.chmod(os.path.join(HOME, ".codex", "config.toml"), 0o600)
catalog = {"models": [{"slug": "user/custom-restart", "display_name": "User Custom Restart"}]}
with open(os.path.join(HOME, ".codex", "models.json"), "w", encoding="utf-8") as handle:
    json.dump(catalog, handle, ensure_ascii=False, indent=2)
    handle.write("\n")
os.chmod(os.path.join(HOME, ".codex", "models.json"), 0o600)
api_lib.save_json("binding-before.json", api_lib.snapshot_paths([".dsh", ".codex", ".claude", ".claude.json"]))
api_lib.save_json("binding-gateway.json", {"lines": len(api_lib.gateway_lines())})
api_lib.save_previous_reconcile_at(api_lib.previous_reconcile_at(client))
print("PASS: prepared binding change and corrupt Codex files")
PY
then
    fail "phase 3 prepare failed"
fi

restart_runtime "scenario3"

if ! compose_cmd exec -T \
    -e MAGPIE_TARGET="$MAGPIE_TARGET" \
    -e DEFAULT_MODEL="$DEFAULT_MODEL" \
    -e FAKE_MAGPIE_KEY="$FAKE_MAGPIE_KEY" \
    -e FAKE_MAGPIE_KEY2="$FAKE_MAGPIE_KEY2" \
    runtime python3 - "phase-3-verify" <<'PY'
import os
import re
import sys

sys.path.insert(0, "/tmp")
import api_lib

TARGET = os.environ["MAGPIE_TARGET"]
KEY = os.environ["FAKE_MAGPIE_KEY"]
KEY2 = os.environ["FAKE_MAGPIE_KEY2"]
HOME = api_lib.HOME
REASON = "连接已变更，请到配置同步页重新预览确认。"

client = api_lib.login_client()
previous_at = api_lib.load_json_page("previous-reconcile.json")["at"]
view = api_lib.wait_reconcile(client, previous_at)
record = view.get("reconcile") or {}
assert record.get("status") == "skipped", record
assert record.get("trigger") == "startup", record
assert record.get("reason") == REASON, record
assert record.get("summary") == "已跳过：" + REASON, record
assert record.get("action") == "preview", record
html = api_lib.get_page(client, "/harness/sync")
api_lib.save_page("sync-binding-changed.html", html)
for needle in [
    'data-reconcile-status="skipped"',
    'data-reconcile-action="preview"',
    "已跳过：" + REASON,
    'id="sync-reconcile-preview"',
    "去预览",
]:
    assert needle in html, needle
preview_button = re.search(r'<button[^>]*id="sync-reconcile-preview"[^>]*>', html)
assert preview_button and "hidden" not in preview_button.group(0), preview_button.group(0) if preview_button else "missing"
assert KEY not in html and KEY2 not in html
before = api_lib.load_json_page("binding-before.json")
after = api_lib._as_jsonable(api_lib.snapshot_paths([".dsh", ".codex", ".claude", ".claude.json"]))
assert before == after, "binding-changed startup reconcile wrote tool files"
codex_config = api_lib.read_text(os.path.join(HOME, ".codex", "config.toml"))
assert "binding-changed.invalid" in codex_config, codex_config
lines_before = api_lib.load_json_page("binding-gateway.json")["lines"]
assert len(api_lib.gateway_lines()) == lines_before, "binding-changed reconcile contacted gateway"
state = api_lib.read_json(api_lib.STATE_PATH)
last = state["sync"].get("last_reconcile") or {}
assert last.get("status") == "skipped" and last.get("reason") == REASON, last
state_text = api_lib.state_raw().decode("utf-8")
assert KEY not in state_text and KEY2 not in state_text and "key_hash" not in state_text
print("PASS: binding change skipped startup reconcile without writes and showed 去预览")
PY
then
    fail "phase 3 verify failed"
fi

if ! compose_cmd exec -T \
    -e FAKE_MAGPIE_KEY="$FAKE_MAGPIE_KEY" \
    -e FAKE_MAGPIE_KEY2="$FAKE_MAGPIE_KEY2" \
    runtime python3 - "final-placement" <<'PY'
import os
import sys

sys.path.insert(0, "/tmp")
import api_lib

KEY = os.environ["FAKE_MAGPIE_KEY"]
KEY2 = os.environ["FAKE_MAGPIE_KEY2"]
HOME = api_lib.HOME
state_text = api_lib.state_raw().decode("utf-8")
assert KEY not in state_text and KEY2 not in state_text, "state.json leaked synthetic key"
for marker in ("key_hash", "keyHash"):
    assert marker not in state_text, f"state.json contains {marker}"
for rel in [
    ".dsh/cordis.patch.yml",
    ".dsh/profiles/multica/cordis.patch.yml",
    ".codex/config.toml",
    ".codex/models.json",
]:
    path = os.path.join(HOME, rel)
    if os.path.exists(path):
        text = api_lib.read_text(path)
        assert KEY not in text and KEY2 not in text, f"key leaked in {rel}"
claude_config = api_lib.read_json(os.path.join(HOME, ".claude.json"))
assert KEY in api_lib.read_text(os.path.join(HOME, ".claude.json")) or any(
    KEY in str(entry) for entry in (claude_config.get("mcpServers") or {}).values()
), "Claude MCP file missing plaintext key"
assert KEY2 not in api_lib.read_text(os.path.join(HOME, ".claude.json")), "old key leaked into Claude MCP file"
settings = api_lib.read_text(os.path.join(HOME, ".claude", "settings.json"))
assert KEY in settings and KEY2 not in settings, "Claude settings key placement unexpected"
for rel in (".claude.json", ".claude/settings.json"):
    mode = os.stat(os.path.join(HOME, rel)).st_mode & 0o777
    assert mode == 0o600, f"{rel} mode={oct(mode)}"
password = open("/run/e2e-password/admin-password.txt", "rb").read().strip()
assert password, "admin password empty"
for name in os.listdir("/tmp/e2e-pages"):
    if name.endswith(".html"):
        data = open("/tmp/e2e-pages/" + name, "rb").read()
        assert password not in data, f"admin password leaked into captured page {name}"
print("PASS: final tool files, state.json and Claude secret placements are consistent")
PY
then
    fail "final secret placement assertions failed"
fi

compose_cmd logs --no-color --no-log-prefix runtime >"$TMP/runtime.log" 2>&1 \
    || fail "capture runtime container logs"
docker exec -u ubuntu "$GATEWAY_CONTAINER" cat /tmp/e2e/magpie-gateway.log >"$TMP/gateway.log" 2>/dev/null \
    || fail "capture gateway log"
docker exec -u ubuntu "$GATEWAY_CONTAINER" cat /tmp/e2e/magpie-gateway.err >"$TMP/gateway.err" 2>/dev/null || : >"$TMP/gateway.err"

page_count=0
for page in "$PAGES_DIR"/*.html; do
    [ -f "$page" ] || continue
    page_count=$((page_count + 1))
    assert_no_external_resource_requests "captured page $(basename "$page") has no external resources" "$page" || exit 1
done
[ "$page_count" -ge 4 ] || fail "expected at least four captured pages, got $page_count"

assert_files_omit_secret "first synthetic key absent from runtime logs" "$FAKE_MAGPIE_KEY" "$TMP/runtime.log" || exit 1
assert_files_omit_secret "second synthetic key absent from runtime logs" "$FAKE_MAGPIE_KEY2" "$TMP/runtime.log" || exit 1
assert_files_omit_secret "first synthetic key absent from gateway logs" "$FAKE_MAGPIE_KEY" "$TMP/gateway.log" "$TMP/gateway.err" || exit 1
assert_files_omit_secret "second synthetic key absent from gateway logs" "$FAKE_MAGPIE_KEY2" "$TMP/gateway.log" "$TMP/gateway.err" || exit 1
assert_files_omit_secret "first synthetic key absent from captured pages" "$FAKE_MAGPIE_KEY" "$PAGES_DIR"/*.html || exit 1
assert_files_omit_secret "second synthetic key absent from captured pages" "$FAKE_MAGPIE_KEY2" "$PAGES_DIR"/*.html || exit 1
assert_files_omit_secret "first synthetic key absent from web-init log" "$FAKE_MAGPIE_KEY" "$TMP/init.log" || exit 1
assert_files_omit_secret "second synthetic key absent from web-init log" "$FAKE_MAGPIE_KEY2" "$TMP/init.log" || exit 1

pass "all sync restart Web e2e scenarios passed"
