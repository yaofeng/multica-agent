#!/usr/bin/env bash
#
# End-to-end Compose checks for Milestone 2 Segment A (Web admin entry, local
# HTTPS certificate, login/session/CSRF/Host protections, state store failure
# handling and overview).
#
# All mounts come from a fresh temporary tree; the host's real ~/.claude,
# ~/.codex, ~/.dsh and ~/workspace are never mounted. The product
# docker-compose.yml is never modified: Web mode layers docker-compose.web.yml
# plus a temporary override that also makes the published address configurable
# (default 127.0.0.1).
#
# Inherited-token isolation: the fixture mounts a synthetic `multica_pat`
# only to prove web-init and restarts preserve it byte-for-byte. The runtime
# container points MULTICA_TOKEN_FILE at a nonexistent container path, so it
# has no inherited token and cannot attempt a login (including any remote
# call to the default https://multica.ai). MULTICA_SERVER_URL,
# MULTICA_CLI_PATH and MULTICA_WEB_ALLOWED_TARGETS are fixed/empty in the
# override so host environment values cannot leak through Compose interpolation.
#
# Fixture ownership (works when the host test user is not uid 1000):
#   The runtime and web-init services run as image user ubuntu (uid 1000).
#   A disposable root container chowns the fixture's Web directories to
#   1000:1000 and sets them to 0700 before init; generated files are therefore
#   owned by 1000:1000 with mode 0600, exactly like production. On a host whose
#   test user is not 1000, content reads and byte comparisons run in a
#   disposable same-image container (mounted read-only) instead of the host.
#   The host only stats parent-visible directory entries. A disposable
#   same-image uid 1000 helper mounts only the deployment's password directory
#   (or that deployment's backup directory), and its stdout is piped directly
#   into curl's stdin (`password@-`); the password never enters argv, host
#   variables, logs or attachments. Read failures are explicit FAILs; cleanup
#   is limited to the temporary test tree.
#
# Scenarios:
#   - Non-Web `docker compose config --format json` has no ports, secrets, Web
#     env or Web mount source/target pairs; a deliberately added Web mount is
#     rejected by the resolved-config validator.
#   - First start: empty directories (ignoring optional multica_pat), Compose
#     web-init service fills credentials, certificate and state key; state.json
#     v1 and serve start afterwards.
#   - Login page / static JS verification states, wrong password, peer-address
#     rate limit (fixed 5 per minute; spoofed forwarding headers ignored),
#     recovery after 429 by recreating the service, CSRF rotation, cookie
#     attributes and authenticated overview.
#   - Host mismatch returns 421; loopback host with a different host port is
#     accepted; cross-origin login/logout writes return 403; logout destroys
#     the session and returns to verification.
#   - Recreate preserves certificate/password/digest/master and invalidates
#     in-memory sessions; second web-init changes no bytes or mtimes.
#   - Real Compose move cases: move the digest source out (listener disabled,
#     state bytes+mtime preserved; web-init fills only the missing digest),
#     move the certificate source out (listener disabled; partial cert/key pair
#     refuses init), move the master key source out (admin works, overview is
#     read-only with recovery priority, web-init refuses to re-key, state
#     bytes+mtime preserved), then restore.
#   - Credential recovery cases: digest-only with missing password (backup
#     password still verifies on the live service; plain web-init refuses and
#     preserves the digest; explicit rotation replaces both; timing before and
#     after restart), mismatched password/digest (refusal preserves both files,
#     rotation recovers), both missing on an initialized deployment (plain
#     web-init refuses automatic re-initialization, rotation recovers), and
#     preservation of certificate/key/master/state during every rotation.
#   - Wrong master key, corrupt snapshot and higher-version snapshot keep
#     state.json byte- and mtime-identical and render sanitized read-only
#     overview states without inherited/unconfigured fallback.
#   - Container logs and every web-init log never contain the password, digest,
#     master key or private key.
#
# Usage:
#   IMAGE=multica-runtime:<tag> tests/e2e-web-a.sh
#   tests/e2e-web-a.sh --self-test
#
# Environment:
#   IMAGE         REQUIRED already-built image tag (this script never builds)
#   WEB_BIND_ADDR published host address for the test fixture (default 127.0.0.1).
#                 Tests connect to this address while sending loopback Host/SNI.
#   WEB_PORT      host port (default: free ephemeral port on WEB_BIND_ADDR)
#   E2E_TIMEOUT   setup/cleanup bound in seconds (default 120)
#   E2E_KEEP_TMP  set to 1 to keep the temporary directory for debugging
#
# Requires Docker (daemon and compose plugin), Python 3, curl and coreutils
# timeout. --self-test runs only the hermetic cleanup helper negative controls
# without Docker or an image.
#
set -uo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
IMAGE="${IMAGE:-}"
WEB_BIND_ADDR="${WEB_BIND_ADDR:-127.0.0.1}"
WEB_PORT="${WEB_PORT:-}"
COMPOSE_FILE="$ROOT/docker-compose.yml"
WEB_COMPOSE_FILE="$ROOT/docker-compose.web.yml"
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
    if ! command -v curl >/dev/null 2>&1; then
        echo "FAIL: curl is required by this test" >&2
        exit 1
    fi
    if ! command -v timeout >/dev/null 2>&1; then
        echo "FAIL: coreutils timeout is required for bounded cleanup and container runs" >&2
        exit 1
    fi
    if ! docker image inspect "$IMAGE" >/dev/null 2>&1; then
        echo "FAIL: image $IMAGE not found; build it first or pass IMAGE=<tag> (this test never builds)" >&2
        exit 1
    fi
fi

if ! TMP="$(mktemp -d "${TMPDIR:-/tmp}/multica-e2e-web-a.XXXXXX")"; then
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
cat > "$TMP/check-nonweb-compose.py" <<'PYCHECK'
import json
import os
import sys

config_path, project_dir, home_dir, workspace_dir = sys.argv[1:5]


def bad(message):
    print(message, file=sys.stderr)
    sys.exit(1)


try:
    with open(config_path, "r", encoding="utf-8") as handle:
        data = json.load(handle)
except Exception as exc:
    bad("non-Web compose config is not valid JSON: " + str(exc))

services = data.get("services") if isinstance(data, dict) else None
if not isinstance(services, dict) or set(services) != {"runtime"}:
    bad("non-Web compose must define only the runtime service: " + repr(sorted(services) if isinstance(services, dict) else services))
runtime = services["runtime"]
if not isinstance(runtime, dict):
    bad("runtime service is not an object")
if runtime.get("ports"):
    bad("non-Web compose must not publish ports")
if data.get("secrets") or runtime.get("secrets"):
    bad("non-Web compose must not declare secrets")
environment = runtime.get("environment") or {}
if isinstance(environment, dict):
    env_names = set(environment)
elif isinstance(environment, list):
    env_names = {str(item).split("=", 1)[0] for item in environment}
else:
    env_names = set()
if any(name.startswith("MULTICA_WEB_") for name in env_names):
    bad("non-Web compose must not contain Web mode variables")

volumes = runtime.get("volumes")
if not isinstance(volumes, list):
    bad("non-Web runtime volumes are missing")

def norm(path):
    return os.path.normpath(os.path.abspath(path))

harness_target = "/home/ubuntu/.local/share/multica-harness"
expected = {
    "/workspace": norm(workspace_dir),
    "/home/ubuntu/.multica": norm(os.path.join(project_dir, "data", "multica")),
}
forbidden_sources = {
    norm(os.path.join(project_dir, "data", "web")),
    norm(os.path.join(project_dir, "data", "web-host")),
    norm(os.path.join(project_dir, "secrets", "web")),
    norm(os.path.join(project_dir, "secrets", "web-tls")),
}
forbidden_targets = {
    "/var/lib/multica-web", "/run/secrets", "/run/web-tls",
    "/host-web", "/host-secrets", "/host-tls", "/host-state",
}
seen = {}
for volume in volumes:
    if not isinstance(volume, dict):
        bad("volume entry is not an object: " + repr(volume))
    source = volume.get("source")
    target = volume.get("target")
    if not isinstance(source, str) or not isinstance(target, str):
        bad("volume entry lacks source or target: " + repr(volume))
    if target in seen:
        bad("duplicate mount target in non-Web compose: " + target)
    if target == harness_target:
        if not (source == "multica-harness" or source.endswith("_multica-harness") or source.endswith("-multica-harness")):
            bad("Harness state must use the named multica-harness volume: source=%s target=%s" % (source, target))
        seen[target] = "volume:multica-harness"
        continue
    resolved_source = norm(source)
    if resolved_source in forbidden_sources or target in forbidden_targets:
        bad("non-Web compose mounts a Web path: source=%s target=%s" % (resolved_source, target))
    seen[target] = resolved_source

if set(seen) - {harness_target} != set(expected) or {k: seen.get(k) for k in expected} != expected:
    bad("non-Web mount source/target pairs differ from the expected non-Web layout: " + repr(sorted(seen.items())))
if seen.get(harness_target) != "volume:multica-harness":
    bad("non-Web compose lacks the named multica-harness volume mount")
print("ok")
PYCHECK

RUN_ID="$(date +%Y%m%d%H%M%S)-$$"
PROJECT="multica-e2e-web-a-$RUN_ID"
PROJECT_DIR="$TMP/project"
HOME_DIR="$TMP/home"
WORKSPACE_DIR="$TMP/workspace"
WEB_DIR="$PROJECT_DIR/data/web"
WEB_HOST_DIR="$PROJECT_DIR/data/web-host"
SECRETS_WEB_DIR="$PROJECT_DIR/secrets/web"
TLS_DIR="$PROJECT_DIR/secrets/web-tls"
CERT_FILE="$TLS_DIR/admin.crt"
KEY_FILE="$TLS_DIR/admin.key"
PASSWORD_FILE="$WEB_HOST_DIR/admin-password.txt"
DIGEST_FILE="$SECRETS_WEB_DIR/web_admin_digest"
MASTER_FILE="$SECRETS_WEB_DIR/web_master"
STATE_FILE="$WEB_DIR/state.json"
MOVED_DIR="$TMP/moved"
PASSWORD_BACKUP_DIR="$TMP/password-backup"
BASE_OVERRIDE="$TMP/compose.override.yml"
OVERRIDE_FILE="$BASE_OVERRIDE"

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

assert_true() {
    local desc="$1"
    shift
    if "$@" >/dev/null 2>&1; then pass "$desc"; else fail "$desc"; fi
}

assert_false() {
    local desc="$1"
    shift
    if "$@" >/dev/null 2>&1; then fail "$desc"; else pass "$desc"; fi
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
    if [ "$expected" = "$actual" ]; then pass "$desc"; else fail "$desc" "expected: $expected; actual: $actual"; fi
}

assert_redirect_to_root() {
    # Never echo a Location header value: malformed redirects may carry a
    # password or session token. Report only whether it is exactly "/".
    local desc="$1" headers="$2" line="${3:-?}" location matches="no"
    location="$(header_value "$headers" "Location")"
    if [ "$location" = "/" ]; then
        matches="yes"
    fi
    if [ "$matches" = "yes" ]; then
        pass "$desc"
    else
        fail "$desc" "assertion at $(basename "$0"):$line; location_is_root=$matches"
    fi
}

assert_contains() {
    local desc="$1" needle="$2" file="$3"
    if [ -f "$file" ] && [ -r "$file" ] && grep -Fq -- "$needle" "$file"; then pass "$desc"; else fail "$desc" "missing: $needle in $file"; fi
}

assert_not_contains() {
    local desc="$1" needle="$2" file="$3"
    if [ -f "$file" ] && [ -r "$file" ] && ! grep -Fq -- "$needle" "$file"; then pass "$desc"; else fail "$desc" "unexpected: $needle in $file"; fi
}

assert_no_external_resource_requests() {
    local desc="$1" file="$2" found
    if [ ! -f "$file" ] || [ ! -r "$file" ]; then
        fail "$desc" "missing: $file"
        return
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

def main():
    parser = ExternalRequestParser()
    with open(sys.argv[1], encoding="utf-8", errors="replace") as handle:
        parser.feed(handle.read())
        parser.close()
    if parser.found:
        print("; ".join(parser.found))
        sys.exit(1)

main()
PY
)"; then
        pass "$desc"
    else
        fail "$desc" "external resource requests: ${found:-unknown}"
    fi
}

failure_detail() {
    # Print only the assertion location and a sanitized diagnostic summary;
    # never echo raw init/container logs into the acceptance output.
    local logfile="$1" line="$2" size="missing"
    if [ -f "$logfile" ]; then
        size="$(wc -c < "$logfile" 2>/dev/null | tr -d ' ')"
    fi
    printf 'assertion at %s:%s; diagnostic log withheld (%s, %s bytes)' "$(basename "$0")" "$line" "$logfile" "$size"
}

json_failure_summary() {
    # Summarize a failed JSON assertion by status code, byte count, absent
    # keys and field-level mismatches only. Never echo response bodies.
    local file="$1" code_file="$2" mode="$3" line="$4" expected_reason="${5:-}"
    local status="unknown" size="missing"
    if [ -f "$code_file" ]; then
        status="$(tr -d ' \r\n' < "$code_file" 2>/dev/null || true)"
        [ -n "$status" ] || status="unknown"
    fi
    if [ -f "$file" ]; then
        size="$(wc -c < "$file" 2>/dev/null | tr -d ' ')"
        [ -n "$size" ] || size="unknown"
    fi
    python3 - "$file" "$mode" "$(basename "$0")" "$line" "$status" "$size" "$expected_reason" <<'PY'
import json
import sys

path, mode, script, line, status, size, expected_reason = sys.argv[1:8]
prefix = "assertion at %s:%s; status=%s; bytes=%s" % (script, line, status, size)
try:
    raw = open(path, "rb").read()
except OSError:
    print(prefix + "; body=unreadable")
    sys.exit(0)
try:
    data = json.loads(raw)
except Exception as exc:
    print(prefix + "; json=invalid(%s)" % type(exc).__name__)
    sys.exit(0)
if not isinstance(data, dict):
    print(prefix + "; root_type=%s" % type(data).__name__)
    sys.exit(0)
if mode == "overview":
    missing = [key for key in [
        "hostname", "user", "workdir", "device", "profile",
        "default_workspace", "uptime", "state", "mounts", "clis",
    ] if key not in data]
    mismatches = []
    if data.get("hostname") != "multica-docker":
        mismatches.append("hostname")
    for key in ("user", "workdir", "device", "uptime"):
        if not data.get(key):
            mismatches.append(key)
    if data.get("profile") != "main":
        mismatches.append("profile")
    if data.get("default_workspace") != "":
        mismatches.append("default_workspace")
    state = data.get("state")
    if not isinstance(state, dict):
        mismatches.append("state.type")
    else:
        if state.get("status") != "ready":
            mismatches.append("state.status")
        if state.get("label") != "状态正常":
            mismatches.append("state.label")
    mounts = data.get("mounts")
    if not isinstance(mounts, list) or len(mounts) != 5:
        mismatches.append("mounts.count")
    clis = data.get("clis")
    if not isinstance(clis, list):
        mismatches.append("clis.type")
    else:
        if len(clis) != 4:
            mismatches.append("clis.count")
        names = [cli.get("name") if isinstance(cli, dict) else None for cli in clis]
        if names != ["multica", "claude", "codex", "dsh"]:
            mismatches.append("clis.names")
        if not all(isinstance(cli, dict) and cli.get("status") for cli in clis):
            mismatches.append("clis.status")
    print(prefix + "; missing_keys=%s; mismatches=%s" % (
        ",".join(missing) or "none", ",".join(mismatches) or "none"))
elif mode == "readonly":
    missing = []
    mismatches = []
    state = data.get("state")
    if not isinstance(state, dict):
        missing.append("state")
        mismatches.append("state.type")
    else:
        for key in ("status", "label", "priority", "primary_action", "reason", "message", "recovery"):
            if key not in state or not state.get(key):
                missing.append("state." + key)
        if state.get("status") != "read_only":
            mismatches.append("state.status")
        if state.get("label") != "状态只读待恢复":
            mismatches.append("state.label")
        if state.get("priority") != "需人工恢复":
            mismatches.append("state.priority")
        if state.get("primary_action") != "查看恢复步骤":
            mismatches.append("state.primary_action")
        if expected_reason and state.get("reason") != expected_reason:
            mismatches.append("state.reason")
    if "uptime" not in data or not data.get("uptime"):
        missing.append("uptime")
    print(prefix + "; missing_keys=%s; mismatches=%s" % (
        ",".join(missing) or "none", ",".join(mismatches) or "none"))
else:
    print(prefix + "; keys=%s" % ",".join(sorted(str(key) for key in data)))
PY
}

cookie_attribute_summary() {
    # Report only presence/missing attribute names; never echo cookie values.
    local headers="$1" cookie="$2" expected="$3" line attr missing=""
    line="$(grep -i "^set-cookie: ${cookie}=" "$headers" 2>/dev/null | head -n1 | tr -d '\r')"
    if [ -z "$line" ]; then
        printf 'present=no; missing=%s' "$expected"
        return
    fi
    for attr in $expected; do
        if ! printf '%s\n' "$line" | grep -Fq -- "$attr"; then
            missing="${missing:+$missing,}$attr"
        fi
    done
    printf 'present=yes; missing=%s' "${missing:-none}"
}


# ---------------------------------------------------------------------------
# Same-image container helpers (read-only project mount, image user 1000)
# ---------------------------------------------------------------------------
inspect_image() {
    # Run one command in the image as its default ubuntu uid 1000 user with
    # the temporary project mounted read-only at /inspect.
    timeout -k 5 30 docker run --rm --user 1000:1000 \
        -v "$PROJECT_DIR:/inspect:ro" "$IMAGE" "$@"
}

container_python() {
    inspect_image python3 -c "$@"
}

fixture_python() {
    # Same-image uid 1000 helper with the temporary test tree mounted read-only.
    timeout -k 5 30 docker run --rm --user 1000:1000 --entrypoint python3 \
        -v "$TMP:/fixture:ro" "$IMAGE" -c "$@"
}

password_read_stdout() {
    # Same-image uid 1000 disposable helper mounting only this deployment's
    # original-password directory read-only. Its stdout is piped directly into
    # a login client; the host shell never captures or logs the password.
    local password_dir="$1"
    timeout -k 5 30 docker run --rm --log-driver none --user 1000:1000 --entrypoint python3 \
        -v "$password_dir:/host-web:ro" "$IMAGE" -c '
import sys
try:
    raw = open("/host-web/admin-password.txt", "rb").read().strip()
except OSError:
    sys.exit(1)
if not raw:
    sys.exit(1)
sys.stdout.write(raw.decode("utf-8"))
' 2>/dev/null
}

password_format_check() {
    local password_dir="$1" out
    if ! out="$(timeout -k 5 30 docker run --rm --log-driver none --user 1000:1000 --entrypoint python3 \
        -v "$password_dir:/host-web:ro" "$IMAGE" -c '
import base64
try:
    raw = open("/host-web/admin-password.txt", "rb").read().strip()
    decoded = base64.b64decode(raw + b"=" * (-len(raw) % 4), altchars=b"-_", validate=True)
except Exception:
    print("bad")
    raise SystemExit(0)
print("ok" if len(decoded) == 32 and len(raw) >= 40 else "bad")
' 2>/dev/null)" || [ -z "$out" ]; then
        echo "ERROR:password-format"
        return 1
    fi
    printf '%s\n' "$out"
}

password_matches_digest_check() {
    local password_dir="$1" out
    if ! out="$(timeout -k 5 30 docker run --rm --log-driver none --user 1000:1000 --entrypoint python3 \
        -v "$password_dir:/host-web:ro" -v "$SECRETS_WEB_DIR:/secrets:ro" "$IMAGE" -c '
import base64
import hashlib
try:
    password = open("/host-web/admin-password.txt", "rb").read().strip()
    digest = open("/secrets/web_admin_digest", "r", encoding="utf-8").read().strip()
    algorithm, iterations, salt_b64, hash_b64 = digest.split("$")
    if algorithm != "pbkdf2-sha256" or not password:
        raise ValueError
    salt = base64.b64decode(salt_b64)
    expected = base64.b64decode(hash_b64)
    derived = hashlib.pbkdf2_hmac("sha256", password, salt, int(iterations), dklen=32)
    print("ok" if derived == expected else "bad")
except Exception:
    print("ERROR:digest-match")
' 2>/dev/null)" || [ -z "$out" ]; then
        echo "ERROR:digest-match"
        return 1
    fi
    printf '%s\n' "$out"
}

