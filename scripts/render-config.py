#!/usr/bin/env python3
"""Render Magpie model and MCP configuration for dsh, Codex and Claude Code.

The container entrypoint runs this before the Multica daemon starts. It is
idempotent and never fatal: only entries owned by Magpie are added or updated;
everything the user configured themselves is preserved.

Environment:
  MAGPIE_BASE_URL        gateway root, e.g. https://magpie.example.com (required)
  MAGPIE_API_KEY         bearer token used by the three tools
  MAGPIE_DEFAULT_MODEL   model id used as the default selection

A missing MAGPIE_BASE_URL is a no-op. A failed /v1/models request only warns:
provider and MCP configuration is still rendered from the environment, and the
configured default model is still usable.
"""
from __future__ import annotations

import copy
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import urllib.error
import urllib.request
from pathlib import Path

import yaml

PROVIDER = "magpie"
API_KEY_ENV = "MAGPIE_API_KEY"
WEB_SEARCH = "magpie-web-search"
IMAGE_GEN = "magpie-image-gen"
VISION = "magpie-vision"
HUB = "magpie-hub"
WEB_SEARCH_PATH = "/mcp/magpie/web-search"
IMAGE_GEN_PATH = "/mcp/magpie/image"
VISION_PATH = "/mcp/magpie/vision"
HUB_PATH = "/mcp/magpie/hub"
MCP_SERVERS = (
    (WEB_SEARCH, WEB_SEARCH_PATH),
    (IMAGE_GEN, IMAGE_GEN_PATH),
    (VISION, VISION_PATH),
    (HUB, HUB_PATH),
)
CLAUDE_ALIASES = (
    "ANTHROPIC_MODEL",
    "ANTHROPIC_DEFAULT_OPUS_MODEL",
    "ANTHROPIC_DEFAULT_SONNET_MODEL",
    "ANTHROPIC_DEFAULT_HAIKU_MODEL",
    "ANTHROPIC_DEFAULT_FABLE_MODEL",
)
HTTP_TIMEOUT = 10


# ---------------------------------------------------------------------------
# YAML plumbing: DSH patch files use `!!js` scalars, which PyYAML does not know.
# ---------------------------------------------------------------------------
class JsExpr(str):
    """A `!!js` expression kept verbatim when a patch file is re-read."""


def _construct_js(loader, node):
    return JsExpr(loader.construct_scalar(node))


yaml.SafeLoader.add_constructor("tag:yaml.org,2002:js", _construct_js)


class _Dumper(yaml.SafeDumper):
    def increase_indent(self, flow=False, indentless=False):
        return super().increase_indent(flow, False)


_Dumper.add_representer(
    JsExpr,
    lambda dumper, value: dumper.represent_scalar("tag:yaml.org,2002:js", str(value)),
)


def log(message):
    print(f"[magpie] {message}", flush=True)


def warn(message):
    print(f"[magpie] warning: {message}", file=sys.stderr, flush=True)


def env_value(name):
    return (os.environ.get(name) or "").strip()


def redact_url(url: str) -> str:
    """Keep userinfo out of warnings."""
    return re.sub(r"//[^/@]+@", "//***@", url)


BASE = env_value("MAGPIE_BASE_URL").rstrip("/")
# Accept a base URL that already ends in /v1 as well as the gateway root.
BASE = BASE.removesuffix("/v1")
API_KEY = env_value("MAGPIE_API_KEY")
DEFAULT_MODEL = env_value("MAGPIE_DEFAULT_MODEL")
HOME = Path(os.environ.get("HOME") or str(Path.home()))
DSH_HOME = Path(env_value("DSH_HOME") or HOME / ".dsh")
CODEX_HOME = Path(env_value("CODEX_HOME") or HOME / ".codex")


# ---------------------------------------------------------------------------
# Small utilities
# ---------------------------------------------------------------------------
def _get_path(obj, path):
    current = obj
    for part in path.split("."):
        if not isinstance(current, dict):
            return None
        current = current.get(part)
    return current


def _first_str(obj, *paths):
    for path in paths:
        value = _get_path(obj, path)
        if isinstance(value, str) and value.strip():
            return value.strip()
    return None


def _first_int(obj, *paths):
    for path in paths:
        value = _get_path(obj, path)
        if isinstance(value, bool):
            continue
        if isinstance(value, (int, float)) and value > 0:
            return int(value)
        if isinstance(value, str) and value.isdigit():
            return int(value)
    return None


def _first_modalities(obj, *paths):
    for path in paths:
        value = _get_path(obj, path)
        if isinstance(value, dict):
            value = value.get("input") or value.get("input_modalities")
        if isinstance(value, list):
            out = [
                item.lower()
                for item in value
                if isinstance(item, str) and item.lower() in ("text", "image")
            ]
            if out:
                return out
    return None


