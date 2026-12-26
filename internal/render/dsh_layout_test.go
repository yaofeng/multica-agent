package render

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestDSHLayoutDecisionSupported(t *testing.T) {
	blockModelsBoundary := `      magpie:
        # provider header comment
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        requestHeaders:
          X-Custom: !!js 'process.env.CUSTOM'
        models:
          - 'user/quoted-model'
          - id: user/keep
            contextWindow: 4096
            customLabel: keep-label
        # provider footer comment
`
	flowModelsBoundary := `      magpie:
        # flow models header
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models: [{id: user/keep-flow, customLabel: keep-flow}, 'user/quoted-flow'] # keep models comment
        retryPolicy:
          mode: normal
          maxRetries: 5
`
	flowProviderBoundary := `      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, customField: keep-flow, requestHeaders: {X-Custom: !!js 'process.env.CUSTOM'}, models: [{id: user/keep-flow, customLabel: keep-flow}, 'user/quoted-flow']} # keep flow trailing comment
`
	baseProfilePrefix := `# top profile comment
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    custom: keep-config
    providers:
      other:
        baseURL: https://other.example
`
	baseProfileSuffix := `# between entries comment
- id: agent-default-model
  name: "@deepseek-ai/dsh-agent-default-model"
  config:
    provider: magpie
    model: ` + testDefault + `
# bottom profile comment
`
	cases := []struct {
		name      string
		boundary  string
		global    bool
		globalPre string
		globalMid string
		globalSuf string
		check     func(t *testing.T, rendered string, entries map[string]*Map, globalText string)
	}{
		{
			name:     "block provider with block models",
			boundary: blockModelsBoundary,
			check: func(t *testing.T, rendered string, entries map[string]*Map, _ string) {
				t.Helper()
				llm := entries["llm-pi-ai"]
				requireString(t, llm, "config.providers.magpie.baseURL", testServer.URL, "baseURL")
				requireString(t, llm, "config.providers.magpie.apiKeyEnv", APIKeyEnv, "apiKeyEnv")
				requireString(t, llm, "config.providers.other.baseURL", "https://other.example", "other provider")
				headers := valueAt(t, llm, "config.providers.magpie.requestHeaders")
				headerMap, _ := headers.(*Map)
				custom, _ := headerMap.Get("X-Custom")
				if expr, ok := custom.(JsExpr); !ok || string(expr) != "process.env.CUSTOM" {
					t.Fatalf("provider custom JsExpr header = %#v", custom)
				}
				if strings.Count(rendered, "- 'user/quoted-model'") != 1 {
					t.Errorf("quoted scalar model was not preserved once:\n%s", rendered)
				}
				models := valueAt(t, llm, "config.providers.magpie.models").([]any)
				keep := findModelMap(t, models, "user/keep")
				if keep == nil {
					t.Fatalf("custom mapping model dropped:\n%s", rendered)
				}
				requireString(t, keep, "customLabel", "keep-label", "existing model custom field")
				requireNumber(t, keep, "contextWindow", 4096, "existing model contextWindow")
				for _, comment := range []string{
					"# provider header comment",
					"# provider footer comment",
				} {
					if !strings.Contains(rendered, comment) {
						t.Errorf("provider comment %q lost:\n%s", comment, rendered)
					}
				}
			},
		},
		{
			name:     "block provider with flow models",
			boundary: flowModelsBoundary,
			check: func(t *testing.T, rendered string, entries map[string]*Map, _ string) {
				t.Helper()
				llm := entries["llm-pi-ai"]
				requireString(t, llm, "config.providers.magpie.baseURL", testServer.URL, "baseURL")
				requireNumber(t, llm, "config.providers.magpie.retryPolicy.maxRetries", 5, "custom retry policy")
				if strings.Count(rendered, "- 'user/quoted-flow'") != 1 {
					t.Errorf("quoted flow scalar model was not preserved once:\n%s", rendered)
				}
				models := valueAt(t, llm, "config.providers.magpie.models").([]any)
				keep := findModelMap(t, models, "user/keep-flow")
				if keep == nil {
					t.Fatalf("flow mapping model dropped:\n%s", rendered)
				}
				requireString(t, keep, "customLabel", "keep-flow", "flow model custom field")
				for _, comment := range []string{"# flow models header", "# keep models comment"} {
					if !strings.Contains(rendered, comment) {
						t.Errorf("models comment %q lost:\n%s", comment, rendered)
					}
				}
				if strings.Contains(rendered, "models: [") {
					t.Errorf("flow models line was not rewritten to block style:\n%s", rendered)
				}
			},
		},
		{
			name:     "own-line flow magpie provider",
			boundary: flowProviderBoundary,
			check: func(t *testing.T, rendered string, entries map[string]*Map, _ string) {
				t.Helper()
				llm := entries["llm-pi-ai"]
				requireString(t, llm, "config.providers.magpie.baseURL", testServer.URL, "baseURL")
				requireString(t, llm, "config.providers.magpie.apiKeyEnv", APIKeyEnv, "apiKeyEnv")
				requireString(t, llm, "config.providers.magpie.api", "openai-completions", "api")
				requireString(t, llm, "config.providers.magpie.customField", "keep-flow", "custom field")
				headers := valueAt(t, llm, "config.providers.magpie.requestHeaders")
				headerMap, _ := headers.(*Map)
				custom, _ := headerMap.Get("X-Custom")
				if expr, ok := custom.(JsExpr); !ok || string(expr) != "process.env.CUSTOM" {
					t.Fatalf("provider JsExpr header = %#v", custom)
				}
				if strings.Count(rendered, "- 'user/quoted-flow'") != 1 {
					t.Errorf("quoted scalar model was not preserved once:\n%s", rendered)
				}
				models := valueAt(t, llm, "config.providers.magpie.models").([]any)
				keep := findModelMap(t, models, "user/keep-flow")
				if keep == nil {
					t.Fatalf("existing model dropped:\n%s", rendered)
				}
				requireString(t, keep, "customLabel", "keep-flow", "existing model custom field")
				if !strings.Contains(rendered, "      magpie:") {
					t.Errorf("flow provider was not rewritten to canonical block style:\n%s", rendered)
				}
				if strings.Contains(rendered, "magpie: {") {
					t.Errorf("inline provider syntax survived rewrite:\n%s", rendered)
				}
				if strings.Count(rendered, "# keep flow trailing comment") != 1 {
					t.Errorf("trailing provider comment lost:\n%s", rendered)
				}
			},
		},
		{
			name:      "MCP block item with flow config",
			global:    true,
			globalPre: "# global top comment\n- insert:\n    - id: mcp-user\n      name: '@deepseek-ai/dsh-mcp-client'\n      config:\n        serverName: user-mcp\n        transport: streamable-http\n        url: https://user.example/mcp\n",
			globalMid: `    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      config: {serverName: magpie-web-search, transport: streamable-http, url: https://old.example/mcp/magpie/web-search, timeoutMs: 1500} # keep flow config comment
`,
			globalSuf: "# global trailing comment\n",
			check: func(t *testing.T, _ string, _ map[string]*Map, globalText string) {
				t.Helper()
				servers := yamlInsertItemsFromText(t, globalText)
				item := servers[WebSearch]
				if item == nil {
					t.Fatalf("web-search MCP item missing:\n%s", globalText)
				}
				requireString(t, item, "config.url", testServer.URL+WebSearchPath, "MCP URL")
				requireNumber(t, item, "config.timeoutMs", 1500, "custom config timeout")
				if !strings.Contains(globalText, "      config:\n") {
					t.Errorf("flow config was not rewritten to canonical block style:\n%s", globalText)
				}
				if strings.Contains(globalText, "config: {serverName: magpie-web-search") {
					t.Errorf("inline config survived rewrite:\n%s", globalText)
				}
				if strings.Count(globalText, "# keep flow config comment") != 1 {
					t.Errorf("flow config comment lost:\n%s", globalText)
				}
			},
		},
		{
			name:      "flow MCP sequence item",
			global:    true,
			globalPre: "# global top comment\n- insert:\n    - id: mcp-user\n      name: '@deepseek-ai/dsh-mcp-client'\n      config:\n        serverName: user-mcp\n        transport: streamable-http\n        url: https://user.example/mcp\n",
			globalMid: `    - {id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', customTop: keep-top, config: {serverName: magpie-web-search, transport: streamable-http, url: https://old.example/mcp/magpie/web-search, timeoutMs: 1500, headers: {X-Custom: keep-mcp}}} # keep flow mcp comment
`,
			globalSuf: "# global trailing comment\n",
			check: func(t *testing.T, _ string, _ map[string]*Map, globalText string) {
				t.Helper()
				if !strings.Contains(globalText, "    - id: mcp-magpie-web-search\n") {
					t.Errorf("flow MCP item was not rewritten to canonical block style:\n%s", globalText)
				}
				if strings.Contains(globalText, "- {id: mcp-magpie-web-search") {
					t.Errorf("inline MCP item survived rewrite:\n%s", globalText)
				}
				servers := yamlInsertItemsFromText(t, globalText)
				item := servers[WebSearch]
				if item == nil {
					t.Fatalf("web-search MCP item missing:\n%s", globalText)
				}
				requireString(t, item, "customTop", "keep-top", "custom top-level field")
				requireString(t, item, "config.url", testServer.URL+WebSearchPath, "MCP URL")
				requireNumber(t, item, "config.timeoutMs", 1500, "custom config timeout")
				requireString(t, item, "config.headers.X-Custom", "keep-mcp", "custom header")
				auth, ok := getPath(item, "config.headers.Authorization")
				if !ok {
					t.Fatalf("Authorization header missing:\n%s", globalText)
				}
				if _, ok := auth.(JsExpr); !ok {
					t.Fatalf("Authorization header = %#v, want JsExpr", auth)
				}
				if strings.Count(globalText, "# keep flow mcp comment") != 1 {
					t.Errorf("flow MCP trailing comment lost:\n%s", globalText)
				}
				if !strings.Contains(globalText, "# global trailing comment") {
					t.Errorf("global trailing comment lost:\n%s", globalText)
				}
			},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			home := setupTest(t)
			profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
			profilePrefix := baseProfilePrefix
			profileSuffix := baseProfileSuffix
			if testCase.global {
				profilePrefix = `# top profile comment
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep-profile
`
				profileSuffix = `
- id: agent-default-model
  config:
    provider: magpie
    model: ` + testDefault + `
`
			}
			profileText := profilePrefix + testCase.boundary + profileSuffix
			if err := os.WriteFile(profilePath, []byte(profileText), 0o644); err != nil {
				t.Fatal(err)
			}
			globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
			if testCase.global {
				globalText := testCase.globalPre + testCase.globalMid + testCase.globalSuf
				if err := os.WriteFile(globalPath, []byte(globalText), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if strings.Contains(strings.ToLower(stderr), "warning") {
				t.Fatalf("unexpected warning for supported layout: %s", stderr)
			}
			renderedProfile := readFile(t, profilePath)
			if !testCase.global {
				if !strings.HasPrefix(renderedProfile, profilePrefix) {
					t.Errorf("bytes before managed boundary changed:\n%s", renderedProfile)
				}
				if !strings.HasSuffix(renderedProfile, profileSuffix) {
					t.Errorf("bytes after managed boundary changed:\n%s", renderedProfile)
				}
			}
			renderedGlobal := readFile(t, globalPath)
			if testCase.global {
				if !strings.HasPrefix(renderedGlobal, testCase.globalPre) {
					t.Errorf("global bytes before managed MCP item changed:\n%s", renderedGlobal)
				}
				if !strings.Contains(renderedGlobal, testCase.globalSuf) {
					t.Errorf("global bytes after managed MCP item changed:\n%s", renderedGlobal)
				}
			}
			entries := yamlEntries(t, profilePath)
			testCase.check(t, renderedProfile, entries, renderedGlobal)
			afterFirst := takeSnapshot(t, home)
			if _, stderr, code := renderConfig(t, testServer.URL); code != 0 {
				t.Fatalf("second exit code %d: %s", code, stderr)
			}
			if afterSecond := takeSnapshot(t, home); !reflect.DeepEqual(afterFirst, afterSecond) {
				t.Fatal("supported layout render is not idempotent")
			}
		})
	}
}

func findModelMap(t *testing.T, models []any, id string) *Map {
	t.Helper()
	for _, raw := range models {
		model, ok := raw.(*Map)
		if !ok {
			continue
		}
		if got, _ := model.GetString("id"); got == id {
			return model
		}
	}
	return nil
}

func yamlInsertItemsFromText(t *testing.T, text string) map[string]*Map {
	t.Helper()
	value, err := parseYAML(text)
	if err != nil {
		t.Fatalf("parse YAML text: %v", err)
	}
	out := make(map[string]*Map)
	list, _ := value.([]any)
	for _, rawEntry := range list {
		entry, ok := rawEntry.(*Map)
		if !ok {
			continue
		}
		insertValue, ok := entry.Get("insert")
		if !ok {
			continue
		}
		items, _ := insertValue.([]any)
		for _, rawItem := range items {
			item, _ := rawItem.(*Map)
			if item == nil {
				continue
			}
			configValue, _ := item.Get("config")
			configMap, _ := configValue.(*Map)
			if name, ok := configMap.GetString("serverName"); ok {
				out[name] = item
			}
		}
	}
	return out
}

func TestDSHLayoutDecisionRefusals(t *testing.T) {
	profileSuffix := `- id: agent-default-model
  config:
    provider: magpie
    model: old-default

- insert:
    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
`
	cases := []struct {
		name         string
		prefix       string
		body         string
		warningParts []string
	}{
		{
			name:   "whole-inline duplicate model ids",
			prefix: "# top comment\n- id: llm-pi-ai\n  name: \"@deepseek-ai/dsh-llm-pi-ai\"\n",
			body: `  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: ['user/dup', {id: user/dup, contextWindow: 1}]}
`,
			warningParts: []string{"duplicate", "config.providers.magpie", "remove or rename"},
		},
		{
			name:   "shared-line non-empty flow providers parent",
			prefix: "# top comment\n- id: llm-pi-ai\n  name: \"@deepseek-ai/dsh-llm-pi-ai\"\n",
			body: `  config:
    providers: {magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}, other: {baseURL: https://other.example}}
`,
			warningParts: []string{"config.providers", "flow", "move", "own line"},
		},
		{
			name:   "shared-line non-empty flow config parent",
			prefix: "# top comment\n- id: llm-pi-ai\n  name: \"@deepseek-ai/dsh-llm-pi-ai\"\n",
			body: `  config: {providers: {magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}}, custom: keep}
`,
			warningParts: []string{"config", "flow", "move", "own line"},
		},
		{
			name: "cross-boundary alias in inline provider",
			prefix: `# top comment
- id: holder
  payload: &shared-model
    id: user/shared-model
    contextWindow: 7
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
`,
			body: `  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [*shared-model, {id: user/keep}]}
`,
			warningParts: []string{"alias", "config.providers.magpie", "remove"},
		},
		{
			name:   "merge key determines provider ownership",
			prefix: "# top comment\n- id: llm-pi-ai\n  name: \"@deepseek-ai/dsh-llm-pi-ai\"\n",
			body: `  config:
    providers:
      base: &base
        api: openai-completions
      magpie:
        <<: *base
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        models:
          - id: user/keep
`,
			warningParts: []string{"merge", "config.providers.magpie", "remove"},
		},
		{
			name:   "inline provider comment cannot be preserved losslessly",
			prefix: "# top comment\n- id: llm-pi-ai\n  name: \"@deepseek-ai/dsh-llm-pi-ai\"\n",
			body: `  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, # keep inline provider comment
        baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}
`,
			warningParts: []string{"comment", "config.providers.magpie", "preserve"},
		},
		{
			name:   "duplicate mapping key in provider",
			prefix: "# top comment\n- id: llm-pi-ai\n  name: \"@deepseek-ai/dsh-llm-pi-ai\"\n",
			body: `  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        baseURL: https://other.example
        models:
          - id: user/keep
`,
			warningParts: []string{"duplicate", "baseURL", "remove or rename"},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			home := setupTest(t)
			profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
			profileText := testCase.prefix + testCase.body + profileSuffix
			if err := os.WriteFile(profilePath, []byte(profileText), 0o644); err != nil {
				t.Fatal(err)
			}
			globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
			globalText := "# global comment\n- insert:\n    - id: mcp-user\n      name: '@deepseek-ai/dsh-mcp-client'\n      config:\n        serverName: user-mcp\n        transport: streamable-http\n        url: https://user.example/mcp\n"
			if err := os.WriteFile(globalPath, []byte(globalText), 0o644); err != nil {
				t.Fatal(err)
			}
			otherDir := filepath.Join(home, ".dsh", "profiles", "other")
			if err := os.MkdirAll(otherDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(otherDir, "package.json"), []byte(dshEligiblePackageJSON()), 0o644); err != nil {
				t.Fatal(err)
			}
			otherPatch := filepath.Join(otherDir, "cordis.patch.yml")
			if err := os.WriteFile(otherPatch, []byte(`# other valid profile
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/other-keep
`), 0o644); err != nil {
				t.Fatal(err)
			}
			beforeDSH := takeSnapshot(t, filepath.Join(home, ".dsh"))
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			line, ok := warningLineContaining(stderr, "refusing")
			if !ok {
				// Duplicate mapping keys are reported through the shared refusal
				// helper as well; keep the assertion useful for all cases.
				line, ok = warningLineContaining(stderr, "warning")
			}
			if !ok {
				t.Fatalf("expected refusal warning, got %q", stderr)
			}
			if !strings.Contains(line, profilePath) {
				t.Errorf("warning lacks file path: %q", line)
			}
			if !strings.Contains(line, ":") {
				t.Errorf("warning lacks line number: %q", line)
			}
			if !strings.Contains(line, "leaving DSH profile unchanged") {
				t.Errorf("warning lacks final refusal statement: %q", line)
			}
			for _, part := range testCase.warningParts {
				if !strings.Contains(strings.ToLower(line), strings.ToLower(part)) {
					t.Errorf("warning %q missing %q", line, part)
				}
			}
			if afterDSH := takeSnapshot(t, filepath.Join(home, ".dsh")); !reflect.DeepEqual(beforeDSH, afterDSH) {
				t.Fatal("DSH candidate group changed after structural refusal")
			}
			if got := readFile(t, profilePath); got != profileText {
				t.Fatalf("refused profile was rewritten:\n%s", got)
			}
			renderedGlobal := readFile(t, globalPath)
			if strings.Contains(renderedGlobal, "serverName: magpie") || strings.Contains(renderedGlobal, "id: mcp-magpie") {
				t.Fatalf("refused profile MCP item was supplemented into global patch:\n%s", renderedGlobal)
			}
			cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
			requireString(t, cfg, "model_providers.magpie.base_url", testServer.URL+"/v1", "Codex rendered after DSH refusal")
			settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
			requireString(t, settings, "env.ANTHROPIC_BASE_URL", testServer.URL, "Claude rendered after DSH refusal")
		})
	}
}

