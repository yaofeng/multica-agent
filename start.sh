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
NODE_TARBALL="offline/node/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz"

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

dir_owner() {
    stat -c '%u:%g' "$1" 2>/dev/null || stat -f '%u:%g' "$1" 2>/dev/null || echo unknown
}

# Create the shared parent (secrets) when missing without changing any
# pre-existing directory's mode or owner. Existing parents are only checked
# for traversal by the current user and reported otherwise.
ensure_web_parent_dir() {
    local dir="$1" mode owner
    if [ -L "$dir" ] || { [ -e "$dir" ] && [ ! -d "$dir" ]; }; then
        echo "ERROR: $dir must be a real directory (not a file or symlink)." >&2
        exit 1
    fi
    if [ ! -d "$dir" ]; then
        if ! mkdir -p "$dir"; then
            echo "ERROR: could not create $dir." >&2
            exit 1
        fi
        return 0
    fi
    if [ ! -r "$dir" ] || [ ! -x "$dir" ]; then
        mode="$(dir_mode "$dir")"
        owner="$(dir_owner "$dir")"
        echo "WARNING: existing shared parent $dir is owned by $owner (uid:gid) and has mode $mode; leaving it unchanged." >&2
        echo "         The current user cannot traverse it; have the host administrator grant read/execute access." >&2
    fi
}

# Warn when this non-root, non-UID-1000 host user creates a Web leaf directory.
# The directory keeps its owner and already has mode 0700; Docker Desktop
# accepts that owner, so startup continues. On Linux the administrator can
# prepare the directories with the documented install command.
warn_current_user_owned_web_dir() {
    local dir="$1" uid="$2"
    echo "WARNING: newly created $dir is owned by the current user (uid $uid), not container uid 1000; on Linux container uid 1000 may not be able to write it." >&2
    echo "         Docker Desktop supports this owner, so startup continues; ownership is unchanged and mode has been set to 0700." >&2
    echo "         If container uid 1000 cannot write it on Linux, prepare the Web directories as the host administrator with:" >&2
    echo "         install -d -o 1000 -g 1000 -m 0700 secrets data/web-host secrets/web secrets/web-tls data/web" >&2
    echo "         See README.md (Linux UID rules) for details." >&2
}

