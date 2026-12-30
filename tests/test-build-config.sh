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
for lock_var in NODE_VERSION NODE_ARCH NODE_SHA256 GO_VERSION GO_ARCH GO_SHA256 GH_VERSION GH_ARCH GH_SHA256 MULTICA_VERSION CLAUDE_CODE_VERSION DSH_VERSION; do
    eval "lock_val=\${$lock_var:-}"
    [ -n "$lock_val" ] || fail "$lock_var not locked in scripts/versions.env"
done
[ "$CLAUDE_CODE_VERSION" = "2.1.358" ] || fail "CLAUDE_CODE_VERSION default must stay pinned to 2.1.358 (modelPicker + behavesAs support)"
[ "$DSH_VERSION" = "0.3.0-rc.5" ] || fail "DSH_VERSION default must stay pinned to installable 0.3.0-rc.5 (registry latest is prerelease-only)"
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

code_without_comments() {
    awk '!/^[[:space:]]*#/ { print }' "$1"
}

legacy_version_usage() {
    python3 - "$@" <<'PY'
import re
import sys

# A legacy invocation is a Multica executable (plain, a path, or a variable)
# followed by the bare `version` subcommand. Paths and quoted standalone
# variables are accepted; command substitutions are parsed separately so an
# explanation string containing $(...) cannot turn prose into a match, and the
# text inside the substitution is still inspected as shell code.
path_multica = re.compile(r'^(?:[A-Za-z0-9_.$~{}/-]*/)?multica$')
standalone_var = re.compile(r'^\$(?:\w+|\{[^}]+\})$')
legacy = re.compile(
    r'(?<![\w./-])'
    r'(?:'
    r'"?[A-Za-z0-9_.$~{}/-]*/multica"?'
    r'|"?multica"?'
    r'|"?\$(?:\w+|\{[^}]+\})"?'
    r')'
    r'\s+version(?![\w-])'
)

def scrub_and_collect(text):
    fragments = []
    out = []
    i = 0
    n = len(text)
    while i < n:
        ch = text[i]
        if ch == '#' and (i == 0 or text[i - 1].isspace()):
            break
        if ch == "'":
            j = text.find("'", i + 1)
            if j == -1:
                i = n
            else:
                i = j + 1
            out.append("''")
            continue
        if ch == '"':
            content = []
            j = i + 1
            closed = False
            while j < n:
                c = text[j]
                if c == '\\' and j + 1 < n:
                    content.append(c)
                    content.append(text[j + 1])
                    j += 2
                    continue
                if c == '"':
                    closed = True
                    j += 1
                    break
                if c == '$' and j + 1 < n and text[j + 1] == '(':
                    inner, end = read_substitution(text, j)
                    fragments.extend(scrub_and_collect(inner))
                    content.append('__SUBST__')
                    j = end
                    continue
                if c == '`':
                    end = find_backtick_end(text, j)
                    fragments.extend(scrub_and_collect(text[j + 1:end]))
                    content.append('__SUBST__')
                    j = end + 1
                    continue
                content.append(c)
                j += 1
            if not closed:
                i = n
            else:
                i = j
            value = ''.join(content)
            if standalone_var.fullmatch(value) or path_multica.fullmatch(value):
                out.append('"' + value + '"')
            else:
                out.append('""')
            continue
        if ch == '$' and i + 1 < n and text[i + 1] == '(':
            inner, end = read_substitution(text, i)
            fragments.extend(scrub_and_collect(inner))
            out.append('__SUBST__')
            i = end
            continue
        if ch == '`':
            end = find_backtick_end(text, i)
            fragments.extend(scrub_and_collect(text[i + 1:end]))
            out.append('__SUBST__')
            i = end + 1
            continue
        out.append(ch)
        i += 1
    fragments.append(''.join(out))
    return fragments

def read_substitution(text, start):
    # start points at '$', text[start:start+2] == '$('
    depth = 1
    j = start + 2
    n = len(text)
    quote = None
    while j < n:
        c = text[j]
        if quote == "'":
            if c == "'":
                quote = None
        elif quote == '"':
            if c == '\\' and j + 1 < n:
                j += 2
                continue
            if c == '"':
                quote = None
            elif c == '$' and j + 1 < n and text[j + 1] == '(':
                depth += 1
                j += 2
                continue
            elif c == ')':
                depth -= 1
                if depth == 0:
                    return text[start + 2:j], j + 1
        else:
            if c == '\\' and j + 1 < n:
                j += 2
                continue
            if c in ("'", '"'):
                quote = c
            elif c == '$' and j + 1 < n and text[j + 1] == '(':
                depth += 1
                j += 2
                continue
            elif c == '(':
                depth += 1
            elif c == ')':
                depth -= 1
                if depth == 0:
                    return text[start + 2:j], j + 1
        j += 1
    return text[start + 2:], n

def find_backtick_end(text, start):
    j = start + 1
    n = len(text)
    while j < n:
        if text[j] == '\\' and j + 1 < n:
            j += 2
            continue
        if text[j] == '`':
            return j
        j += 1
    return n

matches = []
for path in sys.argv[1:]:
    with open(path, encoding="utf-8") as handle:
        for lineno, raw in enumerate(handle, 1):
            if raw.lstrip().startswith("#"):
                continue
            line = raw.rstrip("\r\n")
            for fragment in scrub_and_collect(line):
                if legacy.search(fragment):
                    matches.append(f"{path}:{lineno}: {line.strip()}")
                    break

if matches:
    print("\n".join(matches))
    sys.exit(1)
PY
}