password_absent_from_files() {
    local password_dir="$1"; shift
    local out
    local -a args=()
    local rel
    for rel in "$@"; do args+=("/test-output/$rel"); done
    if ! out="$(timeout -k 5 30 docker run --rm --log-driver none --user 1000:1000 --entrypoint python3 \
        -v "$password_dir:/host-web:ro" -v "$TMP:/test-output:ro" "$IMAGE" -c '
import sys
try:
    password = open("/host-web/admin-password.txt", "rb").read().strip()
except OSError:
    print("ERROR:password-read")
    raise SystemExit(0)
if not password:
    print("ERROR:password-empty")
    raise SystemExit(0)
for path in sys.argv[1:]:
    try:
        data = open(path, "rb").read()
    except OSError:
        print("ERROR:read:" + path)
        raise SystemExit(0)
    if password in data:
        print("bad")
        raise SystemExit(0)
print("ok")
' "${args[@]}" 2>/dev/null)" || [ -z "$out" ]; then
        echo "ERROR:password-leak-check"
        return 1
    fi
    printf '%s\n' "$out"
}

fixture_secret_absent_from_files() {
    local secret_rel="$1"; shift
    local out
    local -a args=()
    local rel
    for rel in "$@"; do args+=("/fixture/$rel"); done
    if ! out="$(fixture_python '
import re
import sys
try:
    raw = open("/fixture/" + sys.argv[1], "rb").read().strip()
except OSError:
    print("ERROR:secret-read")
    raise SystemExit(0)
if not raw:
    print("ERROR:secret-empty")
    raise SystemExit(0)
candidates = [raw]
compact_candidates = []
if b"$" in raw:
    hash_part = raw.rsplit(b"$", 1)[-1]
    if hash_part:
        candidates.append(hash_part)
        compact_candidates.append(hash_part)
lines = [line.strip() for line in raw.splitlines()]
pem_body = b"".join(line for line in lines if line and not line.startswith(b"-----"))
compact_raw = b"".join(raw.split())
if compact_raw:
    compact_candidates.append(compact_raw)
if len(pem_body) >= 16:
    compact_candidates.append(pem_body)
ansi_pattern = re.compile(rb"\x1b\[[0-9;]*[A-Za-z]")
log_prefix_pattern = re.compile(rb"^[ \t]*[A-Za-z0-9][A-Za-z0-9_.-]{0,127}[ \t]*\|[ \t]?")
def strip_log_prefixes(data):
    # web-init logs and older Compose paths can prefix each line with
    # "container-name | ". Strip that prefix per line before flattening so a
    # multiline secret cannot hide behind prefixed log lines.
    stripped = []
    for line in data.splitlines(keepends=True):
        clean = ansi_pattern.sub(b"", line)
        match = log_prefix_pattern.match(clean)
        stripped.append(clean[match.end():] if match else clean)
    return b"".join(stripped)
for path in sys.argv[2:]:
    try:
        data = open(path, "rb").read()
    except OSError:
        print("ERROR:read:" + path)
        raise SystemExit(0)
    if any(candidate in data for candidate in candidates):
        print("bad")
        raise SystemExit(0)
    compact_data = b"".join(data.split())
    prefixed_compact = b"".join(strip_log_prefixes(data).split())
    if any(candidate in compact_data or candidate in prefixed_compact for candidate in compact_candidates):
        print("bad")
        raise SystemExit(0)
print("ok")
' "$secret_rel" "${args[@]}" 2>/dev/null)" || [ -z "$out" ]; then
        echo "ERROR:secret-leak-check"
        return 1
    fi
    printf '%s\n' "$out"
}

fixture_files_differ() {
    local first="$1" second="$2" out
    if ! out="$(fixture_python '
import sys
try:
    a = open("/fixture/" + sys.argv[1], "rb").read()
    b = open("/fixture/" + sys.argv[2], "rb").read()
except OSError:
    print("ERROR:read")
    raise SystemExit(0)
if not a or not b:
    print("ERROR:empty")
    raise SystemExit(0)
print("ok" if a != b else "same")
' "$first" "$second" 2>/dev/null)" || [ -z "$out" ]; then
        echo "ERROR:compare"
        return 1
    fi
    printf '%s\n' "$out"
}

container_meta() {
    local rel="$1" out
    if ! out="$(container_python '
import os
import stat
import sys
st = os.lstat(sys.argv[1])
print("%d:%d %o %d" % (st.st_uid, st.st_gid, stat.S_IMODE(st.st_mode), st.st_mtime_ns))
' "/inspect/$rel" 2>/dev/null)" || [ -z "$out" ]; then
        echo "ERROR:meta:$rel"
        return 1
    fi
    if ! printf '%s\n' "$out" | grep -Eq '^[0-9]+:[0-9]+ [0-7]+ [0-9]+$'; then
        echo "ERROR:meta:$rel"
        return 1
    fi
    printf '%s\n' "$out"
}

container_mtime_ns() {
    local rel="$1" meta
    if ! meta="$(container_meta "$rel")"; then
        echo "ERROR:mtime:$rel"
        return 1
    fi
    printf '%s\n' "${meta##* }"
}

container_sha() {
    local rel="$1" out
    if ! out="$(container_python '
import hashlib
import sys
print(hashlib.sha256(open(sys.argv[1], "rb").read()).hexdigest())
' "/inspect/$rel" 2>/dev/null)" || [ -z "$out" ]; then
        echo "ERROR:sha:$rel"
        return 1
    fi
    if ! printf '%s\n' "$out" | grep -Eq '^[0-9a-f]{64}$'; then
        echo "ERROR:sha:$rel"
        return 1
    fi
    printf '%s\n' "$out"
}

container_nonempty_check() {
    local rel="$1" out
    if ! out="$(container_python '
import os
import sys
try:
    print("ok" if os.path.getsize(sys.argv[1]) > 0 else "empty")
except OSError:
    print("ERROR:read")
' "/inspect/$rel" 2>/dev/null)" || [ -z "$out" ]; then
        echo "ERROR:nonempty:$rel"
        return 1
    fi
    printf '%s\n' "$out"
}

container_ls() {
    local rel="$1" out
    if ! out="$(container_python '
import os
import sys
print("\n".join(sorted(os.listdir(sys.argv[1]))), end="")
' "/inspect/$rel" 2>/dev/null)"; then
        echo "ERROR:ls:$rel"
        return 1
    fi
    printf '%s\n' "$out"
}

assert_meta() {
    local desc="$1" rel="$2" want_owner="$3" want_mode="$4" meta owner rest mode
    if ! meta="$(container_meta "$rel")"; then
        fail "$desc owner is $want_owner" "$meta"
        fail "$desc mode is $want_mode" "$meta"
        return
    fi
    owner="${meta%% *}"
    rest="${meta#* }"
    mode="${rest%% *}"
    assert_eq "$desc owner is $want_owner" "$want_owner" "$owner"
    assert_eq "$desc mode is $want_mode" "$want_mode" "$mode"
}

cert_has_loopback_sans() {
    local rel="$1" out
    if ! out="$(container_python '
import ssl
import sys
try:
    info = ssl._ssl._test_decode_cert(sys.argv[1])
except Exception:
    print("bad")
    sys.exit(0)
names = {value.lower() for key, value in info.get("subjectAltName", ()) if key in ("DNS", "IP Address")}
loop6 = "::1" in names or "0:0:0:0:0:0:0:1" in names
print("ok" if {"localhost", "127.0.0.1"} <= names and loop6 else "bad")
' "/inspect/$rel" 2>/dev/null)"; then
        echo "ERROR:cert"
        return 1
    fi
    printf '%s\n' "$out"
}

state_contract_check() {
    local out
    if ! out="$(container_python '
import json
import sys
state_path = sys.argv[1]
try:
    state = json.load(open(state_path, "r", encoding="utf-8"))
except Exception:
    print("bad")
    sys.exit(0)
connections = state.get("connections") if isinstance(state, dict) else None
multica = connections.get("multica") if isinstance(connections, dict) else None
magpie = connections.get("magpie") if isinstance(connections, dict) else None
ok = (
    state.get("version") == 1
    and isinstance(state.get("revision"), int)
    and state.get("revision", 0) >= 1
    and "key_check" in state
    and state.get("credentials") == {}
    and isinstance(multica, dict) and multica.get("mode") == "inherited"
    and isinstance(magpie, dict) and magpie.get("mode") == "inherited"
    and "runtime" in state
)
raw = open(state_path, "rb").read()
for secret_path in sys.argv[2:]:
    try:
        secret = open(secret_path, "rb").read().strip()
    except OSError:
        print("ERROR:secret-read")
        sys.exit(0)
    if secret and secret in raw:
        ok = False
print("ok" if ok else "bad")
' "/inspect/data/web/state.json" \
  "/inspect/secrets/web/web_master" \
  "/inspect/secrets/web/web_admin_digest" 2>/dev/null)" || [ -z "$out" ]; then
        echo "ERROR:state-check"
        return 1
    fi
    printf '%s\n' "$out"
}

digest_format_check() {
    local out
    if ! out="$(container_python '
import sys
try:
    text = open(sys.argv[1], "r", encoding="utf-8").read().strip()
except OSError:
    print("bad")
    sys.exit(0)
parts = text.split("$")
ok = len(parts) == 4 and parts[0] == "pbkdf2-sha256" and parts[1].isdigit() and int(parts[1]) >= 1000
print("ok" if ok else "bad")
' "/inspect/secrets/web/web_admin_digest" 2>/dev/null)" || [ -z "$out" ]; then
        echo "ERROR:digest-check"
        return 1
    fi
    printf '%s\n' "$out"
}

digest_does_not_contain_password() {
    local password_dir="${1:-$WEB_HOST_DIR}" out
    if ! out="$(timeout -k 5 30 docker run --rm --log-driver none --user 1000:1000 --entrypoint python3 \
        -v "$password_dir:/host-web:ro" -v "$SECRETS_WEB_DIR:/secrets:ro" "$IMAGE" -c '
try:
    password = open("/host-web/admin-password.txt", "rb").read().strip()
    digest = open("/secrets/web_admin_digest", "rb").read()
    print("ok" if password and password not in digest else "bad")
except OSError:
    print("ERROR:digest-leak-check")
' 2>/dev/null)" || [ -z "$out" ]; then
        echo "ERROR:digest-leak-check"
        return 1
    fi
    printf '%s\n' "$out"
}

# ---------------------------------------------------------------------------
# Fixture helpers: ownership and physical file moves/writes run in containers
# because Web files are private (0700/0600, image uid 1000).
# ---------------------------------------------------------------------------
prepare_fixture_ownership() {
    timeout -k 5 60 docker run --rm --user 0:0 --entrypoint /bin/sh \
        -v "$TMP:/fixture" "$IMAGE" -c '
set -e
chown 1000:1000 \
  /fixture/project/data/multica \
  /fixture/project/data/web \
  /fixture/project/data/web-host \
  /fixture/project/secrets/web \
  /fixture/project/secrets/web-tls \
  /fixture/home/.multica /fixture/home/.claude \
  /fixture/home/.codex /fixture/home/.dsh \
  /fixture/workspace /fixture/moved /fixture/password-backup
chmod 700 \
  /fixture/project/data/multica \
  /fixture/project/data/web \
  /fixture/project/data/web-host \
  /fixture/project/secrets/web \
  /fixture/project/secrets/web-tls \
  /fixture/home/.multica /fixture/home/.claude \
  /fixture/home/.codex /fixture/home/.dsh \
  /fixture/workspace /fixture/password-backup
chmod 755 /fixture/moved
' >/dev/null 2>&1
}

fixture_move() {
    local src="$1" dst="$2"
    timeout -k 5 30 docker run --rm --user 1000:1000 --entrypoint /bin/mv \
        -v "$TMP:/fixture" "$IMAGE" "/fixture/$src" "/fixture/$dst" >/dev/null 2>&1
}

fixture_remove() {
    local rel="$1"
    timeout -k 5 30 docker run --rm --user 1000:1000 --entrypoint /bin/rm \
        -v "$TMP:/fixture" "$IMAGE" "/fixture/$rel" >/dev/null 2>&1
}

fixture_copy() {
    local src="$1" dst="$2"
    timeout -k 5 30 docker run --rm --user 1000:1000 --entrypoint /bin/cp \
        -v "$TMP:/fixture" "$IMAGE" -p "/fixture/$src" "/fixture/$dst" >/dev/null 2>&1
}

fixture_meta() {
    local rel="$1" out
    if ! out="$(fixture_python '
import os
import stat
import sys
st = os.lstat("/fixture/" + sys.argv[1])
print("%d:%d %o" % (st.st_uid, st.st_gid, stat.S_IMODE(st.st_mode)))
' "$rel" 2>/dev/null)" || [ -z "$out" ]; then
        echo "ERROR:meta:$rel"
        return 1
    fi
    printf '%s\n' "$out"
}

fixture_write_file() {
    local rel="$1" mode="$2"
    timeout -k 5 30 docker run --rm -i --user 1000:1000 --entrypoint /bin/sh \
        -v "$TMP:/fixture" "$IMAGE" -c 'umask 077; cat > "/fixture/$1" && chmod "$2" "/fixture/$1"' \
        sh "$rel" "$mode" >/dev/null 2>&1
}

fixture_write_mismatched_digest() {
    local out
    if ! out="$(timeout -k 5 30 docker run --rm --user 1000:1000 --entrypoint python3 \
        -v "$TMP:/fixture" "$IMAGE" -c '
import base64
import hashlib
import os
path = "/fixture/project/secrets/web/web_admin_digest"
salt = os.urandom(16)
wrong = base64.urlsafe_b64encode(os.urandom(32))
iterations = 100000
derived = hashlib.pbkdf2_hmac("sha256", wrong, salt, iterations, dklen=32)
text = "pbkdf2-sha256$%d$%s$%s\n" % (
    iterations,
    base64.b64encode(salt).decode(),
    base64.b64encode(derived).decode(),
)
with open(path, "w", encoding="utf-8") as handle:
    handle.write(text)
os.chmod(path, 0o600)
print("ok")
' 2>/dev/null)" || [ -z "$out" ]; then
        echo "ERROR:write-mismatch"
        return 1
    fi
    printf '%s\n' "$out"
}

fixture_write_random_master() {
    local out
    if ! out="$(timeout -k 5 30 docker run --rm --user 1000:1000 --entrypoint python3 \
        -v "$TMP:/fixture" "$IMAGE" -c '
import base64
import os
path = "/fixture/project/secrets/web/web_master"
with open(path, "w", encoding="utf-8") as handle:
    handle.write(base64.b64encode(os.urandom(32)).decode() + "\n")
os.chmod(path, 0o600)
print("ok")
' 2>/dev/null)" || [ -z "$out" ]; then
        echo "ERROR:write-master"
        return 1
    fi
    printf '%s\n' "$out"
}