# Initialize only a Web leaf directory created by this run: always chmod 0700
# (failure aborts startup), and under root hand it to image uid 1000. A
# non-root, non-UID-1000 creator keeps its existing owner and only warns, with
# mode already set to 0700. start.sh never chmods or chowns a pre-existing directory,
# even when running as root; warnings cover a non-0700 mode and ownership
# mismatches that matter for container uid 1000 (current-user ownership only
# warns on Linux hosts).
ensure_web_host_dir() {
    local dir="$1" mode owner created=0 uid
    if [ -L "$dir" ] || { [ -e "$dir" ] && [ ! -d "$dir" ]; }; then
        echo "ERROR: $dir must be a real directory (not a file or symlink)." >&2
        exit 1
    fi
    if [ ! -d "$dir" ]; then
        if mkdir "$dir" 2>/dev/null; then
            created=1
        elif [ -L "$dir" ] || { [ -e "$dir" ] && [ ! -d "$dir" ]; }; then
            echo "ERROR: $dir must be a real directory (not a file or symlink)." >&2
            exit 1
        elif [ ! -d "$dir" ]; then
            echo "ERROR: could not create $dir." >&2
            exit 1
        fi
    fi
    if [ "$created" = 1 ]; then
        uid="$(id -u)"
        chmod 700 "$dir" || { echo "ERROR: could not set mode 0700 on $dir." >&2; exit 1; }
        if [ "$uid" = "0" ]; then
            # A root-run start must hand newly created Web leaf directories to
            # the image user (1000) so web-init and serve can write them.
            chown 1000:1000 "$dir" || { echo "ERROR: could not set owner 1000:1000 on $dir." >&2; exit 1; }
        elif [ ! -O "$dir" ]; then
            echo "ERROR: could not initialize ownership of newly created $dir." >&2
            exit 1
        elif [ "$uid" != "1000" ]; then
            warn_current_user_owned_web_dir "$dir" "$uid"
        fi
        return 0
    fi
    mode="$(dir_mode "$dir")"
    owner="$(dir_owner "$dir")"
    uid="$(id -u)"
    if [ "$mode" != "700" ]; then
        echo "WARNING: pre-existing $dir has mode $mode; leaving it unchanged." >&2
        echo "         Container uid 1000 needs this directory to have mode 0700; have the host administrator set it with chmod 700." >&2
    fi
    if [ "$owner" != "1000:1000" ]; then
        local owner_uid="${owner%%:*}"
        if [ "$uid" = "0" ]; then
            echo "WARNING: pre-existing $dir is owned by $owner (uid:gid); leaving it unchanged." >&2
            echo "         Container uid 1000 needs this directory owned by 1000:1000; prepare it as root with chown 1000:1000." >&2
        elif [ "$owner_uid" = "$uid" ]; then
            if [ "$uid" != "1000" ] && [ "$(uname -s 2>/dev/null || true)" = "Linux" ]; then
                echo "WARNING: pre-existing $dir is owned by the current user (uid $uid), not container uid 1000; on Linux container uid 1000 may not be able to write it." >&2
                echo "         Ownership is left unchanged; if container uid 1000 cannot write it on Linux, prepare the Web directories as the host administrator with:" >&2
                echo "         install -d -o 1000 -g 1000 -m 0700 secrets data/web-host secrets/web secrets/web-tls data/web" >&2
                echo "         See README.md (Linux UID rules) for details." >&2
            fi
        else
            echo "WARNING: pre-existing $dir is owned by $owner (uid:gid), not by container uid 1000; leaving it unchanged." >&2
            echo "         Have the host administrator prepare it as 1000:1000 (chown 1000:1000) before container uid 1000 relies on it." >&2
        fi
    fi
}

# True only when a Web host directory is readable, real and empty. The
# optional multica_pat injection file in secrets/web is not a Web
# initialization artifact and does not prevent first initialization.
web_dir_pristine() {
    local dir="$1" entries entry
    [ -d "$dir" ] && [ ! -L "$dir" ] && [ -r "$dir" ] && [ -x "$dir" ] || return 1
    if ! entries="$(ls -A "$dir" 2>/dev/null)"; then
        return 1
    fi
    while IFS= read -r entry; do
        [ -n "$entry" ] || continue
        if [ "$dir" = "$PWD/secrets/web" ] && [ "$entry" = "multica_pat" ] \
            && [ -f "$dir/$entry" ] && [ ! -L "$dir/$entry" ]; then
            continue
        fi
        if [ "$dir" = "$PWD/data/web-host" ] && [ "$entry" = ".web-init.lock" ] \
            && [ -f "$dir/$entry" ] && [ ! -L "$dir/$entry" ]; then
            continue
        fi
        return 1
    done <<<"$entries"
    return 0
}