grep -q 'scripts/versions.env' "$PREPARE" || fail "prepare.sh does not load scripts/versions.env"
grep -q 'MULTICA_VERSION' "$PREPARE" || fail "prepare.sh does not use the pinned MULTICA_VERSION"
grep -q 'CLAUDE_CODE_VERSION' "$PREPARE" || fail "prepare.sh does not use the pinned CLAUDE_CODE_VERSION"
if grep -Eq 'CLAUDE_CODE_VERSION:-' "$PREPARE"; then
    fail "prepare.sh must not allow environment overrides for the pinned CLAUDE_CODE_VERSION"
fi
grep -Fq '"@anthropic-ai/claude-code@${CLAUDE_CODE_VERSION}"' "$PREPARE" || fail "prepare.sh must pin the Claude Code npm package to CLAUDE_CODE_VERSION"
grep -q 'DSH_VERSION' "$PREPARE" || fail "prepare.sh does not use the pinned DSH_VERSION"
if grep -Eq 'DSH_VERSION:-' "$PREPARE"; then
    fail "prepare.sh must not allow environment overrides for the pinned DSH_VERSION"
fi
grep -Fq '"@deepseek-ai/dsh@${DSH_VERSION}"' "$PREPARE" || fail "prepare.sh must pin the DSH npm package to DSH_VERSION"
if grep -q 'releases/latest' "$PREPARE"; then
    fail "prepare.sh must not implicitly resolve releases/latest; MULTICA_VERSION defaults to scripts/versions.env"
fi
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

grep -q 'offline/build-inputs/go.env' "$DOCKERFILE" || fail "Dockerfile does not load the Go build input"
grep -q 'offline/build-inputs/node.env' "$DOCKERFILE" || fail "Dockerfile does not load the Node build input"
if grep -Eq '^[[:space:]]*COPY[[:space:]].*(scripts/versions\.env|offline/debs/?[[:space:]]|offline/gh/?[[:space:]]|offline/go/?[[:space:]]|offline/node-\*)' "$DOCKERFILE"; then
    fail "Dockerfile must not COPY shared versions.env or large offline installers"
fi
for mount_src in offline/debs offline/gh offline/go offline/node; do
    grep -q -- "--mount=type=bind,source=${mount_src}," "$DOCKERFILE" \
        || fail "Dockerfile does not bind-mount ${mount_src}"
done
grep -q -- '--mount=type=cache,target=/tmp/go-cache' "$DOCKERFILE" \
    || fail "Dockerfile does not cache the Go build directory"