def write_if_changed(path: Path, text: str, new_mode=0o600) -> bool:
    """Atomically write *text* unless the file already has exactly that content."""
    try:
        old = path.read_text(encoding="utf-8")
    except FileNotFoundError:
        old = None
    except OSError as exc:
        warn(f"cannot read {path}: {exc}")
        return False
    if old == text:
        return False
    try:
        mode = new_mode
        if old is not None:
            mode = path.stat().st_mode & 0o777
        path.parent.mkdir(parents=True, exist_ok=True)
        tmp = path.with_name(f".{path.name}.tmp.{os.getpid()}")
        tmp.write_text(text, encoding="utf-8")
        os.chmod(tmp, mode)
        os.replace(tmp, path)
        return True
    except OSError as exc:
        warn(f"cannot write {path}: {exc}")
        try:
            tmp.unlink()  # type: ignore[possibly-undefined]
        except (OSError, UnboundLocalError):
            pass
        return False


def load_json(path: Path, default):
    try:
        raw = path.read_text(encoding="utf-8")
    except FileNotFoundError:
        return copy.deepcopy(default)
    except OSError as exc:
        warn(f"cannot read {path}: {exc}")
        return None
    if not raw.strip():
        return copy.deepcopy(default)
    try:
        data = json.loads(raw)
    except json.JSONDecodeError as exc:
        warn(f"cannot parse {path}: {exc}")
        return None
    if not isinstance(data, dict):
        warn(f"{path} is not a JSON object; leaving it untouched")
        return None
    return data


def dump_json(data) -> str:
    return json.dumps(data, ensure_ascii=False, indent=2) + "\n"


def load_yaml(text: str):
    try:
        return yaml.load(text, Loader=yaml.SafeLoader)
    except yaml.YAMLError as exc:
        raise ValueError(str(exc)) from exc


def ensure_patch_list(text: str):
    data = load_yaml(text)
    if data is None:
        return []
    if not isinstance(data, list):
        raise ValueError("patch file is not a YAML list")
    return data


def dump_yaml_items(items, indent=0) -> list[str]:
    text = yaml.dump(
        items,
        Dumper=_Dumper,
        sort_keys=False,
        allow_unicode=True,
        default_flow_style=False,
        width=1000,
    )
    pad = " " * indent
    return [pad + line if line.strip() else line for line in text.rstrip("\n").split("\n")]


def dump_yaml_block(mapping, indent=0) -> list[str]:
    return dump_yaml_items(mapping, indent)


def parse_scalar(raw: str) -> str:
    raw = raw.strip()
    if not raw:
        return ""
    if raw[0] in "'\"":
        quote = raw[0]
        end = raw.find(quote, 1)
        return raw[1:end] if end != -1 else raw[1:]
    return raw.split(" #", 1)[0].strip()


def drop_empty_flow_list(lines):
    """Remove an empty `[]` document line before appending block entries.

    DSH's profile template ships comments followed by `[]`; a block sequence
    cannot be appended after that flow list, so the placeholder goes away.
    """
    return [
        line
        for line in lines
        if not re.match(r"^\s*\[\s*\]\s*(?:#.*)?$", line)
    ]


# ---------------------------------------------------------------------------
# Model discovery
# ---------------------------------------------------------------------------
def fetch_models():
    url = BASE + "/v1/models"
    headers = {"Accept": "application/json"}
    if API_KEY:
        headers["Authorization"] = f"Bearer {API_KEY}"
    try:
        request = urllib.request.Request(url, headers=headers)
        with urllib.request.urlopen(request, timeout=HTTP_TIMEOUT) as response:
            payload = json.loads(response.read())
    except (urllib.error.URLError, OSError, ValueError) as exc:
        warn(f"could not fetch the model list from {redact_url(url)}: {exc}")
        return []

    if isinstance(payload, list):
        items = payload
    elif isinstance(payload, dict):
        items = payload.get("data")
        if not isinstance(items, list):
            items = payload.get("models")
    else:
        items = None
    if not isinstance(items, list):
        warn(f"model list from {redact_url(url)} is not a recognized list")
        return []

    models = []
    seen = set()
    for item in items:
        if not isinstance(item, dict):
            continue
        model_id = _first_str(item, "id", "model", "slug", "name")
        if not model_id or model_id in seen:
            continue
        seen.add(model_id)
        display_name = _first_str(item, "display_name", "displayName", "name")
        if display_name == model_id:
            display_name = None
        models.append(
            {
                "id": model_id,
                "display_name": display_name,
                "context_window": _first_int(
                    item,
                    "context_window",
                    "context_length",
                    "max_context_length",
                    "limits.context_window",
                    "top_provider.context_length",
                    "architecture.context_window",
                ),
                "max_tokens": _first_int(
                    item,
                    "max_output_tokens",
                    "max_completion_tokens",
                    "max_tokens",
                    "limits.max_output_tokens",
                    "top_provider.max_completion_tokens",
                ),
                "input": _first_modalities(
                    item,
                    "input_modalities",
                    "modalities",
                    "architecture.input_modalities",
                    "capabilities.input_modalities",
                    "input",
                ),
            }
        )
    if not models:
        warn(f"model list from {redact_url(url)} was empty or in an unknown shape")
    return models


