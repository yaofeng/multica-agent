#!/usr/bin/env bash
#
# Static regression checks for build script/version lock invariants.
# Does not require Docker or downloaded offline assets.
#
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
fail() { echo "FAIL: $*" >&2; exit 1; }

VERSIONS="$ROOT/scripts/versions.env"
[ -f "$VERSIONS" ] || fail "scripts/versions.env is missing"
# shellcheck disable=SC1090
. "$VERSIONS"
for lock_var in NODE_VERSION NODE_ARCH NODE_SHA256 GO_VERSION GO_ARCH GO_SHA256 GH_VERSION GH_ARCH GH_SHA256; do
    eval "lock_val=\${$lock_var:-}"
    [ -n "$lock_val" ] || fail "$lock_var not locked in scripts/versions.env"
done
for sha_var in NODE_SHA256 GO_SHA256 GH_SHA256; do
    eval "sha_val=\${$sha_var}"
    case "$sha_val" in
        *[!0-9a-fA-F]*|'') fail "$sha_var is not a SHA-256 digest" ;;
    esac
    [ "${#sha_val}" -eq 64 ] || fail "$sha_var is not a 64-character SHA-256 digest"
done

PREPARE="$ROOT/scripts/prepare.sh"
DOCKERFILE="$ROOT/Dockerfile"
START="$ROOT/start.sh"
VERIFY="$ROOT/tests/verify-image.sh"

grep -q 'scripts/versions.env' "$PREPARE" || fail "prepare.sh does not load scripts/versions.env"
if grep -Eq '(GO_VERSION|GO_SHA256|GO_ARCH|NODE_VERSION|NODE_SHA256|NODE_ARCH):-.*' "$PREPARE"; then
    fail "prepare.sh still allows environment overrides for locked toolchain versions"
fi
grep -q 'NODE_SHA256' "$PREPARE" || fail "prepare.sh does not verify Node against the locked digest"
grep -q 'GH_SHA256' "$PREPARE" || fail "prepare.sh does not use the locked gh digest"
grep -q 'Acquire::Retries' "$PREPARE" || fail "prepare.sh does not configure apt retries"
grep -q 'APT::Update::Error-Mode=any' "$PREPARE" || fail "prepare.sh does not fail apt-get update on any index error"
grep -q 'GH_TRUSTED_SOURCE' "$PREPARE" || fail "prepare.sh does not track the gh digest source"
if grep -q '\$(GH_TRUSTED_SOURCE)' "$PREPARE"; then
    fail "prepare.sh substitutes GH_TRUSTED_SOURCE as a command"
fi
if grep -q 'STAGE_ROOT/previous-gh' "$PREPARE"; then
    fail "prepare.sh keeps gh rollback backups inside the auto-cleaned staging directory"
fi
grep -q -- '--fetch-retries' "$PREPARE" || fail "prepare.sh does not configure npm retries"
grep -q -- '--connect-timeout' "$PREPARE" || fail "prepare.sh does not set curl connect timeout"
grep -q -- '--speed-time' "$PREPARE" || fail "prepare.sh does not set curl low-speed abort"
grep -q '.prepare-stage.' "$PREPARE" || fail "prepare.sh does not use an exclusive offline staging directory"
if grep -q 'TMPDIR' "$PREPARE"; then
    fail "prepare.sh still stages temporary files outside offline/"
fi
grep -q 'VENDOR_TMP' "$PREPARE" || fail "prepare.sh does not generate vendor in a temporary parent"
grep -q ':/offline' "$PREPARE" || fail "prepare.sh does not mount a writable temporary parent at /offline"
grep -q 'go mod vendor -o /offline/vendor' "$PREPARE" || fail "prepare.sh does not vendor into the mounted child path"
if grep -Eq 'find \. -type f|find \./' "$PREPARE"; then
    fail "prepare.sh source hash still walks the whole repository"
fi
grep -Eq 'find cmd internal -type f' "$PREPARE" || fail "prepare.sh hash does not limit scanning to cmd/internal"
grep -q -- '-print0' "$PREPARE" || fail "prepare.sh hash does not use NUL-separated paths"
grep -q -- '-0' "$PREPARE" || fail "prepare.sh hash does not consume NUL-separated paths"

grep -q 'scripts/versions.env' "$DOCKERFILE" || fail "Dockerfile does not load scripts/versions.env"
if grep -Eq 'go[0-9]+\.[0-9]+\.[0-9]+\.linux-amd64|ARG (GO_VERSION|NODE_VERSION)=' "$DOCKERFILE"; then
    fail "Dockerfile still hardcodes toolchain versions or allows ARG overrides"
fi
grep -q 'GO_ARCH' "$DOCKERFILE" || fail "Dockerfile does not derive the Go archive from GO_ARCH"
grep -q 'NODE_ARCH' "$DOCKERFILE" || fail "Dockerfile does not derive the Node archive from NODE_ARCH"

grep -q 'scripts/versions.env' "$START" || fail "start.sh does not load scripts/versions.env"
grep -q 'GO_VERSION' "$START" || fail "start.sh does not derive the Go tarball from GO_VERSION"
grep -q 'NODE_ARCH' "$START" || fail "start.sh does not derive the Node tarball from NODE_ARCH"
if grep -q 'go1\.27\.5' "$START"; then
    fail "start.sh still hardcodes the Go tarball version"
fi

grep -q 'scripts/versions.env' "$VERIFY" || fail "verify-image.sh does not load scripts/versions.env"
grep -q 'GO_VERSION' "$VERIFY" || fail "verify-image.sh does not derive the Go tarball from GO_VERSION"
if grep -q 'go1\.27\.5' "$VERIFY"; then
    fail "verify-image.sh still hardcodes the Go tarball version"
fi
grep -q -- '--no-build.*offline\|offline.*--no-build\|verify helper' "$VERIFY" || fail "verify-image.sh does not document/check helper asset requirements"

echo "PASS: build configuration invariants"
