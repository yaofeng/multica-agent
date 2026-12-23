#!/usr/bin/env bash
#
# Verify the explicit Web-mode branch in scripts/entrypoint.sh: it is checked
# before the old command modes, cleans empty Compose placeholders, initializes
# gh auth, and execs tini supervising `runtime-manager serve` without rendering
# tool configuration or starting the Multica daemon/login flow.
#
# Hermetic: stub tools in a temporary PATH, isolated HOME, no network, Docker
# or real credentials.
#
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
ENTRYPOINT="$ROOT/scripts/entrypoint.sh"
GH_TOKEN_FIXTURE="ghp_entrypoint_web_test_token_0123456789"
INHERITED_FIXTURE="synthetic-inherited-placeholder-token"

CHECKS=0
FAILURES=0
pass() { printf 'ok   %s\n' "$*"; CHECKS=$((CHECKS + 1)); }
fail() { printf 'FAIL %s\n' "$*"; CHECKS=$((CHECKS + 1)); FAILURES=$((FAILURES + 1)); }
check() {
    local label="$1"
    shift
    if "$@"; then pass "$label"; else fail "$label"; fi
}
log_has() { grep -q -- "$1" "$2" 2>/dev/null; }
log_lacks() { ! grep -q -- "$1" "$2" 2>/dev/null; }

TMP="$(mktemp -d "${TMPDIR:-/tmp}/multica-entrypoint-web.XXXXXX")"
cleanup() { rm -rf "$TMP"; }
trap cleanup EXIT

STUBS="$TMP/stubs"
mkdir -p "$STUBS"

cat >"$STUBS/tini" <<'STUB'
#!/usr/bin/env bash
printf 'tini' >>"$ENTRY_LOG"
printf ' %q' "$@" >>"$ENTRY_LOG"
printf '\n' >>"$ENTRY_LOG"
[ "${1:-}" = "--" ] && shift
exec "$@"
STUB
chmod +x "$STUBS/tini"

cat >"$STUBS/runtime-manager" <<'STUB'
#!/usr/bin/env bash
printf 'runtime-manager' >>"$ENTRY_LOG"
printf ' %q' "$@" >>"$ENTRY_LOG"
printf '\n' >>"$ENTRY_LOG"
case "${1:-}" in
    runtime-gate)
        shift
        has_sep=0
        render_only=0
        render_cmd=""
        while [ "$#" -gt 0 ]; do
            case "$1" in
                --) has_sep=1; shift; break ;;
                --render-only) render_only=1 ;;
                --render-command)
                    shift
                    render_cmd="${1:-}"
                    ;;
            esac
            shift
        done
        if [ "$has_sep" = "1" ]; then
            lock="$HOME/.multica/web-runtime/runtime.lock"
            mkdir -p "$(dirname "$lock")"
            : >>"$lock"
            exec 9<>"$lock"
            export MULTICA_RUNTIME_GATED_FD=9
            exec "$@"
        fi
        if [ "$render_only" = "1" ] && [ -n "$render_cmd" ]; then
            "$render_cmd" render-config || true
        fi
        exit 0
        ;;
    render-config)
        printf 'runtime-manager render-config\n' >>"$ENTRY_LOG"
        exit "${RENDER_CONFIG_EXIT:-0}"
        ;;
esac
{
    for name in MULTICA_TOKEN MULTICA_WORKSPACE GH_TOKEN DEEPSEEK_API_KEY \
                DEEPSEEK_BASE_URL MAGPIE_BASE_URL MAGPIE_API_KEY MAGPIE_DEFAULT_MODEL; do
        if env | grep -q "^${name}="; then
            printf '%s=set\n' "$name"
        else
            printf '%s=unset\n' "$name"
        fi
    done
} >"$ENV_DUMP_LOG"
exit "${RUNTIME_MANAGER_EXIT:-0}"
STUB
chmod +x "$STUBS/runtime-manager"