def default_meta(models, model_id):
    return next((model for model in models if model["id"] == model_id), None)


# ---------------------------------------------------------------------------
# dsh configuration
# ---------------------------------------------------------------------------
def merge_models(existing, fetched):
    out = (
        [copy.deepcopy(model) if isinstance(model, dict) else model for model in existing]
        if isinstance(existing, list)
        else []
    )
    index = {
        model.get("id"): position
        for position, model in enumerate(out)
        if isinstance(model, dict) and isinstance(model.get("id"), str)
    }
    scalar_ids = {model for model in out if isinstance(model, str)}

    def apply_meta(entry, meta):
        entry["id"] = meta["id"]
        if meta.get("context_window"):
            entry["contextWindow"] = meta["context_window"]
        if meta.get("max_tokens"):
            entry["maxTokens"] = meta["max_tokens"]
        if meta.get("input"):
            entry["input"] = list(meta["input"])

    for meta in fetched:
        if meta["id"] in scalar_ids:
            continue
        position = index.get(meta["id"])
        if position is None:
            entry = {}
            apply_meta(entry, meta)
            out.append(entry)
            index[meta["id"]] = len(out) - 1
        else:
            apply_meta(out[position], meta)
    if DEFAULT_MODEL and DEFAULT_MODEL not in index and DEFAULT_MODEL not in scalar_ids:
        entry = {"id": DEFAULT_MODEL}
        meta = default_meta(fetched, DEFAULT_MODEL)
        if meta:
            apply_meta(entry, meta)
        out.insert(0, entry)
    elif DEFAULT_MODEL and DEFAULT_MODEL in index:
        # Keep the configured default first so it is what the pickers open on.
        position = index[DEFAULT_MODEL]
        if position > 0:
            out.insert(0, out.pop(position))
    return out


def build_provider(existing):
    existing = existing if isinstance(existing, dict) else {}
    provider = {}
    if API_KEY:
        provider["apiKeyEnv"] = API_KEY_ENV
    provider["baseURL"] = BASE
    provider["api"] = "openai-completions"
    models = merge_models(existing.get("models"), FETCHED)
    if models:
        provider["models"] = models
    for key, value in existing.items():
        if key not in provider:
            provider[key] = value
    return provider


def top_level_entries(lines):
    spans = []
    start = None
    for index, line in enumerate(lines):
        if re.match(r"^-(?:\s|$)", line):
            if start is not None:
                spans.append((start, index))
            start = index
    if start is not None:
        spans.append((start, len(lines)))
    return spans


def entry_id(lines, start):
    match = re.match(r"^-\s+id:\s*(.+?)\s*$", lines[start])
    return parse_scalar(match.group(1)) if match else None


def entry_is_insert(lines, start):
    return bool(re.match(r"^-\s+insert:\s*(.*)$", lines[start]))


def find_key(lines, start, end, key, min_indent=0):
    pattern = re.compile(r"^(\s*)" + re.escape(key) + r":(.*)$")
    for index in range(start, end):
        match = pattern.match(lines[index])
        if match and len(match.group(1)) >= min_indent:
            return index, len(match.group(1)), match.group(2)
    return None


def block_end(lines, index, end, indent):
    cursor = index + 1
    while cursor < end:
        line = lines[cursor]
        if not line.strip():
            cursor += 1
            continue
        current = len(line) - len(line.lstrip())
        if current <= indent:
            break
        cursor += 1
    return cursor


def insert_items(lines, start, end):
    """Direct `- id:` items of an `- insert:` entry, with their line spans."""
    item_indent = None
    items = []
    current = None
    for index in range(start + 1, end):
        line = lines[index]
        match = re.match(r"^(\s*)- (.*)$", line)
        if match and (item_indent is None or len(match.group(1)) == item_indent):
            if item_indent is None:
                item_indent = len(match.group(1))
            if current is not None:
                items.append((current, index))
            current = index
    if current is not None:
        items.append((current, end))
    result = []
    for item_start, item_end in items:
        item_id = None
        server_name = None
        for line in lines[item_start:item_end]:
            id_match = re.match(r"^\s*-\s+id:\s*(.+?)\s*$", line)
            if id_match and item_id is None:
                item_id = parse_scalar(id_match.group(1))
            name_match = re.match(r"^\s*serverName:\s*(.+?)\s*$", line)
            if name_match and server_name is None:
                server_name = parse_scalar(name_match.group(1))
        result.append((item_start, item_end, item_id, server_name))
    return item_indent, result


