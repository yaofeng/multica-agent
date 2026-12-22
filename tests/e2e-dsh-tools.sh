#!/usr/bin/env bash
#
# End-to-end Compose checks for DSH, Codex and Claude Code tool rendering.
#
# Scenarios (all mounts come from a fresh tree under TMPDIR; the host's real
# ~/.claude, ~/.codex, ~/.dsh and ~/workspace are never mounted):
#   1. Real directories: all three tools render on the first start and a
#      second start changes nothing (file bytes + mtimes stay identical).
#   2. Visible symlinks inside the temporary mounts: Codex config.toml,
#      Claude settings.json and a DSH profile directory are each tested as a
#      symlink to a sibling target. The affected tool skips with a warning,
#      the link and its target keep their bytes and mtimes, the other tools
#      render, and the container exits cleanly.
#   3. Host mount source is a symlink to a real directory: the container sees
#      a real directory and renders normally without a symlink warning.
#   4. Claude config directory mounted read-only: both Claude files keep their
#      bytes and mtimes, a warning is logged, and DSH and Codex still render.
#   5. Empty Codex config directory: the first render creates config.toml and
#      models.json and `codex debug models` reports the default model; a second
#      render leaves both files identical.
#
# Usage:
#   IMAGE=multica-runtime:<tag> tests/e2e-dsh-tools.sh
#   tests/e2e-dsh-tools.sh --self-test
#
# Environment:
#   IMAGE        REQUIRED already-built image tag (this script never builds)
#   E2E_TIMEOUT  per-container run timeout in seconds (default: 120)
#   E2E_KEEP_TMP set to 1 to keep the temporary directory for debugging
#
# Requires Docker (daemon and compose plugin), Python 3, coreutils timeout and
# the fake Magpie gateway in tests/. --self-test runs only the hermetic
# evidence/cleanup helper negative controls without Docker or an image.
#
set -uo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
IMAGE="${IMAGE:-}"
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
TMP=""

usage() {
    awk 'NR == 1 { next } /^set / { exit } { sub(/^# ?/, ""); print }' "$0"
}

SELF_TEST=0
for arg in "$@"; do
    case "$arg" in
        -h|--help) usage; exit 0 ;;
        --self-test) SELF_TEST=1 ;;
        *) echo "unknown argument: $arg" >&2; usage >&2; exit 2 ;;
    esac
done

if ! command -v python3 >/dev/null 2>&1; then
    echo "FAIL: python3 is required by this test" >&2
    exit 1
fi
if [ "$SELF_TEST" != "1" ]; then
    if [ -z "$IMAGE" ]; then
        echo "FAIL: IMAGE must be explicitly set to an already-built image tag" >&2
        exit 1
    fi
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
fi

if ! TMP="$(mktemp -d "${TMPDIR:-/tmp}/multica-e2e-dsh-tools.XXXXXX")"; then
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

def fail(message):
    print("snapshot failed: " + message, file=sys.stderr)
    sys.exit(1)


def check_walk_error(error):
    raise error


out = {}
for spec in sys.argv[1:]:
    label, root = spec.split("=", 1)
    try:
        root_stat = os.lstat(root)
    except FileNotFoundError:
        out[label + ":<missing>"] = ["missing", 0, 0]
        continue
    except OSError as exc:
        fail(str(exc))
    if not stat.S_ISDIR(root_stat.st_mode) and not os.path.isdir(root):
        fail("not a directory: " + root)
    try:
        for dirpath, dirnames, filenames in os.walk(root, onerror=check_walk_error):
            dirnames.sort()
            filenames.sort()
            for name in filenames:
                path = os.path.join(dirpath, name)
                st = os.lstat(path)
                rel = os.path.relpath(path, root)
                key = label + ":" + rel
                if stat.S_ISLNK(st.st_mode):
                    out[key] = ["symlink:" + os.readlink(path), st.st_mtime_ns, st.st_size]
                    continue
                if not stat.S_ISREG(st.st_mode):
                    out[key] = ["special:" + oct(st.st_mode), st.st_mtime_ns, st.st_size]
                    continue
                digest = hashlib.sha256()
                with open(path, "rb") as handle:
                    for chunk in iter(lambda: handle.read(1024 * 1024), b""):
                        digest.update(chunk)
                out[key] = [digest.hexdigest(), st.st_mtime_ns, st.st_size]
    except OSError as exc:
        fail(str(exc))
print(json.dumps(out, sort_keys=True))
PY

RUN_ID="$(date +%Y%m%d%H%M%S)-$$"
SCEN_REAL="$TMP/real"
PROJECT_REAL="multica-e2e-tools-real-$RUN_ID"
CONTAINER_REAL="$PROJECT_REAL-runtime"
SCEN_CODEX_LINK="$TMP/codex-link"
PROJECT_CODEX_LINK="multica-e2e-tools-codex-$RUN_ID"
CONTAINER_CODEX_LINK="$PROJECT_CODEX_LINK-runtime"
SCEN_CLAUDE_LINK="$TMP/claude-link"
PROJECT_CLAUDE_LINK="multica-e2e-tools-claude-$RUN_ID"
CONTAINER_CLAUDE_LINK="$PROJECT_CLAUDE_LINK-runtime"
SCEN_DSH_LINK="$TMP/dsh-link"
PROJECT_DSH_LINK="multica-e2e-tools-dsh-$RUN_ID"
CONTAINER_DSH_LINK="$PROJECT_DSH_LINK-runtime"
SCEN_HOST_LINK="$TMP/host-link"
PROJECT_HOST_LINK="multica-e2e-tools-host-$RUN_ID"
CONTAINER_HOST_LINK="$PROJECT_HOST_LINK-runtime"
SCEN_CLAUDE_RO="$TMP/claude-ro"
PROJECT_CLAUDE_RO="multica-e2e-tools-cro-$RUN_ID"
CONTAINER_CLAUDE_RO="$PROJECT_CLAUDE_RO-runtime"
SCEN_EMPTY_CODEX="$TMP/empty-codex"
PROJECT_EMPTY_CODEX="multica-e2e-tools-empty-$RUN_ID"
CONTAINER_EMPTY_CODEX="$PROJECT_EMPTY_CODEX-runtime"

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

with_timeout() {
    local seconds="$1"
    shift
    if command -v timeout >/dev/null 2>&1; then
        timeout -k 5 "$seconds" "$@"
    else
        "$@"
    fi
}

cleanup_project() {
    local scen="$1" project="$2" container="$3" rc=0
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
        if ! with_timeout 30 "${cleanup_env[@]}" docker compose \
            --project-directory "$scen/project" \
            --env-file "$TMP/empty.env" \
            -p "$project" \
            -f "$COMPOSE_FILE" \
            -f "$scen/compose.override.yml" \
            down --timeout 10 --remove-orphans >/dev/null 2>&1; then
            printf 'FAIL: cleanup helper failed: docker compose down for project %s\n' "$project" >&2
            rc=1
        fi
    fi
    if docker inspect "$container" >/dev/null 2>&1; then
        local label
        label="$(docker inspect -f '{{index .Config.Labels "com.docker.compose.project"}}' "$container" 2>/dev/null || true)"
        if [ "$label" = "$project" ]; then
            if ! with_timeout 15 docker rm -f "$container" >/dev/null 2>&1; then
                printf 'FAIL: cleanup helper failed: docker rm -f container %s\n' "$container" >&2
                rc=1
            fi
        fi
    fi
    return "$rc"
}