grep -q 'GO_TARBALL' "$DOCKERFILE" || fail "Dockerfile does not reference the prepared Go tarball exactly"
grep -q 'NODE_TARBALL' "$DOCKERFILE" || fail "Dockerfile does not reference the prepared Node tarball exactly"
if grep -Eq 'go[0-9]+\.[0-9]+\.[0-9]+\.linux-amd64|ARG (GO_VERSION|NODE_VERSION)=' "$DOCKERFILE"; then
    fail "Dockerfile still hardcodes toolchain versions or allows ARG overrides"
fi
grep -q 'GO_ARCH' "$DOCKERFILE" || fail "Dockerfile does not verify the Go archive architecture"
grep -q 'build-inputs/go.env' "$PREPARE" || fail "prepare.sh does not generate the Go build input"
grep -q 'build-inputs/node.env' "$PREPARE" || fail "prepare.sh does not generate the Node build input"
grep -q 'GO_ARCH' "$PREPARE" || fail "prepare.sh does not record GO_ARCH in the Go build input"
grep -q 'NODE_ARCH' "$PREPARE" || fail "prepare.sh does not record NODE_ARCH in the Node build input"
grep -q 'NODE_DIR="$OFFLINE/node"' "$PREPARE" || fail "prepare.sh does not stage Node in offline/node/"
grep -q 'remove_stale_tarballs' "$PREPARE" || fail "prepare.sh does not clean stale toolchain tarballs"

grep -q 'scripts/versions.env' "$START" || fail "start.sh does not load scripts/versions.env"
grep -q 'GO_VERSION' "$START" || fail "start.sh does not derive the Go tarball from GO_VERSION"
grep -q 'NODE_ARCH' "$START" || fail "start.sh does not derive the Node tarball from NODE_ARCH"
grep -q 'NODE_TARBALL="offline/node/' "$START" || fail "start.sh does not use the per-tool Node tarball path"
if grep -q 'go1\.27\.5' "$START"; then
    fail "start.sh still hardcodes the Go tarball version"
fi

grep -q 'scripts/versions.env' "$VERIFY" || fail "verify-image.sh does not load scripts/versions.env"
grep -q 'GO_VERSION' "$VERIFY" || fail "verify-image.sh does not derive the Go tarball from GO_VERSION"
grep -q 'CLAUDE_CODE_VERSION' "$VERIFY" || fail "verify-image.sh does not check the pinned CLAUDE_CODE_VERSION"
grep -q 'claude --version' "$VERIFY" || fail "verify-image.sh must verify the image Claude Code version with claude --version"
if grep -q 'go1\.27\.5' "$VERIFY"; then
    fail "verify-image.sh still hardcodes the Go tarball version"
fi
grep -q -- '--no-build.*offline\|offline.*--no-build\|verify helper' "$VERIFY" || fail "verify-image.sh does not document/check helper asset requirements"
grep -Eq 'docker run --rm --log-driver none --network none --user ubuntu --entrypoint /bin/sh' "$VERIFY" || fail "verify-image.sh disposable inspection command must disable the Docker log driver"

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
grep -Fq 'MULTICA_WEB_SCHEME' "$WEB_COMPOSE" || fail "web overlay must pass MULTICA_WEB_SCHEME"
grep -Fq 'MULTICA_WEB_ALLOWED_HOSTS' "$WEB_COMPOSE" || fail "web overlay must pass MULTICA_WEB_ALLOWED_HOSTS"
grep -Fq 'web-init:' "$WEB_COMPOSE" || fail "web overlay must declare a dedicated web-init service"
grep -Fq 'profiles: ["web-init"]' "$WEB_COMPOSE" || fail "web-init service must be behind the web-init profile"
grep -Fq 'entrypoint: ["/usr/local/bin/runtime-manager"]' "$WEB_COMPOSE" || fail "web-init must use runtime-manager as entrypoint"
grep -Fq 'command: ["web-init"]' "$WEB_COMPOSE" || fail "web-init service must run the web-init subcommand"
WEB_INIT_BLOCK="$(awk '
    /^  web-init:[[:space:]]*$/ { inblock = 1; next }
    inblock && /^  [^[:space:]]/ { exit }
    inblock { print }
