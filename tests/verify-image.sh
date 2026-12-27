#!/usr/bin/env bash
#
# Verify the built image in an isolated container: no host paths are mounted.
# A fixed fixture HOME (fake keys) is copied in with `docker cp`, then the
# renderer (/usr/local/bin/render-config, the compatibility entry for
# `runtime-manager render-config`) runs twice inside the container. The Go
# verification helper is exported from the Dockerfile's verify-helper stage and
# copied into the container; it is not part of the runtime image.
#
# Usage:
#   tests/verify-image.sh                  # build the image, then verify
#   tests/verify-image.sh --no-build       # reuse $IMAGE (still exports the
#                                          # Go verify helper via Dockerfile)
#   tests/verify-image.sh --refresh-models # regenerate the Codex catalog
#                                          # fixture from the image's codex
#
# Environment:
#   IMAGE=multica-runtime:latest           image tag to build/use
#
# Requires Docker on the host. Both modes need the offline Go toolchain and
# vendor tree from ./scripts/prepare.sh to build/export the verify-helper
# stage; building the image also needs the remaining offline assets. Output is
# PASS or FAIL; the exit status is 1 on failure.
#
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
# Locked toolchain versions shared with scripts/prepare.sh and Dockerfile.
# shellcheck disable=SC1091
. "$ROOT/scripts/versions.env"
GO_TARBALL="$ROOT/offline/go/go${GO_VERSION}.linux-${GO_ARCH}.tar.gz"
# Keep in sync with internal/web/multica_types.go VerifiedMulticaCLIVersions
# and the default MULTICA_VERSION in scripts/versions.env.
MULTICA_VERIFIED_VERSIONS="0.17.1"
IMAGE="${IMAGE:-multica-runtime:latest}"
NO_BUILD="${NO_BUILD:-0}"
REFRESH_MODELS="${REFRESH_MODELS:-0}"
FIXTURE_HOME="$ROOT/tests/fixtures/image-check/home"
FAKE_KEY="sk-fake-magpie-key-for-verify"
DEFAULT_MODEL="group/deepseek-v4.1-flash"
NAME="multica-magpie-verify-$$"

usage() {
    awk 'NR == 1 { next } /^set / { exit } { sub(/^# ?/, ""); print }' "$0"
}

for arg in "$@"; do
    case "$arg" in
        --no-build) NO_BUILD=1 ;;
        --refresh-models) REFRESH_MODELS=1 ;;
        -h|--help) usage; exit 0 ;;
        *) echo "unknown argument: $arg" >&2; usage >&2; exit 2 ;;
    esac
done

fail() {
    echo "FAIL: $*" >&2
    exit 1
}

command -v docker >/dev/null 2>&1 || fail "docker CLI not found on this host"

require_helper_assets() {
    [ -f "$GO_TARBALL" ] \
        || fail "offline Go toolchain missing ($GO_TARBALL); run ./scripts/prepare.sh first (verify-helper export needs it even with --no-build)"
    [ -f "$ROOT/offline/build-inputs/go.env" ] \
        || fail "offline Go build input missing; run ./scripts/prepare.sh first (verify-helper export needs it even with --no-build)"
    [ -f "$ROOT/offline/vendor/modules.txt" ] \
        || fail "offline Go vendor tree missing; run ./scripts/prepare.sh first (verify-helper export needs it even with --no-build)"
}

if [ "$NO_BUILD" = 0 ]; then
    [ -x "$ROOT/offline/bin/multica" ] \
        || fail "offline assets missing; run ./scripts/prepare.sh first"
    [ -n "$(find "$ROOT/offline/debs" -maxdepth 1 -name '*.deb' -print -quit 2>/dev/null)" ] \
        || fail "offline .deb files missing; run ./scripts/prepare.sh first"
    [ -f "$ROOT/offline/build-inputs/node.env" ] \
        || fail "offline Node build input missing; run ./scripts/prepare.sh first"
    require_helper_assets
    echo "==> Building $IMAGE"
    docker build -t "$IMAGE" "$ROOT" || fail "docker build failed"