def mcp_item(server, url):
    config = {
        "serverName": server,
        "transport": "streamable-http",
        "url": url,
    }
    if API_KEY:
        config["headers"] = {
            "Authorization": JsExpr("`Bearer ${process.env.MAGPIE_API_KEY}`")
        }
    config["failOnStartupError"] = False
    return {
        "id": f"mcp-{server}",
        "name": "@deepseek-ai/dsh-mcp-client",
        "config": config,
    }


def replace_magpie_block(lines, start, end, provider):
    providers = find_key(lines, start, end, "providers")
    if providers:
        providers_index, providers_indent, _ = providers
        providers_end = block_end(lines, providers_index, end, providers_indent)
        magpie = find_key(lines, providers_index + 1, providers_end, "magpie")
        if magpie:
            magpie_index, magpie_indent, rest = magpie
            if rest.strip() and not rest.strip().startswith("#"):
                # Flow mapping or scalar; replace the single line.
                block = dump_yaml_block({"magpie": provider}, magpie_indent)
                lines[magpie_index:magpie_index + 1] = block
            else:
                magpie_end = block_end(lines, magpie_index, providers_end, magpie_indent)
                while magpie_end > magpie_index + 1 and not lines[magpie_end - 1].strip():
                    magpie_end -= 1
                lines[magpie_index:magpie_end] = dump_yaml_block(
                    {"magpie": provider}, magpie_indent
                )
            return True
        block = dump_yaml_block({"magpie": provider}, providers_indent + 2)
        lines[providers_index + 1:providers_index + 1] = block
        return True

    config = find_key(lines, start, end, "config")
    if config:
        config_index, config_indent, rest = config
        if rest.strip() and not rest.strip().startswith("#"):
            return False
        block = dump_yaml_block(
            {"providers": {PROVIDER: provider}}, config_indent + 2
        )
        lines[config_index + 1:config_index + 1] = block
        return True

    insert_at = start + 1
    if insert_at < end and re.match(r"^\s+name:", lines[insert_at]):
        insert_at += 1
    block = dump_yaml_block(
        {"config": {"providers": {PROVIDER: provider}}}, 2
    )
    lines[insert_at:insert_at] = block
    return True


def update_agent_default(lines, start, end):
    """Only manage the default model entry when it already points at Magpie.

    A user's own entry (any other provider) is left exactly as it is. Returns
    True when the entry belongs to Magpie (and was updated) or is absent (and
    should be appended by the caller).
    """
    if not DEFAULT_MODEL:
        return None
    config = find_key(lines, start, end, "config")
    provider_value = None
    config_end = end
    if config:
        config_index, config_indent, _ = config
        config_end = block_end(lines, config_index, end, config_indent)
        provider = find_key(lines, config_index + 1, config_end, "provider")
        if provider:
            provider_value = parse_scalar(provider[2])
    if provider_value != PROVIDER:
        return False
    # Update the model value, inserting it after provider when absent.
    model = find_key(lines, start, config_end, "model")
    if model:
        model_index, model_indent, _ = model
        lines[model_index] = f"{' ' * model_indent}model: {DEFAULT_MODEL}"
    else:
        provider = find_key(lines, start, config_end, "provider")
        insert_at = provider[0] + 1 if provider else start + 1
        indent = provider[1] if provider else 2
        lines.insert(insert_at, f"{' ' * indent}model: {DEFAULT_MODEL}")
    return True