func TestDSHDuplicateValidationPrecedesCredentialConflict(t *testing.T) {
	home := setupTest(t)
	t.Setenv("MAGPIE_API_KEY", "")
	profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	profileText := `# top comment
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, apiKey: old-static-secret, baseURL: https://old.example, api: openai-completions, models: ['user/dup', {id: user/dup}]}
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
- insert:
    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
`
	if err := os.WriteFile(profilePath, []byte(profileText), 0o644); err != nil {
		t.Fatal(err)
	}
	globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
	globalText := "# global comment\n- insert:\n    - id: mcp-user\n      name: '@deepseek-ai/dsh-mcp-client'\n      config:\n        serverName: user-mcp\n        transport: streamable-http\n        url: https://user.example/mcp\n"
	if err := os.WriteFile(globalPath, []byte(globalText), 0o644); err != nil {
		t.Fatal(err)
	}
	stderr, code := renderConfigStderr(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	if _, conflict := warningLineContaining(stderr, "dsh provider", "existing credential"); conflict {
		t.Fatalf("credential conflict ran before duplicate validation: %s", stderr)
	}
	if count := countWarningLinesContaining(stderr, "duplicate model id", "config.providers.magpie", "leaving DSH profile unchanged"); count != 1 {
		t.Fatalf("expected one duplicate warning line, got %d: %s", count, stderr)
	}
	if got := readFile(t, profilePath); got != profileText {
		t.Fatalf("profile changed after duplicate refusal:\n%s", got)
	}
	if got := readFile(t, globalPath); strings.Contains(got, "magpie-web-search") {
		t.Fatalf("global patch was supplemented for refused profile:\n%s", got)
	}
}

func TestDSHRewritePreservesUntouchedBytes(t *testing.T) {
	t.Run("profile CRLF trailing blank lines", func(t *testing.T) {
		home := setupTest(t)
		profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
		profileText := strings.Join([]string{
			"# top comment",
			"- id: llm-pi-ai",
			`  name: "@deepseek-ai/dsh-llm-pi-ai"`,
			"  config:",
			"    providers:",
			"      magpie:",
			"        apiKeyEnv: OLD_MAGPIE_KEY",
			"        baseURL: https://old.example",
			"        api: openai-completions",
			"        models:",
			"          - id: user/keep",
			"- id: agent-default-model",
			"  config:",
			"    provider: magpie",
			"    model: old-default",
			"- insert:",
			"    - id: mcp-magpie-web-search",
			"      name: '@deepseek-ai/dsh-mcp-client'",
			"      config:",
			"        serverName: magpie-web-search",
			"        transport: streamable-http",
			"        url: https://old.example/mcp/magpie/web-search",
			"        headers:",
			"          Authorization: Bearer old-token",
			"# bottom comment",
			"",
			"",
		}, "\r\n") + "\r\n"
		if err := os.WriteFile(profilePath, []byte(profileText), 0o644); err != nil {
			t.Fatal(err)
		}
		stderr, code := renderConfigStderr(t, testServer.URL)
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		rendered := readFile(t, profilePath)
		withoutCRLF := strings.ReplaceAll(rendered, "\r\n", "")
		if strings.ContainsAny(withoutCRLF, "\r\n") {
			t.Fatalf("CRLF file gained lone LF or CR bytes:\n%q", rendered)
		}
		if !strings.HasPrefix(rendered, "# top comment\r\n") {
			t.Fatalf("prefix bytes changed:\n%q", rendered)
		}
		if !strings.HasSuffix(rendered, "# bottom comment\r\n\r\n\r\n") {
			t.Fatalf("trailing blank lines at EOF changed:\n%q", rendered)
		}
		entries := yamlEntries(t, profilePath)
		requireString(t, entries["llm-pi-ai"], "config.providers.magpie.baseURL", testServer.URL, "provider baseURL")
		requireString(t, entries["agent-default-model"], "config.model", testDefault, "default model")
		if !strings.Contains(rendered, testServer.URL+WebSearchPath) || strings.Contains(rendered, "Bearer old-token") {
			t.Fatalf("managed MCP item was not updated:\n%s", rendered)
		}
		afterFirst := takeSnapshot(t, filepath.Join(home, ".dsh"))
		if _, stderr, code := renderConfig(t, testServer.URL); code != 0 {
			t.Fatalf("second exit code %d: %s", code, stderr)
		}
		if afterSecond := takeSnapshot(t, filepath.Join(home, ".dsh")); !reflect.DeepEqual(afterFirst, afterSecond) {
			t.Fatal("byte-preserving render is not idempotent")
		}
	})

	t.Run("mixed line endings no final newline", func(t *testing.T) {
		home := setupTest(t)
		profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
		profileText := "# top LF comment\n" +
			"- id: llm-pi-ai\n" +
			"  name: \"@deepseek-ai/dsh-llm-pi-ai\"\n" +
			"  config:\n" +
			"    providers:\n" +
			"      magpie:\n" +
			"        apiKeyEnv: OLD_MAGPIE_KEY\n" +
			"        baseURL: https://old.example\n" +
			"        api: openai-completions\n" +
			"        models:\n" +
			"          - id: user/keep\n" +
			"- id: agent-default-model\n" +
			"  config:\n" +
			"    provider: magpie\n" +
			"    model: " + testDefault + "\n" +
			"# bottom CRLF line 1\r\n" +
			"# bottom CRLF line 2\r\n" +
			"# no newline end"
		if err := os.WriteFile(profilePath, []byte(profileText), 0o644); err != nil {
			t.Fatal(err)
		}
		stderr, code := renderConfigStderr(t, testServer.URL)
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		rendered := readFile(t, profilePath)
		if !strings.HasPrefix(rendered, "# top LF comment\n") {
			t.Fatalf("prefix bytes changed:\n%q", rendered)
		}
		suffix := "# bottom CRLF line 1\r\n# bottom CRLF line 2\r\n# no newline end"
		if !strings.HasSuffix(rendered, suffix) {
			t.Fatalf("suffix bytes or missing final newline changed:\n%q", rendered)
		}
		if strings.HasSuffix(rendered, "\n") {
			t.Fatalf("render added a trailing newline:\n%q", rendered)
		}
		entries := yamlEntries(t, profilePath)
		requireString(t, entries["llm-pi-ai"], "config.providers.magpie.baseURL", testServer.URL, "provider baseURL")
	})

	t.Run("global MCP trailing blank lines", func(t *testing.T) {
		home := setupTest(t)
		globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
		globalText := strings.Join([]string{
			"# global top",
			"- insert:",
			"    - id: mcp-user",
			"      name: '@deepseek-ai/dsh-mcp-client'",
			"      config:",
			"        serverName: user-mcp",
			"        transport: streamable-http",
			"        url: https://user.example/mcp",
			"    - id: mcp-magpie-web-search",
			"      name: '@deepseek-ai/dsh-mcp-client'",
			"      config:",
			"        serverName: magpie-web-search",
			"        transport: streamable-http",
			"        url: https://old.example/mcp/magpie/web-search",
			"- id: user-tail",
			"  config:",
			"    keep: yes",
			"# global tail",
			"",
			"",
		}, "\r\n") + "\r\n"
		if err := os.WriteFile(globalPath, []byte(globalText), 0o644); err != nil {
			t.Fatal(err)
		}
		stderr, code := renderConfigStderr(t, testServer.URL)
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		rendered := readFile(t, globalPath)
		withoutCRLF := strings.ReplaceAll(rendered, "\r\n", "")
		if strings.ContainsAny(withoutCRLF, "\r\n") {
			t.Fatalf("global CRLF file gained lone LF or CR bytes:\n%q", rendered)
		}
		tail := "- id: user-tail\r\n  config:\r\n    keep: yes\r\n# global tail\r\n\r\n\r\n"
		if !strings.HasSuffix(rendered, tail) {
			t.Fatalf("global trailing bytes changed:\n%q", rendered)
		}
		if strings.Contains(rendered, "https://old.example/mcp/magpie/web-search") {
			t.Fatalf("global MCP item was not updated:\n%s", rendered)
		}
		if !strings.Contains(rendered, "serverName: magpie-hub") {
			t.Fatalf("global missing MCP items were not supplemented:\n%s", rendered)
		}
	})
}

func TestDSHUnifiedPreWriteValidation(t *testing.T) {
	baseProfile := func(defaultBlock string) string {
		return `# top comment
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
          - id: ` + testDefault + `
` + defaultBlock + `- insert:
    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
`
	}
	setupOtherAndSnapshot := func(t *testing.T, home string) map[string]snapshotEntry {
		t.Helper()
		otherDir := filepath.Join(home, ".dsh", "profiles", "other")
		if err := os.MkdirAll(otherDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(otherDir, "package.json"), []byte(dshEligiblePackageJSON()), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(otherDir, "cordis.patch.yml"), []byte(`- id: llm-pi-ai
  config:
    providers:
      magpie:
        baseURL: https://old.example
        models: [{id: user/other}]
`), 0o644); err != nil {
			t.Fatal(err)
		}
		globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
		globalText := "# global comment\n- insert:\n    - id: mcp-user\n      name: '@deepseek-ai/dsh-mcp-client'\n      config:\n        serverName: user-mcp\n        transport: streamable-http\n        url: https://user.example/mcp\n"
		if err := os.WriteFile(globalPath, []byte(globalText), 0o644); err != nil {
			t.Fatal(err)
		}
		return takeSnapshot(t, filepath.Join(home, ".dsh"))
	}

	cases := []struct {
		name         string
		apiKey       string
		profileText  string
		lineNeedle   string
		lineNth      int
		expectedPath string
		warningParts []string
		forbidden    []string
	}{
		{
			name:         "default model flow config refused even when value matches",
			apiKey:       testKey,
			profileText:  baseProfile("- id: agent-default-model\n  config: {provider: magpie, model: " + testDefault + "}\n"),
			lineNeedle:   "  config: {provider: magpie",
			expectedPath: "id=agent-default-model.config",
			warningParts: []string{"agent-default-model", "config", "flow", "move", "rerun"},
		},
		{
			name:         "MCP flow internal comment precedes semantic unchanged",
			apiKey:       "",
			profileText:  baseProfile("- id: agent-default-model\n  config:\n    provider: magpie\n    model: " + testDefault + "\n"),
			lineNeedle:   "      config: {serverName: magpie-web-search",
			expectedPath: "insert[id=mcp-magpie-web-search].config",
			warningParts: []string{"mcp-magpie-web-search", "config", "comment", "block style", "rerun"},
		},
		{
			name:         "MCP flow internal comment precedes credential conflict",
			apiKey:       "",
			profileText:  baseProfile("- id: agent-default-model\n  config:\n    provider: magpie\n    model: " + testDefault + "\n"),
			lineNeedle:   "      config: {serverName: magpie-web-search",
			expectedPath: "insert[id=mcp-magpie-web-search].config",
			warningParts: []string{"mcp-magpie-web-search", "comment", "block style", "rerun"},
			forbidden:    []string{"DSH MCP item"},
		},
		{
			name:         "duplicate direct llm-pi-ai ownership refused",
			apiKey:       testKey,
			profileText:  baseProfile("- id: agent-default-model\n  config:\n    provider: magpie\n    model: old-default\n") + "- id: llm-pi-ai\n  config:\n    providers:\n      magpie:\n        baseURL: https://old.example\n        models:\n          - id: user/dup\n          - id: user/dup\n",
			lineNeedle:   "id: llm-pi-ai",
			lineNth:      2,
			expectedPath: "id=llm-pi-ai",
			warningParts: []string{"llm-pi-ai", "duplicate", "single", "rerun"},
		},
		{
			name:         "duplicate managed MCP ownership refused",
			apiKey:       testKey,
			profileText:  baseProfile("- id: agent-default-model\n  config:\n    provider: magpie\n    model: old-default\n")[:0] + duplicateMCPProfile(),
			lineNeedle:   "    - id: mcp-magpie-web-search",
			lineNth:      2,
			expectedPath: "insert[id=mcp-magpie-web-search]",
			warningParts: []string{"mcp-magpie-web-search", "duplicate", "single", "rerun"},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			home := setupTest(t)
			t.Setenv("MAGPIE_API_KEY", testCase.apiKey)
			profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
			profileText := testCase.profileText
			insertIndex := strings.Index(profileText, "- insert:\n")
			if testCase.name == "MCP flow internal comment precedes semantic unchanged" {
				profileText = profileText[:insertIndex] + "- insert:\n" +
					"    - id: mcp-magpie-web-search\n" +
					"      name: '@deepseek-ai/dsh-mcp-client'\n" +
					"      config: {serverName: magpie-web-search, # keep inline comment\n" +
					"        transport: streamable-http, url: " + testServer.URL + WebSearchPath + ", failOnStartupError: false}\n"
			}
			if testCase.name == "MCP flow internal comment precedes credential conflict" {
				profileText = strings.Replace(profileText, "baseURL: https://old.example", "baseURL: "+testServer.URL, 1)
				insertIndex = strings.Index(profileText, "- insert:\n")
				profileText = profileText[:insertIndex] + "- insert:\n" +
					"    - id: mcp-magpie-web-search\n" +
					"      name: '@deepseek-ai/dsh-mcp-client'\n" +
					"      config: {serverName: magpie-web-search, # keep inline comment\n" +
					"        transport: streamable-http, url: https://old.example/mcp/magpie/web-search, headers: {X-Api-Key: dsh-old-key}}\n"
			}
			if err := os.WriteFile(profilePath, []byte(profileText), 0o644); err != nil {
				t.Fatal(err)
			}
			before := setupOtherAndSnapshot(t, home)
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			line, ok := warningLineContaining(stderr, "refusing")
			if !ok {
				t.Fatalf("expected structured refusal warning, got %q", stderr)
			}
			nth := testCase.lineNth
			if nth < 1 {
				nth = 1
			}
			expectedLine := lineOfNthText(t, profileText, testCase.lineNeedle, nth)
			if locationNeedle := fmt.Sprintf("%s:%d:", profilePath, expectedLine); !strings.Contains(line, locationNeedle) {
				t.Errorf("warning %q missing file/use line %q", line, locationNeedle)
			}
			if pathNeedle := "key " + testCase.expectedPath + ":"; !strings.Contains(line, pathNeedle) {
				t.Errorf("warning %q missing key path %q", line, pathNeedle)
			}
			for _, part := range testCase.warningParts {
				if !strings.Contains(strings.ToLower(line), strings.ToLower(part)) {
					t.Errorf("warning %q missing %q", line, part)
				}
			}
			for _, part := range testCase.forbidden {
				if strings.Contains(strings.ToLower(stderr), strings.ToLower(part)) {
					t.Errorf("stderr unexpectedly contains %q: %s", part, stderr)
				}
			}
			if after := takeSnapshot(t, filepath.Join(home, ".dsh")); !reflect.DeepEqual(before, after) {
				t.Fatal("DSH candidate group changed after unified validation refusal")
			}
		})
	}
}

