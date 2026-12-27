#!/usr/bin/env bash
# Exercises scripts/prepare.sh vendor install, Go tarball replacement, network
# retries, verified temp downloads and cache validation with fake commands in
# throwaway repositories. No Docker daemon or network needed.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/multica-prepare-test.XXXXXX")"
WORK="$(cd -P "$WORK" && pwd)"
cleanup() { rm -rf "$WORK"; }
trap cleanup EXIT

# shellcheck disable=SC1091
. "$REPO_ROOT/scripts/versions.env"

SHA256() { sha256sum "$1" | awk '{print $1}'; }

write_multica_stamp() {
    local binary="$1" stamp="$2" version="$3"
    printf '%s\n%s\n' "$version" "$(SHA256 "$binary")" > "$stamp"
}

assert_multica_stamp() {
    local binary="$1" stamp="$2" version="$3" label="$4"
    local expected_sha actual_version actual_sha extra line_count
    expected_sha="$(SHA256 "$binary")"
    [ -f "$stamp" ] && [ ! -L "$stamp" ] || {
        echo "FAIL ${label}: version stamp missing or not a regular file" >&2
        return 1
    }
    actual_version="$(sed -n '1p' "$stamp" | tr -d '\r')"
    actual_sha="$(sed -n '2p' "$stamp" | tr -d '\r')"
    extra="$(sed -n '3,$p' "$stamp")"
    line_count="$(wc -l < "$stamp" | tr -d '[:space:]')"
    [ "$actual_version" = "$version" ] || {
        echo "FAIL ${label}: stamp version '${actual_version}' != '${version}'" >&2
        return 1
    }
    [ "$actual_sha" = "$expected_sha" ] || {
        echo "FAIL ${label}: stamp SHA-256 '${actual_sha}' != '${expected_sha}'" >&2
        return 1
    }
    [ -z "$extra" ] && [ "$line_count" = "2" ] || {
        echo "FAIL ${label}: stamp must contain exactly two newline-terminated lines" >&2
        return 1
    }
}

TEST_NPM_PACKAGES=(
  "@anthropic-ai/claude-code@${CLAUDE_CODE_VERSION}"
  "@openai/codex"
  "@deepseek-ai/dsh@${DSH_VERSION}"
  pnpm
)
TEST_NPM_ALLOW_SCRIPTS="--allow-scripts=@anthropic-ai/claude-code,pnpm,@deepseek-ai/dsh-subprocess-local,koffi,node-pty,protobufjs"
npm_stamp_hash() {
    {
        printf 'npm-cli-v1\n'
        printf '%s\n' "${TEST_NPM_PACKAGES[@]}"
        printf '%s\n' "$TEST_NPM_ALLOW_SCRIPTS"
    } | sha256sum | awk '{print $1}'
}

# Keep retry loops instantaneous in tests.
export PREPARE_RETRY_DELAY=0

FAKEBIN="$WORK/fakebin"
mkdir -p "$FAKEBIN"
REAL_MV="$(command -v mv)"
REAL_RM="$(command -v rm)"
REAL_CP="$(command -v cp)"
REAL_FIND="$(command -v find)"
REAL_UNAME="$(command -v uname)"
export REAL_MV REAL_RM REAL_CP REAL_FIND REAL_UNAME

cat > "$FAKEBIN/docker" <<'DOCKER'
#!/usr/bin/env bash
set -euo pipefail
if [ -n "${FAKE_DOCKER_LOG:-}" ]; then
    printf 'docker %s\n' "$*" >> "$FAKE_DOCKER_LOG"
fi
case "${1:-}" in
    compose|image|pull)
        exit 0
        ;;
    run)
        offline_host=""
        debs_host=""
        for arg in "$@"; do
            case "$arg" in
                *:/offline) offline_host="${arg%:/offline}" ;;
                *:/debs) debs_host="${arg%:/debs}" ;;
            esac
        done
        if [ -n "$offline_host" ]; then
            case "${FAKE_DOCKER_MODE:-success}" in
                success)
                    mkdir -p "$offline_host/vendor"
                    printf 'new-vendor\n' > "$offline_host/vendor/modules.txt"
                    printf 'new-file\n' > "$offline_host/vendor/new.txt"
                    exit 0
                    ;;
                fail)
                    mkdir -p "$offline_host/vendor"
                    printf 'partial-vendor\n' > "$offline_host/vendor/modules.txt"
                    exit 23
                    ;;
                *)
                    echo "unknown FAKE_DOCKER_MODE=${FAKE_DOCKER_MODE:-}" >&2
                    exit 64
                    ;;
            esac
        fi
        if [ -n "$debs_host" ]; then
            if [ -n "${FAKE_DOCKER_LOG:-}" ]; then
                entries="$(find "$debs_host" -mindepth 1 -maxdepth 1 -print 2>/dev/null | LC_ALL=C sort | tr '\n' ' ')"
                printf 'apt-stage-before [%s]\n' "$entries" >> "$FAKE_DOCKER_LOG"
            fi
            if [ -n "${FAKE_APT_STATE_DIR:-}" ]; then
                count=0
                if [ -f "$FAKE_APT_STATE_DIR/count" ]; then
                    count="$(cat "$FAKE_APT_STATE_DIR/count")"
                fi
                if [ "${FAKE_APT_FAIL_ALWAYS:-0}" = 1 ] || [ "$count" -lt "${FAKE_APT_FAIL_TIMES:-0}" ]; then
                    printf '%s\n' "$((count + 1))" > "$FAKE_APT_STATE_DIR/count"
                    if [ -n "${FAKE_APT_FAIL_PARTIAL:-}" ]; then
                        mkdir -p "$debs_host"
                        printf 'partial-deb\n' > "$debs_host/partial-001.deb"
                    fi
                    if [ "${FAKE_APT_FAIL_PARTIAL_DIR:-0}" = 1 ]; then
                        mkdir -p "$debs_host/partial"
                        printf 'partial-download\n' > "$debs_host/partial/partial.deb"
                        printf 'lock\n' > "$debs_host/partial/lock"
                    fi
                    echo "fake docker: simulated apt download/index failure" >&2
                    exit 100
                fi
            fi
            mkdir -p "$debs_host"
            count="${FAKE_APT_COUNT:-100}"
            i=1
            while [ "$i" -le "$count" ]; do
                if [ "${FAKE_APT_EMPTY_DEB:-0}" = 1 ] && [ "$i" = 1 ]; then
                    : > "$debs_host/new-$(printf '%03d' "$i").deb"
                else
                    printf 'new-deb-%s\n' "$i" > "$debs_host/new-$(printf '%03d' "$i").deb"
                fi
                i=$((i + 1))
            done
            if [ "${FAKE_APT_LEAVE_PARTIAL:-0}" = 1 ]; then
                mkdir -p "$debs_host/partial"
                printf 'root-owned-leftover\n' > "$debs_host/partial/leftover.deb"
            fi
            if [ "${FAKE_APT_LEAVE_LOCK:-0}" = 1 ]; then
                printf 'lock\n' > "$debs_host/lock"
                chmod 0640 "$debs_host/lock"
            fi
            exit 0
        fi
        exit 0
        ;;
esac
exit 0
DOCKER

cat > "$FAKEBIN/mv" <<'MV'
#!/usr/bin/env bash
set -euo pipefail
src=""
dest=""
positionals=0
for arg in "$@"; do
    case "$arg" in
        --|-*) ;;
        *)
            if [ "$positionals" -eq 0 ]; then
                src="$arg"
                positionals=1
            else
                dest="$arg"
                positionals=2
            fi
            ;;
    esac
done
last="$dest"
if [ "${FAKE_MV_FAIL_STAMP:-0}" = 1 ] && [ "${last##*/}" = ".vendor.sha256" ]; then
    echo "fake mv: refusing stamp replacement" >&2
    exit 1
fi
# A restore move is from the backup directory back to offline/vendor.
case "$src" in
    */.vendor-previous.*|*/.vendor-backup.*)
        if [ "${last##*/}" = "vendor" ]; then
            if [ "${FAKE_MV_FAIL_RESTORE:-0}" = 1 ]; then
                echo "fake mv: refusing vendor backup restore" >&2
                exit 1
            fi
            if [ "${FAKE_MV_NOOP_RESTORE:-0}" = 1 ]; then
                echo "fake mv: pretending vendor backup restore succeeded" >&2
                exit 0
            fi
        fi
        ;;
esac
case "$src" in
    */.swap-previous-*)
        if [ "${FAKE_MV_FAIL_SWAP_RESTORE:-0}" = 1 ]; then
            echo "fake mv: refusing swap backup restore" >&2
            exit 1
        fi
        if [ "${FAKE_MV_NOOP_SWAP_RESTORE:-0}" = 1 ]; then
            echo "fake mv: pretending swap backup restore succeeded" >&2
            exit 0
        fi
        ;;
    */.prepare-stage.*/npm-global|*/.prepare-stage.*/debs)
        swap_target=""
        case "$dest" in
            */offline/npm-global) swap_target="npm-global" ;;
            */offline/debs) swap_target="debs" ;;
        esac
        if [ -n "$swap_target" ]; then
            if [ "${FAKE_MV_FAIL_SWAP_INSTALL:-0}" = 1 ]; then
                target="${FAKE_MV_FAIL_SWAP_TARGET:-any}"
                if [ "$target" = "any" ] || [ "$target" = "$swap_target" ]; then
                    if [ "${FAKE_MV_LEFTOVER_SWAP_INSTALL:-0}" = 1 ]; then
                        mkdir -p "$dest"
                        printf 'partial-swap\n' > "$dest/partial-swap"
                    fi
                    echo "fake mv: refusing swap install into $dest" >&2
                    exit 1
                fi
            fi
            if [ "${FAKE_MV_NOOP_SWAP_INSTALL:-0}" = 1 ]; then
                echo "fake mv: pretending swap install succeeded" >&2
                exit 0
            fi
        fi
        ;;
esac
case "$src" in
    */offline/npm-global|*/offline/debs)
        case "$dest" in
            */.swap-previous-*)
                if [ "${FAKE_MV_FAIL_SWAP_BACKUP:-0}" = 1 ]; then
                    echo "fake mv: refusing swap backup move" >&2
                    exit 1
                fi
                if [ "${FAKE_MV_NOOP_SWAP_BACKUP:-0}" = 1 ]; then
                    echo "fake mv: pretending swap backup move succeeded" >&2
                    exit 0
                fi
                ;;
        esac
        ;;
esac
case "$src" in
    */offline/gh/gh_*.deb)
        case "$dest" in
            */.gh-previous-deb.*)
                if [ "${FAKE_MV_FAIL_GH_BACKUP:-0}" = 1 ]; then
                    echo "fake mv: refusing gh deb backup" >&2
                    exit 1
                fi
                if [ "${FAKE_MV_NOOP_GH_BACKUP:-0}" = 1 ]; then
                    echo "fake mv: pretending gh deb backup succeeded" >&2
                    exit 0
                fi
                ;;
        esac
        ;;
    */.prepare-stage.*/gh-download.*)
        case "$dest" in
            */offline/gh/gh_*.deb)
                if [ "${FAKE_MV_FAIL_GH_INSTALL:-0}" = 1 ]; then
                    if [ "${FAKE_MV_LEFTOVER_GH_INSTALL:-0}" = 1 ]; then
                        printf 'partial-new-gh\n' > "$dest"
                    fi
                    echo "fake mv: refusing gh .deb install" >&2
                    exit 1
                fi
                if [ "${FAKE_MV_NOOP_GH_INSTALL:-0}" = 1 ]; then
                    echo "fake mv: pretending gh .deb install succeeded" >&2
                    exit 0
                fi
                ;;
        esac
        ;;
    */.prepare-stage.*/gh-digest.*)
        case "$dest" in
            */offline/gh/.gh-*.sha256)
                if [ "${FAKE_MV_FAIL_GH_DIGEST:-0}" = 1 ]; then
                    echo "fake mv: refusing gh digest install" >&2
                    exit 1
                fi
                if [ "${FAKE_MV_NOOP_GH_DIGEST:-0}" = 1 ]; then
                    echo "fake mv: pretending gh digest install succeeded" >&2
                    exit 0
                fi
                ;;
        esac
        ;;
    */.gh-previous-deb.*)
        if [ "${FAKE_MV_FAIL_GH_RESTORE:-0}" = 1 ]; then
            echo "fake mv: refusing gh deb backup restore" >&2
            exit 1
        fi
        if [ "${FAKE_MV_NOOP_GH_RESTORE:-0}" = 1 ]; then
            echo "fake mv: pretending gh deb backup restore succeeded" >&2
            exit 0
        fi
        ;;
    */.gh-previous-digest.*)
        if [ "${FAKE_MV_FAIL_GH_DIGEST_RESTORE:-0}" = 1 ]; then
            echo "fake mv: refusing gh digest backup restore" >&2
            exit 1
        fi
        if [ "${FAKE_MV_NOOP_GH_DIGEST_RESTORE:-0}" = 1 ]; then
            echo "fake mv: pretending gh digest backup restore succeeded" >&2
            exit 0
        fi
        ;;
esac
exec "$REAL_MV" "$@"
MV

cat > "$FAKEBIN/rm" <<'RM'
#!/usr/bin/env bash
set -euo pipefail
last=""
for arg in "$@"; do
    last="$arg"
done
if [ "${last##*/}" = "vendor" ] && [[ "$last" == *"/offline/vendor" ]]; then
    if [ "${FAKE_RM_FAIL_VENDOR:-0}" = 1 ]; then
        echo "fake rm: refusing to remove $last" >&2
        exit 1
    fi
    if [ "${FAKE_RM_NOOP_VENDOR:-0}" = 1 ]; then
        exit 0
    fi
fi
case "$last" in
    */offline/npm-global|*/offline/debs)
        if [ "${FAKE_RM_FAIL_SWAP:-0}" = 1 ]; then
            echo "fake rm: refusing to remove swap target $last" >&2
            exit 1
        fi
        if [ "${FAKE_RM_NOOP_SWAP:-0}" = 1 ]; then
            exit 0
        fi
        ;;
    */.prepare-stage.*/debs)
        if [ "${FAKE_RM_FAIL_APT_STAGE:-0}" = 1 ]; then
            echo "fake rm: refusing to remove apt stage $last" >&2
            exit 1
        fi
        if [ "${FAKE_RM_NOOP_APT_STAGE:-0}" = 1 ]; then
            exit 0
        fi
        ;;
    */offline/gh/gh_*.deb)
        if [ "${FAKE_RM_FAIL_GH_DEB:-0}" = 1 ]; then
            echo "fake rm: refusing to remove gh deb $last" >&2
            exit 1
        fi
        if [ "${FAKE_RM_NOOP_GH_DEB:-0}" = 1 ]; then
            exit 0
        fi
        ;;
esac
exec "$REAL_RM" "$@"
RM

cat > "$FAKEBIN/cp" <<'CP'
#!/usr/bin/env bash
set -euo pipefail
src=""
dest=""
positionals=0
for arg in "$@"; do
    case "$arg" in
        --|-*) ;;
        *)
            if [ "$positionals" -eq 0 ]; then
                src="$arg"
                positionals=1
            else
                dest="$arg"
                positionals=2
            fi
            ;;
    esac
done
case "$dest" in
    */.gh-previous-digest.*)
        if [ "${FAKE_CP_FAIL_GH_DIGEST:-0}" = 1 ]; then
            echo "fake cp: refusing gh digest backup" >&2
            exit 1
        fi
        if [ "${FAKE_CP_NOOP_GH_DIGEST:-0}" = 1 ]; then
            exit 0
        fi
        ;;
esac
exec "$REAL_CP" "$@"
CP

cat > "$FAKEBIN/git" <<'GIT'
#!/usr/bin/env bash
set -euo pipefail
if [ "${1:-}" = clone ]; then
    if [ -n "${FAKE_GIT_STATE_DIR:-}" ]; then
        count=0
        if [ -f "$FAKE_GIT_STATE_DIR/count" ]; then
            count="$(cat "$FAKE_GIT_STATE_DIR/count")"
        fi
        if [ "${FAKE_GIT_FAIL_ALWAYS:-0}" = 1 ] || [ "$count" -lt "${FAKE_GIT_FAIL_TIMES:-0}" ]; then
            printf '%s\n' "$((count + 1))" > "$FAKE_GIT_STATE_DIR/count"
            echo "fake git: simulated clone failure" >&2
            exit 128
        fi
    fi
    dest=""
    for arg in "$@"; do
        dest="$arg"
    done
    rm -rf "$dest"
    mkdir -p "$dest"
    printf '{"name":"fake-dsh-runtime"}\n' > "$dest/package.json"
    exit 0
fi
echo "fake git: unexpected arguments: $*" >&2
exit 64
GIT

cat > "$FAKEBIN/npm" <<'NPM'
#!/usr/bin/env bash
set -euo pipefail
if [ -n "${FAKE_NPM_LOG:-}" ]; then
    printf 'npm %s\n' "$*" >> "$FAKE_NPM_LOG"
fi
prefix=""
while [ $# -gt 0 ]; do
    case "$1" in
        --prefix)
            prefix="$2"
            shift 2
            ;;
        --prefix=*)
            prefix="${1#--prefix=}"
            shift
            ;;
        *)
            shift
            ;;
    esac
done
if [ -n "${FAKE_NPM_STATE_DIR:-}" ]; then
    count=0
    if [ -f "$FAKE_NPM_STATE_DIR/count" ]; then
        count="$(cat "$FAKE_NPM_STATE_DIR/count")"
    fi
    if [ "${FAKE_NPM_FAIL_ALWAYS:-0}" = 1 ] || [ "$count" -lt "${FAKE_NPM_FAIL_TIMES:-0}" ]; then
        printf '%s\n' "$((count + 1))" > "$FAKE_NPM_STATE_DIR/count"
        if [ -n "$prefix" ]; then
            mkdir -p "$prefix/bin"
            printf 'partial\n' > "$prefix/bin/partial-cli"
        fi
        echo "fake npm: simulated install failure" >&2
        exit 1
    fi
fi
if [ -z "$prefix" ]; then
    echo "fake npm: missing --prefix" >&2
    exit 64
fi
mkdir -p "$prefix/bin"
write_fake_npm_bin() {
    local target="$1" bin="$2"
    if [ "$bin" = "pnpm" ]; then
        cat > "$target" <<'PNPM'
#!/usr/bin/env bash
set -euo pipefail
case "${1:-}" in
    pack)
        dest=""
        prev=""
        for arg in "$@"; do
            if [ "$prev" = "--pack-destination" ]; then
                dest="$arg"
            fi
            prev="$arg"
        done
        mkdir -p "$dest"
        printf 'new-bundle-tgz\n' > "$dest/multica-ai-dsh-runtime-1.0.0.tgz"
        ;;
esac
PNPM
    else
        printf '#!/bin/sh\nexit 0\n' > "$target"
    fi
    chmod +x "$target"
}
if [ "${FAKE_NPM_SYMLINK_BINS:-0}" = 1 ]; then
    mkdir -p "$prefix/lib/node_modules/fake/bin"
    for bin in claude codex dsh pnpm; do
        if [ "${FAKE_NPM_MISSING_BIN:-}" = "$bin" ]; then
            continue
        fi
        write_fake_npm_bin "$prefix/lib/node_modules/fake/bin/$bin" "$bin"
        ln -s "../lib/node_modules/fake/bin/$bin" "$prefix/bin/$bin"
    done
else
    for bin in claude codex dsh pnpm; do
        if [ "${FAKE_NPM_MISSING_BIN:-}" = "$bin" ]; then
            continue
        fi
        write_fake_npm_bin "$prefix/bin/$bin" "$bin"
    done
fi
mkdir -p "$prefix/lib/node_modules"
printf 'fake npm prefix\n' > "$prefix/lib/node_modules/.fake-npm-install"
exit 0
NPM

cat > "$FAKEBIN/curl" <<'CURL'
#!/usr/bin/env bash
set -euo pipefail
if [ -n "${FAKE_CURL_LOG:-}" ]; then
    printf 'curl %s\n' "$*" >> "$FAKE_CURL_LOG"
fi
out=""
url=""
head=0
while [ $# -gt 0 ]; do
    case "$1" in
        -o)
            out="$2"
            shift 2
            ;;
        --connect-timeout|--max-time|--speed-limit|--speed-time|--retry|--retry-delay|--retry-max-time)
            shift 2
            ;;
        -I|--head)
            head=1
            shift
            ;;
        -*)
            case "$1" in
                *I*) head=1 ;;
            esac
            shift
            ;;
        *)
            url="$1"
            shift
            ;;
    esac
done
if [ "${FAKE_CURL_FAIL_ALL:-0}" = 1 ]; then
    printf 'fake curl: network disabled for test (%s)\n' "$url" >&2
    exit 56
fi
if [ -n "${FAKE_CURL_STATE_DIR:-}" ] && [ -n "${FAKE_CURL_FAIL_MATCH:-}" ] \
        && [[ "$url" == *"$FAKE_CURL_FAIL_MATCH"* ]]; then
    count=0
    if [ -f "$FAKE_CURL_STATE_DIR/count" ]; then
        count="$(cat "$FAKE_CURL_STATE_DIR/count")"
    fi
    if [ "${FAKE_CURL_FAIL_ALWAYS:-0}" = 1 ] || [ "$count" -lt "${FAKE_CURL_FAIL_TIMES:-0}" ]; then
        printf '%s\n' "$((count + 1))" > "$FAKE_CURL_STATE_DIR/count"
        printf 'fake curl: simulated network error 56 for %s\n' "$url" >&2
        exit 56
    fi
fi
if [ "$head" = 1 ]; then
    echo "fake curl: unexpected HEAD URL: $url" >&2
    exit 64
fi
case "$url" in
    *SHASUMS256.txt)
        version="${url%/SHASUMS256.txt}"
        version="${version##*/}"
        name="node-${version}-linux-x64.tar.xz"
        sha="${FAKE_NODE_SHA:-}"
        if [ -z "$sha" ] && [ -f "offline/node/$name" ]; then
            sha="$(sha256sum "offline/node/$name" | awk '{print $1}')"
        fi
        if [ -z "$sha" ]; then
            echo "fake curl: no checksum available for $name" >&2
            exit 64
        fi
        printf '%s  %s\n' "$sha" "$name" > "$out"
        ;;
    *node-*-linux-*.tar.xz)
        printf '%s\n' "${FAKE_NODE_DOWNLOAD_BODY:-new-node-tarball}" > "$out"
        ;;
    *gh_*_checksums.txt)
        base="${url##*/}"
        version="${base#gh_}"
        version="${version%_checksums.txt}"
        name="gh_${version}_linux_${GH_ARCH:-amd64}.deb"
        sha="${FAKE_GH_SHA:-}"
        if [ -z "$sha" ] && [ -f "offline/gh/$name" ]; then
            sha="$(sha256sum "offline/gh/$name" | awk '{print $1}')"
        fi
        if [ -z "$sha" ]; then
            echo "fake curl: no checksum available for $name" >&2
            exit 64
        fi
        printf '%s  %s\n' "$sha" "$name" > "$out"
        ;;
    *gh_*_linux_*.deb)
        printf '%s\n' "${FAKE_GH_DOWNLOAD_BODY:-new-gh-deb}" > "$out"
        ;;
    *multica-cli-*-linux-amd64.tar.gz)
        if [ -n "${FAKE_MULTICA_TARBALL:-}" ]; then
            cp "$FAKE_MULTICA_TARBALL" "$out"
        else
            printf 'fake-multica-archive\n' > "$out"
        fi
        ;;
    *go*.linux-*.tar.gz)
        printf '%s\n' "${FAKE_GO_DOWNLOAD_BODY:-bad-go-tarball}" > "$out"
        ;;
    *)
        echo "unexpected curl URL: $url" >&2
        exit 64
        ;;
