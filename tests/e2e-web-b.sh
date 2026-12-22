#!/usr/bin/env bash
#
# End-to-end Web Multica B scenarios in an isolated container using the
# synthetic tests/fake-multica CLI. Covers connection preview/save, login with
# a real CONNECT tunnel through the loopback-only egress proxy, profile merge,
# workspace/daemon steps, address-change PAT re-entry, clear without stopping
# the daemon, restore, old-entry lock blocking and log secrecy.
#
# Requires Docker; uses only synthetic credentials and no network.
#
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
IMAGE="${IMAGE:-multica-runtime:latest}"
NO_BUILD="${NO_BUILD:-0}"
NAME="multica-web-b-e2e-$$"
FAKE_PAT="pat-e2e-synthetic-only-0123456789"
FAKE_PAT2="pat-e2e-synthetic-newonly-9876543210"

fail() { echo "FAIL: $*" >&2; exit 1; }
pass() { echo "PASS: $*"; }

for arg in "$@"; do
    case "$arg" in
        --no-build) NO_BUILD=1 ;;
        -h|--help) echo "usage: tests/e2e-web-b.sh [--no-build]"; exit 0 ;;
        *) fail "unknown argument: $arg" ;;
    esac
done

command -v docker >/dev/null 2>&1 || fail "docker CLI not found"
if [ "$NO_BUILD" = 0 ]; then
    docker build -t "$IMAGE" "$ROOT" || fail "docker build failed"
else
    docker image inspect "$IMAGE" >/dev/null 2>&1 || fail "image $IMAGE not found"
fi
if docker image inspect "$IMAGE" >/dev/null 2>&1; then
    if docker run --rm --entrypoint /bin/sh "$IMAGE" -c 'test -e /tmp/fake-multica || test -e /usr/local/bin/fake-multica' 2>/dev/null; then
        fail "tests/fake-multica must not be present in the image"
    fi
fi

cleanup() { docker rm -f "$NAME" >/dev/null 2>&1 || true; }
trap cleanup EXIT

docker run -d --name "$NAME" --entrypoint /bin/sleep "$IMAGE" 3600 >/dev/null || fail "start container"
docker cp "$ROOT/tests/fake-multica" "$NAME:/tmp/fake-multica" || fail "copy fake-multica"
docker exec -u ubuntu "$NAME" sh -c '
    set -e
    mkdir -p /tmp/e2e/host /tmp/e2e/secrets /tmp/e2e/tls /tmp/e2e/data /tmp/e2e/home
    chmod 700 /tmp/e2e/host /tmp/e2e/secrets /tmp/e2e/tls /tmp/e2e/data /tmp/e2e/home
    chmod 755 /tmp/fake-multica
    /usr/local/bin/runtime-manager web-init \
        --host-dir /tmp/e2e/host \
        --secrets-dir /tmp/e2e/secrets \
        --tls-dir /tmp/e2e/tls \
        --state-dir /tmp/e2e/data >/tmp/e2e/init.log 2>&1
' || fail "web-init inside container"

TARGET_IP="$(docker exec -u ubuntu "$NAME" sh -c 'hostname -i | awk "{print \$1}"' | tr -d '[:space:]')"
[ -n "$TARGET_IP" ] || fail "container has no non-loopback address"
case "$TARGET_IP" in
    127.*|::1) fail "container address is loopback; egress proxy test needs a non-loopback target" ;;
esac
TARGET="https://${TARGET_IP}:19443/"

# Synthetic non-TLS TCP target on the container's non-loopback address. The
# egress proxy only validates and tunnels TCP CONNECT; the fake CLI does not
# speak TLS, so no real certificate or credential is needed.
docker exec -d -u ubuntu "$NAME" python3 -c '
import socket, sys, threading
s = socket.socket()
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind((sys.argv[1], int(sys.argv[2])))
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
' "$TARGET_IP" 19443 || fail "start fake target listener"
sleep 0.3