else
    docker image inspect "$IMAGE" >/dev/null 2>&1 \
        || fail "image $IMAGE not found; drop --no-build or set IMAGE"
    require_helper_assets
    echo "==> Reusing $IMAGE"
fi

TMP="$(mktemp -d "${TMPDIR:-/tmp}/multica-magpie-verify.XXXXXX")"
cleanup() {
    docker rm -f "$NAME" >/dev/null 2>&1 || true
    rm -rf "$TMP"
}
trap cleanup EXIT

echo "==> Starting an isolated container (no host mounts)"
docker run -d --name "$NAME" --entrypoint /bin/sleep "$IMAGE" 3600 >/dev/null \
    || fail "could not start $IMAGE"
mounts="$(docker inspect -f '{{len .Mounts}}' "$NAME" 2>/dev/null || echo '?')"
[ "$mounts" = "0" ] || fail "verification container unexpectedly has $mounts mount(s)"
if docker exec "$NAME" test -e /magpie-verify 2>/dev/null; then
    fail "verification helper leaked into the runtime image"
fi

echo "==> Exporting the verification helper from the build stage"
HELPER_DIR="$TMP/helper"
mkdir -p "$HELPER_DIR"
docker build --target verify-helper --output "type=local,dest=$HELPER_DIR" "$ROOT" \
    || fail "could not build/export the verify helper"
[ -x "$HELPER_DIR/magpie-verify" ] \
    || fail "verification helper was not exported by the build stage"

docker exec "$NAME" mkdir -p /tmp/magpie-verify \
    || fail "could not prepare the container work directory"
docker cp "$HELPER_DIR/magpie-verify" "$NAME:/tmp/magpie-verify/magpie-verify" \
    || fail "could not copy the verification helper"
docker exec -u root "$NAME" chown -R ubuntu:ubuntu /tmp/magpie-verify \
    || fail "could not give the runtime user ownership of the helper"

if [ "$REFRESH_MODELS" = 1 ]; then
    echo "==> Regenerating the Codex catalog fixture from the image's codex"
    if ! docker exec -u ubuntu \
            -e HOME=/tmp/magpie-catalog-gen \
            -e CODEX_HOME=/tmp/magpie-catalog-gen/.codex \
            "$NAME" sh -c 'mkdir -p "$CODEX_HOME" && codex debug models > "$HOME/catalog.json"'; then
        fail "could not dump the image's built-in Codex catalog"
    fi
    if ! docker exec -u ubuntu "$NAME" /tmp/magpie-verify/magpie-verify refresh-models \
            /tmp/magpie-catalog-gen/catalog.json \
            /tmp/magpie-catalog-gen/models.json; then
        fail "could not trim the image's Codex catalog"
    fi
    docker cp "$NAME:/tmp/magpie-catalog-gen/models.json" \
        "$FIXTURE_HOME/.codex/models.json" \
        || fail "could not write the refreshed catalog fixture"
fi

echo "==> Copying the fixture HOME into the container"
docker exec "$NAME" mkdir -p /tmp/magpie-verify/home \
    || fail "could not prepare the container work directory"
docker cp "$FIXTURE_HOME/." "$NAME:/tmp/magpie-verify/home/" \
    || fail "could not copy the fixture HOME"
docker cp "$ROOT/tests/fixtures/models.json" "$NAME:/tmp/magpie-verify/v1-models.json" \
    || fail "could not copy the fake /v1/models response"
docker exec -u root "$NAME" chown -R ubuntu:ubuntu /tmp/magpie-verify \
    || fail "could not give the runtime user ownership of the fixture"
docker exec -u ubuntu "$NAME" test -x /usr/local/bin/runtime-manager \
    || fail "runtime-manager binary missing from the image"