func duplicateMCPProfile() string {
	return `# duplicate managed MCP item
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
- insert:
    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
`
}

func TestDSHMCPFlowItemInternalCommentRefusedBeforeConflict(t *testing.T) {
	home := setupTest(t)
	t.Setenv("MAGPIE_API_KEY", "")
	profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	profileText := `# top comment
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: ` + testServer.URL + `
        api: openai-completions
        models:
          - id: user/keep
          - id: ` + testDefault + `
- id: agent-default-model
  config:
    provider: magpie
    model: ` + testDefault + `
- insert:
    - {id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: magpie-web-search, # keep inline comment
        transport: streamable-http, url: https://old.example/mcp/magpie/web-search, headers: {X-Api-Key: dsh-old-key}}}
`
	if err := os.WriteFile(profilePath, []byte(profileText), 0o644); err != nil {
		t.Fatal(err)
	}
	before := takeSnapshot(t, filepath.Join(home, ".dsh"))
	stderr, code := renderConfigStderr(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	line, ok := warningLineContaining(stderr, "refusing")
	if !ok {
		t.Fatalf("expected structured refusal warning, got %q", stderr)
	}
	expectedLine := lineOfText(t, profileText, "    - {id: mcp-magpie-web-search")
	if locationNeedle := fmt.Sprintf("%s:%d:", profilePath, expectedLine); !strings.Contains(line, locationNeedle) {
		t.Errorf("warning %q missing file/use line %q", line, locationNeedle)
	}
	if !strings.Contains(line, "key insert[id=mcp-magpie-web-search].config:") {
		t.Errorf("warning %q missing indexed key path", line)
	}
	for _, part := range []string{"mcp-magpie-web-search", "config", "comment", "block style", "rerun"} {
		if !strings.Contains(strings.ToLower(line), strings.ToLower(part)) {
			t.Errorf("warning %q missing %q", line, part)
		}
	}
	if strings.Contains(stderr, "DSH MCP item") {
		t.Errorf("MCP credential conflict warning ran before flow boundary validation: %s", stderr)
	}
	if after := takeSnapshot(t, filepath.Join(home, ".dsh")); !reflect.DeepEqual(before, after) {
		t.Fatal("DSH candidate group changed after flow MCP item refusal")
	}
}
