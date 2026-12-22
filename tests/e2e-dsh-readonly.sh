#!/usr/bin/env bash
#
# End-to-end Compose verification of the read-only DSH profile failure path.
#
# The script layers a temporary Compose override on top of the repository's
# docker-compose.yml and starts one-shot containers using an already built
# image (it never builds). All bind mounts come from a fresh temporary tree;
# host ~/.claude, ~/.codex, ~/.dsh and ~/workspace are never mounted. A local
# fake Magpie gateway binds only the docker0 gateway address and records
# method + path for each request.
#
# Scenarios:
#   1. Read-only: profiles/multica is writable, a second MCP-only profile is
#      mounted read-only, and the global patch starts absent. The whole DSH
#      candidate group must remain byte- and mtime-identical, Codex and Claude
#      must still render, and the warning must identify the file, line,
#      indexed key path, reason and remediation without printing credentials.
#   2. Control: the same fixture with the second profile writable. Both
#      profiles and the global patch must be updated, proving the fixture
#      actually needs changes. A second run must make zero changes.
#
# Usage:
#   IMAGE=multica-runtime:latest tests/e2e-dsh-readonly.sh
#
# Environment:
#   IMAGE        already built image tag to use (default: multica-runtime:latest)
#   E2E_TIMEOUT  per-container run timeout in seconds (default: 120)
#   E2E_KEEP_TMP set to 1 to keep the temporary directory for debugging
#
# Requires Docker (daemon and compose plugin), Python 3 and coreutils timeout.
# When Docker is unavailable the script prints SKIP and exits non-zero.
#
set -uo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
IMAGE="${IMAGE:-multica-runtime:latest}"
GATEWAY_BIN="$ROOT/tests/fake-magpie-gateway"
FIXTURES_DIR="$ROOT/tests/fixtures"
FIXTURE_HOME="$ROOT/tests/fixtures/image-check/home"
COMPOSE_FILE="$ROOT/docker-compose.yml"
DEFAULT_MODEL="group/deepseek-v4.1-flash"
FAKE_KEY="sk-e2e-fake-magpie-key-12345"
OLD_READONLY_TOKEN="sk-e2e-old-readonly-token"
OLD_FIXTURE_TOKEN="sk-old-plaintext-token"
OLD_FIXTURE_TOKEN_SHORT="old-token"
RUN_TIMEOUT="${E2E_TIMEOUT:-120}"
REAL_HOME="${HOME:-}"
REAL_DOCKER_CONFIG="${DOCKER_CONFIG:-}"

usage() {
    awk 'NR == 1 { next } /^set / { exit } { sub(/^# ?/, ""); print }' "$0"
}

for arg in "$@"; do
    case "$arg" in
        -h|--help) usage; exit 0 ;;
        *) echo "unknown argument: $arg" >&2; usage >&2; exit 2 ;;
    esac
done

if ! command -v docker >/dev/null 2>&1; then
    echo "SKIP: docker CLI not found; Compose end-to-end test skipped"
    exit 1
fi
if ! docker info >/dev/null 2>&1; then
    echo "SKIP: Docker daemon is not available; Compose end-to-end test skipped"
    exit 1
fi
if ! docker compose version >/dev/null 2>&1; then
    echo "SKIP: Docker Compose plugin is not available; Compose end-to-end test skipped"
    exit 1
fi
if ! command -v python3 >/dev/null 2>&1; then
    echo "FAIL: python3 is required by the fake Magpie gateway" >&2
    exit 1
fi
if ! command -v timeout >/dev/null 2>&1; then
    echo "FAIL: coreutils timeout is required for bounded cleanup and container runs" >&2
    exit 1
fi
if [ ! -x "$GATEWAY_BIN" ]; then
    echo "FAIL: fake Magpie gateway is missing or not executable: $GATEWAY_BIN" >&2
    exit 1
fi
if ! docker image inspect "$IMAGE" >/dev/null 2>&1; then
    echo "FAIL: image $IMAGE not found; build it first or pass IMAGE=<tag> (this test never builds)" >&2
    exit 1
fi

if ! TMP="$(mktemp -d "${TMPDIR:-/tmp}/multica-e2e-dsh-readonly.XXXXXX")"; then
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
: > "$TMP/empty.env"
cat > "$TMP/snapshot.py" <<'PY'
import hashlib
import json
import os
import stat
import sys