echo "==> Running in-container checks"
if docker exec -u ubuntu \
        -e HOME=/tmp/magpie-verify/home \
        -e DSH_HOME=/tmp/magpie-verify/home/.dsh \
        -e CODEX_HOME=/tmp/magpie-verify/home/.codex \
        -e MAGPIE_API_KEY="$FAKE_KEY" \
        -e MAGPIE_DEFAULT_MODEL="$DEFAULT_MODEL" \
        -e MAGPIE_MODELS_FIXTURE=/tmp/magpie-verify/v1-models.json \
        -e RENDER_CONFIG=/usr/local/bin/render-config \
        "$NAME" /tmp/magpie-verify/magpie-verify check; then
    echo "PASS: isolated image verification succeeded"
else
    fail "isolated image verification failed"
fi

echo "==> Running web admin image checks"
docker exec -u ubuntu "$NAME" sh -c 'command -v tini >/dev/null 2>&1' \
    || fail "tini is missing from the image"
if docker exec -u ubuntu "$NAME" tini -- /usr/local/bin/runtime-manager web-init --help \
        | grep -q 'usage: runtime-manager web-init'; then
    echo "PASS: tini runs runtime-manager and web-init usage is embedded"
else
    fail "tini could not run runtime-manager web-init --help"
fi

echo "==> Checking the image Multica CLI version"
MULTICA_CLI_VERSION_OUT="$(docker exec -u ubuntu "$NAME" multica --version 2>/dev/null | head -n 1 || true)"
MULTICA_CLI_VERSION="$(printf '%s\n' "$MULTICA_CLI_VERSION_OUT" | awk '{print $2}')"
case " ${MULTICA_VERIFIED_VERSIONS} " in
    *" ${MULTICA_CLI_VERSION:-missing} "*) ;;
    *) fail "image Multica CLI version '${MULTICA_CLI_VERSION:-missing}' is not in the verified list (${MULTICA_VERIFIED_VERSIONS})" ;;
esac
echo "PASS: image Multica CLI version ${MULTICA_CLI_VERSION} is in the verified list (${MULTICA_VERIFIED_VERSIONS})"

echo "==> Checking the image Claude Code version"
CLAUDE_CODE_IMAGE_VERSION="$(docker exec -u ubuntu "$NAME" claude --version 2>/dev/null | grep -Eo '[0-9]+\.[0-9]+\.[0-9]+' | head -n 1 || true)"
[ "$CLAUDE_CODE_IMAGE_VERSION" = "$CLAUDE_CODE_VERSION" ] \
    || fail "image Claude Code version '${CLAUDE_CODE_IMAGE_VERSION:-missing}' does not match pinned CLAUDE_CODE_VERSION ${CLAUDE_CODE_VERSION}"
echo "PASS: image Claude Code version ${CLAUDE_CODE_IMAGE_VERSION} matches pinned ${CLAUDE_CODE_VERSION}"

docker exec -u ubuntu "$NAME" sh -c \
    'rm -rf /tmp/multica-web-verify && mkdir -p \
        /tmp/multica-web-verify/data/multica \
        /tmp/multica-web-verify/host \
        /tmp/multica-web-verify/secrets \
        /tmp/multica-web-verify/tls \
        /tmp/multica-web-verify/state \
        /tmp/multica-web-verify/empty-state \
        /tmp/multica-web-verify/snapshot-host \
        /tmp/multica-web-verify/snapshot-secrets \
        /tmp/multica-web-verify/snapshot-tls \
        /tmp/multica-web-verify/snapshot-state' \
    || fail "could not prepare the web verification directory"
if docker exec -u ubuntu "$NAME" sh -c '
        /usr/local/bin/runtime-manager web-init \
            --host-dir /tmp/multica-web-verify/host \
            --secrets-dir /tmp/multica-web-verify/secrets \
            --tls-dir /tmp/multica-web-verify/tls \
            --state-dir /tmp/multica-web-verify/state \
            >/tmp/multica-web-verify/init.log 2>&1
    '; then
    echo "PASS: web-init generated certificate, password digest and master key"