def update_profile_patch(path: Path, create: bool, manage_default: bool):
    try:
        text = path.read_text(encoding="utf-8")
    except FileNotFoundError:
        if not create:
            return False
        text = ""
    except OSError as exc:
        warn(f"cannot read {path}: {exc}")
        return False

    try:
        data = ensure_patch_list(text)
    except ValueError as exc:
        warn(f"cannot parse {path}: {exc}")
        return False

    lines = text.splitlines()
    if not lines or text.strip() == "[]":
        lines = []
    if not top_level_entries(lines):
        lines = drop_empty_flow_list(lines)

    spans = top_level_entries(lines)
    provider_index = None
    default_index = None
    for span_index, (start, end) in enumerate(spans):
        name = entry_id(lines, start)
        if name == "llm-pi-ai":
            provider_index = span_index
        elif name == "agent-default-model":
            default_index = span_index

    changed = False
    if provider_index is not None:
        start, end = spans[provider_index]
        entry = data[provider_index] if provider_index < len(data) else {}
        existing = {}
        if isinstance(entry, dict):
            existing = (
                entry.get("config", {}).get("providers", {}).get(PROVIDER, {})
                if isinstance(entry.get("config"), dict)
                and isinstance(entry["config"].get("providers"), dict)
                else {}
            )
        provider = build_provider(existing)
        if replace_magpie_block(lines, start, end, provider):
            changed = True
        else:
            warn(f"could not update the {PROVIDER} provider in {path}; unsupported layout")
    elif create:
        provider = build_provider({})
        new_lines = dump_yaml_items(
            [
                {
                    "id": "llm-pi-ai",
                    "name": "@deepseek-ai/dsh-llm-pi-ai",
                    "config": {"providers": {PROVIDER: provider}},
                }
            ]
        )
        if lines and lines[-1].strip():
            lines.append("")
        lines.extend(new_lines)
        changed = True

    if manage_default and DEFAULT_MODEL:
        spans = top_level_entries(lines)
        default_index = None
        for span_index, (start, end) in enumerate(spans):
            if entry_id(lines, start) == "agent-default-model":
                default_index = span_index
        if default_index is not None:
            start, end = spans[default_index]
            data = ensure_patch_list("\n".join(lines))
            entry = data[default_index] if default_index < len(data) else {}
            provider_value = None
            if isinstance(entry, dict):
                provider_value = entry.get("config", {}).get("provider") if isinstance(entry.get("config"), dict) else None
            if provider_value == PROVIDER:
                if update_agent_default(lines, start, end):
                    changed = True
        else:
            if lines and lines[-1].strip():
                lines.append("")
            lines.extend(
                dump_yaml_items(
                    [
                        {
                            "id": "agent-default-model",
                            "name": "@deepseek-ai/dsh-agent-default-model",
                            "config": {"provider": PROVIDER, "model": DEFAULT_MODEL},
                        }
                    ]
                )
            )
            changed = True

    if not changed:
        return False
    new_text = "\n".join(lines).rstrip("\n") + "\n"
    try:
        ensure_patch_list(new_text)
    except ValueError as exc:
        warn(f"refusing to write invalid YAML to {path}: {exc}")
        return False
    return write_if_changed(path, new_text, 0o644)


def profile_is_eligible(name, directory: Path):
    if name == "multica":
        return True
    manifest = directory / "package.json"
    try:
        data = json.loads(manifest.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError):
        return False
    bundles = (
        data.get("dsh", {}).get("profile", {}).get("bundles", [])
        if isinstance(data, dict)
        else []
    )
    return "@deepseek-ai/dsh-base" in bundles


def render_dsh():
    profiles_root = DSH_HOME / "profiles"
    directories = {}
    if profiles_root.is_dir():
        for directory in sorted(profiles_root.iterdir()):
            if directory.is_dir():
                directories[directory.name] = directory
    directories.setdefault("multica", profiles_root / "multica")

    changed = []
    for name, directory in directories.items():
        if not profile_is_eligible(name, directory):
            continue
        path = directory / "cordis.patch.yml"
        create = name == "multica" or path.exists()
        if update_profile_patch(path, create=create, manage_default=True):
            changed.append(path)

    global_patch = DSH_HOME / "cordis.patch.yml"
    if global_patch.exists():
        # A provider block in the global layer is the user's own layout; update
        # it only when it already exists there.
        if update_profile_patch(global_patch, create=False, manage_default=False):
            changed.append(global_patch)

    return changed


# -- MCP entries ------------------------------------------------------------
def update_mcp_in_file(path: Path):
    try:
        text = path.read_text(encoding="utf-8")
    except FileNotFoundError:
        return set(), False
    except OSError as exc:
        warn(f"cannot read {path}: {exc}")
        return set(), False
    try:
        ensure_patch_list(text)
    except ValueError as exc:
        warn(f"cannot parse {path}: {exc}")
        return set(), False

    lines = text.splitlines()
    found = set()
    changed = False
    for start, end in reversed(top_level_entries(lines)):
        if not entry_is_insert(lines, start):
            continue
        item_indent, items = insert_items(lines, start, end)
        for item_start, item_end, item_id, server_name in reversed(items):
            for server, suffix in MCP_SERVERS:
                if item_id != f"mcp-{server}" and server_name != server:
                    continue
                if item_indent is None:
                    continue
                lines[item_start:item_end] = dump_yaml_items(
                    [mcp_item(server, BASE + suffix)], item_indent
                )
                found.add(server)
                changed = True
    if not changed:
        return found, False
    new_text = "\n".join(lines).rstrip("\n") + "\n"
    try:
        ensure_patch_list(new_text)
    except ValueError as exc:
        warn(f"refusing to write invalid YAML to {path}: {exc}")
        return found, False
    changed = write_if_changed(path, new_text, 0o644)
    return found, changed