fixture_set_state_version() {
    local version="$1"
    timeout -k 5 30 docker run --rm --user 1000:1000 --entrypoint python3 \
        -v "$TMP:/fixture" "$IMAGE" -c '
import json
import sys
path = "/fixture/project/data/web/state.json"
data = json.load(open(path, "r", encoding="utf-8"))
data["version"] = int(sys.argv[1])
with open(path, "w", encoding="utf-8") as handle:
    json.dump(data, handle)
    handle.write("\n")
' "$version" >/dev/null 2>&1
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

remove_tmp_tree() {
    local target="${1:-$TMP}"
    # Containers create 0700 directories/files owned by image uid 1000. On
    # hosts whose test user is not uid 1000 the host user cannot remove them.
    # Remove the tree from a disposable same-image container mounted on target
    # so E2E_KEEP_TMP=0 works regardless of host uid, then rmdir the empty
    # host-owned directory.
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

# ---------------------------------------------------------------------------
# HTTP/output helpers
# ---------------------------------------------------------------------------
header_value() {
    local file="$1" name="$2"
    grep -i "^${name}:" "$file" 2>/dev/null | head -n1 | sed -e 's/^[^:]*:[[:space:]]*//' -e 's/\r$//'
}

extract_csrf_input() {
    python3 - "$1" <<'PY'
import re
import sys
text = open(sys.argv[1], encoding="utf-8").read()
m = re.search(r'name="csrf_token" value="([^"]+)"', text)
print(m.group(1) if m else "")
PY
}

extract_csrf_meta() {
    python3 - "$1" <<'PY'
import re
import sys
text = open(sys.argv[1], encoding="utf-8").read()
m = re.search(r'name="csrf-token" content="([^"]+)"', text)
print(m.group(1) if m else "")
PY
}

header_has() {
    local file="$1" name="$2" needle="$3"
    header_value "$file" "$name" | grep -Fixq -- "$needle"
}

header_contains_ci() {
    local file="$1" name="$2" needle="$3"
    header_value "$file" "$name" | grep -Fiq -- "$needle"
}

assert_security_headers() {
    local desc="$1" headers="$2"
    if header_contains_ci "$headers" "Cache-Control" "no-store"; then pass "$desc: Cache-Control header no-store"; else fail "$desc: Cache-Control header no-store"; fi
    if header_contains_ci "$headers" "X-Content-Type-Options" "nosniff"; then pass "$desc: nosniff"; else fail "$desc: nosniff"; fi
    if header_contains_ci "$headers" "X-Frame-Options" "DENY"; then pass "$desc: X-Frame-Options DENY"; else fail "$desc: X-Frame-Options DENY"; fi
    if header_contains_ci "$headers" "Content-Security-Policy" "default-src 'self'"; then pass "$desc: CSP default-src self"; else fail "$desc: CSP default-src self"; fi
    if header_contains_ci "$headers" "Content-Security-Policy" "form-action 'self'"; then pass "$desc: CSP form-action self"; else fail "$desc: CSP form-action self"; fi
    if header_contains_ci "$headers" "Content-Security-Policy" "frame-ancestors 'none'"; then pass "$desc: CSP frame-ancestors none"; else fail "$desc: CSP frame-ancestors none"; fi
    if header_contains_ci "$headers" "Cross-Origin-Resource-Policy" "same-origin"; then pass "$desc: CORP same-origin"; else fail "$desc: CORP same-origin"; fi
    if header_contains_ci "$headers" "Referrer-Policy" "same-origin"; then pass "$desc: Referrer-Policy same-origin"; else fail "$desc: Referrer-Policy same-origin"; fi
    if grep -qi '^access-control-allow-origin:' "$headers" 2>/dev/null; then fail "$desc: no CORS header" "Access-Control-Allow-Origin present"; else pass "$desc: no CORS header"; fi
}

wait_http_ready() {
    local i code
    for i in $(seq 1 120); do
        code="$(web_curl --max-time 2 -o /dev/null -w '%{http_code}' "$URL" 2>/dev/null || true)"
        if [ "$code" = "200" ]; then
            return 0
        fi
        sleep 0.5
    done
    return 1
}

wait_log_contains() {
    local needle="$1" i
    for i in $(seq 1 120); do
        if compose_cmd logs --no-color --no-log-prefix runtime 2>/dev/null | grep -Fq -- "$needle"; then
            return 0
        fi
        sleep 0.5
    done
    return 1
}

capture_logs() {
    local label="$1" tmp="$TMP/.capture-logs.tmp" rc=0
    compose_cmd logs --no-color --no-log-prefix runtime >"$tmp" 2>&1 || rc=$?
    {
        printf '\n===== logs: %s =====\n' "$label"
        if [ -f "$tmp" ]; then
            cat "$tmp"
        fi
    } >>"$TMP/all-container-logs.txt"
    rm -f "$tmp"
    if [ "$rc" -ne 0 ]; then
        fail "container logs captured ($label)" "$(failure_detail "$TMP/all-container-logs.txt" "$LINENO")"
        return 1
    fi
    return 0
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

run_web_init() {
    local log="$1"
    compose_cmd --profile web-init run --rm --no-deps web-init >"$log" 2>&1
}

run_web_init_rotate() {
    local log="$1"
    compose_cmd --profile web-init run --rm --no-deps web-init web-init --rotate-admin-password >"$log" 2>&1
}

password_login() {
    # password_login <password-dir> <jar> <csrf> <origin> <headers> <body> <code-file> [curl args...]
    # Pipes the helper container's stdout directly into curl's stdin via
    # password@-; the password never appears in argv, host variables or files.
    local password_dir="$1" jar="$2" csrf="$3" origin="$4" headers="$5" body="$6" codefile="$7"
    shift 7
    local -a statuses
    password_read_stdout "$password_dir" | web_curl -b "$jar" -c "$jar" \
        -H "Origin: $origin" \
        --data-urlencode "csrf_token=$csrf" \
        --data-urlencode "password@-" \
        -D "$headers" -o "$body" -w '%{http_code}' "$@" "$URL/login" \
        >"$codefile" 2>"$codefile.err"
    statuses=("${PIPESTATUS[@]}")
    if [ "${statuses[0]:-1}" -ne 0 ]; then
        printf 'ERROR:password-helper\n' >"$codefile"
        return 1
    fi
    return "${statuses[1]:-1}"
}

write_override() {
    local path="$1" extra_env="${2:-}"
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
      MULTICA_WEB_ALLOWED_TARGETS: ""
      MULTICA_WORKSPACE: ""
      MULTICA_WORKSPACES_ROOT: "/workspace/.multica-runs"
      MULTICA_TOKEN: ""
      GH_TOKEN: ""
      DEEPSEEK_API_KEY: ""
      DEEPSEEK_BASE_URL: ""
      MAGPIE_BASE_URL: ""
      MAGPIE_API_KEY: ""
      MAGPIE_DEFAULT_MODEL: ""
${extra_env}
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
    chmod 0600 "$path"
}

cleanup() {
    local status=$? cleanup_status=0 containers ps_rc=0
    trap - EXIT INT TERM
    if [ -f "$OVERRIDE_FILE" ] && [ -d "$PROJECT_DIR" ]; then
        if ! with_timeout 30 env HOME="$HOME_DIR" WORKSPACE_DIR="$WORKSPACE_DIR" \
            COMPOSE_PROJECT_NAME="$PROJECT" MULTICA_WEB_MODE=1 MULTICA_WEB_PORT="$WEB_PORT" \
            MULTICA_PROFILE=main MULTICA_DEVICE_NAME=multica-docker MULTICA_WORKSPACE="" \
            MULTICA_TOKEN="" GH_TOKEN="" DEEPSEEK_API_KEY="" DEEPSEEK_BASE_URL="" \
            MAGPIE_BASE_URL="" MAGPIE_API_KEY="" MAGPIE_DEFAULT_MODEL="" \
            docker compose \
            --project-directory "$PROJECT_DIR" \
            --env-file "$TMP/empty.env" \
            -p "$PROJECT" \
            -f "$COMPOSE_FILE" \
            -f "$WEB_COMPOSE_FILE" \
            -f "$OVERRIDE_FILE" \
            down --timeout 10 --remove-orphans >/dev/null 2>&1; then
            printf 'FAIL: cleanup helper failed: docker compose down for project %s\n' "$PROJECT" >&2
            cleanup_status=1
        fi
    fi
    containers="$(with_timeout 15 docker ps -aq --filter "label=com.docker.compose.project=$PROJECT" 2>/dev/null)" || ps_rc=$?
    if [ "$ps_rc" -ne 0 ]; then
        printf 'FAIL: cleanup helper failed: docker ps for project %s could not confirm containers were cleaned up\n' "$PROJECT" >&2
        cleanup_status=1
    elif [ -n "$containers" ]; then
        # shellcheck disable=SC2086
        if ! with_timeout 15 docker rm -f $containers >/dev/null 2>&1; then
            printf 'FAIL: cleanup helper failed: docker rm -f containers for project %s\n' "$PROJECT" >&2
            cleanup_status=1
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
    local bin="$TMP/self-test-bin"
    local stub="$bin/docker"
    local resolved=""
    if ! mkdir -p "$bin"; then
        printf 'FAIL: self-test could not create docker stub directory: %s\n' "$bin" >&2
        return 1
    fi
    if ! cat >"$stub" <<'DOCKER_STUB'
#!/bin/sh
if [ -n "${DOCKER_STUB_LOG:-}" ]; then
    printf '%s\n' "$*" >> "$DOCKER_STUB_LOG"
fi
case "${1:-}" in
    run)
        if [ "${DOCKER_STUB_RUN_RC:-0}" != "0" ]; then
            exit "${DOCKER_STUB_RUN_RC}"
        fi
        prev=""
        for arg in "$@"; do
            if [ "$prev" = "-v" ]; then
                case "$arg" in
                    *:/cleanup-target)
                        source_dir="${arg%:/cleanup-target}"
                        rm -rf "$source_dir"/* "$source_dir"/.[!.]* "$source_dir"/..?* 2>/dev/null || true
                        ;;
                esac
            fi
            prev="$arg"
        done
        exit 0
        ;;
    ps)
        exit "${DOCKER_STUB_PS_RC:-0}"
        ;;
    rm)
        exit "${DOCKER_STUB_RM_RC:-0}"
        ;;
    *)
        exit 0
        ;;
esac
DOCKER_STUB
    then
        printf 'FAIL: self-test could not write docker stub: %s\n' "$stub" >&2
        return 1
    fi
    if ! chmod 0755 "$stub"; then
        printf 'FAIL: self-test could not make docker stub executable: %s\n' "$stub" >&2
        return 1
    fi
    PATH="$bin:$PATH"
    export PATH
    resolved="$(command -v docker 2>/dev/null || true)"
    if [ "$resolved" != "$stub" ]; then
        printf 'FAIL: self-test docker stub is not first on PATH (expected %s, got %s)\n' "$stub" "${resolved:-<none>}" >&2
        return 1
    fi
    return 0
}

run_helper_negative_controls() {
    SCOPE="self-test"
    local redirect_headers="$TMP/self-test-redirect.headers"
    printf 'HTTP/1.1 303 See Other\r\nLocation: /?leak=SYNTHETIC_REDIRECT_MARKER_7f3a\r\n\r\n' >"$redirect_headers"
    local redirect_out=""
    redirect_out="$(assert_redirect_to_root "redirect negative control" "$redirect_headers" "$LINENO" 2>&1)" || true
    case "$redirect_out" in
        *"FAIL: [self-test] redirect negative control"*"assertion at $(basename "$0"):"*)
            pass "redirect failure reports the assertion location" ;;
        *)
            fail "redirect failure reports the assertion location" ;;
    esac
    case "$redirect_out" in
        *SYNTHETIC_REDIRECT_MARKER_7f3a*)
            fail "redirect failure does not echo the Location value" ;;
        *)
            pass "redirect failure does not echo the Location value" ;;
    esac
    rm -f "$redirect_headers" 2>/dev/null || true

    local docker_log="$TMP/self-test-docker.log"
    : > "$docker_log"
    export DOCKER_STUB_LOG="$docker_log"
    local rc=0 out

    local container_ok="$TMP/self-test-container-ok"
    mkdir -p "$container_ok/sub"
    printf 'container cleanup\n' >"$container_ok/sub/file"
    rc=0
    out="$(DOCKER_STUB_RUN_RC=0; export DOCKER_STUB_RUN_RC; handle_tmp_cleanup "$container_ok" 0 2>&1)" || rc=$?
    if [ "$rc" -eq 0 ] && [ ! -e "$container_ok" ]; then
        pass "container cleanup path succeeds and removes the temporary tree"
    else
        fail "container cleanup path succeeds and removes the temporary tree"
    fi
    if grep -Fq -- "run --rm --user 0:0" "$docker_log" \
        && grep -Fq -- "-v $container_ok:/cleanup-target" "$docker_log"; then
        pass "container cleanup path invokes the docker stub for the temporary tree"
    else
        fail "container cleanup path invokes the docker stub for the temporary tree"
    fi

    local fallback_tree="$TMP/self-test-fallback"
    mkdir -p "$fallback_tree/sub"
    printf 'fallback cleanup\n' >"$fallback_tree/sub/file"
    : > "$docker_log"
    rc=0
    out="$(DOCKER_STUB_RUN_RC=1; export DOCKER_STUB_RUN_RC; handle_tmp_cleanup "$fallback_tree" 0 2>&1)" || rc=$?
    if [ "$rc" -eq 0 ] && [ ! -e "$fallback_tree" ]; then
        pass "fallback cleanup removes the temporary tree when docker fails"
    else
        fail "fallback cleanup removes the temporary tree when docker fails"
    fi
    if grep -Fq -- "run --rm --user 0:0" "$docker_log"; then
        pass "fallback cleanup attempts the docker stub first"
    else
        fail "fallback cleanup attempts the docker stub first"
    fi

    local parent="$TMP/self-test-cleanup-parent"
    local residual="$parent/residual"
    mkdir -p "$residual"
    printf 'leftover\n' >"$residual/file"
    local fail_bin="$TMP/self-test-host-fail-bin"
    mkdir -p "$fail_bin"
    printf '#!/bin/sh\nexit 1\n' >"$fail_bin/rm"
    printf '#!/bin/sh\nexit 1\n' >"$fail_bin/rmdir"
    chmod 0755 "$fail_bin/rm" "$fail_bin/rmdir"
    : > "$docker_log"
    rc=0
    out="$(
        PATH="$fail_bin:$PATH"
        export PATH
        DOCKER_STUB_RUN_RC=1
        export DOCKER_STUB_RUN_RC
        handle_tmp_cleanup "$residual" 0 2>&1
    )" || rc=$?
    assert_true "cleanup failure returns nonzero for a residual path" test "$rc" -ne 0
    case "$out" in
        *"FAIL: temporary cleanup left residual path: $residual"*) pass "cleanup failure reports the residual path" ;;
        *) fail "cleanup failure reports the residual path" "got: $out" ;;
    esac
    case "$(command -v rm 2>/dev/null || true)" in
        "$fail_bin"/*) fail "host cleanup failure stubs stay scoped to the residual control" ;;
        *) pass "host cleanup failure stubs stay scoped to the residual control" ;;
    esac
    rm -rf "$parent" 2>/dev/null || true

    local kept="$TMP/self-test-kept"
    mkdir -p "$kept"
    : > "$docker_log"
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
    if [ ! -s "$docker_log" ]; then
        pass "E2E_KEEP_TMP=1 does not invoke docker"
    else
        fail "E2E_KEEP_TMP=1 does not invoke docker"
    fi
    rm -rf "$kept" 2>/dev/null || true

    local missing="$TMP/self-test-kept-missing"
    rc=0
    out="$(handle_tmp_cleanup "$missing" 1 2>&1)" || rc=$?
    if [ "$rc" -ne 0 ]; then
        pass "E2E_KEEP_TMP=1 fails when the retained path is missing"
    else
        fail "E2E_KEEP_TMP=1 fails when the retained path is missing"
    fi
    case "$out" in
        *"$missing"*) pass "missing retained-path control reports the path" ;;
        *) fail "missing retained-path control reports the path" "got: $out" ;;
    esac

    local cleaned="$TMP/self-test-cleaned"
    mkdir -p "$cleaned/sub"
    printf 'cleanup\n' >"$cleaned/sub/file"
    rc=0
    out="$(DOCKER_STUB_RUN_RC=0; export DOCKER_STUB_RUN_RC; handle_tmp_cleanup "$cleaned" 0 2>&1)" || rc=$?
    assert_eq "E2E_KEEP_TMP=0 returns success when cleanup completes" "0" "$rc"
    if [ ! -e "$cleaned" ]; then
        pass "E2E_KEEP_TMP=0 removes the temporary tree"
    else
        fail "E2E_KEEP_TMP=0 removes the temporary tree"
    fi

    local cleanup_tmp="$TMP/self-test-cleanup-ps"
    mkdir -p "$cleanup_tmp"
    local cleanup_rc=0 cleanup_out=""
    cleanup_out="$(
        DOCKER_STUB_PS_RC=1
        E2E_KEEP_TMP=1
        export DOCKER_STUB_PS_RC E2E_KEEP_TMP
        TMP="$cleanup_tmp"
        cleanup 2>&1
    )" || cleanup_rc=$?
    if [ "$cleanup_rc" -ne 0 ]; then
        pass "cleanup returns nonzero when docker ps cannot confirm container cleanup"
    else
        fail "cleanup returns nonzero when docker ps cannot confirm container cleanup"
    fi
    case "$cleanup_out" in
        *"FAIL: cleanup helper failed: docker ps for project"*"could not confirm containers were cleaned up"*)
            pass "cleanup reports why docker ps could not confirm container cleanup" ;;
        *)
            fail "cleanup reports why docker ps could not confirm container cleanup" ;;
    esac
    rm -rf "$cleanup_tmp" 2>/dev/null || true

    local external_bad="$TMP/self-test-external-bad.html"
    local external_good="$TMP/self-test-external-good.html"
    printf '<script src="ht&#10;tps://example.invalid/app.js"></script>\n' >"$external_bad"
    printf '<script src="/static/app.js"></script>\n' >"$external_good"
    local external_bad_out="" external_good_out="" external_bad_rc=0 external_good_rc=0
    external_bad_out="$(assert_no_external_resource_requests "external resource negative control" "$external_bad" "$LINENO" 2>&1)" || external_bad_rc=$?
    external_good_out="$(assert_no_external_resource_requests "external resource positive control" "$external_good" "$LINENO" 2>&1)" || external_good_rc=$?
    local external_bad_caught="no" external_good_allowed="no"
    case "$external_bad_out" in
        *"FAIL: [self-test] external resource negative control"*) external_bad_caught="yes" ;;
    esac
    if [ "$external_good_rc" -eq 0 ]; then
        case "$external_good_out" in
            *"PASS: [self-test] external resource positive control"*) external_good_allowed="yes" ;;
        esac
    fi
    if [ "$external_bad_caught" = "yes" ] && [ "$external_good_allowed" = "yes" ]; then
        pass "external resource assertion rejects embedded newlines and allows local assets"
    else
        fail "external resource assertion rejects embedded newlines and allows local assets" "bad_caught=$external_bad_caught good_allowed=$external_good_allowed bad_out=$external_bad_out good_out=$external_good_out"
    fi
    rm -f "$external_bad" "$external_good" 2>/dev/null || true
}

run_tmpdir_failure_control() {
    SCOPE="self-test"
    local missing_tmpdir="$TMP/nonexistent-tmpdir"
    local out="$TMP/tmpdir-failure.log"
    local rc=0
    TMPDIR="$missing_tmpdir" "$ROOT/tests/e2e-web-a.sh" --self-test >"$out" 2>&1 || rc=$?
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
        pass "temporary root creation failure does not install the self-test docker stub"
    else
        fail "temporary root creation failure does not install the self-test docker stub"
    fi
    if [ ! -e /empty.env ]; then
        pass "temporary root creation failure does not write /empty.env"
    else
        fail "temporary root creation failure does not write /empty.env"
    fi
    if [ ! -e /check-nonweb-compose.py ]; then
        pass "temporary root creation failure does not write /check-nonweb-compose.py"
    else
        fail "temporary root creation failure does not write /check-nonweb-compose.py"
    fi
    if [ ! -e /self-test-bin ]; then
        pass "temporary root creation failure does not create /self-test-bin"
    else
        fail "temporary root creation failure does not create /self-test-bin"
    fi
}

if [ "$SELF_TEST" = "1" ]; then
    run_tmpdir_failure_control
    if ! prepare_self_test_docker_stub; then
        rm -rf "$TMP" 2>/dev/null || true
        exit 1
    fi
    run_helper_negative_controls
    printf '\nSUMMARY: %d passed, %d failed\n' "$PASS_COUNT" "$FAIL_COUNT"
    self_test_status=0
    if [ "$FAIL_COUNT" -ne 0 ]; then
        self_test_status=1
    fi
    rm -rf "$TMP" 2>/dev/null || true
    exit "$self_test_status"
fi

trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# ---------------------------------------------------------------------------
# Fixture tree and host settings
# ---------------------------------------------------------------------------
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
URL="https://127.0.0.1:${WEB_PORT}"
# The admin server accepts only loopback Host/SNI and the certificate carries
# loopback SANs, so tests always send 127.0.0.1 as Host/SNI while connecting to
# the address Compose actually published (WEB_BIND_ADDR). This supports a LAN
# bind address without weakening the Host whitelist or certificate checks.
web_curl() {
    curl -sk --resolve "127.0.0.1:${WEB_PORT}:${WEB_BIND_ADDR}" "$@"
}
printf '%s\n' "IMAGE=$IMAGE" "PROJECT=$PROJECT" "PORT=$WEB_PORT" "URL=$URL" "PUBLISH_ADDR=${WEB_BIND_ADDR}:${WEB_PORT}" "TMP=$TMP"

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
    "$MOVED_DIR" \
    "$PASSWORD_BACKUP_DIR"
chmod 0755 "$TMP" "$PROJECT_DIR" "$PROJECT_DIR/data" "$PROJECT_DIR/secrets"
write_override "$BASE_OVERRIDE"
if prepare_fixture_ownership; then
    pass "fixture ownership prepared for image uid 1000"
else
    fail "fixture ownership prepared for image uid 1000"
fi

# ---------------------------------------------------------------------------
# Evidence self-controls: missing logs and synthetic multiline PEM must be
# caught by the leak detector, and log capture failure must be explicit.
# ---------------------------------------------------------------------------
SCOPE="evidence-controls"
synthetic_pem="-----BEGIN PRIVATE KEY-----
U1lOVEhFVElDLVBFTS1MSU5FLUE=
U1lOVEhFVElDLVBFTS1MSU5FLUI=
-----END PRIVATE KEY-----"
if printf '%s\n' "$synthetic_pem" | fixture_write_file "moved/control-secret.pem" "600"; then
    pass "synthetic multiline PEM fixture written"
else
    fail "synthetic multiline PEM fixture written"
fi
if printf 'U1lOVEhFVElDLVBFTS1MSU5FLUE= U1lOVEhFVElDLVBFTS1MSU5FLUI=\n' | fixture_write_file "moved/control-flattened.log" "600"; then
    pass "synthetic flattened PEM log fixture written"
else
    fail "synthetic flattened PEM log fixture written"
fi
assert_eq "leak detector catches a flattened synthetic multiline PEM" "bad" \
    "$(fixture_secret_absent_from_files "moved/control-secret.pem" "moved/control-flattened.log")"
prefixed_pem="multica-e2e-web-init-1  | -----BEGIN PRIVATE KEY-----
multica-e2e-web-init-1  | U1lOVEhFVElDLVBFTS1MSU5FLUE=
multica-e2e-web-init-1  | U1lOVEhFVElDLVBFTS1MSU5FLUI=
multica-e2e-web-init-1  | -----END PRIVATE KEY-----"
if printf '%s\n' "$prefixed_pem" | fixture_write_file "moved/control-prefixed.log" "600"; then
    pass "synthetic per-line prefixed PEM log fixture written"
else
    fail "synthetic per-line prefixed PEM log fixture written"
fi
prefixed_pem_result="$(fixture_secret_absent_from_files "moved/control-secret.pem" "moved/control-prefixed.log")"
assert_eq "leak detector catches a per-line prefixed synthetic multiline PEM" "bad" "$prefixed_pem_result"
case "$prefixed_pem_result" in
    *PRIVATE*|*U1lOVEh*|*-----BEGIN*) fail "prefixed PEM negative result does not echo PEM content" ;;
    *) pass "prefixed PEM negative result does not echo PEM content" ;;
esac
missing_log_result="$(fixture_secret_absent_from_files "moved/control-secret.pem" "moved/missing-control.log")"
case "$missing_log_result" in
    ERROR:read:*) pass "missing log file produces an explicit read error" ;;
    *) fail "missing log file produces an explicit read error" "got: $missing_log_result" ;;
esac
capture_control="$TMP/capture-failure-control.out"
capture_rc=0
( SCOPE="evidence-controls"; compose_cmd() { return 7; }; capture_logs "capture-failure-control" >"$capture_control" 2>&1 ) || capture_rc=$?
if [ "$capture_rc" -ne 0 ] && grep -Fq "container logs captured (capture-failure-control)" "$capture_control"; then
    pass "log capture failure is reported as FAIL"
else
    capture_control_size="missing"
    if [ -f "$capture_control" ]; then
        capture_control_size="$(wc -c < "$capture_control" 2>/dev/null | tr -d ' ')"
    fi
    capture_failure_marker="missing"
    if grep -Fq "container logs captured (capture-failure-control)" "$capture_control" 2>/dev/null; then
        capture_failure_marker="present"
    fi
    fail "log capture failure is reported as FAIL" "assertion at $(basename "$0"):$LINENO; rc=$capture_rc; output_bytes=$capture_control_size; expected_failure_marker=$capture_failure_marker"
fi
fixture_remove "moved/control-secret.pem" >/dev/null 2>&1 || true
fixture_remove "moved/control-flattened.log" >/dev/null 2>&1 || true
fixture_remove "moved/control-prefixed.log" >/dev/null 2>&1 || true

# ---------------------------------------------------------------------------
# Non-Web Compose configuration must stay completely Web-free
# ---------------------------------------------------------------------------
SCOPE="non-web-compose"
nonweb_project_dir="$TMP/nonweb-project"
mkdir -p "$nonweb_project_dir" "$TMP/nonweb-home" "$TMP/nonweb-workspace"
nonweb_config="$TMP/nonweb-compose-config.json"
nonweb_env=(env -u MULTICA_WEB_MODE -u MULTICA_WEB_PORT HOME="$TMP/nonweb-home" \
    WORKSPACE_DIR="$TMP/nonweb-workspace" COMPOSE_PROJECT_NAME="multica-e2e-web-nonweb-$RUN_ID")
if "${nonweb_env[@]}" docker compose --project-directory "$nonweb_project_dir" --env-file "$TMP/empty.env" \
    -p "multica-e2e-web-nonweb-$RUN_ID" -f "$COMPOSE_FILE" config --format json \
    >"$nonweb_config" 2>"$TMP/nonweb-compose.err"; then
    pass "docker compose config renders the non-Web product compose as resolved JSON"
else
    fail "docker compose config renders the non-Web product compose as resolved JSON" "$(failure_detail "$TMP/nonweb-compose.err" "$LINENO")"
fi
if python3 "$TMP/check-nonweb-compose.py" "$nonweb_config" "$nonweb_project_dir" "$TMP/nonweb-home" "$TMP/nonweb-workspace" >"$TMP/nonweb-check.out" 2>"$TMP/nonweb-check.err"; then
    pass "non-Web resolved config matches expected mount sources/targets and has no Web ports, secrets or paths"
else
    fail "non-Web resolved config matches expected mount sources/targets and has no Web ports, secrets or paths" "$(failure_detail "$TMP/nonweb-check.err" "$LINENO")"
fi
cat > "$TMP/nonweb-bad-override.yml" <<'YAML'
services:
  runtime:
    volumes:
      - type: bind
        source: ./data/web
        target: /var/lib/multica-web
        bind:
          create_host_path: false
YAML
nonweb_bad_config="$TMP/nonweb-bad-compose-config.json"
if "${nonweb_env[@]}" docker compose --project-directory "$nonweb_project_dir" --env-file "$TMP/empty.env" \
    -p "multica-e2e-web-nonweb-$RUN_ID" -f "$COMPOSE_FILE" -f "$TMP/nonweb-bad-override.yml" config --format json \
    >"$nonweb_bad_config" 2>"$TMP/nonweb-bad.err"; then
    if python3 "$TMP/check-nonweb-compose.py" "$nonweb_bad_config" "$nonweb_project_dir" "$TMP/nonweb-home" "$TMP/nonweb-workspace" >/dev/null 2>"$TMP/nonweb-bad-check.err"; then
        fail "non-Web mount validator rejects a deliberately added Web mount"
    else
        pass "non-Web mount validator rejects a deliberately added Web mount"
    fi
else
    fail "non-Web mount validator rejects a deliberately added Web mount" "$(failure_detail "$TMP/nonweb-bad.err" "$LINENO")"
fi
if grep -Eq '^[[:space:]]*-[[:space:]]*"?127\.0\.0\.1:' "$ROOT/docker-compose.web.yml"; then
    pass "Web overlay publishes only to 127.0.0.1"
else
    fail "Web overlay publishes only to 127.0.0.1"
fi
if grep -Fq '0.0.0.0' "$ROOT/docker-compose.web.yml"; then
    fail "Web overlay does not publish on all interfaces"
else
    pass "Web overlay does not publish on all interfaces"
fi
if grep -Fq 'web-init:' "$ROOT/docker-compose.web.yml" \
    && grep -Fq '/usr/local/bin/runtime-manager' "$ROOT/docker-compose.web.yml" \
    && grep -Fq 'web-init' "$ROOT/docker-compose.web.yml"; then
    pass "Web overlay declares the dedicated web-init service"
else
    fail "Web overlay declares the dedicated web-init service"
fi

# ---------------------------------------------------------------------------
# First start: empty directories, dedicated web-init Compose service
# ---------------------------------------------------------------------------
SCOPE="first-start"
for pair in \
    "data/web-host:$WEB_HOST_DIR" \
    "secrets/web:$SECRETS_WEB_DIR" \
    "secrets/web-tls:$TLS_DIR" \
    "data/web:$WEB_DIR"; do
    rel="${pair%%:*}"
    assert_eq "$rel starts empty" "" "$(container_ls "$rel")"
done
# A regular synthetic PAT file is allowed on a first start and must survive
# web-init untouched, proving the optional injection point is not deployment
# content.
if printf 'synthetic-first-start-pat-value\n' | fixture_write_file "project/secrets/web/multica_pat" "600"; then
    pass "synthetic multica_pat fixture written before first start"
else
    fail "synthetic multica_pat fixture written before first start"
fi
assert_meta "multica_pat fixture" "secrets/web/multica_pat" "1000:1000" "600"
PAT_SHA="$(container_sha "secrets/web/multica_pat")"
PAT_MTIME="$(container_mtime_ns "secrets/web/multica_pat")"
init_log="$TMP/init.log"
if run_web_init "$init_log"; then
    pass "Compose web-init service succeeds on empty directories"
else
    fail "Compose web-init service succeeds on empty directories" "$(failure_detail "$init_log" "$LINENO")"
fi
assert_meta "admin-password.txt" "data/web-host/admin-password.txt" "1000:1000" "600"
assert_meta "admin.crt" "secrets/web-tls/admin.crt" "1000:1000" "600"
assert_meta "admin.key" "secrets/web-tls/admin.key" "1000:1000" "600"
assert_meta "web_admin_digest" "secrets/web/web_admin_digest" "1000:1000" "600"
assert_meta "web_master" "secrets/web/web_master" "1000:1000" "600"
assert_meta "data/web directory" "data/web" "1000:1000" "700"
assert_meta "data/web-host directory" "data/web-host" "1000:1000" "700"
assert_meta "secrets/web directory" "secrets/web" "1000:1000" "700"
assert_meta "secrets/web-tls directory" "secrets/web-tls" "1000:1000" "700"
assert_meta "web-init lock file" "data/web-host/.web-init.lock" "1000:1000" "600"
assert_eq "web-host directory contains only the lock file and password original" "$(printf '.web-init.lock\nadmin-password.txt')" "$(container_ls "data/web-host")"
assert_eq "secrets/web directory contains digest, master key and preserved PAT" "$(printf 'multica_pat\nweb_admin_digest\nweb_master')" "$(container_ls "secrets/web")"
assert_eq "multica_pat bytes unchanged by first web-init" "$PAT_SHA" "$(container_sha "secrets/web/multica_pat")"
assert_eq "multica_pat mtime unchanged by first web-init" "$PAT_MTIME" "$(container_mtime_ns "secrets/web/multica_pat")"
assert_eq "secrets/web-tls directory contains only cert and key" "$(printf 'admin.crt\nadmin.key')" "$(container_ls "secrets/web-tls")"
assert_eq "data/web directory stays empty after web-init" "" "$(container_ls "data/web")"
assert_eq "certificate contains loopback SANs" "ok" "$(cert_has_loopback_sans "secrets/web-tls/admin.crt")"
assert_eq "password digest uses PBKDF2-HMAC-SHA256" "ok" "$(digest_format_check)"
assert_eq "digest file does not contain the password" "ok" "$(digest_does_not_contain_password)"

assert_eq "host password is a random 32-byte value read through an image container" "ok" "$(password_format_check "$WEB_HOST_DIR")"
assert_eq "admin password digest matches the original password" "ok" "$(password_matches_digest_check "$WEB_HOST_DIR")"
assert_eq "master key is generated by web-init" "ok" "$(container_nonempty_check "secrets/web/web_master")"
assert_eq "digest is generated by web-init" "ok" "$(container_nonempty_check "secrets/web/web_admin_digest")"
assert_eq "private key is generated by web-init" "ok" "$(container_nonempty_check "secrets/web-tls/admin.key")"
assert_eq "master key is not printed by web-init" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_master" "init.log")"
assert_eq "digest is not printed by web-init" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_admin_digest" "init.log")"
assert_eq "private key is not printed by web-init" "ok" "$(fixture_secret_absent_from_files "project/secrets/web-tls/admin.key" "init.log")"
assert_eq "web-init output does not print the password" "ok" "$(password_absent_from_files "$WEB_HOST_DIR" "init.log")"

if compose_cmd up -d --no-build >"$TMP/up.log" 2>&1; then
    pass "docker compose up starts the Web runtime"
else
    fail "docker compose up starts the Web runtime" "$(failure_detail "$TMP/up.log" "$LINENO")"
fi
if wait_http_ready; then pass "HTTPS admin endpoint becomes ready"; else fail "HTTPS admin endpoint becomes ready"; fi
CID="$(compose_cmd ps -q runtime 2>/dev/null | head -n1)"
if [ -n "$CID" ]; then pass "Compose created a container for its unique project"; else fail "Compose created a container for its unique project"; fi
container_running() { [ -n "${CID:-}" ] && [ "$(docker inspect -f '{{.State.Running}}' "$CID" 2>/dev/null)" = "true" ]; }
assert_true "runtime container is running" container_running
if [ -n "$CID" ]; then
    published="$(docker inspect -f '{{range $p, $conf := .NetworkSettings.Ports}}{{range $conf}}{{.HostIp}} {{.HostPort}}{{"\n"}}{{end}}{{end}}' "$CID" 2>/dev/null | head -n1)"
    assert_eq "published address and port are configurable and default to WEB_BIND_ADDR" "$WEB_BIND_ADDR $WEB_PORT" "$published"
    outside="$(docker inspect -f '{{range .Mounts}}{{if eq .Type "bind"}}{{.Source}}{{"\n"}}{{end}}{{end}}' "$CID" 2>/dev/null | grep -v "^$TMP/" || true)"
    if [ -z "$outside" ]; then
        pass "all bind mounts come from the temporary tree"
    else
        outside_count="$(printf '%s\n' "$outside" | grep -c . 2>/dev/null || true)"
        fail "all bind mounts come from the temporary tree" "assertion at $(basename "$0"):$LINENO; $outside_count mount source(s) outside the temporary tree"
    fi
    assert_eq "runtime container runs as image uid 1000" "1000" "$(docker exec "$CID" id -u 2>/dev/null || echo unknown)"
fi
assert_eq "state.json is created on first start" "$(printf 'harness-startup.json\nstate.json\nstate.json.lock')" "$(container_ls "data/web")"
assert_meta "state.json" "data/web/state.json" "1000:1000" "600"
assert_meta "state lock file" "data/web/state.json.lock" "1000:1000" "600"
assert_eq "state.json is version 1 with expected inherited structure and no secrets" "ok" "$(state_contract_check)"
STATE_SHA="$(container_sha "data/web/state.json")"
STATE_MTIME="$(container_mtime_ns "data/web/state.json")"
MASTER_SHA="$(container_sha "secrets/web/web_master")"
MASTER_MTIME="$(container_mtime_ns "secrets/web/web_master")"
CERT_SHA="$(container_sha "secrets/web-tls/admin.crt")"
CERT_MTIME="$(container_mtime_ns "secrets/web-tls/admin.crt")"
KEY_SHA="$(container_sha "secrets/web-tls/admin.key")"
KEY_MTIME="$(container_mtime_ns "secrets/web-tls/admin.key")"
PASSWORD_SHA="$(container_sha "data/web-host/admin-password.txt")"
PASSWORD_MTIME="$(container_mtime_ns "data/web-host/admin-password.txt")"
DIGEST_SHA="$(container_sha "secrets/web/web_admin_digest")"
DIGEST_MTIME="$(container_mtime_ns "secrets/web/web_admin_digest")"

# ---------------------------------------------------------------------------
# Login page before authentication: no host/config details, strict headers.
# ---------------------------------------------------------------------------
SCOPE="login-page"
web_curl -D "$TMP/login.headers" -o "$TMP/login.html" -c "$TMP/jar1.txt" "$URL/"
assert_eq "unauthenticated GET / returns 200" "200" "$(head -n1 "$TMP/login.headers" | awk '{print $2}')"
assert_contains "login page shows the admin verification form" "进入管理台" "$TMP/login.html"
assert_contains "login page has a disabled submit for empty input" 'id="login-submit"' "$TMP/login.html"
assert_true "login submit starts disabled" grep -Fq 'id="login-submit" class="primary" type="submit" disabled' "$TMP/login.html"
assert_contains "login page has an error alert area" 'id="login-error"' "$TMP/login.html"
assert_contains "login page has a polite verification status area" 'id="login-status"' "$TMP/login.html"
assert_contains "login page renders Plan A brand card" 'class="lwrap"' "$TMP/login.html"
assert_contains "login page renders Plan A credential card" 'class="lcard"' "$TMP/login.html"
assert_not_contains "login page drops the old centered layout" 'class="center-card"' "$TMP/login.html"
assert_eq "login page does not leak admin password" "ok" "$(password_absent_from_files "$WEB_HOST_DIR" "login.html")"
assert_eq "login page does not leak master key" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_master" "login.html")"
assert_eq "login page does not leak digest" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_admin_digest" "login.html")"
assert_not_contains "login page does not leak host name" "multica-docker" "$TMP/login.html"
assert_not_contains "login page does not leak /workspace" "/workspace" "$TMP/login.html"
assert_no_external_resource_requests "login page has no external resource requests" "$TMP/login.html"
assert_true "login page has no inline script" bash -c '! grep -Fq "<script>" "$1"' _ "$TMP/login.html"
assert_security_headers "login page" "$TMP/login.headers"
web_curl -D "$TMP/appjs.headers" -o "$TMP/app.js" "$URL/static/app.js"
assert_eq "static app.js returns 200" "200" "$(head -n1 "$TMP/appjs.headers" | awk '{print $2}')"
for needle in 'input.value.length === 0' 'if (pending)' 'pending = true' 'submit.disabled = pending ||' 'input.value = ""' 'response.status === 401' 'response.status === 429' 'Retry-After' '无法连接管理服务' '验证中…' 'window.location.assign("/")'; do
    assert_contains "app.js implements $needle" "$needle" "$TMP/app.js"
done
for needle in localStorage sessionStorage document.cookie; do
    assert_not_contains "app.js does not persist input via $needle" "$needle" "$TMP/app.js"
done
assert_true "login page sets __Host-multica_pre cookie" grep -qi '^set-cookie: __Host-multica_pre=' "$TMP/login.headers"
PRE_COOKIE="$(header_value "$TMP/login.headers" "Set-Cookie" | sed -n 's/^__Host-multica_pre=\([^;]*\).*/\1/p')"
if [ -n "$PRE_COOKIE" ]; then pass "pre-session cookie has a random ID"; else fail "pre-session cookie has a random ID"; fi
if header_contains_ci "$TMP/login.headers" "Set-Cookie" "Secure" \
    && header_contains_ci "$TMP/login.headers" "Set-Cookie" "HttpOnly" \
    && header_contains_ci "$TMP/login.headers" "Set-Cookie" "SameSite=Strict" \
    && header_contains_ci "$TMP/login.headers" "Set-Cookie" "Path=/" \
    && header_contains_ci "$TMP/login.headers" "Set-Cookie" "Max-Age=1800"; then
    pass "pre-session cookie has __Host-/Secure/HttpOnly/SameSite=Strict/Path=/ and Max-Age"
else
    fail "pre-session cookie attributes" "assertion at $(basename "$0"):$LINENO; $(cookie_attribute_summary "$TMP/login.headers" "__Host-multica_pre" "Secure HttpOnly SameSite=Strict Path=/ Max-Age=1800")"
fi
if grep -qi '^set-cookie: __Host-multica_pre=.*[Dd]omain=' "$TMP/login.headers"; then
    fail "pre-session cookie has no Domain attribute"
else
    pass "pre-session cookie has no Domain attribute"
fi
PRE_CSRF="$(extract_csrf_input "$TMP/login.html")"
if [ -n "$PRE_CSRF" ]; then pass "login form carries a pre-session CSRF token"; else fail "login form carries a pre-session CSRF token"; fi

# Unauthenticated API must not reveal configuration or host details.
web_curl -D "$TMP/api-unauth.headers" -o "$TMP/api-unauth.json" -w '%{http_code}' "$URL/api/overview" >"$TMP/api-unauth.code"
assert_eq "unauthenticated /api/overview returns 401" "401" "$(cat "$TMP/api-unauth.code")"
assert_contains "unauthenticated API returns a generic error" '"error":"unauthorized"' "$TMP/api-unauth.json"
assert_not_contains "unauthenticated API does not leak host" "multica-docker" "$TMP/api-unauth.json"
assert_eq "unauthenticated API does not leak password" "ok" "$(password_absent_from_files "$WEB_HOST_DIR" "api-unauth.json")"
assert_security_headers "unauthenticated API" "$TMP/api-unauth.headers"

# Host validation: reject non-loopback Host, accept loopback with host port.
web_curl -H "Host: evil.example" -o "$TMP/badhost.body" -w '%{http_code}' "$URL/" >"$TMP/badhost.code"
assert_eq "Host mismatch returns 421" "421" "$(cat "$TMP/badhost.code")"
assert_not_contains "bad Host response leaks no host details" "multica-docker" "$TMP/badhost.body"
web_curl -H "Host: localhost:${WEB_PORT}" -o "$TMP/localhost.html" -w '%{http_code}' "$URL/" >"$TMP/localhost.code"
assert_eq "loopback Host with the published port is accepted" "200" "$(cat "$TMP/localhost.code")"

# Wrong password rate limit, including spoofed forwarding headers.
SCOPE="login-rate-limit"
for attempt in 1 2 3 4 5; do
    code="$(web_curl -b "$TMP/jar1.txt" -c "$TMP/jar1.txt" \
        -H "Origin: https://127.0.0.1:${WEB_PORT}" \
        -H "X-Forwarded-For: 198.51.100.${attempt}" \
        -H "X-Real-IP: 203.0.113.${attempt}" \
        --data-urlencode "csrf_token=${PRE_CSRF}" \
        --data-urlencode "password=wrong-password-${attempt}" \
        -D "$TMP/wrong.headers" -o "$TMP/wrong.html" -w '%{http_code}' "$URL/login" 2>/dev/null)"
    assert_eq "wrong password attempt ${attempt} returns 401" "401" "$code"
done
assert_contains "wrong-password page reports the generic error" "管理凭据不正确" "$TMP/wrong.html"
assert_not_contains "wrong-password page does not echo the password" "wrong-password-1" "$TMP/wrong.html"
if grep -qi '^set-cookie: __Host-multica_session=' "$TMP/wrong.headers"; then fail "wrong password does not set a session cookie"; else pass "wrong password does not set a session cookie"; fi
password_login "$WEB_HOST_DIR" "$TMP/jar1.txt" "$PRE_CSRF" "https://127.0.0.1:${WEB_PORT}" \
    "$TMP/limited.headers" "$TMP/limited.html" "$TMP/limited.code" \
    -H "X-Forwarded-For: 203.0.113.250" \
    -H "X-Real-IP: 203.0.113.251"
assert_eq "rate-limited correct login returns 429 despite spoofed forwarding headers" "429" "$(cat "$TMP/limited.code")"
assert_contains "rate-limited page shows actionable retry text" "秒后重试" "$TMP/limited.html"
if header_value "$TMP/limited.headers" "Retry-After" | grep -Eq '^[1-9][0-9]*$'; then
    pass "429 response includes Retry-After"
else
    fail "429 response includes Retry-After"
fi
if grep -qi '^set-cookie: __Host-multica_session=' "$TMP/limited.headers"; then fail "rate-limited login sets no session cookie"; else pass "rate-limited login sets no session cookie"; fi
# The production limiter is fixed at 5 failures per minute; recover after the
# 429 by recreating the service instead of relying on a shortened test window.
compose_cmd up -d --no-build --force-recreate >"$TMP/rate-limit-reset.up.log" 2>&1 \
    && pass "service recreate resets the in-memory login rate limit" \
    || fail "service recreate resets the in-memory login rate limit" "$(failure_detail "$TMP/rate-limit-reset.up.log" "$LINENO")"
if wait_http_ready; then pass "admin endpoint is ready after rate-limit reset"; else fail "admin endpoint is ready after rate-limit reset"; fi
web_curl -D "$TMP/pre-rate-reset.headers" -c "$TMP/jar1.txt" -o "$TMP/pre-rate-reset.html" "$URL/" >/dev/null 2>&1
PRE_CSRF="$(extract_csrf_input "$TMP/pre-rate-reset.html")"
PRE_COOKIE="$(header_value "$TMP/pre-rate-reset.headers" "Set-Cookie" | sed -n 's/^__Host-multica_pre=\([^;]*\).*/\1/p')"
if [ -n "$PRE_CSRF" ] && [ -n "$PRE_COOKIE" ]; then
    pass "fresh pre-session obtained after rate-limit reset"
else
    fail "fresh pre-session obtained after rate-limit reset"
fi

SCOPE="login-session"
# Cross-site login write is rejected even with a valid pre-session token.
web_curl -c "$TMP/jar-cross.txt" -o "$TMP/cross-pre.html" "$URL/" >/dev/null 2>&1
CROSS_CSRF="$(extract_csrf_input "$TMP/cross-pre.html")"
password_login "$WEB_HOST_DIR" "$TMP/jar-cross.txt" "$CROSS_CSRF" "https://evil.example" \
    "$TMP/cross-login.headers" "$TMP/cross-login.body" "$TMP/cross-login.code"
assert_eq "cross-origin login POST returns 403" "403" "$(cat "$TMP/cross-login.code")"
if grep -qi '^set-cookie: __Host-multica_session=' "$TMP/cross-login.headers"; then fail "cross-origin login sets no session cookie"; else pass "cross-origin login sets no session cookie"; fi

# Correct login after the rate-limit reset using the container-read password.
password_login "$WEB_HOST_DIR" "$TMP/jar1.txt" "$PRE_CSRF" "https://127.0.0.1:${WEB_PORT}" \
    "$TMP/login-ok.headers" "$TMP/login-ok.body" "$TMP/login-ok.code"
assert_eq "correct login returns 303" "303" "$(cat "$TMP/login-ok.code")"
assert_redirect_to_root "login redirects to /" "$TMP/login-ok.headers" "$LINENO"
SESSION_COOKIE="$(grep -i '^set-cookie: __Host-multica_session=' "$TMP/login-ok.headers" | sed -n 's/^[Ss]et-[Cc]ookie: __Host-multica_session=\([^;]*\).*/\1/p' | tr -d '\r')"
if [ -n "$SESSION_COOKIE" ] && [ "$SESSION_COOKIE" != "$PRE_COOKIE" ]; then
    pass "login rotates to a fresh session ID"
else
    fail "login rotates to a fresh session ID"
fi
if grep -i '^set-cookie: __Host-multica_session=' "$TMP/login-ok.headers" | grep -Fq 'Secure' \
    && grep -i '^set-cookie: __Host-multica_session=' "$TMP/login-ok.headers" | grep -Fq 'HttpOnly' \
    && grep -i '^set-cookie: __Host-multica_session=' "$TMP/login-ok.headers" | grep -Fq 'SameSite=Strict' \
    && grep -i '^set-cookie: __Host-multica_session=' "$TMP/login-ok.headers" | grep -Fq 'Path=/' \
    && grep -i '^set-cookie: __Host-multica_session=' "$TMP/login-ok.headers" | grep -Fq 'Max-Age=28800'; then
    pass "session cookie has __Host-/Secure/HttpOnly/SameSite=Strict/Path=/ and Max-Age"
else
    fail "session cookie attributes" "assertion at $(basename "$0"):$LINENO; $(cookie_attribute_summary "$TMP/login-ok.headers" "__Host-multica_session" "Secure HttpOnly SameSite=Strict Path=/ Max-Age=28800")"
fi
if grep -i '^set-cookie: __Host-multica_session=' "$TMP/login-ok.headers" | grep -q '[Dd]omain='; then
    fail "session cookie has no Domain attribute"
else
    pass "session cookie has no Domain attribute"
fi
if grep -i '^set-cookie: __Host-multica_pre=' "$TMP/login-ok.headers" | grep -q 'Max-Age=0'; then
    pass "login clears the pre-session cookie"
else
    fail "login clears the pre-session cookie"
fi

SCOPE="overview"
web_curl -b "$TMP/jar1.txt" -D "$TMP/overview.headers" -o "$TMP/overview.html" -w '%{http_code}' "$URL/" >"$TMP/overview.code"
assert_eq "authenticated GET / returns overview 200" "200" "$(cat "$TMP/overview.code")"
assert_contains "overview shows the heading" "运行概览" "$TMP/overview.html"
assert_true "overview updated time uses admin format with exact title" grep -Eq '<time title="[0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2} [^"]+" datetime="[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(Z|[+-][0-9]{2}:[0-9]{2}|&#43;[0-9]{2}:[0-9]{2})">([0-9]{4}-)?[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}</time>' "$TMP/overview.html"
assert_contains "overview renders Plan A sidebar shell" 'class="shell"' "$TMP/overview.html"
assert_contains "overview renders Plan A summary tiles" 'class="tiles"' "$TMP/overview.html"
assert_contains "overview renders Plan A Multica card" 'id="overview-multica-card"' "$TMP/overview.html"
assert_contains "overview renders Plan A CLI table hooks" 'data-cli-list' "$TMP/overview.html"
assert_contains "overview marks the state store ready" 'data-state-status="ready"' "$TMP/overview.html"
assert_not_contains "ready overview has no manual recovery banner" "需人工恢复" "$TMP/overview.html"
assert_contains "overview shows the recent-login empty state" "暂无记录" "$TMP/overview.html"
assert_contains "overview shows the not-started empty state" "未启动" "$TMP/overview.html"
assert_contains "overview shows the explicit default workspace empty state" "默认工作区未设置" "$TMP/overview.html"
assert_contains "overview shows the sync empty state" "尚未同步" "$TMP/overview.html"
assert_contains "overview shows no-tool-selected empty state" "未选择工具" "$TMP/overview.html"
assert_contains "overview lists the host name" "multica-docker" "$TMP/overview.html"
assert_contains "overview lists the profile" "main" "$TMP/overview.html"
assert_contains "overview lists the four CLIs" "命令行工具" "$TMP/overview.html"
assert_true "overview shows current instance uptime" grep -Eq '运行 [0-9]+ (秒|分|小时|天)' "$TMP/overview.html"
assert_eq "overview does not leak admin password" "ok" "$(password_absent_from_files "$WEB_HOST_DIR" "overview.html")"
assert_eq "overview does not leak master key" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_master" "overview.html")"
assert_eq "overview does not leak digest" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_admin_digest" "overview.html")"
assert_no_external_resource_requests "overview has no external resource requests" "$TMP/overview.html"
assert_security_headers "overview" "$TMP/overview.headers"
SESSION_CSRF="$(extract_csrf_meta "$TMP/overview.html")"
if [ -n "$SESSION_CSRF" ] && [ "$SESSION_CSRF" != "$PRE_CSRF" ]; then
    pass "login rotates the CSRF token to a session-bound value"
else
    fail "login rotates the CSRF token to a session-bound value"
fi

fetch_ready_overview_api() {
    local prefix="$1"
    web_curl -b "$TMP/jar1.txt" -D "$TMP/${prefix}.headers" -o "$TMP/${prefix}.json" -w '%{http_code}' "$URL/api/overview" >"$TMP/${prefix}.code"
}
fetch_ready_overview_api "api"
assert_eq "authenticated /api/overview returns 200" "200" "$(cat "$TMP/api.code")"
assert_security_headers "authenticated API" "$TMP/api.headers"
if python3 - "$TMP/api.json" <<'PY'
import json
import sys
text = open(sys.argv[1], encoding="utf-8").read()
data = json.loads(text)
names = [cli.get("name") for cli in data.get("clis", [])]
state = data.get("state", {})
ok = (
    data.get("hostname") == "multica-docker"
    and data.get("user")
    and data.get("workdir")
    and data.get("device")
    and data.get("profile") == "main"
    and data.get("default_workspace") == ""
    and data.get("uptime")
    and state.get("status") == "ready"
    and state.get("label") == "状态正常"
    and len(data.get("mounts", [])) == 5
    and len(data.get("clis", [])) == 4
    and names == ["multica", "claude", "codex", "dsh"]
    and all(cli.get("status") for cli in data.get("clis", []))
)
sys.exit(0 if ok else 1)
PY
then
    pass "overview JSON has host, state, mounts and four CLIs"
else
    fail "overview JSON has host, state, mounts and four CLIs" "$(json_failure_summary "$TMP/api.json" "$TMP/api.code" overview "$LINENO")"
fi
assert_eq "password never appears in pages or API" "ok" "$(password_absent_from_files "$WEB_HOST_DIR" "overview.html" "api.json")"
assert_eq "digest never appears in pages or API" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_admin_digest" "overview.html" "api.json")"
assert_eq "master key never appears in pages or API" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_master" "overview.html" "api.json")"
assert_eq "private key never appears in pages or API" "ok" "$(fixture_secret_absent_from_files "project/secrets/web-tls/admin.key" "overview.html" "api.json")"

# Cross-origin writes and logout CSRF.
SCOPE="origin-csrf-logout"
web_curl -b "$TMP/jar1.txt" -H "Origin: https://evil.example" \
    --data-urlencode "csrf_token=${SESSION_CSRF}" \
    -D "$TMP/cross-logout.headers" -o "$TMP/cross-logout.body" -w '%{http_code}' "$URL/logout" >"$TMP/cross-logout.code"
assert_eq "cross-origin logout POST returns 403" "403" "$(cat "$TMP/cross-logout.code")"
web_curl -b "$TMP/jar1.txt" -o /dev/null -w '%{http_code}' "$URL/api/overview" >"$TMP/still-auth.code"
assert_eq "session survives rejected cross-origin logout" "200" "$(cat "$TMP/still-auth.code")"
web_curl -b "$TMP/jar1.txt" -H "Origin: https://127.0.0.1:${WEB_PORT}" \
    --data-urlencode "csrf_token=wrong-csrf" \
    -o /dev/null -w '%{http_code}' "$URL/logout" >"$TMP/bad-csrf.code"
assert_eq "logout with wrong CSRF returns 403" "403" "$(cat "$TMP/bad-csrf.code")"
# Match the browser's native form POST under Referrer-Policy: same-origin:
# session Cookie, session-bound CSRF, exact same-origin Origin, no Referer.
web_curl -b "$TMP/jar1.txt" -c "$TMP/jar1.txt" -H "Origin: https://127.0.0.1:${WEB_PORT}" \
    -H "Referer:" --data-urlencode "csrf_token=${SESSION_CSRF}" \
    -D "$TMP/logout.headers" -o /dev/null -w '%{http_code}' "$URL/logout" >"$TMP/logout.code"
assert_eq "browser-style native form logout returns 303" "303" "$(cat "$TMP/logout.code")"
assert_redirect_to_root "logout redirects to /" "$TMP/logout.headers" "$LINENO"
if grep -i '^set-cookie: __Host-multica_session=' "$TMP/logout.headers" | grep -q 'Max-Age=0'; then
    pass "logout clears the session cookie"
else
    fail "logout clears the session cookie"
fi
web_curl -b "$TMP/jar1.txt" -o "$TMP/after-logout.json" -w '%{http_code}' "$URL/api/overview" >"$TMP/after-logout.code"
assert_eq "logged-out session is rejected" "401" "$(cat "$TMP/after-logout.code")"
assert_not_contains "logged-out API returns no overview data" "multica-docker" "$TMP/after-logout.json"
web_curl -b "$TMP/jar1.txt" -o "$TMP/after-logout.html" -w '%{http_code}' "$URL/" >"$TMP/after-logout-page.code"
assert_eq "expired/logged-out page returns to verification" "200" "$(cat "$TMP/after-logout-page.code")"
assert_contains "expired/logged-out page shows verification form" "进入管理台" "$TMP/after-logout.html"
assert_not_contains "expired/logged-out page exposes no overview" "运行概览" "$TMP/after-logout.html"

# ---------------------------------------------------------------------------
# Recreate: session invalidated, certificate/password/digest/master preserved
# ---------------------------------------------------------------------------
SCOPE="recreate"
# Log in again so an in-memory session exists across the recreate.
web_curl -c "$TMP/jar2.txt" -o "$TMP/pre2.html" "$URL/" >/dev/null 2>&1
PRE2_CSRF="$(extract_csrf_input "$TMP/pre2.html")"
password_login "$WEB_HOST_DIR" "$TMP/jar2.txt" "$PRE2_CSRF" "https://127.0.0.1:${WEB_PORT}" \
    "$TMP/login2.headers" /dev/null "$TMP/login2.code"
assert_eq "second login before recreate returns 303" "303" "$(cat "$TMP/login2.code")"
capture_logs "before recreate"
compose_cmd up -d --no-build --force-recreate >"$TMP/recreate.log" 2>&1 \
    && pass "docker compose force-recreate succeeds" \
    || fail "docker compose force-recreate succeeds" "$(failure_detail "$TMP/recreate.log" "$LINENO")"
if wait_http_ready; then pass "admin endpoint is ready after recreate"; else fail "admin endpoint is ready after recreate"; fi
CID="$(compose_cmd ps -q runtime 2>/dev/null | head -n1)"
assert_eq "certificate is preserved across recreate" "$CERT_SHA" "$(container_sha "secrets/web-tls/admin.crt")"
assert_eq "private key is preserved across recreate" "$KEY_SHA" "$(container_sha "secrets/web-tls/admin.key")"
assert_eq "password is preserved across recreate" "$PASSWORD_SHA" "$(container_sha "data/web-host/admin-password.txt")"
assert_eq "digest is preserved across recreate" "$DIGEST_SHA" "$(container_sha "secrets/web/web_admin_digest")"
assert_eq "master key is preserved across recreate" "$MASTER_SHA" "$(container_sha "secrets/web/web_master")"
web_curl -b "$TMP/jar2.txt" -o "$TMP/recreate-api.json" -w '%{http_code}' "$URL/api/overview" >"$TMP/recreate-api.code"
assert_eq "session from before recreate is invalid after recreate" "401" "$(cat "$TMP/recreate-api.code")"
# Re-running web-init is idempotent and leaves cert/credentials/master/state intact.
STATE_SHA="$(container_sha "data/web/state.json")"
STATE_MTIME="$(container_mtime_ns "data/web/state.json")"
if run_web_init "$TMP/init2.log"; then
    pass "second web-init succeeds"
else
    fail "second web-init succeeds"
fi
assert_eq "certificate bytes unchanged by second web-init" "$CERT_SHA" "$(container_sha "secrets/web-tls/admin.crt")"
assert_eq "certificate mtime unchanged by second web-init" "$CERT_MTIME" "$(container_mtime_ns "secrets/web-tls/admin.crt")"
assert_eq "private key bytes unchanged by second web-init" "$KEY_SHA" "$(container_sha "secrets/web-tls/admin.key")"
assert_eq "private key mtime unchanged by second web-init" "$KEY_MTIME" "$(container_mtime_ns "secrets/web-tls/admin.key")"
assert_eq "password bytes unchanged by second web-init" "$PASSWORD_SHA" "$(container_sha "data/web-host/admin-password.txt")"
assert_eq "password mtime unchanged by second web-init" "$PASSWORD_MTIME" "$(container_mtime_ns "data/web-host/admin-password.txt")"
assert_eq "digest bytes unchanged by second web-init" "$DIGEST_SHA" "$(container_sha "secrets/web/web_admin_digest")"
assert_eq "digest mtime unchanged by second web-init" "$DIGEST_MTIME" "$(container_mtime_ns "secrets/web/web_admin_digest")"
assert_eq "master key bytes unchanged by second web-init" "$MASTER_SHA" "$(container_sha "secrets/web/web_master")"
assert_eq "master key mtime unchanged by second web-init" "$MASTER_MTIME" "$(container_mtime_ns "secrets/web/web_master")"
assert_eq "state snapshot bytes unchanged by second web-init" "$STATE_SHA" "$(container_sha "data/web/state.json")"
assert_eq "state snapshot mtime unchanged by second web-init" "$STATE_MTIME" "$(container_mtime_ns "data/web/state.json")"
assert_eq "multica_pat bytes unchanged by second web-init" "$PAT_SHA" "$(container_sha "secrets/web/multica_pat")"
assert_eq "multica_pat mtime unchanged by second web-init" "$PAT_MTIME" "$(container_mtime_ns "secrets/web/multica_pat")"
# Login still works with the preserved password (and new in-memory session).
web_curl -c "$TMP/jar3.txt" -o "$TMP/pre3.html" "$URL/" >/dev/null 2>&1
PRE3_CSRF="$(extract_csrf_input "$TMP/pre3.html")"
password_login "$WEB_HOST_DIR" "$TMP/jar3.txt" "$PRE3_CSRF" "https://127.0.0.1:${WEB_PORT}" \
    /dev/null /dev/null "$TMP/login3.code"
assert_eq "login still works after recreate with preserved password" "303" "$(cat "$TMP/login3.code")"
capture_logs "after recreate"

# Helpers for the real physical move / read-only scenarios.
login_as_admin() {
    local prefix="$1" password_dir="${2:-$WEB_HOST_DIR}" csrf code
    web_curl -c "$TMP/$prefix.jar" -o "$TMP/$prefix.pre.html" "$URL/" >/dev/null 2>&1
    csrf="$(extract_csrf_input "$TMP/$prefix.pre.html")"
    password_login "$password_dir" "$TMP/$prefix.jar" "$csrf" "https://127.0.0.1:${WEB_PORT}" \
        "$TMP/$prefix.login.headers" "$TMP/$prefix.login.body" "$TMP/$prefix.login.code"
    code="$(cat "$TMP/$prefix.login.code")"
    assert_eq "$prefix admin login with password read through image container returns 303" "303" "$code"
}

attempt_login_with() {
    local prefix="$1" password_dir="$2" csrf
    web_curl -c "$TMP/$prefix.jar" -o "$TMP/$prefix.pre.html" "$URL/" >/dev/null 2>&1
    csrf="$(extract_csrf_input "$TMP/$prefix.pre.html")"
    password_login "$password_dir" "$TMP/$prefix.jar" "$csrf" "https://127.0.0.1:${WEB_PORT}" \
        "$TMP/$prefix.login.headers" "$TMP/$prefix.login.body" "$TMP/$prefix.login.code"
    cat "$TMP/$prefix.login.code" 2>/dev/null || true
}

fetch_overview_as() {
    local prefix="$1"
    web_curl -b "$TMP/$prefix.jar" -D "$TMP/$prefix.overview.headers" -o "$TMP/$prefix.overview.html" -w '%{http_code}' "$URL/" >"$TMP/$prefix.overview.code"
    web_curl -b "$TMP/$prefix.jar" -D "$TMP/$prefix.api.headers" -o "$TMP/$prefix.api.json" -w '%{http_code}' "$URL/api/overview" >"$TMP/$prefix.api.code"
    assert_eq "$prefix overview page returns 200" "200" "$(cat "$TMP/$prefix.overview.code")"
    assert_eq "$prefix overview API returns 200" "200" "$(cat "$TMP/$prefix.api.code")"
}

assert_readonly_overview() {
    local prefix="$1" reason="$2" message_needle="$3" recovery_needle="$4"
    local html="$TMP/$prefix.overview.html" api="$TMP/$prefix.api.json"
    assert_contains "$prefix read-only HTML status attribute" 'data-state-status="read_only"' "$html"
    assert_contains "$prefix read-only priority banner" "需人工恢复 · 状态只读待恢复" "$html"
    assert_contains "$prefix read-only primary action" "查看恢复步骤" "$html"
    assert_contains "$prefix read-only reason message" "$message_needle" "$html"
    assert_contains "$prefix read-only recovery guidance" "$recovery_needle" "$html"
    assert_true "$prefix read-only overview still shows current uptime" grep -Eq '运行 [0-9]+ (秒|分|小时|天)' "$html"
    for forbidden in "状态正常" "未配置" "未初始化" "继承"; do
        assert_not_contains "$prefix read-only HTML has no $forbidden fallback" "$forbidden" "$html"
    done
    assert_not_contains "$prefix read-only HTML leaks no secret master path" "/run/secrets" "$html"
    assert_not_contains "$prefix read-only API leaks no secret master path" "/run/secrets" "$api"
    if python3 - "$api" "$reason" <<'PY'
import json
import sys
data = json.load(open(sys.argv[1], encoding="utf-8"))
state = data.get("state", {})
ok = (
    state.get("status") == "read_only"
    and state.get("label") == "状态只读待恢复"
    and state.get("priority") == "需人工恢复"
    and state.get("primary_action") == "查看恢复步骤"
    and state.get("reason") == sys.argv[2]
    and bool(state.get("message"))
    and bool(state.get("recovery"))
    and bool(data.get("uptime"))
)
sys.exit(0 if ok else 1)
PY
    then
        pass "$prefix read-only API reports sanitized reason $reason and recovery"
    else
        fail "$prefix read-only API reports sanitized reason $reason and recovery" "$(json_failure_summary "$api" "$TMP/$prefix.api.code" readonly "$LINENO" "$reason")"
    fi
}

assert_http_closed() {
    local desc="$1"
    if web_curl --max-time 2 -o /dev/null "$URL" 2>/dev/null; then
        fail "$desc"
    else
        pass "$desc"
    fi
}

# ---------------------------------------------------------------------------
# Real Compose move 1: move digest source; state preserved; listener disabled;
# web-init fills only the missing digest from the existing password.
# ---------------------------------------------------------------------------
SCOPE="move-digest"
assert_true "digest source can be physically moved out" fixture_move "project/secrets/web/web_admin_digest" "moved/web_admin_digest"
assert_eq "secrets/web contains the PAT and master key while digest is moved" "$(printf 'multica_pat\nweb_master')" "$(container_ls "secrets/web")"
STATE_SHA="$(container_sha "data/web/state.json")"
STATE_MTIME="$(container_mtime_ns "data/web/state.json")"
capture_logs "before moving digest"
compose_cmd up -d --no-build --force-recreate >"$TMP/move-digest.up.log" 2>&1 \
    && pass "compose starts with digest source moved" \
    || fail "compose starts with digest source moved" "$(failure_detail "$TMP/move-digest.up.log" "$LINENO")"
if wait_log_contains "admin listener disabled"; then pass "moved digest logs admin listener disabled"; else fail "moved digest logs admin listener disabled"; fi
sleep 1
CID="$(compose_cmd ps -q runtime 2>/dev/null | head -n1)"
assert_true "serve stays running when digest source is moved" container_running
assert_http_closed "admin listener is closed when digest source is moved"
assert_eq "state snapshot bytes unchanged with moved digest" "$STATE_SHA" "$(container_sha "data/web/state.json")"
assert_eq "state snapshot mtime unchanged with moved digest" "$STATE_MTIME" "$(container_mtime_ns "data/web/state.json")"
capture_logs "moved digest"
if run_web_init "$TMP/init-fill-digest.log"; then
    pass "explicit web-init fills the missing digest from the existing password"
else
    fail "explicit web-init fills the missing digest from the existing password" "$(failure_detail "$TMP/init-fill-digest.log" "$LINENO")"
fi
assert_meta "regenerated digest" "secrets/web/web_admin_digest" "1000:1000" "600"
assert_eq "web-init generated a new digest while preserving the password" "ok" "$(fixture_files_differ "moved/web_admin_digest" "project/secrets/web/web_admin_digest")"
assert_eq "web-init digest format remains PBKDF2-HMAC-SHA256" "ok" "$(digest_format_check)"
assert_eq "regenerated digest does not contain the password" "ok" "$(digest_does_not_contain_password)"
assert_eq "admin password still matches the regenerated digest" "ok" "$(password_matches_digest_check "$WEB_HOST_DIR")"
assert_eq "fill-digest output does not print the password" "ok" "$(password_absent_from_files "$WEB_HOST_DIR" "init-fill-digest.log")"
assert_eq "fill-digest output does not print the new digest" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_admin_digest" "init-fill-digest.log")"
assert_eq "fill-digest output does not print the old digest" "ok" "$(fixture_secret_absent_from_files "moved/web_admin_digest" "init-fill-digest.log")"
assert_eq "fill-digest output does not print the master key" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_master" "init-fill-digest.log")"
assert_eq "fill-digest output does not print the private key" "ok" "$(fixture_secret_absent_from_files "project/secrets/web-tls/admin.key" "init-fill-digest.log")"
assert_eq "password bytes unchanged when filling missing digest" "$PASSWORD_SHA" "$(container_sha "data/web-host/admin-password.txt")"
assert_eq "password mtime unchanged when filling missing digest" "$PASSWORD_MTIME" "$(container_mtime_ns "data/web-host/admin-password.txt")"
assert_eq "certificate bytes unchanged when filling missing digest" "$CERT_SHA" "$(container_sha "secrets/web-tls/admin.crt")"
assert_eq "certificate mtime unchanged when filling missing digest" "$CERT_MTIME" "$(container_mtime_ns "secrets/web-tls/admin.crt")"
assert_eq "key bytes unchanged when filling missing digest" "$KEY_SHA" "$(container_sha "secrets/web-tls/admin.key")"
assert_eq "key mtime unchanged when filling missing digest" "$KEY_MTIME" "$(container_mtime_ns "secrets/web-tls/admin.key")"
assert_eq "master key bytes unchanged when filling missing digest" "$MASTER_SHA" "$(container_sha "secrets/web/web_master")"
assert_eq "master key mtime unchanged when filling missing digest" "$MASTER_MTIME" "$(container_mtime_ns "secrets/web/web_master")"
assert_eq "state snapshot bytes unchanged when filling missing digest" "$STATE_SHA" "$(container_sha "data/web/state.json")"
assert_eq "state snapshot mtime unchanged when filling missing digest" "$STATE_MTIME" "$(container_mtime_ns "data/web/state.json")"
DIGEST_SHA="$(container_sha "secrets/web/web_admin_digest")"
DIGEST_MTIME="$(container_mtime_ns "secrets/web/web_admin_digest")"
if fixture_remove "moved/web_admin_digest"; then :; fi
compose_cmd up -d --no-build --force-recreate >"$TMP/after-digest.up.log" 2>&1 \
    && pass "compose restarts after digest is regenerated" \
    || fail "compose restarts after digest is regenerated" "$(failure_detail "$TMP/after-digest.up.log" "$LINENO")"
if wait_http_ready; then pass "admin endpoint is ready after digest recovery"; else fail "admin endpoint is ready after digest recovery"; fi
login_as_admin "digest-recovered"
capture_logs "digest recovered"

# ---------------------------------------------------------------------------
# Real Compose move 2: move certificate source; listener disabled; partial
# cert/key pair refuses web-init without overwriting the existing key.
# ---------------------------------------------------------------------------
SCOPE="move-cert"
STATE_SHA="$(container_sha "data/web/state.json")"
STATE_MTIME="$(container_mtime_ns "data/web/state.json")"
assert_true "certificate source can be physically moved out" fixture_move "project/secrets/web-tls/admin.crt" "moved/admin.crt"
assert_eq "secrets/web-tls contains only admin.key while cert is moved" "admin.key" "$(container_ls "secrets/web-tls")"
capture_logs "before moving cert"
compose_cmd up -d --no-build --force-recreate >"$TMP/move-cert.up.log" 2>&1 \
    && pass "compose starts with certificate source moved" \
    || fail "compose starts with certificate source moved" "$(failure_detail "$TMP/move-cert.up.log" "$LINENO")"
if wait_log_contains "admin listener disabled"; then pass "moved certificate logs admin listener disabled"; else fail "moved certificate logs admin listener disabled"; fi
sleep 1
CID="$(compose_cmd ps -q runtime 2>/dev/null | head -n1)"
assert_true "serve stays running when certificate source is moved" container_running
assert_http_closed "admin listener is closed when certificate source is moved"
assert_eq "state snapshot bytes unchanged with moved certificate" "$STATE_SHA" "$(container_sha "data/web/state.json")"
assert_eq "state snapshot mtime unchanged with moved certificate" "$STATE_MTIME" "$(container_mtime_ns "data/web/state.json")"
if run_web_init "$TMP/init-partial-cert.log"; then
    fail "web-init refuses an incomplete certificate/key pair"
else
    pass "web-init refuses an incomplete certificate/key pair"
fi
assert_true "web-init error tells the operator to restore the missing half" grep -Eqi 'restore|incomplete|certificate/key pair' "$TMP/init-partial-cert.log"
assert_eq "secrets/web-tls still contains only admin.key after refused init" "admin.key" "$(container_ls "secrets/web-tls")"
assert_eq "key bytes unchanged after refused partial init" "$KEY_SHA" "$(container_sha "secrets/web-tls/admin.key")"
assert_eq "key mtime unchanged after refused partial init" "$KEY_MTIME" "$(container_mtime_ns "secrets/web-tls/admin.key")"
assert_eq "state snapshot bytes unchanged after refused partial init" "$STATE_SHA" "$(container_sha "data/web/state.json")"
assert_eq "password bytes unchanged after refused partial init" "$PASSWORD_SHA" "$(container_sha "data/web-host/admin-password.txt")"
assert_eq "master key unchanged after refused partial init" "$MASTER_SHA" "$(container_sha "secrets/web/web_master")"
capture_logs "moved certificate"
assert_true "certificate source can be moved back" fixture_move "moved/admin.crt" "project/secrets/web-tls/admin.crt"
assert_eq "restored certificate bytes match original" "$CERT_SHA" "$(container_sha "secrets/web-tls/admin.crt")"
compose_cmd up -d --no-build --force-recreate >"$TMP/after-cert.up.log" 2>&1 \
    && pass "compose restarts after certificate is restored" \
    || fail "compose restarts after certificate is restored" "$(failure_detail "$TMP/after-cert.up.log" "$LINENO")"
if wait_http_ready; then pass "admin endpoint is ready after certificate recovery"; else fail "admin endpoint is ready after certificate recovery"; fi
login_as_admin "cert-recovered"
capture_logs "certificate recovered"

# ---------------------------------------------------------------------------
# Digest-only recovery: only the digest remains. The live service keeps
# verifying the original password from the deployment backup directory;
# explicit web-init refuses to recreate a password and leaves the digest
# untouched; explicit --rotate-admin-password creates a fresh matching pair
# and restart invalidates existing sessions.
# ---------------------------------------------------------------------------
SCOPE="digest-only-password-missing"
STATE_SHA="$(container_sha "data/web/state.json")"
STATE_MTIME="$(container_mtime_ns "data/web/state.json")"
TLS_DIR_META="$(container_meta "secrets/web-tls")"
STATE_DIR_META="$(container_meta "data/web")"
CERT_SHA="$(container_sha "secrets/web-tls/admin.crt")"
CERT_MTIME="$(container_mtime_ns "secrets/web-tls/admin.crt")"
KEY_SHA="$(container_sha "secrets/web-tls/admin.key")"
KEY_MTIME="$(container_mtime_ns "secrets/web-tls/admin.key")"
MASTER_SHA="$(container_sha "secrets/web/web_master")"
MASTER_MTIME="$(container_mtime_ns "secrets/web/web_master")"
DIGEST_SHA="$(container_sha "secrets/web/web_admin_digest")"
DIGEST_MTIME="$(container_mtime_ns "secrets/web/web_admin_digest")"
login_as_admin "digest-only-before"
if fixture_copy "project/data/web-host/admin-password.txt" "password-backup/admin-password.txt"; then
    pass "original password can be backed up for digest-only recovery"
else
    fail "original password can be backed up for digest-only recovery"
fi
assert_eq "password backup metadata" "1000:1000 600" "$(fixture_meta "password-backup/admin-password.txt")"
if fixture_copy "project/secrets/web/web_admin_digest" "moved/digest.before-digest-only"; then
    pass "digest can be backed up before digest-only rotation"
else
    fail "digest can be backed up before digest-only rotation"
fi
if fixture_remove "project/data/web-host/admin-password.txt"; then
    pass "original password source can be removed from the deployment directory"
else
    fail "original password source can be removed from the deployment directory"
fi
assert_eq "data/web-host keeps only the lock file when the digest remains" ".web-init.lock" "$(container_ls "data/web-host")"
assert_eq "secrets/web still contains the PAT, digest and master key" "$(printf 'multica_pat\nweb_admin_digest\nweb_master')" "$(container_ls "secrets/web")"
login_as_admin "digest-only-live" "$PASSWORD_BACKUP_DIR"
capture_logs "before digest-only refused"
if run_web_init "$TMP/init-digest-only-refused.log"; then
    fail "web-init refuses digest-only recovery without an explicit password"
else
    pass "web-init refuses digest-only recovery without an explicit password"
fi
if grep -Fqi 'restore the original admin password from backup' "$TMP/init-digest-only-refused.log" \
    && grep -Fq -- '--rotate-admin-password' "$TMP/init-digest-only-refused.log"; then
    pass "digest-only refusal guides restoring the original password or explicit rotation"
else
    fail "digest-only refusal guides restoring the original password or explicit rotation" "$(failure_detail "$TMP/init-digest-only-refused.log" "$LINENO")"
fi
assert_eq "digest-only refusal does not recreate the password file" ".web-init.lock" "$(container_ls "data/web-host")"
assert_eq "digest-only refusal leaves digest bytes unchanged" "$DIGEST_SHA" "$(container_sha "secrets/web/web_admin_digest")"
assert_eq "digest-only refusal leaves digest mtime unchanged" "$DIGEST_MTIME" "$(container_mtime_ns "secrets/web/web_admin_digest")"
assert_eq "digest-only refusal leaves certificate unchanged" "$CERT_SHA" "$(container_sha "secrets/web-tls/admin.crt")"
assert_eq "digest-only refusal leaves private key unchanged" "$KEY_SHA" "$(container_sha "secrets/web-tls/admin.key")"
assert_eq "digest-only refusal leaves master key unchanged" "$MASTER_SHA" "$(container_sha "secrets/web/web_master")"
assert_eq "digest-only refusal leaves state snapshot unchanged" "$STATE_SHA" "$(container_sha "data/web/state.json")"
assert_eq "digest-only refusal output does not print the backup password" "ok" "$(password_absent_from_files "$PASSWORD_BACKUP_DIR" "init-digest-only-refused.log")"
assert_eq "digest-only refusal output does not print the digest" "ok" "$(fixture_secret_absent_from_files "moved/digest.before-digest-only" "init-digest-only-refused.log")"
assert_eq "digest-only refusal output does not print the master key" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_master" "init-digest-only-refused.log")"
assert_eq "digest-only refusal output does not print the private key" "ok" "$(fixture_secret_absent_from_files "project/secrets/web-tls/admin.key" "init-digest-only-refused.log")"
capture_logs "digest-only refused"
if run_web_init_rotate "$TMP/init-digest-only-rotate.log"; then
    pass "explicit web-init rotation recovers a digest-only deployment"
else
    fail "explicit web-init rotation recovers a digest-only deployment" "$(failure_detail "$TMP/init-digest-only-rotate.log" "$LINENO")"
fi
if grep -Fqi 'still verifies the old password' "$TMP/init-digest-only-rotate.log" \
    && grep -Fqi 'new password is not active yet' "$TMP/init-digest-only-rotate.log" \
    && grep -Fqi 'existing sessions remain valid' "$TMP/init-digest-only-rotate.log" \
    && grep -Fqi 'docker compose' "$TMP/init-digest-only-rotate.log" \
    && grep -Fqi -- '--force-recreate runtime' "$TMP/init-digest-only-rotate.log" \
    && grep -Fqi 'interrupted between the password and digest writes' "$TMP/init-digest-only-rotate.log" \
    && grep -Fqi 'run web-init --rotate-admin-password again' "$TMP/init-digest-only-rotate.log"; then
    pass "rotation output explains activation timing, concrete restart command and interrupted-write recovery"
else
    fail "rotation output explains activation timing, concrete restart command and interrupted-write recovery" "$(failure_detail "$TMP/init-digest-only-rotate.log" "$LINENO")"
fi
assert_meta "rotated admin-password.txt" "data/web-host/admin-password.txt" "1000:1000" "600"
assert_meta "rotated web_admin_digest" "secrets/web/web_admin_digest" "1000:1000" "600"
assert_meta "web-host directory after rotation" "data/web-host" "1000:1000" "700"
assert_eq "rotated digest format is PBKDF2-HMAC-SHA256" "ok" "$(digest_format_check)"
assert_eq "rotated password format is random 32-byte value" "ok" "$(password_format_check "$WEB_HOST_DIR")"
assert_eq "rotated password matches rotated digest" "ok" "$(password_matches_digest_check "$WEB_HOST_DIR")"
assert_eq "rotated digest does not contain the password" "ok" "$(digest_does_not_contain_password)"
assert_eq "rotated password differs from the backed-up original" "ok" "$(fixture_files_differ "password-backup/admin-password.txt" "project/data/web-host/admin-password.txt")"
assert_eq "rotated digest differs from the digest-only value" "ok" "$(fixture_files_differ "moved/digest.before-digest-only" "project/secrets/web/web_admin_digest")"
assert_eq "backed-up original password no longer matches the rotated digest" "bad" "$(password_matches_digest_check "$PASSWORD_BACKUP_DIR")"
assert_eq "rotation leaves certificate bytes unchanged" "$CERT_SHA" "$(container_sha "secrets/web-tls/admin.crt")"
assert_eq "rotation leaves certificate mtime unchanged" "$CERT_MTIME" "$(container_mtime_ns "secrets/web-tls/admin.crt")"
assert_eq "rotation leaves private key bytes unchanged" "$KEY_SHA" "$(container_sha "secrets/web-tls/admin.key")"
assert_eq "rotation leaves private key mtime unchanged" "$KEY_MTIME" "$(container_mtime_ns "secrets/web-tls/admin.key")"
assert_eq "rotation leaves master key bytes unchanged" "$MASTER_SHA" "$(container_sha "secrets/web/web_master")"
assert_eq "rotation leaves master key mtime unchanged" "$MASTER_MTIME" "$(container_mtime_ns "secrets/web/web_master")"
assert_eq "rotation leaves state snapshot bytes unchanged" "$STATE_SHA" "$(container_sha "data/web/state.json")"
assert_eq "rotation leaves state snapshot mtime unchanged" "$STATE_MTIME" "$(container_mtime_ns "data/web/state.json")"
assert_eq "rotation leaves TLS directory metadata unchanged" "$TLS_DIR_META" "$(container_meta "secrets/web-tls")"
assert_eq "rotation leaves state directory metadata unchanged" "$STATE_DIR_META" "$(container_meta "data/web")"
web_curl -b "$TMP/digest-only-before.jar" -o /dev/null -w '%{http_code}' "$URL/api/overview" >"$TMP/digest-only-pre-restart-session.code"
assert_eq "existing session remains valid after rotation before restart" "200" "$(cat "$TMP/digest-only-pre-restart-session.code")"
login_as_admin "digest-only-pre-restart-old" "$PASSWORD_BACKUP_DIR"
assert_eq "new password is not active before the admin service restarts" "401" "$(attempt_login_with "digest-only-pre-restart-new" "$WEB_HOST_DIR")"
assert_eq "rotation output does not print the new password" "ok" "$(password_absent_from_files "$WEB_HOST_DIR" "init-digest-only-rotate.log")"
assert_eq "rotation output does not print the old password" "ok" "$(password_absent_from_files "$PASSWORD_BACKUP_DIR" "init-digest-only-rotate.log")"
assert_eq "rotation output does not print the new digest" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_admin_digest" "init-digest-only-rotate.log")"
assert_eq "rotation output does not print the old digest" "ok" "$(fixture_secret_absent_from_files "moved/digest.before-digest-only" "init-digest-only-rotate.log")"
assert_eq "rotation output does not print the master key" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_master" "init-digest-only-rotate.log")"
assert_eq "rotation output does not print the private key" "ok" "$(fixture_secret_absent_from_files "project/secrets/web-tls/admin.key" "init-digest-only-rotate.log")"
compose_cmd up -d --no-build --force-recreate >"$TMP/after-digest-only.up.log" 2>&1 \
    && pass "compose restarts after digest-only rotation" \
    || fail "compose restarts after digest-only rotation" "$(failure_detail "$TMP/after-digest-only.up.log" "$LINENO")"
if wait_http_ready; then pass "admin endpoint is ready after digest-only rotation"; else fail "admin endpoint is ready after digest-only rotation"; fi
web_curl -b "$TMP/digest-only-before.jar" -o /dev/null -w '%{http_code}' "$URL/api/overview" >"$TMP/digest-only-old-session.code"
assert_eq "session created before rotation is invalid after restart" "401" "$(cat "$TMP/digest-only-old-session.code")"
assert_eq "old password login is rejected after rotation" "401" "$(attempt_login_with "digest-only-old" "$PASSWORD_BACKUP_DIR")"
login_as_admin "digest-only-after"
fetch_overview_as "digest-only-after"
capture_logs "digest-only rotated"
assert_eq "digest-only logs do not print the old password" "ok" "$(password_absent_from_files "$PASSWORD_BACKUP_DIR" "all-container-logs.txt")"
assert_eq "digest-only logs do not print the rotated password" "ok" "$(password_absent_from_files "$WEB_HOST_DIR" "all-container-logs.txt")"
assert_eq "digest-only logs do not print the old digest" "ok" "$(fixture_secret_absent_from_files "moved/digest.before-digest-only" "all-container-logs.txt")"
assert_eq "digest-only logs do not print the rotated digest" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_admin_digest" "all-container-logs.txt")"
assert_eq "digest-only logs do not print the master key" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_master" "all-container-logs.txt")"
assert_eq "digest-only logs do not print the private key" "ok" "$(fixture_secret_absent_from_files "project/secrets/web-tls/admin.key" "all-container-logs.txt")"
PASSWORD_SHA="$(container_sha "data/web-host/admin-password.txt")"
PASSWORD_MTIME="$(container_mtime_ns "data/web-host/admin-password.txt")"
DIGEST_SHA="$(container_sha "secrets/web/web_admin_digest")"
DIGEST_MTIME="$(container_mtime_ns "secrets/web/web_admin_digest")"
if fixture_remove "password-backup/admin-password.txt" && fixture_remove "moved/digest.before-digest-only"; then
    pass "digest-only recovery backups cleaned inside the test tree"
else
    fail "digest-only recovery backups cleaned inside the test tree"
fi

# ---------------------------------------------------------------------------
# Mismatched password and digest: explicit web-init refuses without changing
# either file; explicit rotation recovers a fresh matching pair; restart
# invalidates the old session and rejects the old password.
# ---------------------------------------------------------------------------
SCOPE="password-digest-mismatch"
STATE_SHA="$(container_sha "data/web/state.json")"
STATE_MTIME="$(container_mtime_ns "data/web/state.json")"
CERT_SHA="$(container_sha "secrets/web-tls/admin.crt")"
CERT_MTIME="$(container_mtime_ns "secrets/web-tls/admin.crt")"
KEY_SHA="$(container_sha "secrets/web-tls/admin.key")"
KEY_MTIME="$(container_mtime_ns "secrets/web-tls/admin.key")"
MASTER_SHA="$(container_sha "secrets/web/web_master")"
MASTER_MTIME="$(container_mtime_ns "secrets/web/web_master")"
login_as_admin "mismatch-before"
if fixture_copy "project/data/web-host/admin-password.txt" "password-backup/admin-password.txt"; then
    pass "original password can be backed up before mismatch recovery"
else
    fail "original password can be backed up before mismatch recovery"
fi
assert_eq "mismatch password backup metadata" "1000:1000 600" "$(fixture_meta "password-backup/admin-password.txt")"
if fixture_write_mismatched_digest >/dev/null 2>&1; then
    pass "synthetic mismatched digest written in fixture"
else
    fail "synthetic mismatched digest written in fixture"
fi
assert_meta "mismatched digest" "secrets/web/web_admin_digest" "1000:1000" "600"
assert_eq "fixture digest does not match the current password" "bad" "$(password_matches_digest_check "$WEB_HOST_DIR")"
login_as_admin "mismatch-live-old" "$PASSWORD_BACKUP_DIR"
PASSWORD_SHA="$(container_sha "data/web-host/admin-password.txt")"
PASSWORD_MTIME="$(container_mtime_ns "data/web-host/admin-password.txt")"
DIGEST_SHA="$(container_sha "secrets/web/web_admin_digest")"
DIGEST_MTIME="$(container_mtime_ns "secrets/web/web_admin_digest")"
capture_logs "before mismatch refused"
if run_web_init "$TMP/init-mismatch-refused.log"; then
    fail "web-init refuses a mismatched password and digest"
else
    pass "web-init refuses a mismatched password and digest"
fi
if grep -Fqi 'do not match' "$TMP/init-mismatch-refused.log" \
    && grep -Fq -- '--rotate-admin-password' "$TMP/init-mismatch-refused.log"; then
    pass "mismatch refusal reports the mismatch and explicit rotation path"
else
    fail "mismatch refusal reports the mismatch and explicit rotation path" "$(failure_detail "$TMP/init-mismatch-refused.log" "$LINENO")"
fi
assert_eq "mismatch refusal leaves password bytes unchanged" "$PASSWORD_SHA" "$(container_sha "data/web-host/admin-password.txt")"
assert_eq "mismatch refusal leaves password mtime unchanged" "$PASSWORD_MTIME" "$(container_mtime_ns "data/web-host/admin-password.txt")"
assert_eq "mismatch refusal leaves digest bytes unchanged" "$DIGEST_SHA" "$(container_sha "secrets/web/web_admin_digest")"
assert_eq "mismatch refusal leaves digest mtime unchanged" "$DIGEST_MTIME" "$(container_mtime_ns "secrets/web/web_admin_digest")"
assert_eq "mismatch refusal leaves certificate unchanged" "$CERT_SHA" "$(container_sha "secrets/web-tls/admin.crt")"
assert_eq "mismatch refusal leaves private key unchanged" "$KEY_SHA" "$(container_sha "secrets/web-tls/admin.key")"
assert_eq "mismatch refusal leaves master key unchanged" "$MASTER_SHA" "$(container_sha "secrets/web/web_master")"
assert_eq "mismatch refusal leaves state snapshot unchanged" "$STATE_SHA" "$(container_sha "data/web/state.json")"
assert_eq "mismatch refusal output does not print the backup password" "ok" "$(password_absent_from_files "$PASSWORD_BACKUP_DIR" "init-mismatch-refused.log")"
assert_eq "mismatch refusal output does not print the mismatched digest" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_admin_digest" "init-mismatch-refused.log")"
assert_eq "mismatch refusal output does not print the master key" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_master" "init-mismatch-refused.log")"
assert_eq "mismatch refusal output does not print the private key" "ok" "$(fixture_secret_absent_from_files "project/secrets/web-tls/admin.key" "init-mismatch-refused.log")"
capture_logs "mismatch refused"
if fixture_copy "project/secrets/web/web_admin_digest" "moved/mismatch-digest.before-rotate"; then
    pass "mismatched digest can be backed up before rotation"
else
    fail "mismatched digest can be backed up before rotation"
fi
if run_web_init_rotate "$TMP/init-mismatch-rotate.log"; then
    pass "explicit web-init rotation recovers a mismatched password/digest pair"
else
    fail "explicit web-init rotation recovers a mismatched password/digest pair" "$(failure_detail "$TMP/init-mismatch-rotate.log" "$LINENO")"
fi
assert_meta "mismatch-rotated admin-password.txt" "data/web-host/admin-password.txt" "1000:1000" "600"
assert_meta "mismatch-rotated web_admin_digest" "secrets/web/web_admin_digest" "1000:1000" "600"
assert_eq "mismatch-rotated digest format is PBKDF2-HMAC-SHA256" "ok" "$(digest_format_check)"
assert_eq "mismatch-rotated password matches rotated digest" "ok" "$(password_matches_digest_check "$WEB_HOST_DIR")"
assert_eq "mismatch-rotated digest does not contain the password" "ok" "$(digest_does_not_contain_password)"
assert_eq "mismatch-rotated password differs from the backed-up original" "ok" "$(fixture_files_differ "password-backup/admin-password.txt" "project/data/web-host/admin-password.txt")"
assert_eq "mismatch-rotated digest differs from the mismatched digest" "ok" "$(fixture_files_differ "moved/mismatch-digest.before-rotate" "project/secrets/web/web_admin_digest")"
assert_eq "backed-up original password does not match the mismatch-rotated digest" "bad" "$(password_matches_digest_check "$PASSWORD_BACKUP_DIR")"
assert_eq "mismatch rotation leaves certificate unchanged" "$CERT_SHA" "$(container_sha "secrets/web-tls/admin.crt")"
assert_eq "mismatch rotation leaves certificate mtime unchanged" "$CERT_MTIME" "$(container_mtime_ns "secrets/web-tls/admin.crt")"
assert_eq "mismatch rotation leaves private key unchanged" "$KEY_SHA" "$(container_sha "secrets/web-tls/admin.key")"
assert_eq "mismatch rotation leaves private key mtime unchanged" "$KEY_MTIME" "$(container_mtime_ns "secrets/web-tls/admin.key")"
assert_eq "mismatch rotation leaves master key unchanged" "$MASTER_SHA" "$(container_sha "secrets/web/web_master")"
assert_eq "mismatch rotation leaves master key mtime unchanged" "$MASTER_MTIME" "$(container_mtime_ns "secrets/web/web_master")"
assert_eq "mismatch rotation leaves state snapshot unchanged" "$STATE_SHA" "$(container_sha "data/web/state.json")"
assert_eq "mismatch rotation leaves state snapshot mtime unchanged" "$STATE_MTIME" "$(container_mtime_ns "data/web/state.json")"
web_curl -b "$TMP/mismatch-before.jar" -o /dev/null -w '%{http_code}' "$URL/api/overview" >"$TMP/mismatch-pre-restart-session.code"
assert_eq "mismatch existing session remains valid after rotation before restart" "200" "$(cat "$TMP/mismatch-pre-restart-session.code")"
login_as_admin "mismatch-pre-restart-old" "$PASSWORD_BACKUP_DIR"
assert_eq "mismatch new password is not active before the admin service restarts" "401" "$(attempt_login_with "mismatch-pre-restart-new" "$WEB_HOST_DIR")"
assert_eq "mismatch rotation output does not print the new password" "ok" "$(password_absent_from_files "$WEB_HOST_DIR" "init-mismatch-rotate.log")"
assert_eq "mismatch rotation output does not print the old password" "ok" "$(password_absent_from_files "$PASSWORD_BACKUP_DIR" "init-mismatch-rotate.log")"
assert_eq "mismatch rotation output does not print the new digest" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_admin_digest" "init-mismatch-rotate.log")"
assert_eq "mismatch rotation output does not print the old mismatched digest" "ok" "$(fixture_secret_absent_from_files "moved/mismatch-digest.before-rotate" "init-mismatch-rotate.log")"
assert_eq "mismatch rotation output does not print the master key" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_master" "init-mismatch-rotate.log")"
assert_eq "mismatch rotation output does not print the private key" "ok" "$(fixture_secret_absent_from_files "project/secrets/web-tls/admin.key" "init-mismatch-rotate.log")"
compose_cmd up -d --no-build --force-recreate >"$TMP/after-mismatch.up.log" 2>&1 \
    && pass "compose restarts after mismatch rotation" \
    || fail "compose restarts after mismatch rotation" "$(failure_detail "$TMP/after-mismatch.up.log" "$LINENO")"
if wait_http_ready; then pass "admin endpoint is ready after mismatch rotation"; else fail "admin endpoint is ready after mismatch rotation"; fi
web_curl -b "$TMP/mismatch-live-old.jar" -o /dev/null -w '%{http_code}' "$URL/api/overview" >"$TMP/mismatch-old-session.code"
assert_eq "mismatch session created before rotation is invalid after restart" "401" "$(cat "$TMP/mismatch-old-session.code")"
assert_eq "mismatch old password login is rejected after rotation" "401" "$(attempt_login_with "mismatch-old" "$PASSWORD_BACKUP_DIR")"
login_as_admin "mismatch-after"
fetch_overview_as "mismatch-after"
capture_logs "mismatch rotated"
assert_eq "mismatch logs do not print the old password" "ok" "$(password_absent_from_files "$PASSWORD_BACKUP_DIR" "all-container-logs.txt")"
assert_eq "mismatch logs do not print the rotated password" "ok" "$(password_absent_from_files "$WEB_HOST_DIR" "all-container-logs.txt")"
assert_eq "mismatch logs do not print the old mismatched digest" "ok" "$(fixture_secret_absent_from_files "moved/mismatch-digest.before-rotate" "all-container-logs.txt")"
assert_eq "mismatch logs do not print the rotated digest" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_admin_digest" "all-container-logs.txt")"
assert_eq "mismatch logs do not print the master key" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_master" "all-container-logs.txt")"
assert_eq "mismatch logs do not print the private key" "ok" "$(fixture_secret_absent_from_files "project/secrets/web-tls/admin.key" "all-container-logs.txt")"
PASSWORD_SHA="$(container_sha "data/web-host/admin-password.txt")"
PASSWORD_MTIME="$(container_mtime_ns "data/web-host/admin-password.txt")"
DIGEST_SHA="$(container_sha "secrets/web/web_admin_digest")"
DIGEST_MTIME="$(container_mtime_ns "secrets/web/web_admin_digest")"
if fixture_remove "password-backup/admin-password.txt" && fixture_remove "moved/mismatch-digest.before-rotate"; then
    pass "mismatch recovery backups cleaned inside the test tree"
else
    fail "mismatch recovery backups cleaned inside the test tree"
fi

# ---------------------------------------------------------------------------
# Both password and digest missing on an initialized deployment: web-init must
# not treat it as first initialization or regenerate credentials; explicit
# rotation recovers a fresh pair while preserving other artifacts.
# ---------------------------------------------------------------------------
SCOPE="password-and-digest-missing"
STATE_SHA="$(container_sha "data/web/state.json")"
STATE_MTIME="$(container_mtime_ns "data/web/state.json")"
CERT_SHA="$(container_sha "secrets/web-tls/admin.crt")"
CERT_MTIME="$(container_mtime_ns "secrets/web-tls/admin.crt")"
KEY_SHA="$(container_sha "secrets/web-tls/admin.key")"
KEY_MTIME="$(container_mtime_ns "secrets/web-tls/admin.key")"
MASTER_SHA="$(container_sha "secrets/web/web_master")"
MASTER_MTIME="$(container_mtime_ns "secrets/web/web_master")"
login_as_admin "both-before"
if fixture_copy "project/data/web-host/admin-password.txt" "password-backup/admin-password.txt" \
    && fixture_copy "project/secrets/web/web_admin_digest" "moved/digest.before-missing-both"; then
    pass "password and digest can be backed up before both-missing recovery"
else
    fail "password and digest can be backed up before both-missing recovery"
fi
assert_eq "both-missing password backup metadata" "1000:1000 600" "$(fixture_meta "password-backup/admin-password.txt")"
if fixture_remove "project/data/web-host/admin-password.txt" \
    && fixture_remove "project/secrets/web/web_admin_digest"; then
    pass "password and digest sources removed while retaining initialized artifacts"
else
    fail "password and digest sources removed while retaining initialized artifacts"
fi
assert_eq "data/web-host keeps only the lock file when password and digest are missing" ".web-init.lock" "$(container_ls "data/web-host")"
assert_eq "secrets/web contains the PAT and master key when digest is missing" "$(printf 'multica_pat\nweb_master')" "$(container_ls "secrets/web")"
login_as_admin "both-live-old" "$PASSWORD_BACKUP_DIR"
capture_logs "before both-missing refused"
if run_web_init "$TMP/init-missing-both-refused.log"; then
    fail "web-init refuses automatic re-initialization when both credentials are missing"
else
    pass "web-init refuses automatic re-initialization when both credentials are missing"
fi
if grep -Fqi 'initialized deployment' "$TMP/init-missing-both-refused.log" \
    && grep -Fqi 'restore' "$TMP/init-missing-both-refused.log" \
    && grep -Fq -- '--rotate-admin-password' "$TMP/init-missing-both-refused.log"; then
    pass "both-missing refusal identifies an initialized deployment and guides restore or rotation"
else
    fail "both-missing refusal identifies an initialized deployment and guides restore or rotation" "$(failure_detail "$TMP/init-missing-both-refused.log" "$LINENO")"
fi
assert_eq "both-missing refusal does not recreate the password file" ".web-init.lock" "$(container_ls "data/web-host")"
assert_eq "both-missing refusal does not recreate the digest" "$(printf 'multica_pat\nweb_master')" "$(container_ls "secrets/web")"
assert_eq "both-missing refusal leaves certificate unchanged" "$CERT_SHA" "$(container_sha "secrets/web-tls/admin.crt")"
assert_eq "both-missing refusal leaves private key unchanged" "$KEY_SHA" "$(container_sha "secrets/web-tls/admin.key")"
assert_eq "both-missing refusal leaves master key unchanged" "$MASTER_SHA" "$(container_sha "secrets/web/web_master")"
assert_eq "both-missing refusal leaves state snapshot unchanged" "$STATE_SHA" "$(container_sha "data/web/state.json")"
assert_eq "both-missing refusal output does not print the old password" "ok" "$(password_absent_from_files "$PASSWORD_BACKUP_DIR" "init-missing-both-refused.log")"
assert_eq "both-missing refusal output does not print the old digest" "ok" "$(fixture_secret_absent_from_files "moved/digest.before-missing-both" "init-missing-both-refused.log")"
assert_eq "both-missing refusal output does not print the master key" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_master" "init-missing-both-refused.log")"
assert_eq "both-missing refusal output does not print the private key" "ok" "$(fixture_secret_absent_from_files "project/secrets/web-tls/admin.key" "init-missing-both-refused.log")"
capture_logs "both-missing refused"
if run_web_init_rotate "$TMP/init-missing-both-rotate.log"; then
    pass "explicit web-init rotation recovers when password and digest are both missing"
else
    fail "explicit web-init rotation recovers when password and digest are both missing" "$(failure_detail "$TMP/init-missing-both-rotate.log" "$LINENO")"
fi
assert_meta "both-missing rotated admin-password.txt" "data/web-host/admin-password.txt" "1000:1000" "600"
assert_meta "both-missing rotated web_admin_digest" "secrets/web/web_admin_digest" "1000:1000" "600"
assert_eq "both-missing rotated digest format is PBKDF2-HMAC-SHA256" "ok" "$(digest_format_check)"
assert_eq "both-missing rotated password matches rotated digest" "ok" "$(password_matches_digest_check "$WEB_HOST_DIR")"
assert_eq "both-missing rotated digest does not contain the password" "ok" "$(digest_does_not_contain_password)"
assert_eq "both-missing rotated password differs from the backed-up original" "ok" "$(fixture_files_differ "password-backup/admin-password.txt" "project/data/web-host/admin-password.txt")"
assert_eq "both-missing rotated digest differs from the old digest" "ok" "$(fixture_files_differ "moved/digest.before-missing-both" "project/secrets/web/web_admin_digest")"
assert_eq "backed-up original password does not match both-missing rotated digest" "bad" "$(password_matches_digest_check "$PASSWORD_BACKUP_DIR")"
assert_eq "both-missing rotation leaves certificate unchanged" "$CERT_SHA" "$(container_sha "secrets/web-tls/admin.crt")"
assert_eq "both-missing rotation leaves certificate mtime unchanged" "$CERT_MTIME" "$(container_mtime_ns "secrets/web-tls/admin.crt")"
assert_eq "both-missing rotation leaves private key unchanged" "$KEY_SHA" "$(container_sha "secrets/web-tls/admin.key")"
assert_eq "both-missing rotation leaves private key mtime unchanged" "$KEY_MTIME" "$(container_mtime_ns "secrets/web-tls/admin.key")"
assert_eq "both-missing rotation leaves master key unchanged" "$MASTER_SHA" "$(container_sha "secrets/web/web_master")"
assert_eq "both-missing rotation leaves master key mtime unchanged" "$MASTER_MTIME" "$(container_mtime_ns "secrets/web/web_master")"
assert_eq "both-missing rotation leaves state snapshot unchanged" "$STATE_SHA" "$(container_sha "data/web/state.json")"
assert_eq "both-missing rotation leaves state snapshot mtime unchanged" "$STATE_MTIME" "$(container_mtime_ns "data/web/state.json")"
web_curl -b "$TMP/both-before.jar" -o /dev/null -w '%{http_code}' "$URL/api/overview" >"$TMP/missing-both-pre-restart-session.code"
assert_eq "both-missing existing session remains valid after rotation before restart" "200" "$(cat "$TMP/missing-both-pre-restart-session.code")"
login_as_admin "both-pre-restart-old" "$PASSWORD_BACKUP_DIR"
assert_eq "both-missing new password is not active before the admin service restarts" "401" "$(attempt_login_with "both-pre-restart-new" "$WEB_HOST_DIR")"
assert_eq "both-missing rotation output does not print the new password" "ok" "$(password_absent_from_files "$WEB_HOST_DIR" "init-missing-both-rotate.log")"
assert_eq "both-missing rotation output does not print the old password" "ok" "$(password_absent_from_files "$PASSWORD_BACKUP_DIR" "init-missing-both-rotate.log")"
assert_eq "both-missing rotation output does not print the new digest" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_admin_digest" "init-missing-both-rotate.log")"
assert_eq "both-missing rotation output does not print the old digest" "ok" "$(fixture_secret_absent_from_files "moved/digest.before-missing-both" "init-missing-both-rotate.log")"
assert_eq "both-missing rotation output does not print the master key" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_master" "init-missing-both-rotate.log")"
assert_eq "both-missing rotation output does not print the private key" "ok" "$(fixture_secret_absent_from_files "project/secrets/web-tls/admin.key" "init-missing-both-rotate.log")"
compose_cmd up -d --no-build --force-recreate >"$TMP/after-missing-both.up.log" 2>&1 \
    && pass "compose restarts after both-missing rotation" \
    || fail "compose restarts after both-missing rotation" "$(failure_detail "$TMP/after-missing-both.up.log" "$LINENO")"
if wait_http_ready; then pass "admin endpoint is ready after both-missing rotation"; else fail "admin endpoint is ready after both-missing rotation"; fi
web_curl -b "$TMP/both-live-old.jar" -o /dev/null -w '%{http_code}' "$URL/api/overview" >"$TMP/missing-both-old-session.code"
assert_eq "both-missing session created before rotation is invalid after restart" "401" "$(cat "$TMP/missing-both-old-session.code")"
assert_eq "both-missing old password login is rejected after rotation" "401" "$(attempt_login_with "missing-both-old" "$PASSWORD_BACKUP_DIR")"
login_as_admin "both-after"
fetch_overview_as "both-after"
capture_logs "both-missing rotated"
assert_eq "both-missing logs do not print the old password" "ok" "$(password_absent_from_files "$PASSWORD_BACKUP_DIR" "all-container-logs.txt")"
assert_eq "both-missing logs do not print the rotated password" "ok" "$(password_absent_from_files "$WEB_HOST_DIR" "all-container-logs.txt")"
assert_eq "both-missing logs do not print the old digest" "ok" "$(fixture_secret_absent_from_files "moved/digest.before-missing-both" "all-container-logs.txt")"
assert_eq "both-missing logs do not print the rotated digest" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_admin_digest" "all-container-logs.txt")"
assert_eq "both-missing logs do not print the master key" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_master" "all-container-logs.txt")"
assert_eq "both-missing logs do not print the private key" "ok" "$(fixture_secret_absent_from_files "project/secrets/web-tls/admin.key" "all-container-logs.txt")"
PASSWORD_SHA="$(container_sha "data/web-host/admin-password.txt")"
PASSWORD_MTIME="$(container_mtime_ns "data/web-host/admin-password.txt")"
DIGEST_SHA="$(container_sha "secrets/web/web_admin_digest")"
DIGEST_MTIME="$(container_mtime_ns "secrets/web/web_admin_digest")"
if fixture_remove "password-backup/admin-password.txt" && fixture_remove "moved/digest.before-missing-both"; then
    pass "both-missing recovery backups cleaned inside the test tree"
else
    fail "both-missing recovery backups cleaned inside the test tree"
fi

# ---------------------------------------------------------------------------
# Real Compose move 3: move master key source; admin still serves, overview is
# read-only with manual-recovery priority, web-init refuses to re-key, state
# bytes+mtime preserved.
# ---------------------------------------------------------------------------
SCOPE="move-master"
STATE_SHA="$(container_sha "data/web/state.json")"
STATE_MTIME="$(container_mtime_ns "data/web/state.json")"
assert_true "master key source can be physically moved out" fixture_move "project/secrets/web/web_master" "moved/web_master"
assert_eq "secrets/web contains the PAT and digest while master is moved" "$(printf 'multica_pat\nweb_admin_digest')" "$(container_ls "secrets/web")"
capture_logs "before moving master"
compose_cmd up -d --no-build --force-recreate >"$TMP/move-master.up.log" 2>&1 \
    && pass "compose starts with master key source moved" \
    || fail "compose starts with master key source moved" "$(failure_detail "$TMP/move-master.up.log" "$LINENO")"
if wait_http_ready; then pass "admin page still serves with master key source moved"; else fail "admin page still serves with master key source moved"; fi
if wait_log_contains "state store read-only"; then pass "moved master logs state store read-only"; else fail "moved master logs state store read-only"; fi
assert_eq "state snapshot bytes unchanged with moved master" "$STATE_SHA" "$(container_sha "data/web/state.json")"
assert_eq "state snapshot mtime unchanged with moved master" "$STATE_MTIME" "$(container_mtime_ns "data/web/state.json")"
login_as_admin "master-missing"
fetch_overview_as "master-missing"
assert_readonly_overview "master-missing" "master_key_missing" "主密钥缺失" "从备份恢复状态主密钥"
if run_web_init "$TMP/init-missing-master.log"; then
    fail "web-init refuses to re-key state when master is missing"
else
    pass "web-init refuses to re-key state when master is missing"
fi
assert_true "web-init error says to restore the master key from backup" grep -Fqi 'restore the master key from backup' "$TMP/init-missing-master.log"
assert_eq "secrets/web still contains the PAT and digest after refused init" "$(printf 'multica_pat\nweb_admin_digest')" "$(container_ls "secrets/web")"
assert_eq "password bytes unchanged after refused missing-master init" "$PASSWORD_SHA" "$(container_sha "data/web-host/admin-password.txt")"
assert_eq "certificate bytes unchanged after refused missing-master init" "$CERT_SHA" "$(container_sha "secrets/web-tls/admin.crt")"
assert_eq "state snapshot bytes unchanged after refused missing-master init" "$STATE_SHA" "$(container_sha "data/web/state.json")"
assert_eq "state snapshot mtime unchanged after refused missing-master init" "$STATE_MTIME" "$(container_mtime_ns "data/web/state.json")"
capture_logs "moved master"
assert_true "master key source can be moved back" fixture_move "moved/web_master" "project/secrets/web/web_master"
assert_eq "restored master key bytes match original" "$MASTER_SHA" "$(container_sha "secrets/web/web_master")"
compose_cmd up -d --no-build --force-recreate >"$TMP/after-master.up.log" 2>&1 \
    && pass "compose restarts after master key is restored" \
    || fail "compose restarts after master key is restored" "$(failure_detail "$TMP/after-master.up.log" "$LINENO")"
if wait_http_ready; then pass "admin endpoint is ready after master recovery"; else fail "admin endpoint is ready after master recovery"; fi
login_as_admin "master-recovered"
fetch_overview_as "master-recovered"
assert_contains "overview returns to ready after master recovery" 'data-state-status="ready"' "$TMP/master-recovered.overview.html"
assert_eq "state snapshot remains valid after master recovery" "ok" "$(state_contract_check)"
capture_logs "master recovered"

# ---------------------------------------------------------------------------
# Wrong master key, corrupt snapshot and higher-version snapshot: serve shows
# sanitized read-only overview; state.json is never overwritten.
# ---------------------------------------------------------------------------
SCOPE="wrong-key"
state_backup() { fixture_copy "project/data/web/state.json" "moved/state.backup"; }
state_restore() {
    fixture_remove "project/data/web/state.json" || true
    fixture_move "moved/state.backup" "project/data/web/state.json"
}
STATE_SHA="$(container_sha "data/web/state.json")"
STATE_MTIME="$(container_mtime_ns "data/web/state.json")"
assert_true "master key can be backed up before wrong-key test" fixture_copy "project/secrets/web/web_master" "moved/web_master.backup"
if fixture_write_random_master >/dev/null 2>&1; then
    pass "wrong-format-valid master key written in fixture"
else
    fail "wrong-format-valid master key written in fixture"
fi
assert_meta "replaced wrong master key" "secrets/web/web_master" "1000:1000" "600"
capture_logs "before wrong key"
compose_cmd up -d --no-build --force-recreate >"$TMP/wrong-key.up.log" 2>&1 \
    && pass "compose starts with a wrong master key" \
    || fail "compose starts with a wrong master key"
if wait_http_ready; then pass "admin page still serves with wrong master key"; else fail "admin page still serves with wrong master key"; fi
if wait_log_contains "state store read-only"; then pass "wrong master key logs state store read-only"; else fail "wrong master key logs state store read-only"; fi
assert_eq "state snapshot bytes unchanged with wrong master key" "$STATE_SHA" "$(container_sha "data/web/state.json")"
assert_eq "state snapshot mtime unchanged with wrong master key" "$STATE_MTIME" "$(container_mtime_ns "data/web/state.json")"
login_as_admin "wrong-key"
fetch_overview_as "wrong-key"
assert_readonly_overview "wrong-key" "master_key_mismatch" "与快照不匹配" "与快照匹配的主密钥"
capture_logs "wrong master key"
fixture_remove "project/secrets/web/web_master" || true
if fixture_move "moved/web_master.backup" "project/secrets/web/web_master"; then
    pass "original master key restored after wrong-key test"
else
    fail "original master key restored after wrong-key test"
fi
assert_eq "restored master key matches original bytes" "$MASTER_SHA" "$(container_sha "secrets/web/web_master")"
compose_cmd up -d --no-build --force-recreate >"$TMP/restored-wrong.up.log" 2>&1 || true
if wait_http_ready; then pass "admin works after restoring correct master key"; else fail "admin works after restoring correct master key"; fi
login_as_admin "wrong-key-restored"
capture_logs "wrong key restored"

SCOPE="corrupt-state"
STATE_SHA="$(container_sha "data/web/state.json")"
STATE_MTIME="$(container_mtime_ns "data/web/state.json")"
assert_true "state snapshot can be backed up" state_backup
if printf '{corrupt-state-snapshot\n' | fixture_write_file "project/data/web/state.json" "600"; then
    pass "corrupt snapshot written in fixture"
else
    fail "corrupt snapshot written in fixture"
fi
CORRUPT_SHA="$(container_sha "data/web/state.json")"
CORRUPT_MTIME="$(container_mtime_ns "data/web/state.json")"
capture_logs "before corrupt state"
compose_cmd up -d --no-build --force-recreate >"$TMP/corrupt-state.up.log" 2>&1 \
    && pass "compose starts with a corrupt state snapshot" \
    || fail "compose starts with a corrupt state snapshot"
if wait_http_ready; then pass "admin page still serves with corrupt state snapshot"; else fail "admin page still serves with corrupt state snapshot"; fi
if wait_log_contains "state store read-only"; then pass "corrupt state logs state store read-only"; else fail "corrupt state logs state store read-only"; fi
assert_eq "corrupt state.json bytes unchanged" "$CORRUPT_SHA" "$(container_sha "data/web/state.json")"
assert_eq "corrupt state.json mtime unchanged" "$CORRUPT_MTIME" "$(container_mtime_ns "data/web/state.json")"
login_as_admin "corrupt"
fetch_overview_as "corrupt"
assert_readonly_overview "corrupt" "snapshot_corrupt" "损坏或格式无效" "备份的状态快照"
capture_logs "corrupt state"
assert_true "state snapshot restored after corrupt test" state_restore
compose_cmd up -d --no-build --force-recreate >"$TMP/restored-corrupt.up.log" 2>&1 || true
if wait_http_ready; then pass "admin works after restoring valid state snapshot"; else fail "admin works after restoring valid state snapshot"; fi
login_as_admin "corrupt-restored"
capture_logs "corrupt state restored"

SCOPE="higher-version-state"
assert_true "state snapshot can be backed up before version test" state_backup
if fixture_set_state_version 99; then
    pass "higher-version snapshot written in fixture"
else
    fail "higher-version snapshot written in fixture"
fi
VERSION_SHA="$(container_sha "data/web/state.json")"
VERSION_MTIME="$(container_mtime_ns "data/web/state.json")"
capture_logs "before higher-version state"
compose_cmd up -d --no-build --force-recreate >"$TMP/higher-version.up.log" 2>&1 \
    && pass "compose starts with a higher-version state snapshot" \
    || fail "compose starts with a higher-version state snapshot"
if wait_http_ready; then pass "admin page still serves with higher-version state snapshot"; else fail "admin page still serves with higher-version state snapshot"; fi
if wait_log_contains "state store read-only"; then pass "higher-version state logs state store read-only"; else fail "higher-version state logs state store read-only"; fi
assert_eq "higher-version state.json bytes unchanged" "$VERSION_SHA" "$(container_sha "data/web/state.json")"
assert_eq "higher-version state.json mtime unchanged" "$VERSION_MTIME" "$(container_mtime_ns "data/web/state.json")"
login_as_admin "higher-version"
fetch_overview_as "higher-version"
assert_readonly_overview "higher-version" "unsupported_version" "版本高于当前程序支持" "支持该版本的程序"
capture_logs "higher-version state"
assert_true "state snapshot restored after higher-version test" state_restore
compose_cmd up -d --no-build --force-recreate >"$TMP/restored-version.up.log" 2>&1 || true
if wait_http_ready; then pass "admin works after restoring original state snapshot"; else fail "admin works after restoring original state snapshot"; fi
login_as_admin "version-restored"
fetch_overview_as "version-restored"
assert_eq "restored state snapshot is valid version 1 state" "ok" "$(state_contract_check)"
capture_logs "higher-version restored"

# ---------------------------------------------------------------------------
# Concurrent rotations: web-init and rotation share the deployment lock, so
# two simultaneous explicit rotations serialize into a consistent pair and a
# restart activates the final rotated password.
# ---------------------------------------------------------------------------
SCOPE="concurrent-rotation"
TLS_DIR_META="$(container_meta "secrets/web-tls")"
STATE_DIR_META="$(container_meta "data/web")"
CERT_SHA="$(container_sha "secrets/web-tls/admin.crt")"
CERT_MTIME="$(container_mtime_ns "secrets/web-tls/admin.crt")"
KEY_SHA="$(container_sha "secrets/web-tls/admin.key")"
KEY_MTIME="$(container_mtime_ns "secrets/web-tls/admin.key")"
MASTER_SHA="$(container_sha "secrets/web/web_master")"
MASTER_MTIME="$(container_mtime_ns "secrets/web/web_master")"
STATE_SHA="$(container_sha "data/web/state.json")"
STATE_MTIME="$(container_mtime_ns "data/web/state.json")"
assert_meta "web-init lock before concurrent rotation" "data/web-host/.web-init.lock" "1000:1000" "600"
if fixture_copy "project/data/web-host/admin-password.txt" "password-backup/admin-password.txt"; then
    pass "password backed up before concurrent rotation"
else
    fail "password backed up before concurrent rotation"
fi
rotate1_status=0
compose_cmd --profile web-init run --rm --no-deps web-init web-init --rotate-admin-password \
    >"$TMP/init-concurrent-rotate-1.log" 2>&1 &
rotate1_pid=$!
rotate2_status=0
compose_cmd --profile web-init run --rm --no-deps web-init web-init --rotate-admin-password \
    >"$TMP/init-concurrent-rotate-2.log" 2>&1 &
rotate2_pid=$!
wait "$rotate1_pid" || rotate1_status=$?
wait "$rotate2_pid" || rotate2_status=$?
assert_eq "first concurrent rotation succeeds" "0" "$rotate1_status"
assert_eq "second concurrent rotation succeeds" "0" "$rotate2_status"
assert_eq "concurrent rotations leave a valid password format" "ok" "$(password_format_check "$WEB_HOST_DIR")"
assert_eq "concurrent rotations leave a valid digest format" "ok" "$(digest_format_check)"
assert_eq "concurrent rotations leave a matching password and digest" "ok" "$(password_matches_digest_check "$WEB_HOST_DIR")"
assert_eq "concurrent rotations produce a password different from before" "ok" "$(fixture_files_differ "password-backup/admin-password.txt" "project/data/web-host/admin-password.txt")"
assert_eq "concurrent rotations preserve the certificate bytes" "$CERT_SHA" "$(container_sha "secrets/web-tls/admin.crt")"
assert_eq "concurrent rotations preserve the certificate mtime" "$CERT_MTIME" "$(container_mtime_ns "secrets/web-tls/admin.crt")"
assert_eq "concurrent rotations preserve the private key bytes" "$KEY_SHA" "$(container_sha "secrets/web-tls/admin.key")"
assert_eq "concurrent rotations preserve the private key mtime" "$KEY_MTIME" "$(container_mtime_ns "secrets/web-tls/admin.key")"
assert_eq "concurrent rotations preserve the master key bytes" "$MASTER_SHA" "$(container_sha "secrets/web/web_master")"
assert_eq "concurrent rotations preserve the master key mtime" "$MASTER_MTIME" "$(container_mtime_ns "secrets/web/web_master")"
assert_eq "concurrent rotations preserve the state snapshot bytes" "$STATE_SHA" "$(container_sha "data/web/state.json")"
assert_eq "concurrent rotations preserve the state snapshot mtime" "$STATE_MTIME" "$(container_mtime_ns "data/web/state.json")"
assert_eq "concurrent rotations preserve the PAT bytes" "$PAT_SHA" "$(container_sha "secrets/web/multica_pat")"
assert_eq "concurrent rotations preserve the PAT mtime" "$PAT_MTIME" "$(container_mtime_ns "secrets/web/multica_pat")"
assert_eq "concurrent rotations preserve TLS directory metadata" "$TLS_DIR_META" "$(container_meta "secrets/web-tls")"
assert_eq "concurrent rotations preserve state directory metadata" "$STATE_DIR_META" "$(container_meta "data/web")"
assert_meta "web-init lock after concurrent rotation" "data/web-host/.web-init.lock" "1000:1000" "600"
assert_eq "concurrent rotation log 1 does not print the old password" "ok" "$(password_absent_from_files "$PASSWORD_BACKUP_DIR" "init-concurrent-rotate-1.log")"
assert_eq "concurrent rotation log 2 does not print the old password" "ok" "$(password_absent_from_files "$PASSWORD_BACKUP_DIR" "init-concurrent-rotate-2.log")"
assert_eq "concurrent rotation log 1 does not print the new password" "ok" "$(password_absent_from_files "$WEB_HOST_DIR" "init-concurrent-rotate-1.log")"
assert_eq "concurrent rotation log 2 does not print the new password" "ok" "$(password_absent_from_files "$WEB_HOST_DIR" "init-concurrent-rotate-2.log")"
compose_cmd up -d --no-build --force-recreate >"$TMP/after-concurrent.up.log" 2>&1 \
    && pass "compose restarts after concurrent rotations" \
    || fail "compose restarts after concurrent rotations" "$(failure_detail "$TMP/after-concurrent.up.log" "$LINENO")"
if wait_http_ready; then pass "admin endpoint is ready after concurrent rotations"; else fail "admin endpoint is ready after concurrent rotations"; fi
assert_eq "old password login is rejected after concurrent rotations restart" "401" "$(attempt_login_with "concurrent-old" "$PASSWORD_BACKUP_DIR")"
login_as_admin "concurrent-after"
fetch_overview_as "concurrent-after"
if fixture_remove "password-backup/admin-password.txt"; then
    pass "concurrent rotation password backup cleaned inside the test tree"
else
    fail "concurrent rotation password backup cleaned inside the test tree"
fi
capture_logs "concurrent rotation"

# ---------------------------------------------------------------------------
# Logs and residual checks
# ---------------------------------------------------------------------------
SCOPE="logs"
if [ -f "$TMP/all-container-logs.txt" ]; then
    log_files=("all-container-logs.txt")
    for logfile in "$TMP"/init*.log; do
        [ -f "$logfile" ] || continue
        log_files+=("${logfile#"$TMP"/}")
    done
    assert_eq "container and web-init logs do not print the password" "ok" "$(password_absent_from_files "$WEB_HOST_DIR" "${log_files[@]}")"
    assert_eq "container and web-init logs do not print the digest" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_admin_digest" "${log_files[@]}")"
    assert_eq "container and web-init logs do not print the master key" "ok" "$(fixture_secret_absent_from_files "project/secrets/web/web_master" "${log_files[@]}")"
    assert_eq "container and web-init logs do not print the private key" "ok" "$(fixture_secret_absent_from_files "project/secrets/web-tls/admin.key" "${log_files[@]}")"
    assert_eq "state snapshot never contains the password" "ok" "$(password_absent_from_files "$WEB_HOST_DIR" "project/data/web/state.json")"
    assert_eq "state snapshot contract remains valid at end of run" "ok" "$(state_contract_check)"
else
    fail "container logs were captured"
fi

# Verify cleanup is limited to this project and container state is inspectable.
CID="$(compose_cmd ps -q runtime 2>/dev/null | head -n1)"
if [ -n "$CID" ]; then
    label="$(docker inspect -f '{{index .Config.Labels "com.docker.compose.project"}}' "$CID" 2>/dev/null || true)"
    assert_eq "runtime container belongs to the unique test project" "$PROJECT" "$label"
fi

SCOPE="summary"
printf 'SUMMARY: %d passed, %d failed\n' "$PASS_COUNT" "$FAIL_COUNT"
if [ "$FAIL_COUNT" -ne 0 ]; then
    exit 1
fi
exit 0
