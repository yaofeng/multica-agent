#!/usr/bin/env bash
#
# Verify that scripts/entrypoint.sh persists GH_TOKEN into gh's config file so
# that processes which do not inherit the environment (Multica agent tasks) can
# use `gh` and HTTPS git.
#
# The default run is hermetic: the real entrypoint starts in `daemon` mode with
# an isolated HOME and stub CLI binaries, so no network, Docker or GitHub token
# is needed. The gh stub mirrors the real CLI contract this change relies on:
# `gh auth login --with-token` refuses to store a token while GH_TOKEN is
# exported, reads the token from stdin, and writes ~/.config/gh/hosts.yml with
# mode 600 and the resolved account.
#
# Usage:
#   tests/test-entrypoint-gh-auth.sh          # hermetic, no network
#   tests/test-entrypoint-gh-auth.sh --live   # real gh, needs GH_TOKEN + network
#
# --live additionally checks `gh auth status`, `git ls-remote` and idempotency
# with the real GitHub CLI. It never prints the token.
#
# Requires bash, jq and coreutils.
#
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
ENTRYPOINT="$ROOT/scripts/entrypoint.sh"
TEST_TOKEN="ghp_entrypoint_test_token_0123456789"
LIVE=0

for arg in "$@"; do
    case "$arg" in
        --live) LIVE=1 ;;
        -h|--help)
            awk 'NR == 1 { next } /^set / { exit } { sub(/^# ?/, ""); print }' "$0"
            exit 0
            ;;
        *)
            echo "unknown argument: $arg" >&2
            exit 2
            ;;
    esac
done

CHECKS=0
FAILURES=0

pass() { printf 'ok   %s\n' "$*"; CHECKS=$((CHECKS + 1)); }
fail() { printf 'FAIL %s\n' "$*"; CHECKS=$((CHECKS + 1)); FAILURES=$((FAILURES + 1)); }

check() { # check <description> <command...>
    local label="$1"
    shift
    if "$@"; then pass "$label"; else fail "$label"; fi
}

mode_is() {
    local mode=""
    [ -f "$1" ] || return 1
    mode="$(stat -c '%a' "$1" 2>/dev/null || stat -f '%Lp' "$1" 2>/dev/null || true)"
    [ "$mode" = "$2" ]
}
count_eq() { [ -f "$2" ] && [ "$(grep -c -- "$1" "$2" 2>/dev/null || true)" -eq "$3" ]; }
log_has() { grep -q -- "$1" "${2:-$STUB_TOOLS/cli.log}" 2>/dev/null; }
log_lacks() { ! grep -q -- "$1" "${2:-$STUB_TOOLS/cli.log}" 2>/dev/null; }

TMP="$(mktemp -d "${TMPDIR:-/tmp}/multica-entrypoint-gh.XXXXXX")"
STUB_TOOLS="$TMP/stub-tools"
STUB_GH="$TMP/stub-gh"
cleanup() { rm -rf "$TMP"; }
trap cleanup EXIT

mkdir -p "$STUB_TOOLS" "$STUB_GH"

# Shared stubs for the CLIs print_versions/select_workspace call. multica also
# records the daemon invocation, which proves startup got past gh auth.
cat >"$STUB_TOOLS/multica" <<'STUB'
#!/usr/bin/env bash
printf 'multica' >>"${CLI_STUB_LOG:?}"
printf ' %q' "$@" >>"$CLI_STUB_LOG"
printf '\n' >>"$CLI_STUB_LOG"
if [ "${1:-}" = "--version" ]; then
    echo "multica version 0.0.0-stub"
fi
exit 0
STUB
chmod +x "$STUB_TOOLS/multica"

cat >"$STUB_TOOLS/tini" <<'STUB'
#!/usr/bin/env bash
# Minimal tini stub: drop "--" and exec the supervised command.
if [ "${1:-}" = "--" ]; then shift; fi
exec "$@"
STUB
chmod +x "$STUB_TOOLS/tini"

cat >"$STUB_TOOLS/runtime-manager" <<'STUB'
#!/usr/bin/env bash
case "${1:-}" in
    runtime-gate)
        shift
        while [ "$#" -gt 0 ] && [ "$1" != "--" ]; do shift; done
        if [ "${1:-}" = "--" ]; then
            shift
            lock="$HOME/.multica/web-runtime/runtime.lock"
            mkdir -p "$(dirname "$lock")"
            : >>"$lock"
            exec 9<>"$lock"
            export MULTICA_RUNTIME_GATED_FD=9
            exec "$@"
        fi
        exit 0
        ;;
    *) exit 0 ;;
esac
STUB
chmod +x "$STUB_TOOLS/runtime-manager"

for tool in claude codex dsh pnpm; do
    cat >"$STUB_TOOLS/$tool" <<STUB
#!/usr/bin/env bash
echo "$tool 0.0.0-stub"
STUB
    chmod +x "$STUB_TOOLS/$tool"
done