cleanup_all_projects() {
    local rc=0
    cleanup_project "$SCEN_REAL" "$PROJECT_REAL" "$CONTAINER_REAL" || rc=1
    cleanup_project "$SCEN_CODEX_LINK" "$PROJECT_CODEX_LINK" "$CONTAINER_CODEX_LINK" || rc=1
    cleanup_project "$SCEN_CLAUDE_LINK" "$PROJECT_CLAUDE_LINK" "$CONTAINER_CLAUDE_LINK" || rc=1
    cleanup_project "$SCEN_DSH_LINK" "$PROJECT_DSH_LINK" "$CONTAINER_DSH_LINK" || rc=1
    cleanup_project "$SCEN_HOST_LINK" "$PROJECT_HOST_LINK" "$CONTAINER_HOST_LINK" || rc=1
    cleanup_project "$SCEN_CLAUDE_RO" "$PROJECT_CLAUDE_RO" "$CONTAINER_CLAUDE_RO" || rc=1
    cleanup_project "$SCEN_EMPTY_CODEX" "$PROJECT_EMPTY_CODEX" "$CONTAINER_EMPTY_CODEX" || rc=1
    return "$rc"
}

remove_tmp_tree() {
    local target="${1:-$TMP}"
    # Containers create 0700 directories/files owned by image uid 1000 (for
    # example empty-codex/home/.codex/tmp/arg0-linux). On hosts whose test user
    # is not uid 1000 the host user cannot remove them. Remove the tree from a
    # disposable same-image container mounted on TMP so E2E_KEEP_TMP=0 works
    # regardless of host uid, then rmdir the empty host-owned directory.
    if with_timeout 60 docker run --rm --user 0:0 --entrypoint /bin/sh \
        -v "$target:/cleanup-target" "$IMAGE" \
        -c 'rm -rf /cleanup-target/* /cleanup-target/.[!.]* /cleanup-target/..?*' \
        >/dev/null 2>&1; then
        with_timeout 10 rmdir "$target" 2>/dev/null || true
    else
        with_timeout 30 chmod -R u+rwX "$target" 2>/dev/null || true
        with_timeout 30 rm -rf "$target" 2>/dev/null || true
        with_timeout 10 rmdir "$target" 2>/dev/null || true
    fi
    if [ -e "$target" ] || [ -L "$target" ]; then
        printf 'FAIL: temporary cleanup left residual path: %s\n' "$target" >&2
        return 1
    fi
    return 0
}

handle_tmp_cleanup() {
    local target="${1:-$TMP}" keep="${2:-${E2E_KEEP_TMP:-0}}"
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

cleanup() {
    local status=$? cleanup_status=0
    trap - EXIT INT TERM
    stop_gateway
    if ! cleanup_all_projects; then
        cleanup_status=1
    fi
    if ! handle_tmp_cleanup; then
        cleanup_status=1
    fi
    if [ "$cleanup_status" -ne 0 ]; then
        status=1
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
    case "$expected" in
        ERROR:*)
            fail "$desc" "expected value unavailable: [$expected]"
            return
            ;;
    esac
    case "$actual" in
        ERROR:*)
            fail "$desc" "actual value unavailable: [$actual]"
            return
            ;;
    esac
    if [ "$expected" = "$actual" ]; then
        pass "$desc"
    else
        fail "$desc" "expected [$expected], got [$actual]"
    fi
}

snapshot() {
    local errfile="$TMP/.snapshot.err" out rc=0 detail
    out="$(python3 "$TMP/snapshot.py" "$@" 2>"$errfile")" || rc=$?
    if [ "$rc" -ne 0 ] || [ -z "$out" ]; then
        detail="$(tr '\n' ' ' < "$errfile" 2>/dev/null | cut -c 1-200)"
        printf 'ERROR:snapshot-failed:rc=%s:%s\n' "$rc" "$detail"
        return 1
    fi
    if ! printf '%s' "$out" | python3 -c 'import json,sys; data=json.load(sys.stdin); sys.exit(0 if isinstance(data,dict) else 1)' >/dev/null 2>&1; then
        printf 'ERROR:snapshot-invalid-json\n'
        return 1
    fi
    printf '%s\n' "$out"
}

snapshot_values_usable() {
    case "${1:-}" in ""|ERROR:*) return 1 ;; esac
    case "${2:-}" in ""|ERROR:*) return 1 ;; esac
    return 0
}

snapshot_changed_keys() {
    if ! snapshot_values_usable "$1" "$2"; then
        printf 'snapshot unavailable'
        return 1
    fi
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
    if ! snapshot_values_usable "$before" "$after"; then
        fail "$desc" "snapshot unavailable: before=[${before:0:120}] after=[${after:0:120}]"
        return
    fi
    if [ "$before" = "$after" ]; then
        pass "$desc"
    else
        fail "$desc" "changed entries: $(snapshot_changed_keys "$before" "$after" || true)"
    fi
}

assert_snapshot_diff() {
    local desc="$1" before="$2" after="$3"
    if ! snapshot_values_usable "$before" "$after"; then
        fail "$desc" "snapshot unavailable: before=[${before:0:120}] after=[${after:0:120}]"
        return
    fi
    if [ "$before" != "$after" ]; then
        pass "$desc"
    else
        fail "$desc" "snapshot was identical to the initial state"
    fi
}

file_sha() {
    if [ ! -f "$1" ] || [ ! -r "$1" ]; then
        echo "ERROR:unreadable:$1"
        return 1
    fi
    local out
    out="$(python3 -c 'import hashlib,sys; print(hashlib.sha256(open(sys.argv[1],"rb").read()).hexdigest())' "$1" 2>/dev/null)" || {
        echo "ERROR:sha-failed:$1"
        return 1
    }
    if [ -z "$out" ]; then
        echo "ERROR:sha-failed:$1"
        return 1
    fi
    printf '%s\n' "$out"
}

file_mtime_ns() {
    if [ ! -e "$1" ]; then
        echo "ERROR:missing:$1"
        return 1
    fi
    local out
    out="$(python3 -c 'import os,sys; print(os.stat(sys.argv[1]).st_mtime_ns)' "$1" 2>/dev/null)" || {
        echo "ERROR:stat-failed:$1"
        return 1
    }
    if [ -z "$out" ]; then
        echo "ERROR:stat-failed:$1"
        return 1
    fi
    printf '%s\n' "$out"
}