else
    web_init_rc=$?
    init_log_bytes="$(docker exec -u ubuntu "$NAME" sh -c '
        log=/tmp/multica-web-verify/init.log
        if [ -f "$log" ]; then wc -c <"$log"; else printf 0; fi
    ' 2>/dev/null | tr -d '[:space:]' || true)"
    init_log_bytes="${init_log_bytes:-unknown}"
    {
        printf 'FAIL: web-init failed inside the image (exit code %s; init.log %s bytes).\n' "$web_init_rc" "$init_log_bytes"
        printf 'To inspect the failure privately after this script exits, run this disposable container with the same image, user, arguments and web-init command (no network, no host mounts; it creates its own directories):\n'
        printf "  docker run --rm --log-driver none --network none --user ubuntu --entrypoint /bin/sh %s -c 'mkdir -p /tmp/multica-web-verify/host /tmp/multica-web-verify/secrets /tmp/multica-web-verify/tls /tmp/multica-web-verify/state && /usr/local/bin/runtime-manager web-init --host-dir /tmp/multica-web-verify/host --secrets-dir /tmp/multica-web-verify/secrets --tls-dir /tmp/multica-web-verify/tls --state-dir /tmp/multica-web-verify/state'\n" "$IMAGE"
        printf 'The output may contain deployment secrets. Inspect it privately in your terminal only; do not paste it into an issue or attachment.\n'
    } >&2
    exit 1
fi
if docker exec -i -u ubuntu "$NAME" python3 - <<'WEBPY'
import base64
import os
import ssl
import stat
import sys

root = "/tmp/multica-web-verify"
def mode(path):
    return stat.S_IMODE(os.stat(path).st_mode)
for path, want in [
    (root + "/host", 0o700),
    (root + "/secrets", 0o700),
    (root + "/tls", 0o700),
    (root + "/state", 0o700),
    (root + "/tls/admin.crt", 0o600),
    (root + "/tls/admin.key", 0o600),
    (root + "/host/admin-password.txt", 0o600),
    (root + "/secrets/web_admin_digest", 0o600),
    (root + "/secrets/web_master", 0o600),
]:
    if mode(path) != want:
        sys.exit(1)
if sorted(os.listdir(root + "/host")) != [".web-init.lock", "admin-password.txt"]:
    sys.exit(1)
lock_path = root + "/host/.web-init.lock"
lock_mode = os.lstat(lock_path).st_mode
if not stat.S_ISREG(lock_mode) or stat.S_IMODE(lock_mode) != 0o600:
    sys.exit(1)
if sorted(os.listdir(root + "/secrets")) != ["web_admin_digest", "web_master"]:
    sys.exit(1)
if sorted(os.listdir(root + "/tls")) != ["admin.crt", "admin.key"]:
    sys.exit(1)
if os.listdir(root + "/state"):
    sys.exit(1)
password_raw = open(root + "/host/admin-password.txt", "rb").read().strip()
password = base64.urlsafe_b64decode(password_raw + b"=" * (-len(password_raw) % 4))
master_raw = open(root + "/secrets/web_master", "rb").read().strip()
master = base64.b64decode(master_raw)
if len(password) != 32 or len(master) != 32:
    sys.exit(1)
digest = open(root + "/secrets/web_admin_digest", "rb").read().strip()
if not digest.startswith(b"pbkdf2-sha256$") or password_raw in digest:
    sys.exit(1)
info = ssl._ssl._test_decode_cert(root + "/tls/admin.crt")
names = {value.lower() for key, value in info.get("subjectAltName", ()) if key in ("DNS", "IP Address")}
loop6 = "::1" in names or "0:0:0:0:0:0:0:1" in names
if not ({"localhost", "127.0.0.1"} <= names and loop6):
    sys.exit(1)
