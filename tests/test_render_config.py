#!/usr/bin/env python3
"""Tests for scripts/render-config.py.

Run with:  python3 tests/test_render_config.py -v

The tests never touch the real ~/.claude, ~/.codex or ~/.dsh: every case builds
an isolated HOME from tests/fixtures and points MAGPIE_BASE_URL at a local mock
of the Magpie /v1/models endpoint.
"""
from __future__ import annotations

import copy
import hashlib
import http.server
import json
import os
import pathlib
import shutil
import subprocess
import sys
import tempfile
import threading
import tomllib
import unittest

import yaml

# The renderer runs with HOME pointing at an isolated fixture, which also moves
# Python's per-user site-packages. Keep the location PyYAML was imported from on
# PYTHONPATH so the subprocess can import it too (the image installs it with
# apt, where this is unnecessary but harmless).
PYTHONPATH = os.pathsep.join(
    filter(
        None,
        [
            str(pathlib.Path(yaml.__file__).resolve().parents[1]),
            os.environ.get("PYTHONPATH", ""),
        ],
    )
)

ROOT = pathlib.Path(__file__).resolve().parents[1]
SCRIPT = ROOT / "scripts" / "render-config.py"
FIXTURES = pathlib.Path(__file__).parent / "fixtures"
MODELS = json.loads((FIXTURES / "models.json").read_text())
KEY = "test-key"
DEFAULT = "group/deepseek-v4.1-flash"
CLAUDE_ALIASES = (
    "ANTHROPIC_MODEL",
    "ANTHROPIC_DEFAULT_OPUS_MODEL",
    "ANTHROPIC_DEFAULT_SONNET_MODEL",
    "ANTHROPIC_DEFAULT_HAIKU_MODEL",
    "ANTHROPIC_DEFAULT_FABLE_MODEL",
)
MCP_ENDPOINTS = (
    ("magpie-web-search", "/mcp/magpie/web-search"),
    ("magpie-image-gen", "/mcp/magpie/image"),
    ("magpie-vision", "/mcp/magpie/vision"),
    ("magpie-hub", "/mcp/magpie/hub"),
)


class JsExpr(str):
    """Represents a `!!js` scalar so the YAML loader accepts DSH's tags."""


def _construct_js(loader, node):
    return JsExpr(loader.construct_scalar(node))


yaml.SafeLoader.add_constructor("tag:yaml.org,2002:js", _construct_js)


class ModelsHandler(http.server.BaseHTTPRequestHandler):
    seen: list[tuple[str, str | None]] = []

    def do_GET(self):  # http.server API
        type(self).seen.append((self.path, self.headers.get("Authorization")))
        if self.path != "/v1/models":
            self.send_response(404)
            self.end_headers()
            return
        if self.headers.get("Authorization") != f"Bearer {KEY}":
            self.send_response(401)
            self.end_headers()
            self.wfile.write(b'{"error":"unauthorized"}')
            return
        body = json.dumps(MODELS).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *_args):
        pass


class RenderConfigTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.server = http.server.HTTPServer(("127.0.0.1", 0), ModelsHandler)
        cls.port = cls.server.server_address[1]
        cls.thread = threading.Thread(target=cls.server.serve_forever, daemon=True)
        cls.thread.start()
        cls.base = f"http://127.0.0.1:{cls.port}"
        cls.codex_template = cls._read_codex_template()

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()
        cls.server.server_close()

    @staticmethod
    def _read_codex_template():
        if not shutil.which("codex"):
            return None
        tmp = tempfile.mkdtemp(prefix="magpie-codex-template.")
        try:
            env = dict(os.environ, HOME=tmp, CODEX_HOME=os.path.join(tmp, ".codex"))
            os.makedirs(env["CODEX_HOME"])
            out = subprocess.run(
                ["codex", "debug", "models"],
                env=env,
                capture_output=True,
                text=True,
                timeout=60,
            )
            if out.returncode != 0:
                return None
            return json.loads(out.stdout)["models"][0]
        except Exception:  # pragma: no cover - environment without codex
            return None
        finally:
            shutil.rmtree(tmp, ignore_errors=True)

    def setUp(self):
        ModelsHandler.seen.clear()
        self.tmp = pathlib.Path(tempfile.mkdtemp(prefix="magpie-test."))
        self.home = self.tmp / "home"
        shutil.copytree(FIXTURES / "home", self.home)
        catalog = self.home / ".codex" / "models.json"
        if self.codex_template:
            template = copy.deepcopy(self.codex_template)
            user = copy.deepcopy(self.codex_template)
            user.update(slug="user/current", display_name="User Current")
            default_entry = copy.deepcopy(self.codex_template)
            default_entry.update(slug=DEFAULT, display_name="DeepSeek V4.1 Flash")
            catalog.write_text(
                json.dumps(
                    {"models": [template, user, default_entry]},
                    separators=(",", ":"),
                )
            )
        else:
            catalog.unlink(missing_ok=True)

        self.env = dict(os.environ)
        self.env.update(
            HOME=str(self.home),
            DSH_HOME=str(self.home / ".dsh"),
            CODEX_HOME=str(self.home / ".codex"),
            MAGPIE_API_KEY=KEY,
            MAGPIE_DEFAULT_MODEL=DEFAULT,
            PYTHONPATH=PYTHONPATH,
        )
        for name in ("MAGPIE_BASE_URL", "CLAUDE_CONFIG_DIR"):
            self.env.pop(name, None)
        self.initial = self.snapshot()

    def tearDown(self):
        shutil.rmtree(self.tmp, ignore_errors=True)

    # -- helpers ---------------------------------------------------------

    def render(self, base=None, timeout=120):
        return self.render_with_env(self.env, base=base, timeout=timeout)

    def render_with_env(self, env, base=None, timeout=120):
        env = dict(env)
        if base is not None:
            env["MAGPIE_BASE_URL"] = base
        return subprocess.run(
            [sys.executable, str(SCRIPT)],
            env=env,
            capture_output=True,
            text=True,
            timeout=timeout,
        )

    def path(self, *parts):
        return self.home.joinpath(*parts)

    def load_yaml(self, *parts):
        return yaml.load(self.path(*parts).read_text(), Loader=yaml.SafeLoader)

    def load_json(self, *parts):
        return json.loads(self.path(*parts).read_text())

    def snapshot(self):
        files = {}
        for path in sorted(self.home.rglob("*")):
            if path.is_file():
                files[str(path.relative_to(self.home))] = (
                    hashlib.sha256(path.read_bytes()).hexdigest(),
                    path.stat().st_mtime_ns,
                )
        return files

    def entries(self, *parts):
        data = self.load_yaml(*parts) or []
        return {entry.get("id"): entry for entry in data if isinstance(entry, dict)}

    def insert_items(self, *parts):
        data = self.load_yaml(*parts) or []
        items = []
        for entry in data:
            if isinstance(entry, dict) and isinstance(entry.get("insert"), list):
                items.extend(entry["insert"])
        return {item.get("config", {}).get("serverName"): item for item in items}

    def assert_ok(self, proc):
        self.assertEqual(proc.returncode, 0, msg=proc.stderr)

    # -- tests -----------------------------------------------------------

    def test_no_magpie_env_is_a_noop(self):
        proc = self.render()
        self.assert_ok(proc)
        self.assertEqual(self.snapshot(), self.initial)

    def test_renders_models_and_mcp_into_all_tools(self):
        proc = self.render(self.base)
        self.assert_ok(proc)
        self.assertTrue(
            any(path == "/v1/models" and auth == f"Bearer {KEY}" for path, auth in ModelsHandler.seen),
            ModelsHandler.seen,
        )

        # --- DSH profile: providers/models -----------------------------
        entries = self.entries(".dsh", "profiles", "multica", "cordis.patch.yml")
        providers = entries["llm-pi-ai"]["config"]["providers"]
        self.assertEqual(providers["zhongshu"]["baseURL"], "https://zhongshu.example/v1")
        magpie = providers["magpie"]
        self.assertEqual(magpie["baseURL"], self.base)
        self.assertEqual(magpie["api"], "openai-completions")
        self.assertEqual(magpie["apiKeyEnv"], "MAGPIE_API_KEY")
        self.assertEqual(magpie["retryPolicy"]["maxRetries"], 5)
        models = {model["id"]: model for model in magpie["models"]}
        self.assertEqual(models["user/magpie-only-model"]["contextWindow"], 4096)
        self.assertEqual(models[DEFAULT]["contextWindow"], 1048576)
        self.assertEqual(models[DEFAULT]["maxTokens"], 393216)
        self.assertEqual(models[DEFAULT]["input"], ["text", "image"])
        self.assertEqual(models["group/glm-5.3-flash"]["contextWindow"], 1000000)
        self.assertEqual(models["group/glm-5.3-flash"]["maxTokens"], 131072)
        self.assertEqual(models["nanogpt/z-ai/glm-5.3-uncensored"]["contextWindow"], 1048576)
        # A user-owned default model entry is not Magpie's to rewrite.
        self.assertEqual(
            entries["agent-default-model"]["config"],
            {"provider": "deepseek-official", "model": "deepseek-flash"},
        )
        self.assertIn(
            "# user profile comment: keep me",
            self.path(".dsh", "profiles", "multica", "cordis.patch.yml").read_text(),
        )
        self.assertIn(
            "# user comment between entries: keep me",
            self.path(".dsh", "profiles", "multica", "cordis.patch.yml").read_text(),
        )

        # --- DSH global patch: MCP ------------------------------------
        servers = self.insert_items(".dsh", "cordis.patch.yml")
        self.assertIn("user-mcp", servers)
        for server, suffix in MCP_ENDPOINTS:
            with self.subTest(tool="dsh", server=server):
                item = servers[server]
                self.assertEqual(item["config"]["url"], self.base + suffix)
                self.assertIsInstance(item["config"]["headers"]["Authorization"], JsExpr)
        self.assertIn(
            "# user global comment: keep me",
            self.path(".dsh", "cordis.patch.yml").read_text(),
        )

        # --- Codex: provider, catalog, MCP ----------------------------
        cfg = tomllib.loads(self.path(".codex", "config.toml").read_text())
        self.assertEqual(cfg["model_providers"]["user"]["base_url"], "https://user.example/v1")
        codex_magpie = cfg["model_providers"]["magpie"]
        self.assertEqual(codex_magpie["base_url"], self.base + "/v1")
        self.assertEqual(codex_magpie["wire_api"], "responses")
        self.assertEqual(codex_magpie["env_key"], "MAGPIE_API_KEY")
        self.assertNotIn("experimental_bearer_token", codex_magpie)
        self.assertEqual(cfg["mcp_servers"]["user"]["command"], "user-mcp")
        for server, suffix in MCP_ENDPOINTS:
            with self.subTest(tool="codex", server=server):
                table = cfg["mcp_servers"][server]
                self.assertEqual(table["url"], self.base + suffix)
                self.assertEqual(table["bearer_token_env_var"], "MAGPIE_API_KEY")
                self.assertNotIn("http_headers", table)
        self.assertEqual(cfg["model"], DEFAULT)
        self.assertEqual(cfg["model_provider"], "magpie")
        self.assertEqual(cfg["model_context_window"], 1048576)
        self.assertEqual(cfg["approval_policy"], "never")
        self.assertEqual(cfg["tools"], {"web_search": False})
        self.assertEqual(
            cfg["model_catalog_json"], str(self.path(".codex", "models.json"))
        )

        if self.codex_template:
            catalog = self.load_json(".codex", "models.json")
            by_slug = {model["slug"]: model for model in catalog["models"]}
            self.assertIn("user/current", by_slug)
            self.assertEqual(by_slug[DEFAULT]["context_window"], 1048576)
            # No display_name in the gateway response: keep the catalog's own.
            self.assertEqual(by_slug[DEFAULT]["display_name"], "DeepSeek V4.1 Flash")
            self.assertEqual(by_slug["group/glm-5.3-flash"]["context_window"], 1000000)
            self.assertEqual(
                by_slug["group/glm-5.3-flash"]["display_name"], "GLM 5.3 Flash"
            )
            self.assertEqual(
                by_slug["nanogpt/z-ai/glm-5.3-uncensored"]["input_modalities"], ["text"]
            )

        # --- Claude Code: env aliases + MCP ---------------------------
        settings = self.load_json(".claude", "settings.json")
        self.assertEqual(settings["env"]["KEEP_ME"], "yes")
        self.assertEqual(settings["env"]["ANTHROPIC_BASE_URL"], self.base)
        self.assertEqual(settings["env"]["ANTHROPIC_AUTH_TOKEN"], KEY)
        for alias in CLAUDE_ALIASES:
            self.assertEqual(settings["env"][alias], DEFAULT, alias)
        self.assertEqual(settings["permissions"]["allow"], ["Bash(ls:*)"])
        self.assertEqual(settings["theme"], "dark")

        claude = self.load_json(".claude.json")
        self.assertEqual(claude["numStartups"], 7)
        self.assertEqual(claude["projects"]["/workspace"]["allowedTools"], [])
        self.assertEqual(claude["mcpServers"]["user-mcp"]["command"], "user-mcp")
        for server, suffix in MCP_ENDPOINTS:
            with self.subTest(tool="claude", server=server):
                entry = claude["mcpServers"][server]
                self.assertEqual(entry["url"], self.base + suffix)
                self.assertEqual(entry["headers"]["Authorization"], f"Bearer {KEY}")

    def test_second_run_is_byte_identical(self):
        self.assert_ok(self.render(self.base))
        after_first = self.snapshot()
        self.assert_ok(self.render(self.base))
        self.assertEqual(self.snapshot(), after_first)

    def test_model_fetch_failure_only_warns(self):
        bad_base = "http://127.0.0.1:1"
        proc = self.render(bad_base)
        self.assert_ok(proc)
        self.assertIn("warning", proc.stderr.lower())

        # Fetched-only models must not be invented, but the configured default
        # and every existing/user entry stay usable.
        magpie = self.entries(".dsh", "profiles", "multica", "cordis.patch.yml")[
            "llm-pi-ai"
        ]["config"]["providers"]["magpie"]
        model_ids = {model["id"] for model in magpie["models"]}
        self.assertIn("user/magpie-only-model", model_ids)
        self.assertIn(DEFAULT, model_ids)
        self.assertNotIn("group/glm-5.3-flash", model_ids)

        # Provider/MCP and Claude aliases are still rendered from env alone.
        cfg = tomllib.loads(self.path(".codex", "config.toml").read_text())
        self.assertEqual(cfg["model_providers"]["magpie"]["base_url"], bad_base + "/v1")
        self.assertEqual(cfg["model"], DEFAULT)
        settings = self.load_json(".claude", "settings.json")
        for alias in CLAUDE_ALIASES:
            self.assertEqual(settings["env"][alias], DEFAULT, alias)
        servers = self.insert_items(".dsh", "cordis.patch.yml")
        for server, suffix in MCP_ENDPOINTS:
            with self.subTest(server=server):
                self.assertEqual(servers[server]["config"]["url"], bad_base + suffix)

    def test_creates_magpie_dsh_profile_and_default_model(self):
        shutil.rmtree(self.home / ".dsh")
        proc = self.render(self.base)
        self.assert_ok(proc)

        entries = self.entries(".dsh", "profiles", "multica", "cordis.patch.yml")
        magpie = entries["llm-pi-ai"]["config"]["providers"]["magpie"]
        self.assertEqual(magpie["baseURL"], self.base)
        self.assertEqual(
            [model["id"] for model in magpie["models"]][0], DEFAULT
        )
        self.assertEqual(
            entries["agent-default-model"]["config"],
            {"provider": "magpie", "model": DEFAULT},
        )
        servers = self.insert_items(".dsh", "cordis.patch.yml")
        for server, suffix in MCP_ENDPOINTS:
            with self.subTest(server=server):
                self.assertEqual(servers[server]["config"]["url"], self.base + suffix)

    def test_profile_scoped_mcp_is_updated_not_duplicated(self):
        # The user keeps web-search in the profile patch and nothing in global.
        self.path(".dsh", "cordis.patch.yml").write_text(
            "# user global comment: keep me\n"
            "- insert:\n"
            "    - id: mcp-user\n"
            "      name: '@deepseek-ai/dsh-mcp-client'\n"
            "      config:\n"
            "        serverName: user-mcp\n"
            "        transport: streamable-http\n"
            "        url: https://user.example/mcp\n"
        )
        profile = self.path(".dsh", "profiles", "multica", "cordis.patch.yml")
        profile.write_text(
            profile.read_text()
            + "\n- insert:\n"
            "    - id: mcp-magpie-web-search\n"
            "      name: '@deepseek-ai/dsh-mcp-client'\n"
            "      config:\n"
            "        serverName: magpie-web-search\n"
            "        transport: streamable-http\n"
            "        url: https://old.example/mcp/magpie/web-search\n"
        )
        proc = self.render(self.base)
        self.assert_ok(proc)

        profile_servers = self.insert_items(
            ".dsh", "profiles", "multica", "cordis.patch.yml"
        )
        self.assertEqual(
            profile_servers["magpie-web-search"]["config"]["url"],
            self.base + "/mcp/magpie/web-search",
        )
        global_servers = self.insert_items(".dsh", "cordis.patch.yml")
        self.assertNotIn("magpie-web-search", global_servers)
        for server in ("magpie-image-gen", "magpie-vision", "magpie-hub"):
            self.assertIn(server, global_servers)

    def test_codex_catalog_is_generated_when_missing(self):
        if not self.codex_template:
            self.skipTest("codex CLI not available")
        self.path(".codex", "models.json").unlink()
        proc = self.render(self.base)
        self.assert_ok(proc)
        catalog = self.load_json(".codex", "models.json")
        by_slug = {model["slug"]: model for model in catalog["models"]}
        self.assertIn(DEFAULT, by_slug)
        self.assertIn("group/glm-5.3-flash", by_slug)
        self.assertEqual(by_slug[DEFAULT]["context_window"], 1048576)
        cfg = tomllib.loads(self.path(".codex", "config.toml").read_text())
        self.assertEqual(
            cfg["model_catalog_json"], str(self.path(".codex", "models.json"))
        )

    def test_default_model_missing_from_catalog_is_added_first(self):
        proc = self.render(self.base)
        self.assert_ok(proc)
        magpie = self.entries(".dsh", "profiles", "multica", "cordis.patch.yml")[
            "llm-pi-ai"
        ]["config"]["providers"]["magpie"]
        self.assertEqual(magpie["models"][0]["id"], DEFAULT)

    def test_codex_table_comments_and_user_keys_are_preserved(self):
        """Regression: replacing a Magpie table must not delete comments.

        The old implementation swapped the whole block, so the comment a user
        keeps between [model_providers.magpie] and the next table vanished.
        """
        proc = self.render(self.base)
        self.assert_ok(proc)
        text = self.path(".codex", "config.toml").read_text()

        self.assertIn("# user comment inside magpie provider: keep me", text)
        self.assertIn("# user comment after magpie provider: keep me", text)
        self.assertIn("# user comment after magpie web-search: keep me", text)
        self.assertIn("# user comment after magpie hub: keep me", text)
        # The comment must stay between the two provider tables, not move.
        self.assertLess(
            text.index("# user comment after magpie provider: keep me"),
            text.index("[mcp_servers.user]"),
        )
        cfg = tomllib.loads(text)
        self.assertEqual(cfg["model_providers"]["magpie"]["request_max_retries"], 3)
        self.assertEqual(
            cfg["mcp_servers"]["magpie-web-search"]["startup_timeout_sec"], 42
        )
        self.assertEqual(cfg["mcp_servers"]["magpie-hub"]["startup_timeout_sec"], 17)
        # Auth keys that used to hold a literal token are replaced by env refs.
        self.assertNotIn(
            "experimental_bearer_token", cfg["model_providers"]["magpie"]
        )
        for server in ("magpie-web-search", "magpie-hub"):
            self.assertNotIn("http_headers", cfg["mcp_servers"][server])

    def test_base_url_with_v1_and_trailing_slash_is_normalized(self):
        proc = self.render(self.base + "/v1/")
        self.assert_ok(proc)
        cfg = tomllib.loads(self.path(".codex", "config.toml").read_text())
        self.assertEqual(cfg["model_providers"]["magpie"]["base_url"], self.base + "/v1")
        for server, suffix in MCP_ENDPOINTS:
            with self.subTest(server=server):
                self.assertEqual(cfg["mcp_servers"][server]["url"], self.base + suffix)

    def test_without_api_key_omits_auth_but_renders_entries(self):
        env = dict(self.env)
        env.pop("MAGPIE_API_KEY", None)
        proc = self.render_with_env(env, self.base)
        self.assert_ok(proc)

        servers = self.insert_items(".dsh", "cordis.patch.yml")
        cfg = tomllib.loads(self.path(".codex", "config.toml").read_text())
        self.assertNotIn("env_key", cfg["model_providers"]["magpie"])
        claude = self.load_json(".claude.json")
        for server, _suffix in MCP_ENDPOINTS:
            with self.subTest(server=server):
                self.assertNotIn("headers", servers[server]["config"])
                self.assertNotIn("bearer_token_env_var", cfg["mcp_servers"][server])
                self.assertNotIn("headers", claude["mcpServers"][server])

    def test_without_default_model_leaves_model_selection_alone(self):
        env = dict(self.env)
        env.pop("MAGPIE_DEFAULT_MODEL", None)
        proc = self.render_with_env(env, self.base)
        self.assert_ok(proc)

        cfg = tomllib.loads(self.path(".codex", "config.toml").read_text())
        self.assertEqual(cfg["model"], "user/current")
        self.assertEqual(cfg["model_provider"], "user")
        settings = self.load_json(".claude", "settings.json")
        self.assertNotIn("ANTHROPIC_MODEL", settings["env"])
        self.assertEqual(settings["env"]["ANTHROPIC_BASE_URL"], self.base)

    def test_broken_dsh_patch_does_not_block_other_tools(self):
        self.path(".dsh", "cordis.patch.yml").write_text("not: [valid yaml\n")
        proc = self.render(self.base)
        self.assert_ok(proc)
        self.assertIn("warning", proc.stderr.lower())

        cfg = tomllib.loads(self.path(".codex", "config.toml").read_text())
        self.assertEqual(cfg["model"], DEFAULT)
        settings = self.load_json(".claude", "settings.json")
        self.assertEqual(settings["env"]["ANTHROPIC_MODEL"], DEFAULT)


if __name__ == "__main__":
    unittest.main(verbosity=2)