link_state() {
    python3 - "$1" <<'PY2'
import os
import stat
import sys

path = sys.argv[1]
try:
    info = os.lstat(path)
except OSError:
    print("ERROR:missing:" + path)
    sys.exit(1)
if stat.S_ISLNK(info.st_mode):
    print("symlink|" + os.readlink(path) + "|" + str(info.st_mtime_ns) + "|" + str(info.st_size))
else:
    print("not-symlink|" + oct(info.st_mode) + "|" + str(info.st_mtime_ns) + "|" + str(info.st_size))
PY2
}

file_contains() {
    [ -f "$1" ] && [ -r "$1" ] && grep -Fq -- "$2" "$1"
}

file_lacks() {
    [ -f "$1" ] && [ -r "$1" ] && ! grep -Fq -- "$2" "$1"
}

file_matches_ci() {
    [ -f "$1" ] && [ -r "$1" ] && grep -Eqi -- "$2" "$1"
}

file_not_matches_ci() {
    [ -f "$1" ] && [ -r "$1" ] && ! grep -Eqi -- "$2" "$1"
}

count_file_lines() {
    local file="$1" needle="$2"
    if [ ! -f "$file" ] || [ ! -r "$file" ]; then
        echo "ERROR:unreadable:$file"
        return 1
    fi
    local count
    count="$(grep -cF -- "$needle" "$file" 2>/dev/null || true)"
    if [ -z "$count" ]; then
        echo "ERROR:count-failed:$file"
        return 1
    fi
    printf '%s\n' "$count"
}

dsh_mcp_endpoint_matches() {
    local patch="$1" item="$2" want="$3"
    python3 - "$patch" "$item" "$want" <<'PY'
import sys

path, item, want = sys.argv[1:4]
try:
    with open(path, "r", encoding="utf-8") as handle:
        lines = handle.read().splitlines()
except OSError:
    sys.exit(1)
found = {}
current = None
for line in lines:
    stripped = line.strip()
    if stripped.startswith("- id:"):
        value = stripped[len("- id:"):].strip().strip("'\"")
        current = value if value.startswith("mcp-") else None
    elif current and stripped.startswith("url:"):
        found[current] = stripped[len("url:"):].strip().strip("'\"")
sys.exit(0 if found.get(item) == want else 1)
PY
}

dsh_mcp_item_missing() {
    local patch="$1" item="$2"
    python3 - "$patch" "$item" <<'PY'
import sys

path, item = sys.argv[1:3]
try:
    with open(path, "r", encoding="utf-8") as handle:
        lines = handle.read().splitlines()
except OSError:
    sys.exit(1)
for line in lines:
    stripped = line.strip()
    if stripped.startswith("- id:"):
        value = stripped[len("- id:"):].strip().strip("'\"")
        if value == item:
            sys.exit(1)
sys.exit(0)
PY
}

log_marker_value() {
    local file="$1" key="$2"
    if [ ! -f "$file" ] || [ ! -r "$file" ]; then
        echo "ERROR:log-unreadable:$file"
        return 1
    fi
    python3 - "$file" "$key" <<'PY'
import sys

path, key = sys.argv[1], sys.argv[2]
prefix = key + "="
try:
    with open(path, "r", encoding="utf-8", errors="replace") as handle:
        for line in handle:
            line = line.rstrip("\r\n")
            if line.startswith(prefix):
                print(line[len(prefix):])
                sys.exit(0)
except OSError as exc:
    print("ERROR:log-read-failed:" + str(exc))
    sys.exit(1)
print("ERROR:marker-missing:" + key)
sys.exit(1)
PY
}

log_sha_value() {
    local file="$1" key="$2" value
    if ! value="$(log_marker_value "$file" "$key")"; then
        echo "ERROR:marker-unavailable:$key"
        return 1
    fi
    if ! printf '%s\n' "$value" | grep -Eq '^[0-9a-f]{64}$'; then
        echo "ERROR:marker-invalid:$key"
        return 1
    fi
    printf '%s\n' "$value"
}

log_has_no_secret() {
    local file="$1"
    [ -f "$file" ] || return 1
    if grep -Fq -e "$FAKE_KEY" -e "$OLD_READONLY_TOKEN" -e "$OLD_FIXTURE_TOKEN" -e "$OLD_FIXTURE_TOKEN_SHORT" "$file"; then
        return 1
    fi
    return 0
}

no_render_updates() {
    [ -f "$1" ] && ! grep -Fq -- "[magpie] updated " "$1"
}

gateway_log_method_path_only() {
    local file="$1"
    [ -f "$file" ] || return 1
    [ -s "$file" ] || return 1
    awk 'BEGIN { ok = 1 } !/^(GET|HEAD|POST|PUT|DELETE|PATCH) \/[^[:space:]]*$/ { ok = 0 } END { exit ok ? 0 : 1 }' "$file"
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

make_fixture_home() {
    local scen="$1"
    mkdir -p \
        "$scen/home/.dsh/profiles/multica" \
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

    cp "$FIXTURE_HOME/.codex/models.json" "$scen/home/.codex/models.json"
    sed 's|@HOME@|/home/ubuntu|g' "$FIXTURE_HOME/.codex/config.toml" \
        > "$scen/home/.codex/config.toml"
    cp "$FIXTURE_HOME/.claude/settings.json" "$scen/home/.claude/settings.json"
    rm -f "$scen/home/.dsh/cordis.patch.yml"

    chmod -R a+rwX "$scen/home" "$scen/workspace" "$scen/project"
}

write_override() {
    local scen="$1" project="$2" container="$3" mode="$4" dsh_source="$5"
    local claude_ro="${6:-0}" claude_json_ro="${7:-0}"

    cat > "$scen/compose.override.yml" <<YAML
services:
  runtime:
    image: "${IMAGE}"
    container_name: "${container}"
    restart: "no"
    stdin_open: false
    tty: false
YAML

    case "$mode" in
        render)
            cat >> "$scen/compose.override.yml" <<'YAML'
    entrypoint:
      - /usr/local/bin/runtime-manager
    command:
      - render-config
YAML
            ;;
        render_and_models)
            cat >> "$scen/compose.override.yml" <<'YAML'
    entrypoint:
      - /bin/sh
      - -c
    command:
      - |
        /usr/local/bin/runtime-manager render-config
        if grep -Fq -- "model = \"$MAGPIE_DEFAULT_MODEL\"" /home/ubuntu/.codex/config.toml; then
          printf 'CODEX_CONFIG_MODEL_OK\n'
        else
          printf 'CODEX_CONFIG_MODEL_FAIL\n'
        fi
        if grep -Fq -- "base_url = \"$MAGPIE_BASE_URL/v1\"" /home/ubuntu/.codex/config.toml; then
          printf 'CODEX_CONFIG_BASE_URL_OK\n'
        else
          printf 'CODEX_CONFIG_BASE_URL_FAIL\n'
        fi
        if grep -Fq -- "\"$MAGPIE_DEFAULT_MODEL\"" /home/ubuntu/.codex/models.json; then
          printf 'CODEX_CATALOG_MODEL_OK\n'
        else
          printf 'CODEX_CATALOG_MODEL_FAIL\n'
        fi
        printf 'CODEX_CONFIG_SHA=%s\n' "$(sha256sum /home/ubuntu/.codex/config.toml | awk '{print $1}')"
        printf 'CODEX_CATALOG_SHA=%s\n' "$(sha256sum /home/ubuntu/.codex/models.json | awk '{print $1}')"
        if codex debug models > /tmp/codex-debug.json; then
          printf 'CODEX_DEBUG_BEGIN\n'
          cat /tmp/codex-debug.json
        else
          echo "CODEX_DEBUG_FAILED"
          exit 3
        fi