init_log = open(root + "/init.log", "rb").read()
for secret in (password_raw, master_raw, digest):
    if secret and secret in init_log:
        sys.exit(1)
WEBPY
then
    echo "PASS: web-init files are private, certificates contain loopback SANs and secrets are 32 bytes"
else
    fail "web-init file modes, certificate SANs or secret sizes are invalid"
fi

if docker exec -u ubuntu "$NAME" sh -c '
        mkdir -p /tmp/multica-web-verify/snapshot-state &&
        printf "{\"version\":1}\n" > /tmp/multica-web-verify/snapshot-state/state.json &&
        chmod 600 /tmp/multica-web-verify/snapshot-state/state.json &&
        if /usr/local/bin/runtime-manager web-init \
            --host-dir /tmp/multica-web-verify/snapshot-host \
            --secrets-dir /tmp/multica-web-verify/snapshot-secrets \
            --tls-dir /tmp/multica-web-verify/snapshot-tls \
            --state-dir /tmp/multica-web-verify/snapshot-state \
            >/tmp/multica-web-verify/snapshot-init.log 2>&1; then
            exit 1
        fi
        grep -q "restore the master key from backup" /tmp/multica-web-verify/snapshot-init.log || exit 2
        test -z "$(ls -A /tmp/multica-web-verify/snapshot-secrets)" || exit 3
        test "$(ls -A /tmp/multica-web-verify/snapshot-host)" = ".web-init.lock" || exit 4
        test -z "$(ls -A /tmp/multica-web-verify/snapshot-tls)" || exit 5
        test "$(cat /tmp/multica-web-verify/snapshot-state/state.json)" = "{\"version\":1}" || exit 6
    '; then
    echo "PASS: web-init refuses to generate a new key when state.json exists without its master key"
else
    fail "web-init did not refuse a state snapshot with a missing master key"
fi

if docker exec -u ubuntu \
        -e HOME=/tmp/magpie-verify/home \
        -e MULTICA_WEB_DATA_DIR=/tmp/multica-web-verify/empty-state \
        "$NAME" sh -c '
            log=/tmp/multica-web-verify/missing.log
            /usr/local/bin/runtime-manager serve >"$log" 2>&1 &
            pid=$!
            sleep 1
            kill -0 "$pid" || exit 1
            kill -TERM "$pid"
            wait "$pid" || exit 1
            grep -q "admin listener disabled" "$log"
        '; then
    echo "PASS: serve stays alive with the listener closed when certificate/digest are missing"
else
    fail "serve did not stay alive with the listener closed"
fi