esac
CURL
chmod +x "$FAKEBIN/docker" "$FAKEBIN/mv" "$FAKEBIN/rm" "$FAKEBIN/cp" "$FAKEBIN/git" "$FAKEBIN/npm" "$FAKEBIN/curl"

cat > "$FAKEBIN/find" <<'FIND'
#!/usr/bin/env bash
set -euo pipefail
previous=""
for arg in "$@"; do
    if [ "$previous" = "!" ] && [ "$arg" = "-user" ]; then
        if [ "${FAKE_APT_FIND_FAIL:-0}" = 1 ]; then
            echo "fake find: ownership traversal failed" >&2
            exit 2
        fi
        if [ "${FAKE_APT_NON_OWNER:-0}" = 1 ]; then
            printf '%s\n' "${FAKE_APT_NON_OWNER_PATH:-${1:-}/non-owner-entry}"
            exit 0
        fi
    fi
    previous="$arg"
done
exec "$REAL_FIND" "$@"
FIND
chmod +x "$FAKEBIN/find"

cat > "$FAKEBIN/uname" <<'UNAME'
#!/usr/bin/env bash
set -euo pipefail
case "${1:-}" in
    -s)
        if [ -n "${FAKE_UNAME_S:-}" ]; then
            printf '%s\n' "$FAKE_UNAME_S"
            exit 0
        fi
        ;;
    -m)
        if [ -n "${FAKE_UNAME_M:-}" ]; then
            printf '%s\n' "$FAKE_UNAME_M"
            exit 0
        fi
        ;;
esac
exec "$REAL_UNAME" "$@"
UNAME
chmod +x "$FAKEBIN/uname"

make_repo() {
    local root="$1"
    mkdir -p "$root/scripts" "$root/cmd/demo" "$root/internal/demo" \
        "$root/offline/node" "$root/offline/go" "$root/offline/bin" \
        "$root/offline/npm-global/bin" "$root/offline/npm-global/lib/node_modules" \
        "$root/offline/gh" "$root/offline/dsh-bundle" "$root/offline/debs" \
        "$root/offline/vendor" "$root/data/multica"
    cp "$REPO_ROOT/scripts/prepare.sh" "$root/scripts/prepare.sh"
    cp "$REPO_ROOT/scripts/versions.env" "$root/scripts/versions.env"
    cp "$REPO_ROOT/scripts/packages.txt" "$root/scripts/packages.txt"
    chmod +x "$root/scripts/prepare.sh"
    printf 'module example.test/demo\n\ngo 1.22\n' > "$root/go.mod"
    : > "$root/go.sum"
    printf 'package demo\n\nimport "fmt"\n\nfunc main() { fmt.Println("demo") }\n' > "$root/cmd/demo/main.go"
    printf 'package demo\n\nimport (\n\t// import comments must be ignored\n\t"fmt"\n)\n\nfunc helper() string { return fmt.Sprint("demo") }\n' > "$root/internal/demo/demo.go"

    # Dummy cached assets satisfy every stage without network, with the locked
    # digests in this throwaway repository rewritten to match the fixtures.
    printf 'node\n' > "$root/offline/node/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz"
    printf 'fake-go-tarball\n' > "$root/offline/go/go${GO_VERSION}.linux-${GO_ARCH}.tar.gz"
    printf 'gh-deb\n' > "$root/offline/gh/gh_${GH_VERSION}_linux_${GH_ARCH}.deb"
    local node_sha go_sha gh_sha
    node_sha="$(SHA256 "$root/offline/node/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz")"
    go_sha="$(SHA256 "$root/offline/go/go${GO_VERSION}.linux-${GO_ARCH}.tar.gz")"
    gh_sha="$(SHA256 "$root/offline/gh/gh_${GH_VERSION}_linux_${GH_ARCH}.deb")"
    sed -e "s/^NODE_SHA256=.*/NODE_SHA256=\"${node_sha}\"/" \
        -e "s/^GO_SHA256=.*/GO_SHA256=\"${go_sha}\"/" \
        -e "s/^GH_SHA256=.*/GH_SHA256=\"${gh_sha}\"/" \
        "$REPO_ROOT/scripts/versions.env" > "$root/scripts/versions.env"
    printf '%s  %s\n' "$gh_sha" "gh_${GH_VERSION}_linux_${GH_ARCH}.deb" \
        > "$root/offline/gh/.gh-${GH_VERSION}-linux-${GH_ARCH}.sha256"

    local bin
    for bin in claude codex dsh pnpm; do
        printf '#!/bin/sh\nexit 0\n' > "$root/offline/npm-global/bin/$bin"
        chmod +x "$root/offline/npm-global/bin/$bin"
    done
    printf '%s\n' "$(npm_stamp_hash)" > "$root/offline/npm-global/.multica-npm.sha256"

    printf '#!/bin/sh\necho "multica %s"\n' "$MULTICA_VERSION" > "$root/offline/bin/multica"
    chmod +x "$root/offline/bin/multica"
    printf 'dsh-bundle\n' > "$root/offline/dsh-bundle/dsh-runtime.tgz"
    local i
    i=1
    while [ "$i" -le 100 ]; do
        printf 'deb-%s\n' "$i" > "$root/offline/debs/pkg-$(printf '%03d' "$i").deb"
        i=$((i + 1))
    done
    printf '%s\n' "$(SHA256 "$root/scripts/packages.txt")" > "$root/offline/debs/.packages.sha256"

    # Seed a vendor tree whose stamp matches the source hash so cache-hit
    # tests never invoke Docker. Vendor tests overwrite it with seed_old_vendor.
    printf 'cached-vendor\n' > "$root/offline/vendor/modules.txt"
    printf 'cached-vendor-extra\n' > "$root/offline/vendor/extra.txt"
    printf '%s\n' "$(vendor_source_hash "$root")" > "$root/offline/.vendor.sha256"
}

vendor_source_hash() {
    local root="$1"
    (
        cd "$root"
        printf 'go-version=%s\n' "$GO_VERSION"
        sha256sum go.mod go.sum
        find cmd internal -type f -name '*.go' -print0 \
            | LC_ALL=C sort -z \
            | xargs -0 awk '
                FNR == 1 {
                    in_comment = 0
                    in_raw = 0
                    in_import_block = 0
                    expect_import = 0
                    expect_spec = 0
                    after_spec = 0
                }
                function go_str(path) {
                    if (path == "") return
                    if (in_import_block) {
                        if (expect_spec) {
                            print path
                            expect_spec = 0
                            after_spec = 1
                        }
                    } else if (expect_import) {
                        print path
                        expect_import = 0
                        after_spec = 1
                    }
                }
                function go_word(word) {
                    if (in_import_block) return
                    if (!after_spec && word == "import") {
                        expect_import = 1
                    }
                }
                function go_lparen() {
                    if (!in_import_block && expect_import) {
                        in_import_block = 1
                        expect_import = 0
                        expect_spec = 1
                        after_spec = 0
                    }
                }
                function go_rparen() {
                    if (in_import_block) {
                        in_import_block = 0
                        expect_spec = 0
                        after_spec = 1
                    }
                }
                function go_semi() {
                    if (in_import_block) {
                        expect_spec = 1
                        after_spec = 0
                    } else {
                        expect_import = 0
                        after_spec = 0
                    }
                }
                {
                    line = $0
                    sub(/\r$/, "", line)
                    n = length(line)
                    if (in_import_block) {
                        expect_spec = 1
                        after_spec = 0
                    } else {
                        after_spec = 0
                    }
                    i = 1
                    while (i <= n) {
                        c = substr(line, i, 1)
                        if (in_comment) {
                            if (c == "*" && substr(line, i + 1, 1) == "/") {
                                in_comment = 0
                                i += 2
                            } else {
                                i++
                            }
                            continue
                        }
                        if (in_raw) {
                            if (c == "`") {
                                in_raw = 0
                            }
                            i++
                            continue
                        }
                        if (c == "/" && substr(line, i + 1, 1) == "/") {
                            break
                        }
                        if (c == "/" && substr(line, i + 1, 1) == "*") {
                            in_comment = 1
                            i += 2
                            continue
                        }
                        if (c == "\"") {
                            j = i + 1
                            val = ""
                            closed = 0
                            while (j <= n) {
                                cj = substr(line, j, 1)
                                if (cj == "\\") {
                                    val = val substr(line, j, 2)
                                    j += 2
                                    continue
                                }
                                if (cj == "\"") {
                                    closed = 1
                                    break
                                }
                                val = val cj
                                j++
                            }
                            if (closed) {
                                go_str(val)
                                i = j + 1
                            } else {
                                i = n + 1
                            }
                            continue
                        }
                        if (c == "`") {
                            j = i + 1
                            val = ""
                            closed = 0
                            while (j <= n) {
                                cj = substr(line, j, 1)
                                if (cj == "`") {
                                    closed = 1
                                    break
                                }
                                val = val cj
                                j++
                            }
                            if (closed) {
                                go_str(val)
                                i = j + 1
                            } else {
                                in_raw = 1
                                i = n + 1
                            }
                            continue
                        }
                        if (c == ";") {
                            go_semi()
                            i++
                            continue
                        }
                        if (c == "(") {
                            go_lparen()
                            i++
                            continue
                        }
                        if (c == ")") {
                            go_rparen()
                            i++
                            continue
                        }
                        if (c == ".") {
                            i++
                            continue
                        }
                        if (c ~ /[A-Za-z_]/) {
                            j = i + 1
                            while (j <= n && substr(line, j, 1) ~ /[A-Za-z0-9_]/) {
                                j++
                            }
                            go_word(substr(line, i, j - i))
                            i = j
                            continue
                        }
                        i++
                    }
                }
            ' \
            | LC_ALL=C sort -u \
            | sha256sum \
            | awk '{print "imports=" $1}'
    ) | sha256sum | awk '{print $1}'
}

set_versions_digest() {
    local root="$1" name="$2" value="$3" tmp
    tmp="$root/scripts/versions.env.new"
    sed "s/^${name}=.*/${name}=\"${value}\"/" "$root/scripts/versions.env" > "$tmp"
    mv -f "$tmp" "$root/scripts/versions.env"
}

seed_old_vendor() {
    local root="$1"
    mkdir -p "$root/offline/vendor"
    printf 'old-vendor\n' > "$root/offline/vendor/modules.txt"
    printf 'old-extra\n' > "$root/offline/vendor/old.txt"
    printf 'old-stamp\n' > "$root/offline/.vendor.sha256"
}

assert_log_has_no_shell_errors() {
    local logfile="$1"
    if grep -Eq 'command not found|syntax error|unbound variable|Bad substitution|integer expression expected|line [0-9]+: .*: not found' "$logfile"; then
        echo "FAIL shell-error: prepare success log contains shell errors:" >&2
        grep -En 'command not found|syntax error|unbound variable|Bad substitution|integer expression expected|line [0-9]+: .*: not found' "$logfile" >&2
        return 1
    fi
    return 0
}

run_prepare() {
    local root="$1" logfile="$2"
    shift 2
    local status=0
    if ! (cd "$root" && env PATH="$FAKEBIN:$PATH" "$@" \
        bash scripts/prepare.sh >"$logfile" 2>&1); then
        status=1
    fi
    if [ "$status" -eq 0 ] && ! assert_log_has_no_shell_errors "$logfile"; then
        return 1
    fi
    return "$status"
}

run_prepare_force() {
    local root="$1" logfile="$2"
    shift 2
    local status=0
    if ! (cd "$root" && env PATH="$FAKEBIN:$PATH" "$@" \
        bash scripts/prepare.sh --force >"$logfile" 2>&1); then
        status=1
    fi
    if [ "$status" -eq 0 ] && ! assert_log_has_no_shell_errors "$logfile"; then
        return 1
    fi
    return "$status"
}

assert_no_asset_leftovers() {
    local root="$1"
    local leftovers
    leftovers="$(find "$root/offline" -maxdepth 2 \( \
        -name '.prepare-stage.*' -o -name '.node-download.*' -o \
        -name '.gh-download.*' -o -name 'go-download.*' -o \
        -name 'gh-digest.*' -o -name 'checksum.*' -o -name '.swap-previous.*' -o \
        -name '.gh-previous-deb.*' -o -name '.gh-previous-digest.*' \) -print)"
    if [ -n "$leftovers" ]; then
        echo "unexpected staging/download leftovers:" >&2
        echo "$leftovers" >&2
        return 1
    fi
    if [ -d "$root/.tmp" ] && find "$root/.tmp" -mindepth 1 -print | grep -q .; then
        echo "unexpected temp files in TMPDIR:" >&2
        find "$root/.tmp" -mindepth 1 -print >&2
        return 1
    fi
}

assert_no_vendor_leftovers() {
    local root="$1"
    local leftovers
    leftovers="$(find "$root/offline" -maxdepth 1 \( \
        -name '.vendor-tmp.*' -o -name '.vendor-backup.*' -o \
        -name '.vendor-previous.*' -o -name '.vendor.sha256.tmp.*' \) -print)"
    if [ -n "$leftovers" ]; then
        echo "unexpected vendor leftovers:" >&2
        echo "$leftovers" >&2
        return 1
    fi
}

# 1. Success: old cached tree is replaced, stamp is updated, second run reuses it.
repo="$WORK/success"
make_repo "$repo"
seed_old_vendor "$repo"
log="$WORK/success.log"
run_prepare "$repo" "$log" FAKE_DOCKER_MODE=success FAKE_DOCKER_LOG="$WORK/success.docker.log" || {
    cat "$log" >&2
    echo "FAIL success: prepare failed" >&2
    exit 1
}
[ "$(cat "$repo/offline/vendor/modules.txt")" = "new-vendor" ] || { cat "$log" >&2; echo "FAIL success: new vendor not installed" >&2; exit 1; }
[ -f "$repo/offline/vendor/new.txt" ] || { echo "FAIL success: new vendor file missing" >&2; exit 1; }
[ ! -e "$repo/offline/vendor/old.txt" ] || { echo "FAIL success: old vendor file survived" >&2; exit 1; }
[ "$(cat "$repo/offline/.vendor.sha256")" != "old-stamp" ] || { echo "FAIL success: stamp not updated" >&2; exit 1; }
assert_no_vendor_leftovers "$repo" || exit 1
cp "$repo/offline/.vendor.sha256" "$WORK/stamp-after-success"
run_prepare "$repo" "$WORK/success-second.log" FAKE_DOCKER_MODE=success FAKE_DOCKER_LOG="$WORK/success-second.docker.log" || {
    cat "$WORK/success-second.log" >&2
    echo "FAIL success: second prepare failed" >&2
    exit 1
}
if grep -q ':/offline' "$WORK/success-second.docker.log" 2>/dev/null; then
    cat "$WORK/success-second.docker.log" >&2
    echo "FAIL success: cached vendor tree was regenerated on second run" >&2
    exit 1
fi
echo "PASS success: vendor replaced and stamp verified"

# 1b. Import-aware vendor key: body edits and an import-free _test.go file (or
#     a comment containing a quoted path) keep the cache hit without Docker.
repo="$WORK/vendor-import-hit"
make_repo "$repo"
printf 'package demo\n\nimport "fmt"\n\nfunc main() { fmt.Println("edited body") }\n' > "$repo/cmd/demo/main.go"
printf 'package demo\n\n// "example.test/comment/not-an-import" must be ignored\nfunc helperForTest() int { return 7 }\n' > "$repo/internal/demo/demo_test.go"
log="$WORK/vendor-import-hit.log"
run_prepare "$repo" "$log" FAKE_DOCKER_MODE=success FAKE_DOCKER_LOG="$WORK/vendor-import-hit.docker.log" || {
    cat "$log" >&2
    echo "FAIL vendor-import-hit: prepare failed" >&2
    exit 1
}
if grep -q ':/offline' "$WORK/vendor-import-hit.docker.log" 2>/dev/null; then
    cat "$WORK/vendor-import-hit.docker.log" >&2
    echo "FAIL vendor-import-hit: body/test edits without new imports rebuilt vendor" >&2
    exit 1
fi
[ "$(cat "$repo/offline/vendor/modules.txt")" = "cached-vendor" ] || { echo "FAIL vendor-import-hit: cached vendor was not reused" >&2; exit 1; }
[ "$(cat "$repo/offline/.vendor.sha256")" = "$(vendor_source_hash "$repo")" ] || { echo "FAIL vendor-import-hit: stamp does not match import-aware source hash" >&2; exit 1; }
assert_no_vendor_leftovers "$repo" || exit 1
echo "PASS vendor-import-hit: body and import-free test edits reuse cached vendor"

# 1c. Adding a new external import changes the static import set, misses the
#     cache and regenerates the vendor tree.
repo="$WORK/vendor-import-miss"
make_repo "$repo"
printf 'package demo\n\nimport (\n\t// import comments must be ignored\n\t"fmt"\n\t_ "example.test/thirdparty/pkg"\n)\n\nfunc helper() string { return fmt.Sprint("demo") }\n' > "$repo/internal/demo/demo.go"
log="$WORK/vendor-import-miss.log"
run_prepare "$repo" "$log" FAKE_DOCKER_MODE=success FAKE_DOCKER_LOG="$WORK/vendor-import-miss.docker.log" || {
    cat "$log" >&2
    echo "FAIL vendor-import-miss: prepare failed" >&2
    exit 1
}
if ! grep -q ':/offline' "$WORK/vendor-import-miss.docker.log" 2>/dev/null; then
    cat "$log" >&2
    echo "FAIL vendor-import-miss: new external import did not rebuild vendor" >&2
    exit 1
fi
[ "$(cat "$repo/offline/vendor/modules.txt")" = "new-vendor" ] || { echo "FAIL vendor-import-miss: regenerated vendor not installed" >&2; exit 1; }
[ ! -e "$repo/offline/vendor/extra.txt" ] || { echo "FAIL vendor-import-miss: old vendor file survived rebuild" >&2; exit 1; }
assert_no_vendor_leftovers "$repo" || exit 1
echo "PASS vendor-import-miss: new external import rebuilds vendor cache"

# 1d. Backtick raw-string imports (single-line and block with an alias) are
#     part of the static import set, so a new one misses the cache.
repo="$WORK/vendor-import-backtick-miss"
make_repo "$repo"
printf 'package demo\n\nimport `fmt`\nimport (\n\t_ `example.test/rawthirdparty/pkg`\n)\n\nfunc helper() string { return fmt.Sprint("demo") }\n' > "$repo/internal/demo/demo.go"
log="$WORK/vendor-import-backtick-miss.log"
run_prepare "$repo" "$log" FAKE_DOCKER_MODE=success FAKE_DOCKER_LOG="$WORK/vendor-import-backtick-miss.docker.log" || {
    cat "$log" >&2
    echo "FAIL vendor-import-backtick-miss: prepare failed" >&2
    exit 1
}
if ! grep -q ':/offline' "$WORK/vendor-import-backtick-miss.docker.log" 2>/dev/null; then
    cat "$log" >&2
    echo "FAIL vendor-import-backtick-miss: new backtick import did not rebuild vendor" >&2
    exit 1
fi
[ "$(cat "$repo/offline/vendor/modules.txt")" = "new-vendor" ] || { echo "FAIL vendor-import-backtick-miss: regenerated vendor not installed" >&2; exit 1; }
[ ! -e "$repo/offline/vendor/extra.txt" ] || { echo "FAIL vendor-import-backtick-miss: old vendor file survived rebuild" >&2; exit 1; }
assert_no_vendor_leftovers "$repo" || exit 1
echo "PASS vendor-import-backtick-miss: new backtick import rebuilds vendor cache"

# 1e. Semicolon-separated imports (inside a block and across two import
#     declarations on one line) are extracted, so a new one misses the cache.
repo="$WORK/vendor-import-semicolon-miss"
make_repo "$repo"
printf 'package demo\n\nimport "fmt"; import _ "example.test/semithirdparty/single"\n\nfunc main() { fmt.Println("demo") }\n' > "$repo/cmd/demo/main.go"
printf 'package demo\n\nimport (\n\t// "example.test/comment/not-an-import"\n\t"fmt"; _ "example.test/semithirdparty/block"\n)\n\nfunc helper() string { return fmt.Sprint("demo") }\n' > "$repo/internal/demo/demo.go"
log="$WORK/vendor-import-semicolon-miss.log"
run_prepare "$repo" "$log" FAKE_DOCKER_MODE=success FAKE_DOCKER_LOG="$WORK/vendor-import-semicolon-miss.docker.log" || {
    cat "$log" >&2
    echo "FAIL vendor-import-semicolon-miss: prepare failed" >&2
    exit 1
}
if ! grep -q ':/offline' "$WORK/vendor-import-semicolon-miss.docker.log" 2>/dev/null; then
    cat "$log" >&2
    echo "FAIL vendor-import-semicolon-miss: new semicolon import did not rebuild vendor" >&2
    exit 1
fi
[ "$(cat "$repo/offline/vendor/modules.txt")" = "new-vendor" ] || { echo "FAIL vendor-import-semicolon-miss: regenerated vendor not installed" >&2; exit 1; }
[ ! -e "$repo/offline/vendor/extra.txt" ] || { echo "FAIL vendor-import-semicolon-miss: old vendor file survived rebuild" >&2; exit 1; }
assert_no_vendor_leftovers "$repo" || exit 1
echo "PASS vendor-import-semicolon-miss: new semicolon import rebuilds vendor cache"

# 1f. Body-only edits still hit even when the unchanged import set is written
#     with semicolons, comments, and raw strings that mention import-like text.
repo="$WORK/vendor-import-syntax-body-hit"
make_repo "$repo"
printf 'package demo\n\nimport ("fmt")\n\nfunc main() { fmt.Println("body edit only") }\n' > "$repo/cmd/demo/main.go"
printf 'package demo\n\nimport (\n\t"fmt"; // trailing "example.test/comment/not-an-import"\n)\n\nfunc helper() string { return fmt.Sprint(`raw "import" text`) }\n' > "$repo/internal/demo/demo.go"
log="$WORK/vendor-import-syntax-body-hit.log"
run_prepare "$repo" "$log" FAKE_DOCKER_MODE=success FAKE_DOCKER_LOG="$WORK/vendor-import-syntax-body-hit.docker.log" || {
    cat "$log" >&2
    echo "FAIL vendor-import-syntax-body-hit: prepare failed" >&2
    exit 1
}
if grep -q ':/offline' "$WORK/vendor-import-syntax-body-hit.docker.log" 2>/dev/null; then
    cat "$log" >&2
    echo "FAIL vendor-import-syntax-body-hit: body-only edit rebuilt vendor" >&2
    exit 1
fi
[ "$(cat "$repo/offline/vendor/modules.txt")" = "cached-vendor" ] || { echo "FAIL vendor-import-syntax-body-hit: cached vendor was not reused" >&2; exit 1; }
[ "$(cat "$repo/offline/.vendor.sha256")" = "$(vendor_source_hash "$repo")" ] || { echo "FAIL vendor-import-syntax-body-hit: stamp does not match source hash" >&2; exit 1; }
assert_no_vendor_leftovers "$repo" || exit 1
echo "PASS vendor-import-syntax-body-hit: body-only edit reuses cached vendor"

# 2. Container failure: old tree and stamp are kept; a later run recovers.
repo="$WORK/container-fail"
make_repo "$repo"
seed_old_vendor "$repo"
log="$WORK/container-fail.log"
if run_prepare "$repo" "$log" FAKE_DOCKER_MODE=fail; then
    cat "$log" >&2
    echo "FAIL container: prepare unexpectedly succeeded" >&2
    exit 1
