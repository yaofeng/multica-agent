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

# Read one value from .env without sourcing the file. Explicit exported
# variables take precedence over .env, matching Compose interpolation.
dotenv_value() {
    local key="$1" value=""
    if [ -r .env ]; then
        value="$(sed -n "s/^[[:space:]]*${key}[[:space:]]*=[[:space:]]*//p" .env | tail -n 1 | tr -d '\r')"
        value="${value%%#*}"
        value="$(printf '%s' "$value" | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//' -e 's/^"//' -e 's/"$//' -e "s/^'//" -e "s/'$//")"
    fi
    printf '%s' "$value"
}

web_mode_enabled() {
    local value="${MULTICA_WEB_MODE:-}"
    if [ -z "$value" ]; then
        value="$(dotenv_value MULTICA_WEB_MODE)"
    fi
    case "$value" in
        1|[Tt][Rr][Uu][Ee]) return 0 ;;
        *) return 1 ;;
    esac
}

WEB_ENABLED=0
if web_mode_enabled; then
    WEB_ENABLED=1
fi
WEB_PORT="${MULTICA_WEB_PORT:-}"
if [ -z "$WEB_PORT" ]; then
    WEB_PORT="$(dotenv_value MULTICA_WEB_PORT)"
fi
WEB_PORT="${WEB_PORT:-18443}"

compose() {
    if [ "$WEB_ENABLED" = 1 ]; then
        docker compose -f docker-compose.yml -f docker-compose.web.yml "$@"
    else
        docker compose "$@"
    fi
}

mkdir -p data/multica
# If the directory was created by an earlier root-run container, hand it back
# to the host user so the runtime (UID 1000) can write its profile.
if [ ! -w data/multica ]; then
    docker run --rm -v "$PWD/data:/data" ubuntu:24.04 \
        chown -R "$(id -u):$(id -g)" /data/multica
fi

dir_mode() {
    stat -c '%a' "$1" 2>/dev/null || stat -f '%Lp' "$1" 2>/dev/null || echo unknown
}

# Create a Web host directory with mode 0700 without letting Docker create it
# as root. If the directory already exists and is not owned by this user (for
# example it was created by image uid 1000), do not chmod it: chmod would fail
# under set -e and the directory is already private to its owner.
ensure_web_host_dir() {
    local dir="$1" mode
    if [ -L "$dir" ] || { [ -e "$dir" ] && [ ! -d "$dir" ]; }; then
        echo "ERROR: $dir must be a real directory (not a file or symlink)." >&2
        exit 1
    fi
    if [ ! -d "$dir" ]; then
        if ! mkdir -p "$dir"; then
            echo "ERROR: could not create $dir." >&2
            exit 1
        fi
    fi
    if [ "$(id -u)" = "0" ]; then
        # A root-run start must hand the directories to the image user (1000)
        # so web-init and serve can write them without root-owned files.
        chmod 700 "$dir" || { echo "ERROR: could not set mode 0700 on $dir." >&2; exit 1; }
        chown 1000:1000 "$dir" || { echo "ERROR: could not set owner 1000:1000 on $dir." >&2; exit 1; }
    elif [ -O "$dir" ]; then
        chmod 700 "$dir" || { echo "ERROR: could not set mode 0700 on $dir." >&2; exit 1; }
    else
        mode="$(dir_mode "$dir")"
        if [ "$mode" != "700" ]; then
            echo "WARNING: $dir is owned by another user and has mode $mode; leaving it unchanged (expected 0700)." >&2
        fi
    fi
}

WEB_FIRST_INIT=0
WEB_DIRS_INSPECTABLE=0
if [ "$WEB_ENABLED" = 1 ]; then
    # Host layout: password original, secrets directory, TLS directory, state
    # directory. All directories are created here so bind mounts never rely on
    # Docker's root-owned create_host_path behavior.
    ensure_web_host_dir "$PWD/secrets"
    ensure_web_host_dir "$PWD/data/web-host"
    ensure_web_host_dir "$PWD/secrets/web"
    ensure_web_host_dir "$PWD/secrets/web-tls"
    ensure_web_host_dir "$PWD/data/web"
    if [ -r "$PWD/data/web" ] && [ -x "$PWD/data/web" ] \
        && [ -r "$PWD/secrets/web" ] && [ -x "$PWD/secrets/web" ]; then
        WEB_DIRS_INSPECTABLE=1
        # Auto-initialize only on a genuinely first start: both the state
        # snapshot and master key are absent. An existing snapshot without its
        # key must be recovered explicitly from backup, never re-keyed here.
        if [ ! -e "$PWD/data/web/state.json" ] && [ ! -e "$PWD/secrets/web/web_master" ]; then
            WEB_FIRST_INIT=1
        fi
    fi
fi

echo "==> Building image"
compose build

if [ "$WEB_ENABLED" = 1 ]; then
    if [ "$WEB_FIRST_INIT" = 1 ]; then
        echo "==> First initialization: web admin credentials, certificate and state key"
        if ! compose --profile web-init run --rm --no-deps web-init; then
            echo "ERROR: web-init failed. Fix the reported problem, then run the explicit web-init command from README.md." >&2
            exit 1
        fi
    elif [ "$WEB_DIRS_INSPECTABLE" = 1 ]; then
        echo "==> Checking web initialization files"
        missing=""
        for path in \
            "$PWD/data/web-host/admin-password.txt" \
            "$PWD/secrets/web/web_admin_digest" \
            "$PWD/secrets/web/web_master" \
            "$PWD/secrets/web-tls/admin.crt" \
            "$PWD/secrets/web-tls/admin.key"; do
            if [ ! -e "$path" ]; then
                missing="$missing ${path#$PWD/}"
            fi
        done
        if [ -n "$missing" ]; then
            echo "WARNING: Web initialization is incomplete; missing:$missing" >&2
            echo "start.sh does not overwrite existing files or re-key an existing state snapshot." >&2
            echo "Restore missing files from backup, then run this explicit recovery command if needed:" >&2
            echo "  docker compose -f docker-compose.yml -f docker-compose.web.yml --profile web-init run --rm --no-deps web-init" >&2
        fi
    else
        echo "WARNING: cannot inspect $PWD/data/web or $PWD/secrets/web (owned by another user). Skipping automatic web-init; see the UID rules in README.md." >&2
    fi
    echo "==> Starting runtime"
    compose up -d
    echo "Admin console: https://127.0.0.1:${WEB_PORT}/"
    echo "Admin password: data/web-host/admin-password.txt"
    echo "Read password without sudo: docker run --rm --entrypoint /bin/cat -v \"$PWD/data/web-host:/host-web:ro\" multica-runtime:latest /host-web/admin-password.txt"
    echo "Certificate: secrets/web-tls/admin.crt"
    compose logs -f
    exit 0
fi

# The container exits cleanly when it is not signed in, so always make sure the
# profile has a valid token before starting the daemon.
if compose run --rm runtime login; then
    echo "==> Starting runtime"
    compose up -d
    compose logs -f
else
    echo "Login did not complete; fix the token and re-run ./start.sh" >&2
    exit 1
fi