out = {}
for spec in sys.argv[1:]:
    label, root = spec.split("=", 1)
    if not os.path.exists(root):
        out[label + ":<missing>"] = ["missing", 0, 0]
        continue
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames.sort()
        filenames.sort()
        for name in filenames:
            path = os.path.join(dirpath, name)
            st = os.lstat(path)
            rel = os.path.relpath(path, root)
            key = label + ":" + rel
            if not stat.S_ISREG(st.st_mode):
                out[key] = ["special:" + oct(st.st_mode), st.st_mtime_ns, st.st_size]
                continue
            digest = hashlib.sha256()
            with open(path, "rb") as handle:
                for chunk in iter(lambda: handle.read(1024 * 1024), b""):
                    digest.update(chunk)
            out[key] = [digest.hexdigest(), st.st_mtime_ns, st.st_size]
print(json.dumps(out, sort_keys=True))
PY

RUN_ID="$(date +%Y%m%d%H%M%S)-$$"
PROJECT_RO="multica-e2e-ro-$RUN_ID"
PROJECT_RW="multica-e2e-rw-$RUN_ID"
CONTAINER_RO="$PROJECT_RO-runtime"
CONTAINER_RW="$PROJECT_RW-runtime"
SCEN_RO="$TMP/readonly"
SCEN_RW="$TMP/control"

GATEWAY_PID=""
GATEWAY_URL=""
GATEWAY_HOST=""
SCOPE="setup"
PASS_COUNT=0
FAIL_COUNT=0

pass() {
    PASS_COUNT=$((PASS_COUNT + 1))
    printf 'PASS: [%s] %s\n' "$SCOPE" "$1"
}

fail() {
    FAIL_COUNT=$((FAIL_COUNT + 1))
    printf 'FAIL: [%s] %s\n' "$SCOPE" "$1"
    if [ "$#" -ge 2 ] && [ -n "$2" ]; then
        printf '      %s\n' "$2"
    fi
}

redact_stream() {
    sed -e 's/sk-e2e-fake-magpie-key-12345/<redacted>/g' \
        -e 's/sk-e2e-old-readonly-token/<redacted>/g' \
        -e 's/sk-old-plaintext-token/<redacted>/g' \
        -e 's/old-token/<redacted>/g'
}

stop_gateway() {
    if [ -n "${GATEWAY_PID:-}" ]; then
        kill "$GATEWAY_PID" 2>/dev/null || true
        local i
        for i in $(seq 1 40); do
            if ! kill -0 "$GATEWAY_PID" 2>/dev/null; then
                break
            fi
            sleep 0.05
        done
        if kill -0 "$GATEWAY_PID" 2>/dev/null; then
            kill -KILL "$GATEWAY_PID" 2>/dev/null || true
        fi
        wait "$GATEWAY_PID" 2>/dev/null || true
        GATEWAY_PID=""
    fi
}

cleanup_project() {
    local scen="$1" project="$2" container="$3"
    if [ -f "$scen/compose.override.yml" ] && [ -d "$scen/project" ]; then
        local -a cleanup_env=(
            env
            HOME="$scen/home"
            WORKSPACE_DIR="$scen/workspace"
            COMPOSE_PROJECT_NAME="$project"
            MULTICA_TOKEN=""
            GH_TOKEN=""
            DEEPSEEK_API_KEY=""
            DEEPSEEK_BASE_URL=""
            MAGPIE_BASE_URL="$GATEWAY_URL"
            MAGPIE_API_KEY="$FAKE_KEY"
            MAGPIE_DEFAULT_MODEL="$DEFAULT_MODEL"
        )
        if [ -n "$REAL_DOCKER_CONFIG" ]; then
            cleanup_env+=(DOCKER_CONFIG="$REAL_DOCKER_CONFIG")
        elif [ -n "$REAL_HOME" ] && [ -d "$REAL_HOME/.docker" ]; then
            cleanup_env+=(DOCKER_CONFIG="$REAL_HOME/.docker")
        fi
        timeout -k 5 30 "${cleanup_env[@]}" docker compose \
            --project-directory "$scen/project" \
            --env-file "$TMP/empty.env" \
            -p "$project" \
            -f "$COMPOSE_FILE" \
            -f "$scen/compose.override.yml" \
            down --timeout 10 --remove-orphans >/dev/null 2>&1 || true
    fi
    if docker inspect "$container" >/dev/null 2>&1; then
        local label
        label="$(docker inspect -f '{{index .Config.Labels "com.docker.compose.project"}}' "$container" 2>/dev/null || true)"
        if [ "$label" = "$project" ]; then
            timeout -k 5 15 docker rm -f "$container" >/dev/null 2>&1 || true
        fi
    fi
}

cleanup_all_projects() {
    cleanup_project "$SCEN_RO" "$PROJECT_RO" "$CONTAINER_RO"
    cleanup_project "$SCEN_RW" "$PROJECT_RW" "$CONTAINER_RW"
}