def add_missing_mcp_to_global(missing):
    if not missing:
        return False
    path = DSH_HOME / "cordis.patch.yml"
    try:
        text = path.read_text(encoding="utf-8")
    except FileNotFoundError:
        text = (
            "# Magpie MCP servers are managed by the container entrypoint\n"
            "# (scripts/render-config.py). Everything else in this file is preserved.\n"
        )
    except OSError as exc:
        warn(f"cannot read {path}: {exc}")
        return False
    try:
        ensure_patch_list(text)
    except ValueError as exc:
        warn(f"cannot parse {path}: {exc}")
        return False

    lines = text.splitlines()
    if not top_level_entries(lines):
        lines = drop_empty_flow_list(lines)
    items = [mcp_item(server, BASE + dict(MCP_SERVERS)[server]) for server in missing]
    insert_span = None
    for start, end in top_level_entries(lines):
        if entry_is_insert(lines, start):
            insert_span = (start, end)
            break

    if insert_span is None:
        if lines and lines[-1].strip():
            lines.append("")
        lines.append("- insert:")
        lines.extend(dump_yaml_items(items, 4))
    else:
        start, end = insert_span
        first_line = lines[start]
        if re.match(r"^-\s+insert:\s*\[\s*\]\s*(?:#.*)?$", first_line):
            lines[start:start + 1] = ["- insert:"] + dump_yaml_items(items, 4)
        else:
            item_indent, _ = insert_items(lines, start, end)
            indent = item_indent if item_indent is not None else 4
            insert_at = end
            while insert_at > start + 1 and not lines[insert_at - 1].strip():
                insert_at -= 1
            lines[insert_at:insert_at] = dump_yaml_items(items, indent)
            if end == len(lines):
                pass

    new_text = "\n".join(lines).rstrip("\n") + "\n"
    try:
        ensure_patch_list(new_text)
    except ValueError as exc:
        warn(f"refusing to write invalid YAML to {path}: {exc}")
        return False
    return write_if_changed(path, new_text, 0o644)


def render_dsh_mcp():
    patch_files = [DSH_HOME / "cordis.patch.yml"]
    profiles_root = DSH_HOME / "profiles"
    if profiles_root.is_dir():
        for directory in sorted(profiles_root.iterdir()):
            patch = directory / "cordis.patch.yml"
            if patch.is_file():
                patch_files.append(patch)
    found = set()
    changed = False
    for patch in patch_files:
        patch_found, patch_changed = update_mcp_in_file(patch)
        found.update(patch_found)
        changed = changed or patch_changed
    missing = [server for server, _ in MCP_SERVERS if server not in found]
    changed = add_missing_mcp_to_global(missing) or changed
    return changed


# ---------------------------------------------------------------------------
# Codex configuration
# ---------------------------------------------------------------------------
def toml_string(value: str) -> str:
    return json.dumps(value, ensure_ascii=False)


TABLE_HEADER_RE = re.compile(r"^\s*\[\[?([^\]]+)\]\]?\s*(?:#.*)?$")
TOML_KEY_RE = re.compile(
    r"^(\s*)((?:[A-Za-z0-9_-]+|\"[^\"]+\"|'[^']+')"
    r"(?:\s*\.\s*(?:[A-Za-z0-9_-]+|\"[^\"]+\"|'[^']+'))*)\s*="
)


def _toml_key_name(raw: str) -> str:
    parts = []
    for part in re.split(r"\s*\.\s*", raw.strip()):
        part = part.strip()
        if len(part) >= 2 and part[0] == part[-1] and part[0] in "\"'":
            part = part[1:-1]
        parts.append(part)
    return ".".join(parts)


def find_table(lines, name):
    for index, line in enumerate(lines):
        match = TABLE_HEADER_RE.match(line)
        if not match:
            continue
        normalized = ".".join(
            part.strip().strip('"').strip("'") for part in match.group(1).split(".")
        )
        if normalized != name:
            continue
        end = index + 1
        while end < len(lines) and not TABLE_HEADER_RE.match(lines[end]):
            end += 1
        return index, end
    return None


def upsert_table(lines, name, managed, remove=()):
    """Merge managed keys into one TOML table without disturbing anything else.

    Comments, blank lines and keys the user added inside the table keep their
    place; only keys owned by this renderer are rewritten or removed. The
    previous implementation replaced the whole block, which also deleted the
    comments a user keeps between two tables.
    """
    span = find_table(lines, name)
    if span is None:
        if lines and lines[-1].strip():
            lines.append("")
        lines.append(f"[{name}]")
        lines.extend(f"{key} = {value}" for key, value in managed.items())
        return
    start, end = span

    # Split the body into assignment groups and verbatim (comment/blank) lines.
    groups = []
    cursor = start + 1
    while cursor < end:
        line = lines[cursor]
        stripped = line.strip()
        if not stripped or stripped.startswith("#"):
            groups.append(("raw", None, None, [line]))
            cursor += 1
            continue
        match = TOML_KEY_RE.match(line)
        if not match:
            groups.append(("raw", None, None, [line]))
            cursor += 1
            continue
        key = _toml_key_name(match.group(2))
        indent = match.group(1)
        group = [line]
        cursor += 1
        while cursor < end:
            following = lines[cursor]
            if TOML_KEY_RE.match(following) or TABLE_HEADER_RE.match(following):
                break
            if not following.strip() or following.lstrip().startswith("#"):
                break
            group.append(following)
            cursor += 1
        groups.append(("key", key, indent, group))

    remove = set(remove)
    body = []
    seen = set()
    last_key_end = 0
    for kind, key, indent, group in groups:
        if kind != "key":
            body.extend(group)
            continue
        if key in remove:
            continue
        if key in managed:
            body.append(f"{indent}{key} = {managed[key]}")
            seen.add(key)
        else:
            body.extend(group)
        last_key_end = len(body)

    missing = [key for key in managed if key not in seen]
    if missing:
        body[last_key_end:last_key_end] = [
            f"{key} = {managed[key]}" for key in missing
        ]

    lines[start:end] = [lines[start]] + body


