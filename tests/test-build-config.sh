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

WEB_COMPOSE="$ROOT/docker-compose.web.yml"
[ -f "$WEB_COMPOSE" ] || fail "docker-compose.web.yml is missing"
if grep -Eq '^[[:space:]]*(ports|secrets):' "$ROOT/docker-compose.yml"; then
    fail "base docker-compose.yml must not publish ports or declare secrets"
fi
if grep -Fq './data/web' "$ROOT/docker-compose.yml"; then
    fail "base docker-compose.yml must not mount ./data/web"
fi
grep -Fq '127.0.0.1:' "$WEB_COMPOSE" || fail "web overlay must publish on 127.0.0.1"
grep -Fq 'MULTICA_WEB_LISTEN: ":8443"' "$WEB_COMPOSE" || fail "web overlay must fix the container listen port at 8443"
if grep -Fq 'MULTICA_WEB_LISTEN:' "$WEB_COMPOSE" && grep -Fq '${MULTICA_WEB_LISTEN' "$WEB_COMPOSE"; then
    fail "web overlay must not override the fixed listener with MULTICA_WEB_LISTEN"
fi
if grep -Fq '0.0.0.0' "$WEB_COMPOSE"; then
    fail "web overlay must not publish on all interfaces"
fi
grep -Fq 'source: ./data/web' "$WEB_COMPOSE" || fail "web overlay must mount the ./data/web directory"
grep -Fq 'target: /var/lib/multica-web' "$WEB_COMPOSE" || fail "web overlay must mount the state directory at /var/lib/multica-web"
grep -Fq 'source: ./secrets/web' "$WEB_COMPOSE" || fail "web overlay must mount the secrets/web directory"
grep -Fq 'target: /run/secrets' "$WEB_COMPOSE" || fail "web overlay must mount secrets/web at /run/secrets"
grep -Fq 'source: ./secrets/web-tls' "$WEB_COMPOSE" || fail "web overlay must mount the TLS directory"
grep -Fq 'target: /run/web-tls' "$WEB_COMPOSE" || fail "web overlay must mount secrets/web-tls at /run/web-tls"
if grep -Fq 'source: ./secrets/web/web_master' "$WEB_COMPOSE" \
    || grep -Fq 'source: ./secrets/web/web_admin_digest' "$WEB_COMPOSE" \
    || grep -Fq 'source: ./data/web-host/admin-password.digest' "$WEB_COMPOSE"; then
    fail "web overlay must mount the whole secrets directory, not individual digest/master files"
fi
grep -Fq 'create_host_path: false' "$WEB_COMPOSE" || fail "web overlay must not create host paths"
if grep -Fq './data/web-host/admin-password.txt' "$WEB_COMPOSE"; then
    fail "web overlay must not mount the host password original"
fi
grep -Fq 'web-init:' "$WEB_COMPOSE" || fail "web overlay must declare a dedicated web-init service"
grep -Fq 'profiles: ["web-init"]' "$WEB_COMPOSE" || fail "web-init service must be behind the web-init profile"
grep -Fq 'entrypoint: ["/usr/local/bin/runtime-manager"]' "$WEB_COMPOSE" || fail "web-init must use runtime-manager as entrypoint"
grep -Fq 'command: ["web-init"]' "$WEB_COMPOSE" || fail "web-init service must run the web-init subcommand"
grep -Fq 'network_mode: "none"' "$WEB_COMPOSE" || fail "web-init must run without network access"
grep -Fq 'user: "1000:1000"' "$WEB_COMPOSE" || fail "web-init must run as image user 1000:1000"
for target in /host-web /host-secrets /host-tls /host-state; do
    grep -Fq "target: $target" "$WEB_COMPOSE" || fail "web-init must mount $target"
done
grep -Fq 'docker-compose.web.yml' "$START" || fail "start.sh must layer docker-compose.web.yml for Web mode"
grep -Fq -- '--profile web-init run --rm --no-deps web-init' "$START" || fail "start.sh must run the web-init service"
grep -Fq 'web_dir_pristine' "$START" || fail "start.sh must check pristine Web directories before first initialization"
for dir in 'data/web-host' 'secrets/web' 'secrets/web-tls' 'data/web'; do
    grep -Fq "$dir" "$START" || fail "start.sh first-init check must inspect $dir"