cleanup() {
    local status=$?
    trap - EXIT INT TERM
    stop_gateway
    cleanup_all_projects
    if [ "${E2E_KEEP_TMP:-0}" = "1" ]; then
        printf 'kept temporary directory: %s\n' "$TMP"
    else
        rm -rf "$TMP"
    fi
    exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

assert_true() {
    local desc="$1"
    shift
    if "$@" >/dev/null 2>&1; then
        pass "$desc"
    else
        fail "$desc"
    fi
}

assert_eq() {
    local desc="$1" expected="$2" actual="$3"
    if [ "$expected" = "$actual" ]; then
        pass "$desc"
    else
        fail "$desc" "expected [$expected], got [$actual]"
    fi
}

snapshot() {
    python3 "$TMP/snapshot.py" "$@"
}

snapshot_changed_keys() {
    python3 - "$1" "$2" <<'PY'
import json
import sys

before = json.loads(sys.argv[1])
after = json.loads(sys.argv[2])
changed = []
for key in sorted(set(before) | set(after)):
    if before.get(key) == after.get(key):
        continue
    if key not in before:
        changed.append(key + " (created)")
    elif key not in after:
        changed.append(key + " (removed)")
    else:
        changed.append(key + " (modified)")
print(", ".join(changed) if changed else "(none)")
PY
}

assert_snapshot_eq() {
    local desc="$1" before="$2" after="$3"
    if [ "$before" = "$after" ]; then
        pass "$desc"
    else
        fail "$desc" "changed entries: $(snapshot_changed_keys "$before" "$after")"
    fi
}

assert_snapshot_diff() {
    local desc="$1" before="$2" after="$3"
    if [ "$before" != "$after" ]; then
        pass "$desc"
    else
        fail "$desc" "snapshot was identical to the initial state"
    fi
}

file_sha() {
    if [ ! -f "$1" ]; then
        echo "MISSING"
        return 0
    fi
    python3 -c 'import hashlib,sys; print(hashlib.sha256(open(sys.argv[1],"rb").read()).hexdigest())' "$1"
}

file_mtime_ns() {
    if [ ! -f "$1" ]; then
        echo "MISSING"
        return 0
    fi
    python3 -c 'import os,sys; print(os.stat(sys.argv[1]).st_mtime_ns)' "$1"
}

file_contains() {
    [ -f "$1" ] && grep -Fq -- "$2" "$1"
}

file_lacks() {
    [ -f "$1" ] && ! grep -Fq -- "$2" "$1"
}

string_contains() {
    printf '%s\n' "$1" | grep -Fq -- "$2"
}

second_run_no_updates() {
    [ -f "$1" ] && ! grep -Fqi "updated " "$1"
}

log_has_no_secret() {
    local file="$1"
    [ -f "$file" ] || return 1
    if grep -Fq -e "$FAKE_KEY" -e "$OLD_READONLY_TOKEN" -e "$OLD_FIXTURE_TOKEN" -e "$OLD_FIXTURE_TOKEN_SHORT" "$file"; then
        return 1
    fi
    return 0
}

gateway_log_method_path_only() {
    local file="$1"
    [ -f "$file" ] || return 1
    [ -s "$file" ] || return 1
    awk 'BEGIN { ok = 1 } !/^(GET|HEAD|POST|PUT|DELETE|PATCH) \/[^[:space:]]*$/ { ok = 0 } END { exit ok ? 0 : 1 }' "$file"
}

gateway_log_has_request() {
    local file="$1" request="$2"
    [ -f "$file" ] && grep -Fxq -- "$request" "$file"
}

gateway_request_count() {
    if [ -f "$TMP/gateway.log" ]; then
        wc -l < "$TMP/gateway.log" | tr -d ' '
    else
        echo 0
    fi
}

gateway_probe_models() {
    python3 - "$GATEWAY_URL" "$FAKE_KEY" "$FIXTURES_DIR" <<'PY'
import json
import sys
import urllib.request

base, key, fixtures = sys.argv[1:4]
opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
request = urllib.request.Request(
    base + "/v1/models",
    headers={"Authorization": "Bearer " + key},
)
with opener.open(request, timeout=5) as response:
    body = json.load(response)
with open(fixtures + "/models.json", "r", encoding="utf-8") as handle:
    expected = json.load(handle)
sys.exit(0 if body == expected else 1)
PY
}

gateway_probe_me() {
    python3 - "$GATEWAY_URL" "$FAKE_KEY" "$FIXTURES_DIR" <<'PY'
import json
import sys
import urllib.request

base, key, fixtures = sys.argv[1:4]
opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
request = urllib.request.Request(
    base + "/v1/magpie/me",
    headers={"Authorization": "Bearer " + key},
)
with opener.open(request, timeout=5) as response:
    body = json.load(response)
with open(fixtures + "/magpie-me.json", "r", encoding="utf-8") as handle:
    expected = json.load(handle)
sys.exit(0 if body == expected else 1)
PY
}

start_gateway() {
    GATEWAY_HOST="$(docker network inspect bridge \
        --format '{{range .IPAM.Config}}{{.Gateway}}{{"\n"}}{{end}}' 2>/dev/null \
        | awk 'NF && $0 !~ /:/ { print; exit }')"
    if ! printf '%s\n' "$GATEWAY_HOST" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$'; then
        GATEWAY_HOST="$(ip -4 -o addr show docker0 2>/dev/null | awk '{ print $4 }' | cut -d/ -f1 | head -n1)"
    fi
    if ! printf '%s\n' "$GATEWAY_HOST" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$'; then
        echo "FAIL: cannot determine the docker0 gateway IPv4 address" >&2
        exit 1
    fi

    "$GATEWAY_BIN" --listen "$GATEWAY_HOST:0" --fixtures "$FIXTURES_DIR" --log "$TMP/gateway.log" \
        >"$TMP/gateway.out" 2>"$TMP/gateway.err" &
    GATEWAY_PID=$!
    local i
    for i in $(seq 1 100); do
        if [ -s "$TMP/gateway.out" ]; then
            break
        fi
        if ! kill -0 "$GATEWAY_PID" 2>/dev/null; then
            echo "FAIL: fake Magpie gateway exited before listening" >&2
            if [ -s "$TMP/gateway.err" ]; then
                redact_stream <"$TMP/gateway.err" >&2 || true
            fi
            exit 1
        fi
        sleep 0.05
    done
    GATEWAY_URL="$(sed -n 's/^listening on //p' "$TMP/gateway.out" | head -n1)"
    if [ -z "$GATEWAY_URL" ]; then
        echo "FAIL: fake Magpie gateway did not report a listening address" >&2
        exit 1
    fi
    case "$GATEWAY_URL" in
        "http://$GATEWAY_HOST:"*) ;;
        *)
            echo "FAIL: fake Magpie gateway bound an unexpected address: $GATEWAY_URL" >&2
            exit 1
            ;;
    esac
}