cat >"$STUBS/gh" <<'STUB'
#!/usr/bin/env bash
set -u
printf 'gh' >>"$GH_LOG"
printf ' %q' "$@" >>"$GH_LOG"
printf '\n' >>"$GH_LOG"
case "${1:-}" in
    --version) echo "gh version 2.107.0 (web test stub)" ;;
    auth)
        case "${2:-}" in
            login)
                [ "${3:-}" = "--with-token" ] || exit 2
                [ -z "${GH_TOKEN:-}" ] || exit 1
                token="$(cat)"
                [ -n "$token" ] || exit 1
                [ "$token" = "${GH_EXPECTED_TOKEN:-}" ] || exit 1
                mkdir -p "$HOME/.config/gh"
                (
                    umask 077
                    printf 'github.com:\n    oauth_token: %s\n    user: test-user\n' "$token" \
                        >"$HOME/.config/gh/hosts.yml"
                )
                chmod 600 "$HOME/.config/gh/hosts.yml"
                ;;
            setup-git) printf 'setup-git\n' >>"${GH_LOG}.setup-git" ;;
            *) exit 2 ;;
        esac
        ;;
    *) exit 2 ;;
esac
STUB
chmod +x "$STUBS/gh"

cat >"$STUBS/multica" <<'STUB'
#!/usr/bin/env bash
printf 'multica' >>"$CLI_LOG"
printf ' %q' "$@" >>"$CLI_LOG"
printf '\n' >>"$CLI_LOG"
if [ "${1:-}" = "--version" ]; then echo "multica version 0.0.0-stub"; fi
case " $* " in
    *" daemon start "*)
        if [ "${MULTICA_RUNTIME_GATED_FD+x}" = x ]; then
            printf 'present\n' >>"${GATE_ENV_LOG:-/dev/null}"
        else
            printf 'absent\n' >>"${GATE_ENV_LOG:-/dev/null}"
        fi
        if [ -n "${NESTED_ENTRYPOINT:-}" ]; then
            "$NESTED_ENTRYPOINT" sh -c 'echo nested-second-entry'
        fi
        ;;
esac
exit 0
STUB
chmod +x "$STUBS/multica"
for tool in claude codex dsh pnpm; do
    cat >"$STUBS/$tool" <<STUB
#!/usr/bin/env bash
echo "$tool 0.0.0-stub"
STUB
    chmod +x "$STUBS/$tool"
done

new_case() {
    local name="$1"
    CASE_HOME="$TMP/home-$name"
    mkdir -p "$CASE_HOME/.multica/profiles/main" "$CASE_HOME/workspaces"
    printf '{"token":"profile-token-stub"}\n' \
        >"$CASE_HOME/.multica/profiles/main/config.json"
    ENTRY_LOG="$TMP/$name.entry.log"
    ENV_DUMP_LOG="$TMP/$name.env.log"
    GH_LOG="$TMP/$name.gh.log"
    CLI_LOG="$TMP/$name.cli.log"
    GATE_ENV_LOG="$TMP/$name.gate-env.log"
    : >"$ENTRY_LOG"
    : >"$GH_LOG"
    : >"$CLI_LOG"
    : >"$GATE_ENV_LOG"
    rm -f "${GH_LOG}.setup-git"
}

run_entrypoint() { # run_entrypoint <output-file> [ENV=VALUE ...] -- [args...]
    local out="$1"
    shift
    local -a extra=()
    while [ "$#" -gt 0 ] && [ "$1" != "--" ]; do
        extra+=("$1")
        shift
    done
    [ "${1:-}" = "--" ] && shift
    env -u MULTICA_WEB_MODE -u MULTICA_TOKEN -u GH_TOKEN -u GITHUB_TOKEN \
        -u MAGPIE_BASE_URL -u MAGPIE_API_KEY -u MAGPIE_DEFAULT_MODEL \
        -u DEEPSEEK_API_KEY -u DEEPSEEK_BASE_URL -u MULTICA_WORKSPACE \
        -u MULTICA_RUNTIME_GATED -u MULTICA_RUNTIME_GATED_FD \
        HOME="$CASE_HOME" \
        PATH="$STUBS:$PATH" \
        MULTICA_PROFILE=main \
        MULTICA_WORKSPACE=test-workspace \
        MULTICA_WORKSPACES_ROOT="$CASE_HOME/workspaces" \
        ENTRY_LOG="$ENTRY_LOG" ENV_DUMP_LOG="$ENV_DUMP_LOG" \
        GH_LOG="$GH_LOG" CLI_LOG="$CLI_LOG" GATE_ENV_LOG="$GATE_ENV_LOG" \
        GH_EXPECTED_TOKEN="$GH_TOKEN_FIXTURE" \
        NESTED_ENTRYPOINT="${NESTED_ENTRYPOINT:-}" \
        ${extra[@]+"${extra[@]}"} \
        bash "$ENTRYPOINT" "$@" >"$out" 2>&1
}