done
grep -Fq 'multica_pat' "$START" || fail "start.sh first-init check must ignore the optional multica_pat file"
grep -Fq -- '--rotate-admin-password' "$START" || fail "start.sh must point operators to explicit password rotation"
grep -Fq 'ensure_web_host_dir' "$START" || fail "start.sh must create private Web directories safely"
grep -Fq 'chmod 700' "$START" || fail "start.sh must set Web directories to 0700"
grep -Fq 'chown 1000:1000' "$START" || fail "start.sh must hand root-created Web directories to image uid 1000"
grep -Fq 'dir_owner' "$START" || fail "start.sh must inspect ownership of pre-existing Web directories"
grep -Fq 'ensure_web_parent_dir' "$START" || fail "start.sh must leave the shared secrets parent uninitialized"
grep -Fq -- '--log-driver none' "$START" || fail "start.sh password read command must disable the Docker log driver"
grep -Fq "never chmods or chowns a pre-existing directory" "$START" || fail "start.sh must never chmod/chown pre-existing directories, including under root"
test -x "$ROOT/tests/test-start-web-dirs.sh" || fail "tests/test-start-web-dirs.sh must exist"
if grep -Fq 'admin-password.digest' "$START"; then
    fail "start.sh still uses the old single-file digest layout"
fi
if grep -Eq '(^|[[:space:]])touch[[:space:]].*(web|secret)' "$START"; then
    fail "start.sh must not create placeholder secret files"
fi
grep -Fq 'MULTICA_WEB_MODE' "$START" || fail "start.sh must detect explicit Web mode"
grep -Fq 'tini -- runtime-manager serve' "$ROOT/scripts/entrypoint.sh" || fail "web entrypoint must exec tini supervising runtime-manager serve"
if grep -Fq 'CHANGE_ME' "$ROOT/.env.example"; then fail "unexpected placeholder"; fi
grep -Fq 'data/web-host/admin-password.txt' "$ROOT/.env.example" || fail ".env.example must describe the host password layout"
grep -Fq 'secrets/web' "$ROOT/.env.example" || fail ".env.example must describe the secrets/web layout"
grep -Fq 'web_master' "$ROOT/.env.example" || fail ".env.example must describe the secrets/web master key layout"
grep -Fq 'web-init' "$ROOT/.env.example" || fail ".env.example must document explicit web-init recovery"
grep -Fq -- '--rotate-admin-password' "$ROOT/.env.example" || fail ".env.example must document explicit password rotation"
grep -Fq 'multica_pat' "$ROOT/.env.example" || fail ".env.example must document the optional multica_pat injection point"
grep -Fq 'data/web-host/.web-init.lock' "$ROOT/.env.example" || fail ".env.example must list the regular .web-init.lock exemption"
grep -Fq 'created and retained as 0600 by' "$ROOT/.env.example" || fail ".env.example must document that web-init creates and retains the lock"
grep -Fq 'pre-existing' "$ROOT/.env.example" || fail ".env.example must describe pre-existing foreign-owned directory handling"
grep -Fq 'non-1000 host user' "$ROOT/.env.example" || fail ".env.example must describe non-1000 host user first-time directory creation"
grep -Fq 'chmodded 0700' "$ROOT/.env.example" || fail ".env.example must state new directories are chmodded 0700"