def set_top_level(lines, key, value):
    first_table = next(
        (index for index, line in enumerate(lines) if re.match(r"^\s*\[", line)),
        len(lines),
    )
    pattern = re.compile(r"^\s*" + re.escape(key) + r"\s*=")
    for index in range(first_table):
        if pattern.match(lines[index]):
            lines[index] = f"{key} = {value}"
            return
    insert_at = first_table
    while insert_at > 0 and not lines[insert_at - 1].strip():
        insert_at -= 1
    lines.insert(insert_at, f"{key} = {value}")


def codex_builtin_catalog():
    executable = shutil.which("codex")
    if not executable:
        raise RuntimeError("the codex executable is not on PATH")
    with tempfile.TemporaryDirectory(prefix="magpie-codex.") as tmp:
        environment = dict(
            os.environ, HOME=tmp, CODEX_HOME=os.path.join(tmp, ".codex")
        )
        os.makedirs(environment["CODEX_HOME"])
        result = subprocess.run(
            [executable, "debug", "models"],
            env=environment,
            capture_output=True,
            text=True,
            timeout=60,
        )
        if result.returncode != 0:
            raise RuntimeError(result.stderr.strip() or "codex debug models failed")
        data = json.loads(result.stdout)
    if not isinstance(data, dict) or not isinstance(data.get("models"), list):
        raise RuntimeError("codex debug models returned an unexpected document")
    return data


def merge_codex_catalog(catalog, fetched):
    entries = catalog.get("models")
    if not isinstance(entries, list):
        raise ValueError("catalog has no models array")
    by_slug = {
        entry.get("slug"): entry
        for entry in entries
        if isinstance(entry, dict) and isinstance(entry.get("slug"), str)
    }
    template = entries[0] if entries and isinstance(entries[0], dict) else None
    priorities = [
        entry.get("priority")
        for entry in entries
        if isinstance(entry, dict) and isinstance(entry.get("priority"), int)
    ]
    next_priority = (max(priorities) + 1) if priorities else 1

    models = list(fetched)
    if DEFAULT_MODEL and DEFAULT_MODEL not in {model["id"] for model in models}:
        models.insert(0, {"id": DEFAULT_MODEL})

    for meta in models:
        entry = by_slug.get(meta["id"])
        if entry is None:
            if template is None:
                continue
            entry = copy.deepcopy(template)
            entry["slug"] = meta["id"]
            entry["display_name"] = meta.get("display_name") or meta["id"]
            entry["description"] = f"Magpie gateway model {meta['id']}"
            entry["priority"] = next_priority
            next_priority += 1
            entries.append(entry)
            by_slug[meta["id"]] = entry
        # Only overwrite the human name when the gateway supplies one; falling
        # back to the id here would erase a catalog's existing display names.
        if meta.get("display_name"):
            entry["display_name"] = meta["display_name"]
        if meta.get("context_window"):
            entry["context_window"] = meta["context_window"]
            entry["max_context_window"] = meta["context_window"]
        if meta.get("input"):
            entry["input_modalities"] = list(meta["input"])


def render_codex_catalog(config):
    configured = config.get("model_catalog_json")
    if isinstance(configured, str) and configured.strip():
        path = Path(os.path.expanduser(configured.strip()))
        if not path.is_absolute():
            path = CODEX_HOME / path
    else:
        path = CODEX_HOME / "models.json"

    try:
        if path.exists():
            data = json.loads(path.read_text(encoding="utf-8"))
            if not isinstance(data, dict):
                raise ValueError("catalog is not a JSON object")
        else:
            data = codex_builtin_catalog()
        merge_codex_catalog(data, FETCHED)
    except Exception as exc:  # noqa: BLE001 - never fatal
        warn(f"cannot update the Codex model catalog at {path}: {exc}")
        return path, False, False

    rendered = json.dumps(data, ensure_ascii=False, separators=(",", ":"))
    changed = write_if_changed(path, rendered, 0o600)
    return path, path.exists(), changed