write_fixture_files() {
    local scen="$1"
    mkdir -p \
        "$scen/home/.dsh/profiles/multica" \
        "$scen/home/.dsh/profiles/readonly-mcp" \
        "$scen/home/.claude" \
        "$scen/home/.codex" \
        "$scen/workspace" \
        "$scen/project/data/multica"

    cat > "$scen/home/.dsh/profiles/multica/cordis.patch.yml" <<'YAML'
# user profile comment: keep me
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      zhongshu:
        apiKeyEnv: ZHONGSHU_KEY
        baseURL: https://zhongshu.example/v1
        api: openai-completions
        models:
          - id: zs-model
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/magpie-only-model
            contextWindow: 4096
        retryPolicy:
          mode: normal
          maxRetries: 5
# user comment between entries: keep me
- id: agent-default-model
  config:
    provider: magpie
    model: old-model
YAML

    cat > "$scen/home/.dsh/profiles/readonly-mcp/cordis.patch.yml" <<'YAML'
# read-only profile: Magpie MCP entries only
- insert:
    - id: mcp-magpie-hub
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-hub
        transport: streamable-http
        url: https://old.example/mcp/magpie/hub
        headers:
          Authorization: Bearer sk-e2e-old-readonly-token
YAML

    cp "$FIXTURE_HOME/.codex/models.json" "$scen/home/.codex/models.json"
    sed 's|@HOME@|/home/ubuntu|g' "$FIXTURE_HOME/.codex/config.toml" \
        > "$scen/home/.codex/config.toml"
    cp "$FIXTURE_HOME/.claude/settings.json" "$scen/home/.claude/settings.json"
    rm -f "$scen/home/.dsh/cordis.patch.yml"

    chmod -R a+rwX "$scen/home" "$scen/workspace" "$scen/project"
}

write_override() {
    local scen="$1" container="$2" read_only="$3"
    local ro_value="false"
    if [ "$read_only" = "1" ]; then
        ro_value="true"
    fi
    cat > "$scen/compose.override.yml" <<YAML
services:
  runtime:
    image: "${IMAGE}"
    container_name: "${container}"
    restart: "no"
    stdin_open: false
    tty: false
    entrypoint:
      - /usr/local/bin/runtime-manager
    command:
      - render-config
    environment:
      HOME: "/home/ubuntu"
      DSH_HOME: "/home/ubuntu/.dsh"
      CODEX_HOME: "/home/ubuntu/.codex"
      MAGPIE_BASE_URL: "${GATEWAY_URL}"
      MAGPIE_API_KEY: "${FAKE_KEY}"
      MAGPIE_DEFAULT_MODEL: "${DEFAULT_MODEL}"
      MULTICA_TOKEN: ""
      GH_TOKEN: ""
      DEEPSEEK_API_KEY: ""
      DEEPSEEK_BASE_URL: ""
    volumes:
      - type: bind
        source: "${scen}/workspace"
        target: "/workspace"
      - type: bind
        source: "${scen}/project/data/multica"
        target: "/home/ubuntu/.multica"
      - type: bind
        source: "${scen}/home/.claude"
        target: "/home/ubuntu/.claude"
      - type: bind
        source: "${scen}/home/.codex"
        target: "/home/ubuntu/.codex"
      - type: bind
        source: "${scen}/home/.dsh"
        target: "/home/ubuntu/.dsh"
      - type: bind
        source: "${scen}/home/.dsh/profiles/readonly-mcp"
        target: "/home/ubuntu/.dsh/profiles/readonly-mcp"
        read_only: ${ro_value}
YAML
    chmod a+r "$scen/compose.override.yml"
}