fi
[ "$(cat "$repo/offline/vendor/modules.txt")" = "old-vendor" ] || { cat "$log" >&2; echo "FAIL container: old vendor lost after container failure" >&2; exit 1; }
[ -f "$repo/offline/vendor/old.txt" ] || { echo "FAIL container: old vendor file lost" >&2; exit 1; }
[ "$(cat "$repo/offline/.vendor.sha256")" = "old-stamp" ] || { echo "FAIL container: old stamp changed" >&2; exit 1; }
assert_no_vendor_leftovers "$repo" || exit 1
run_prepare "$repo" "$WORK/container-recover.log" FAKE_DOCKER_MODE=success || {
    cat "$WORK/container-recover.log" >&2
    echo "FAIL container: recovery run failed" >&2
    exit 1
}
[ "$(cat "$repo/offline/vendor/modules.txt")" = "new-vendor" ] || { echo "FAIL container: recovery did not install new vendor" >&2; exit 1; }
echo "PASS container-failure: old cache preserved and recovery succeeds"

# 3. Stamp replacement failure: old tree is restored even though the new tree
#    was already moved into place.
repo="$WORK/stamp-fail"
make_repo "$repo"
seed_old_vendor "$repo"
# A non-writable directory at the stamp path makes the atomic stamp replace fail.
rm -f "$repo/offline/.vendor.sha256"
mkdir -p "$repo/offline/.vendor.sha256"
chmod 0555 "$repo/offline/.vendor.sha256"
log="$WORK/stamp-fail.log"
if run_prepare "$repo" "$log" FAKE_DOCKER_MODE=success; then
    chmod 0755 "$repo/offline/.vendor.sha256" 2>/dev/null || true
    cat "$log" >&2
    echo "FAIL stamp: prepare unexpectedly succeeded" >&2
    exit 1
fi
[ "$(cat "$repo/offline/vendor/modules.txt")" = "old-vendor" ] || { chmod 0755 "$repo/offline/.vendor.sha256" 2>/dev/null || true; cat "$log" >&2; echo "FAIL stamp: old vendor was not restored after stamp write failure" >&2; exit 1; }
[ -f "$repo/offline/vendor/old.txt" ] || { chmod 0755 "$repo/offline/.vendor.sha256" 2>/dev/null || true; cat "$log" >&2; echo "FAIL stamp: old vendor file was not restored" >&2; exit 1; }
chmod 0755 "$repo/offline/.vendor.sha256" 2>/dev/null || true
assert_no_vendor_leftovers "$repo" || exit 1
echo "PASS stamp-failure: old vendor tree restored"

# 4. Stamp atomic replace failure with a valid existing stamp, plus a failed
#    restore reporting the backup location.
repo="$WORK/stamp-atomic-fail"
make_repo "$repo"
seed_old_vendor "$repo"
log="$WORK/stamp-atomic-fail.log"
if run_prepare "$repo" "$log" FAKE_DOCKER_MODE=success FAKE_MV_FAIL_STAMP=1; then
    cat "$log" >&2
    echo "FAIL stamp-atomic: prepare unexpectedly succeeded" >&2
    exit 1
fi
[ "$(cat "$repo/offline/vendor/modules.txt")" = "old-vendor" ] || { cat "$log" >&2; echo "FAIL stamp-atomic: old vendor was not restored" >&2; exit 1; }
[ "$(cat "$repo/offline/.vendor.sha256")" = "old-stamp" ] || { echo "FAIL stamp-atomic: existing stamp changed on failed replace" >&2; exit 1; }
assert_no_vendor_leftovers "$repo" || exit 1
echo "PASS stamp-atomic-failure: existing stamp and vendor tree preserved"

repo="$WORK/restore-fail"
make_repo "$repo"
seed_old_vendor "$repo"
log="$WORK/restore-fail.log"
if run_prepare "$repo" "$log" FAKE_DOCKER_MODE=success FAKE_MV_FAIL_STAMP=1 FAKE_MV_FAIL_RESTORE=1; then
    cat "$log" >&2
    echo "FAIL restore: prepare unexpectedly succeeded" >&2
    exit 1
fi
backup_path="$(sed -n 's/.*backup[^:]*: *\(.*vendor-previous[^ ]*\).*/\1/p' "$log" | head -n 1)"
if [ -z "$backup_path" ] || [ ! -f "$backup_path/modules.txt" ]; then
    cat "$log" >&2
    echo "FAIL restore: output did not report preserved backup location" >&2
    exit 1
fi
[ "$(cat "$backup_path/modules.txt")" = "old-vendor" ] || { echo "FAIL restore: backup tree does not contain old vendor" >&2; exit 1; }
echo "PASS restore-failure: backup location reported and backup preserved"

# 5. Forced Go download checksum failure must keep the existing cached tarball.
repo="$WORK/go-download"
make_repo "$repo"
mkdir -p "$repo/.tmp"
go_tar="$repo/offline/go/go${GO_VERSION}.linux-${GO_ARCH}.tar.gz"
printf 'old-go-tarball\n' > "$go_tar"
OLD_GO_SHA="$(SHA256 "$go_tar")"
set_versions_digest "$repo" GO_SHA256 "$OLD_GO_SHA"
log="$WORK/go-download.log"
# A forced run downloads Node first; fake curl supplies matching Node data and
# a corrupt Go tarball to a temporary path.
if (cd "$repo" && env PATH="$FAKEBIN:$PATH" FAKE_DOCKER_MODE=success \
    TMPDIR="$repo/.tmp" FAKE_NODE_DOWNLOAD_BODY="node" \
    bash scripts/prepare.sh --force >"$log" 2>&1); then
    cat "$log" >&2
    echo "FAIL go-download: prepare unexpectedly succeeded" >&2
    exit 1
fi
[ "$(cat "$go_tar")" = "old-go-tarball" ] || { cat "$log" >&2; echo "FAIL go-download: corrupt download overwrote existing Go tarball" >&2; exit 1; }
if ! grep -q 'Go tarball checksum mismatch' "$log"; then
    cat "$log" >&2
    echo "FAIL go-download: expected Go checksum mismatch error" >&2
    exit 1
fi
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS go-download: checksum failure preserved existing tarball"

# 6. Network failure handling: retries, explicit die messages, temp downloads,
#    cached-file validation, and old-cache preservation.
node_good_sha="$(printf 'new-node-tarball\n' | sha256sum | awk '{print $1}')"

# 6a. Default Multica CLI download uses the pinned version URL (no releases/latest)
#     and retries transient download failures before installing.
default_multica_url="https://github.com/multica-ai/multica/releases/download/v${MULTICA_VERSION}/multica-cli-${MULTICA_VERSION}-linux-amd64.tar.gz"
mkdir -p "$WORK/multica-src"
printf '#!/bin/sh\necho "multica %s"\n' "$MULTICA_VERSION" > "$WORK/multica-src/multica"
chmod +x "$WORK/multica-src/multica"
tar -czf "$WORK/multica-test.tar.gz" -C "$WORK/multica-src" multica
repo="$WORK/pinned-retry"
make_repo "$repo"
rm -f "$repo/offline/bin/multica"
mkdir -p "$repo/.tmp" "$WORK/pinned-retry-state"
log="$WORK/pinned-retry.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_CURL_LOG="$WORK/pinned-retry.curl.log" \
    FAKE_CURL_STATE_DIR="$WORK/pinned-retry-state" \
    FAKE_CURL_FAIL_MATCH="releases/download/v${MULTICA_VERSION}/multica-cli-${MULTICA_VERSION}-linux-amd64.tar.gz" \
    FAKE_CURL_FAIL_TIMES=2 \
    FAKE_MULTICA_TARBALL="$WORK/multica-test.tar.gz" || {
    cat "$log" >&2
    echo "FAIL pinned-retry: prepare failed after transient errors" >&2
    exit 1
}
grep -Fq "download Multica CLI ${MULTICA_VERSION} from ${default_multica_url}" "$log" || { cat "$log" >&2; echo "FAIL pinned-retry: pinned download URL missing from warning" >&2; exit 1; }
grep -Fq 'retrying' "$log" || { cat "$log" >&2; echo "FAIL pinned-retry: retry warning missing" >&2; exit 1; }
grep -Fq "$default_multica_url" "$WORK/pinned-retry.curl.log" || { cat "$WORK/pinned-retry.curl.log" >&2; echo "FAIL pinned-retry: curl did not request the pinned version URL" >&2; exit 1; }
grep -q -- '--connect-timeout' "$WORK/pinned-retry.curl.log" || { cat "$WORK/pinned-retry.curl.log" >&2; echo "FAIL pinned-retry: curl connect timeout missing" >&2; exit 1; }
grep -q -- '--speed-limit' "$WORK/pinned-retry.curl.log" || { cat "$WORK/pinned-retry.curl.log" >&2; echo "FAIL pinned-retry: curl low-speed limit missing" >&2; exit 1; }
grep -q -- '--speed-time' "$WORK/pinned-retry.curl.log" || { cat "$WORK/pinned-retry.curl.log" >&2; echo "FAIL pinned-retry: curl low-speed time missing" >&2; exit 1; }
if grep -Fq 'releases/latest' "$log" "$WORK/pinned-retry.curl.log"; then
    cat "$log" "$WORK/pinned-retry.curl.log" >&2
    echo "FAIL pinned-retry: default path requested releases/latest" >&2
    exit 1
fi
if grep -Eq 'curl ([^ ]*I|.*--head)' "$WORK/pinned-retry.curl.log"; then
    cat "$WORK/pinned-retry.curl.log" >&2
    echo "FAIL pinned-retry: default path issued a HEAD request" >&2
    exit 1
