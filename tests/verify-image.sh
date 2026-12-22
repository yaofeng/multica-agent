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
    [ -f "$ROOT/offline/vendor/modules.txt" ] \
        || fail "offline Go vendor tree missing; run ./scripts/prepare.sh first (verify-helper export needs it even with --no-build)"
}

if [ "$NO_BUILD" = 0 ]; then
    [ -x "$ROOT/offline/bin/multica" ] \
        || fail "offline assets missing; run ./scripts/prepare.sh first"
    [ -n "$(find "$ROOT/offline/debs" -maxdepth 1 -name '*.deb' -print -quit 2>/dev/null)" ] \
        || fail "offline .deb files missing; run ./scripts/prepare.sh first"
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