COMPOSE_ENV_ARGS=()
COMPOSE_INVOCATION=()

build_compose_invocation() {
    local scen="$1" project="$2"
    COMPOSE_ENV_ARGS=(
        env
        HOME="$scen/home"
        WORKSPACE_DIR="$scen/workspace"
        COMPOSE_PROJECT_NAME="$project"
        MULTICA_TOKEN=""
        GH_TOKEN=""
        DEEPSEEK_API_KEY=""
        DEEPSEEK_BASE_URL=""
        MAGPIE_BASE_URL="$GATEWAY_URL"
        MAGPIE_API_KEY="$FAKE_KEY"
        MAGPIE_DEFAULT_MODEL="$DEFAULT_MODEL"
    )
    if [ -n "$REAL_DOCKER_CONFIG" ]; then
        COMPOSE_ENV_ARGS+=(DOCKER_CONFIG="$REAL_DOCKER_CONFIG")
    elif [ -n "$REAL_HOME" ] && [ -d "$REAL_HOME/.docker" ]; then
        COMPOSE_ENV_ARGS+=(DOCKER_CONFIG="$REAL_HOME/.docker")
    fi
    COMPOSE_INVOCATION=(
        docker compose
        --project-directory "$scen/project"
        --env-file "$TMP/empty.env"
        -p "$project"
        -f "$COMPOSE_FILE"
        -f "$scen/compose.override.yml"
    )
}

compose_for() {
    local scen="$1" project="$2"
    shift 2
    build_compose_invocation "$scen" "$project"
    "${COMPOSE_ENV_ARGS[@]}" "${COMPOSE_INVOCATION[@]}" "$@"
}

RUN_UP_RC=0
RUN_LOG_RC=0
RUN_EXIT_CODE="unknown"
RUN_STATUS="unknown"

run_container() {
    local scen="$1" project="$2" container="$3" log="$4" since="${5:-}"
    build_compose_invocation "$scen" "$project"
    RUN_UP_RC=0
    timeout -k 5 "$RUN_TIMEOUT" "${COMPOSE_ENV_ARGS[@]}" "${COMPOSE_INVOCATION[@]}" up \
        --no-build \
        --no-recreate \
        --exit-code-from runtime \
        --abort-on-container-exit \
        >"$log.compose" 2>&1 || RUN_UP_RC=$?
    RUN_LOG_RC=0
    if [ -n "$since" ]; then
        docker logs --since "$since" "$container" >"$log" 2>&1 || RUN_LOG_RC=$?
    else
        docker logs "$container" >"$log" 2>&1 || RUN_LOG_RC=$?
    fi
    RUN_EXIT_CODE="$(docker inspect -f '{{.State.ExitCode}}' "$container" 2>/dev/null || echo unknown)"
    RUN_STATUS="$(docker inspect -f '{{.State.Status}}' "$container" 2>/dev/null || echo unknown)"
}

assert_container_project() {
    local container="$1" project="$2"
    local label
    label="$(docker inspect -f '{{index .Config.Labels "com.docker.compose.project"}}' "$container" 2>/dev/null || true)"
    assert_eq "container uses one-shot Compose project" "$project" "$label"
}

assert_no_published_ports() {
    local container="$1"
    local ports
    ports="$(docker inspect -f '{{len .HostConfig.PortBindings}}' "$container" 2>/dev/null || echo unknown)"
    assert_eq "container publishes no ports" "0" "$ports"
}