fi
[ "$("$repo/offline/bin/multica" --version)" = "multica ${MULTICA_VERSION}" ] || { cat "$log" >&2; echo "FAIL pinned-retry: pinned binary not installed" >&2; exit 1; }
assert_multica_stamp "$repo/offline/bin/multica" "$repo/offline/bin/multica.version" "$MULTICA_VERSION" "pinned-retry" || { cat "$log" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS pinned-retry: default download used pinned URL and retried without releases/latest"

# 6b. Explicit MULTICA_VERSION overrides the pinned default for the download URL.
override_multica_version="9.9.8"
mkdir -p "$WORK/multica-override-src"
printf '#!/bin/sh\necho "multica %s"\n' "$override_multica_version" > "$WORK/multica-override-src/multica"
chmod +x "$WORK/multica-override-src/multica"
tar -czf "$WORK/multica-override.tar.gz" -C "$WORK/multica-override-src" multica
override_multica_url="https://github.com/multica-ai/multica/releases/download/v${override_multica_version}/multica-cli-${override_multica_version}-linux-amd64.tar.gz"
repo="$WORK/multica-override"
make_repo "$repo"
rm -f "$repo/offline/bin/multica"
mkdir -p "$repo/.tmp"
log="$WORK/multica-override.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
    MULTICA_VERSION="$override_multica_version" \
    FAKE_CURL_LOG="$WORK/multica-override.curl.log" \
    FAKE_MULTICA_TARBALL="$WORK/multica-override.tar.gz" || {
    cat "$log" >&2
    echo "FAIL multica-override: prepare failed with explicit MULTICA_VERSION" >&2
    exit 1
}
grep -Fq "$override_multica_url" "$WORK/multica-override.curl.log" || { cat "$WORK/multica-override.curl.log" >&2; echo "FAIL multica-override: override version URL not requested" >&2; exit 1; }
if grep -Fq "releases/download/v${MULTICA_VERSION}/" "$WORK/multica-override.curl.log"; then
    cat "$WORK/multica-override.curl.log" >&2
    echo "FAIL multica-override: pinned default was downloaded despite override" >&2
    exit 1
fi
if grep -Fq 'releases/latest' "$log" "$WORK/multica-override.curl.log"; then
    cat "$log" "$WORK/multica-override.curl.log" >&2
    echo "FAIL multica-override: override path requested releases/latest" >&2
    exit 1
fi
[ "$("$repo/offline/bin/multica" --version)" = "multica ${override_multica_version}" ] || { cat "$log" >&2; echo "FAIL multica-override: override binary not installed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS multica-override: explicit MULTICA_VERSION downloaded override version"

# 6b-2. Pinned Multica download permanent failure names URL and alternative.
repo="$WORK/pinned-fail"
make_repo "$repo"
rm -f "$repo/offline/bin/multica"
mkdir -p "$repo/.tmp" "$WORK/pinned-fail-state"
log="$WORK/pinned-fail.log"
if run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_CURL_LOG="$WORK/pinned-fail.curl.log" \
    FAKE_CURL_STATE_DIR="$WORK/pinned-fail-state" \
    FAKE_CURL_FAIL_MATCH="releases/download/v${MULTICA_VERSION}/multica-cli-${MULTICA_VERSION}-linux-amd64.tar.gz" \
    FAKE_CURL_FAIL_ALWAYS=1; then
    cat "$log" >&2
    echo "FAIL pinned-fail: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -Fq "$default_multica_url" "$log" || { cat "$log" >&2; echo "FAIL pinned-fail: URL missing from error" >&2; exit 1; }
grep -q 'MULTICA_VERSION' "$log" || { cat "$log" >&2; echo "FAIL pinned-fail: MULTICA_VERSION hint missing" >&2; exit 1; }
grep -q 'after retries' "$log" || { cat "$log" >&2; echo "FAIL pinned-fail: explicit retry failure message missing" >&2; exit 1; }
grep -q 'failed after 4 attempt(s)' "$log" || { cat "$log" >&2; echo "FAIL pinned-fail: attempt count missing" >&2; exit 1; }
if grep -Fq 'releases/latest' "$log" "$WORK/pinned-fail.curl.log"; then
    cat "$log" "$WORK/pinned-fail.curl.log" >&2
    echo "FAIL pinned-fail: failure path requested releases/latest" >&2
    exit 1
fi
[ ! -e "$repo/offline/bin/multica" ] || { cat "$log" >&2; echo "FAIL pinned-fail: partial multica binary left behind" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS pinned-fail: URL and MULTICA_VERSION reported, no partial binary"

# 6b-3. A cached Multica CLI reporting another version is re-downloaded from
#       the pinned default URL without --force.
pinned_multica_version="$MULTICA_VERSION"
mkdir -p "$WORK/multica-pinned-src"
printf '#!/bin/sh\necho "multica %s"\n' "$pinned_multica_version" > "$WORK/multica-pinned-src/multica"
chmod +x "$WORK/multica-pinned-src/multica"
tar -czf "$WORK/multica-pinned.tar.gz" -C "$WORK/multica-pinned-src" multica
repo="$WORK/multica-cache-mismatch"
make_repo "$repo"
printf '#!/bin/sh\necho "multica 0.0.0"\n' > "$repo/offline/bin/multica"
chmod +x "$repo/offline/bin/multica"
mkdir -p "$repo/.tmp"
log="$WORK/multica-cache-mismatch.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_CURL_LOG="$WORK/multica-cache-mismatch.curl.log" \
    FAKE_MULTICA_TARBALL="$WORK/multica-pinned.tar.gz" || {
    cat "$log" >&2
    echo "FAIL multica-cache-mismatch: prepare failed after stale cache mismatch" >&2
    exit 1
}
grep -Fq "$default_multica_url" "$WORK/multica-cache-mismatch.curl.log" || { cat "$log" "$WORK/multica-cache-mismatch.curl.log" >&2; echo "FAIL multica-cache-mismatch: pinned URL not requested" >&2; exit 1; }
if grep -Fq 'releases/latest' "$log" "$WORK/multica-cache-mismatch.curl.log"; then
    cat "$log" "$WORK/multica-cache-mismatch.curl.log" >&2
    echo "FAIL multica-cache-mismatch: stale cache path requested releases/latest" >&2
    exit 1
fi
[ "$("$repo/offline/bin/multica" --version)" = "multica ${pinned_multica_version}" ] || { cat "$log" >&2; echo "FAIL multica-cache-mismatch: requested binary not installed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS multica-cache-mismatch: stale cached version re-downloaded default"

# 6b-4. The same version check applies when MULTICA_VERSION overrides the
#       default: a cached default binary is replaced without --force.
repo="$WORK/multica-override-version-mismatch"
make_repo "$repo"
mkdir -p "$repo/.tmp"
log="$WORK/multica-override-version-mismatch.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
    MULTICA_VERSION="$override_multica_version" \
    FAKE_CURL_LOG="$WORK/multica-override-version-mismatch.curl.log" \
    FAKE_MULTICA_TARBALL="$WORK/multica-override.tar.gz" || {
    cat "$log" >&2
    echo "FAIL multica-override-version-mismatch: prepare failed with override mismatch" >&2
    exit 1
}
grep -Fq "$override_multica_url" "$WORK/multica-override-version-mismatch.curl.log" || { cat "$log" "$WORK/multica-override-version-mismatch.curl.log" >&2; echo "FAIL multica-override-version-mismatch: override URL not requested" >&2; exit 1; }
if grep -Fq "releases/download/v${MULTICA_VERSION}/" "$WORK/multica-override-version-mismatch.curl.log"; then
    cat "$WORK/multica-override-version-mismatch.curl.log" >&2
    echo "FAIL multica-override-version-mismatch: pinned default downloaded instead of override" >&2
    exit 1
fi
if grep -Fq 'releases/latest' "$log" "$WORK/multica-override-version-mismatch.curl.log"; then
    cat "$log" "$WORK/multica-override-version-mismatch.curl.log" >&2
    echo "FAIL multica-override-version-mismatch: override mismatch path requested releases/latest" >&2
    exit 1
fi
[ "$("$repo/offline/bin/multica" --version)" = "multica ${override_multica_version}" ] || { cat "$log" >&2; echo "FAIL multica-override-version-mismatch: override binary not installed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS multica-override-version-mismatch: cached default replaced by override"

# 6b-5. Matching cached Multica CLI versions are reused with no download, for
#       both the pinned default and an explicit override.
for match_mode in default override; do
    repo="$WORK/multica-cache-match-$match_mode"
    make_repo "$repo"
    if [ "$match_mode" = override ]; then
        requested_multica_version="$override_multica_version"
        printf '#!/bin/sh\necho "multica %s"\n' "$requested_multica_version" > "$repo/offline/bin/multica"
        chmod +x "$repo/offline/bin/multica"
    else
        requested_multica_version="$MULTICA_VERSION"
    fi
    mkdir -p "$repo/.tmp"
    log="$WORK/multica-cache-match-$match_mode.log"
    if [ "$match_mode" = override ]; then
        run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
            MULTICA_VERSION="$requested_multica_version" \
            FAKE_CURL_LOG="$WORK/multica-cache-match-$match_mode.curl.log" \
            FAKE_CURL_FAIL_ALL=1 || {
            cat "$log" >&2
            echo "FAIL multica-cache-match-$match_mode: matching cache failed" >&2
            exit 1
        }
    else
        run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
            FAKE_CURL_LOG="$WORK/multica-cache-match-$match_mode.curl.log" \
            FAKE_CURL_FAIL_ALL=1 || {
            cat "$log" >&2
            echo "FAIL multica-cache-match-$match_mode: matching cache failed" >&2
            exit 1
        }
    fi
    [ ! -e "$WORK/multica-cache-match-$match_mode.curl.log" ] || { cat "$WORK/multica-cache-match-$match_mode.curl.log" >&2; echo "FAIL multica-cache-match-$match_mode: matching cache invoked download" >&2; exit 1; }
    grep -Fq "Multica CLI already present (${requested_multica_version})" "$log" || { cat "$log" >&2; echo "FAIL multica-cache-match-$match_mode: reuse message missing" >&2; exit 1; }
    [ "$("$repo/offline/bin/multica" --version)" = "multica ${requested_multica_version}" ] || { cat "$log" >&2; echo "FAIL multica-cache-match-$match_mode: cached binary changed" >&2; exit 1; }
    assert_no_asset_leftovers "$repo" || exit 1
done
echo "PASS multica-cache-match: matching cached version reused without download"

# 6b-6. An unreadable cached version forces a re-download instead of reuse.
repo="$WORK/multica-cache-unreadable"
make_repo "$repo"
printf '#!/bin/sh\nexit 1\n' > "$repo/offline/bin/multica"
chmod +x "$repo/offline/bin/multica"
mkdir -p "$repo/.tmp"
log="$WORK/multica-cache-unreadable.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_CURL_LOG="$WORK/multica-cache-unreadable.curl.log" \
    FAKE_MULTICA_TARBALL="$WORK/multica-pinned.tar.gz" || {
    cat "$log" >&2
    echo "FAIL multica-cache-unreadable: prepare failed after unreadable version" >&2
    exit 1
}
grep -Fq "$default_multica_url" "$WORK/multica-cache-unreadable.curl.log" || { cat "$log" "$WORK/multica-cache-unreadable.curl.log" >&2; echo "FAIL multica-cache-unreadable: pinned URL not requested" >&2; exit 1; }
if grep -Fq 'releases/latest' "$log" "$WORK/multica-cache-unreadable.curl.log"; then
    cat "$log" "$WORK/multica-cache-unreadable.curl.log" >&2
    echo "FAIL multica-cache-unreadable: unreadable cache path requested releases/latest" >&2
    exit 1
fi
[ "$("$repo/offline/bin/multica" --version)" = "multica ${pinned_multica_version}" ] || { cat "$log" >&2; echo "FAIL multica-cache-unreadable: requested binary not installed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS multica-cache-unreadable: unreadable cached version re-downloaded"

# 6b-7. A non-executable cached binary is reused without downloading when its
#       version stamp matches the requested version and the binary SHA-256.
repo="$WORK/multica-stamp-match-nonexec"
make_repo "$repo"
chmod 0644 "$repo/offline/bin/multica"
write_multica_stamp "$repo/offline/bin/multica" "$repo/offline/bin/multica.version" "$MULTICA_VERSION"
old_binary_sha="$(SHA256 "$repo/offline/bin/multica")"
old_stamp_sha="$(SHA256 "$repo/offline/bin/multica.version")"
mkdir -p "$repo/.tmp"
log="$WORK/multica-stamp-match-nonexec.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_CURL_LOG="$WORK/multica-stamp-match-nonexec.curl.log" FAKE_CURL_FAIL_ALL=1 || {
    cat "$log" >&2
    echo "FAIL multica-stamp-match-nonexec: prepare failed with matching stamp" >&2
    exit 1
}
[ ! -e "$WORK/multica-stamp-match-nonexec.curl.log" ] || { cat "$WORK/multica-stamp-match-nonexec.curl.log" >&2; echo "FAIL multica-stamp-match-nonexec: matching stamp invoked download" >&2; exit 1; }
grep -Fq "Multica CLI already present (${MULTICA_VERSION}; 来自版本戳，本机未执行)" "$log" || { cat "$log" >&2; echo "FAIL multica-stamp-match-nonexec: reuse message must state the host did not execute the binary" >&2; exit 1; }
[ "$(SHA256 "$repo/offline/bin/multica")" = "$old_binary_sha" ] || { echo "FAIL multica-stamp-match-nonexec: cached binary changed" >&2; exit 1; }
[ "$(SHA256 "$repo/offline/bin/multica.version")" = "$old_stamp_sha" ] || { echo "FAIL multica-stamp-match-nonexec: stamp changed" >&2; exit 1; }
assert_multica_stamp "$repo/offline/bin/multica" "$repo/offline/bin/multica.version" "$MULTICA_VERSION" "multica-stamp-match-nonexec" || exit 1
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS multica-stamp-match-nonexec: non-executable cache reused via matching version-and-digest stamp"

# 6b-8. An executable cached binary that cannot execute on this host also uses
#       the matching digest-verified stamp and reports that it was not executed.
repo="$WORK/multica-stamp-match-unrunnable"
make_repo "$repo"
printf '#!/nonexistent/multica-test-interpreter\n' > "$repo/offline/bin/multica"
chmod +x "$repo/offline/bin/multica"
write_multica_stamp "$repo/offline/bin/multica" "$repo/offline/bin/multica.version" "$MULTICA_VERSION"
old_binary_sha="$(SHA256 "$repo/offline/bin/multica")"
old_stamp_sha="$(SHA256 "$repo/offline/bin/multica.version")"
mkdir -p "$repo/.tmp"
log="$WORK/multica-stamp-match-unrunnable.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_UNAME_S=Linux FAKE_UNAME_M=x86_64 MULTICA_EXEC_CHECK=require \
    FAKE_CURL_LOG="$WORK/multica-stamp-match-unrunnable.curl.log" FAKE_CURL_FAIL_ALL=1 || {
    cat "$log" >&2
    echo "FAIL multica-stamp-match-unrunnable: prepare failed with matching stamp" >&2
    exit 1
}
[ ! -e "$WORK/multica-stamp-match-unrunnable.curl.log" ] || { cat "$WORK/multica-stamp-match-unrunnable.curl.log" >&2; echo "FAIL multica-stamp-match-unrunnable: matching stamp invoked download" >&2; exit 1; }
grep -Fq "Multica CLI already present (${MULTICA_VERSION}; 来自版本戳，本机未执行)" "$log" || { cat "$log" >&2; echo "FAIL multica-stamp-match-unrunnable: reuse message must state the host did not execute the binary" >&2; exit 1; }
[ "$(SHA256 "$repo/offline/bin/multica")" = "$old_binary_sha" ] || { echo "FAIL multica-stamp-match-unrunnable: cached binary changed" >&2; exit 1; }
[ "$(SHA256 "$repo/offline/bin/multica.version")" = "$old_stamp_sha" ] || { echo "FAIL multica-stamp-match-unrunnable: stamp changed" >&2; exit 1; }
assert_multica_stamp "$repo/offline/bin/multica" "$repo/offline/bin/multica.version" "$MULTICA_VERSION" "multica-stamp-match-unrunnable" || exit 1
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS multica-stamp-match-unrunnable: unrunnable executable cache reused via matching version-and-digest stamp"

# 6b-8a. An executable cached binary that runs but does not report a version is
#        re-downloaded even when a matching digest-verified stamp is present.
repo="$WORK/multica-stamp-reject-unreadable"
make_repo "$repo"
printf '#!/bin/sh\nexit 1\n' > "$repo/offline/bin/multica"
chmod +x "$repo/offline/bin/multica"
write_multica_stamp "$repo/offline/bin/multica" "$repo/offline/bin/multica.version" "$MULTICA_VERSION"
mkdir -p "$repo/.tmp"
log="$WORK/multica-stamp-reject-unreadable.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_CURL_LOG="$WORK/multica-stamp-reject-unreadable.curl.log" \
    FAKE_MULTICA_TARBALL="$WORK/multica-test.tar.gz" || {
    cat "$log" >&2
    echo "FAIL multica-stamp-reject-unreadable: prepare failed while replacing unreadable executable" >&2
    exit 1
}
grep -Fq "$default_multica_url" "$WORK/multica-stamp-reject-unreadable.curl.log" || { cat "$log" "$WORK/multica-stamp-reject-unreadable.curl.log" >&2; echo "FAIL multica-stamp-reject-unreadable: download not requested" >&2; exit 1; }
grep -Fq "Could not read cached Multica CLI version from $repo/offline/bin/multica" "$log" || { cat "$log" >&2; echo "FAIL multica-stamp-reject-unreadable: unreadable-executable warning missing" >&2; exit 1; }
[ "$("$repo/offline/bin/multica" --version)" = "multica ${MULTICA_VERSION}" ] || { cat "$log" >&2; echo "FAIL multica-stamp-reject-unreadable: requested binary not installed" >&2; exit 1; }
assert_multica_stamp "$repo/offline/bin/multica" "$repo/offline/bin/multica.version" "$MULTICA_VERSION" "multica-stamp-reject-unreadable" || exit 1
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS multica-stamp-reject-unreadable: executable with unreadable version ignored matching stamp"

# 6b-8b. The version probe uses the unified --version subcommand.
repo="$WORK/multica-version-flag"
make_repo "$repo"
cat > "$repo/offline/bin/multica" <<'MULTICA'
#!/bin/sh
if [ "${1:-}" = "--version" ]; then
    echo "multica 0.17.1"
    exit 0
fi
exit 1
MULTICA
chmod +x "$repo/offline/bin/multica"
mkdir -p "$repo/.tmp"
log="$WORK/multica-version-flag.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_CURL_LOG="$WORK/multica-version-flag.curl.log" FAKE_CURL_FAIL_ALL=1 || {
    cat "$log" >&2
    echo "FAIL multica-version-flag: prepare did not reuse --version-only cache" >&2
    exit 1
}
[ ! -e "$WORK/multica-version-flag.curl.log" ] || { cat "$WORK/multica-version-flag.curl.log" >&2; echo "FAIL multica-version-flag: version probe triggered download" >&2; exit 1; }
grep -Fq "Multica CLI already present (${MULTICA_VERSION})" "$log" || { cat "$log" >&2; echo "FAIL multica-version-flag: reuse message missing" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS multica-version-flag: prepare probes Multica with --version"

# 6b-9. A non-executable cache with a mismatched version, mismatched digest, or
#       missing stamp re-downloads and writes the installed version-and-digest stamp.
for stamp_mode in version-mismatch digest-mismatch missing; do
    repo="$WORK/multica-stamp-redownload-$stamp_mode"
    make_repo "$repo"
    chmod 0644 "$repo/offline/bin/multica"
    if [ "$stamp_mode" = version-mismatch ]; then
        write_multica_stamp "$repo/offline/bin/multica" "$repo/offline/bin/multica.version" "0.0.0"
    elif [ "$stamp_mode" = digest-mismatch ]; then
        printf '%s\n%s\n' "$MULTICA_VERSION" "0000000000000000000000000000000000000000000000000000000000000000" > "$repo/offline/bin/multica.version"
    fi
    mkdir -p "$repo/.tmp"
    log="$WORK/multica-stamp-redownload-$stamp_mode.log"
    run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
        FAKE_CURL_LOG="$WORK/multica-stamp-redownload-$stamp_mode.curl.log" \
        FAKE_MULTICA_TARBALL="$WORK/multica-test.tar.gz" || {
        cat "$log" >&2
        echo "FAIL multica-stamp-redownload-$stamp_mode: prepare failed" >&2
        exit 1
    }
    grep -Fq "$default_multica_url" "$WORK/multica-stamp-redownload-$stamp_mode.curl.log" || { cat "$log" >&2; echo "FAIL multica-stamp-redownload-$stamp_mode: download not requested" >&2; exit 1; }
    [ "$("$repo/offline/bin/multica" --version)" = "multica ${MULTICA_VERSION}" ] || { cat "$log" >&2; echo "FAIL multica-stamp-redownload-$stamp_mode: requested binary not installed" >&2; exit 1; }
    assert_multica_stamp "$repo/offline/bin/multica" "$repo/offline/bin/multica.version" "$MULTICA_VERSION" "multica-stamp-redownload-$stamp_mode" || exit 1
    assert_no_asset_leftovers "$repo" || exit 1
done
echo "PASS multica-stamp-redownload: mismatched version/digest or missing stamp re-downloads and updates stamp"

# 6b-10. A downloaded binary reporting another version is rejected and the
#        existing binary and version stamp are preserved byte-for-byte.
mkdir -p "$WORK/multica-wrong-src"
printf '#!/bin/sh\necho "multica 9.9.9"\n' > "$WORK/multica-wrong-src/multica"
chmod +x "$WORK/multica-wrong-src/multica"
tar -czf "$WORK/multica-wrong.tar.gz" -C "$WORK/multica-wrong-src" multica
repo="$WORK/multica-download-mismatch"
make_repo "$repo"
printf '#!/bin/sh\necho "multica 0.0.0"\n' > "$repo/offline/bin/multica"
chmod +x "$repo/offline/bin/multica"
printf '0.0.0\n' > "$repo/offline/bin/multica.version"
old_binary_sha="$(SHA256 "$repo/offline/bin/multica")"
old_stamp_sha="$(SHA256 "$repo/offline/bin/multica.version")"
mkdir -p "$repo/.tmp"
log="$WORK/multica-download-mismatch.log"
if run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_CURL_LOG="$WORK/multica-download-mismatch.curl.log" \
    FAKE_MULTICA_TARBALL="$WORK/multica-wrong.tar.gz"; then
    cat "$log" >&2
    echo "FAIL multica-download-mismatch: prepare unexpectedly accepted wrong version" >&2
    exit 1
fi
grep -Fq 'reports version 9.9.9' "$log" || { cat "$log" >&2; echo "FAIL multica-download-mismatch: reported version missing from error" >&2; exit 1; }
grep -Fq "expected ${MULTICA_VERSION}" "$log" || { cat "$log" >&2; echo "FAIL multica-download-mismatch: expected version missing from error" >&2; exit 1; }
[ "$(SHA256 "$repo/offline/bin/multica")" = "$old_binary_sha" ] || { cat "$log" >&2; echo "FAIL multica-download-mismatch: existing binary was modified" >&2; exit 1; }
[ "$(SHA256 "$repo/offline/bin/multica.version")" = "$old_stamp_sha" ] || { cat "$log" >&2; echo "FAIL multica-download-mismatch: existing stamp was modified" >&2; exit 1; }
[ "$("$repo/offline/bin/multica" --version)" = "multica 0.0.0" ] || { cat "$log" >&2; echo "FAIL multica-download-mismatch: existing binary no longer runs" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS multica-download-mismatch: wrong downloaded version rejected and original preserved"

# 6b-10b. A downloaded binary that executes but reports no usable version is an
#         error, and the original binary and stamp are preserved byte-for-byte.
mkdir -p "$WORK/multica-unreadable-src"
printf '#!/bin/sh\nexit 1\n' > "$WORK/multica-unreadable-src/multica"
chmod +x "$WORK/multica-unreadable-src/multica"
tar -czf "$WORK/multica-unreadable.tar.gz" -C "$WORK/multica-unreadable-src" multica
repo="$WORK/multica-download-unreadable"
make_repo "$repo"
printf '#!/bin/sh\necho "multica 0.0.0"\n' > "$repo/offline/bin/multica"
chmod +x "$repo/offline/bin/multica"
write_multica_stamp "$repo/offline/bin/multica" "$repo/offline/bin/multica.version" "0.0.0"
old_binary_sha="$(SHA256 "$repo/offline/bin/multica")"
old_stamp_sha="$(SHA256 "$repo/offline/bin/multica.version")"
mkdir -p "$repo/.tmp"
log="$WORK/multica-download-unreadable.log"
if run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_CURL_LOG="$WORK/multica-download-unreadable.curl.log" \
    FAKE_MULTICA_TARBALL="$WORK/multica-unreadable.tar.gz"; then
    cat "$log" >&2
    echo "FAIL multica-download-unreadable: prepare unexpectedly accepted executable with unreadable version" >&2
    exit 1
fi
grep -Fq 'did not report a usable version' "$log" || { cat "$log" >&2; echo "FAIL multica-download-unreadable: unreadable-version error missing" >&2; exit 1; }
grep -Fq "expected ${MULTICA_VERSION}" "$log" || { cat "$log" >&2; echo "FAIL multica-download-unreadable: expected version missing from error" >&2; exit 1; }
[ "$(SHA256 "$repo/offline/bin/multica")" = "$old_binary_sha" ] || { cat "$log" >&2; echo "FAIL multica-download-unreadable: existing binary was modified" >&2; exit 1; }
[ "$(SHA256 "$repo/offline/bin/multica.version")" = "$old_stamp_sha" ] || { cat "$log" >&2; echo "FAIL multica-download-unreadable: existing stamp was modified" >&2; exit 1; }
[ "$("$repo/offline/bin/multica" --version)" = "multica 0.0.0" ] || { cat "$log" >&2; echo "FAIL multica-download-unreadable: existing binary no longer runs" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS multica-download-unreadable: executed binary without version rejected and original preserved"

# 6b-10c. A downloaded binary that cannot execute on this host warns, is kept,
#         and gets a version-and-digest stamp with the requested version.
mkdir -p "$WORK/multica-unexecutable-src"
printf '#!/nonexistent/multica-test-interpreter\n' > "$WORK/multica-unexecutable-src/multica"
chmod +x "$WORK/multica-unexecutable-src/multica"
tar -czf "$WORK/multica-unexecutable.tar.gz" -C "$WORK/multica-unexecutable-src" multica
repo="$WORK/multica-download-unexecutable"
make_repo "$repo"
rm -f "$repo/offline/bin/multica" "$repo/offline/bin/multica.version"
mkdir -p "$repo/.tmp"
log="$WORK/multica-download-unexecutable.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_UNAME_S=Linux FAKE_UNAME_M=x86_64 MULTICA_EXEC_CHECK=skip \
    FAKE_CURL_LOG="$WORK/multica-download-unexecutable.curl.log" \
    FAKE_MULTICA_TARBALL="$WORK/multica-unexecutable.tar.gz" || {
    cat "$log" >&2
    echo "FAIL multica-download-unexecutable: prepare failed for cannot-execute download with skip override" >&2
    exit 1
}
grep -Fq 'Could not execute the downloaded Multica CLI' "$log" || { cat "$log" >&2; echo "FAIL multica-download-unexecutable: cannot-execute warning missing" >&2; exit 1; }
[ -x "$repo/offline/bin/multica" ] || { cat "$log" >&2; echo "FAIL multica-download-unexecutable: installed binary is not executable" >&2; exit 1; }
[ "$(SHA256 "$repo/offline/bin/multica")" = "$(SHA256 "$WORK/multica-unexecutable-src/multica")" ] || { cat "$log" >&2; echo "FAIL multica-download-unexecutable: downloaded binary was not installed" >&2; exit 1; }
grep -Fq "Multica CLI ${MULTICA_VERSION}" "$log" || { cat "$log" >&2; echo "FAIL multica-download-unexecutable: installed version message missing" >&2; exit 1; }
assert_multica_stamp "$repo/offline/bin/multica" "$repo/offline/bin/multica.version" "$MULTICA_VERSION" "multica-download-unexecutable" || exit 1
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS multica-download-unexecutable: cannot-execute warning and requested-version stamp under MULTICA_EXEC_CHECK=skip"

# 6b-10d. Under auto (default) on Linux x86_64, an unexecutable download is an
#         error, --force does not bypass it, and the existing binary and stamp
#         stay unchanged.
repo="$WORK/multica-download-unexecutable-auto-linux"
make_repo "$repo"
write_multica_stamp "$repo/offline/bin/multica" "$repo/offline/bin/multica.version" "$MULTICA_VERSION"
old_binary_sha="$(SHA256 "$repo/offline/bin/multica")"
old_stamp_sha="$(SHA256 "$repo/offline/bin/multica.version")"
mkdir -p "$repo/.tmp"
log="$WORK/multica-download-unexecutable-auto-linux.log"
if run_prepare_force "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_UNAME_S=Linux FAKE_UNAME_M=x86_64 \
    FAKE_DOCKER_MODE=success \
    FAKE_NODE_DOWNLOAD_BODY=node \
    FAKE_GO_DOWNLOAD_BODY=fake-go-tarball \
    FAKE_GH_DOWNLOAD_BODY=gh-deb \
    FAKE_CURL_LOG="$WORK/multica-download-unexecutable-auto-linux.curl.log" \
    FAKE_MULTICA_TARBALL="$WORK/multica-unexecutable.tar.gz"; then
    cat "$log" >&2
    echo "FAIL multica-download-unexecutable-auto-linux: prepare accepted unexecutable download on Linux x86_64" >&2
    exit 1
fi
for needle in 'could not be executed on this host' 'noexec mount' 'dynamic loader or glibc too old' 'restricted sandbox' 'MULTICA_EXEC_CHECK=skip' 'keeping existing'; do
    grep -Fq "$needle" "$log" || { cat "$log" >&2; echo "FAIL multica-download-unexecutable-auto-linux: error missing '${needle}'" >&2; exit 1; }
done
grep -Fq "$default_multica_url" "$WORK/multica-download-unexecutable-auto-linux.curl.log" || { cat "$log" >&2; echo "FAIL multica-download-unexecutable-auto-linux: --force did not attempt download" >&2; exit 1; }
[ "$(SHA256 "$repo/offline/bin/multica")" = "$old_binary_sha" ] || { cat "$log" >&2; echo "FAIL multica-download-unexecutable-auto-linux: existing binary was modified" >&2; exit 1; }
[ "$(SHA256 "$repo/offline/bin/multica.version")" = "$old_stamp_sha" ] || { cat "$log" >&2; echo "FAIL multica-download-unexecutable-auto-linux: existing stamp was modified" >&2; exit 1; }
[ "$("$repo/offline/bin/multica" --version)" = "multica ${MULTICA_VERSION}" ] || { cat "$log" >&2; echo "FAIL multica-download-unexecutable-auto-linux: existing binary no longer runs" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS multica-download-unexecutable-auto-linux: Linux x86_64 auto rejects unexecutable download and preserves old files"

# 6b-10d2. Default auto on a non-Linux host does not require executing the
#          downloaded binary and only warns while installing it.
repo="$WORK/multica-download-unexecutable-auto-nonlinux"
make_repo "$repo"
rm -f "$repo/offline/bin/multica" "$repo/offline/bin/multica.version"
mkdir -p "$repo/.tmp"
log="$WORK/multica-download-unexecutable-auto-nonlinux.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_UNAME_S=Darwin FAKE_UNAME_M=arm64 \
    FAKE_CURL_LOG="$WORK/multica-download-unexecutable-auto-nonlinux.curl.log" \
    FAKE_MULTICA_TARBALL="$WORK/multica-unexecutable.tar.gz" || {
    cat "$log" >&2
    echo "FAIL multica-download-unexecutable-auto-nonlinux: default auto rejected unexecutable download on non-Linux host" >&2
    exit 1
}
grep -Fq 'Could not execute the downloaded Multica CLI' "$log" || { cat "$log" >&2; echo "FAIL multica-download-unexecutable-auto-nonlinux: cannot-execute warning missing" >&2; exit 1; }
[ "$(SHA256 "$repo/offline/bin/multica")" = "$(SHA256 "$WORK/multica-unexecutable-src/multica")" ] || { cat "$log" >&2; echo "FAIL multica-download-unexecutable-auto-nonlinux: downloaded binary was not installed" >&2; exit 1; }
assert_multica_stamp "$repo/offline/bin/multica" "$repo/offline/bin/multica.version" "$MULTICA_VERSION" "multica-download-unexecutable-auto-nonlinux" || exit 1
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS multica-download-unexecutable-auto-nonlinux: default auto accepts with warning on non-Linux host"

# 6b-10e. Host-independent counterexample: require rejects an unexecutable
#         download even when uname reports a non-Linux host, and old files stay.
repo="$WORK/multica-download-unexecutable-require"
make_repo "$repo"
printf '#!/bin/sh\necho "multica %s"\n' "$MULTICA_VERSION" > "$repo/offline/bin/multica"
chmod +x "$repo/offline/bin/multica"
write_multica_stamp "$repo/offline/bin/multica" "$repo/offline/bin/multica.version" "$MULTICA_VERSION"
old_binary_sha="$(SHA256 "$repo/offline/bin/multica")"
old_stamp_sha="$(SHA256 "$repo/offline/bin/multica.version")"
mkdir -p "$repo/.tmp"
log="$WORK/multica-download-unexecutable-require.log"
if run_prepare_force "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_UNAME_S=Darwin FAKE_UNAME_M=arm64 MULTICA_EXEC_CHECK=require \
    FAKE_DOCKER_MODE=success \
    FAKE_NODE_DOWNLOAD_BODY=node \
    FAKE_GO_DOWNLOAD_BODY=fake-go-tarball \
    FAKE_GH_DOWNLOAD_BODY=gh-deb \
    FAKE_CURL_LOG="$WORK/multica-download-unexecutable-require.curl.log" \
    FAKE_MULTICA_TARBALL="$WORK/multica-unexecutable.tar.gz"; then
    cat "$log" >&2
    echo "FAIL multica-download-unexecutable-require: require accepted unexecutable download" >&2
    exit 1
fi
for needle in 'noexec mount' 'dynamic loader or glibc too old' 'restricted sandbox' 'MULTICA_EXEC_CHECK'; do
    grep -Fq "$needle" "$log" || { cat "$log" >&2; echo "FAIL multica-download-unexecutable-require: error missing '${needle}'" >&2; exit 1; }
done
[ "$(SHA256 "$repo/offline/bin/multica")" = "$old_binary_sha" ] || { cat "$log" >&2; echo "FAIL multica-download-unexecutable-require: existing binary was modified" >&2; exit 1; }
[ "$(SHA256 "$repo/offline/bin/multica.version")" = "$old_stamp_sha" ] || { cat "$log" >&2; echo "FAIL multica-download-unexecutable-require: existing stamp was modified" >&2; exit 1; }
[ "$("$repo/offline/bin/multica" --version)" = "multica ${MULTICA_VERSION}" ] || { cat "$log" >&2; echo "FAIL multica-download-unexecutable-require: existing binary no longer runs" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS multica-download-unexecutable-require: require rejects unexecutable download on any host and preserves old files"

# 6b-10f. MULTICA_EXEC_CHECK is case-sensitive; any unknown value fails
#         immediately before touching the cached binary or downloading.
for invalid_exec_check in AUTO bogus; do
    repo="$WORK/multica-exec-check-invalid-$invalid_exec_check"
    make_repo "$repo"
    old_binary_sha="$(SHA256 "$repo/offline/bin/multica")"
    mkdir -p "$repo/.tmp"
    log="$WORK/multica-exec-check-invalid-$invalid_exec_check.log"
    if run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
        MULTICA_EXEC_CHECK="$invalid_exec_check" \
        FAKE_CURL_LOG="$WORK/multica-exec-check-invalid-$invalid_exec_check.curl.log" \
        FAKE_CURL_FAIL_ALL=1; then
        cat "$log" >&2
        echo "FAIL multica-exec-check-invalid: prepare accepted MULTICA_EXEC_CHECK=$invalid_exec_check" >&2
        exit 1
    fi
    grep -Fq "Invalid MULTICA_EXEC_CHECK=${invalid_exec_check}; expected auto, require, or skip" "$log" || {
        cat "$log" >&2
        echo "FAIL multica-exec-check-invalid: error missing for MULTICA_EXEC_CHECK=$invalid_exec_check" >&2
        exit 1
    }
    [ ! -e "$WORK/multica-exec-check-invalid-$invalid_exec_check.curl.log" ] || {
        cat "$WORK/multica-exec-check-invalid-$invalid_exec_check.curl.log" >&2
        echo "FAIL multica-exec-check-invalid: invalid value still invoked download" >&2
        exit 1
    }
    [ "$(SHA256 "$repo/offline/bin/multica")" = "$old_binary_sha" ] || {
        echo "FAIL multica-exec-check-invalid: cached binary changed for $invalid_exec_check" >&2
        exit 1
    }
    assert_no_asset_leftovers "$repo" || exit 1
done
echo "PASS multica-exec-check-invalid: case-sensitive values reject invalid input before work"

# 6c. Node archive download retries transient failures, then verifies and replaces.
#     The trusted digest is locked locally, so no SHA256SUMS request is made.
repo="$WORK/node-retry"
make_repo "$repo"
node_tar="$repo/offline/node/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz"
rm -f "$node_tar"
set_versions_digest "$repo" NODE_SHA256 "$node_good_sha"
mkdir -p "$repo/.tmp" "$WORK/node-retry-state"
log="$WORK/node-retry.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_CURL_LOG="$WORK/node-retry.curl.log" \
    FAKE_CURL_STATE_DIR="$WORK/node-retry-state" \
    FAKE_CURL_FAIL_MATCH="node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz" \
    FAKE_CURL_FAIL_TIMES=2 || {
    cat "$log" >&2
    echo "FAIL node-retry: prepare failed after transient errors" >&2
    exit 1
}
grep -q "retrying" "$log" || { cat "$log" >&2; echo "FAIL node-retry: retry warning missing" >&2; exit 1; }
grep -q "node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz" "$log" || { cat "$log" >&2; echo "FAIL node-retry: URL missing from warning" >&2; exit 1; }
grep -q -- '--connect-timeout' "$WORK/node-retry.curl.log" || { cat "$WORK/node-retry.curl.log" >&2; echo "FAIL node-retry: curl connect timeout missing" >&2; exit 1; }
grep -q -- '--speed-limit' "$WORK/node-retry.curl.log" || { cat "$WORK/node-retry.curl.log" >&2; echo "FAIL node-retry: curl low-speed limit missing" >&2; exit 1; }
grep -q -- '--speed-time' "$WORK/node-retry.curl.log" || { cat "$WORK/node-retry.curl.log" >&2; echo "FAIL node-retry: curl low-speed time missing" >&2; exit 1; }
if grep -q 'SHASUMS256.txt' "$WORK/node-retry.curl.log"; then
    cat "$WORK/node-retry.curl.log" >&2
    echo "FAIL node-retry: Node download fetched a checksum list despite the locked digest" >&2
    exit 1
fi
[ "$(cat "$node_tar")" = "new-node-tarball" ] || { cat "$log" >&2; echo "FAIL node-retry: verified tarball not installed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS node-retry: archive download retried and installed without checksum-list network"

# 6d. Node archive permanent failure preserves old cache, leaves no partial file
#     when there was no cache, and reports URL/proxy hint.
for mode in old none; do
    repo="$WORK/node-always-$mode"
    make_repo "$repo"
    node_tar="$repo/offline/node/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz"
    if [ "$mode" = old ]; then
        printf 'old-node-tarball\n' > "$node_tar"
    else
        rm -f "$node_tar"
    fi
    mkdir -p "$repo/.tmp" "$WORK/node-always-$mode-state"
    log="$WORK/node-always-$mode.log"
    failed=0
    if [ "$mode" = old ]; then
        run_prepare_force "$repo" "$log" TMPDIR="$repo/.tmp" \
            FAKE_CURL_STATE_DIR="$WORK/node-always-$mode-state" \
            FAKE_CURL_FAIL_MATCH="node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz" \
            FAKE_CURL_FAIL_ALWAYS=1 || failed=1
    else
        run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
            FAKE_CURL_STATE_DIR="$WORK/node-always-$mode-state" \
            FAKE_CURL_FAIL_MATCH="node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz" \
            FAKE_CURL_FAIL_ALWAYS=1 || failed=1
    fi
    if [ "$failed" = 0 ]; then
        cat "$log" >&2
        echo "FAIL node-always-$mode: prepare unexpectedly succeeded" >&2
        exit 1
    fi
    grep -q 'Could not download Node' "$log" || { cat "$log" >&2; echo "FAIL node-always-$mode: explicit download error missing" >&2; exit 1; }
    grep -q 'nodejs.org/dist' "$log" || { cat "$log" >&2; echo "FAIL node-always-$mode: fallback URL missing" >&2; exit 1; }
    grep -q 'network/proxy' "$log" || { cat "$log" >&2; echo "FAIL node-always-$mode: recovery hint missing" >&2; exit 1; }
    grep -q 'failed after 4 attempt(s)' "$log" || { cat "$log" >&2; echo "FAIL node-always-$mode: retry exhaustion message missing" >&2; exit 1; }
    if [ "$mode" = old ]; then
        [ "$(cat "$node_tar")" = "old-node-tarball" ] || { cat "$log" >&2; echo "FAIL node-always-old: old cache was overwritten" >&2; exit 1; }
    else
        [ ! -e "$node_tar" ] || { cat "$log" >&2; echo "FAIL node-always-none: partial tarball left at final path" >&2; exit 1; }
    fi
    assert_no_asset_leftovers "$repo" || exit 1
done
echo "PASS node-always: old cache preserved and no partial tarball"

# 6e. Node download returning content with the wrong checksum is rejected.
repo="$WORK/node-mismatch"
make_repo "$repo"
node_tar="$repo/offline/node/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz"
printf 'old-node-tarball\n' > "$node_tar"
set_versions_digest "$repo" NODE_SHA256 "$node_good_sha"
mkdir -p "$repo/.tmp" "$WORK/node-mismatch-state"
log="$WORK/node-mismatch.log"
if run_prepare_force "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_NODE_DOWNLOAD_BODY="tampered-node-tarball"; then
    cat "$log" >&2
    echo "FAIL node-mismatch: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Node tarball checksum mismatch' "$log" || { cat "$log" >&2; echo "FAIL node-mismatch: checksum error missing" >&2; exit 1; }
grep -q "$node_good_sha" "$log" || { cat "$log" >&2; echo "FAIL node-mismatch: expected checksum missing" >&2; exit 1; }
[ "$(cat "$node_tar")" = "old-node-tarball" ] || { cat "$log" >&2; echo "FAIL node-mismatch: old cache was overwritten" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS node-mismatch: checksum mismatch kept old cache and left no partial file"

# 6f. Every run re-validates the cached Node tarball and cached gh .deb locally.
repo="$WORK/node-cache-bad"
make_repo "$repo"
node_tar="$repo/offline/node/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz"
printf 'corrupt-node-cache\n' > "$node_tar"
corrupt_node_sha="$(SHA256 "$node_tar")"
good_node_sha="$(printf 'node\n' | sha256sum | awk '{print $1}')"
mkdir -p "$repo/.tmp"
log="$WORK/node-cache-bad.log"
if run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" FAKE_CURL_LOG="$WORK/node-cache-bad.curl.log"; then
    cat "$log" >&2
    echo "FAIL node-cache-bad: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Cached Node tarball checksum mismatch' "$log" || { cat "$log" >&2; echo "FAIL node-cache-bad: cached mismatch error missing" >&2; exit 1; }
grep -q "$good_node_sha" "$log" || { cat "$log" >&2; echo "FAIL node-cache-bad: expected checksum missing" >&2; exit 1; }
grep -q "$corrupt_node_sha" "$log" || { cat "$log" >&2; echo "FAIL node-cache-bad: actual checksum missing" >&2; exit 1; }
[ ! -e "$WORK/node-cache-bad.curl.log" ] || { cat "$WORK/node-cache-bad.curl.log" >&2; echo "FAIL node-cache-bad: cache validation used the network" >&2; exit 1; }
[ "$(cat "$node_tar")" = "corrupt-node-cache" ] || { cat "$log" >&2; echo "FAIL node-cache-bad: cached file was modified" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/gh-cache-bad"
make_repo "$repo"
gh_deb="$repo/offline/gh/gh_${GH_VERSION}_linux_${GH_ARCH}.deb"
printf 'corrupt-gh-cache\n' > "$gh_deb"
corrupt_gh_sha="$(SHA256 "$gh_deb")"
good_gh_sha="$(printf 'gh-deb\n' | sha256sum | awk '{print $1}')"
mkdir -p "$repo/.tmp"
log="$WORK/gh-cache-bad.log"
if run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" FAKE_CURL_LOG="$WORK/gh-cache-bad.curl.log"; then
    cat "$log" >&2
    echo "FAIL gh-cache-bad: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Cached gh \.deb checksum mismatch' "$log" || { cat "$log" >&2; echo "FAIL gh-cache-bad: cached mismatch error missing" >&2; exit 1; }
grep -q "$good_gh_sha" "$log" || { cat "$log" >&2; echo "FAIL gh-cache-bad: expected checksum missing" >&2; exit 1; }
grep -q "$corrupt_gh_sha" "$log" || { cat "$log" >&2; echo "FAIL gh-cache-bad: actual checksum missing" >&2; exit 1; }
[ ! -e "$WORK/gh-cache-bad.curl.log" ] || { cat "$WORK/gh-cache-bad.curl.log" >&2; echo "FAIL gh-cache-bad: cache validation used the network" >&2; exit 1; }
[ "$(cat "$gh_deb")" = "corrupt-gh-cache" ] || { cat "$log" >&2; echo "FAIL gh-cache-bad: cached file was modified" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS cache-validation: cached Node tarball and gh .deb verified locally on every run"

# 6g. A custom GH_VERSION without a trusted digest must fetch the official
#     checksum list; failure there is explicit and preserves the old cache.
repo="$WORK/gh-checksum-fail"
make_repo "$repo"
gh_default="$GH_VERSION"
gh_deb="$repo/offline/gh/gh_${gh_default}_linux_${GH_ARCH}.deb"
gh_new_version="2.999.0"
mkdir -p "$repo/.tmp" "$WORK/gh-checksum-state"
log="$WORK/gh-checksum-fail.log"
if run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" GH_VERSION="$gh_new_version" \
    FAKE_CURL_STATE_DIR="$WORK/gh-checksum-state" \
    FAKE_CURL_FAIL_MATCH="gh_${gh_new_version}_checksums.txt" FAKE_CURL_FAIL_ALWAYS=1; then
    cat "$log" >&2
    echo "FAIL gh-checksum-fail: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Could not obtain the gh .* checksum list' "$log" || { cat "$log" >&2; echo "FAIL gh-checksum-fail: explicit error missing" >&2; exit 1; }
grep -q "gh_${gh_new_version}_checksums.txt" "$log" || { cat "$log" >&2; echo "FAIL gh-checksum-fail: checksum URL missing" >&2; exit 1; }
grep -q 'GH_VERSION' "$log" || { cat "$log" >&2; echo "FAIL gh-checksum-fail: GH_VERSION hint missing" >&2; exit 1; }
grep -q 'after retries' "$log" || { cat "$log" >&2; echo "FAIL gh-checksum-fail: explicit retry failure missing" >&2; exit 1; }
[ "$(cat "$gh_deb")" = "gh-deb" ] || { cat "$log" >&2; echo "FAIL gh-checksum-fail: old gh cache changed" >&2; exit 1; }
[ ! -e "$repo/offline/gh/gh_${gh_new_version}_linux_${GH_ARCH}.deb" ] || { cat "$log" >&2; echo "FAIL gh-checksum-fail: partial new gh .deb left behind" >&2; exit 1; }
[ ! -e "$repo/offline/gh/.gh-${gh_new_version}-linux-${GH_ARCH}.sha256" ] || { cat "$log" >&2; echo "FAIL gh-checksum-fail: digest saved without verification" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS checksum-list-failure: explicit errors and cached files preserved"

# 6h. Custom gh download: first fetch official list, verify, save digest bound
#     to version+arch, retry transient errors, then reuse offline. A mismatch
#     leaves no target file, no digest, and preserves older cached .deb files.
repo="$WORK/gh-retry"
make_repo "$repo"
gh_new_body_sha="$(printf 'new-gh-deb\n' | sha256sum | awk '{print $1}')"
mkdir -p "$repo/.tmp" "$WORK/gh-retry-state"
log="$WORK/gh-retry.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" GH_VERSION="$gh_new_version" \
    FAKE_GH_SHA="$gh_new_body_sha" FAKE_CURL_STATE_DIR="$WORK/gh-retry-state" \
    FAKE_CURL_LOG="$WORK/gh-retry.curl.log" \
    FAKE_CURL_FAIL_MATCH="gh_${gh_new_version}_linux_${GH_ARCH}.deb" FAKE_CURL_FAIL_TIMES=2 || {
    cat "$log" >&2
    echo "FAIL gh-retry: prepare failed after transient errors" >&2
    exit 1
}
grep -q 'retrying' "$log" || { cat "$log" >&2; echo "FAIL gh-retry: retry warning missing" >&2; exit 1; }
grep -q "gh_${gh_new_version}_linux_${GH_ARCH}.deb" "$log" || { cat "$log" >&2; echo "FAIL gh-retry: URL missing from warning" >&2; exit 1; }
grep -q -- '--speed-limit' "$WORK/gh-retry.curl.log" || { cat "$WORK/gh-retry.curl.log" >&2; echo "FAIL gh-retry: curl low-speed limit missing" >&2; exit 1; }
[ "$(cat "$repo/offline/gh/gh_${gh_new_version}_linux_${GH_ARCH}.deb")" = "new-gh-deb" ] || { cat "$log" >&2; echo "FAIL gh-retry: verified .deb not installed" >&2; exit 1; }
gh_digest_file="$repo/offline/gh/.gh-${gh_new_version}-linux-${GH_ARCH}.sha256"
[ -f "$gh_digest_file" ] || { cat "$log" >&2; echo "FAIL gh-retry: checksum digest not saved" >&2; exit 1; }
grep -q "$gh_new_body_sha" "$gh_digest_file" || { cat "$gh_digest_file" >&2; echo "FAIL gh-retry: saved digest missing expected hash" >&2; exit 1; }
grep -q "gh_${gh_new_version}_linux_${GH_ARCH}.deb" "$gh_digest_file" || { cat "$gh_digest_file" >&2; echo "FAIL gh-retry: saved digest not bound to filename" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
log2="$WORK/gh-retry-offline.log"
run_prepare "$repo" "$log2" TMPDIR="$repo/.tmp" GH_VERSION="$gh_new_version" \
    FAKE_CURL_LOG="$WORK/gh-retry-offline.curl.log" FAKE_CURL_FAIL_ALL=1 || {
    cat "$log2" >&2
    echo "FAIL gh-retry: offline second run with saved digest failed" >&2
    exit 1
}
[ ! -e "$WORK/gh-retry-offline.curl.log" ] || { cat "$WORK/gh-retry-offline.curl.log" >&2; echo "FAIL gh-retry: saved digest run used the network" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/gh-mismatch"
make_repo "$repo"
gh_old="$repo/offline/gh/gh_${gh_default}_linux_${GH_ARCH}.deb"
mkdir -p "$repo/.tmp"
log="$WORK/gh-mismatch.log"
if run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" GH_VERSION="$gh_new_version" \
    FAKE_GH_SHA="$gh_new_body_sha" FAKE_GH_DOWNLOAD_BODY="tampered-gh-deb"; then
    cat "$log" >&2
    echo "FAIL gh-mismatch: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'gh \.deb checksum mismatch' "$log" || { cat "$log" >&2; echo "FAIL gh-mismatch: checksum error missing" >&2; exit 1; }
grep -q "$gh_new_body_sha" "$log" || { cat "$log" >&2; echo "FAIL gh-mismatch: expected checksum missing" >&2; exit 1; }
[ ! -e "$repo/offline/gh/gh_${gh_new_version}_linux_${GH_ARCH}.deb" ] || { cat "$log" >&2; echo "FAIL gh-mismatch: partial .deb left at final path" >&2; exit 1; }
[ ! -e "$repo/offline/gh/.gh-${gh_new_version}-linux-${GH_ARCH}.sha256" ] || { cat "$log" >&2; echo "FAIL gh-mismatch: digest saved for rejected download" >&2; exit 1; }
[ "$(cat "$gh_old")" = "gh-deb" ] || { cat "$log" >&2; echo "FAIL gh-mismatch: older cached .deb was removed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS gh-network: download retried, digest saved atomically, mismatch rejected, cache preserved"

# 6i. Explicit GH_SHA256 covers a custom version offline and backfills a missing
#     version/arch digest for an old cache.
repo="$WORK/gh-explicit"
make_repo "$repo"
mkdir -p "$repo/.tmp"
printf 'new-gh-deb\n' > "$repo/offline/gh/gh_${gh_new_version}_linux_${GH_ARCH}.deb"
gh_explicit_digest="$repo/offline/gh/.gh-${gh_new_version}-linux-${GH_ARCH}.sha256"
rm -f "$gh_explicit_digest"
log="$WORK/gh-explicit.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" GH_VERSION="$gh_new_version" \
    GH_SHA256="$gh_new_body_sha" FAKE_CURL_LOG="$WORK/gh-explicit.curl.log" FAKE_CURL_FAIL_ALL=1 || {
    cat "$log" >&2
    echo "FAIL gh-explicit: explicit digest cache hit failed offline" >&2
    exit 1
}
[ ! -e "$WORK/gh-explicit.curl.log" ] || { cat "$WORK/gh-explicit.curl.log" >&2; echo "FAIL gh-explicit: explicit digest run used the network" >&2; exit 1; }
[ -f "$gh_explicit_digest" ] || { cat "$log" >&2; echo "FAIL gh-explicit: digest file not backfilled" >&2; exit 1; }
grep -q "$gh_new_body_sha" "$gh_explicit_digest" || { cat "$gh_explicit_digest" >&2; echo "FAIL gh-explicit: backfilled digest missing expected hash" >&2; exit 1; }
grep -q "gh_${gh_new_version}_linux_${GH_ARCH}.deb" "$gh_explicit_digest" || { cat "$gh_explicit_digest" >&2; echo "FAIL gh-explicit: backfilled digest not bound to filename" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS gh-explicit: explicit digest validated offline and backfilled cache digest"

repo="$WORK/gh-custom-backfill"
make_repo "$repo"
mkdir -p "$repo/.tmp"
printf 'new-gh-deb\n' > "$repo/offline/gh/gh_${gh_new_version}_linux_${GH_ARCH}.deb"
gh_custom_digest="$repo/offline/gh/.gh-${gh_new_version}-linux-${GH_ARCH}.sha256"
rm -f "$gh_custom_digest"
log="$WORK/gh-custom-backfill.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" GH_VERSION="$gh_new_version" \
    FAKE_GH_SHA="$gh_new_body_sha" FAKE_CURL_LOG="$WORK/gh-custom-backfill.curl.log" || {
    cat "$log" >&2
    echo "FAIL gh-custom-backfill: cached custom version failed checksum-list validation" >&2
    exit 1
}
grep -q "gh_${gh_new_version}_checksums.txt" "$WORK/gh-custom-backfill.curl.log" || { cat "$WORK/gh-custom-backfill.curl.log" >&2; echo "FAIL gh-custom-backfill: official checksum list not fetched" >&2; exit 1; }
if grep -q "gh_${gh_new_version}_linux_${GH_ARCH}.deb" "$WORK/gh-custom-backfill.curl.log"; then
    cat "$WORK/gh-custom-backfill.curl.log" >&2
    echo "FAIL gh-custom-backfill: verified cached .deb was downloaded again" >&2
    exit 1
fi
[ -f "$gh_custom_digest" ] || { cat "$log" >&2; echo "FAIL gh-custom-backfill: verified cache digest not saved" >&2; exit 1; }
grep -q "$gh_new_body_sha" "$gh_custom_digest" || { echo "FAIL gh-custom-backfill: saved digest mismatch" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
log2="$WORK/gh-custom-backfill-offline.log"
run_prepare "$repo" "$log2" TMPDIR="$repo/.tmp" GH_VERSION="$gh_new_version" \
    FAKE_CURL_LOG="$WORK/gh-custom-backfill-offline.curl.log" FAKE_CURL_FAIL_ALL=1 || {
    cat "$log2" >&2
    echo "FAIL gh-custom-backfill: offline run after backfill failed" >&2
    exit 1
}
[ ! -e "$WORK/gh-custom-backfill-offline.curl.log" ] || { cat "$WORK/gh-custom-backfill-offline.curl.log" >&2; echo "FAIL gh-custom-backfill: backfilled digest still needed network" >&2; exit 1; }

repo="$WORK/gh-invalid-digest"
make_repo "$repo"
mkdir -p "$repo/.tmp"
log="$WORK/gh-invalid-digest.log"
if run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" GH_VERSION="$gh_new_version" \
    GH_SHA256="not-a-sha256" FAKE_CURL_LOG="$WORK/gh-invalid-digest.curl.log" FAKE_CURL_FAIL_ALL=1; then
    cat "$log" >&2
    echo "FAIL gh-invalid-digest: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'GH_SHA256 must be a 64-character' "$log" || { cat "$log" >&2; echo "FAIL gh-invalid-digest: explicit digest validation message missing" >&2; exit 1; }
[ ! -e "$WORK/gh-invalid-digest.curl.log" ] || { cat "$WORK/gh-invalid-digest.curl.log" >&2; echo "FAIL gh-invalid-digest: invalid digest still hit network" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS gh-custom-backfill: missing custom digest validated via official list then offline"

# 6i-2. gh rollback backups and move-back verification. A forced custom-version
#       download overwrites an existing .deb and digest while keeping backups
#       outside the auto-cleaned staging directory.
gh_force_version="2.999.0"
GH_FORCE_NEW_SHA="$(printf 'new-gh-deb\n' | sha256sum | awk '{print $1}')"
GH_FORCE_OLD_SHA="$(printf 'old-gh-deb\n' | sha256sum | awk '{print $1}')"
make_gh_force_repo() {
    local root="$1"
    make_repo "$root"
    mkdir -p "$root/.tmp"
    printf 'old-gh-deb\n' > "$root/offline/gh/gh_${gh_force_version}_linux_${GH_ARCH}.deb"
    printf '%s  %s\n' "$GH_FORCE_OLD_SHA" "gh_${gh_force_version}_linux_${GH_ARCH}.deb" \
        > "$root/offline/gh/.gh-${gh_force_version}-linux-${GH_ARCH}.sha256"
    gh_force_deb="$root/offline/gh/gh_${gh_force_version}_linux_${GH_ARCH}.deb"
    gh_force_digest="$root/offline/gh/.gh-${gh_force_version}-linux-${GH_ARCH}.sha256"
}
run_force_gh_prepare() {
    local root="$1" logfile="$2"
    shift 2
    run_prepare_force "$root" "$logfile" TMPDIR="$root/.tmp" \
        GH_VERSION="$gh_force_version" GH_SHA256="$GH_FORCE_NEW_SHA" \
        FAKE_MULTICA_TARBALL="$WORK/multica-test.tar.gz" \
        FAKE_DOCKER_MODE=success \
        FAKE_NODE_DOWNLOAD_BODY=node \
        FAKE_GO_DOWNLOAD_BODY=fake-go-tarball \
        FAKE_GH_DOWNLOAD_BODY=new-gh-deb \
        "$@"
}

repo="$WORK/gh-force-success"
make_gh_force_repo "$repo"
log="$WORK/gh-force-success.log"
run_force_gh_prepare "$repo" "$log" || {
    cat "$log" >&2
    echo "FAIL gh-force-success: forced prepare failed" >&2
    exit 1
}
gh_force_deb="$repo/offline/gh/gh_${gh_force_version}_linux_${GH_ARCH}.deb"
gh_force_digest="$repo/offline/gh/.gh-${gh_force_version}-linux-${GH_ARCH}.sha256"
[ "$(cat "$gh_force_deb")" = "new-gh-deb" ] || { cat "$log" >&2; echo "FAIL gh-force-success: new gh .deb not installed" >&2; exit 1; }
grep -q "$GH_FORCE_NEW_SHA" "$gh_force_digest" || { cat "$log" >&2; echo "FAIL gh-force-success: new gh digest not installed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/gh-backup-deb-fail"
make_gh_force_repo "$repo"
log="$WORK/gh-backup-deb-fail.log"
if run_force_gh_prepare "$repo" "$log" FAKE_MV_FAIL_GH_BACKUP=1; then
    cat "$log" >&2
    echo "FAIL gh-backup-deb-fail: forced prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Could not move the existing gh \.deb aside' "$log" || { cat "$log" >&2; echo "FAIL gh-backup-deb-fail: explicit backup error missing" >&2; exit 1; }
[ "$(cat "$gh_force_deb")" = "old-gh-deb" ] || { cat "$log" >&2; echo "FAIL gh-backup-deb-fail: old gh .deb changed" >&2; exit 1; }
grep -q "$GH_FORCE_OLD_SHA" "$gh_force_digest" || { cat "$log" >&2; echo "FAIL gh-backup-deb-fail: old digest changed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/gh-digest-backup-fail"
make_gh_force_repo "$repo"
log="$WORK/gh-digest-backup-fail.log"
if run_force_gh_prepare "$repo" "$log" FAKE_CP_FAIL_GH_DIGEST=1; then
    cat "$log" >&2
    echo "FAIL gh-digest-backup-fail: forced prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Could not back up the existing gh checksum digest; keeping the existing gh cache' "$log" || { cat "$log" >&2; echo "FAIL gh-digest-backup-fail: explicit digest backup error missing" >&2; exit 1; }
[ "$(cat "$gh_force_deb")" = "old-gh-deb" ] || { cat "$log" >&2; echo "FAIL gh-digest-backup-fail: old gh .deb not restored" >&2; exit 1; }
grep -q "$GH_FORCE_OLD_SHA" "$gh_force_digest" || { cat "$log" >&2; echo "FAIL gh-digest-backup-fail: old digest changed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/gh-digest-backup-restore-fail"
make_gh_force_repo "$repo"
log="$WORK/gh-digest-backup-restore-fail.log"
if run_force_gh_prepare "$repo" "$log" FAKE_CP_FAIL_GH_DIGEST=1 FAKE_MV_FAIL_GH_RESTORE=1; then
    cat "$log" >&2
    echo "FAIL gh-digest-backup-restore-fail: forced prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'could not restore the previous gh \.deb' "$log" || { cat "$log" >&2; echo "FAIL gh-digest-backup-restore-fail: restore error not reported" >&2; exit 1; }
backup_path="$(sed -n 's/.*backup location: *\(.*gh-previous-deb[^ ]*\).*/\1/p' "$log" | head -n 1)"
if [ -z "$backup_path" ] || [ "$(cat "$backup_path")" != "old-gh-deb" ]; then
    cat "$log" >&2
    echo "FAIL gh-digest-backup-restore-fail: old gh .deb backup not reported or lost" >&2
    exit 1
fi
[ ! -e "$gh_force_deb" ] || { cat "$log" >&2; echo "FAIL gh-digest-backup-restore-fail: failed final deb still present" >&2; exit 1; }
[ -z "$(find "$repo/offline" -maxdepth 1 -name '.prepare-stage.*' -print)" ] || { echo "FAIL gh-digest-backup-restore-fail: staging directory left behind" >&2; exit 1; }

repo="$WORK/gh-digest-backup-restore-noop"
make_gh_force_repo "$repo"
log="$WORK/gh-digest-backup-restore-noop.log"
if run_force_gh_prepare "$repo" "$log" FAKE_CP_FAIL_GH_DIGEST=1 FAKE_MV_NOOP_GH_RESTORE=1; then
    cat "$log" >&2
    echo "FAIL gh-digest-backup-restore-noop: forced prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'restore verification failed for gh \.deb' "$log" || { cat "$log" >&2; echo "FAIL gh-digest-backup-restore-noop: restore verification message missing" >&2; exit 1; }
backup_path="$(sed -n 's/.*backup location: *\(.*gh-previous-deb[^ ]*\).*/\1/p' "$log" | head -n 1)"
if [ -z "$backup_path" ] || [ "$(cat "$backup_path")" != "old-gh-deb" ]; then
    cat "$log" >&2
    echo "FAIL gh-digest-backup-restore-noop: backup lost after no-op restore" >&2
    exit 1
fi

repo="$WORK/gh-install-fail"
make_gh_force_repo "$repo"
log="$WORK/gh-install-fail.log"
if run_force_gh_prepare "$repo" "$log" FAKE_MV_FAIL_GH_INSTALL=1 FAKE_MV_LEFTOVER_GH_INSTALL=1; then
    cat "$log" >&2
    echo "FAIL gh-install-fail: forced prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Could not install the verified gh \.deb at .*; restored the previous gh cache' "$log" || { cat "$log" >&2; echo "FAIL gh-install-fail: restore message missing" >&2; exit 1; }
[ "$(cat "$gh_force_deb")" = "old-gh-deb" ] || { cat "$log" >&2; echo "FAIL gh-install-fail: old gh .deb not restored after removing leftover" >&2; exit 1; }
grep -q "$GH_FORCE_OLD_SHA" "$gh_force_digest" || { cat "$log" >&2; echo "FAIL gh-install-fail: old digest changed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/gh-install-cleanup-fail"
make_gh_force_repo "$repo"
log="$WORK/gh-install-cleanup-fail.log"
if run_force_gh_prepare "$repo" "$log" FAKE_MV_FAIL_GH_INSTALL=1 FAKE_MV_LEFTOVER_GH_INSTALL=1 FAKE_RM_FAIL_GH_DEB=1; then
    cat "$log" >&2
    echo "FAIL gh-install-cleanup-fail: forced prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'could not clear failed gh \.deb' "$log" || { cat "$log" >&2; echo "FAIL gh-install-cleanup-fail: cleanup error missing" >&2; exit 1; }
backup_path="$(sed -n 's/.*backup location: *\(.*gh-previous-deb[^ ]*\).*/\1/p' "$log" | head -n 1)"
if [ -z "$backup_path" ] || [ "$(cat "$backup_path")" != "old-gh-deb" ]; then
    cat "$log" >&2
    echo "FAIL gh-install-cleanup-fail: backup not reported or lost after cleanup failure" >&2
    exit 1
fi

repo="$WORK/gh-install-restore-fail"
make_gh_force_repo "$repo"
log="$WORK/gh-install-restore-fail.log"
if run_force_gh_prepare "$repo" "$log" FAKE_MV_FAIL_GH_INSTALL=1 FAKE_MV_LEFTOVER_GH_INSTALL=1 FAKE_MV_FAIL_GH_RESTORE=1; then
    cat "$log" >&2
    echo "FAIL gh-install-restore-fail: forced prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'could not restore the previous gh \.deb' "$log" || { cat "$log" >&2; echo "FAIL gh-install-restore-fail: restore error missing" >&2; exit 1; }
backup_path="$(sed -n 's/.*backup location: *\(.*gh-previous-deb[^ ]*\).*/\1/p' "$log" | head -n 1)"
if [ -z "$backup_path" ] || [ "$(cat "$backup_path")" != "old-gh-deb" ]; then
    cat "$log" >&2
    echo "FAIL gh-install-restore-fail: backup not reported or lost" >&2
    exit 1
fi
[ -z "$(find "$repo/offline" -maxdepth 1 -name '.prepare-stage.*' -print)" ] || { echo "FAIL gh-install-restore-fail: staging directory left behind" >&2; exit 1; }

repo="$WORK/gh-digest-install-fail"
make_gh_force_repo "$repo"
log="$WORK/gh-digest-install-fail.log"
if run_force_gh_prepare "$repo" "$log" FAKE_MV_FAIL_GH_DIGEST=1; then
    cat "$log" >&2
    echo "FAIL gh-digest-install-fail: forced prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Could not atomically save the gh checksum digest at .*; restored the previous gh cache' "$log" || { cat "$log" >&2; echo "FAIL gh-digest-install-fail: digest restore message missing" >&2; exit 1; }
[ "$(cat "$gh_force_deb")" = "old-gh-deb" ] || { cat "$log" >&2; echo "FAIL gh-digest-install-fail: old gh .deb not restored" >&2; exit 1; }
grep -q "$GH_FORCE_OLD_SHA" "$gh_force_digest" || { cat "$log" >&2; echo "FAIL gh-digest-install-fail: old digest not restored" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/gh-digest-install-noop"
make_gh_force_repo "$repo"
log="$WORK/gh-digest-install-noop.log"
if run_force_gh_prepare "$repo" "$log" FAKE_MV_NOOP_GH_DIGEST=1; then
    cat "$log" >&2
    echo "FAIL gh-digest-install-noop: forced prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Could not atomically save the gh checksum digest' "$log" || { cat "$log" >&2; echo "FAIL gh-digest-install-noop: silent no-op digest install not detected" >&2; exit 1; }
[ "$(cat "$gh_force_deb")" = "old-gh-deb" ] || { cat "$log" >&2; echo "FAIL gh-digest-install-noop: old gh .deb not restored" >&2; exit 1; }
grep -q "$GH_FORCE_OLD_SHA" "$gh_force_digest" || { cat "$log" >&2; echo "FAIL gh-digest-install-noop: old digest not restored" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/gh-digest-restore-fail"
make_gh_force_repo "$repo"
log="$WORK/gh-digest-restore-fail.log"
if run_force_gh_prepare "$repo" "$log" FAKE_MV_FAIL_GH_DIGEST=1 FAKE_MV_FAIL_GH_DIGEST_RESTORE=1; then
    cat "$log" >&2
    echo "FAIL gh-digest-restore-fail: forced prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'could not restore the previous digest' "$log" || { cat "$log" >&2; echo "FAIL gh-digest-restore-fail: digest restore error missing" >&2; exit 1; }
backup_path="$(sed -n 's/.*backup location: *\(.*gh-previous-digest[^ ]*\).*/\1/p' "$log" | head -n 1)"
if [ -z "$backup_path" ] || ! grep -q "$GH_FORCE_OLD_SHA" "$backup_path"; then
    cat "$log" >&2
    echo "FAIL gh-digest-restore-fail: digest backup not reported or lost" >&2
    exit 1
fi
[ "$(cat "$gh_force_deb")" = "old-gh-deb" ] || { cat "$log" >&2; echo "FAIL gh-digest-restore-fail: old gh .deb not restored" >&2; exit 1; }
[ -z "$(find "$repo/offline" -maxdepth 1 -name '.prepare-stage.*' -print)" ] || { echo "FAIL gh-digest-restore-fail: staging directory left behind" >&2; exit 1; }

repo="$WORK/gh-digest-deb-restore-fail"
make_gh_force_repo "$repo"
log="$WORK/gh-digest-deb-restore-fail.log"
if run_force_gh_prepare "$repo" "$log" FAKE_MV_FAIL_GH_DIGEST=1 FAKE_MV_FAIL_GH_RESTORE=1; then
    cat "$log" >&2
    echo "FAIL gh-digest-deb-restore-fail: forced prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'could not restore the previous gh \.deb' "$log" || { cat "$log" >&2; echo "FAIL gh-digest-deb-restore-fail: deb restore error missing" >&2; exit 1; }
backup_path="$(sed -n 's/.*backup location: *\(.*gh-previous-deb[^ ]*\).*/\1/p' "$log" | head -n 1)"
if [ -z "$backup_path" ] || [ "$(cat "$backup_path")" != "old-gh-deb" ]; then
    cat "$log" >&2
    echo "FAIL gh-digest-deb-restore-fail: deb backup not reported or lost" >&2
    exit 1
fi
grep -q "$GH_FORCE_OLD_SHA" "$gh_force_digest" || { cat "$log" >&2; echo "FAIL gh-digest-deb-restore-fail: old digest not restored" >&2; exit 1; }
repo="$WORK/gh-backup-deb-noop"
make_gh_force_repo "$repo"
log="$WORK/gh-backup-deb-noop.log"
if run_force_gh_prepare "$repo" "$log" FAKE_MV_NOOP_GH_BACKUP=1; then
    cat "$log" >&2
    echo "FAIL gh-backup-deb-noop: forced prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Could not move the existing gh \.deb aside; keeping the existing gh cache' "$log" || { cat "$log" >&2; echo "FAIL gh-backup-deb-noop: silent backup no-op not detected" >&2; exit 1; }
[ "$(cat "$gh_force_deb")" = "old-gh-deb" ] || { cat "$log" >&2; echo "FAIL gh-backup-deb-noop: old gh .deb changed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/gh-digest-backup-noop"
make_gh_force_repo "$repo"
log="$WORK/gh-digest-backup-noop.log"
if run_force_gh_prepare "$repo" "$log" FAKE_CP_NOOP_GH_DIGEST=1; then
    cat "$log" >&2
    echo "FAIL gh-digest-backup-noop: forced prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Could not back up the existing gh checksum digest; keeping the existing gh cache' "$log" || { cat "$log" >&2; echo "FAIL gh-digest-backup-noop: silent digest backup no-op not detected" >&2; exit 1; }
[ "$(cat "$gh_force_deb")" = "old-gh-deb" ] || { cat "$log" >&2; echo "FAIL gh-digest-backup-noop: old gh .deb not restored" >&2; exit 1; }
grep -q "$GH_FORCE_OLD_SHA" "$gh_force_digest" || { cat "$log" >&2; echo "FAIL gh-digest-backup-noop: old digest changed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/gh-install-noop"
make_gh_force_repo "$repo"
log="$WORK/gh-install-noop.log"
if run_force_gh_prepare "$repo" "$log" FAKE_MV_NOOP_GH_INSTALL=1; then
    cat "$log" >&2
    echo "FAIL gh-install-noop: forced prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Could not install the verified gh \.deb at .*; restored the previous gh cache' "$log" || { cat "$log" >&2; echo "FAIL gh-install-noop: silent install no-op not detected" >&2; exit 1; }
[ "$(cat "$gh_force_deb")" = "old-gh-deb" ] || { cat "$log" >&2; echo "FAIL gh-install-noop: old gh .deb not restored" >&2; exit 1; }
grep -q "$GH_FORCE_OLD_SHA" "$gh_force_digest" || { cat "$log" >&2; echo "FAIL gh-install-noop: old digest changed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/gh-digest-install-no-old"
make_gh_force_repo "$repo"
rm -f "$gh_force_digest"
log="$WORK/gh-digest-install-no-old.log"
if run_force_gh_prepare "$repo" "$log" FAKE_MV_FAIL_GH_DIGEST=1; then
    cat "$log" >&2
    echo "FAIL gh-digest-install-no-old: forced prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Could not atomically save the gh checksum digest at .*; restored the previous gh cache' "$log" || { cat "$log" >&2; echo "FAIL gh-digest-install-no-old: restore message missing" >&2; exit 1; }
[ "$(cat "$gh_force_deb")" = "old-gh-deb" ] || { cat "$log" >&2; echo "FAIL gh-digest-install-no-old: old gh .deb not restored" >&2; exit 1; }
[ ! -e "$gh_force_digest" ] || { cat "$log" >&2; echo "FAIL gh-digest-install-no-old: partial digest left behind" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/gh-install-fresh-fail"
make_gh_force_repo "$repo"
rm -f "$gh_force_deb" "$gh_force_digest"
log="$WORK/gh-install-fresh-fail.log"
if run_force_gh_prepare "$repo" "$log" FAKE_MV_FAIL_GH_INSTALL=1 FAKE_MV_LEFTOVER_GH_INSTALL=1; then
    cat "$log" >&2
    echo "FAIL gh-install-fresh-fail: forced prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Could not install the verified gh \.deb at' "$log" || { cat "$log" >&2; echo "FAIL gh-install-fresh-fail: install error missing" >&2; exit 1; }
[ ! -e "$gh_force_deb" ] || { cat "$log" >&2; echo "FAIL gh-install-fresh-fail: partial new gh .deb left at final path" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/gh-install-fresh-cleanup-fail"
make_gh_force_repo "$repo"
rm -f "$gh_force_deb" "$gh_force_digest"
log="$WORK/gh-install-fresh-cleanup-fail.log"
if run_force_gh_prepare "$repo" "$log" FAKE_MV_FAIL_GH_INSTALL=1 FAKE_MV_LEFTOVER_GH_INSTALL=1 FAKE_RM_FAIL_GH_DEB=1; then
    cat "$log" >&2
    echo "FAIL gh-install-fresh-cleanup-fail: forced prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'could not clear the failed file' "$log" || { cat "$log" >&2; echo "FAIL gh-install-fresh-cleanup-fail: fresh cleanup error missing" >&2; exit 1; }
[ -f "$gh_force_deb" ] || { cat "$log" >&2; echo "FAIL gh-install-fresh-cleanup-fail: expected simulated leftover at final path" >&2; exit 1; }
[ -z "$(find "$repo/offline" -maxdepth 1 -name '.prepare-stage.*' -print)" ] || { echo "FAIL gh-install-fresh-cleanup-fail: staging directory left behind" >&2; exit 1; }
echo "PASS gh-rollback: backup failures, install failures and restore verification preserve recoverable backups"

# 6j. Offline cache hit: all validated caches succeed with network disabled,
#     and a locked default gh cache missing its digest backfills it locally.
repo="$WORK/offline-cache"
make_repo "$repo"
mkdir -p "$repo/.tmp"
rm -f "$repo/offline/gh/.gh-${GH_VERSION}-linux-${GH_ARCH}.sha256"
before_node="$(SHA256 "$repo/offline/node/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz")"
before_gh="$(SHA256 "$repo/offline/gh/gh_${GH_VERSION}_linux_${GH_ARCH}.deb")"
before_debs="$(cat "$repo/offline/debs/.packages.sha256")"
log="$WORK/offline-cache.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_CURL_LOG="$WORK/offline-cache.curl.log" FAKE_CURL_FAIL_ALL=1 \
    FAKE_DOCKER_LOG="$WORK/offline-cache.docker.log" || {
    cat "$log" >&2
    echo "FAIL offline-cache: prepare failed with network disabled" >&2
    exit 1
}
[ ! -e "$WORK/offline-cache.curl.log" ] || { cat "$WORK/offline-cache.curl.log" >&2; echo "FAIL offline-cache: cache hit invoked curl" >&2; exit 1; }
if [ -f "$WORK/offline-cache.docker.log" ] && grep -q '^docker run' "$WORK/offline-cache.docker.log"; then
    cat "$WORK/offline-cache.docker.log" >&2
    echo "FAIL offline-cache: cache hit invoked a container" >&2
    exit 1
fi
[ "$(SHA256 "$repo/offline/node/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz")" = "$before_node" ] || { echo "FAIL offline-cache: Node cache changed" >&2; exit 1; }
[ "$(SHA256 "$repo/offline/gh/gh_${GH_VERSION}_linux_${GH_ARCH}.deb")" = "$before_gh" ] || { echo "FAIL offline-cache: gh cache changed" >&2; exit 1; }
[ "$(cat "$repo/offline/debs/.packages.sha256")" = "$before_debs" ] || { echo "FAIL offline-cache: apt stamp changed" >&2; exit 1; }
[ -f "$repo/offline/gh/.gh-${GH_VERSION}-linux-${GH_ARCH}.sha256" ] || { cat "$log" >&2; echo "FAIL offline-cache: locked gh cache digest not backfilled" >&2; exit 1; }
grep -q "$before_gh" "$repo/offline/gh/.gh-${GH_VERSION}-linux-${GH_ARCH}.sha256" || { echo "FAIL offline-cache: backfilled locked gh digest wrong" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
grep -qx "NODE_VERSION='${NODE_VERSION}'" "$repo/offline/build-inputs/node.env" || { cat "$log" >&2; echo "FAIL offline-cache: Node build input version missing" >&2; exit 1; }
grep -qx "NODE_ARCH='${NODE_ARCH}'" "$repo/offline/build-inputs/node.env" || { cat "$log" >&2; echo "FAIL offline-cache: Node build input arch missing" >&2; exit 1; }
grep -qx "NODE_TARBALL='node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz'" "$repo/offline/build-inputs/node.env" || { cat "$log" >&2; echo "FAIL offline-cache: Node build input tarball missing" >&2; exit 1; }
grep -qx "GO_VERSION='${GO_VERSION}'" "$repo/offline/build-inputs/go.env" || { cat "$log" >&2; echo "FAIL offline-cache: Go build input version missing" >&2; exit 1; }
grep -qx "GO_ARCH='${GO_ARCH}'" "$repo/offline/build-inputs/go.env" || { cat "$log" >&2; echo "FAIL offline-cache: Go build input arch missing" >&2; exit 1; }
grep -qx "GO_TARBALL='go${GO_VERSION}.linux-${GO_ARCH}.tar.gz'" "$repo/offline/build-inputs/go.env" || { cat "$log" >&2; echo "FAIL offline-cache: Go build input tarball missing" >&2; exit 1; }
echo "PASS offline-cache: cache hit succeeds without network and backfills gh digest"

# 6j-1. Legacy root-level Node tarball is verified and moved into offline/node/,
#       and stale toolchain tarballs are removed after the current ones verify.
repo="$WORK/node-legacy"
make_repo "$repo"
mv "$repo/offline/node/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz" \
    "$repo/offline/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz"
mkdir -p "$repo/.tmp"
log="$WORK/node-legacy.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" FAKE_CURL_FAIL_ALL=1 || {
    cat "$log" >&2
    echo "FAIL node-legacy: prepare failed with legacy Node tarball" >&2
    exit 1
}
[ -f "$repo/offline/node/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz" ] || { cat "$log" >&2; echo "FAIL node-legacy: tarball was not moved into offline/node/" >&2; exit 1; }
[ ! -e "$repo/offline/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz" ] || { echo "FAIL node-legacy: legacy root tarball was left behind" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS node-legacy: verified root Node tarball migrated to offline/node/"

repo="$WORK/tarball-cleanup"
make_repo "$repo"
printf 'stale-node\n' > "$repo/offline/node/node-v0.0.0-linux-x64.tar.xz"
printf 'stale-go\n' > "$repo/offline/go/go0.0.0.linux-amd64.tar.gz"
mkdir -p "$repo/.tmp"
log="$WORK/tarball-cleanup.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" FAKE_CURL_FAIL_ALL=1 || {
    cat "$log" >&2
    echo "FAIL tarball-cleanup: prepare failed with stale tarballs" >&2
    exit 1
}
[ ! -e "$repo/offline/node/node-v0.0.0-linux-x64.tar.xz" ] || { echo "FAIL tarball-cleanup: stale Node tarball was not removed" >&2; exit 1; }
[ ! -e "$repo/offline/go/go0.0.0.linux-amd64.tar.gz" ] || { echo "FAIL tarball-cleanup: stale Go tarball was not removed" >&2; exit 1; }
[ -f "$repo/offline/node/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz" ] || { echo "FAIL tarball-cleanup: current Node tarball missing" >&2; exit 1; }
[ -f "$repo/offline/go/go${GO_VERSION}.linux-${GO_ARCH}.tar.gz" ] || { echo "FAIL tarball-cleanup: current Go tarball missing" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS tarball-cleanup: stale toolchain tarballs removed after verification"

# 6k. npm staging: retry config is passed, transient failure recovers, success
#     replaces the old prefix with a verified stamp; persistent failure or a
#     missing required CLI preserves the old prefix and stamp.
repo="$WORK/npm-retry"
make_repo "$repo"
printf 'old-stamp\n' > "$repo/offline/npm-global/.multica-npm.sha256"
printf 'old-marker\n' > "$repo/offline/npm-global/old-marker"
mkdir -p "$WORK/npm-retry-state"
log="$WORK/npm-retry.log"
run_prepare "$repo" "$log" \
    FAKE_NPM_LOG="$WORK/npm-retry.npm.log" \
    FAKE_NPM_STATE_DIR="$WORK/npm-retry-state" FAKE_NPM_FAIL_TIMES=1 || {
    cat "$log" >&2
    echo "FAIL npm-retry: prepare failed after transient npm failure" >&2
    exit 1
}
grep -q 'install npm CLIs.*retrying' "$log" || { cat "$log" >&2; echo "FAIL npm-retry: npm retry warning missing" >&2; exit 1; }
grep -q -- '--fetch-retries=5' "$WORK/npm-retry.npm.log" || { cat "$WORK/npm-retry.npm.log" >&2; echo "FAIL npm-retry: npm fetch retries config missing" >&2; exit 1; }
grep -Fq -- "@anthropic-ai/claude-code@${CLAUDE_CODE_VERSION}" "$WORK/npm-retry.npm.log" || { cat "$WORK/npm-retry.npm.log" >&2; echo "FAIL npm-retry: pinned Claude Code package missing" >&2; exit 1; }
grep -Fq -- "@deepseek-ai/dsh@${DSH_VERSION}" "$WORK/npm-retry.npm.log" || { cat "$WORK/npm-retry.npm.log" >&2; echo "FAIL npm-retry: pinned DSH package missing" >&2; exit 1; }
grep -q -- '--fetch-retry-mintimeout=' "$WORK/npm-retry.npm.log" || { cat "$WORK/npm-retry.npm.log" >&2; echo "FAIL npm-retry: npm retry min timeout missing" >&2; exit 1; }
grep -q -- '--fetch-timeout=' "$WORK/npm-retry.npm.log" || { cat "$WORK/npm-retry.npm.log" >&2; echo "FAIL npm-retry: npm fetch timeout missing" >&2; exit 1; }
for bin in claude codex dsh pnpm; do
    [ -x "$repo/offline/npm-global/bin/$bin" ] || { cat "$log" >&2; echo "FAIL npm-retry: required CLI $bin missing after install" >&2; exit 1; }
done
[ ! -e "$repo/offline/npm-global/old-marker" ] || { cat "$log" >&2; echo "FAIL npm-retry: old prefix marker survived replacement" >&2; exit 1; }
[ "$(cat "$repo/offline/npm-global/.multica-npm.sha256")" = "$(npm_stamp_hash)" ] || { echo "FAIL npm-retry: npm stamp mismatch" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS npm-retry: transient failure recovered and verified prefix replaced"

repo="$WORK/npm-fail"
make_repo "$repo"
printf 'old-stamp\n' > "$repo/offline/npm-global/.multica-npm.sha256"
printf 'old-marker\n' > "$repo/offline/npm-global/old-marker"
old_claude_copy="$repo/offline/npm-global/bin/claude"
old_claude_sha="$(SHA256 "$old_claude_copy")"
mkdir -p "$WORK/npm-fail-state"
log="$WORK/npm-fail.log"
if run_prepare "$repo" "$log" \
    FAKE_NPM_STATE_DIR="$WORK/npm-fail-state" FAKE_NPM_FAIL_ALWAYS=1; then
    cat "$log" >&2
    echo "FAIL npm-fail: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Could not install npm CLIs' "$log" || { cat "$log" >&2; echo "FAIL npm-fail: explicit npm error missing" >&2; exit 1; }
grep -q 'failed after 4 attempt(s)' "$log" || { cat "$log" >&2; echo "FAIL npm-fail: retry exhaustion message missing" >&2; exit 1; }
[ -f "$repo/offline/npm-global/old-marker" ] || { cat "$log" >&2; echo "FAIL npm-fail: old prefix was removed" >&2; exit 1; }
[ "$(cat "$repo/offline/npm-global/.multica-npm.sha256")" = "old-stamp" ] || { echo "FAIL npm-fail: old stamp changed" >&2; exit 1; }
[ "$(SHA256 "$old_claude_copy")" = "$old_claude_sha" ] || { echo "FAIL npm-fail: old CLI changed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/npm-missing-bin"
make_repo "$repo"
printf 'old-stamp\n' > "$repo/offline/npm-global/.multica-npm.sha256"
printf 'old-marker\n' > "$repo/offline/npm-global/old-marker"
log="$WORK/npm-missing-bin.log"
if run_prepare "$repo" "$log" FAKE_NPM_MISSING_BIN=codex; then
    cat "$log" >&2
    echo "FAIL npm-missing-bin: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'missing required CLI bin/codex' "$log" || { cat "$log" >&2; echo "FAIL npm-missing-bin: missing CLI reason absent" >&2; exit 1; }
grep -q 'Could not install npm CLIs' "$log" || { cat "$log" >&2; echo "FAIL npm-missing-bin: explicit npm error missing" >&2; exit 1; }
[ -f "$repo/offline/npm-global/old-marker" ] || { cat "$log" >&2; echo "FAIL npm-missing-bin: old prefix was removed" >&2; exit 1; }
[ "$(cat "$repo/offline/npm-global/.multica-npm.sha256")" = "old-stamp" ] || { echo "FAIL npm-missing-bin: old stamp changed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS npm-fail: persistent failure and missing CLI preserve old prefix and stamp"

repo="$WORK/npm-symlink-bins"
make_repo "$repo"
printf 'old-stamp\n' > "$repo/offline/npm-global/.multica-npm.sha256"
log="$WORK/npm-symlink-bins.log"
run_prepare "$repo" "$log" FAKE_NPM_SYMLINK_BINS=1 || {
    cat "$log" >&2
    echo "FAIL npm-symlink-bins: prepare failed" >&2
    exit 1
}
for bin in claude codex dsh pnpm; do
    [ -L "$repo/offline/npm-global/bin/$bin" ] || { cat "$log" >&2; echo "FAIL npm-symlink-bins: bin/$bin link was replaced by a regular file" >&2; exit 1; }
    [ "$(readlink "$repo/offline/npm-global/bin/$bin")" = "../lib/node_modules/fake/bin/$bin" ] || { cat "$log" >&2; echo "FAIL npm-symlink-bins: bin/$bin link target changed" >&2; exit 1; }
    [ -x "$repo/offline/npm-global/bin/$bin" ] || { cat "$log" >&2; echo "FAIL npm-symlink-bins: bin/$bin is not executable through its link" >&2; exit 1; }
done
log2="$WORK/npm-symlink-bins-cache.log"
run_prepare "$repo" "$log2" \
    FAKE_NPM_LOG="$WORK/npm-symlink-bins-second.npm.log" FAKE_CURL_FAIL_ALL=1 || {
    cat "$log2" >&2
    echo "FAIL npm-symlink-bins: cache hit with symlinked bins failed" >&2
    exit 1
}
[ ! -e "$WORK/npm-symlink-bins-second.npm.log" ] || { cat "$log2" >&2; echo "FAIL npm-symlink-bins: cache hit reinstalled npm because bins are symlinks" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS npm-symlink-bins: legitimate npm bin symlinks preserved and accepted on cache hit"

repo="$WORK/npm-stamp-symlink"
make_repo "$repo"
printf 'old-marker\n' > "$repo/offline/npm-global/old-marker"
printf '%s\n' "$(npm_stamp_hash)" > "$repo/offline/npm-global/real-stamp"
rm -f "$repo/offline/npm-global/.multica-npm.sha256"
ln -s "real-stamp" "$repo/offline/npm-global/.multica-npm.sha256"
log="$WORK/npm-stamp-symlink.log"
run_prepare "$repo" "$log" FAKE_NPM_LOG="$WORK/npm-stamp-symlink.npm.log" || {
    cat "$log" >&2
    echo "FAIL npm-stamp-symlink: prepare failed" >&2
    exit 1
}
[ -e "$WORK/npm-stamp-symlink.npm.log" ] || { cat "$log" >&2; echo "FAIL npm-stamp-symlink: symlinked stamp was accepted as a valid cache hit" >&2; exit 1; }
[ -f "$repo/offline/npm-global/.multica-npm.sha256" ] && [ ! -L "$repo/offline/npm-global/.multica-npm.sha256" ] || { cat "$log" >&2; echo "FAIL npm-stamp-symlink: installed stamp is not a regular file" >&2; exit 1; }
[ "$(cat "$repo/offline/npm-global/.multica-npm.sha256")" = "$(npm_stamp_hash)" ] || { echo "FAIL npm-stamp-symlink: installed stamp mismatch" >&2; exit 1; }
[ ! -e "$repo/offline/npm-global/old-marker" ] || { cat "$log" >&2; echo "FAIL npm-stamp-symlink: old prefix was not replaced" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS npm-stamp-symlink: symlinked stamp rejected before reading"

repo="$WORK/swap-install-fail"
make_repo "$repo"
printf 'old-stamp\n' > "$repo/offline/npm-global/.multica-npm.sha256"
printf 'old-marker\n' > "$repo/offline/npm-global/old-marker"
log="$WORK/swap-install-fail.log"
if run_prepare "$repo" "$log" FAKE_MV_FAIL_SWAP_INSTALL=1 FAKE_MV_FAIL_SWAP_TARGET=npm-global; then
    cat "$log" >&2
    echo "FAIL swap-install-fail: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Could not install the new npm CLI prefix; restored the previous one' "$log" || { cat "$log" >&2; echo "FAIL swap-install-fail: restore message missing" >&2; exit 1; }
[ -f "$repo/offline/npm-global/old-marker" ] || { cat "$log" >&2; echo "FAIL swap-install-fail: old npm prefix not restored" >&2; exit 1; }
[ "$(cat "$repo/offline/npm-global/.multica-npm.sha256")" = "old-stamp" ] || { cat "$log" >&2; echo "FAIL swap-install-fail: old npm stamp not restored" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/swap-install-noop"
make_repo "$repo"
printf 'old-stamp\n' > "$repo/offline/npm-global/.multica-npm.sha256"
printf 'old-marker\n' > "$repo/offline/npm-global/old-marker"
log="$WORK/swap-install-noop.log"
if run_prepare "$repo" "$log" FAKE_MV_NOOP_SWAP_INSTALL=1; then
    cat "$log" >&2
    echo "FAIL swap-install-noop: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Could not install the new npm CLI prefix; restored the previous one' "$log" || { cat "$log" >&2; echo "FAIL swap-install-noop: silent no-op install not detected and restored" >&2; exit 1; }
[ -f "$repo/offline/npm-global/old-marker" ] || { cat "$log" >&2; echo "FAIL swap-install-noop: old npm prefix not restored" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/swap-restore-fail"
make_repo "$repo"
printf 'old-stamp\n' > "$repo/offline/npm-global/.multica-npm.sha256"
printf 'old-marker\n' > "$repo/offline/npm-global/old-marker"
log="$WORK/swap-restore-fail.log"
if run_prepare "$repo" "$log" FAKE_MV_FAIL_SWAP_INSTALL=1 FAKE_MV_FAIL_SWAP_TARGET=npm-global \
    FAKE_MV_FAIL_SWAP_RESTORE=1; then
    cat "$log" >&2
    echo "FAIL swap-restore-fail: prepare unexpectedly succeeded" >&2
    exit 1
fi
backup_path="$(sed -n 's/.*backup[^:]*: *\(.*swap-previous[^ ]*\).*/\1/p' "$log" | head -n 1)"
if [ -z "$backup_path" ] || [ ! -f "$backup_path/old-marker" ] || [ "$(cat "$backup_path/.multica-npm.sha256")" != "old-stamp" ]; then
    cat "$log" >&2
    echo "FAIL swap-restore-fail: backup location not reported or backup content lost" >&2
    exit 1
fi
[ -z "$(find "$repo/offline" -maxdepth 1 -name '.prepare-stage.*' -print)" ] || { cat "$log" >&2; echo "FAIL swap-restore-fail: staging directory left behind" >&2; exit 1; }

repo="$WORK/swap-restore-noop"
make_repo "$repo"
printf 'old-stamp\n' > "$repo/offline/npm-global/.multica-npm.sha256"
printf 'old-marker\n' > "$repo/offline/npm-global/old-marker"
log="$WORK/swap-restore-noop.log"
if run_prepare "$repo" "$log" FAKE_MV_FAIL_SWAP_INSTALL=1 FAKE_MV_FAIL_SWAP_TARGET=npm-global \
    FAKE_MV_NOOP_SWAP_RESTORE=1; then
    cat "$log" >&2
    echo "FAIL swap-restore-noop: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'restore verification failed' "$log" || { cat "$log" >&2; echo "FAIL swap-restore-noop: restore verification message missing" >&2; exit 1; }
backup_path="$(sed -n 's/.*backup[^:]*: *\(.*swap-previous[^ ]*\).*/\1/p' "$log" | head -n 1)"
if [ -z "$backup_path" ] || [ ! -f "$backup_path/old-marker" ]; then
    cat "$log" >&2
    echo "FAIL swap-restore-noop: backup location not reported or backup lost" >&2
    exit 1
fi

for cleanup_mode in fail noop; do
    repo="$WORK/swap-cleanup-$cleanup_mode"
    make_repo "$repo"
    printf 'old-stamp\n' > "$repo/offline/npm-global/.multica-npm.sha256"
    printf 'old-marker\n' > "$repo/offline/npm-global/old-marker"
    log="$WORK/swap-cleanup-$cleanup_mode.log"
    if [ "$cleanup_mode" = fail ]; then
        if run_prepare "$repo" "$log" FAKE_MV_FAIL_SWAP_INSTALL=1 FAKE_MV_FAIL_SWAP_TARGET=npm-global \
            FAKE_MV_LEFTOVER_SWAP_INSTALL=1 FAKE_RM_FAIL_SWAP=1; then
            cat "$log" >&2
            echo "FAIL swap-cleanup-$cleanup_mode: prepare unexpectedly succeeded" >&2
            exit 1
        fi
    else
        if run_prepare "$repo" "$log" FAKE_MV_FAIL_SWAP_INSTALL=1 FAKE_MV_FAIL_SWAP_TARGET=npm-global \
            FAKE_MV_LEFTOVER_SWAP_INSTALL=1 FAKE_RM_NOOP_SWAP=1; then
            cat "$log" >&2
            echo "FAIL swap-cleanup-$cleanup_mode: prepare unexpectedly succeeded" >&2
            exit 1
        fi
    fi
    backup_path="$(sed -n 's/.*backup[^:]*: *\(.*swap-previous[^ ]*\).*/\1/p' "$log" | head -n 1)"
    if [ -z "$backup_path" ] || [ ! -f "$backup_path/old-marker" ]; then
        cat "$log" >&2
        echo "FAIL swap-cleanup-$cleanup_mode: backup location not reported or backup lost" >&2
        exit 1
    fi
    if [ "$cleanup_mode" = fail ]; then
        grep -q 'could not clear failed npm CLI prefix directory' "$log" || { cat "$log" >&2; echo "FAIL swap-cleanup-fail: cleanup error message missing" >&2; exit 1; }
    else
        grep -q 'still exists after cleanup' "$log" || { cat "$log" >&2; echo "FAIL swap-cleanup-noop: leftover detection message missing" >&2; exit 1; }
    fi
done
echo "PASS swap-failures: install, restore, cleanup failures preserve backups and verify restores"

for backup_mode in fail noop; do
    repo="$WORK/swap-backup-$backup_mode"
    make_repo "$repo"
    printf 'old-stamp\n' > "$repo/offline/npm-global/.multica-npm.sha256"
    printf 'old-marker\n' > "$repo/offline/npm-global/old-marker"
    log="$WORK/swap-backup-$backup_mode.log"
    if [ "$backup_mode" = fail ]; then
        if run_prepare "$repo" "$log" FAKE_MV_FAIL_SWAP_BACKUP=1; then
            cat "$log" >&2
            echo "FAIL swap-backup-$backup_mode: prepare unexpectedly succeeded" >&2
            exit 1
        fi
    else
        if run_prepare "$repo" "$log" FAKE_MV_NOOP_SWAP_BACKUP=1; then
            cat "$log" >&2
            echo "FAIL swap-backup-$backup_mode: prepare unexpectedly succeeded" >&2
            exit 1
        fi
    fi
    grep -q 'Could not move the existing npm CLI prefix aside; keeping it unchanged' "$log" || { cat "$log" >&2; echo "FAIL swap-backup-$backup_mode: backup move error missing" >&2; exit 1; }
    [ -f "$repo/offline/npm-global/old-marker" ] || { cat "$log" >&2; echo "FAIL swap-backup-$backup_mode: old prefix changed" >&2; exit 1; }
    [ "$(cat "$repo/offline/npm-global/.multica-npm.sha256")" = "old-stamp" ] || { echo "FAIL swap-backup-$backup_mode: old stamp changed" >&2; exit 1; }
    assert_no_asset_leftovers "$repo" || exit 1
done

repo="$WORK/swap-fresh-fail"
make_repo "$repo"
rm -rf "$repo/offline/npm-global"
log="$WORK/swap-fresh-fail.log"
if run_prepare "$repo" "$log" FAKE_MV_FAIL_SWAP_INSTALL=1 FAKE_MV_FAIL_SWAP_TARGET=npm-global; then
    cat "$log" >&2
    echo "FAIL swap-fresh-fail: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Could not install the new npm CLI prefix$' "$log" || { cat "$log" >&2; echo "FAIL swap-fresh-fail: explicit install error missing" >&2; exit 1; }
[ ! -e "$repo/offline/npm-global" ] || { cat "$log" >&2; echo "FAIL swap-fresh-fail: failed prefix left at final path" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/swap-fresh-cleanup-fail"
make_repo "$repo"
rm -rf "$repo/offline/npm-global"
log="$WORK/swap-fresh-cleanup-fail.log"
if run_prepare "$repo" "$log" FAKE_MV_FAIL_SWAP_INSTALL=1 FAKE_MV_FAIL_SWAP_TARGET=npm-global \
    FAKE_MV_LEFTOVER_SWAP_INSTALL=1 FAKE_RM_FAIL_SWAP=1; then
    cat "$log" >&2
    echo "FAIL swap-fresh-cleanup-fail: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'could not clean up the failed directory' "$log" || { cat "$log" >&2; echo "FAIL swap-fresh-cleanup-fail: cleanup failure message missing" >&2; exit 1; }
[ -f "$repo/offline/npm-global/partial-swap" ] || { cat "$log" >&2; echo "FAIL swap-fresh-cleanup-fail: expected simulated leftover target" >&2; exit 1; }
[ -z "$(find "$repo/offline" -maxdepth 1 -name '.prepare-stage.*' -print)" ] || { echo "FAIL swap-fresh-cleanup-fail: staging directory left behind" >&2; exit 1; }

repo="$WORK/apt-swap-fail"
make_repo "$repo"
printf 'old-stamp\n' > "$repo/offline/debs/.packages.sha256"
log="$WORK/apt-swap-fail.log"
if run_prepare "$repo" "$log" FAKE_MV_FAIL_SWAP_INSTALL=1 FAKE_MV_FAIL_SWAP_TARGET=debs; then
    cat "$log" >&2
    echo "FAIL apt-swap-fail: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Could not install the new apt package cache; restored the previous one' "$log" || { cat "$log" >&2; echo "FAIL apt-swap-fail: apt restore message missing" >&2; exit 1; }
[ "$(find "$repo/offline/debs" -maxdepth 1 -name 'pkg-*.deb' | wc -l | tr -d ' ')" = "100" ] || { cat "$log" >&2; echo "FAIL apt-swap-fail: old apt package set not restored" >&2; exit 1; }
[ "$(cat "$repo/offline/debs/.packages.sha256")" = "old-stamp" ] || { cat "$log" >&2; echo "FAIL apt-swap-fail: old apt stamp not restored" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS apt-swap-fail: shared swap failure restores old apt cache"

# 6l. apt staging: Acquire::Retries configured, transient container failure
#     recovers, complete set with stamp replaces old cache; persistent failure
#     or incomplete/empty set preserves old debs and stamp.
repo="$WORK/apt-retry"
make_repo "$repo"
printf 'old-stamp\n' > "$repo/offline/debs/.packages.sha256"
printf 'old-marker\n' > "$repo/offline/debs/old-marker.deb"
mkdir -p "$WORK/apt-retry-state"
log="$WORK/apt-retry.log"
run_prepare "$repo" "$log" \
    FAKE_DOCKER_LOG="$WORK/apt-retry.docker.log" \
    FAKE_APT_STATE_DIR="$WORK/apt-retry-state" \
    FAKE_APT_FAIL_TIMES=1 FAKE_APT_FAIL_PARTIAL=1 FAKE_APT_FAIL_PARTIAL_DIR=1 || {
    cat "$log" >&2
    echo "FAIL apt-retry: prepare failed after transient apt failure" >&2
    exit 1
}
grep -q 'download .deb packages.*retrying' "$log" || { cat "$log" >&2; echo "FAIL apt-retry: apt retry warning missing" >&2; exit 1; }
grep -q 'Acquire::Retries' "$WORK/apt-retry.docker.log" || { cat "$WORK/apt-retry.docker.log" >&2; echo "FAIL apt-retry: Acquire::Retries config missing" >&2; exit 1; }
grep -q 'APT::Update::Error-Mode' "$WORK/apt-retry.docker.log" || { cat "$WORK/apt-retry.docker.log" >&2; echo "FAIL apt-retry: apt update error mode missing" >&2; exit 1; }
grep -q 'apt-get update' "$WORK/apt-retry.docker.log" || { cat "$WORK/apt-retry.docker.log" >&2; echo "FAIL apt-retry: apt-get update step missing" >&2; exit 1; }
grep -q 'Dir::Cache::archives=/debs' "$WORK/apt-retry.docker.log" || { cat "$WORK/apt-retry.docker.log" >&2; echo "FAIL apt-retry: apt archives dir missing" >&2; exit 1; }
if grep -Eq '^apt-stage-before \[[^]]' "$WORK/apt-retry.docker.log"; then
    cat "$WORK/apt-retry.docker.log" >&2
    echo "FAIL apt-retry: retry reused a non-empty apt staging directory" >&2
    exit 1
fi
[ "$(grep -c '^apt-stage-before \[\]' "$WORK/apt-retry.docker.log")" = "2" ] || {
    cat "$WORK/apt-retry.docker.log" >&2
    echo "FAIL apt-retry: expected two clean apt staging attempts" >&2
    exit 1
}
[ ! -e "$repo/offline/debs/old-marker.deb" ] || { cat "$log" >&2; echo "FAIL apt-retry: old package dir marker survived replacement" >&2; exit 1; }
[ ! -e "$repo/offline/debs/partial-001.deb" ] || { cat "$log" >&2; echo "FAIL apt-retry: partial failed-attempt deb survived" >&2; exit 1; }
[ "$(find "$repo/offline/debs" -maxdepth 1 -name 'new-*.deb' | wc -l | tr -d ' ')" = "100" ] || { cat "$log" >&2; echo "FAIL apt-retry: new package set not installed" >&2; exit 1; }
[ "$(cat "$repo/offline/debs/.packages.sha256")" = "$(SHA256 "$repo/scripts/packages.txt")" ] || { echo "FAIL apt-retry: apt stamp mismatch" >&2; exit 1; }
[ ! -e "$repo/offline/debs/lock" ] || { cat "$log" >&2; echo "FAIL apt-retry: lock survived in package directory" >&2; exit 1; }
[ ! -e "$repo/offline/debs/partial" ] || { cat "$log" >&2; echo "FAIL apt-retry: partial survived in package directory" >&2; exit 1; }
non_owner="$(find "$repo/offline/debs" ! -user "$(id -u)" -print)"
[ -z "$non_owner" ] || { cat "$log" >&2; echo "FAIL apt-retry: non-current-user entries in package directory: $non_owner" >&2; exit 1; }
cp -a "$repo/offline/debs" "$WORK/apt-retry-copy" || { cat "$log" >&2; echo "FAIL apt-retry: cp -a of package directory failed" >&2; exit 1; }
cmp -s "$repo/offline/debs/new-001.deb" "$WORK/apt-retry-copy/new-001.deb" || { echo "FAIL apt-retry: copied package differs" >&2; exit 1; }
assert_log_has_no_shell_errors "$log" || exit 1
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS apt-retry: transient failure recovered and complete package set replaced"

repo="$WORK/apt-fail"
make_repo "$repo"
printf 'old-stamp\n' > "$repo/offline/debs/.packages.sha256"
printf 'old-marker\n' > "$repo/offline/debs/old-marker.deb"
mkdir -p "$WORK/apt-fail-state"
log="$WORK/apt-fail.log"
if run_prepare "$repo" "$log" \
    FAKE_APT_STATE_DIR="$WORK/apt-fail-state" FAKE_APT_FAIL_ALWAYS=1; then
    cat "$log" >&2
    echo "FAIL apt-fail: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Could not download .deb packages' "$log" || { cat "$log" >&2; echo "FAIL apt-fail: explicit apt error missing" >&2; exit 1; }
grep -q 'failed after 4 attempt(s)' "$log" || { cat "$log" >&2; echo "FAIL apt-fail: retry exhaustion message missing" >&2; exit 1; }
[ -f "$repo/offline/debs/old-marker.deb" ] || { cat "$log" >&2; echo "FAIL apt-fail: old package dir changed" >&2; exit 1; }
[ "$(find "$repo/offline/debs" -maxdepth 1 -name 'pkg-*.deb' | wc -l | tr -d ' ')" = "100" ] || { cat "$log" >&2; echo "FAIL apt-fail: old package set changed" >&2; exit 1; }
[ "$(cat "$repo/offline/debs/.packages.sha256")" = "old-stamp" ] || { echo "FAIL apt-fail: old stamp changed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/apt-short"
make_repo "$repo"
printf 'old-stamp\n' > "$repo/offline/debs/.packages.sha256"
printf 'old-marker\n' > "$repo/offline/debs/old-marker.deb"
log="$WORK/apt-short.log"
if run_prepare "$repo" "$log" FAKE_APT_COUNT=10; then
    cat "$log" >&2
    echo "FAIL apt-short: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Only 10 \.deb files downloaded' "$log" || { cat "$log" >&2; echo "FAIL apt-short: incomplete package set error missing" >&2; exit 1; }
[ -f "$repo/offline/debs/old-marker.deb" ] || { cat "$log" >&2; echo "FAIL apt-short: old package dir changed" >&2; exit 1; }
[ "$(cat "$repo/offline/debs/.packages.sha256")" = "old-stamp" ] || { echo "FAIL apt-short: old stamp changed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/apt-empty"
make_repo "$repo"
printf 'old-stamp\n' > "$repo/offline/debs/.packages.sha256"
printf 'old-marker\n' > "$repo/offline/debs/old-marker.deb"
log="$WORK/apt-empty.log"
if run_prepare "$repo" "$log" FAKE_APT_EMPTY_DEB=1; then
    cat "$log" >&2
    echo "FAIL apt-empty: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'empty file' "$log" || { cat "$log" >&2; echo "FAIL apt-empty: empty package error missing" >&2; exit 1; }
[ -f "$repo/offline/debs/old-marker.deb" ] || { cat "$log" >&2; echo "FAIL apt-empty: old package dir changed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS apt-fail: persistent and incomplete downloads preserve old debs and stamp"

for cleanup_mode in fail noop; do
    repo="$WORK/apt-partial-cleanup-$cleanup_mode"
    make_repo "$repo"
    printf 'old-stamp\n' > "$repo/offline/debs/.packages.sha256"
    printf 'old-marker\n' > "$repo/offline/debs/old-marker.deb"
    mkdir -p "$WORK/apt-partial-cleanup-$cleanup_mode-state"
    log="$WORK/apt-partial-cleanup-$cleanup_mode.log"
    if [ "$cleanup_mode" = fail ]; then
        if run_prepare "$repo" "$log" \
            FAKE_DOCKER_LOG="$WORK/apt-partial-cleanup-$cleanup_mode.docker.log" \
            FAKE_APT_STATE_DIR="$WORK/apt-partial-cleanup-$cleanup_mode-state" \
            FAKE_APT_FAIL_TIMES=1 FAKE_APT_FAIL_PARTIAL_DIR=1 \
            FAKE_RM_FAIL_APT_STAGE=1; then
            cat "$log" >&2
            echo "FAIL apt-partial-cleanup-$cleanup_mode: prepare unexpectedly succeeded" >&2
            exit 1
        fi
    else
        if run_prepare "$repo" "$log" \
            FAKE_DOCKER_LOG="$WORK/apt-partial-cleanup-$cleanup_mode.docker.log" \
            FAKE_APT_STATE_DIR="$WORK/apt-partial-cleanup-$cleanup_mode-state" \
            FAKE_APT_FAIL_TIMES=1 FAKE_APT_FAIL_PARTIAL_DIR=1 \
            FAKE_RM_NOOP_APT_STAGE=1; then
            cat "$log" >&2
            echo "FAIL apt-partial-cleanup-$cleanup_mode: prepare unexpectedly succeeded" >&2
            exit 1
        fi
    fi
    grep -q 'refusing to reuse dirty staging directory' "$log" || { cat "$log" >&2; echo "FAIL apt-partial-cleanup-$cleanup_mode: dirty staging refusal missing" >&2; exit 1; }
    [ "$(grep -c '^apt-stage-before' "$WORK/apt-partial-cleanup-$cleanup_mode.docker.log")" = "1" ] || {
        cat "$WORK/apt-partial-cleanup-$cleanup_mode.docker.log" >&2
        echo "FAIL apt-partial-cleanup-$cleanup_mode: dirty staging directory was reused" >&2
        exit 1
    }
    [ -f "$repo/offline/debs/old-marker.deb" ] || { cat "$log" >&2; echo "FAIL apt-partial-cleanup-$cleanup_mode: old package dir changed" >&2; exit 1; }
    [ "$(cat "$repo/offline/debs/.packages.sha256")" = "old-stamp" ] || { echo "FAIL apt-partial-cleanup-$cleanup_mode: old stamp changed" >&2; exit 1; }
    assert_no_asset_leftovers "$repo" || exit 1
done
echo "PASS apt-partial-cleanup: failed staging cleanup is detected and never reused"

repo="$WORK/apt-leftover-partial"
make_repo "$repo"
printf 'old-stamp\n' > "$repo/offline/debs/.packages.sha256"
printf 'old-marker\n' > "$repo/offline/debs/old-marker.deb"
log="$WORK/apt-leftover-partial.log"
if run_prepare "$repo" "$log" FAKE_APT_LEAVE_PARTIAL=1; then
    cat "$log" >&2
    echo "FAIL apt-leftover-partial: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'partial' "$log" || { cat "$log" >&2; echo "FAIL apt-leftover-partial: partial cleanup failure not reported" >&2; exit 1; }
[ -f "$repo/offline/debs/old-marker.deb" ] || { cat "$log" >&2; echo "FAIL apt-leftover-partial: old package dir changed" >&2; exit 1; }
[ "$(cat "$repo/offline/debs/.packages.sha256")" = "old-stamp" ] || { echo "FAIL apt-leftover-partial: old stamp changed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS apt-leftover-partial: partial left after container exit is refused"

repo="$WORK/apt-leftover-lock"
make_repo "$repo"
printf 'old-stamp\n' > "$repo/offline/debs/.packages.sha256"
printf 'old-marker\n' > "$repo/offline/debs/old-marker.deb"
log="$WORK/apt-leftover-lock.log"
if run_prepare "$repo" "$log" FAKE_APT_LEAVE_LOCK=1; then
    cat "$log" >&2
    echo "FAIL apt-leftover-lock: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'still contains lock' "$log" || { cat "$log" >&2; echo "FAIL apt-leftover-lock: lock cleanup failure not reported" >&2; exit 1; }
grep -q 'keeping the existing package directory and stamp' "$log" || { cat "$log" >&2; echo "FAIL apt-leftover-lock: preservation message missing" >&2; exit 1; }
[ -f "$repo/offline/debs/old-marker.deb" ] || { cat "$log" >&2; echo "FAIL apt-leftover-lock: old package dir changed" >&2; exit 1; }
[ "$(find "$repo/offline/debs" -maxdepth 1 -name 'pkg-*.deb' | wc -l | tr -d ' ')" = "100" ] || { cat "$log" >&2; echo "FAIL apt-leftover-lock: old package set changed" >&2; exit 1; }
[ "$(cat "$repo/offline/debs/.packages.sha256")" = "old-stamp" ] || { echo "FAIL apt-leftover-lock: old stamp changed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS apt-leftover-lock: lock left after container exit is refused"

repo="$WORK/apt-non-owner"
make_repo "$repo"
printf 'old-stamp\n' > "$repo/offline/debs/.packages.sha256"
printf 'old-marker\n' > "$repo/offline/debs/old-marker.deb"
log="$WORK/apt-non-owner.log"
fake_owner_entry="$WORK/fake-root-owned-entry"
if run_prepare "$repo" "$log" \
    FAKE_APT_NON_OWNER=1 FAKE_APT_NON_OWNER_PATH="$fake_owner_entry"; then
    cat "$log" >&2
    echo "FAIL apt-non-owner: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'not owned by the current user' "$log" || { cat "$log" >&2; echo "FAIL apt-non-owner: ownership refusal not reported" >&2; exit 1; }
grep -Fq "$fake_owner_entry" "$log" || { cat "$log" >&2; echo "FAIL apt-non-owner: offending entry not reported" >&2; exit 1; }
grep -q 'keeping the existing package directory and stamp' "$log" || { cat "$log" >&2; echo "FAIL apt-non-owner: preservation message missing" >&2; exit 1; }
[ -f "$repo/offline/debs/old-marker.deb" ] || { cat "$log" >&2; echo "FAIL apt-non-owner: old package dir changed" >&2; exit 1; }
[ "$(find "$repo/offline/debs" -maxdepth 1 -name 'pkg-*.deb' | wc -l | tr -d ' ')" = "100" ] || { cat "$log" >&2; echo "FAIL apt-non-owner: old package set changed" >&2; exit 1; }
[ "$(cat "$repo/offline/debs/.packages.sha256")" = "old-stamp" ] || { echo "FAIL apt-non-owner: old stamp changed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS apt-non-owner: staging entries not owned by the current user are refused"

repo="$WORK/apt-find-fail"
make_repo "$repo"
printf 'old-stamp\n' > "$repo/offline/debs/.packages.sha256"
printf 'old-marker\n' > "$repo/offline/debs/old-marker.deb"
log="$WORK/apt-find-fail.log"
if run_prepare "$repo" "$log" FAKE_APT_FIND_FAIL=1; then
    cat "$log" >&2
    echo "FAIL apt-find-fail: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'ownership traversal failed' "$log" || { cat "$log" >&2; echo "FAIL apt-find-fail: fake find error not preserved" >&2; exit 1; }
grep -q 'Could not inspect apt staging directory' "$log" || { cat "$log" >&2; echo "FAIL apt-find-fail: traversal failure refusal not reported" >&2; exit 1; }
if grep -q 'not owned by the current user' "$log"; then
    cat "$log" >&2
    echo "FAIL apt-find-fail: traversal failure misreported as non-owner entry" >&2
    exit 1
fi
grep -q 'keeping the existing package directory and stamp' "$log" || { cat "$log" >&2; echo "FAIL apt-find-fail: preservation message missing" >&2; exit 1; }
[ -f "$repo/offline/debs/old-marker.deb" ] || { cat "$log" >&2; echo "FAIL apt-find-fail: old package dir changed" >&2; exit 1; }
[ "$(find "$repo/offline/debs" -maxdepth 1 -name 'pkg-*.deb' | wc -l | tr -d ' ')" = "100" ] || { cat "$log" >&2; echo "FAIL apt-find-fail: old package set changed" >&2; exit 1; }
[ "$(cat "$repo/offline/debs/.packages.sha256")" = "old-stamp" ] || { echo "FAIL apt-find-fail: old stamp changed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS apt-find-fail: staged ownership traversal failures are refused and preserve old cache"

# 7. Second-failure restore path: cleanup errors and unverified restores must not
#    embed the backup inside a leftover vendor directory or claim success.
run_restore_cleanup_case() {
    local name="$1"
    shift
    local repo="$WORK/restore-$name"
    make_repo "$repo"
    seed_old_vendor "$repo"
    local log="$WORK/restore-$name.log"
    if run_prepare "$repo" "$log" FAKE_DOCKER_MODE=success FAKE_MV_FAIL_STAMP=1 "$@"; then
        cat "$log" >&2
        echo "FAIL restore-$name: prepare unexpectedly succeeded" >&2
        return 1
    fi
    local backup_path
    backup_path="$(sed -n 's/.*backup[^:]*: *\(.*vendor-previous[^ ]*\).*/\1/p' "$log" | head -n 1)"
    if [ -z "$backup_path" ] || [ ! -f "$backup_path/modules.txt" ]; then
        cat "$log" >&2
        echo "FAIL restore-$name: output did not report preserved backup location" >&2
        return 1
    fi
    [ "$(cat "$backup_path/modules.txt")" = "old-vendor" ] || { cat "$log" >&2; echo "FAIL restore-$name: backup does not contain old vendor" >&2; return 1; }
    if [ -d "$repo/offline/vendor" ] && find "$repo/offline/vendor" -name '.vendor-previous.*' -print | grep -q .; then
        cat "$log" >&2
        echo "FAIL restore-$name: backup was embedded inside leftover vendor directory" >&2
        return 1
    fi
    return 0
}
run_restore_cleanup_case "rm-fail" FAKE_RM_FAIL_VENDOR=1 || exit 1
run_restore_cleanup_case "rm-noop" FAKE_RM_NOOP_VENDOR=1 || exit 1
run_restore_cleanup_case "mv-noop" FAKE_MV_NOOP_RESTORE=1 || exit 1
grep -q 'still exists after cleanup' "$WORK/restore-rm-noop.log" || { cat "$WORK/restore-rm-noop.log" >&2; echo "FAIL restore-rm-noop: leftover detection message missing" >&2; exit 1; }
grep -q 'restore verification failed' "$WORK/restore-mv-noop.log" || { cat "$WORK/restore-mv-noop.log" >&2; echo "FAIL restore-mv-noop: restore verification message missing" >&2; exit 1; }
echo "PASS restore-cleanup-failure: cleanup errors and silent no-op restores detected"

# 8. git clone for the DSH bundle retries transient failures and reports the
#    URL explicitly on permanent failure.
make_fake_pnpm() {
    local repo="$1"
    cat > "$repo/offline/npm-global/bin/pnpm" <<'PNPM'
#!/usr/bin/env bash
set -euo pipefail
case "${1:-}" in
    pack)
        dest=""
        prev=""
        for arg in "$@"; do
            if [ "$prev" = "--pack-destination" ]; then
                dest="$arg"
            fi
            prev="$arg"
        done
        mkdir -p "$dest"
        printf 'new-bundle-tgz\n' > "$dest/multica-ai-dsh-runtime-1.0.0.tgz"
        ;;
esac
PNPM
    chmod +x "$repo/offline/npm-global/bin/pnpm"
}

repo="$WORK/bundle-clone-retry"
make_repo "$repo"
make_fake_pnpm "$repo"
rm -f "$repo/offline/dsh-bundle/dsh-runtime.tgz"
mkdir -p "$repo/.tmp" "$WORK/bundle-clone-retry-state"
log="$WORK/bundle-clone-retry.log"
run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_GIT_STATE_DIR="$WORK/bundle-clone-retry-state" FAKE_GIT_FAIL_TIMES=2 || {
    cat "$log" >&2
    echo "FAIL bundle-clone-retry: prepare failed after transient clone errors" >&2
    exit 1
}
grep -q 'clone DSH runtime bundle from https://github.com/multica-ai/dsh-multica-runtime.git.*retrying' "$log" || { cat "$log" >&2; echo "FAIL bundle-clone-retry: clone retry warning missing" >&2; exit 1; }
[ "$(cat "$repo/offline/dsh-bundle/dsh-runtime.tgz")" = "new-bundle-tgz" ] || { cat "$log" >&2; echo "FAIL bundle-clone-retry: bundle not installed" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/bundle-clone-fail"
make_repo "$repo"
make_fake_pnpm "$repo"
rm -f "$repo/offline/dsh-bundle/dsh-runtime.tgz"
mkdir -p "$repo/.tmp" "$WORK/bundle-clone-fail-state"
log="$WORK/bundle-clone-fail.log"
if run_prepare "$repo" "$log" TMPDIR="$repo/.tmp" \
    FAKE_GIT_STATE_DIR="$WORK/bundle-clone-fail-state" FAKE_GIT_FAIL_ALWAYS=1; then
    cat "$log" >&2
    echo "FAIL bundle-clone-fail: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'Could not clone DSH runtime bundle from https://github.com/multica-ai/dsh-multica-runtime.git after retries' "$log" || { cat "$log" >&2; echo "FAIL bundle-clone-fail: explicit clone error missing" >&2; exit 1; }
grep -q 'failed after 4 attempt(s)' "$log" || { cat "$log" >&2; echo "FAIL bundle-clone-fail: retry exhaustion message missing" >&2; exit 1; }
[ ! -e "$repo/offline/dsh-bundle/dsh-runtime.tgz" ] || { cat "$log" >&2; echo "FAIL bundle-clone-fail: partial bundle left behind" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
echo "PASS bundle-clone: git clone retried and explicit errors reported"

# 9. Symlinked cache root or cache parent directories are refused before any
#    cleanup or replacement, so an rm/mv can never escape offline/.
repo="$WORK/symlink-root"
make_repo "$repo"
real_offline="$WORK/symlink-root-real-offline"
mv "$repo/offline" "$real_offline"
ln -s "$real_offline" "$repo/offline"
mkdir -p "$repo/.tmp"
root_node_sha="$(SHA256 "$real_offline/node/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz")"
root_deb_sha="$(SHA256 "$real_offline/debs/pkg-001.deb")"
root_stamp="$(cat "$real_offline/debs/.packages.sha256")"
log="$WORK/symlink-root.log"
if run_prepare "$repo" "$log" FAKE_CURL_FAIL_ALL=1; then
    cat "$log" >&2
    echo "FAIL symlink-root: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'symbolic link' "$log" || { cat "$log" >&2; echo "FAIL symlink-root: symlink refusal message missing" >&2; exit 1; }
[ "$(SHA256 "$real_offline/node/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz")" = "$root_node_sha" ] || { cat "$log" >&2; echo "FAIL symlink-root: symlink target Node cache changed" >&2; exit 1; }
[ "$(SHA256 "$real_offline/debs/pkg-001.deb")" = "$root_deb_sha" ] || { cat "$log" >&2; echo "FAIL symlink-root: symlink target deb changed" >&2; exit 1; }
[ "$(cat "$real_offline/debs/.packages.sha256")" = "$root_stamp" ] || { echo "FAIL symlink-root: symlink target apt stamp changed" >&2; exit 1; }
[ -z "$(find "$real_offline" -maxdepth 1 -name '.prepare-stage.*' -print)" ] || { cat "$log" >&2; echo "FAIL symlink-root: staging directory created through symlink" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1

repo="$WORK/symlink-subdir"
make_repo "$repo"
real_debs="$WORK/symlink-subdir-real-debs"
mv "$repo/offline/debs" "$real_debs"
ln -s "$real_debs" "$repo/offline/debs"
sub_deb_sha="$(SHA256 "$real_debs/pkg-001.deb")"
sub_stamp="$(cat "$real_debs/.packages.sha256")"
log="$WORK/symlink-subdir.log"
if run_prepare "$repo" "$log" FAKE_CURL_FAIL_ALL=1; then
    cat "$log" >&2
    echo "FAIL symlink-subdir: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'symbolic link' "$log" || { cat "$log" >&2; echo "FAIL symlink-subdir: symlink refusal message missing" >&2; exit 1; }
[ "$(SHA256 "$real_debs/pkg-001.deb")" = "$sub_deb_sha" ] || { cat "$log" >&2; echo "FAIL symlink-subdir: symlinked deb target changed" >&2; exit 1; }
[ "$(cat "$real_debs/.packages.sha256")" = "$sub_stamp" ] || { echo "FAIL symlink-subdir: symlinked apt stamp changed" >&2; exit 1; }
[ -z "$(find "$repo/offline" -maxdepth 1 -name '.prepare-stage.*' -print)" ] || { cat "$log" >&2; echo "FAIL symlink-subdir: staging directory created despite symlinked cache parent" >&2; exit 1; }
assert_no_asset_leftovers "$repo" || exit 1
repo="$WORK/repo-under-symlink-parent/child"
ln -s "$WORK/repo-under-symlink-parent-real" "$WORK/repo-under-symlink-parent"
make_repo "$WORK/repo-under-symlink-parent-real/child"
mkdir -p "$repo/.tmp"
parent_node_sha="$(SHA256 "$WORK/repo-under-symlink-parent-real/child/offline/node/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz")"
parent_stamp="$(cat "$WORK/repo-under-symlink-parent-real/child/offline/debs/.packages.sha256")"
log="$WORK/symlink-parent.log"
if run_prepare "$repo" "$log" FAKE_CURL_FAIL_ALL=1; then
    cat "$log" >&2
    echo "FAIL symlink-parent: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -q 'symbolic link' "$log" || { cat "$log" >&2; echo "FAIL symlink-parent: parent symlink refusal message missing" >&2; exit 1; }
[ "$(SHA256 "$WORK/repo-under-symlink-parent-real/child/offline/node/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz")" = "$parent_node_sha" ] || { cat "$log" >&2; echo "FAIL symlink-parent: Node cache changed through symlinked parent" >&2; exit 1; }
[ "$(cat "$WORK/repo-under-symlink-parent-real/child/offline/debs/.packages.sha256")" = "$parent_stamp" ] || { echo "FAIL symlink-parent: apt stamp changed through symlinked parent" >&2; exit 1; }
[ -z "$(find "$WORK/repo-under-symlink-parent-real/child/offline" -maxdepth 1 -name '.prepare-stage.*' -print)" ] || { echo "FAIL symlink-parent: staging created through symlinked parent" >&2; exit 1; }
echo "PASS symlink-safety: symlinked cache root and parent directories refused before cleanup"

repo="$WORK/invalid-claude-version"
make_repo "$repo"
set_versions_digest "$repo" CLAUDE_CODE_VERSION "bad@version"
log="$WORK/invalid-claude-version.log"
if run_prepare "$repo" "$log" FAKE_CURL_FAIL_ALL=1; then
    cat "$log" >&2
    echo "FAIL invalid-claude-version: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -Fq "CLAUDE_CODE_VERSION in scripts/versions.env is missing or invalid" "$log" || {
    cat "$log" >&2
    echo "FAIL invalid-claude-version: explicit validation error missing" >&2
    exit 1
}
echo "PASS invalid-claude-version: malformed locked version rejected before work"

repo="$WORK/invalid-dsh-version"
make_repo "$repo"
set_versions_digest "$repo" DSH_VERSION "bad@version"
log="$WORK/invalid-dsh-version.log"
if run_prepare "$repo" "$log" FAKE_CURL_FAIL_ALL=1; then
    cat "$log" >&2
    echo "FAIL invalid-dsh-version: prepare unexpectedly succeeded" >&2
    exit 1
fi
grep -Fq "DSH_VERSION in scripts/versions.env is missing or invalid" "$log" || {
    cat "$log" >&2
    echo "FAIL invalid-dsh-version: explicit validation error missing" >&2
    exit 1
}
echo "PASS invalid-dsh-version: malformed locked version rejected before work"


echo "All prepare tests passed."