docker exec -d -u ubuntu "$NAME" env \
    HOME=/tmp/e2e/home \
    MULTICA_WEB_DATA_DIR=/tmp/e2e/data \
    MULTICA_WEB_LISTEN=127.0.0.1:18443 \
    MULTICA_WEB_CERT_FILE=/tmp/e2e/tls/admin.crt \
    MULTICA_WEB_KEY_FILE=/tmp/e2e/tls/admin.key \
    MULTICA_WEB_ADMIN_DIGEST_FILE=/tmp/e2e/secrets/web_admin_digest \
    MULTICA_WEB_MASTER_KEY_FILE=/tmp/e2e/secrets/web_master \
    MULTICA_CLI_PATH=/tmp/fake-multica \
    FAKE_MULTICA_LOG=/tmp/e2e/cli.log \
    FAKE_LOGIN_MODE_FILE=/tmp/e2e/fake-login-mode \
    FAKE_WORKSPACE_LIST='[]' \
    MULTICA_WEB_ALLOWED_TARGETS="$TARGET" \
    MULTICA_DEBUG=1 \
    MULTICA_WORKSPACE_ID=should-be-stripped \
    MULTICA_TOKEN=inherited-leak-synthetic \
    sh -c '/usr/local/bin/runtime-manager serve >/tmp/e2e/serve.log 2>&1' \
    || fail "start runtime-manager serve"

ready=0
for i in $(seq 1 30); do
    if docker exec -u ubuntu "$NAME" sh -c 'curl -sk --max-time 2 https://127.0.0.1:18443/ >/dev/null 2>&1'; then
        ready=1
        break
    fi
    sleep 0.3
done
[ "$ready" = 1 ] || fail "admin listener did not start"

if ! docker exec -i -u ubuntu "$NAME" env TARGET="$TARGET" FAKE_PAT="$FAKE_PAT" FAKE_PAT2="$FAKE_PAT2" python3 - <<'PY'
import base64
import json
import os
import re
import ssl
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

BASE = "https://127.0.0.1:18443"
CTX = ssl._create_unverified_context()
target = os.environ["TARGET"]
pat = os.environ["FAKE_PAT"]
pat2 = os.environ["FAKE_PAT2"]

class Client:
    def __init__(self):
        self.opener = urllib.request.build_opener(
            urllib.request.HTTPCookieProcessor(),
            urllib.request.HTTPSHandler(context=CTX),
        )
        self.csrf = ""
    def request(self, method, path, body=None, form=None, headers=None):
        data = None
        hdrs = dict(headers or {})
        if form is not None:
            data = urllib.parse.urlencode(form).encode()
            hdrs["Content-Type"] = "application/x-www-form-urlencoded"
        elif body is not None:
            data = json.dumps(body).encode()
            hdrs["Content-Type"] = "application/json"
        if method != "GET":
            hdrs["Origin"] = BASE
        if self.csrf and path.startswith("/api/"):
            hdrs["X-CSRF-Token"] = self.csrf
        req = urllib.request.Request(BASE + path, data=data, headers=hdrs, method=method)
        try:
            with self.opener.open(req, timeout=15) as resp:
                return resp.status, resp.read().decode()
        except urllib.error.HTTPError as exc:
            return exc.code, exc.read().decode()

client = Client()
code, page = client.request("GET", "/")
assert code == 200, code
password_raw = open("/tmp/e2e/host/admin-password.txt", "rb").read().strip()
password = base64.urlsafe_b64decode(password_raw + b"=" * (-len(password_raw) % 4)).decode()
m = re.search(r'name="csrf_token" value="([^"]+)"', page)
assert m, "login csrf missing"
code, body = client.request("POST", "/login", form={"csrf_token": m.group(1), "password": password})
assert code in (200, 302, 303), code
code, page = client.request("GET", "/")
assert code == 200 and "Multica" in page
m = re.search(r'name="csrf-token" content="([^"]+)"', page)
assert m, "session csrf missing"
client.csrf = m.group(1)