assert_mounts_are_temporary() {
    local container="$1"
    local sources
    sources="$(docker inspect -f '{{range .Mounts}}{{.Source}}{{"\n"}}{{end}}' "$container" 2>/dev/null || true)"
    if [ -z "$sources" ]; then
        fail "all bind mounts come from the temporary tree" "no mounts found"
        return
    fi
    local source
    while IFS= read -r source; do
        [ -n "$source" ] || continue
        case "$source" in
            "$TMP"/*) ;;
            *)
                fail "all bind mounts come from the temporary tree" "unexpected mount source: $source"
                return
                ;;
        esac
    done <<<"$sources"
    pass "all bind mounts come from the temporary tree"
}

container_project_gone() {
    local project="$1" container="$2"
    if docker inspect "$container" >/dev/null 2>&1; then
        return 1
    fi
    local ids
    ids="$(docker ps -aq --filter "label=com.docker.compose.project=$project" 2>/dev/null || true)"
    [ -z "$ids" ]
}

codex_config_rendered() {
    local cfg="$1"
    grep -Fq -- "base_url = \"$GATEWAY_URL/v1\"" "$cfg" || return 1
    local endpoint
    for endpoint in web-search image vision hub; do
        grep -Fq -- "url = \"$GATEWAY_URL/mcp/magpie/$endpoint\"" "$cfg" || return 1
    done
    return 0
}

claude_settings_rendered() {
    python3 - "$1" "$GATEWAY_URL" "$DEFAULT_MODEL" <<'PY'
import json
import sys

try:
    with open(sys.argv[1], "r", encoding="utf-8") as handle:
        data = json.load(handle)
except Exception:
    sys.exit(1)
env = data.get("env") if isinstance(data, dict) else None
if not isinstance(env, dict):
    sys.exit(1)
if env.get("ANTHROPIC_BASE_URL") != sys.argv[2]:
    sys.exit(1)
if env.get("ANTHROPIC_MODEL") != sys.argv[3]:
    sys.exit(1)
if env.get("KEEP_ME") != "yes":
    sys.exit(1)
sys.exit(0)
PY
}

claude_user_config_rendered() {
    python3 - "$1" "$GATEWAY_URL" <<'PY'
import json
import sys

try:
    with open(sys.argv[1], "r", encoding="utf-8") as handle:
        data = json.load(handle)
except Exception:
    sys.exit(1)
servers = data.get("mcpServers") if isinstance(data, dict) else None
if not isinstance(servers, dict):
    sys.exit(1)
expected_paths = {
    "magpie-web-search": "/mcp/magpie/web-search",
    "magpie-image-gen": "/mcp/magpie/image",
    "magpie-vision": "/mcp/magpie/vision",
    "magpie-hub": "/mcp/magpie/hub",
}
for name, path in expected_paths.items():
    entry = servers.get(name)
    if not isinstance(entry, dict):
        sys.exit(1)
    if entry.get("url") != sys.argv[2] + path:
        sys.exit(1)
sys.exit(0)
PY
}

warning_for_profile() {
    local log="$1" profile="$2"
    [ -f "$log" ] || return 0
    awk -v needle="profiles/$profile/cordis.patch.yml" '
        tolower($0) ~ /warning/ && index($0, needle) { print; exit }
    ' "$log"
}

warning_has_line_number() {
    printf '%s\n' "$1" | grep -Eq 'cordis\.patch\.yml:[1-9][0-9]*|line [1-9][0-9]*'
}

warning_has_indexed_key_path() {
    printf '%s\n' "$1" | grep -Eq 'key [^:;[:space:]]+\[[^]]+\]'
}

warning_has_reason() {
    printf '%s\n' "$1" | grep -Eqi 'read-only|readonly|permission denied|not permitted|cannot write|failed to write|write denied|EACCES|EROFS|not writable'
}

warning_has_remediation() {
    printf '%s\n' "$1" | grep -Eqi 'rerun|re-run|remount|writable|writeable|fix |fix:|fix the|correct|change .*mount|remove .*read-only|retry|write access'
}

global_patch_has_missing_servers() {
    local path="$1"
    [ -f "$path" ] || return 1
    local endpoint
    for endpoint in web-search image vision; do
        grep -Fq -- "id: mcp-magpie-$endpoint" "$path" || return 1
        grep -Fq -- "url: $GATEWAY_URL/mcp/magpie/$endpoint" "$path" || return 1
    done
    return 0
}

run_readonly_scenario() {
    local scen="$SCEN_RO"
    local project="$PROJECT_RO"
    local container="$CONTAINER_RO"
    local multica="$scen/home/.dsh/profiles/multica/cordis.patch.yml"
    local ro_patch="$scen/home/.dsh/profiles/readonly-mcp/cordis.patch.yml"
    local global_patch="$scen/home/.dsh/cordis.patch.yml"
    local log="$scen/container.log"

    SCOPE="setup"
    write_fixture_files "$scen"
    write_override "$scen" "$container" 1

    local multica_sha_before multica_mtime_before ro_sha_before ro_mtime_before snap_before
    multica_sha_before="$(file_sha "$multica")"
    multica_mtime_before="$(file_mtime_ns "$multica")"
    ro_sha_before="$(file_sha "$ro_patch")"
    ro_mtime_before="$(file_mtime_ns "$ro_patch")"
    snap_before="$(snapshot "dsh=$scen/home/.dsh")"
    local requests_before
    requests_before="$(gateway_request_count)"

    SCOPE="readonly"
    run_container "$scen" "$project" "$container" "$log"
    assert_eq "container run exits 0 (Compose)" "0" "$RUN_UP_RC"
    assert_eq "render-config container exit code is 0" "0" "$RUN_EXIT_CODE"
    assert_eq "container stopped" "exited" "$RUN_STATUS"
    assert_eq "container logs readable" "0" "$RUN_LOG_RC"
    assert_container_project "$container" "$project"
    assert_no_published_ports "$container"
    assert_mounts_are_temporary "$container"

    local snap_after
    snap_after="$(snapshot "dsh=$scen/home/.dsh")"
    assert_eq "multica profile bytes unchanged" "$multica_sha_before" "$(file_sha "$multica")"
    assert_eq "multica profile mtime unchanged" "$multica_mtime_before" "$(file_mtime_ns "$multica")"
    assert_eq "read-only profile bytes unchanged" "$ro_sha_before" "$(file_sha "$ro_patch")"
    assert_eq "read-only profile mtime unchanged" "$ro_mtime_before" "$(file_mtime_ns "$ro_patch")"
    assert_true "global DSH patch not created" test ! -e "$global_patch"
    assert_snapshot_eq "all DSH candidate files bytes and mtime unchanged" "$snap_before" "$snap_after"

    assert_true "container fetched /v1/models from fake gateway" test "$(gateway_request_count)" -gt "$requests_before"
    assert_true "Codex config rendered with gateway base_url and MCP endpoints" \
        codex_config_rendered "$scen/home/.codex/config.toml"
    assert_true "Claude settings rendered with gateway URL and default model" \
        claude_settings_rendered "$scen/home/.claude/settings.json"

    local claude_user_config="$scen/claude-user-readonly.json"
    if docker cp "$container:/home/ubuntu/.claude.json" "$claude_user_config" >/dev/null 2>&1; then
        pass "Claude user config copied from container"
    else
        fail "Claude user config copied from container"
    fi
    assert_true "Claude user config rendered with four Magpie MCP endpoints" \
        claude_user_config_rendered "$claude_user_config"

    local warning sample
    warning="$(warning_for_profile "$log" "readonly-mcp")"
    sample="$(grep -ai 'warning' "$log" 2>/dev/null | head -n 3 | redact_stream | tr '\n' ' ' | cut -c1-300)"
    if [ -n "$warning" ]; then
        pass "warning emitted for the read-only DSH profile"
    else
        fail "warning emitted for the read-only DSH profile" "warning excerpt: ${sample:-<none>}"
    fi
    assert_true "warning names the profile patch file" \
        string_contains "$warning" "profiles/readonly-mcp/cordis.patch.yml"
    assert_true "warning includes a line number" warning_has_line_number "$warning"
    assert_true "warning includes an indexed key path" warning_has_indexed_key_path "$warning"
    assert_true "warning includes a refusal reason" warning_has_reason "$warning"
    assert_true "warning includes remediation" warning_has_remediation "$warning"
    assert_true "container log does not contain credential values" log_has_no_secret "$log"
    assert_true "gateway request log does not contain credential values" log_has_no_secret "$TMP/gateway.log"
}

run_control_scenario() {
    local scen="$SCEN_RW"
    local project="$PROJECT_RW"
    local container="$CONTAINER_RW"
    local multica="$scen/home/.dsh/profiles/multica/cordis.patch.yml"
    local ro_patch="$scen/home/.dsh/profiles/readonly-mcp/cordis.patch.yml"
    local global_patch="$scen/home/.dsh/cordis.patch.yml"
    local log1="$scen/container-first.log"
    local log2="$scen/container-second.log"

    SCOPE="setup"
    write_fixture_files "$scen"
    write_override "$scen" "$container" 0

    local multica_sha_before ro_sha_before snap_before
    multica_sha_before="$(file_sha "$multica")"
    ro_sha_before="$(file_sha "$ro_patch")"
    snap_before="$(snapshot "home=$scen/home")"

    SCOPE="control"
    run_container "$scen" "$project" "$container" "$log1"
    assert_eq "first writable container run exits 0 (Compose)" "0" "$RUN_UP_RC"
    assert_eq "first writable render-config exit code is 0" "0" "$RUN_EXIT_CODE"
    assert_eq "first writable container stopped" "exited" "$RUN_STATUS"
    assert_eq "first writable container logs readable" "0" "$RUN_LOG_RC"
    assert_container_project "$container" "$project"
    assert_mounts_are_temporary "$container"

    if [ "$multica_sha_before" != "$(file_sha "$multica")" ]; then
        pass "writable multica profile changed from the initial fixture"
    else
        fail "writable multica profile changed from the initial fixture"
    fi
    assert_true "writable multica profile has new gateway baseURL" \
        file_contains "$multica" "baseURL: $GATEWAY_URL"
    assert_true "writable multica profile has new default model" \
        file_contains "$multica" "model: $DEFAULT_MODEL"
    assert_true "writable multica profile no longer has old URL" \
        file_lacks "$multica" "https://old.example"

    if [ "$ro_sha_before" != "$(file_sha "$ro_patch")" ]; then
        pass "writable MCP-only profile changed from the initial fixture"
    else
        fail "writable MCP-only profile changed from the initial fixture"
    fi
    assert_true "writable MCP-only profile has new hub URL" \
        file_contains "$ro_patch" "url: $GATEWAY_URL/mcp/magpie/hub"
    assert_true "writable MCP-only profile no longer has old URL" \
        file_lacks "$ro_patch" "https://old.example"

    assert_true "global DSH patch created in writable control" test -f "$global_patch"
    assert_true "global DSH patch contains missing Magpie MCP servers" \
        global_patch_has_missing_servers "$global_patch"
    assert_true "global DSH patch does not duplicate magpie-hub" \
        file_lacks "$global_patch" "mcp-magpie-hub"

    local claude_after_first="$scen/claude-user-first.json"
    if docker cp "$container:/home/ubuntu/.claude.json" "$claude_after_first" >/dev/null 2>&1; then
        pass "Claude user config copied after first control run"
    else
        fail "Claude user config copied after first control run"
    fi

    local snap_after_first
    snap_after_first="$(snapshot "home=$scen/home")"
    assert_snapshot_diff "first control run changed rendered files" "$snap_before" "$snap_after_first"

    local first_finished
    first_finished="$(docker inspect -f '{{.State.FinishedAt}}' "$container" 2>/dev/null || true)"
    sleep 1
    run_container "$scen" "$project" "$container" "$log2" "$first_finished"
    assert_eq "second control container run exits 0 (Compose)" "0" "$RUN_UP_RC"
    assert_eq "second control render-config exit code is 0" "0" "$RUN_EXIT_CODE"
    assert_eq "second control container stopped" "exited" "$RUN_STATUS"
    assert_eq "second control container logs readable" "0" "$RUN_LOG_RC"

    local snap_after_second
    snap_after_second="$(snapshot "home=$scen/home")"
    assert_snapshot_eq "second control run leaves all rendered files byte- and mtime-identical" \
        "$snap_after_first" "$snap_after_second"
    assert_true "second control run reports no updates" \
        second_run_no_updates "$log2"

    local claude_after_second="$scen/claude-user-second.json"
    if docker cp "$container:/home/ubuntu/.claude.json" "$claude_after_second" >/dev/null 2>&1; then
        assert_eq "second control run leaves Claude user config unchanged" \
            "$(file_sha "$claude_after_first")" "$(file_sha "$claude_after_second")"
    else
        fail "second control run leaves Claude user config unchanged" "could not copy container .claude.json"
    fi
    assert_true "control container log does not contain credential values" log_has_no_secret "$log1"
}

SCOPE="gateway"
start_gateway
assert_true "/v1/models responds with tests/fixtures/models.json" gateway_probe_models
assert_true "/v1/magpie/me responds with tests/fixtures/magpie-me.json" gateway_probe_me
assert_true "gateway request log records probes as method and path only" gateway_log_method_path_only "$TMP/gateway.log"
assert_true "gateway request log contains /v1/models probe" gateway_log_has_request "$TMP/gateway.log" "GET /v1/models"
assert_true "gateway request log contains /v1/magpie/me probe" gateway_log_has_request "$TMP/gateway.log" "GET /v1/magpie/me"
assert_true "gateway request log does not contain credential values" log_has_no_secret "$TMP/gateway.log"

run_readonly_scenario
run_control_scenario

SCOPE="cleanup"
stop_gateway
cleanup_all_projects
assert_true "no read-only project containers remain" container_project_gone "$PROJECT_RO" "$CONTAINER_RO"
assert_true "no control project containers remain" container_project_gone "$PROJECT_RW" "$CONTAINER_RW"
assert_true "final gateway request log records method and path only" gateway_log_method_path_only "$TMP/gateway.log"
assert_true "final gateway request log does not contain credential values" log_has_no_secret "$TMP/gateway.log"

printf '\nSUMMARY: %d passed, %d failed\n' "$PASS_COUNT" "$FAIL_COUNT"
if [ "$FAIL_COUNT" -ne 0 ]; then
    printf 'FAIL: e2e-dsh-readonly\n'
    exit 1
fi
printf 'PASS: e2e-dsh-readonly\n'
exit 0