' "$WEB_COMPOSE")"
[ -n "$WEB_INIT_BLOCK" ] || fail "web-init service block must be present"
printf '%s\n' "$WEB_INIT_BLOCK" | grep -Fq 'environment:' || fail "web-init must declare environment"
printf '%s\n' "$WEB_INIT_BLOCK" | grep -Fq 'MULTICA_WEB_ALLOWED_HOSTS: "${MULTICA_WEB_ALLOWED_HOSTS:-}"' || fail "web-init must receive MULTICA_WEB_ALLOWED_HOSTS for certificate SAN generation"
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
test -x "$ROOT/tests/test-install-standalone.sh" || fail "tests/test-install-standalone.sh must exist"
INSTALLER="$ROOT/scripts/install-standalone.sh"
grep -Fq 'mv -Tf' "$INSTALLER" || fail "install-standalone.sh must replace current with no-target-directory mv"
if grep -Eq 'mv -f "\$LIB_ROOT/current\.tmp' "$INSTALLER"; then
    fail "install-standalone.sh must not mv a temporary link onto current without --no-target-directory"
fi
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
grep -Fq 'MULTICA_WEB_SCHEME' "$ROOT/.env.example" || fail ".env.example must document MULTICA_WEB_SCHEME"
grep -Fq 'MULTICA_WEB_ALLOWED_HOSTS' "$ROOT/.env.example" || fail ".env.example must document MULTICA_WEB_ALLOWED_HOSTS"
grep -Fq 'MULTICA_WEB_ALLOWED_TARGETS' "$ROOT/.env.example" || fail ".env.example must document MULTICA_WEB_ALLOWED_TARGETS"
grep -Fq 'HTTP 明文目标' "$ROOT/.env.example" || fail ".env.example must document the explicit HTTP target allowlist rule"
grep -Fq -- '--rotate-certificate' "$ROOT/.env.example" || fail ".env.example must document explicit certificate rotation"