cat >"$STUB_GH/gh" <<'STUB'
#!/usr/bin/env bash
# Mirrors the gh behaviors the entrypoint depends on.
set -u
log="${GH_STUB_LOG:?}"
printf 'gh' >>"$log"
printf ' %q' "$@" >>"$log"
printf '\n' >>"$log"

case "${1:-}" in
    --version)
        echo "gh version 2.107.0 (test stub)"
        ;;
    auth)
        case "${2:-}" in
            login)
                [ "${3:-}" = "--with-token" ] || {
                    echo "stub: unexpected login arguments: $*" >&2
                    exit 2
                }
                # Real gh refuses to store a token while GH_TOKEN is exported.
                if [ -n "${GH_TOKEN:-}" ]; then
                    echo "The value of the GH_TOKEN environment variable is being used for authentication." >&2
                    echo "To have GitHub CLI store credentials instead, first clear the value from the environment." >&2
                    exit 1
                fi
                if [ "${GH_STUB_LOGIN_FAIL:-0}" = "1" ]; then
                    echo "error: HTTP 401: Bad credentials" >&2
                    exit 1
                fi
                token="$(cat)"
                if [ -z "$token" ]; then
                    echo "stub: empty token on stdin" >&2
                    exit 1
                fi
                if [ "${GH_STUB_EXPECTED_TOKEN:-}" != "ignored" ] \
                    && [ "$token" != "${GH_STUB_EXPECTED_TOKEN:-}" ]; then
                    echo "stub: token on stdin does not match the expected token" >&2
                    exit 1
                fi
                mkdir -p "$HOME/.config/gh"
                (
                    umask 077
                    {
                        printf 'github.com:\n'
                        printf '    users:\n'
                        printf '        test-user:\n'
                        printf '            oauth_token: %s\n' "$token"
                        printf '    oauth_token: %s\n' "$token"
                        printf '    user: test-user\n'
                    } >"$HOME/.config/gh/hosts.yml"
                )
                chmod 600 "$HOME/.config/gh/hosts.yml"
                ;;
            setup-git)
                printf 'setup-git\n' >>"${GH_STUB_LOG}.setup-git"
                ;;
            *)
                echo "stub: unsupported auth subcommand: $*" >&2
                exit 2
                ;;
        esac
        ;;
    *)
        echo "stub: unsupported command: $*" >&2
        exit 2
        ;;
esac
STUB
chmod +x "$STUB_GH/gh"

new_case() {
    CASE_HOME="$TMP/home-$1"
    mkdir -p "$CASE_HOME/.multica/profiles/main" "$CASE_HOME/workspaces"
    printf '{"token":"profile-token-stub"}\n' \
        >"$CASE_HOME/.multica/profiles/main/config.json"
    rm -f "$STUB_TOOLS/cli.log" "$STUB_GH/gh.log" "$STUB_GH/gh.log.setup-git"
}

run_entrypoint() { # run_entrypoint <home> <output-file> [ENV=VALUE ...]
    local home="$1" out="$2"
    shift 2
    local -a extra=("$@")
    env -u GH_TOKEN -u GITHUB_TOKEN -u MAGPIE_BASE_URL -u MULTICA_TOKEN \
        -u DEEPSEEK_BASE_URL \
        HOME="$home" \
        PATH="$RUN_PATH" \
        MULTICA_PROFILE=main \
        MULTICA_WORKSPACE=test-workspace \
        MULTICA_WORKSPACES_ROOT="$home/workspaces" \
        CLI_STUB_LOG="$STUB_TOOLS/cli.log" \
        GH_STUB_LOG="$STUB_GH/gh.log" \
        GH_STUB_EXPECTED_TOKEN="${GH_STUB_EXPECTED_TOKEN:-$TEST_TOKEN}" \
        GH_STUB_LOGIN_FAIL="${GH_STUB_LOGIN_FAIL:-0}" \
        ${extra[@]+"${extra[@]}"} \
        bash "$ENTRYPOINT" daemon >"$out" 2>&1
}

echo "==> Syntax check"
if bash -n "$ENTRYPOINT"; then
    pass "bash -n scripts/entrypoint.sh"
else
    fail "bash -n scripts/entrypoint.sh"
fi

echo
echo "==> GH_TOKEN unset"
new_case no-token
RUN_PATH="$STUB_GH:$STUB_TOOLS:$PATH"
rc=0
run_entrypoint "$CASE_HOME" "$TMP/no-token.log" || rc=$?
check "entrypoint exits 0 without GH_TOKEN" [ "$rc" -eq 0 ]
check "no ~/.config/gh/hosts.yml is created" \
    test ! -e "$CASE_HOME/.config/gh/hosts.yml"
check "gh auth login is not called" log_lacks "auth login" "$STUB_GH/gh.log"
check "gh auth setup-git is skipped" log_lacks "auth setup-git" "$STUB_GH/gh.log"
check "the daemon is still started" log_has "daemon start"