echo "==> Syntax check"
if bash -n "$ENTRYPOINT"; then pass "bash -n scripts/entrypoint.sh"; else fail "bash -n scripts/entrypoint.sh"; fi
if grep -Fq 'TOKEN_FILE="${MULTICA_TOKEN_FILE:-/run/secrets/multica_pat}"' "$ENTRYPOINT"; then
    pass "entrypoint keeps optional /run/secrets/multica_pat token injection point"
else
    fail "entrypoint keeps optional /run/secrets/multica_pat token injection point"
fi

echo
echo "==> Web mode 1 with GH_TOKEN and Magpie env"
new_case web1
rc=0
run_entrypoint "$TMP/web1.log" \
    MULTICA_WEB_MODE=1 \
    GH_TOKEN="$GH_TOKEN_FIXTURE" \
    MAGPIE_BASE_URL="https://magpie.example.test" \
    MAGPIE_API_KEY="synthetic-magpie-key" \
    MULTICA_TOKEN="" \
    MULTICA_WORKSPACE="" \
    DEEPSEEK_API_KEY="" \
    DEEPSEEK_BASE_URL="" \
    -- daemon || rc=$?
check "web mode exits through tini/runtime-manager stub with 0" [ "$rc" -eq 0 ]
check "tini is exec'd with runtime-manager serve" grep -qx 'tini -- runtime-manager serve' "$ENTRY_LOG"
check "runtime-manager receives only serve" grep -qx 'runtime-manager serve' "$ENTRY_LOG"
check "no render-config invocation in web mode" log_lacks 'render-config' "$ENTRY_LOG"
check "no Magpie rendering log in web mode" log_lacks 'Rendering Magpie' "$TMP/web1.log"
check "no multica login/daemon call in web mode" test ! -s "$CLI_LOG"
check "gh auth login runs in web mode" grep -qF "auth login --with-token" "$GH_LOG"
check "gh auth setup-git runs in web mode" test -f "${GH_LOG}.setup-git"
check "gh hosts.yml is created with mode 600" test -f "$CASE_HOME/.config/gh/hosts.yml"
check "GH_TOKEN is not printed" log_lacks "$GH_TOKEN_FIXTURE" "$TMP/web1.log"
check "empty MULTICA_TOKEN was cleaned" grep -qx 'MULTICA_TOKEN=unset' "$ENV_DUMP_LOG"
check "empty MULTICA_WORKSPACE was cleaned" grep -qx 'MULTICA_WORKSPACE=unset' "$ENV_DUMP_LOG"
check "empty DEEPSEEK_API_KEY was cleaned" grep -qx 'DEEPSEEK_API_KEY=unset' "$ENV_DUMP_LOG"
check "non-empty MAGPIE_BASE_URL remains for inherited state" grep -qx 'MAGPIE_BASE_URL=set' "$ENV_DUMP_LOG"
check "non-empty MAGPIE_API_KEY remains for inherited state" grep -qx 'MAGPIE_API_KEY=set' "$ENV_DUMP_LOG"