README="$ROOT/README.md"
DOCS_DIR="$ROOT/docs"
[ -d "$DOCS_DIR" ] || fail "docs/ directory is missing"
grep -Fq 'web-init' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document web-init"
grep -Fq 'WEB_BROWSER_PASSWORD_READ_CMD' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document the no-sudo password read command"
grep -Fq -- '--profile web-init run --rm --no-deps web-init' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document explicit web-init recovery"
grep -Fq 'tests/e2e-web-a.sh' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document e2e-web-a.sh"
grep -Fq 'tests/web-browser-start.sh' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document web-browser-start.sh"
grep -Fq 'UID 1000' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document the Linux UID rules"
grep -Fq 'state.json' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document state.json handling"
grep -Fq -- '--rotate-admin-password' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document explicit password rotation"
grep -Fq -- '--rotate-certificate' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document explicit certificate rotation"
grep -Fq 'MULTICA_WEB_SCHEME' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document MULTICA_WEB_SCHEME"
grep -Fq 'MULTICA_WEB_ALLOWED_HOSTS' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document MULTICA_WEB_ALLOWED_HOSTS"
grep -Fq 'HTTP 明文目标' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document the explicit HTTP target allowlist rule"
grep -Fq -- '--force-recreate runtime' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document the concrete restart command after rotation"
grep -Fq -- '--user 1000:1000' "$README" "$DOCS_DIR"/*.md || fail "README or docs password read command must use image uid 1000"
grep -Fq -- '--log-driver none' "$README" "$DOCS_DIR"/*.md || fail "README or docs password read command must disable the Docker log driver"
grep -Fq 'secrets/web/multica_pat' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document the optional host PAT path"
grep -Fq '/run/secrets/multica_pat' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document the optional container PAT path"
grep -Fq 'runtime.lock' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document the global runtime lock semantics"
grep -Fq 'MULTICA_PROFILE' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document marker profile semantics for MULTICA_PROFILE"
grep -Fq 'takeover.json' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document the per-service takeover marker"
grep -Fq 'install -d -o 1000 -g 1000 -m 0700' "$README" "$DOCS_DIR"/*.md || fail "README or docs must show how to prepare 1000:1000 0700 directories"
grep -Fq '421' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document loopback Host restriction (421)"
grep -Fq 'socat' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document the local loopback forward example"
grep -Fq 'data/web-host/.web-init.lock' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document the deployment-local web-init lock"
grep -Fq -- '--log-driver none' "$ROOT/tests/e2e-web-a.sh" || fail "e2e password readers must use --log-driver none"
grep -Fq 'multica_pat' "$WEB_COMPOSE" || fail "web overlay comments must document the optional multica_pat injection point"
if python3 - "$README" "$DOCS_DIR" <<'PY'
import glob
import os
import re
import sys
files = [sys.argv[1]] + sorted(glob.glob(os.path.join(sys.argv[2], "*.md")))
for path in files:
    text = open(path, encoding="utf-8").read()
    for match in re.finditer(r"```[^\n]*\n(.*?)```", text, re.S):
        block = match.group(1)
        if "$(" in block:
            raise SystemExit(f"{os.path.basename(path)} code block contains $()")
        if "`" in block:
            raise SystemExit(f"{os.path.basename(path)} code block contains a shell backtick")
        if "rm -rf" in block:
            raise SystemExit(f"{os.path.basename(path)} code block contains rm -rf")
PY
then
    :
else
    fail "README/docs example commands must not contain \$(), shell backticks or rm -rf"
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
[ -x "$ROOT/tests/fake-multica" ] || fail "tests/fake-multica must be executable"
[ -x "$ROOT/tests/e2e-web-b.sh" ] || fail "tests/e2e-web-b.sh must be executable"
grep -Fq 'tests/fake-multica' "$ROOT/tests/e2e-web-b.sh" || fail "e2e-web-b.sh must use tests/fake-multica"
grep -Fq 'CONNECT' "$ROOT/tests/fake-multica" || fail "fake-multica login must use a real CONNECT tunnel"
grep -Fq 'kind=network_tls' "$ROOT/tests/fake-multica" || fail "fake-multica must cover the cert-error debug marker"
grep -Fq 'other-port' "$ROOT/tests/e2e-web-b.sh" || fail "e2e-web-b.sh must cover a proxy-rejected redirect"
grep -Fq 'need_login' "$ROOT/tests/e2e-web-b.sh" || fail "e2e-web-b.sh must cover saved/effective mismatch login state"
if grep -Eq '^[[:space:]]*(COPY|ADD)[[:space:]].*(tests/|fake-multica)' "$ROOT/Dockerfile"; then
    fail "Dockerfile must not copy tests or fake-multica into the image"
fi
grep -Fq 'MULTICA_CLI_VERSION' "$VERIFY" || fail "verify-image.sh must report/check the image Multica CLI version"
code_without_comments "$PREPARE" | grep -E '"[^"]+"[[:space:]]+--version' >/dev/null || fail "prepare.sh must probe Multica with --version"
code_without_comments "$DOCKERFILE" | grep -F 'multica --version' >/dev/null || fail "Dockerfile must verify Multica with --version"
code_without_comments "$VERIFY" | grep -F 'multica --version' >/dev/null || fail "verify-image.sh must verify Multica with --version"
legacy_matches=""
if ! legacy_matches="$(legacy_version_usage "$PREPARE" "$DOCKERFILE" "$VERIFY")"; then
    fail "Multica version checks must use the unified --version subcommand: ${legacy_matches}"
fi
[ "$MULTICA_VERSION" = "0.17.1" ] || fail "MULTICA_VERSION default must stay pinned to 0.17.1"
VERIFY_MULTICA_VERSIONS="$(sed -n 's/^MULTICA_VERIFIED_VERSIONS="\([^"]*\)"$/\1/p' "$VERIFY")"
[ -n "$VERIFY_MULTICA_VERSIONS" ] || fail "verify-image.sh must lock the verified Multica CLI version list"
case " $VERIFY_MULTICA_VERSIONS " in
    *" ${MULTICA_VERSION} "*) ;;
    *) fail "verify-image.sh verified list must include default MULTICA_VERSION ${MULTICA_VERSION}" ;;
esac
if python3 - "$ROOT/internal/web/multica_types.go" "$MULTICA_VERSION" <<'PY'
import re
import sys
text = open(sys.argv[1], encoding="utf-8").read()
match = re.search(r"var\s+VerifiedMulticaCLIVersions\s*=\s*\[\]string\s*\{([^}]*)\}", text, re.S)
if not match:
    print("VerifiedMulticaCLIVersions declaration not found", file=sys.stderr)
    sys.exit(1)
versions = re.findall(r'"([^"]+)"', match.group(1))
if sys.argv[2] not in versions:
    print(f"default MULTICA_VERSION {sys.argv[2]} missing from VerifiedMulticaCLIVersions {versions}", file=sys.stderr)
    sys.exit(1)
PY
then
    :
else
    fail "multica_types.go VerifiedMulticaCLIVersions must include default MULTICA_VERSION ${MULTICA_VERSION}"
fi
grep -Fq 'MULTICA_TOKEN_FILE' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document MULTICA_TOKEN_FILE override"
grep -Fq 'MULTICA_WORKSPACE_ID' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document takeover environment stripping"
grep -Fq 'MULTICA_DEBUG=1' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document CLI debug marker environment"
grep -Fq '服务端错误' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document the server error failure class"
grep -Fq 'mode.pending' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document pending transaction recovery"
grep -Fq '出口代理' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document the login egress proxy"
grep -Fq '目标未获核准' "$README" "$DOCS_DIR"/*.md || fail "README or docs must document the target-not-approved class"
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

WORKFLOW="$ROOT/.github/workflows/docker-publish.yml"
[ -f "$WORKFLOW" ] || fail "docker-publish workflow is missing"
grep -Fxq '  release:' "$WORKFLOW" || fail "docker-publish workflow must trigger on GitHub Release events"
grep -Fxq '    types: [published]' "$WORKFLOW" || fail "docker-publish workflow must trigger when a release is published"
if grep -Fxq '  push:' "$WORKFLOW"; then
    fail "docker-publish workflow must not also trigger on plain tag pushes"
fi
grep -Fq 'github.event.release.tag_name' "$WORKFLOW" || fail "docker-publish workflow must read the tag from the release event"
grep -Fq 'github.event.release.prerelease' "$WORKFLOW" || fail "docker-publish workflow must handle pre-releases"
grep -Fq 'ref: ${{ steps.version.outputs.tag }}' "$WORKFLOW" || fail "docker-publish workflow must check out the release tag"
grep -Fq 'contents: write' "$WORKFLOW" || fail "release workflow must allow uploading release assets"
grep -Fxq '  standalone:' "$WORKFLOW" || fail "workflow must publish the standalone bundle as a separate job"
grep -Fq 'actions/setup-go@v5' "$WORKFLOW" || fail "standalone job must install Go for building the bundle"
grep -Fq 'go-version-file: go.mod' "$WORKFLOW" || fail "standalone job must use the Go version from go.mod"
grep -Fq 'go mod vendor -o offline/vendor' "$WORKFLOW" || fail "standalone job must vendor Go modules offline"
grep -Fq 'scripts/build-standalone.sh' "$WORKFLOW" || fail "standalone job must call scripts/build-standalone.sh"
grep -Fq 'sha256sum -c' "$WORKFLOW" || fail "standalone job must verify the archive checksum before uploading"
grep -Fq 'gh release upload "$RELEASE_TAG"' "$WORKFLOW" || fail "standalone job must upload the bundle and checksum to the release"
[ -f "$DOCS_DIR/standalone.md" ] && grep -Fq 'multica-web-standalone-linux-amd64-<version>.tar.gz' "$DOCS_DIR/standalone.md" || fail "standalone docs must describe the automatic release assets"
[ -f "$DOCS_DIR/operations.md" ] && grep -Fq 'multica-web-standalone-linux-amd64-<version>.tar.gz' "$DOCS_DIR/operations.md" || fail "operations docs must describe the automatic release assets"

grep -Fq 'ARG APP_VERSION=dev' "$DOCKERFILE" || fail "Dockerfile must expose the APP_VERSION build arg for version injection"
grep -Fq 'internal/web.BuildVersion' "$DOCKERFILE" || fail "Dockerfile must inject internal/web.BuildVersion with ldflags"
grep -Fq 'internal/web.BuildVersion' "$ROOT/scripts/build-standalone.sh" || fail "build-standalone.sh must inject internal/web.BuildVersion with ldflags"
grep -Fq -- '--build-arg "APP_VERSION=${VERSION}"' "$WORKFLOW" || fail "workflow must pass the release version as APP_VERSION build arg"
grep -Fq 'APP_VERSION: ${APP_VERSION:-dev}' "$ROOT/docker-compose.yml" || fail "compose build must pass APP_VERSION (default dev) without breaking offline builds"

# Standalone releases must ship the same @multica-ai/dsh-runtime bundle as the
# Docker image, and the installer must wire it up for automatic profile setup.
DSH_BUNDLE_BUILD="$ROOT/scripts/build-dsh-bundle.sh"
[ -x "$DSH_BUNDLE_BUILD" ] || fail "scripts/build-dsh-bundle.sh must exist and be executable"
grep -Fq 'https://github.com/multica-ai/dsh-multica-runtime.git' "$DSH_BUNDLE_BUILD" || fail "build-dsh-bundle.sh must clone the same DSH runtime source as prepare.sh"
grep -Fq -- '--frozen-lockfile --config.strict-dep-builds=false' "$DSH_BUNDLE_BUILD" || fail "build-dsh-bundle.sh must install with the same pnpm flags as prepare.sh"
grep -Fq 'pnpm' "$DSH_BUNDLE_BUILD" || fail "build-dsh-bundle.sh must use pnpm"
grep -Fq 'pack --pack-destination' "$DSH_BUNDLE_BUILD" || fail "build-dsh-bundle.sh must pack the runtime bundle"
grep -Fq '"@multica-ai/dsh-runtime"' "$DSH_BUNDLE_BUILD" || fail "build-dsh-bundle.sh must verify the bundle package name"
grep -Fq 'setup-node@v4' "$WORKFLOW" || fail "standalone job must install Node.js for building the DSH runtime bundle"
grep -Fq "node-version: '24'" "$WORKFLOW" || fail "standalone job must use Node.js 24 for the DSH runtime bundle"
grep -Fq 'scripts/build-dsh-bundle.sh' "$WORKFLOW" || fail "standalone job must call scripts/build-dsh-bundle.sh"
grep -Fq -- '--with-dsh-bundle' "$WORKFLOW" || fail "standalone job must require the bundled DSH runtime tgz"
grep -Fq 'dsh-bundle/dsh-runtime.tgz' "$WORKFLOW" || fail "standalone job must verify the packaged DSH runtime tgz"
grep -Fq 'dsh-bundle/dsh-runtime.tgz' "$ROOT/scripts/build-standalone.sh" || fail "build-standalone.sh must package dsh-bundle/dsh-runtime.tgz"
grep -Fq -- '--with-dsh-bundle' "$ROOT/scripts/build-standalone.sh" || fail "build-standalone.sh must support requiring the DSH runtime bundle"
grep -Fq 'dsh-bundle/dsh-runtime.tgz' "$ROOT/scripts/install-standalone.sh" || fail "install-standalone.sh must install the bundled DSH runtime tgz"
grep -Fq 'MULTICA_DSH_PROFILE_BUNDLE' "$ROOT/scripts/install-standalone.sh" || fail "install-standalone.sh must configure MULTICA_DSH_PROFILE_BUNDLE"

# Standalone releases must also ship offline npm/pnpm repair bundles so a host
# without npm/pnpm can be repaired without root or network.
DEPS_BUNDLE_BUILD="$ROOT/scripts/build-dependency-bundles.sh"
[ -x "$DEPS_BUNDLE_BUILD" ] || fail "scripts/build-dependency-bundles.sh must exist and be executable"
grep -Fq '"npm@${NPM_OFFLINE_VERSION}"' "$DEPS_BUNDLE_BUILD" || fail "build-dependency-bundles.sh must pack npm"
grep -Fq '"pnpm@${PNPM_OFFLINE_VERSION}"' "$DEPS_BUNDLE_BUILD" || fail "build-dependency-bundles.sh must pack pnpm"
grep -Fq 'PNPM_OFFLINE_VERSION' "$DEPS_BUNDLE_BUILD" || fail "build-dependency-bundles.sh must pin the pure-JS pnpm version"
grep -Fq 'PNPM_OFFLINE_VERSION="10.34.10"' "$ROOT/scripts/versions.env" || fail "versions.env must pin PNPM_OFFLINE_VERSION to pnpm 10.34.10"
grep -Fq 'package/bin/npm-cli.js' "$DEPS_BUNDLE_BUILD" || fail "build-dependency-bundles.sh must verify npm-cli.js"
grep -Fq 'package/bin/pnpm.cjs' "$DEPS_BUNDLE_BUILD" || fail "build-dependency-bundles.sh must verify pnpm.cjs"
grep -Fq 'scripts/build-dependency-bundles.sh' "$WORKFLOW" || fail "standalone job must call scripts/build-dependency-bundles.sh"
grep -Fq 'offline/deps/npm.tgz' "$WORKFLOW" || fail "standalone job must verify deps/npm.tgz"
grep -Fq 'offline/deps/pnpm.tgz' "$WORKFLOW" || fail "standalone job must verify deps/pnpm.tgz"
grep -Fq -- '--with-deps' "$WORKFLOW" || fail "standalone job must require the bundled offline dependency tarballs"
grep -Fq 'deps/npm.tgz' "$WORKFLOW" || fail "standalone job must verify packaged deps/npm.tgz"
grep -Fq 'deps/pnpm.tgz' "$WORKFLOW" || fail "standalone job must verify packaged deps/pnpm.tgz"
grep -Fq -- '--with-deps' "$ROOT/scripts/build-standalone.sh" || fail "build-standalone.sh must support --with-deps"
grep -Fq 'deps/npm.tgz' "$ROOT/scripts/build-standalone.sh" || fail "build-standalone.sh must package deps/npm.tgz"
grep -Fq 'deps/pnpm.tgz' "$ROOT/scripts/build-standalone.sh" || fail "build-standalone.sh must package deps/pnpm.tgz"
grep -Fq 'DEPS_BUNDLE_DIR' "$ROOT/scripts/install-standalone.sh" || fail "install-standalone.sh must stage bundled dependency tarballs"
grep -Fq 'deps/$dep_name.tgz' "$ROOT/scripts/install-standalone.sh" || fail "install-standalone.sh must install deps/npm.tgz and deps/pnpm.tgz"
grep -Fq 'scripts/build-dependency-bundles.sh' "$ROOT/scripts/prepare.sh" || fail "prepare.sh must build offline npm/pnpm dependency bundles"
grep -Fq 'MULTICA_NPM_BUNDLE' "$DOCS_DIR/standalone.md" || fail "standalone docs must document MULTICA_NPM_BUNDLE"
grep -Fq 'MULTICA_PNPM_BUNDLE' "$DOCS_DIR/standalone.md" || fail "standalone docs must document MULTICA_PNPM_BUNDLE"
grep -Fq '自动修复' "$DOCS_DIR/standalone.md" || fail "standalone docs must document automatic npm/pnpm repair"

echo "PASS: build configuration invariants"
