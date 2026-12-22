package render

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func dshBaseProfileWith(insert string) string {
	return `# profile comment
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
` + insert
}

func dshBaseProviderFlow(modelsField string) string {
	return `# profile comment
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, ` + modelsField + `}
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
`
}

func dshBaseProviderBlock(modelsValue string) string {
	return `# profile comment
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models: ` + modelsValue + `
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
`
}

func lineOfText(t *testing.T, text, needle string) int {
	t.Helper()
	index := strings.Index(text, needle)
	if index < 0 {
		t.Fatalf("fixture does not contain %q:\n%s", needle, text)
	}
	return strings.Count(text[:index], "\n") + 1
}

func setupDSHRefusalFixture(t *testing.T, profileText string) (string, string, map[string]snapshotEntry) {
	t.Helper()
	home := setupTest(t)
	profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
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
	if err := os.WriteFile(filepath.Join(otherDir, "cordis.patch.yml"), []byte(`# other profile comment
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
	return home, profilePath, takeSnapshot(t, filepath.Join(home, ".dsh"))
}

func assertDSHRefusalUnchanged(t *testing.T, home, stderr, profilePath string, line int, parts []string) {
	t.Helper()
	lineWarning, ok := warningLineContaining(stderr, "refusing")
	if !ok {
		t.Fatalf("expected refusal warning, got %q", stderr)
	}
	needle := fmt.Sprintf("%s:%d:", profilePath, line)
	if !strings.Contains(lineWarning, needle) {
		t.Errorf("warning %q missing file/use line %q", lineWarning, needle)
	}
	if !strings.Contains(lineWarning, "leaving DSH profile unchanged") {
		t.Errorf("warning %q missing final refusal statement", lineWarning)
	}
	lower := strings.ToLower(lineWarning)
	for _, part := range parts {
		if !strings.Contains(lower, strings.ToLower(part)) {
			t.Errorf("warning %q missing %q", lineWarning, part)
		}
	}
	_ = home
}

func assertOtherToolsRendered(t *testing.T, home string) {
	t.Helper()
	cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
	requireString(t, cfg, "model_providers.magpie.base_url", testServer.URL+"/v1", "Codex rendered after DSH refusal")
	settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
	requireString(t, settings, "env.ANTHROPIC_BASE_URL", testServer.URL, "Claude rendered after DSH refusal")
}

func assertDSHSnapshotUnchanged(t *testing.T, home string, before map[string]snapshotEntry) {
	t.Helper()
	after := takeSnapshot(t, filepath.Join(home, ".dsh"))
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("DSH candidate group changed after refusal:\nbefore=%#v\nafter=%#v", before, after)
	}
}

func TestDSHMCPItemAliasRefusedBlockAndFlow(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		t.Run(style, func(t *testing.T) {
			var profileText string
			if style == "block" {
				profileText = dshBaseProfileWith(`- id: holder
  payload: &managed-mcp
    id: mcp-magpie-web-search
    name: '@deepseek-ai/dsh-mcp-client'
    config:
      serverName: magpie-web-search
      transport: streamable-http
      url: https://old.example/mcp/magpie/web-search
- insert:
    - *managed-mcp
`)
			} else {
				profileText = dshBaseProfileWith(`- id: holder
  payload: &managed-mcp {id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: magpie-web-search, transport: streamable-http, url: https://old.example/mcp/magpie/web-search}}
- insert:
    - *managed-mcp
`)
			}
			home, profilePath, before := setupDSHRefusalFixture(t, profileText)
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			aliasLine := lineOfText(t, profileText, "- *managed-mcp")
			assertDSHRefusalUnchanged(t, home, stderr, profilePath, aliasLine, []string{
				"alias", "insert[id=mcp-magpie-web-search]", "cross-boundary", "remove", "direct",
			})
			assertDSHSnapshotUnchanged(t, home, before)
			assertOtherToolsRendered(t, home)
		})
	}
}

func TestDSHProviderModelsTypeRefusedBlockAndFlow(t *testing.T) {
	values := []struct {
		name string
		flow string
		body string
	}{
		{name: "mapping", flow: "models: {local: {label: keep}}", body: "\n          local:\n            label: keep"},
		{name: "empty-mapping", flow: "models: {}", body: "{}"},
		{name: "null", flow: "models: null", body: "null"},
		{name: "scalar", flow: "models: local-model", body: "local-model"},
	}
	for _, style := range []string{"flow", "block"} {
		for _, value := range values {
			t.Run(style+"/"+value.name, func(t *testing.T) {
				var profileText string
				if style == "flow" {
					profileText = dshBaseProviderFlow(value.flow)
				} else if value.name == "mapping" {
					profileText = `# profile comment
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          local:
            label: keep
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
`
				} else {
					profileText = dshBaseProviderBlock(value.body)
				}
				home, profilePath, before := setupDSHRefusalFixture(t, profileText)
				stderr, code := renderConfigStderr(t, testServer.URL)
				if code != 0 {
					t.Fatalf("exit code %d: %s", code, stderr)
				}
				modelsLine := lineOfText(t, profileText, "models:")
				assertDSHRefusalUnchanged(t, home, stderr, profilePath, modelsLine, []string{
					"config.providers.magpie.models", "list", "rerun",
				})
				assertDSHSnapshotUnchanged(t, home, before)
				assertOtherToolsRendered(t, home)
			})
		}
	}
}

func TestDSHMCPConflictingIdentifiersRefusedBlockAndFlow(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		t.Run(style, func(t *testing.T) {
			var insert string
			if style == "block" {
				insert = `- insert:
    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-vision
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
`
			} else {
				insert = `- insert:
    - {id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: magpie-vision, transport: streamable-http, url: https://old.example/mcp/magpie/web-search}}
`
			}
			profileText := dshBaseProfileWith(insert)
			home, profilePath, before := setupDSHRefusalFixture(t, profileText)
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			serverNameLine := lineOfText(t, profileText, "serverName: magpie-vision")
			assertDSHRefusalUnchanged(t, home, stderr, profilePath, serverNameLine, []string{
				"insert[id=mcp-magpie-web-search].config.serverName",
				"conflict",
				"magpie-web-search",
				"magpie-vision",
				"same",
				"rerun",
			})
			assertDSHSnapshotUnchanged(t, home, before)
			assertOtherToolsRendered(t, home)
		})
	}
}