README="$ROOT/README.md"
grep -Fq 'web-init' "$README" || fail "README must document web-init"
grep -Fq 'WEB_BROWSER_PASSWORD_READ_CMD' "$README" || fail "README must document the no-sudo password read command"
grep -Fq -- '--profile web-init run --rm --no-deps web-init' "$README" || fail "README must document explicit web-init recovery"
grep -Fq 'tests/e2e-web-a.sh' "$README" || fail "README must document e2e-web-a.sh"
grep -Fq 'tests/web-browser-start.sh' "$README" || fail "README must document web-browser-start.sh"
grep -Fq 'UID 1000' "$README" || fail "README must document the Linux UID rules"
grep -Fq '任何已存在目录' "$README" || fail "README must state pre-existing directories are never chmod/chowned under root either"
grep -Fq 'state.json' "$README" || fail "README must document state.json handling"
grep -Fq -- '--rotate-admin-password' "$README" || fail "README must document explicit password rotation"
grep -Fq -- '--force-recreate runtime' "$README" || fail "README must document the concrete restart command after rotation"
grep -Fq '旧口令仍能登录' "$README" || fail "README must explain rotation activation timing before restart"
grep -Fq '两次写入之间' "$README" || fail "README must explain interrupted rotation recovery"
grep -Fq -- '--user 1000:1000' "$README" || fail "README password read command must use image uid 1000"
grep -Fq -- '--log-driver none' "$README" || fail "README password read command must disable the Docker log driver"
grep -Fq 'secrets/web/multica_pat' "$README" || fail "README must document the optional host PAT path"
grep -Fq '/run/secrets/multica_pat' "$README" || fail "README must document the optional container PAT path"
grep -Fq 'runtime.lock' "$README" || fail "README must document the global runtime lock semantics"
grep -Fq 'MULTICA_PROFILE' "$README" || fail "README must document marker profile semantics for MULTICA_PROFILE"
grep -Fq '需人工恢复' "$README" || fail "README must document profile-conflict manual recovery reporting"
grep -Fq 'takeover.json' "$README" || fail "README must document the per-service takeover marker"
grep -Fq 'install -d -o 1000 -g 1000 -m 0700' "$README" || fail "README must show how to prepare 1000:1000 0700 directories"
grep -Fq '421' "$README" || fail "README must document loopback Host restriction (421)"
grep -Fq 'socat' "$README" || fail "README must document the local loopback forward example"
grep -Fq 'data/web-host/.web-init.lock' "$README" || fail "README must document the deployment-local web-init lock"
grep -Fq '只读降级' "$README" || fail "README must document serve read-only degradation"
grep -Fq '不读取也不解析' "$README" || fail "README must state web-init does not parse the state snapshot"
grep -Fq '仅在“只有口令、缺少摘要”' "$README" || fail "README must scope generated-password format validation to the digest-fill branch"
grep -Fq '成对存在时不做生成' "$README" || fail "README must state a complete password/digest pair is verified by digest"
grep -Fq '是否自动初始化只取决于四个 Web 目录能否' "$README" || fail "README must separate auto-init readability from directory ownership"
grep -Fq 'macOS/Windows 不提示' "$README" || fail "README must state current-user ownership warnings are Linux-only"
grep -Fq '所有新建叶目录一律 `chmod 700`' "$README" || fail "README must state all newly created leaf directories are chmodded 0700"
grep -Fq '它只准备口令所在' "$README" || fail "README must state rotation only prepares password/digest directories"
grep -Fq '不是产品配置项' "$README" || fail "README must state WEB_BIND_ADDR is test-scripts-only"
grep -Fq -- '--log-driver none' "$ROOT/tests/e2e-web-a.sh" || fail "e2e password readers must use --log-driver none"
grep -Fq 'multica_pat' "$WEB_COMPOSE" || fail "web overlay comments must document the optional multica_pat injection point"
if python3 - "$README" <<'PY'
import re
import sys
text = open(sys.argv[1], encoding="utf-8").read()
for match in re.finditer(r"```[^\n]*\n(.*?)```", text, re.S):
    block = match.group(1)
    if "$(" in block:
        raise SystemExit("README code block contains $()")
    if "`" in block:
        raise SystemExit("README code block contains a shell backtick")
    if "rm -rf" in block:
        raise SystemExit("README code block contains rm -rf")
PY
then
    :
else
    fail "README example commands must not contain \$(), shell backticks or rm -rf"
fi

E2E_WEB="$ROOT/tests/e2e-web-a.sh"
[ -f "$E2E_WEB" ] || fail "tests/e2e-web-a.sh is missing"
grep -Fq 'password_read_stdout' "$E2E_WEB" || fail "e2e-web-a.sh must read the password through a disposable same-image container"
grep -Fq -- '--user 1000:1000' "$E2E_WEB" || fail "e2e-web-a.sh helper containers must use image uid 1000"
grep -Fq -- '--data-urlencode "password@-"' "$E2E_WEB" || fail "e2e-web-a.sh must pipe the password into the login client"
grep -Fq 'password_matches_digest_check' "$E2E_WEB" || fail "e2e-web-a.sh must compare password and digest inside a container"
grep -Fq 'password_absent_from_files' "$E2E_WEB" || fail "e2e-web-a.sh must check password absence inside a container"
grep -Fq 'digest_does_not_contain_password' "$E2E_WEB" || fail "e2e-web-a.sh must check digest contents inside a container"
if grep -Eq 'container_cat_file|ADMIN_PASSWORD|MASTER_VALUE|DIGEST_LINE|KEY_CONTENT|read_password_via_image' "$E2E_WEB"; then
    fail "e2e-web-a.sh must not capture password, digest, master key or private key in host variables"