def api(method, path, body):
    code, text = client.request(method, path, body=body)
    try:
        payload = json.loads(text) if text else {}
    except Exception:
        payload = {}
    return code, payload

code, payload = api("POST", "/api/multica/connection/preview", {"target": target})
assert code == 200 and payload.get("normalized_after"), payload
code, page = api("POST", "/api/multica/connection/save", {"target": target, "pat": pat})
assert code == 200, (code, page)
assert page["saved"]["configured"] and page["saved"]["credential"] == "已配置"
assert page["status"]["state"] == "need_login", page["status"]
assert "pat-e2e" not in json.dumps(page), "PAT leaked to page view"

code, confirm = api("POST", "/api/multica/login/confirm", {"interrupt_daemon": False, "only_step1": False})
assert code == 200, confirm
token = confirm.get("confirm_token")
assert token
code, started = api("POST", "/api/multica/login", {"confirm_token": token, "interrupt_daemon": False, "only_step1": False})
assert code == 202, (code, started)
op_id = started.get("operation_id")
assert op_id
final = None
for _ in range(80):
    code, op = api("GET", "/api/multica/operations/" + urllib.parse.quote(op_id), None)
    assert code == 200, op
    if op.get("status") in ("success", "failed", "conflict"):
        final = op
        break
    time.sleep(0.1)
assert final and final.get("status") == "success", final
assert all(step["status"] == "success" for step in final["steps"]), final

profile_path = "/tmp/e2e/home/.multica/profiles/main/config.json"
with open(profile_path, encoding="utf-8") as fh:
    profile = json.load(fh)
assert profile.get("token") == pat and profile.get("server_url") == target
assert set(profile.keys()) == {"server_url", "token"}, profile
code, page = api("GET", "/api/multica", None)
assert code == 200 and page["effective"]["active"] and page["status"]["state"] == "running", page["status"]
assert page["daemon"]["running"], page["daemon"]

# A redirect followed by the CLI after a real CONNECT must be rejected by the
# egress proxy, must not commit a login, and must leave profile bytes unchanged.
profile_before = open(profile_path, "rb").read()
profile_stat_before = os.stat(profile_path)
open("/tmp/e2e/fake-login-mode", "w", encoding="utf-8").write("other-port\n")
code, confirm = api("POST", "/api/multica/login/confirm", {"interrupt_daemon": False, "only_step1": False})
assert code == 200, confirm
code, started = api("POST", "/api/multica/login", {"confirm_token": confirm["confirm_token"], "interrupt_daemon": False, "only_step1": False})
assert code == 202, (code, started)
failed = None
for _ in range(80):
    code, op = api("GET", "/api/multica/operations/" + urllib.parse.quote(started["operation_id"]), None)
    assert code == 200, op
    if op.get("status") in ("success", "failed", "conflict"):
        failed = op
        break
    time.sleep(0.1)
os.remove("/tmp/e2e/fake-login-mode")
assert failed and failed.get("status") == "failed", failed
step1 = failed["steps"][0]
assert step1["status"] == "failed" and step1["failure"]["class"] == "目标未获核准", step1
assert "synthetic body" not in json.dumps(failed) and "other.example" not in json.dumps(failed), failed
assert open(profile_path, "rb").read() == profile_before, "profile changed on rejected redirect"
profile_stat_after = os.stat(profile_path)
assert profile_stat_after.st_mode == profile_stat_before.st_mode and profile_stat_after.st_mtime_ns == profile_stat_before.st_mtime_ns
code, page = api("GET", "/api/multica", None)
assert code == 200 and page["daemon"]["running"], page["daemon"]