WEB_FIRST_INIT=0
WEB_DIRS_INSPECTABLE=0
WEB_UNINSPECTABLE_DIRS=""
if [ "$WEB_ENABLED" = 1 ]; then
    # Host layout: password original, secrets directory, TLS directory, state
    # directory. All directories are created here so bind mounts never rely on
    # Docker's root-owned create_host_path behavior.
    ensure_web_parent_dir "$PWD/secrets"
    ensure_web_host_dir "$PWD/data/web-host"
    ensure_web_host_dir "$PWD/secrets/web"
    ensure_web_host_dir "$PWD/secrets/web-tls"
    ensure_web_host_dir "$PWD/data/web"
    for web_dir in data/web-host secrets/web secrets/web-tls data/web; do
        if [ ! -r "$PWD/$web_dir" ] || [ ! -x "$PWD/$web_dir" ]; then
            if [ -z "$WEB_UNINSPECTABLE_DIRS" ]; then
                WEB_UNINSPECTABLE_DIRS="$web_dir"
            else
                WEB_UNINSPECTABLE_DIRS="$WEB_UNINSPECTABLE_DIRS $web_dir"
            fi
        fi
    done
    if [ -z "$WEB_UNINSPECTABLE_DIRS" ]; then
        WEB_DIRS_INSPECTABLE=1
        # Auto-initialize only on a genuinely first start: all four managed Web
        # directories must be empty (secrets/web may contain the optional
        # multica_pat file). A known deployment missing the snapshot, master
        # key, password or digest is never reissued automatically; restore from
        # backup or run web-init explicitly (--rotate-admin-password for a
        # lost/mismatched credential pair).
        if web_dir_pristine "$PWD/data/web-host" \
            && web_dir_pristine "$PWD/secrets/web" \
            && web_dir_pristine "$PWD/secrets/web-tls" \
            && web_dir_pristine "$PWD/data/web"; then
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
            echo "If the failure is a permission problem on Linux, container uid 1000 may not be able to write the Web directories." >&2
            echo "Prepare them as the host administrator with the command from README.md, then rerun ./start.sh:" >&2
            echo "  install -d -o 1000 -g 1000 -m 0700 secrets data/web-host secrets/web secrets/web-tls data/web" >&2
            exit 1
        fi
    elif [ "$WEB_DIRS_INSPECTABLE" = 1 ]; then
        echo "==> Checking web initialization files"
        if [ -L "$PWD/secrets/web/multica_pat" ] \
            || { [ -e "$PWD/secrets/web/multica_pat" ] && [ ! -f "$PWD/secrets/web/multica_pat" ]; }; then
            echo "WARNING: $PWD/secrets/web/multica_pat is not a regular file; treating it as existing deployment content and skipping automatic web-init. Leave it unchanged or replace it with a regular file." >&2
        fi
        if [ -L "$PWD/data/web-host/.web-init.lock" ] \
            || { [ -e "$PWD/data/web-host/.web-init.lock" ] && [ ! -f "$PWD/data/web-host/.web-init.lock" ]; }; then
            echo "WARNING: $PWD/data/web-host/.web-init.lock is not a regular file; treating it as existing content and skipping automatic web-init. Leave it unchanged or replace it with a regular file." >&2
        fi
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
            echo "start.sh never reissues the original admin password, overwrites the digest or re-keys an existing state snapshot." >&2
            echo "Restore missing files from backup. For a lost/mismatched admin password or digest, run explicit rotation:" >&2
            echo "  docker compose -f docker-compose.yml -f docker-compose.web.yml --profile web-init run --rm --no-deps web-init web-init --rotate-admin-password" >&2
            echo "For other missing files, run explicit web-init after restoring backups or when appropriate:" >&2
            echo "  docker compose -f docker-compose.yml -f docker-compose.web.yml --profile web-init run --rm --no-deps web-init" >&2
        fi
    else
        echo "WARNING: cannot inspect the following Web directories (current user cannot read or enter): $WEB_UNINSPECTABLE_DIRS. Skipping automatic web-init; see the UID rules in README.md." >&2
        echo "Run explicit first initialization (or recovery) after the Web directories are prepared:" >&2
        echo "  docker compose -f docker-compose.yml -f docker-compose.web.yml --profile web-init run --rm --no-deps web-init" >&2
        echo "For a lost or mismatched admin password/digest, run explicit rotation:" >&2
        echo "  docker compose -f docker-compose.yml -f docker-compose.web.yml --profile web-init run --rm --no-deps web-init web-init --rotate-admin-password" >&2
    fi
    echo "==> Starting runtime"
    compose up -d
    echo "Admin console: https://127.0.0.1:${WEB_PORT}/"
    echo "Admin password: data/web-host/admin-password.txt"
    echo "Read password without sudo: docker run --rm --log-driver none --user 1000:1000 --entrypoint /bin/cat -v \"$PWD/data/web-host:/host-web:ro\" multica-runtime:latest /host-web/admin-password.txt"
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