fi
grep -Fq 'remove_tmp_tree' "$E2E_WEB" || fail "e2e-web-a.sh must clean up container-owned temp trees in a container"
grep -Fq 'handle_tmp_cleanup' "$E2E_WEB" || fail "e2e-web-a.sh must centralize bounded temporary cleanup handling"
grep -Fq 'temporary cleanup left residual path' "$E2E_WEB" || fail "e2e-web-a.sh cleanup must report residual paths"
grep -Fq 'kept temporary directory:' "$E2E_WEB" || fail "e2e-web-a.sh must report the retained E2E_KEEP_TMP=1 path"
grep -Fq -- '--self-test' "$E2E_WEB" || fail "e2e-web-a.sh must provide hermetic cleanup self-tests"
grep -Fq 'prepare_self_test_docker_stub' "$E2E_WEB" || fail "e2e-web-a.sh --self-test must isolate Docker behind a recording stub"
grep -Fq 'DOCKER_STUB_RUN_RC' "$E2E_WEB" || fail "e2e-web-a.sh --self-test must cover Docker success and failure paths"
grep -Fq 'could not confirm containers were cleaned up' "$E2E_WEB" || fail "e2e-web-a.sh cleanup must fail when docker ps cannot confirm cleanup"
grep -Fq 'web-init' "$E2E_WEB" || fail "e2e-web-a.sh must exercise the web-init Compose service"
grep -Fq -- '--rotate-admin-password' "$E2E_WEB" || fail "e2e-web-a.sh must exercise explicit password rotation"
grep -Fq 'digest-only-password-missing' "$E2E_WEB" || fail "e2e-web-a.sh must cover digest-only recovery"
grep -Fq 'password-digest-mismatch' "$E2E_WEB" || fail "e2e-web-a.sh must cover mismatched password/digest"
grep -Fq 'password-and-digest-missing' "$E2E_WEB" || fail "e2e-web-a.sh must cover both-missing initialized deployment"
grep -Fq 'interrupted between the password and digest writes' "$E2E_WEB" || fail "e2e-web-a.sh must assert rotation guidance for interrupted writes"
grep -Fq 'json_failure_summary' "$E2E_WEB" || fail "e2e-web-a.sh must sanitize JSON failure diagnostics"
grep -Fq -- 'compose_cmd logs --no-color --no-log-prefix runtime' "$E2E_WEB" || fail "e2e-web-a.sh must capture logs without Compose per-line prefixes"
grep -Fq 'strip_log_prefixes' "$E2E_WEB" || fail "e2e-web-a.sh leak checker must strip per-line log prefixes"
grep -Fq 'control-prefixed.log' "$E2E_WEB" || fail "e2e-web-a.sh must include a per-line prefixed PEM negative control"
grep -Fq 'cookie_attribute_summary' "$E2E_WEB" || fail "e2e-web-a.sh must not echo raw cookie headers on failure"
grep -Fq 'assert_redirect_to_root' "$E2E_WEB" || fail "e2e-web-a.sh must assert redirect targets without echoing Location values"
if grep -Eq 'assert_eq .*header_value .*"Location"' "$E2E_WEB"; then
    fail "e2e-web-a.sh must not compare redirect Location values through assert_eq"
fi
if grep -Fq 'head -c' "$E2E_WEB"; then
    fail "e2e-web-a.sh must not print raw response snippets in failures"
fi
if grep -Eq 'fail .*\$\(head -c|fail .*\$\(cat |fail .*\$\(grep -i .*set-cookie' "$E2E_WEB"; then
    fail "e2e-web-a.sh failure branches must not print raw bodies, logs or cookie headers"
fi
grep -Fq 'state snapshot bytes unchanged' "$E2E_WEB" || fail "e2e-web-a.sh must assert snapshot bytes are unchanged"
grep -Fq 'state snapshot mtime unchanged' "$E2E_WEB" || fail "e2e-web-a.sh must assert snapshot mtime is unchanged"
grep -Fq -- '--user 1000:1000' "$ROOT/tests/web-browser-start.sh" || fail "web-browser-start.sh password read command must use image uid 1000"
grep -Fq -- '--log-driver none' "$ROOT/tests/web-browser-start.sh" || fail "web-browser-start.sh password read command must disable the Docker log driver"
grep -Eq 'docker run --rm --log-driver none --user 1000:1000' "$ROOT/tests/e2e-web-a.sh" || fail "e2e-web-a.sh password read helpers must disable the Docker log driver"
[ "$(grep -Fc -- '--log-driver none' "$ROOT/tests/e2e-web-a.sh")" -ge 5 ] || fail "e2e-web-a.sh password readers must all disable the Docker log driver"

echo "PASS: build configuration invariants"