YAML
            ;;
        dsh_mount_check)
            cat >> "$scen/compose.override.yml" <<'YAML'
    entrypoint:
      - /bin/sh
      - -c
    command:
      - |
        if [ -L /home/ubuntu/.dsh ]; then
          echo "DSH_MOUNT_IS_SYMLINK"
          exit 42
        fi
        if [ ! -d /home/ubuntu/.dsh ]; then
          echo "DSH_MOUNT_NOT_DIR"
          exit 43
        fi
        exec /usr/local/bin/runtime-manager render-config
YAML
            ;;
        *)
            echo "FAIL: unknown override mode: $mode" >&2
            exit 1
            ;;
    esac

    cat >> "$scen/compose.override.yml" <<YAML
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
YAML
    if [ "$claude_ro" = "1" ]; then
        cat >> "$scen/compose.override.yml" <<'YAML'
        read_only: true
YAML
    fi
    cat >> "$scen/compose.override.yml" <<YAML
      - type: bind
        source: "${scen}/home/.codex"
        target: "/home/ubuntu/.codex"
      - type: bind
        source: "${dsh_source}"
        target: "/home/ubuntu/.dsh"
YAML
    if [ "$claude_json_ro" = "1" ]; then
        cat >> "$scen/compose.override.yml" <<YAML
      - type: bind
        source: "${scen}/home/.claude.json"
        target: "/home/ubuntu/.claude.json"
        read_only: true
YAML
    fi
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