echo
echo "==> GH_TOKEN set"
new_case with-token
RUN_PATH="$STUB_GH:$STUB_TOOLS:$PATH"
rc=0
run_entrypoint "$CASE_HOME" "$TMP/with-token.log" GH_TOKEN="$TEST_TOKEN" || rc=$?
HOSTS="$CASE_HOME/.config/gh/hosts.yml"
check "entrypoint exits 0 with GH_TOKEN" [ "$rc" -eq 0 ]
check "hosts.yml is created" test -f "$HOSTS"
check "hosts.yml mode is 600" mode_is "$HOSTS" 600
check "hosts.yml records the account" grep -qx '    user: test-user' "$HOSTS"
check "hosts.yml stores the token" grep -qF "oauth_token: $TEST_TOKEN" "$HOSTS"
check "the token is not echoed to the log" log_lacks "$TEST_TOKEN" "$TMP/with-token.log"
check "gh auth setup-git runs" test -f "$STUB_GH/gh.log.setup-git"
check "the daemon is still started" log_has "daemon start"

rc=0
run_entrypoint "$CASE_HOME" "$TMP/with-token-2.log" GH_TOKEN="$TEST_TOKEN" || rc=$?
check "a second start exits 0" [ "$rc" -eq 0 ]
check "hosts.yml still has one github.com entry" count_eq 'github.com:' "$HOSTS" 1
check "hosts.yml still has one user entry" count_eq '    user: test-user' "$HOSTS" 1
check "hosts.yml has no duplicated token entries" count_eq 'oauth_token:' "$HOSTS" 2

echo
echo "==> gh auth login fails"
new_case login-failure
RUN_PATH="$STUB_GH:$STUB_TOOLS:$PATH"
rc=0
GH_STUB_LOGIN_FAIL=1 run_entrypoint "$CASE_HOME" "$TMP/login-failure.log" \
    GH_TOKEN="$TEST_TOKEN" || rc=$?
check "entrypoint still exits 0" [ "$rc" -eq 0 ]
check "no hosts.yml is left behind" test ! -e "$CASE_HOME/.config/gh/hosts.yml"
check "a warning is printed" grep -q "Could not store GH_TOKEN" "$TMP/login-failure.log"
check "gh auth setup-git still runs" test -f "$STUB_GH/gh.log.setup-git"
check "the daemon is still started" log_has "daemon start"

if [ "$LIVE" = 1 ]; then
    echo
    echo "==> Live check with real gh"
    [ -n "${GH_TOKEN:-}" ] || {
        echo "FAIL: --live requires GH_TOKEN" >&2
        exit 2
    }
    command -v gh >/dev/null 2>&1 || {
        echo "FAIL: --live requires gh on PATH" >&2
        exit 2
    }

    new_case live
    RUN_PATH="$STUB_TOOLS:$PATH" # real gh
    rc=0
    run_entrypoint "$CASE_HOME" "$TMP/live.log" GH_TOKEN="$GH_TOKEN" || rc=$?
    HOSTS="$CASE_HOME/.config/gh/hosts.yml"
    check "entrypoint exits 0" [ "$rc" -eq 0 ]
    check "hosts.yml is created" test -f "$HOSTS"
    check "hosts.yml mode is 600" mode_is "$HOSTS" 600

    account="$(GH_TOKEN="$GH_TOKEN" gh api user --jq .login)"
    check "hosts.yml records the GitHub account ($account)" \
        grep -qxE "    user: $account" "$HOSTS"

    status_rc=0
    status_out="$(env -u GH_TOKEN -u GITHUB_TOKEN HOME="$CASE_HOME" \
        gh auth status 2>&1)" || status_rc=$?
    check "gh auth status exits 0 without GH_TOKEN" [ "$status_rc" -eq 0 ]
    check "gh auth status reports account $account" \
        grep -q "Logged in to github.com account $account" <<<"$status_out"

    ls_rc=0
    env -u GH_TOKEN -u GITHUB_TOKEN HOME="$CASE_HOME" \
        git ls-remote https://github.com/yaofeng/multica-agent.git HEAD \
        >/dev/null 2>&1 || ls_rc=$?
    check "git ls-remote works without GH_TOKEN" [ "$ls_rc" -eq 0 ]

    rc=0
    run_entrypoint "$CASE_HOME" "$TMP/live-2.log" GH_TOKEN="$GH_TOKEN" || rc=$?
    check "a second start exits 0" [ "$rc" -eq 0 ]
    check "hosts.yml still has one github.com entry" count_eq 'github.com:' "$HOSTS" 1
    check "hosts.yml still has one account entry" count_eq "    user: $account" "$HOSTS" 1
    check "hosts.yml has no duplicated token entries" count_eq 'oauth_token:' "$HOSTS" 2
fi

echo
if [ "$FAILURES" -ne 0 ]; then
    echo "FAIL: $FAILURES of $CHECKS checks failed"
    exit 1
fi
echo "PASS: $CHECKS checks passed"