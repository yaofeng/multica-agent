#!/usr/bin/env bash
#
# Run the fake-DOM frontend harness locally against internal/web/static/app.js.
# Prefers Node; falls back to JavaScriptCore's jsc when Node is unavailable.
# --self-test verifies a deliberately failing scenario exits non-zero.
#
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

fail() { echo "FAIL: $*" >&2; exit 1; }

HARNESS="$ROOT/tests/frontend_confirm_harness.js"
APP="$ROOT/internal/web/static/app.js"

find_jsc() {
    if [ -n "${JSC_BIN:-}" ] && [ -x "$JSC_BIN" ]; then
        printf '%s\n' "$JSC_BIN"
        return 0
    fi
    if command -v jsc >/dev/null 2>&1; then
        command -v jsc
        return 0
    fi
    local candidate
    for candidate in \
        /System/Library/Frameworks/JavaScriptCore.framework/Versions/A/Helpers/jsc \
        /System/Library/Frameworks/JavaScriptCore.framework/Versions/Current/Helpers/jsc \
        /usr/libexec/jsc; do
        if [ -x "$candidate" ]; then
            printf '%s\n' "$candidate"
            return 0
        fi
    done
    return 1
}

run_harness() {
    local harness="$1" app="$2"
    if command -v node >/dev/null 2>&1; then
        node "$harness" "$app"
        return
    fi
    local jsc out rc=0
    jsc="$(find_jsc || true)"
    [ -n "$jsc" ] || fail "neither node nor JavaScriptCore jsc is available"
    out="$(mktemp "${TMPDIR:-/tmp}/frontend-harness-output.XXXXXX")"
    "$jsc" "$harness" "$app" >"$out" 2>&1 || rc=$?
    cat "$out"
    if [ "$rc" -ne 0 ]; then
        rm -f "$out"
        return "$rc"
    fi
    # JavaScriptCore's jsc returns 0 even when the harness calls quit(1), so the
    # fallback treats an explicit FAIL line or missing completion marker as a
    # failing run.
    if grep -Eq '^FAIL: ' "$out" || ! grep -Fq 'PASS: frontend harness complete (' "$out"; then
        rm -f "$out"
        echo "FAIL: JavaScriptCore fallback reported a failing harness scenario" >&2
        return 1
    fi
    rm -f "$out"
    return 0
}

self_test() {
    local tmp
    tmp="$(mktemp -d "${TMPDIR:-/tmp}/frontend-harness-selftest.XXXXXX")"
    SELF_TEST_TMP="$tmp"
    trap 'if [ -n "${SELF_TEST_TMP:-}" ]; then rm -rf -- "$SELF_TEST_TMP"; fi' EXIT
    mkdir -p "$tmp/tests" "$tmp/internal/web/static"
    cp "$ROOT/tests/test-frontend-harness.sh" "$tmp/tests/test-frontend-harness.sh"
    chmod +x "$tmp/tests/test-frontend-harness.sh"
    : > "$tmp/internal/web/static/app.js"
    cat > "$tmp/tests/frontend_confirm_harness.js" <<'JS'
(function () {
  var message = "FAIL: deliberate self-test scenario";
  if (typeof print === "function") {
    print(message);
    quit(1);
  }
  console.error(message);
  process.exitCode = 1;
})();
JS
    local rc=0
    "$tmp/tests/test-frontend-harness.sh" >"$tmp/out" 2>&1 || rc=$?
    if [ "$rc" -eq 0 ]; then
        fail "self-test: deliberately failing scenario exited 0"
    fi
    grep -Fq "FAIL: deliberate self-test scenario" "$tmp/out" || fail "self-test: failing scenario output missing"
    echo "PASS: frontend harness self-test returns nonzero for a failing scenario"
}

case "${1:-}" in
    "") run_harness "$HARNESS" "$APP" ;;
    --self-test) self_test ;;
    -h|--help) echo "usage: $0 [--self-test]" ;;
    *) fail "unknown argument: $1" ;;
esac