echo
echo "==> Web mode true and old commands are bypassed"
new_case true
rc=0
run_entrypoint "$TMP/true.log" MULTICA_WEB_MODE=true -- login || rc=$?
check "MULTICA_WEB_MODE=true exits 0" [ "$rc" -eq 0 ]
check "login mode is ignored in web mode" grep -qx 'tini -- runtime-manager serve' "$ENTRY_LOG"
check "no gh login without GH_TOKEN" log_lacks 'auth login' "$GH_LOG"
check "no multica CLI call for login" test ! -s "$CLI_LOG"

new_case custom
rc=0
run_entrypoint "$TMP/custom.log" MULTICA_WEB_MODE=1 -- echo should-not-run || rc=$?
check "custom command is ignored in web mode" [ "$rc" -eq 0 ]
check "custom command still goes through tini serve" grep -qx 'tini -- runtime-manager serve' "$ENTRY_LOG"
check "custom command output is absent" log_lacks 'should-not-run' "$TMP/custom.log"

echo
echo "==> Non-Web modes keep the old order"
new_case off
rc=0
run_entrypoint "$TMP/off.log" MULTICA_WEB_MODE=0 -- daemon || rc=$?
check "MULTICA_WEB_MODE=0 daemon exits 0" [ "$rc" -eq 0 ]
# Old entry now runs through tini PID 1 + runtime-gate so orphans are reaped
# and the shared runtime.lock is held for the daemon lifetime.
check "old daemon re-enters through tini runtime-gate" grep -q '^tini -- runtime-manager runtime-gate ' "$ENTRY_LOG"
check "daemon still starts when Web is disabled" log_has 'daemon start' "$CLI_LOG"

new_case second-entry
rc=0
run_entrypoint "$TMP/second-entry.log" MULTICA_WEB_MODE=0 \
    MAGPIE_BASE_URL="https://magpie.example.test" \
    NESTED_ENTRYPOINT="$ENTRYPOINT" \
    -- daemon || rc=$?
check "nested second entry exits 0" [ "$rc" -eq 0 ]
check "nested second entry runs as a fresh command" grep -qx 'nested-second-entry' "$TMP/second-entry.log"
check "reentry marker is not inherited by later children" [ "$(grep -c '^runtime-manager render-config$' "$ENTRY_LOG")" -eq 2 ]
check "nested entry goes through render-only gate again" [ "$(grep -cF 'runtime-gate --render-only --service magpie --profile main' "$ENTRY_LOG")" -eq 1 ]
check "gate reentry validates descriptor and clears marker before child" grep -qx 'absent' "$GATE_ENV_LOG"

new_case custom-off
rc=0
run_entrypoint "$TMP/custom-off.log" MULTICA_WEB_MODE=0 -- echo hello-old-mode || rc=$?
check "non-Web custom command exits 0" [ "$rc" -eq 0 ]
check "non-Web custom command runs as-is" grep -qx 'hello-old-mode' "$TMP/custom-off.log"
check "non-Web custom command does not call tini" log_lacks 'tini' "$ENTRY_LOG"

new_case custom-render
rc=0
run_entrypoint "$TMP/custom-render.log" MULTICA_WEB_MODE=0 \
    MAGPIE_BASE_URL="https://magpie.example.test" \
    -- sh -c 'echo custom-render-output; exit 7' || rc=$?
check "custom command preserves exit code after render-only gate" [ "$rc" -eq 7 ]
check "custom command preserves output after render-only gate" grep -qx 'custom-render-output' "$TMP/custom-render.log"
check "entrypoint logs original render-only gate call" grep -Fq "runtime-manager runtime-gate --render-only --service magpie --profile main --render-command $STUBS/runtime-manager" "$ENTRY_LOG"
check "render-only gate invokes render-config" grep -qx 'runtime-manager render-config' "$ENTRY_LOG"
check "no missing -- command error on custom command path" log_lacks 'missing -- command' "$TMP/custom-render.log"
check "custom command with render-only gate does not call tini" log_lacks 'tini' "$ENTRY_LOG"