assert_container_ok() {
    local scen="$1" project="$2" container="$3" log="$4" label="$5"
    assert_eq "$label Compose run exits 0" "0" "$RUN_UP_RC"
    assert_eq "$label container exit code is 0" "0" "$RUN_EXIT_CODE"
    assert_eq "$label container stopped" "exited" "$RUN_STATUS"
    assert_eq "$label container logs readable" "0" "$RUN_LOG_RC"
    local port_label
    port_label="$(docker inspect -f '{{index .Config.Labels "com.docker.compose.project"}}' "$container" 2>/dev/null || true)"
    assert_eq "$label container uses its own Compose project" "$project" "$port_label"
    local sources
    sources="$(docker inspect -f '{{range .Mounts}}{{.Source}}{{"\n"}}{{end}}' "$container" 2>/dev/null || true)"
    local source ok=1
    if [ -z "$sources" ]; then
        ok=0
    else
        while IFS= read -r source; do
            [ -n "$source" ] || continue
            case "$source" in
                "$TMP"/*) ;;
                *) ok=0 ;;
            esac
        done <<<"$sources"
    fi
    if [ "$ok" = "1" ]; then
        pass "$label all bind mounts come from the temporary tree"
    else
        fail "$label all bind mounts come from the temporary tree"
    fi
    if [ -f "$log" ]; then
        pass "$label container log exists"
    else
        fail "$label container log exists"
    fi
    assert_true "$label log contains no fake credentials" log_has_no_secret "$log"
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

dsh_profile_rendered() {
    local patch="$1"
    file_contains "$patch" "baseURL: $GATEWAY_URL" || return 1
    file_contains "$patch" "model: $DEFAULT_MODEL" || return 1
    file_lacks "$patch" "https://old.example" || return 1
    return 0
}

copy_claude_user_config() {
    local container="$1" dest="$2" label="$3"
    if docker cp "$container:/home/ubuntu/.claude.json" "$dest" >/dev/null 2>&1; then
        pass "$label Claude user config copied from container"
        return 0
    fi
    fail "$label Claude user config copied from container"
    return 1
}

codex_debug_has_default_model() {
    local log="$1"
    python3 - "$log" "$DEFAULT_MODEL" <<'PY'
import json
import sys

try:
    text = open(sys.argv[1], "r", encoding="utf-8", errors="replace").read()
except OSError:
    sys.exit(1)
marker = "CODEX_DEBUG_BEGIN\n"
index = text.find(marker)
if index < 0:
    sys.exit(1)
payload = text[index + len(marker):].strip()
if not payload:
    sys.exit(1)
try:
    data = json.loads(payload)
except Exception:
    sys.exit(1)
models = data.get("models") if isinstance(data, dict) else None
if not isinstance(models, list):
    sys.exit(1)
sys.exit(0 if any(isinstance(m, dict) and m.get("slug") == sys.argv[2] for m in models) else 1)
PY
}

run_real_scenario() {
    local scen="$SCEN_REAL"
    local project="$PROJECT_REAL"
    local container="$CONTAINER_REAL"
    local dsh_patch="$scen/home/.dsh/profiles/multica/cordis.patch.yml"
    local global_patch="$scen/home/.dsh/cordis.patch.yml"
    local log1="$scen/container-first.log"
    local log2="$scen/container-second.log"

    SCOPE="setup"
    make_fixture_home "$scen"
    write_override "$scen" "$project" "$container" render "$scen/home/.dsh" 0 0

    SCOPE="real"
    assert_true "host DSH directory is a real directory" test -d "$scen/home/.dsh"
    if [ ! -L "$scen/home/.dsh" ] && [ ! -L "$scen/home/.codex" ] && [ ! -L "$scen/home/.claude" ]; then
        pass "host tool directories are real directories"
    else
        fail "host tool directories are real directories"
    fi
    local snap_before
    snap_before="$(snapshot "home=$scen/home")"

    run_container "$scen" "$project" "$container" "$log1"
    assert_container_ok "$scen" "$project" "$container" "$log1" "first"
    assert_true "first run reports DSH update" file_contains "$log1" "[magpie] updated dsh configuration"
    assert_true "first run reports Codex update" file_contains "$log1" "[magpie] updated Codex configuration"
    assert_true "first run reports Claude update" file_contains "$log1" "[magpie] updated Claude Code configuration"
    assert_true "DSH profile has new gateway base URL and default model" dsh_profile_rendered "$dsh_patch"
    assert_true "DSH global patch was created" test -f "$global_patch"
    assert_true "Codex config rendered with gateway base_url and MCP endpoints" codex_config_rendered "$scen/home/.codex/config.toml"
    assert_true "Claude settings rendered with gateway URL and default model" claude_settings_rendered "$scen/home/.claude/settings.json"
    local claude_first="$scen/claude-user-first.json"
    if copy_claude_user_config "$container" "$claude_first" "first"; then
        assert_true "Claude user config rendered with four Magpie MCP endpoints" claude_user_config_rendered "$claude_first"
    fi
    local snap_after_first
    snap_after_first="$(snapshot "home=$scen/home")"
    assert_snapshot_diff "first run changed all rendered tool files" "$snap_before" "$snap_after_first"

    local first_finished
    first_finished="$(docker inspect -f '{{.State.FinishedAt}}' "$container" 2>/dev/null || true)"
    sleep 1
    run_container "$scen" "$project" "$container" "$log2" "$first_finished"
    assert_container_ok "$scen" "$project" "$container" "$log2" "second"
    local snap_after_second
    snap_after_second="$(snapshot "home=$scen/home")"
    assert_snapshot_eq "second run leaves all tool files byte- and mtime-identical" "$snap_after_first" "$snap_after_second"
    assert_true "second run reports no render updates" no_render_updates "$log2"
    assert_true "second run does not report a codex debug failure" file_not_matches_ci "$log2" "CODEX_DEBUG_FAILED"
    local claude_second="$scen/claude-user-second.json"
    if copy_claude_user_config "$container" "$claude_second" "second"; then
        assert_eq "second run leaves Claude user config bytes unchanged" "$(file_sha "$claude_first")" "$(file_sha "$claude_second")"
    fi
}

run_codex_symlink_scenario() {
    local scen="$SCEN_CODEX_LINK"
    local project="$PROJECT_CODEX_LINK"
    local container="$CONTAINER_CODEX_LINK"
    local target="$scen/home/.codex/config.target.toml"
    local link="$scen/home/.codex/config.toml"
    local log="$scen/container.log"

    SCOPE="setup"
    make_fixture_home "$scen"
    mv "$link" "$target"
    ln -s config.target.toml "$link"
    write_override "$scen" "$project" "$container" render "$scen/home/.dsh" 0 0

    local target_sha target_mtime link_before
    target_sha="$(file_sha "$target")"
    target_mtime="$(file_mtime_ns "$target")"
    link_before="$(link_state "$link")"

    SCOPE="codex-link"
    run_container "$scen" "$project" "$container" "$log"
    assert_container_ok "$scen" "$project" "$container" "$log" "symlinked config.toml"
    assert_true "Codex symlink emits a warning" file_matches_ci "$log" "warning:.*Codex|Codex.*warning"
    assert_true "Codex symlink warning names the skip and link" file_matches_ci "$log" "skipping Codex.*symlink|symlink.*skipping Codex"
    assert_true "Codex did not report an update" file_lacks "$log" "[magpie] updated Codex configuration"
    assert_eq "Codex symlink target bytes unchanged" "$target_sha" "$(file_sha "$target")"
    assert_eq "Codex symlink target mtime unchanged" "$target_mtime" "$(file_mtime_ns "$target")"
    assert_eq "Codex symlink itself unchanged" "$link_before" "$(link_state "$link")"
    assert_true "DSH still renders when Codex is skipped" dsh_profile_rendered "$scen/home/.dsh/profiles/multica/cordis.patch.yml"
    assert_true "Claude still renders when Codex is skipped" claude_settings_rendered "$scen/home/.claude/settings.json"
    local claude_copy="$scen/claude-user.json"
    if copy_claude_user_config "$container" "$claude_copy" "codex symlink"; then
        assert_true "Claude user config rendered when Codex is skipped" claude_user_config_rendered "$claude_copy"
    fi
}

run_claude_symlink_scenario() {
    local scen="$SCEN_CLAUDE_LINK"
    local project="$PROJECT_CLAUDE_LINK"
    local container="$CONTAINER_CLAUDE_LINK"
    local target="$scen/home/.claude/settings.target.json"
    local link="$scen/home/.claude/settings.json"
    local log="$scen/container.log"

    SCOPE="setup"
    make_fixture_home "$scen"
    mv "$link" "$target"
    ln -s settings.target.json "$link"
    write_override "$scen" "$project" "$container" render "$scen/home/.dsh" 0 0

    local target_sha target_mtime link_before
    target_sha="$(file_sha "$target")"
    target_mtime="$(file_mtime_ns "$target")"
    link_before="$(link_state "$link")"

    SCOPE="claude-link"
    run_container "$scen" "$project" "$container" "$log"
    assert_container_ok "$scen" "$project" "$container" "$log" "symlinked settings.json"
    assert_true "Claude symlink emits a warning" file_matches_ci "$log" "warning:.*Claude|Claude.*warning"
    assert_true "Claude symlink warning names the skip and link" file_matches_ci "$log" "skipping Claude Code.*symlink|symlink.*skipping Claude Code"
    assert_true "Claude did not report an update" file_lacks "$log" "[magpie] updated Claude Code configuration"
    assert_eq "Claude symlink target bytes unchanged" "$target_sha" "$(file_sha "$target")"
    assert_eq "Claude symlink target mtime unchanged" "$target_mtime" "$(file_mtime_ns "$target")"
    assert_eq "Claude symlink itself unchanged" "$link_before" "$(link_state "$link")"
    assert_true "DSH still renders when Claude is skipped" dsh_profile_rendered "$scen/home/.dsh/profiles/multica/cordis.patch.yml"
    assert_true "Codex still renders when Claude is skipped" codex_config_rendered "$scen/home/.codex/config.toml"
    assert_true "Codex catalog still present when Claude is skipped" test -f "$scen/home/.codex/models.json"
}

run_dsh_profile_symlink_scenario() {
    local scen="$SCEN_DSH_LINK"
    local project="$PROJECT_DSH_LINK"
    local container="$CONTAINER_DSH_LINK"
    local target_dir="$scen/home/.dsh/linked-profile-target"
    local link="$scen/home/.dsh/profiles/linked-profile"
    local target_patch="$target_dir/cordis.patch.yml"
    local target_pkg="$target_dir/package.json"
    local profile_patch="$scen/home/.dsh/profiles/multica/cordis.patch.yml"
    local global_patch="$scen/home/.dsh/cordis.patch.yml"
    local log="$scen/container.log"

    SCOPE="setup"
    make_fixture_home "$scen"
    cat >> "$profile_patch" <<'YAML'
- insert:
    - id: mcp-magpie-hub
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-hub
        transport: streamable-http
        url: https://old.example/mcp/magpie/hub
YAML
    cat > "$global_patch" <<'YAML'
# global comment stays: keep me
- insert:
    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
YAML
    mkdir -p "$target_dir"
    cat > "$target_pkg" <<'JSON'
{"name": "linked-profile", "dsh": {"profile": {"bundles": ["@deepseek-ai/dsh-base"]}}}
JSON
    cat > "$target_patch" <<'YAML'
# linked profile target: keep untouched
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/linked-model
            contextWindow: 4096
- id: agent-default-model
  config:
    provider: magpie
    model: old-linked-model
- insert:
    - id: mcp-magpie-vision
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-vision
        transport: streamable-http
        url: https://old.example/mcp/magpie/vision
YAML
    ln -s ../linked-profile-target "$link"
    chmod -R a+rwX "$scen/home"
    write_override "$scen" "$project" "$container" render "$scen/home/.dsh" 0 0

    local patch_sha patch_mtime pkg_sha pkg_mtime link_before
    patch_sha="$(file_sha "$target_patch")"
    patch_mtime="$(file_mtime_ns "$target_patch")"
    pkg_sha="$(file_sha "$target_pkg")"
    pkg_mtime="$(file_mtime_ns "$target_pkg")"
    link_before="$(link_state "$link")"

    SCOPE="dsh-profile-link"
    run_container "$scen" "$project" "$container" "$log"
    assert_container_ok "$scen" "$project" "$container" "$log" "symlinked DSH profile directory"
    assert_true "DSH profile symlink emits a warning" file_matches_ci "$log" "warning:.*DSH|DSH.*warning"
    assert_true "DSH profile warning names the profile skip and link" file_matches_ci "$log" "skipping DSH profile.*symlink|symlink.*skipping DSH profile"
    assert_true "DSH profile symlink warning names linked-profile" file_contains "$log" "linked-profile"
    assert_eq "DSH symlink target patch bytes unchanged" "$patch_sha" "$(file_sha "$target_patch")"
    assert_eq "DSH symlink target patch mtime unchanged" "$patch_mtime" "$(file_mtime_ns "$target_patch")"
    assert_eq "DSH symlink target package.json bytes unchanged" "$pkg_sha" "$(file_sha "$target_pkg")"
    assert_eq "DSH symlink target package.json mtime unchanged" "$pkg_mtime" "$(file_mtime_ns "$target_pkg")"
    assert_eq "DSH profile symlink itself unchanged" "$link_before" "$(link_state "$link")"
    assert_true "writable multica profile still renders" dsh_profile_rendered "$scen/home/.dsh/profiles/multica/cordis.patch.yml"
    assert_true "Codex still renders when a DSH profile is skipped" codex_config_rendered "$scen/home/.codex/config.toml"
    assert_true "Claude still renders when a DSH profile is skipped" claude_settings_rendered "$scen/home/.claude/settings.json"
    assert_eq "DSH profile symlink warning appears once" "1" "$(count_file_lines "$log" "skipping DSH profile")"
    assert_true "DSH profile symlink warning explains paused global MCP supplementation" file_contains "$log" "本轮暂停向全局补丁补齐 MCP 缺项"
    assert_true "DSH profile symlink warning explains how to recover" file_contains "$log" "真实目录"
    assert_true "DSH profile updates existing magpie-hub MCP endpoint" dsh_mcp_endpoint_matches "$profile_patch" "mcp-magpie-hub" "$GATEWAY_URL/mcp/magpie/hub"
    assert_true "DSH global patch updates existing magpie-web-search MCP endpoint" dsh_mcp_endpoint_matches "$global_patch" "mcp-magpie-web-search" "$GATEWAY_URL/mcp/magpie/web-search"
    assert_true "link-only magpie-vision MCP is not supplemented into global patch" dsh_mcp_item_missing "$global_patch" "mcp-magpie-vision"
    assert_true "missing magpie-image-gen MCP is not supplemented into global patch" dsh_mcp_item_missing "$global_patch" "mcp-magpie-image-gen"
    assert_true "profile magpie-hub MCP is not duplicated into global patch" dsh_mcp_item_missing "$global_patch" "mcp-magpie-hub"

    local snap_after_first
    snap_after_first="$(snapshot "dsh=$scen/home/.dsh")"
    local first_finished
    first_finished="$(docker inspect -f '{{.State.FinishedAt}}' "$container" 2>/dev/null || true)"
    sleep 1
    local log2="$scen/container-second.log"
    run_container "$scen" "$project" "$container" "$log2" "$first_finished"
    assert_container_ok "$scen" "$project" "$container" "$log2" "second symlinked DSH profile directory"
    assert_true "second run still reports DSH profile symlink warning" file_contains "$log2" "linked-profile"
    assert_eq "second run reports DSH profile symlink warning once" "1" "$(count_file_lines "$log2" "skipping DSH profile")"
    assert_true "second run reports no render updates" no_render_updates "$log2"
    local snap_after_second
    snap_after_second="$(snapshot "dsh=$scen/home/.dsh")"
    assert_snapshot_eq "second run leaves all DSH files byte- and mtime-identical" "$snap_after_first" "$snap_after_second"
}

run_host_symlink_source_scenario() {
    local scen="$SCEN_HOST_LINK"
    local project="$PROJECT_HOST_LINK"
    local container="$CONTAINER_HOST_LINK"
    local real_dsh="$scen/dsh-real"
    local host_link="$scen/home/.dsh"
    local log="$scen/container.log"

    SCOPE="setup"
    make_fixture_home "$scen"
    mv "$host_link" "$real_dsh"
    ln -s ../dsh-real "$host_link"
    write_override "$scen" "$project" "$container" dsh_mount_check "$host_link" 0 0

    local link_before
    link_before="$(link_state "$host_link")"

    SCOPE="host-link"
    run_container "$scen" "$project" "$container" "$log"
    assert_container_ok "$scen" "$project" "$container" "$log" "host symlink mount source"
    assert_true "container sees a real directory, not a symlink" file_not_matches_ci "$log" "DSH_MOUNT_IS_SYMLINK|DSH_MOUNT_NOT_DIR"
    assert_true "normal render emits no symlink warning" file_not_matches_ci "$log" "warning:|symlink"
    assert_true "DSH renders through the host symlink source" dsh_profile_rendered "$real_dsh/profiles/multica/cordis.patch.yml"
    assert_true "DSH global patch created through the host symlink source" test -f "$real_dsh/cordis.patch.yml"
    assert_true "Codex renders in host symlink source scenario" codex_config_rendered "$scen/home/.codex/config.toml"
    assert_true "Claude renders in host symlink source scenario" claude_settings_rendered "$scen/home/.claude/settings.json"
    assert_eq "host mount source symlink itself unchanged" "$link_before" "$(link_state "$host_link")"
}

run_claude_readonly_scenario() {
    local scen="$SCEN_CLAUDE_RO"
    local project="$PROJECT_CLAUDE_RO"
    local container="$CONTAINER_CLAUDE_RO"
    local settings="$scen/home/.claude/settings.json"
    local user_config="$scen/home/.claude.json"
    local log="$scen/container.log"

    SCOPE="setup"
    make_fixture_home "$scen"
    cat > "$user_config" <<'JSON'
{
  "mcpServers": {
    "user-mcp": {"type": "stdio", "command": "user-mcp"}
  },
  "projects": {"/workspace": {"allowedTools": []}}
}
JSON
    chmod a+r "$user_config"
    write_override "$scen" "$project" "$container" render "$scen/home/.dsh" 1 1

    local settings_sha settings_mtime user_sha user_mtime
    settings_sha="$(file_sha "$settings")"
    settings_mtime="$(file_mtime_ns "$settings")"
    user_sha="$(file_sha "$user_config")"
    user_mtime="$(file_mtime_ns "$user_config")"

    SCOPE="claude-ro"
    run_container "$scen" "$project" "$container" "$log"
    assert_container_ok "$scen" "$project" "$container" "$log" "read-only Claude directory"
    assert_true "read-only Claude directory emits a warning" file_matches_ci "$log" "warning:"
    assert_true "Claude warning names a file and a read-only failure" file_matches_ci "$log" "(settings\\.json|Claude).*(read-only|readonly|permission)|(read-only|readonly|permission).*(settings\\.json|Claude)"
    assert_true "Claude did not report an update" file_lacks "$log" "[magpie] updated Claude Code configuration"
    assert_eq "Claude settings.json bytes unchanged" "$settings_sha" "$(file_sha "$settings")"
    assert_eq "Claude settings.json mtime unchanged" "$settings_mtime" "$(file_mtime_ns "$settings")"
    assert_eq "Claude .claude.json bytes unchanged" "$user_sha" "$(file_sha "$user_config")"
    assert_eq "Claude .claude.json mtime unchanged" "$user_mtime" "$(file_mtime_ns "$user_config")"
    assert_true "DSH still renders with read-only Claude directory" dsh_profile_rendered "$scen/home/.dsh/profiles/multica/cordis.patch.yml"
    assert_true "Codex still renders with read-only Claude directory" codex_config_rendered "$scen/home/.codex/config.toml"
}

run_empty_codex_scenario() {
    local scen="$SCEN_EMPTY_CODEX"
    local project="$PROJECT_EMPTY_CODEX"
    local container="$CONTAINER_EMPTY_CODEX"
    local cfg="$scen/home/.codex/config.toml"
    local catalog="$scen/home/.codex/models.json"
    local log1="$scen/container-first.log"
    local log2="$scen/container-second.log"

    SCOPE="setup"
    make_fixture_home "$scen"
    rm -f "$cfg" "$catalog"
    if [ -d "$scen/home/.codex" ] && [ -z "$(ls -A "$scen/home/.codex")" ]; then
        pass "Codex config directory starts empty"
    else
        fail "Codex config directory starts empty"
        return
    fi
    write_override "$scen" "$project" "$container" render_and_models "$scen/home/.dsh" 0 0

    SCOPE="empty-codex"
    run_container "$scen" "$project" "$container" "$log1"
    assert_container_ok "$scen" "$project" "$container" "$log1" "first empty Codex run"
    assert_true "first run reports Codex update" file_contains "$log1" "[magpie] updated Codex configuration"
    assert_true "first run does not report a codex debug failure" file_not_matches_ci "$log1" "CODEX_DEBUG_FAILED"
    assert_true "first run creates config.toml" test -f "$cfg"
    assert_true "first run creates models.json" test -f "$catalog"
    assert_true "generated config.toml sets default model (checked in container)" file_contains "$log1" "CODEX_CONFIG_MODEL_OK"
    assert_true "generated config.toml points at the gateway (checked in container)" file_contains "$log1" "CODEX_CONFIG_BASE_URL_OK"
    assert_true "generated catalog contains default model (checked in container)" file_contains "$log1" "CODEX_CATALOG_MODEL_OK"
    assert_true "codex debug models reports default model after first render" codex_debug_has_default_model "$log1"
    local cfg_sha cfg_mtime catalog_sha catalog_mtime
    cfg_sha="$(log_sha_value "$log1" CODEX_CONFIG_SHA)"
    cfg_mtime="$(file_mtime_ns "$cfg")"
    catalog_sha="$(log_sha_value "$log1" CODEX_CATALOG_SHA)"
    catalog_mtime="$(file_mtime_ns "$catalog")"

    local first_finished
    first_finished="$(docker inspect -f '{{.State.FinishedAt}}' "$container" 2>/dev/null || true)"
    sleep 1
    run_container "$scen" "$project" "$container" "$log2" "$first_finished"
    assert_container_ok "$scen" "$project" "$container" "$log2" "second empty Codex run"
    assert_true "second run reports no render updates" no_render_updates "$log2"
    assert_true "second run does not report a codex debug failure" file_not_matches_ci "$log2" "CODEX_DEBUG_FAILED"
    assert_true "codex debug models still reports default model" codex_debug_has_default_model "$log2"
    assert_eq "config.toml bytes unchanged on second render (in container)" "$cfg_sha" "$(log_sha_value "$log2" CODEX_CONFIG_SHA)"
    assert_eq "config.toml mtime unchanged on second render" "$cfg_mtime" "$(file_mtime_ns "$cfg")"
    assert_eq "models.json bytes unchanged on second render (in container)" "$catalog_sha" "$(log_sha_value "$log2" CODEX_CATALOG_SHA)"
    assert_eq "models.json mtime unchanged on second render" "$catalog_mtime" "$(file_mtime_ns "$catalog")"
}

run_tmpdir_failure_control() {
    SCOPE="self-test"
    local missing_tmpdir="$TMP/nonexistent-tmpdir"
    local out="$TMP/tmpdir-failure.log"
    local rc=0
    TMPDIR="$missing_tmpdir" "$ROOT/tests/e2e-dsh-tools.sh" --self-test >"$out" 2>&1 || rc=$?
    if [ "$rc" -ne 0 ]; then
        pass "temporary root creation failure exits nonzero"
    else
        fail "temporary root creation failure exits nonzero"
    fi
    if grep -Fq "FAIL: could not create temporary directory" "$out"; then
        pass "temporary root creation failure prints the FAIL diagnostic"
    else
        fail "temporary root creation failure prints the FAIL diagnostic"
    fi
    if [ ! -e /self-test-bin/docker ] && ! grep -Fq "PASS: [self-test]" "$out"; then
        pass "temporary root creation failure does not install or run the self-test helper"
    else
        fail "temporary root creation failure does not install or run the self-test helper"
    fi
    if [ ! -e /empty.env ]; then
        pass "temporary root creation failure does not write /empty.env"
    else
        fail "temporary root creation failure does not write /empty.env"
    fi
    if [ ! -e /snapshot.py ]; then
        pass "temporary root creation failure does not write /snapshot.py"
    else
        fail "temporary root creation failure does not write /snapshot.py"
    fi
    if [ ! -e /self-test-evidence ]; then
        pass "temporary root creation failure does not write /self-test-evidence"
    else
        fail "temporary root creation failure does not write /self-test-evidence"
    fi
    if [ ! -e /self-test-bin ]; then
        pass "temporary root creation failure does not create /self-test-bin"
    else
        fail "temporary root creation failure does not create /self-test-bin"
    fi
}

run_helper_negative_controls() {
    SCOPE="self-test"
    local evidence="$TMP/self-test-evidence"
    mkdir -p "$evidence/open" "$evidence/root/open"
    printf 'control\n' > "$evidence/root/open/file.txt"

    # A snapshot root that is not a directory must fail explicitly rather than
    # yielding an empty snapshot.
    : > "$evidence/not-a-directory"
    local out rc=0
    out="$(snapshot "root=$evidence/not-a-directory")" || rc=$?
    assert_true "snapshot rejects a non-directory root with nonzero status" test "$rc" -ne 0
    case "$out" in
        ERROR:snapshot-failed:*) pass "snapshot reports a non-directory root as an explicit error" ;;
        *) fail "snapshot reports a non-directory root as an explicit error" "got: $out" ;;
    esac
    if ! snapshot_values_usable "$out" "{}"; then
        pass "unavailable snapshot values are rejected before comparison"
    else
        fail "unavailable snapshot values are rejected before comparison"
    fi
    if ! snapshot_values_usable "" ""; then
        pass "empty snapshot values are rejected before comparison"
    else
        fail "empty snapshot values are rejected before comparison"
    fi

    # Unreadable subdirectories must not be silently skipped by os.walk.
    if [ "$(id -u)" != "0" ]; then
        mkdir -p "$evidence/root/blocked"
        printf 'secret\n' > "$evidence/root/blocked/file.txt"
        chmod 000 "$evidence/root/blocked"
        rc=0
        out="$(snapshot "root=$evidence/root")" || rc=$?
        chmod 700 "$evidence/root/blocked"
        assert_true "snapshot fails on an unreadable subdirectory traversal" test "$rc" -ne 0
        case "$out" in
            ERROR:snapshot-failed:*) pass "unreadable traversal produces an explicit snapshot error" ;;
            *) fail "unreadable traversal produces an explicit snapshot error" "got: $out" ;;
        esac
    fi

    # A cleanup helper failure must be reported and returned, not swallowed.
    local stub="$TMP/self-test-bin"
    mkdir -p "$stub"
    cat > "$stub/docker" <<'SH'
#!/bin/sh
exit 1
SH
    chmod +x "$stub/docker"
    local fake_scen="$TMP/self-test-cleanup-project"
    mkdir -p "$fake_scen/project"
    : > "$fake_scen/compose.override.yml"
    rc=0
    out="$(PATH="$stub:$PATH" cleanup_project "$fake_scen" "fake-project" "fake-container" 2>&1)" || rc=$?
    assert_true "cleanup_project returns nonzero when Compose down fails" test "$rc" -ne 0
    case "$out" in
        *"cleanup helper failed"*"fake-project"*) pass "cleanup_project reports the failed Compose project" ;;
        *) fail "cleanup_project reports the failed Compose project" "got: $out" ;;
    esac

    # Residual temporary trees must be reported with their path and return
    # nonzero; E2E_KEEP_TMP=1 must report retention accurately.
    local parent="$TMP/self-test-cleanup-parent"
    local residual="$parent/residual"
    mkdir -p "$residual"
    printf 'leftover\n' > "$residual/file"
    chmod 500 "$parent"
    rc=0
    out="$(handle_tmp_cleanup "$residual" 0 2>&1)" || rc=$?
    if [ "$(id -u)" != "0" ]; then
        assert_true "cleanup failure returns nonzero for a residual path" test "$rc" -ne 0
        case "$out" in
            *"$residual"*) pass "cleanup failure reports the residual path" ;;
            *) fail "cleanup failure reports the residual path" "got: $out" ;;
        esac
    else
        pass "cleanup failure residual-path control is covered on non-root hosts"
    fi
    chmod 700 "$parent" 2>/dev/null || true
    rm -rf "$parent" 2>/dev/null || true

    local kept="$TMP/self-test-kept"
    mkdir -p "$kept"
    rc=0
    out="$(handle_tmp_cleanup "$kept" 1 2>&1)" || rc=$?
    assert_eq "E2E_KEEP_TMP=1 reports success" "0" "$rc"
    case "$out" in
        "kept temporary directory: $kept") pass "E2E_KEEP_TMP=1 reports the retained path" ;;
        *) fail "E2E_KEEP_TMP=1 reports the retained path" "got: $out" ;;
    esac
    if [ -d "$kept" ]; then
        pass "E2E_KEEP_TMP=1 leaves the retained path in place"
    else
        fail "E2E_KEEP_TMP=1 leaves the retained path in place"
    fi
    rm -rf "$kept" 2>/dev/null || true
}

if [ "$SELF_TEST" = "1" ]; then
    run_tmpdir_failure_control
    run_helper_negative_controls
    printf '\nSUMMARY: %d passed, %d failed\n' "$PASS_COUNT" "$FAIL_COUNT"
    if [ "$FAIL_COUNT" -ne 0 ]; then
        exit 1
    fi
    exit 0
fi

SCOPE="gateway"
start_gateway

run_real_scenario
run_codex_symlink_scenario
run_claude_symlink_scenario
run_dsh_profile_symlink_scenario
run_host_symlink_source_scenario
run_claude_readonly_scenario
run_empty_codex_scenario

SCOPE="cleanup"
stop_gateway
if cleanup_all_projects; then
    pass "cleanup helpers stop and remove all test projects"
else
    fail "cleanup helpers stop and remove all test projects" "see cleanup diagnostics above"
fi
assert_true "no real-scenario containers remain" test -z "$(docker ps -aq --filter "label=com.docker.compose.project=$PROJECT_REAL" 2>/dev/null)"
assert_true "no codex-link containers remain" test -z "$(docker ps -aq --filter "label=com.docker.compose.project=$PROJECT_CODEX_LINK" 2>/dev/null)"
assert_true "no claude-link containers remain" test -z "$(docker ps -aq --filter "label=com.docker.compose.project=$PROJECT_CLAUDE_LINK" 2>/dev/null)"
assert_true "no dsh-link containers remain" test -z "$(docker ps -aq --filter "label=com.docker.compose.project=$PROJECT_DSH_LINK" 2>/dev/null)"
assert_true "no host-link containers remain" test -z "$(docker ps -aq --filter "label=com.docker.compose.project=$PROJECT_HOST_LINK" 2>/dev/null)"
assert_true "no claude-ro containers remain" test -z "$(docker ps -aq --filter "label=com.docker.compose.project=$PROJECT_CLAUDE_RO" 2>/dev/null)"
assert_true "no empty-codex containers remain" test -z "$(docker ps -aq --filter "label=com.docker.compose.project=$PROJECT_EMPTY_CODEX" 2>/dev/null)"
assert_true "gateway request log records method and path only" gateway_log_method_path_only "$TMP/gateway.log"
assert_true "gateway request log does not contain credential values" log_has_no_secret "$TMP/gateway.log"

printf '\nSUMMARY: %d passed, %d failed\n' "$PASS_COUNT" "$FAIL_COUNT"
if [ "$FAIL_COUNT" -ne 0 ]; then
    printf 'FAIL: e2e-dsh-tools\n'
    exit 1
fi
printf 'PASS: e2e-dsh-tools\n'
exit 0
