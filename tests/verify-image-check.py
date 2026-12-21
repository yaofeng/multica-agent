#!/usr/bin/env python3
"""In-container assertions for tests/verify-image.sh.

This file is copied into the verification container and runs there; it can also
run locally against a fixture HOME by setting RENDER_CONFIG to
scripts/render-config.py. It starts its own mock /v1/models server, runs the
renderer twice, and checks both the rendered configuration and idempotency.

Environment:
  HOME                     fixture HOME (copied into the container)
  DSH_HOME                 defaults to $HOME/.dsh
  CODEX_HOME               defaults to $HOME/.codex
  MAGPIE_API_KEY           fake key used by the fixture
  MAGPIE_DEFAULT_MODEL     fake default model
  MAGPIE_MODELS_FIXTURE    path to the fake /v1/models response
  RENDER_CONFIG            defaults to /usr/local/bin/render-config
"""
from __future__ import annotations

import hashlib
import http.server
import json
import os
import pathlib
import shutil
import subprocess
import sys
import threading
import tomllib

import yaml

OLD_TOKEN = "sk-old-plaintext-token"
CLAUDE_ALIASES = (
    "ANTHROPIC_MODEL",
    "ANTHROPIC_DEFAULT_OPUS_MODEL",
    "ANTHROPIC_DEFAULT_SONNET_MODEL",
    "ANTHROPIC_DEFAULT_HAIKU_MODEL",
    "ANTHROPIC_DEFAULT_FABLE_MODEL",
)
MCP_PATHS = (
    ("magpie-web-search", "/mcp/magpie/web-search"),
    ("magpie-image-gen", "/mcp/magpie/image"),
    ("magpie-vision", "/mcp/magpie/vision"),
    ("magpie-hub", "/mcp/magpie/hub"),
)

FAILURES = []
CHECKS = 0


class JsExpr(str):
    """`!!js` scalar used by DSH patch files."""


def _construct_js(loader, node):
    return JsExpr(loader.construct_scalar(node))


yaml.SafeLoader.add_constructor("tag:yaml.org,2002:js", _construct_js)


def check(condition, message):
    global CHECKS
    CHECKS += 1
    if condition:
        print(f"ok   {message}")
    else:
        print(f"FAIL {message}")
        FAILURES.append(message)


def load_yaml(path):
    try:
        return yaml.load(path.read_text(encoding="utf-8"), Loader=yaml.SafeLoader)
    except yaml.YAMLError as exc:
        check(False, f"{path.name} is valid YAML: {exc}")
        return []


def load_json(path):
    try:
        return json.loads(path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as exc:
        check(False, f"{path} is valid JSON: {exc}")
        return {}


class ModelsHandler(http.server.BaseHTTPRequestHandler):
    models = None
    key = None
    seen = []

    def do_GET(self):  # http.server API
        type(self).seen.append((self.path, self.headers.get("Authorization")))
        if self.path != "/v1/models":
            self.send_response(404)
            self.end_headers()
            return
        if type(self).key and self.headers.get("Authorization") != (
            f"Bearer {type(self).key}"
        ):
            self.send_response(401)
            self.end_headers()
            return
        body = json.dumps(type(self).models).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *_args):
        pass