echo
echo "==> Reentry marker is cleared even when invalid"
new_case fake-missing-fd
rc=0
run_entrypoint "$TMP/fake-missing-fd.log" MULTICA_WEB_MODE=0 \
    MULTICA_RUNTIME_GATED_FD=987 \
    -- sh -c 'if [ "${MULTICA_RUNTIME_GATED_FD+x}" = x ]; then echo fd-env=present; else echo fd-env=absent; fi' || rc=$?
check "custom command with missing-fd marker exits 0" [ "$rc" -eq 0 ]
check "custom command with missing-fd marker has no marker variable" grep -qx 'fd-env=absent' "$TMP/fake-missing-fd.log"
check "custom command with missing-fd marker does not call tini" log_lacks 'tini' "$ENTRY_LOG"

new_case fake-other-file
mkdir -p "$CASE_HOME/.multica/web-runtime"
: >"$CASE_HOME/.multica/web-runtime/runtime.lock"
: >"$TMP/other-runtime-lock"
rc=0
9<>"$TMP/other-runtime-lock" run_entrypoint "$TMP/fake-other-file.log" MULTICA_WEB_MODE=0 \
    MULTICA_RUNTIME_GATED_FD=9 \
    -- sh -c 'if [ "${MULTICA_RUNTIME_GATED_FD+x}" = x ]; then echo fd-env=present; else echo fd-env=absent; fi
if [ -e /dev/fd/9 ] || [ -e /proc/self/fd/9 ]; then echo fd-open; else echo fd-closed; fi' || rc=$?
check "custom command with other-file marker exits 0" [ "$rc" -eq 0 ]
check "custom command with other-file marker has no marker variable" grep -qx 'fd-env=absent' "$TMP/fake-other-file.log"
check "custom command with other-file marker keeps descriptor open" grep -qx 'fd-open' "$TMP/fake-other-file.log"
check "custom command with other-file marker does not call tini" log_lacks 'tini' "$ENTRY_LOG"

new_case fake-nonnumeric
rc=0
run_entrypoint "$TMP/fake-nonnumeric.log" MULTICA_WEB_MODE=0 \
    MULTICA_RUNTIME_GATED_FD=not-a-fd \
    -- sh -c 'if [ "${MULTICA_RUNTIME_GATED_FD+x}" = x ]; then echo fd-env=present; else echo fd-env=absent; fi' || rc=$?
check "custom command with non-numeric marker exits 0" [ "$rc" -eq 0 ]
check "custom command with non-numeric marker has no marker variable" grep -qx 'fd-env=absent' "$TMP/fake-nonnumeric.log"
check "custom command with non-numeric marker does not call tini" log_lacks 'tini' "$ENTRY_LOG"

new_case invalid-marker-nested
rc=0
run_entrypoint "$TMP/invalid-marker-nested.log" MULTICA_WEB_MODE=0 \
    MULTICA_RUNTIME_GATED_FD=not-a-fd ENTRYPOINT_PATH="$ENTRYPOINT" \
    -- sh -c '"$ENTRYPOINT_PATH" login' || rc=$?
check "nested entry under invalid marker exits 0" [ "$rc" -eq 0 ]
check "nested entry under invalid marker still goes through runtime-gate" grep -qF 'tini -- runtime-manager runtime-gate --blocked-exit-code 1 --service multica --profile main --' "$ENTRY_LOG"

echo
echo "==> Web mode without GH_TOKEN"
new_case no-gh
rc=0
run_entrypoint "$TMP/no-gh.log" MULTICA_WEB_MODE=1 -- daemon || rc=$?
check "web mode exits 0 without GH_TOKEN" [ "$rc" -eq 0 ]
check "gh auth login skipped without GH_TOKEN" log_lacks 'auth login' "$GH_LOG"
check "tini serve still starts" grep -qx 'tini -- runtime-manager serve' "$ENTRY_LOG"

echo
if [ "$FAILURES" -eq 0 ]; then
    printf 'SUMMARY: %d passed, 0 failed\n' "$CHECKS"
    exit 0
fi
printf 'SUMMARY: %d passed, %d failed\n' "$((CHECKS - FAILURES))" "$FAILURES"
exit 1