# Saving a new PAT while the daemon still runs the old login must report
# 待登录, and explain that the old login/daemon remain active.
code, page = api("POST", "/api/multica/connection/save", {"target": target, "pat": pat2})
assert code == 200, (code, page)
code, page = api("GET", "/api/multica", None)
assert code == 200, page
assert page["status"]["state"] == "need_login" and page["status"]["label"] == "待登录", page["status"]
assert "旧登录" in page["status"].get("reason", "") and "daemon" in page["status"].get("reason", ""), page["status"]
assert page["daemon"]["running"], page["daemon"]
assert page["effective"]["active"] and page["saved"]["credential_version"] != page["effective"]["credential_version"], (page["effective"], page["saved"])
assert open(profile_path, "rb").read() == profile_before, "save wrote profile"

# Address change requires PAT re-entry; blank PAT must not send the old token.
code, page = api("POST", "/api/multica/connection/save", {"target": target + "other", "pat": ""})
assert code in (400, 409), (code, page)
code, page = api("GET", "/api/multica", None)
assert page["saved"]["target"] == target, page["saved"]

# Clear disables Multica, keeps the running daemon and does not touch profile
# when remove_profile_login is false.
code, preview = api("POST", "/api/multica/connection/clear/preview", {})
assert code == 200 and preview.get("daemon_running"), preview
code, confirm = api("POST", "/api/multica/connection/clear/confirm", {"remove_profile_login": False})
assert code == 200, confirm
code, page = api("POST", "/api/multica/connection/clear", {"confirm_token": confirm["confirm_token"], "remove_profile_login": False})
assert code == 200 and page["status"]["state"] == "disabled", page
assert page["daemon"]["running"], "clear auto-stopped daemon"
with open(profile_path, encoding="utf-8") as fh:
    assert json.load(fh).get("token") == pat, "profile changed despite remove_profile_login=false"

# Restore returns to inherited mode and explains old entry waits for Web exit.
code, confirm = api("POST", "/api/multica/connection/restore/confirm", {})
assert code == 200, confirm
code, page = api("POST", "/api/multica/connection/restore", {"confirm_token": confirm["confirm_token"]})
assert code == 200 and page["status"]["mode"] == "inherited", page
assert page.get("inherited_note"), page
print("PASS: synthetic web B flow (preview/save/login/workspace/daemon/clear/restore)")
PY
then
    fail "synthetic Web B API flow failed"
fi

# Old entry is blocked while the Web process holds runtime.lock.
if docker exec -u ubuntu "$NAME" env HOME=/tmp/e2e/home \
        /usr/local/bin/runtime-manager runtime-gate --service multica --profile main --blocked-exit-code 1 -- /bin/sh -c 'exit 0' >/dev/null 2>&1; then
    fail "old entry gate allowed a command while Web held runtime.lock"
fi
pass "old entry blocked by runtime.lock held by Web"

# Fake CLI logs must show the proxy was used, login/workspace/status carry
# debug=yes while the daemon child has debug=no, forbidden env did not leak,
# and no raw response body or PAT reached logs.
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
    ! grep -q "$FAKE_PAT" /tmp/e2e/cli.log /tmp/e2e/serve.log &&
    ! grep -q "$FAKE_PAT2" /tmp/e2e/cli.log /tmp/e2e/serve.log
'; then
    pass "fake CLI used proxy, debug markers aligned by command, and no body/PAT in logs"
else
    fail "fake CLI log assertions failed"
fi

if docker exec -u ubuntu "$NAME" env FAKE_PAT="$FAKE_PAT" FAKE_PAT2="$FAKE_PAT2" sh -c '
    test "$(stat -c %a /tmp/e2e/home/.multica/profiles/main/config.json)" = 600 &&
    ! grep -rq "$FAKE_PAT" /tmp/e2e/serve.log /tmp/e2e/cli.log &&
    ! grep -rq "$FAKE_PAT2" /tmp/e2e/serve.log /tmp/e2e/cli.log
'; then
    pass "profile mode and log secrecy checks"
else
    fail "profile/log secrecy check failed"
fi

echo "PASS: e2e-web-b complete"