def main():
    home = pathlib.Path(os.environ["HOME"]).resolve()
    dsh_home = pathlib.Path(os.environ.get("DSH_HOME") or home / ".dsh").resolve()
    codex_home = pathlib.Path(os.environ.get("CODEX_HOME") or home / ".codex").resolve()
    api_key = os.environ["MAGPIE_API_KEY"]
    default_model = os.environ["MAGPIE_DEFAULT_MODEL"]
    models_fixture = pathlib.Path(os.environ["MAGPIE_MODELS_FIXTURE"])
    renderer = os.environ.get("RENDER_CONFIG") or "/usr/local/bin/render-config"

    # The copied fixture carries @HOME@ in paths that must match the container.
    for path in home.rglob("*"):
        if path.is_file() and path.stat().st_size < 1_000_000:
            text = path.read_text(encoding="utf-8")
            if "@HOME@" in text:
                path.write_text(text.replace("@HOME@", str(home)), encoding="utf-8")

    check(pathlib.Path(renderer).is_file(), f"{renderer} exists")
    check(os.access(renderer, os.X_OK), f"{renderer} is executable")

    models = json.loads(models_fixture.read_text(encoding="utf-8"))
    expected_models = [item["id"] for item in models["data"]]
    handler = type(
        "FixtureModelsHandler", (ModelsHandler,), {"models": models, "key": api_key}
    )
    httpd = http.server.HTTPServer(("127.0.0.1", 0), handler)
    threading.Thread(target=httpd.serve_forever, daemon=True).start()
    base = f"http://127.0.0.1:{httpd.server_address[1]}"

    env = dict(os.environ)
    env.update(
        HOME=str(home),
        DSH_HOME=str(dsh_home),
        CODEX_HOME=str(codex_home),
        MAGPIE_BASE_URL=base,
        MAGPIE_API_KEY=api_key,
        MAGPIE_DEFAULT_MODEL=default_model,
    )

    def render():
        return subprocess.run(
            [renderer], env=env, capture_output=True, text=True, timeout=120
        )

    first = render()
    check(first.returncode == 0, f"render-config exits 0: {first.stderr.strip()[:300]}")
    check(
        any(path == "/v1/models" for path, _ in ModelsHandler.seen),
        "render-config fetched /v1/models",
    )
    check(
        any(auth == f"Bearer {api_key}" for _, auth in ModelsHandler.seen),
        "render-config sent the bearer token to /v1/models",
    )

    # --- DSH provider/models ------------------------------------------------
    profile_path = dsh_home / "profiles" / "multica" / "cordis.patch.yml"
    profile = load_yaml(profile_path)
    entries = {
        entry.get("id"): entry for entry in profile if isinstance(entry, dict)
    }
    check("llm-pi-ai" in entries, "dsh profile has llm-pi-ai")
    if "llm-pi-ai" in entries:
        providers = entries["llm-pi-ai"].get("config", {}).get("providers", {})
        check("zhongshu" in providers, "dsh user provider zhongshu preserved")
        check(
            providers.get("zhongshu", {}).get("baseURL")
            == "https://zhongshu.example/v1",
            "dsh user provider is unchanged",
        )
        magpie = providers.get("magpie", {})
        check(magpie.get("baseURL") == base, "dsh magpie baseURL rendered")
        check(
            magpie.get("apiKeyEnv") == "MAGPIE_API_KEY",
            "dsh magpie uses MAGPIE_API_KEY",
        )
        check(
            magpie.get("retryPolicy", {}).get("maxRetries") == 5,
            "dsh magpie retryPolicy preserved",
        )
        model_ids = [
            model.get("id")
            for model in magpie.get("models", [])
            if isinstance(model, dict)
        ]
        check(
            model_ids[:1] == [default_model],
            f"dsh default model is first: {model_ids[:1]}",
        )
        for model_id in expected_models:
            check(model_id in model_ids, f"dsh model {model_id} rendered")
        check(
            "user/magpie-only-model" in model_ids,
            "dsh user model under magpie preserved",
        )
    check(
        entries.get("agent-default-model", {}).get("config")
        == {"provider": "deepseek-official", "model": "deepseek-flash"},
        "dsh user agent-default-model preserved",
    )
    profile_text = profile_path.read_text(encoding="utf-8")
    check("# user profile comment: keep me" in profile_text, "dsh profile comment kept")
    check(
        "# user comment between entries: keep me" in profile_text,
        "dsh comment between entries kept",
    )
    check(api_key not in profile_text, "dsh profile has no literal API key")
    check(OLD_TOKEN not in profile_text, "dsh profile has no old literal token")

    # --- DSH MCP ------------------------------------------------------------
    global_patch = load_yaml(dsh_home / "cordis.patch.yml")
    items = [
        item
        for entry in global_patch
        if isinstance(entry, dict) and isinstance(entry.get("insert"), list)
        for item in entry["insert"]
    ]
    servers = {
        item.get("config", {}).get("serverName"): item
        for item in items
        if isinstance(item, dict)
    }
    check("user-mcp" in servers, "dsh user MCP server preserved")
    for server, suffix in MCP_PATHS:
        item = servers.get(server)
        check(item is not None, f"dsh MCP {server} rendered")
        if item:
            check(
                item["config"].get("url") == base + suffix,
                f"dsh MCP {server} URL rendered",
            )
            authorization = str(item["config"].get("headers", {}).get("Authorization"))
            check(
                "process.env.MAGPIE_API_KEY" in authorization,
                f"dsh MCP {server} uses the environment credential",
            )
    global_text = (dsh_home / "cordis.patch.yml").read_text(encoding="utf-8")
    check("# user global comment: keep me" in global_text, "dsh global comment kept")
    check(api_key not in global_text, "dsh global patch has no literal API key")
    check(OLD_TOKEN not in global_text, "dsh global patch has no old literal token")

    # --- Codex --------------------------------------------------------------
    config_path = codex_home / "config.toml"
    config_text = config_path.read_text(encoding="utf-8")
    try:
        config = tomllib.loads(config_text)
    except tomllib.TOMLDecodeError as exc:
        check(False, f"Codex config.toml parses: {exc}")
        config = {}
    user_provider = config.get("model_providers", {}).get("user", {})
    check(
        user_provider.get("base_url") == "https://user.example/v1",
        "Codex user provider preserved",
    )
    magpie = config.get("model_providers", {}).get("magpie", {})
    check(magpie.get("base_url") == base + "/v1", "Codex magpie base_url rendered")
    check(magpie.get("env_key") == "MAGPIE_API_KEY", "Codex magpie uses env_key")
    check(
        "experimental_bearer_token" not in magpie,
        "Codex magpie plaintext token removed",
    )
    check(
        magpie.get("request_max_retries") == 3,
        "Codex user key inside magpie table preserved",
    )
    user_mcp = config.get("mcp_servers", {}).get("user", {})
    check(user_mcp.get("command") == "user-mcp", "Codex user MCP preserved")
    for server, suffix in MCP_PATHS:
        table = config.get("mcp_servers", {}).get(server, {})
        check(table.get("url") == base + suffix, f"Codex MCP {server} URL rendered")
        check(
            table.get("bearer_token_env_var") == "MAGPIE_API_KEY",
            f"Codex MCP {server} uses the env credential",
        )
        check("http_headers" not in table, f"Codex MCP {server} has no plaintext headers")
    web = config.get("mcp_servers", {}).get("magpie-web-search", {})
    check(
        web.get("startup_timeout_sec") == 42,
        "Codex user key inside MCP table preserved",
    )
    hub = config.get("mcp_servers", {}).get("magpie-hub", {})
    check(
        hub.get("startup_timeout_sec") == 17,
        "Codex user key inside hub MCP table preserved",
    )
    check(config.get("model") == default_model, "Codex default model rendered")
    check(config.get("model_provider") == "magpie", "Codex provider is magpie")
    catalog_path = pathlib.Path(config.get("model_catalog_json", "")).resolve()
    check(
        catalog_path == (codex_home / "models.json").resolve(),
        "Codex model_catalog_json points at the fixture catalog",
    )
    for comment in (
        "# user comment inside magpie provider: keep me",
        "# user comment after magpie provider: keep me",
        "# user comment after magpie web-search: keep me",
        "# user comment after magpie hub: keep me",
    ):
        check(comment in config_text, f"Codex comment kept: {comment}")
    check(api_key not in config_text, "Codex config has no literal API key")
    check(OLD_TOKEN not in config_text, "Codex config has no old literal token")

    catalog = load_json(codex_home / "models.json")
    slugs = [
        entry.get("slug")
        for entry in catalog.get("models", [])
        if isinstance(entry, dict)
    ]
    for model_id in expected_models:
        check(model_id in slugs, f"Codex catalog model {model_id} rendered")
    check("user/custom-model" in slugs, "Codex user catalog model preserved")

    codex = shutil.which("codex")
    check(codex is not None, "codex executable is available in the image")
    if codex:
        parsed = subprocess.run(
            [codex, "debug", "models"],
            env=env,
            capture_output=True,
            text=True,
            timeout=60,
        )
        check(parsed.returncode == 0, f"codex parses the merged catalog: {parsed.stderr.strip()[:300]}")
        if parsed.returncode == 0:
            parsed_slugs = [entry["slug"] for entry in json.loads(parsed.stdout)["models"]]
            check(
                default_model in parsed_slugs,
                "codex sees the rendered default model",
            )

    # --- Claude Code --------------------------------------------------------
    settings = load_json(home / ".claude" / "settings.json")
    environment = settings.get("env", {})
    check(environment.get("KEEP_ME") == "yes", "Claude user env key preserved")
    check(
        environment.get("ANTHROPIC_BASE_URL") == base,
        "Claude base URL rendered",
    )
    check(
        environment.get("ANTHROPIC_AUTH_TOKEN") == api_key,
        "Claude auth token rendered",
    )
    for alias in CLAUDE_ALIASES:
        check(environment.get(alias) == default_model, f"Claude {alias} rendered")
    check(
        settings.get("permissions", {}).get("allow") == ["Bash(ls:*)"],
        "Claude user settings preserved",
    )

    claude_path = home / ".claude.json"
    claude = load_json(claude_path)
    claude_servers = claude.get("mcpServers", {})
    check("user-mcp" in claude_servers, "Claude user MCP server preserved")
    for server, suffix in MCP_PATHS:
        entry = claude_servers.get(server, {})
        check(entry.get("url") == base + suffix, f"Claude MCP {server} URL rendered")
        check(
            entry.get("headers", {}).get("Authorization") == f"Bearer {api_key}",
            f"Claude MCP {server} uses the bearer token",
        )
    check(claude.get("numStartups") == 7, "Claude user state preserved")
    check(OLD_TOKEN not in (home / ".claude" / "settings.json").read_text(), "Claude settings old token replaced")
    check(OLD_TOKEN not in claude_path.read_text(), "Claude MCP old token replaced")

    # --- Idempotency: a second run must not write anything ------------------
    def snapshot():
        state = {}
        for path in home.rglob("*"):
            if path.is_file():
                stat = path.stat()
                state[str(path.relative_to(home))] = (
                    hashlib.sha256(path.read_bytes()).hexdigest(),
                    stat.st_mtime_ns,
                )
        return state

    before = snapshot()
    second = render()
    check(
        second.returncode == 0,
        f"second render-config exits 0: {second.stderr.strip()[:300]}",
    )
    after = snapshot()
    check(before == after, "second render-config run made no file changes")
    if before != after:
        for name in sorted(set(before) | set(after)):
            if before.get(name) != after.get(name):
                print(f"     changed on second run: {name}")

    httpd.shutdown()
    print()
    if FAILURES:
        print(f"FAIL: {len(FAILURES)} of {CHECKS} checks failed")
        return 1
    print(f"PASS: {CHECKS} checks passed")
    return 0


if __name__ == "__main__":
    sys.exit(main())