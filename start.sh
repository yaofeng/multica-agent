#!/usr/bin/env bash
#
# Build and start the Multica runtime. The first start runs the login flow.
#
set -euo pipefail
cd "$(dirname "$0")"

# Locked toolchain versions shared with scripts/prepare.sh and Dockerfile.
# shellcheck disable=SC1091
. "$PWD/scripts/versions.env"
GO_TARBALL="offline/go/go${GO_VERSION}.linux-${GO_ARCH}.tar.gz"
NODE_TARBALL="offline/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz"

if [ ! -x offline/bin/multica ] || ! compgen -G "offline/gh/gh_*.deb" >/dev/null \
    || [ ! -d offline/npm-global ] || [ ! -d offline/debs ] \
    || [ ! -f "$GO_TARBALL" ] || [ ! -f "$NODE_TARBALL" ] \
    || [ ! -f offline/vendor/modules.txt ]; then
    echo "Offline assets missing — run ./scripts/prepare.sh first." >&2
    exit 1
fi

if [ ! -f .env ]; then
    cp .env.example .env
    echo "Created .env from .env.example — put MULTICA_TOKEN in it (or leave it empty and paste the token when prompted)."
fi

mkdir -p data/multica
# If the directory was created by an earlier root-run container, hand it back
# to the host user so the runtime (UID 1000) can write its profile.
if [ ! -w data/multica ]; then
    docker run --rm -v "$PWD/data:/data" ubuntu:24.04 \
        chown -R "$(id -u):$(id -g)" /data/multica
fi

echo "==> Building image"
docker compose build

# The container exits cleanly when it is not signed in, so always make sure the
# profile has a valid token before starting the daemon.
if docker compose run --rm runtime login; then
    echo "==> Starting runtime"
    docker compose up -d
    docker compose logs -f
else
    echo "Login did not complete; fix the token and re-run ./start.sh" >&2
    exit 1
fi