def default_context_window():
    """Context window from the gateway, never from a cloned catalog template.

    Without a successful /v1/models call the existing Codex value is left alone:
    a template entry belongs to another model and would report a wrong window.
    """
    meta = default_meta(FETCHED, DEFAULT_MODEL)
    return meta["context_window"] if meta else None


def render_codex():
    path = CODEX_HOME / "config.toml"
    try:
        text = path.read_text(encoding="utf-8")
    except FileNotFoundError:
        text = ""
    except OSError as exc:
        warn(f"cannot read {path}: {exc}")
        return False
    try:
        import tomllib

        config = tomllib.loads(text) if text.strip() else {}
    except Exception as exc:  # tomllib.TOMLDecodeError is a ValueError
        warn(f"cannot parse {path}: {exc}")
        return False

    catalog_path, catalog_usable, catalog_changed = render_codex_catalog(config)
    lines = text.splitlines()

    if DEFAULT_MODEL:
        set_top_level(lines, "model", toml_string(DEFAULT_MODEL))
        set_top_level(lines, "model_provider", toml_string(PROVIDER))
        context_window = default_context_window()
        if context_window:
            set_top_level(lines, "model_context_window", str(context_window))
    if catalog_usable:
        set_top_level(lines, "model_catalog_json", toml_string(str(catalog_path)))

    provider_managed = {
        "name": toml_string("magpie"),
        "base_url": toml_string(BASE + "/v1"),
        "wire_api": toml_string("responses"),
    }
    if API_KEY:
        provider_managed["env_key"] = toml_string(API_KEY_ENV)
    provider_managed["requires_openai_auth"] = "false"
    provider_remove = {"experimental_bearer_token"} if API_KEY else {"env_key"}
    upsert_table(lines, "model_providers.magpie", provider_managed, provider_remove)

    for server, suffix in MCP_SERVERS:
        managed = {"url": toml_string(BASE + suffix)}
        remove = set()
        if API_KEY:
            managed["bearer_token_env_var"] = toml_string(API_KEY_ENV)
            remove.add("http_headers")
        else:
            remove.add("bearer_token_env_var")
        upsert_table(lines, f"mcp_servers.{server}", managed, remove)

    rendered = "\n".join(lines).rstrip("\n") + "\n"
    try:
        import tomllib

        tomllib.loads(rendered)
    except Exception as exc:
        warn(f"refusing to write invalid TOML to {path}: {exc}")
        return False
    return write_if_changed(path, rendered, 0o600) or catalog_changed


# ---------------------------------------------------------------------------
# Claude Code configuration
# ---------------------------------------------------------------------------
def render_claude():
    settings_path = HOME / ".claude" / "settings.json"
    settings = load_json(settings_path, {})
    if settings is None:
        return False
    environment = settings.get("env")
    if environment is None:
        environment = {}
        settings["env"] = environment
    if not isinstance(environment, dict):
        warn(f"{settings_path}: env is not an object; leaving it untouched")
        return False
    environment["ANTHROPIC_BASE_URL"] = BASE
    if API_KEY:
        environment["ANTHROPIC_AUTH_TOKEN"] = API_KEY
    if DEFAULT_MODEL:
        for alias in CLAUDE_ALIASES:
            environment[alias] = DEFAULT_MODEL
    changed = write_if_changed(settings_path, dump_json(settings), 0o600)

    user_config_path = HOME / ".claude.json"
    user_config = load_json(user_config_path, {})
    if user_config is None:
        return changed
    servers = user_config.get("mcpServers")
    if servers is None:
        servers = {}
        user_config["mcpServers"] = servers
    if not isinstance(servers, dict):
        warn(f"{user_config_path}: mcpServers is not an object; leaving it untouched")
        return changed
    for server, suffix in MCP_SERVERS:
        entry = {"type": "http", "url": BASE + suffix}
        if API_KEY:
            entry["headers"] = {"Authorization": f"Bearer {API_KEY}"}
        servers[server] = entry
    return write_if_changed(user_config_path, dump_json(user_config), 0o600) or changed


# ---------------------------------------------------------------------------
# Entry point
# ---------------------------------------------------------------------------
FETCHED = []


def main():
    global FETCHED
    if not BASE:
        log("MAGPIE_BASE_URL is not set; leaving the tool configuration unchanged")
        return 0

    FETCHED = fetch_models()

    failures = 0
    for name, render in (
        ("dsh", render_dsh),
        ("dsh MCP", render_dsh_mcp),
        ("Codex", render_codex),
        ("Claude Code", render_claude),
    ):
        try:
            result = render()
            if result:
                log(f"updated {name} configuration")
        except Exception as exc:  # noqa: BLE001 - rendering must never abort startup
            warn(f"{name} rendering failed: {exc}")
            failures += 1

    if failures:
        warn(f"{failures} renderer(s) failed; the container will keep starting")
    return 0


if __name__ == "__main__":
    sys.exit(main())