if docker exec -u ubuntu \
        -e HOME=/tmp/magpie-verify/home \
        -e MULTICA_WEB_DATA_DIR=/tmp/multica-web-verify/state \
        -e MULTICA_WEB_ADMIN_DIGEST_FILE=/tmp/multica-web-verify/secrets/web_admin_digest \
        -e MULTICA_WEB_MASTER_KEY_FILE=/tmp/multica-web-verify/secrets/web_master \
        -e MULTICA_WEB_CERT_FILE=/tmp/multica-web-verify/tls/admin.crt \
        -e MULTICA_WEB_KEY_FILE=/tmp/multica-web-verify/tls/admin.key \
        -e MULTICA_WEB_LISTEN=127.0.0.1:18443 \
        "$NAME" sh -c '
            log=/tmp/multica-web-verify/serve.log
            /usr/local/bin/runtime-manager serve >"$log" 2>&1 &
            pid=$!
            ok=0
            for i in 1 2 3 4 5 6 7 8 9 10; do
                if curl -sk --max-time 2 -c /tmp/multica-web-verify/cookies.txt https://127.0.0.1:18443/ -o /tmp/multica-web-verify/login.html 2>/dev/null; then
                    ok=1
                    break
                fi
                sleep 0.3
            done
            if [ "$ok" != 1 ]; then kill -TERM "$pid" 2>/dev/null || true; wait "$pid" || true; exit 1; fi
            grep -q "进入管理台" /tmp/multica-web-verify/login.html || exit 2
            csrf="$(grep -o "name=\"csrf_token\" value=\"[^\"]*\"" /tmp/multica-web-verify/login.html | head -n 1 | sed "s/.*value=\"//;s/\"$//")"
            test -n "$csrf" || exit 5
            password="$(cat /tmp/multica-web-verify/host/admin-password.txt)"
            login_code="$(curl -sk --max-time 3 -b /tmp/multica-web-verify/cookies.txt -c /tmp/multica-web-verify/cookies.txt -o /dev/null -w "%{http_code}" -H "Origin: https://127.0.0.1:18443" --data-urlencode "csrf_token=$csrf" --data-urlencode "password=$password" https://127.0.0.1:18443/login)"
            test "$login_code" = 303 || exit 6
            magpie_code="$(curl -sk --max-time 3 -b /tmp/multica-web-verify/cookies.txt -o /tmp/multica-web-verify/magpie.html -w "%{http_code}" https://127.0.0.1:18443/magpie)"
            test "$magpie_code" = 200 || exit 7
            grep -q "密钥查询" /tmp/multica-web-verify/magpie.html || exit 8
            grep -q "未配置 Magpie" /tmp/multica-web-verify/magpie.html || exit 9
            if grep -q "尚未开放" /tmp/multica-web-verify/magpie.html; then exit 10; fi
            overview_code="$(curl -sk --max-time 3 -b /tmp/multica-web-verify/cookies.txt -o /tmp/multica-web-verify/overview.html -w "%{http_code}" https://127.0.0.1:18443/)"
            test "$overview_code" = 200 || exit 15
            grep -q "data-magpie-card" /tmp/multica-web-verify/overview.html || exit 16
            grep -q "未配置 Magpie" /tmp/multica-web-verify/overview.html || exit 17
            grep -q ">配置" /tmp/multica-web-verify/overview.html || exit 18
            js_code="$(curl -sk --max-time 3 -o /tmp/multica-web-verify/app.js -w "%{http_code}" https://127.0.0.1:18443/static/app.js)"
            test "$js_code" = 200 || exit 11
            grep -q "function initMagpie" /tmp/multica-web-verify/app.js || exit 12
            grep -q "initMagpie();" /tmp/multica-web-verify/app.js || exit 13
            grep -q "function initOverviewMagpie" /tmp/multica-web-verify/app.js || exit 19
            grep -q "initOverviewMagpie();" /tmp/multica-web-verify/app.js || exit 20
            grep -q "/api/magpie/confirm/cancel" /tmp/multica-web-verify/app.js || exit 21
            grep -q "/api/magpie/startup-render/retry" /tmp/multica-web-verify/app.js || exit 22
            if grep -Eq "localStorage|sessionStorage|document.cookie" /tmp/multica-web-verify/app.js; then exit 14; fi
            kill -TERM "$pid" 2>/dev/null || true
            wait "$pid" || true
            test "$(stat -c %a /tmp/multica-web-verify/state/state.json)" = 600 || exit 3
            python3 -c "import json; d=json.load(open(\"/tmp/multica-web-verify/state/state.json\")); assert d[\"version\"] == 1 and d[\"credentials\"] == {} and d[\"connections\"][\"multica\"][\"mode\"] == \"inherited\" and d[\"connections\"][\"magpie\"][\"mode\"] == \"inherited\"" || exit 4
        '; then
    echo "PASS: serve listens with HTTPS, renders login, real Magpie/overview pages and JS endpoints without persistent storage, and creates version 1 state.json with mode 600"
else
    fail "serve HTTPS/login/Magpie/state image check failed"
fi
