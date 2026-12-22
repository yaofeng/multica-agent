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
	message := strings.ReplaceAll(lineWarning, profilePath, "<profile>")
	lower := strings.ToLower(message)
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
	if _, existed := before["cordis.patch.yml"]; !existed {
		if _, err := os.Lstat(filepath.Join(home, ".dsh", "cordis.patch.yml")); !os.IsNotExist(err) {
			t.Fatalf("missing global DSH patch was created after refusal (lstat err=%v)", err)
		}
	}
}

func countYAMLInsertMCPItems(t *testing.T, path, server string) int {
	t.Helper()
	value := loadYAMLFile(t, path)
	list, _ := value.([]any)
	count := 0
	for _, rawEntry := range list {
		entry, ok := rawEntry.(*Map)
		if !ok {
			continue
		}
		insertValue, ok := entry.Get("insert")
		if !ok {
			continue
		}
		items, ok := insertValue.([]any)
		if !ok {
			continue
		}
		for _, rawItem := range items {
			item, ok := rawItem.(*Map)
			if !ok {
				continue
			}
			configValue, _ := item.Get("config")
			configMap, _ := configValue.(*Map)
			if configMap == nil {
				continue
			}
			if name, ok := configMap.GetString("serverName"); ok && name == server {
				count++
			}
		}
	}
	return count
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

func TestDSHLayoutRefusalDoesNotCreateMissingGlobalPatch(t *testing.T) {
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
			home, profilePath, _ := setupDSHRefusalFixture(t, profileText)
			removeDSHGlobalFixture(t, home)
			globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
			if _, err := os.Lstat(globalPath); !os.IsNotExist(err) {
				t.Fatalf("global DSH patch exists before baseline: %v", err)
			}
			before := takeSnapshot(t, filepath.Join(home, ".dsh"))
			if _, exists := before["cordis.patch.yml"]; exists {
				t.Fatal("baseline snapshot unexpectedly contains the global DSH patch")
			}
			serverNameLine := lineOfText(t, profileText, "serverName: magpie-vision")
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			assertDSHRefusalUnchanged(t, home, stderr, profilePath, serverNameLine, []string{
				"insert[id=mcp-magpie-web-search].config.serverName", "conflict", "rerun",
			})
			assertDSHSnapshotUnchanged(t, home, before)
			if _, err := os.Lstat(globalPath); !os.IsNotExist(err) {
				t.Fatalf("missing global DSH patch was created after layout refusal: %v", err)
			}
			assertOtherToolsRendered(t, home)
		})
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

func runDSHRefusalCase(t *testing.T, profileText, lineNeedle string, parts []string) {
	t.Helper()
	home, profilePath, before := setupDSHRefusalFixture(t, profileText)
	stderr, code := renderConfigStderr(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	line := lineOfText(t, profileText, lineNeedle)
	assertDSHRefusalUnchanged(t, home, stderr, profilePath, line, parts)
	assertDSHSnapshotUnchanged(t, home, before)
	assertOtherToolsRendered(t, home)
}

func runDSHRefusalCaseAtLine(t *testing.T, profileText string, line int, parts []string) {
	t.Helper()
	home, profilePath, before := setupDSHRefusalFixture(t, profileText)
	stderr, code := renderConfigStderr(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	assertDSHRefusalUnchanged(t, home, stderr, profilePath, line, parts)
	assertDSHSnapshotUnchanged(t, home, before)
	assertOtherToolsRendered(t, home)
}

func TestDSHTopLevelOwnershipConstructsRefusedBlockAndFlow(t *testing.T) {
	providerFlow := "{id: llm-pi-ai, name: '@deepseek-ai/dsh-llm-pi-ai', config: {providers: {magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}}}}"
	cases := []struct {
		name       string
		block      string
		flow       string
		lineNeedle string
		parts      []string
	}{
		{
			name: "top-level entry alias",
			block: `- id: holder
  payload: &managed-provider
    id: llm-pi-ai
    name: "@deepseek-ai/dsh-llm-pi-ai"
    config:
      providers:
        magpie:
          apiKeyEnv: OLD_MAGPIE_KEY
          baseURL: https://old.example
          api: openai-completions
          models:
            - id: user/keep
- *managed-provider
`,
			flow: `- id: holder
  payload: &managed-provider ` + providerFlow + `
- *managed-provider
`,
			lineNeedle: "- *managed-provider",
			parts:      []string{"alias", "[1]", "llm-pi-ai", "remove", "direct"},
		},
		{
			name: "top-level managed entry anchor",
			block: `- &managed-provider
  id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
`,
			flow: `- &managed-provider ` + providerFlow + `
`,
			lineNeedle: "- &managed-provider",
			parts:      []string{"anchor", "llm-pi-ai", "remove", "rerun"},
		},
		{
			name: "top-level managed entry merge key",
			block: `- id: holder
  payload: &provider-base
    name: "@deepseek-ai/dsh-llm-pi-ai"
    config:
      providers:
        magpie:
          apiKeyEnv: OLD_MAGPIE_KEY
          baseURL: https://old.example
          api: openai-completions
          models:
            - id: user/keep
- id: llm-pi-ai
  <<: *provider-base
`,
			flow: `- id: holder
  payload: &provider-base {name: '@deepseek-ai/dsh-llm-pi-ai', config: {providers: {magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}}}}
- {id: llm-pi-ai, <<: *provider-base}
`,
			lineNeedle: "<<: *provider-base",
			parts:      []string{"merge", "llm-pi-ai", "remove", "rerun"},
		},
		{
			name: "top-level merge supplies managed id",
			block: `- id: holder
  payload: &provider-base
    id: llm-pi-ai
    name: "@deepseek-ai/dsh-llm-pi-ai"
    config:
      providers:
        magpie:
          apiKeyEnv: OLD_MAGPIE_KEY
          baseURL: https://old.example
          api: openai-completions
          models:
            - id: user/keep
- <<: *provider-base
`,
			flow: `- id: holder
  payload: &provider-base ` + providerFlow + `
- {<<: *provider-base}
`,
			lineNeedle: "<<: *provider-base",
			parts:      []string{"merge", "llm-pi-ai", "remove", "rerun"},
		},
		{
			name: "top-level id alias value",
			block: `- id: holder
  payload:
    id: &managed-id llm-pi-ai
- id: *managed-id
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
`,
			flow: `- id: holder
  payload: {id: &managed-id llm-pi-ai}
- {id: *managed-id, name: '@deepseek-ai/dsh-llm-pi-ai', config: {providers: {magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}}}}
`,
			lineNeedle: "id: *managed-id",
			parts:      []string{"alias", ".id", "remove", "direct"},
		},
		{
			name: "top-level id anchor value",
			block: `- id: &managed-id llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
`,
			flow: `- {id: &managed-id llm-pi-ai, name: '@deepseek-ai/dsh-llm-pi-ai', config: {providers: {magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}}}}
`,
			lineNeedle: "id: &managed-id llm-pi-ai",
			parts:      []string{"anchor", ".id", "remove", "rerun"},
		},
		{
			name: "insert list alias",
			block: `- id: holder
  payload: &insert-list
    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
- insert: *insert-list
`,
			flow: `- id: holder
  payload: &insert-list [{id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: magpie-web-search, transport: streamable-http, url: https://old.example/mcp/magpie/web-search}}]
- {insert: *insert-list}
`,
			lineNeedle: "insert: *insert-list",
			parts:      []string{"alias", "insert", "remove", "direct"},
		},
		{
			name: "insert list anchor",
			block: `- insert: &insert-list
    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
`,
			flow: `- {insert: &insert-list [{id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: magpie-web-search, transport: streamable-http, url: https://old.example/mcp/magpie/web-search}}]}
`,
			lineNeedle: "insert: &insert-list",
			parts:      []string{"anchor", "insert", "remove", "rerun"},
		},
	}
	for _, tc := range cases {
		for _, style := range []string{"block", "flow"} {
			t.Run(tc.name+"/"+style, func(t *testing.T) {
				profileText := dshBaseProfileWith("")
				if style == "block" {
					profileText = tc.block
				} else {
					profileText = tc.flow
				}
				runDSHRefusalCase(t, profileText, tc.lineNeedle, tc.parts)
			})
		}
	}
}

func TestDSHMCPOwnershipConstructsRefusedBlockAndFlow(t *testing.T) {
	cases := []struct {
		name       string
		block      string
		flow       string
		lineNeedle string
		parts      []string
	}{
		{
			name: "managed item anchor",
			block: `- insert:
    - &managed-item
      id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
`,
			flow: `- insert:
    - &managed-item {id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: magpie-web-search, transport: streamable-http, url: https://old.example/mcp/magpie/web-search}}
`,
			lineNeedle: "&managed-item",
			parts:      []string{"anchor", "insert[id=mcp-magpie-web-search]", "remove", "rerun"},
		},
		{
			name: "managed item merge key",
			block: `- id: holder
  payload: &mcp-base
    name: '@deepseek-ai/dsh-mcp-client'
    config:
      serverName: magpie-web-search
      transport: streamable-http
      url: https://old.example/mcp/magpie/web-search
- insert:
    - id: mcp-magpie-web-search
      <<: *mcp-base
`,
			flow: `- id: holder
  payload: &mcp-base {name: '@deepseek-ai/dsh-mcp-client', config: {serverName: magpie-web-search, transport: streamable-http, url: https://old.example/mcp/magpie/web-search}}
- insert:
    - {id: mcp-magpie-web-search, <<: *mcp-base}
`,
			lineNeedle: "<<: *mcp-base",
			parts:      []string{"merge", "insert[id=mcp-magpie-web-search]", "remove", "rerun"},
		},
		{
			name: "item merge key carries managed ownership",
			block: `- id: holder
  payload: &mcp-base
    id: mcp-magpie-web-search
    name: '@deepseek-ai/dsh-mcp-client'
    config:
      serverName: magpie-web-search
      transport: streamable-http
      url: https://old.example/mcp/magpie/web-search
- insert:
    - <<: *mcp-base
`,
			flow: `- id: holder
  payload: &mcp-base {id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: magpie-web-search, transport: streamable-http, url: https://old.example/mcp/magpie/web-search}}
- insert:
    - {<<: *mcp-base}
`,
			lineNeedle: "<<: *mcp-base",
			parts:      []string{"merge", "insert[id=mcp-magpie-web-search]", "remove", "direct"},
		},
		{
			name: "config value alias",
			block: `- id: holder
  payload: &mcp-config
    serverName: magpie-web-search
    transport: streamable-http
    url: https://old.example/mcp/magpie/web-search
- insert:
    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      config: *mcp-config
`,
			flow: `- id: holder
  payload: &mcp-config {serverName: magpie-web-search, transport: streamable-http, url: https://old.example/mcp/magpie/web-search}
- insert:
    - {id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', config: *mcp-config}
`,
			lineNeedle: "config: *mcp-config",
			parts:      []string{"alias", "insert[id=mcp-magpie-web-search].config", "remove", "direct"},
		},
		{
			name: "config alias without direct id",
			block: `- id: holder
  payload: &mcp-config
    serverName: magpie-vision
    transport: streamable-http
    url: https://old.example/mcp/magpie/vision
- insert:
    - name: '@deepseek-ai/dsh-mcp-client'
      config: *mcp-config
`,
			flow: `- id: holder
  payload: &mcp-config {serverName: magpie-vision, transport: streamable-http, url: https://old.example/mcp/magpie/vision}
- insert:
    - {name: '@deepseek-ai/dsh-mcp-client', config: *mcp-config}
`,
			lineNeedle: "config: *mcp-config",
			parts:      []string{"alias", "insert[id=mcp-magpie-vision].config", "remove", "direct"},
		},
		{
			name: "id value alias",
			block: `- id: holder
  payload:
    id: &managed-id mcp-magpie-image-gen
- insert:
    - id: *managed-id
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-image-gen
        transport: streamable-http
        url: https://old.example/mcp/magpie/image-gen
`,
			flow: `- id: holder
  payload: {id: &managed-id mcp-magpie-image-gen}
- insert:
    - {id: *managed-id, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: magpie-image-gen, transport: streamable-http, url: https://old.example/mcp/magpie/image-gen}}
`,
			lineNeedle: "id: *managed-id",
			parts:      []string{"alias", "insert[id=mcp-magpie-image-gen].id", "remove", "direct"},
		},
		{
			name: "serverName value alias",
			block: `- id: holder
  payload:
    name: &managed-name magpie-hub
- insert:
    - id: mcp-magpie-hub
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: *managed-name
        transport: streamable-http
        url: https://old.example/mcp/magpie/hub
`,
			flow: `- id: holder
  payload: {name: &managed-name magpie-hub}
- insert:
    - {id: mcp-magpie-hub, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: *managed-name, transport: streamable-http, url: https://old.example/mcp/magpie/hub}}
`,
			lineNeedle: "serverName: *managed-name",
			parts:      []string{"alias", "insert[id=mcp-magpie-hub].config.serverName", "remove", "direct"},
		},
	}
	for _, tc := range cases {
		for _, style := range []string{"block", "flow"} {
			t.Run(tc.name+"/"+style, func(t *testing.T) {
				profileText := dshBaseProfileWith("")
				if style == "block" {
					profileText = tc.block
				} else {
					profileText = tc.flow
				}
				runDSHRefusalCase(t, profileText, tc.lineNeedle, tc.parts)
			})
		}
	}
}

func TestDSHUnrelatedInsertItemOwnershipConstructsRefusedBlockAndFlow(t *testing.T) {
	cases := []struct {
		name       string
		block      string
		flow       string
		lineNeedle string
		pathNeedle string
		parts      []string
	}{
		{
			name: "whole item alias",
			block: `- id: holder
  payload: &user-tool
    id: user-tool
    name: '@deepseek-ai/dsh-mcp-client'
    config:
      serverName: user-tool
      transport: streamable-http
      url: https://user.example/mcp
- insert:
    - *user-tool
`,
			flow: `- id: holder
  payload: &user-tool {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: user-tool, transport: streamable-http, url: https://user.example/mcp}}
- insert:
    - *user-tool
`,
			lineNeedle: "- *user-tool",
			pathNeedle: "[3].insert[0]",
			parts:      []string{"alias", "[3].insert[0]", "remove", "direct"},
		},
		{
			name: "whole item anchor",
			block: `- insert:
    - &user-item
      id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: user-tool
        transport: streamable-http
        url: https://user.example/mcp
`,
			flow: `- insert:
    - &user-item {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: user-tool, transport: streamable-http, url: https://user.example/mcp}}
`,
			lineNeedle: "&user-item",
			pathNeedle: "[2].insert[0]",
			parts:      []string{"anchor", "[2].insert[0]", "remove", "rerun"},
		},
		{
			name: "id value alias",
			block: `- id: holder
  payload:
    value: &user-id user-tool
- insert:
    - id: *user-id
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: user-tool
        transport: streamable-http
        url: https://user.example/mcp
`,
			flow: `- id: holder
  payload: {value: &user-id user-tool}
- insert:
    - {id: *user-id, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: user-tool, transport: streamable-http, url: https://user.example/mcp}}
`,
			lineNeedle: "id: *user-id",
			pathNeedle: "[3].insert[0].id",
			parts:      []string{"alias", "[3].insert[0].id", "remove", "direct"},
		},
		{
			name: "id anchor value",
			block: `- insert:
    - id: &user-id user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: user-tool
        transport: streamable-http
        url: https://user.example/mcp
`,
			flow: `- insert:
    - {id: &user-id user-tool, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: user-tool, transport: streamable-http, url: https://user.example/mcp}}
`,
			lineNeedle: "&user-id",
			pathNeedle: "[2].insert[0].id",
			parts:      []string{"anchor", "[2].insert[0].id", "remove", "rerun"},
		},
		{
			name: "id merge key",
			block: `- id: holder
  payload: &user-base
    id: user-tool
- insert:
    - <<: *user-base
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: user-tool
        transport: streamable-http
        url: https://user.example/mcp
`,
			flow: `- id: holder
  payload: &user-base {id: user-tool}
- insert:
    - {<<: *user-base, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: user-tool, transport: streamable-http, url: https://user.example/mcp}}
`,
			lineNeedle: "<<: *user-base",
			pathNeedle: "[3].insert[0].id",
			parts:      []string{"merge", "[3].insert[0].id", "remove", "direct"},
		},
		{
			name: "id key alias",
			block: `- id: holder
  payload: &id-key id
- insert:
    - *id-key: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: user-tool
        transport: streamable-http
        url: https://user.example/mcp
`,
			flow: `- id: holder
  payload: &id-key id
- insert:
    - {*id-key: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: user-tool, transport: streamable-http, url: https://user.example/mcp}}
`,
			lineNeedle: "*id-key:",
			pathNeedle: "[3].insert[0].id",
			parts:      []string{"alias", "[3].insert[0].id", "remove", "direct"},
		},
		{
			name: "item merge key without ownership fields",
			block: `- id: holder
  payload: &user-base
    custom:
      note: keep
- insert:
    - <<: *user-base
      id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: user-tool
        transport: streamable-http
        url: https://user.example/mcp
`,
			flow: `- id: holder
  payload: &user-base {custom: {note: keep}}
- insert:
    - {<<: *user-base, id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: user-tool, transport: streamable-http, url: https://user.example/mcp}}
`,
			lineNeedle: "<<: *user-base",
			pathNeedle: "[3].insert[0]",
			parts:      []string{"merge", "[3].insert[0]", "remove", "direct"},
		},
		{
			name: "config merge key without serverName",
			block: `- id: holder
  payload: &user-config-extra
    timeoutMs: 1500
- insert:
    - id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        <<: *user-config-extra
        serverName: user-tool
        transport: streamable-http
        url: https://user.example/mcp
`,
			flow: `- id: holder
  payload: &user-config-extra {timeoutMs: 1500}
- insert:
    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: {<<: *user-config-extra, serverName: user-tool, transport: streamable-http, url: https://user.example/mcp}}
`,
			lineNeedle: "<<: *user-config-extra",
			pathNeedle: "[3].insert[0].config",
			parts:      []string{"merge", "[3].insert[0].config", "remove", "direct"},
		},
		{
			name: "config value alias",
			block: `- id: holder
  payload: &user-config
    serverName: user-tool
    transport: streamable-http
    url: https://user.example/mcp
- insert:
    - id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config: *user-config
`,
			flow: `- id: holder
  payload: &user-config {serverName: user-tool, transport: streamable-http, url: https://user.example/mcp}
- insert:
    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: *user-config}
`,
			lineNeedle: "config: *user-config",
			pathNeedle: "[3].insert[0].config",
			parts:      []string{"alias", "[3].insert[0].config", "remove", "direct"},
		},
		{
			name: "config anchor value",
			block: `- insert:
    - id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config: &user-config
        serverName: user-tool
        transport: streamable-http
        url: https://user.example/mcp
`,
			flow: `- insert:
    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: &user-config {serverName: user-tool, transport: streamable-http, url: https://user.example/mcp}}
`,
			lineNeedle: "config: &user-config",
			pathNeedle: "[2].insert[0].config",
			parts:      []string{"anchor", "[2].insert[0].config", "remove", "rerun"},
		},
		{
			name: "config merge key",
			block: `- id: holder
  payload: &user-config
    serverName: user-tool
    transport: streamable-http
    url: https://user.example/mcp
- insert:
    - id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        <<: *user-config
`,
			flow: `- id: holder
  payload: &user-config {serverName: user-tool, transport: streamable-http, url: https://user.example/mcp}
- insert:
    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: {<<: *user-config}}
`,
			lineNeedle: "<<: *user-config",
			pathNeedle: "[3].insert[0].config",
			parts:      []string{"merge", "[3].insert[0].config", "remove", "direct"},
		},
		{
			name: "serverName value alias",
			block: `- id: holder
  payload:
    value: &user-name user-tool
- insert:
    - id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: *user-name
        transport: streamable-http
        url: https://user.example/mcp
`,
			flow: `- id: holder
  payload: {value: &user-name user-tool}
- insert:
    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: *user-name, transport: streamable-http, url: https://user.example/mcp}}
`,
			lineNeedle: "serverName: *user-name",
			pathNeedle: "[3].insert[0].config.serverName",
			parts:      []string{"alias", "[3].insert[0].config.serverName", "remove", "direct"},
		},
		{
			name: "serverName anchor value",
			block: `- insert:
    - id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: &user-name user-tool
        transport: streamable-http
        url: https://user.example/mcp
`,
			flow: `- insert:
    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: &user-name user-tool, transport: streamable-http, url: https://user.example/mcp}}
`,
			lineNeedle: "serverName: &user-name",
			pathNeedle: "[2].insert[0].config.serverName",
			parts:      []string{"anchor", "[2].insert[0].config.serverName", "remove", "rerun"},
		},
		{
			name: "serverName merge key",
			block: `- id: holder
  payload: &user-name-config
    serverName: user-tool
- insert:
    - id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        <<: *user-name-config
        transport: streamable-http
        url: https://user.example/mcp
`,
			flow: `- id: holder
  payload: &user-name-config {serverName: user-tool}
- insert:
    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: {<<: *user-name-config, transport: streamable-http, url: https://user.example/mcp}}
`,
			lineNeedle: "<<: *user-name-config",
			pathNeedle: "[3].insert[0].config.serverName",
			parts:      []string{"merge", "[3].insert[0].config.serverName", "remove", "direct"},
		},
		{
			name: "serverName key alias",
			block: `- id: holder
  payload: &server-name-key serverName
- insert:
    - id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        *server-name-key: user-tool
        transport: streamable-http
        url: https://user.example/mcp
`,
			flow: `- id: holder
  payload: &server-name-key serverName
- insert:
    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: {*server-name-key: user-tool, transport: streamable-http, url: https://user.example/mcp}}
`,
			lineNeedle: "*server-name-key:",
			pathNeedle: "[3].insert[0].config.serverName",
			parts:      []string{"alias", "[3].insert[0].config.serverName", "remove", "direct"},
		},
		{
			name: "config alias to ordinary scalar",
			block: `- id: holder
  payload:
    value: &user-config user-config
- insert:
    - id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config: *user-config
`,
			flow: `- id: holder
  payload: {value: &user-config user-config}
- insert:
    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: *user-config}
`,
			lineNeedle: "config: *user-config",
			pathNeedle: "[3].insert[0].config",
			parts:      []string{"alias", "[3].insert[0].config", "remove", "direct"},
		},
		{
			name: "id key anchor",
			block: `- insert:
    - &id-key id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: user-tool
        transport: streamable-http
        url: https://user.example/mcp
`,
			flow: `- insert:
    - {&id-key id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: user-tool, transport: streamable-http, url: https://user.example/mcp}}
`,
			lineNeedle: "&id-key",
			pathNeedle: "[2].insert[0].id",
			parts:      []string{"anchor", "[2].insert[0].id", "remove", "rerun"},
		},
		{
			name: "config key alias",
			block: `- id: holder
  payload: &cfg-key config
- insert:
    - id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      *cfg-key:
        serverName: user-tool
        transport: streamable-http
        url: https://user.example/mcp
`,
			flow: `- id: holder
  payload: &cfg-key config
- insert:
    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', *cfg-key: {serverName: user-tool, transport: streamable-http, url: https://user.example/mcp}}
`,
			lineNeedle: "*cfg-key:",
			pathNeedle: "[3].insert[0].config",
			parts:      []string{"alias", "[3].insert[0].config", "remove", "direct"},
		},
		{
			name: "config key anchor",
			block: `- insert:
    - id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      &cfg-key config:
        serverName: user-tool
        transport: streamable-http
        url: https://user.example/mcp
`,
			flow: `- insert:
    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', &cfg-key config: {serverName: user-tool, transport: streamable-http, url: https://user.example/mcp}}
`,
			lineNeedle: "&cfg-key",
			pathNeedle: "[2].insert[0].config",
			parts:      []string{"anchor", "[2].insert[0].config", "remove", "rerun"},
		},
		{
			name: "serverName key anchor",
			block: `- insert:
    - id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        &server-name-key serverName: user-tool
        transport: streamable-http
        url: https://user.example/mcp
`,
			flow: `- insert:
    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: {&server-name-key serverName: user-tool, transport: streamable-http, url: https://user.example/mcp}}
`,
			lineNeedle: "&server-name-key",
			pathNeedle: "[2].insert[0].config.serverName",
			parts:      []string{"anchor", "[2].insert[0].config.serverName", "remove", "rerun"},
		},
	}
	for _, testCase := range cases {
		for _, style := range []string{"block", "flow"} {
			t.Run(testCase.name+"/"+style, func(t *testing.T) {
				profileText := dshBaseProfileWith("")
				if style == "block" {
					profileText = dshBaseProfileWith(testCase.block)
				} else {
					profileText = dshBaseProfileWith(testCase.flow)
				}
				line := lineOfText(t, profileText, testCase.lineNeedle)
				home, profilePath, before := setupDSHRefusalFixture(t, profileText)
				stderr, code := renderConfigStderr(t, testServer.URL)
				if code != 0 {
					t.Fatalf("exit code %d: %s", code, stderr)
				}
				assertDSHRefusalUnchanged(t, home, stderr, profilePath, line, append([]string{testCase.pathNeedle}, testCase.parts...))
				assertDSHSnapshotUnchanged(t, home, before)
				assertOtherToolsRendered(t, home)
			})
		}
	}
}

func TestDSHUnrelatedInsertItemNonMappingConfigRefusedBlockAndFlow(t *testing.T) {
	cases := []struct {
		name            string
		value           string
		kindDescription string
	}{
		{name: "null", value: "null", kindDescription: "null"},
		{name: "scalar", value: "user-config", kindDescription: "scalar"},
		{name: "list", value: "[user-tool]", kindDescription: "sequence"},
	}
	for _, testCase := range cases {
		for _, style := range []string{"block", "flow"} {
			t.Run(testCase.name+"/"+style, func(t *testing.T) {
				var profileText string
				if style == "block" {
					profileText = dshBaseProfileWith(`- insert:
    - id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config: ` + testCase.value + `
`)
				} else {
					profileText = dshBaseProfileWith(`- insert:
    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: ` + testCase.value + `}
`)
				}
				line := lineOfText(t, profileText, "config: "+testCase.value)
				home, profilePath, before := setupDSHRefusalFixture(t, profileText)
				stderr, code := renderConfigStderr(t, testServer.URL)
				if code != 0 {
					t.Fatalf("exit code %d: %s", code, stderr)
				}
				assertDSHRefusalUnchanged(t, home, stderr, profilePath, line, []string{
					"[2].insert[0].config", testCase.kindDescription, "mapping", "rerun",
				})
				assertDSHSnapshotUnchanged(t, home, before)
				assertOtherToolsRendered(t, home)
			})
		}
	}
}

func TestDSHMCPInvalidOwnershipIdentifiersRefusedBlockAndFlow(t *testing.T) {
	cases := []struct {
		name       string
		block      string
		flow       string
		lineNeedle string
		parts      []string
	}{
		{
			name: "blank id with managed serverName",
			block: `- insert:
    - id: ""
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
`,
			flow: `- insert:
    - {id: "", name: '@deepseek-ai/dsh-mcp-client', config: {serverName: magpie-web-search, transport: streamable-http, url: https://old.example/mcp/magpie/web-search}}
`,
			lineNeedle: `id: ""`,
			parts:      []string{"insert[id=mcp-magpie-web-search].id", "expected", "string", "rerun"},
		},
		{
			name: "dynamic expression id with managed serverName",
			block: `- insert:
    - id: !!js 'mcp-magpie-web-search'
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
`,
			flow: `- insert:
    - {id: !!js 'mcp-magpie-web-search', name: '@deepseek-ai/dsh-mcp-client', config: {serverName: magpie-web-search, transport: streamable-http, url: https://old.example/mcp/magpie/web-search}}
`,
			lineNeedle: "id: !!js",
			parts:      []string{"insert[id=mcp-magpie-web-search].id", "dynamic", "string", "rerun"},
		},
		{
			name: "non-string id with managed serverName",
			block: `- insert:
    - id: 123
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
`,
			flow: `- insert:
    - {id: 123, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: magpie-web-search, transport: streamable-http, url: https://old.example/mcp/magpie/web-search}}
`,
			lineNeedle: "id: 123",
			parts:      []string{"insert[id=mcp-magpie-web-search].id", "expected", "string", "rerun"},
		},
		{
			name: "blank serverName with managed id",
			block: `- insert:
    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: ""
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
`,
			flow: `- insert:
    - {id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: "", transport: streamable-http, url: https://old.example/mcp/magpie/web-search}}
`,
			lineNeedle: `serverName: ""`,
			parts:      []string{"insert[id=mcp-magpie-web-search].config.serverName", "expected", "string", "rerun"},
		},
		{
			name: "container serverName with managed id",
			block: `- insert:
    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName:
          - magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
`,
			flow: `- insert:
    - {id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: [magpie-web-search], transport: streamable-http, url: https://old.example/mcp/magpie/web-search}}
`,
			lineNeedle: "serverName:",
			parts:      []string{"insert[id=mcp-magpie-web-search].config.serverName", "expected", "string", "rerun"},
		},
	}
	for _, tc := range cases {
		for _, style := range []string{"block", "flow"} {
			t.Run(tc.name+"/"+style, func(t *testing.T) {
				profileText := dshBaseProfileWith("")
				if style == "block" {
					profileText = tc.block
				} else {
					profileText = tc.flow
				}
				runDSHRefusalCase(t, profileText, tc.lineNeedle, tc.parts)
			})
		}
	}
}

func TestDSHMCPDuplicateOwnershipAcrossInsertListsRefusedBlockAndFlow(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		t.Run(style, func(t *testing.T) {
			var profileText string
			if style == "block" {
				profileText = dshBaseProfileWith(`- insert:
    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
- insert:
    - config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
      name: '@deepseek-ai/dsh-mcp-client'
`)
			} else {
				profileText = dshBaseProfileWith(`- insert:
    - {id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: magpie-web-search, transport: streamable-http, url: https://old.example/mcp/magpie/web-search}}
- insert:
    - {config: {serverName: magpie-web-search, transport: streamable-http, url: https://old.example/mcp/magpie/web-search}, name: '@deepseek-ai/dsh-mcp-client'}
`)
			}
			lineNeedle := "    - config:"
			if style == "flow" {
				lineNeedle = "- insert:\n    - {config:"
			}
			line := lineOfText(t, profileText, lineNeedle)
			if style == "flow" {
				line = line + 1
			}
			home, profilePath, before := setupDSHRefusalFixture(t, profileText)
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			assertDSHRefusalUnchanged(t, home, stderr, profilePath, line, []string{
				"insert[id=mcp-magpie-web-search]", "duplicate", "lines", "single", "rerun",
			})
			assertDSHSnapshotUnchanged(t, home, before)
			assertOtherToolsRendered(t, home)
		})
	}
}

func TestDSHOwnershipSupportedRowsPreserveAndFill(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		t.Run(style, func(t *testing.T) {
			var profileText string
			if style == "block" {
				profileText = `# supported ownership rows
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  description: "ordinary llm-pi-ai magpie-web-search mention"
  config:
    custom:
      model: magpie-web-search
    providers:
      other:
        magpie: keep-other-data
        baseURL: https://other.example
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
- id: agent-default-model
  name: "@deepseek-ai/dsh-agent-default-model"
  config:
    provider: other
    model: keep-other-model
- insert:
    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
    - name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-vision
    - id: mcp-magpie-image-gen
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-image-gen
        transport: streamable-http
        url: https://old.example/mcp/magpie/image-gen
    - id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      description: "ordinary magpie-web-search and mcp-magpie-vision data"
      custom:
        model: magpie-hub
`
			} else {
				profileText = `# supported ownership rows
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  description: "ordinary llm-pi-ai magpie-web-search mention"
  config:
    custom:
      model: magpie-web-search
    providers:
      other: {magpie: keep-other-data, baseURL: https://other.example}
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}
- id: agent-default-model
  name: "@deepseek-ai/dsh-agent-default-model"
  config: {provider: other, model: keep-other-model}
- insert:
    - {id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client'}
    - {name: '@deepseek-ai/dsh-mcp-client', config: {serverName: magpie-vision}}
    - {id: mcp-magpie-image-gen, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: magpie-image-gen, transport: streamable-http, url: https://old.example/mcp/magpie/image-gen}}
    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', description: 'ordinary magpie-web-search and mcp-magpie-vision data', custom: {model: magpie-hub}}
`
			}
			home, profilePath, _ := setupDSHRefusalFixture(t, profileText)
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if strings.Contains(stderr, "refusing") {
				t.Fatalf("supported ownership row was refused: %s", stderr)
			}
			entries := yamlEntries(t, profilePath)
			llm := entries["llm-pi-ai"]
			requireString(t, llm, "config.providers.magpie.baseURL", testServer.URL, "magpie provider updated")
			requireString(t, llm, "config.providers.other.magpie", "keep-other-data", "ordinary same-name data preserved")
			requireString(t, llm, "config.custom.model", "magpie-web-search", "ordinary custom model data preserved")
			requireString(t, llm, "description", "ordinary llm-pi-ai magpie-web-search mention", "description preserved")
			defaultEntry := entries["agent-default-model"]
			requireString(t, defaultEntry, "config.provider", "other", "other default provider preserved")
			requireString(t, defaultEntry, "config.model", "keep-other-model", "other default model preserved")
			items := yamlInsertItems(t, profilePath)
			for server, expectedID := range map[string]string{
				"magpie-web-search": "mcp-magpie-web-search",
				"magpie-vision":     "mcp-magpie-vision",
				"magpie-image-gen":  "mcp-magpie-image-gen",
			} {
				item := items[server]
				if item == nil {
					t.Fatalf("managed MCP item %q missing after render:\n%s", server, readFile(t, profilePath))
				}
				requireString(t, item, "id", expectedID, "managed MCP id for "+server)
				requireString(t, item, "config.serverName", server, "managed MCP serverName for "+server)
				requireString(t, item, "config.transport", "streamable-http", "managed MCP transport for "+server)
			}
			rendered := readFile(t, profilePath)
			for _, preserved := range []string{"user-tool", "ordinary magpie-web-search and mcp-magpie-vision data", "model: magpie-hub"} {
				if !strings.Contains(rendered, preserved) {
					t.Errorf("ordinary unmatched insert data %q lost:\n%s", preserved, rendered)
				}
			}
			afterFirst := takeSnapshot(t, filepath.Join(home, ".dsh"))
			secondStderr, secondCode := renderConfigStderr(t, testServer.URL)
			if secondCode != 0 {
				t.Fatalf("second exit code %d: %s", secondCode, secondStderr)
			}
			afterSecond := takeSnapshot(t, filepath.Join(home, ".dsh"))
			if !reflect.DeepEqual(afterFirst, afterSecond) {
				t.Fatalf("supported render is not idempotent:\nfirst=%#v\nsecond=%#v", afterFirst, afterSecond)
			}
		})
	}
}

func TestDSHTopLevelInvalidIDRefusedBlockAndFlow(t *testing.T) {
	cases := []struct {
		name       string
		block      string
		flow       string
		lineNeedle string
		parts      []string
	}{
		{
			name: "dynamic expression id",
			block: `- id: !!js 'llm-pi-ai'
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
`,
			flow: `- {id: !!js 'llm-pi-ai', name: '@deepseek-ai/dsh-llm-pi-ai', config: {providers: {magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}}}}
`,
			lineNeedle: "id: !!js",
			parts:      []string{".id", "dynamic", "string", "rerun"},
		},
		{
			name: "blank id",
			block: `- id: "   "
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
`,
			flow: `- {id: "   ", name: '@deepseek-ai/dsh-llm-pi-ai', config: {providers: {magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}}}}
`,
			lineNeedle: "id: \"   \"",
			parts:      []string{".id", "blank", "string", "rerun"},
		},
		{
			name: "non-string id",
			block: `- id: 123
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
`,
			flow: `- {id: 123, name: '@deepseek-ai/dsh-llm-pi-ai', config: {providers: {magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}}}}
`,
			lineNeedle: "id: 123",
			parts:      []string{".id", "string", "rerun"},
		},
		{
			name: "container id",
			block: `- id:
    - llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
`,
			flow: `- {id: [llm-pi-ai], name: '@deepseek-ai/dsh-llm-pi-ai', config: {providers: {magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}}}}
`,
			lineNeedle: "id:",
			parts:      []string{".id", "sequence", "string", "rerun"},
		},
	}
	for _, tc := range cases {
		for _, style := range []string{"block", "flow"} {
			t.Run(tc.name+"/"+style, func(t *testing.T) {
				profileText := tc.flow
				if style == "block" {
					profileText = tc.block
				}
				runDSHRefusalCase(t, profileText, tc.lineNeedle, tc.parts)
			})
		}
	}
}

func TestDSHMCPConflictWithCustomServiceRefusedBlockAndFlow(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		t.Run(style, func(t *testing.T) {
			var profileText string
			if style == "block" {
				profileText = dshBaseProfileWith(`- insert:
    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: user-custom
        transport: streamable-http
        url: https://user.example/mcp
`)
			} else {
				profileText = dshBaseProfileWith(`- insert:
    - {id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: user-custom, transport: streamable-http, url: https://user.example/mcp}}
`)
			}
			runDSHRefusalCase(t, profileText, "serverName: user-custom", []string{
				"insert[id=mcp-magpie-web-search].config.serverName",
				"conflict",
				"magpie-web-search",
				"user-custom",
				"same",
				"rerun",
			})
		})
	}
}

func TestDSHTopLevelDuplicateManagedIDReportsBothPositions(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		t.Run(style, func(t *testing.T) {
			var profileText string
			if style == "block" {
				profileText = `# duplicate llm entry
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
`
			} else {
				profileText = `# duplicate llm entry
- {id: llm-pi-ai, name: '@deepseek-ai/dsh-llm-pi-ai', config: {providers: {magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}}}}
- {id: llm-pi-ai, name: '@deepseek-ai/dsh-llm-pi-ai', config: {providers: {magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}}}}
`
			}
			lineNeedle := "id: llm-pi-ai"
			second := strings.LastIndex(profileText, lineNeedle)
			secondLine := strings.Count(profileText[:second], "\n") + 1
			home, profilePath, before := setupDSHRefusalFixture(t, profileText)
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			assertDSHRefusalUnchanged(t, home, stderr, profilePath, secondLine, []string{
				"duplicate", "llm-pi-ai", fmt.Sprintf("lines %d and %d", 2, secondLine), "single", "rerun",
			})
			assertDSHSnapshotUnchanged(t, home, before)
			assertOtherToolsRendered(t, home)
		})
	}
}

func TestDSHDuplicateMappingKeyReportsBothPositions(t *testing.T) {
	profileText := `# duplicate mapping key
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        baseURL: https://other.example
        api: openai-completions
        models:
          - id: user/keep
`
	first := lineOfNthText(t, profileText, "baseURL:", 1)
	second := lineOfNthText(t, profileText, "baseURL:", 2)
	runDSHRefusalCaseAtLine(t, profileText, second, []string{
		"[0].config.providers.magpie.baseURL", "duplicate", fmt.Sprintf("lines %d and %d", first, second), "remove or rename", "rerun",
	})
}

func TestDSHUnownedTopLevelAnchorRefusedBlockAndFlow(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		t.Run(style, func(t *testing.T) {
			profileText := dshBaseProfileWith("")
			if style == "block" {
				profileText = `- &plain-entry
  id: holder
  payload: keep
` + profileText
			} else {
				profileText = `- &plain-entry {id: holder, payload: keep}
` + profileText
			}
			runDSHRefusalCase(t, profileText, "&plain-entry", []string{"anchor", "[0]", "remove", "rerun"})
		})
	}
}

func TestDSHOwnershipKeyAnchorsRefusedBlockAndFlow(t *testing.T) {
	providerBody := `- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  &cfg config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
`
	providerFlowBody := `- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  &cfg config: {providers: {magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}}}
`
	defaultBody := `- id: agent-default-model
  name: "@deepseek-ai/dsh-agent-default-model"
  &cfg config:
    provider: magpie
    model: old-default
`
	mcpBody := `- insert:
    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      &cfg config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
`
	mcpFlowBody := `- insert:
    - {id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', &cfg config: {serverName: magpie-web-search, transport: streamable-http, url: https://old.example/mcp/magpie/web-search}}
`
	for _, style := range []string{"block", "flow"} {
		t.Run("provider config key/"+style, func(t *testing.T) {
			profileText := providerBody
			if style == "flow" {
				profileText = providerFlowBody
			}
			runDSHRefusalCase(t, profileText, "&cfg config:", []string{"config", "anchor", "remove", "rerun"})
		})
		t.Run("default config key/"+style, func(t *testing.T) {
			runDSHRefusalCase(t, defaultBody, "&cfg config:", []string{"config", "anchor", "remove", "rerun"})
		})
		t.Run("MCP config key/"+style, func(t *testing.T) {
			profileText := dshBaseProfileWith(mcpBody)
			if style == "flow" {
				profileText = dshBaseProfileWith(mcpFlowBody)
			}
			runDSHRefusalCase(t, profileText, "&cfg config:", []string{"config", "anchor", "remove", "rerun"})
		})
	}
}

func TestDSHOwnershipAliasKeysRefusedBlockAndFlow(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		t.Run("provider alias config key/"+style, func(t *testing.T) {
			profileText := `- id: holder
  payload: &cfg-key config
- id: llm-pi-ai
  *cfg-key:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
`
			if style == "flow" {
				profileText = `- {id: holder, payload: &cfg-key config}
- {id: llm-pi-ai, *cfg-key: {providers: {magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}}}}
`
			}
			runDSHRefusalCase(t, profileText, "*cfg-key:", []string{"[1].config", "alias", "remove", "direct"})
		})
		t.Run("MCP alias config key/"+style, func(t *testing.T) {
			profileText := dshBaseProfileWith(`- id: holder
  payload: &cfg-key config
- insert:
    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      *cfg-key:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
`)
			lineNeedle := "*cfg-key:"
			if style == "flow" {
				profileText = dshBaseProfileWith(`- id: holder
  payload: &cfg-key config
- insert:
    - {id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', *cfg-key: {serverName: magpie-web-search, transport: streamable-http, url: https://old.example/mcp/magpie/web-search}}
`)
				lineNeedle = "- {id: holder"
			}
			if style == "flow" {
				// Find the line containing the tagged alias key in the flow item.
				lineNeedle = "mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', *cfg-key:"
			}
			runDSHRefusalCase(t, profileText, lineNeedle, []string{"config", "alias", "remove", "direct"})
		})
	}
}

func TestDSHMCPGlobalDuplicateMappingKeyReportsBothPositionsBlockAndFlow(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		t.Run(style, func(t *testing.T) {
			home, profilePath, _ := setupDSHRefusalFixture(t, dshBaseProfileWith(""))
			globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
			var globalText string
			if style == "block" {
				globalText = `# global duplicate key
- insert:
    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
        url: https://other.example/mcp/magpie/web-search
`
			} else {
				globalText = `# global duplicate key
- insert:
    - {id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: magpie-web-search, transport: streamable-http, url: https://old.example/mcp/magpie/web-search, url: https://other.example/mcp/magpie/web-search}}
`
			}
			if err := os.WriteFile(globalPath, []byte(globalText), 0o644); err != nil {
				t.Fatal(err)
			}
			before := takeSnapshot(t, filepath.Join(home, ".dsh"))
			first := lineOfNthText(t, globalText, "url:", 1)
			second := lineOfNthText(t, globalText, "url:", 2)
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			lineWarning, ok := warningLineContaining(stderr, "refusing")
			if !ok {
				t.Fatalf("expected refusal warning, got %q", stderr)
			}
			if !strings.Contains(lineWarning, fmt.Sprintf("%s:%d:", globalPath, second)) {
				t.Errorf("warning %q missing global file/line %d", lineWarning, second)
			}
			lower := strings.ToLower(lineWarning)
			for _, part := range []string{"[0].insert[0].config.url", "duplicate", fmt.Sprintf("lines %d and %d", first, second), "remove or rename", "rerun"} {
				if !strings.Contains(lower, strings.ToLower(part)) {
					t.Errorf("warning %q missing %q", lineWarning, part)
				}
			}
			assertDSHSnapshotUnchanged(t, home, before)
			assertOtherToolsRendered(t, home)
			_ = profilePath
		})
	}
}

func TestDSHUnrelatedInsertItemInternalReferencesPreservedBlockAndFlow(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		t.Run(style, func(t *testing.T) {
			var profileText string
			if style == "block" {
				profileText = dshBaseProfileWith(`- insert:
    - id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: user-tool
        transport: streamable-http
        url: https://user.example/mcp
        custom:
          leaf: &own-extension
            value: keep
          copy: *own-extension
`)
			} else {
				profileText = dshBaseProfileWith(`- insert:
    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: user-tool, transport: streamable-http, url: https://user.example/mcp, custom: {leaf: &own-extension {value: keep}, copy: *own-extension}}}
`)
			}
			home, profilePath, _ := setupDSHRefusalFixture(t, profileText)
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if strings.Contains(stderr, "refusing") {
				t.Fatalf("unrelated insert item internal references were refused: %s", stderr)
			}
			rendered := readFile(t, profilePath)
			if !strings.Contains(rendered, "&own-extension") || !strings.Contains(rendered, "*own-extension") {
				t.Fatalf("unrelated insert item references were not preserved:\n%s", rendered)
			}
			if !strings.Contains(rendered, "id: user-tool") {
				t.Fatalf("unrelated insert item was not preserved:\n%s", rendered)
			}
			entries := yamlEntries(t, profilePath)
			requireString(t, entries["llm-pi-ai"], "config.providers.magpie.baseURL", testServer.URL, "provider updated")
			afterFirst := takeSnapshot(t, filepath.Join(home, ".dsh"))
			secondStderr, secondCode := renderConfigStderr(t, testServer.URL)
			if secondCode != 0 {
				t.Fatalf("second exit code %d: %s", secondCode, secondStderr)
			}
			if afterSecond := takeSnapshot(t, filepath.Join(home, ".dsh")); !reflect.DeepEqual(afterFirst, afterSecond) {
				t.Fatal("unrelated insert item render is not idempotent")
			}
		})
	}
}

func TestDSHUnrelatedInsertItemCrossBoundaryReferencesRefusedBlockAndFlow(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		for _, direction := range []string{"alias into managed", "alias into managed default config", "managed references unrelated anchor"} {
			t.Run(style+"/"+direction, func(t *testing.T) {
				var profileText string
				if direction == "alias into managed" {
					if style == "block" {
						profileText = `# managed provider subtree holds the referenced anchor
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models: &managed-models
          - id: user/keep
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
- insert:
    - id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: user-tool
        transport: streamable-http
        url: https://user.example/mcp
        copy: *managed-models
`
					} else {
						profileText = `- {id: llm-pi-ai, name: '@deepseek-ai/dsh-llm-pi-ai', config: {providers: {magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: &managed-models [{id: user/keep}]}}}}
- {id: agent-default-model, config: {provider: magpie, model: old-default}}
- insert:
    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: user-tool, transport: streamable-http, url: https://user.example/mcp, copy: *managed-models}}
`
					}
					runDSHRefusalCase(t, profileText, "copy: *managed-models", []string{
						"cross-boundary", "alias", "managed", "rerun",
					})
				} else if direction == "alias into managed default config" {
					if style == "block" {
						profileText = `# managed default config holds the referenced anchor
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
    model: &default-model old-default
- insert:
    - id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: user-tool
        transport: streamable-http
        url: https://user.example/mcp
        copy: *default-model
`
					} else {
						profileText = `- {id: llm-pi-ai, name: '@deepseek-ai/dsh-llm-pi-ai', config: {providers: {magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}}}}
- {id: agent-default-model, config: {provider: magpie, model: &default-model old-default}}
- insert:
    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: user-tool, transport: streamable-http, url: https://user.example/mcp, copy: *default-model}}
`
					}
					runDSHRefusalCase(t, profileText, "copy: *default-model", []string{
						"cross-boundary", "alias", "managed", "rerun",
					})
				} else {
					if style == "block" {
						profileText = dshBaseProfileWith(`- insert:
    - id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: user-tool
        transport: streamable-http
        url: https://user.example/mcp
        custom:
          leaf: &own-extension
            value: keep
    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
        headers:
          X-Copy: *own-extension
`)
					} else {
						profileText = dshBaseProfileWith(`- insert:
    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: user-tool, transport: streamable-http, url: https://user.example/mcp, custom: {leaf: &own-extension {value: keep}}}}
    - {id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: magpie-web-search, transport: streamable-http, url: https://old.example/mcp/magpie/web-search, headers: {X-Copy: *own-extension}}}
`)
					}
					runDSHRefusalCase(t, profileText, "X-Copy: *own-extension", []string{
						"alias", "managed", "remove", "rerun",
					})
				}
			})
		}
	}
}

func TestDSHUnrelatedInsertItemReferencesOutsideManagedRangesPreserved(t *testing.T) {
	cases := []struct {
		name             string
		block            string
		flow             string
		want             []string
		wantDefaultModel string
	}{
		{
			name: "top-level custom anchor",
			block: `# managed top-level entry keeps an out-of-range anchor
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  custom:
    note: &managed-note keep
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
    - id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: user-tool
        transport: streamable-http
        url: https://user.example/mcp
        copy: *managed-note
`,
			flow: `# managed top-level entry keeps an out-of-range anchor
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  custom: {note: &managed-note keep}
  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
- insert:
    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: user-tool, transport: streamable-http, url: https://user.example/mcp, copy: *managed-note}}
`,
			want: []string{"custom:", "note: &managed-note keep", "copy: *managed-note"},
		},
		{
			name: "sibling provider anchor",
			block: `# sibling provider keeps an out-of-range anchor
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      other:
        baseURL: https://other.example
        note: &other-note keep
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
    - id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: user-tool
        transport: streamable-http
        url: https://user.example/mcp
        copy: *other-note
`,
			flow: `# sibling provider keeps an out-of-range anchor
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      other: {baseURL: https://other.example, note: &other-note keep}
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
- insert:
    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: user-tool, transport: streamable-http, url: https://user.example/mcp, copy: *other-note}}
`,
			want: []string{"other:", "baseURL: https://other.example", "note: &other-note keep", "copy: *other-note"},
		},
		{
			name: "default config sibling anchor",
			block: `# default config keeps an out-of-range anchor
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
    note: &default-note keep
- insert:
    - id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: user-tool
        transport: streamable-http
        url: https://user.example/mcp
        copy: *default-note
`,
			flow: `# default config keeps an out-of-range anchor
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
    note: &default-note {value: keep}
- insert:
    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: user-tool, transport: streamable-http, url: https://user.example/mcp, copy: *default-note}}
`,
			want: []string{"note: &default-note", "copy: *default-note", "provider: magpie"},
		},
		{
			name: "default other provider model anchor",
			block: `# default entry owned by another provider keeps its model anchor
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
    provider: other
    model: &other-default-model keep-other-model
- insert:
    - id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: user-tool
        transport: streamable-http
        url: https://user.example/mcp
        copy: *other-default-model
`,
			flow: `# default entry owned by another provider keeps its model anchor
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}
- {id: agent-default-model, config: {provider: other, model: &other-default-model keep-other-model}}
- insert:
    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: user-tool, transport: streamable-http, url: https://user.example/mcp, copy: *other-default-model}}
`,
			want:             []string{"provider: other", "model: &other-default-model keep-other-model", "copy: *other-default-model"},
			wantDefaultModel: "keep-other-model",
		},
	}
	for _, testCase := range cases {
		testCase := testCase
		for _, style := range []string{"block", "flow"} {
			t.Run(testCase.name+"/"+style, func(t *testing.T) {
				profileText := testCase.block
				if style == "flow" {
					profileText = testCase.flow
				}
				home := setupTest(t)
				profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
				if err := os.WriteFile(profilePath, []byte(profileText), 0o644); err != nil {
					t.Fatal(err)
				}
				stderr, code := renderConfigStderr(t, testServer.URL)
				if code != 0 {
					t.Fatalf("exit code %d: %s", code, stderr)
				}
				if strings.Contains(stderr, "refusing") {
					t.Fatalf("out-of-boundary references were refused: %s", stderr)
				}
				rendered := readFile(t, profilePath)
				for _, needle := range testCase.want {
					if !strings.Contains(rendered, needle) {
						t.Fatalf("rendered profile missing preserved out-of-boundary content %q:\n%s", needle, rendered)
					}
				}
				entries := yamlEntries(t, profilePath)
				requireString(t, entries["llm-pi-ai"], "config.providers.magpie.baseURL", testServer.URL, "provider updated")
				wantDefaultModel := testCase.wantDefaultModel
				if wantDefaultModel == "" {
					wantDefaultModel = testDefault
				}
				requireString(t, entries["agent-default-model"], "config.model", wantDefaultModel, "default model preserved or updated")
				afterFirst := takeSnapshot(t, filepath.Join(home, ".dsh"))
				secondStderr, secondCode := renderConfigStderr(t, testServer.URL)
				if secondCode != 0 {
					t.Fatalf("second exit code %d: %s", secondCode, secondStderr)
				}
				if afterSecond := takeSnapshot(t, filepath.Join(home, ".dsh")); !reflect.DeepEqual(afterFirst, afterSecond) {
					t.Fatal("render with out-of-boundary references is not idempotent")
				}
			})
		}
	}
}

func TestDSHUnownedTopLevelAnchorReferencedByOrdinaryExtensionRefusedBlockAndFlow(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		t.Run(style, func(t *testing.T) {
			profileText := dshBaseProfileWith("")
			if style == "block" {
				profileText = `- &plain-entry
  id: holder
  payload: keep
- id: other
  ref: *plain-entry
` + profileText
			} else {
				profileText = `- &plain-entry {id: holder, payload: keep}
- {id: other, ref: *plain-entry}
` + profileText
			}
			runDSHRefusalCase(t, profileText, "&plain-entry", []string{"anchor", "[0]", "remove", "rerun"})
		})
	}
}

func TestDSHProviderModelItemAliasWarningUsesIndexedPathAndLine(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		t.Run(style, func(t *testing.T) {
			var profileText string
			if style == "block" {
				profileText = `- id: holder
  payload: &model-note keep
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
          - id: user/other
            label: *model-note
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
`
			} else {
				profileText = `- {id: holder, payload: &model-note keep}
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}, {id: user/other, label: *model-note}]}
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
`
			}
			line := lineOfText(t, profileText, "label: *model-note")
			home, profilePath, before := setupDSHRefusalFixture(t, profileText)
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			assertDSHRefusalUnchanged(t, home, stderr, profilePath, line, []string{
				"config.providers.magpie.models[1].label", "alias", "remove", "rerun",
			})
			assertDSHSnapshotUnchanged(t, home, before)
			assertOtherToolsRendered(t, home)
		})
	}
}

func TestDSHManagedScopeReferenceWarningsBlockAndFlow(t *testing.T) {
	type testCase struct {
		name       string
		block      string
		flow       string
		lineNeedle string
		path       string
		parts      []string
	}
	cases := []testCase{
		{
			name: "provider header value alias",
			block: `- id: holder
  payload: &header-note keep
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        headers:
          X-Custom: *header-note
        models:
          - id: user/keep
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
`,
			flow: `- {id: holder, payload: &header-note keep}
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, headers: {X-Custom: *header-note}, models: [{id: user/keep}]}
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
`,
			lineNeedle: "X-Custom: *header-note",
			path:       "config.providers.magpie.headers.X-Custom",
			parts:      []string{"alias", "remove", "rerun"},
		},
		{
			name: "managed custom subtree sequence alias",
			block: `- id: holder
  payload: &custom-note keep
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        retryPolicy:
          mode: normal
          steps:
            - normal
            - *custom-note
        models:
          - id: user/keep
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
`,
			flow: `- {id: holder, payload: &custom-note keep}
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, retryPolicy: {mode: normal, steps: [normal, *custom-note]}, models: [{id: user/keep}]}
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
`,
			lineNeedle: "*custom-note",
			path:       "config.providers.magpie.retryPolicy.steps[1]",
			parts:      []string{"alias", "remove", "rerun"},
		},
		{
			name: "managed merge list",
			block: `- id: holder
  payload: &merge-a
    mode: normal
- id: holder2
  payload: &merge-b
    maxRetries: 2
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        retryPolicy:
          <<: [*merge-a, *merge-b]
        models:
          - id: user/keep
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
`,
			flow: `- {id: holder, payload: &merge-a {mode: normal}}
- {id: holder2, payload: &merge-b {maxRetries: 2}}
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, retryPolicy: {<<: [*merge-a, *merge-b]}, models: [{id: user/keep}]}
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
`,
			lineNeedle: "<<:",
			path:       "config.providers.magpie.retryPolicy",
			parts:      []string{"merge", "<<", "remove", "rerun"},
		},
		{
			name: "managed custom nested alias",
			block: `- id: holder
  payload: &alias-target keep
- id: holder2
  payload: &nested-alias
    value: *alias-target
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        custom:
          nested:
            copy: *nested-alias
        models:
          - id: user/keep
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
`,
			flow: `- {id: holder, payload: &alias-target keep}
- {id: holder2, payload: &nested-alias {value: *alias-target}}
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, custom: {nested: {copy: *nested-alias}}, models: [{id: user/keep}]}
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
`,
			lineNeedle: "copy: *nested-alias",
			path:       "config.providers.magpie.custom.nested.copy",
			parts:      []string{"alias", "remove", "rerun"},
		},
	}
	for _, tc := range cases {
		for _, style := range []string{"block", "flow"} {
			t.Run(tc.name+"/"+style, func(t *testing.T) {
				profileText := tc.flow
				if style == "block" {
					profileText = tc.block
				}
				runDSHRefusalCase(t, profileText, tc.lineNeedle, append([]string{tc.path}, tc.parts...))
			})
		}
	}
}

func TestDSHTopLevelDuplicateDefaultModelReportsBothPositions(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		t.Run(style, func(t *testing.T) {
			var profileText string
			if style == "block" {
				profileText = `# duplicate default entry
- id: agent-default-model
  name: "@deepseek-ai/dsh-agent-default-model"
  config:
    provider: magpie
    model: old-default
- id: agent-default-model
  name: "@deepseek-ai/dsh-agent-default-model"
  config:
    provider: magpie
    model: old-default
`
			} else {
				profileText = `# duplicate default entry
- {id: agent-default-model, name: '@deepseek-ai/dsh-agent-default-model', config: {provider: magpie, model: old-default}}
- {id: agent-default-model, name: '@deepseek-ai/dsh-agent-default-model', config: {provider: magpie, model: old-default}}
`
			}
			firstLine := lineOfNthText(t, profileText, "id: agent-default-model", 1)
			secondLine := lineOfNthText(t, profileText, "id: agent-default-model", 2)
			home, profilePath, before := setupDSHRefusalFixture(t, profileText)
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			assertDSHRefusalUnchanged(t, home, stderr, profilePath, secondLine, []string{
				"id=agent-default-model", "duplicate", fmt.Sprintf("lines %d and %d", firstLine, secondLine), "single", "rerun",
			})
			assertDSHSnapshotUnchanged(t, home, before)
			assertOtherToolsRendered(t, home)
		})
	}
}

func TestDSHMultipleProfilesManageSameMCPServerWithoutGlobalDuplicate(t *testing.T) {
	insertItem := func(style, url string) string {
		if style == "flow" {
			return "- insert:\n    - {id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: magpie-web-search, transport: streamable-http, url: " + url + "}}\n"
		}
		return "- insert:\n    - id: mcp-magpie-web-search\n      name: '@deepseek-ai/dsh-mcp-client'\n      config:\n        serverName: magpie-web-search\n        transport: streamable-http\n        url: " + url + "\n"
	}
	for _, style := range []string{"block", "flow"} {
		t.Run(style, func(t *testing.T) {
			home, profilePath, _ := setupDSHRefusalFixture(t, dshBaseProfileWith(insertItem(style, "https://old.example/mcp/magpie/web-search")))
			otherPath := filepath.Join(home, ".dsh", "profiles", "other", "cordis.patch.yml")
			if err := os.WriteFile(otherPath, []byte(dshBaseProfileWith(insertItem(style, "https://old.example/mcp/magpie/web-search"))), 0o644); err != nil {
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
			if strings.Contains(stderr, "refusing") {
				t.Fatalf("multi-profile same-service MCP render refused: %s", stderr)
			}
			for _, path := range []string{profilePath, otherPath} {
				entries := yamlEntries(t, path)
				requireString(t, entries["llm-pi-ai"], "config.providers.magpie.baseURL", testServer.URL, "profile provider updated")
				if count := countYAMLInsertMCPItems(t, path, "magpie-web-search"); count != 1 {
					t.Fatalf("profile %s has %d web-search MCP items, want 1:\n%s", path, count, readFile(t, path))
				}
				item := yamlInsertItems(t, path)["magpie-web-search"]
				requireString(t, item, "config.url", testServer.URL+WebSearchPath, "profile MCP url updated")
			}
			if count := countYAMLInsertMCPItems(t, globalPath, "magpie-web-search"); count != 0 {
				t.Fatalf("global patch gained %d duplicate web-search MCP items:\n%s", count, readFile(t, globalPath))
			}
			if count := countYAMLInsertMCPItems(t, globalPath, "user-mcp"); count != 1 {
				t.Fatalf("global patch user MCP item lost or duplicated:\n%s", readFile(t, globalPath))
			}
			afterFirst := takeSnapshot(t, filepath.Join(home, ".dsh"))
			secondStderr, secondCode := renderConfigStderr(t, testServer.URL)
			if secondCode != 0 {
				t.Fatalf("second exit code %d: %s", secondCode, secondStderr)
			}
			if afterSecond := takeSnapshot(t, filepath.Join(home, ".dsh")); !reflect.DeepEqual(afterFirst, afterSecond) {
				t.Fatal("multi-profile same-service MCP render is not idempotent")
			}
		})
	}
}

func TestDSHQuotedMergeKeyExtensionFieldsPreserved(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		t.Run(style, func(t *testing.T) {
			home := setupTest(t)
			globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
			profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
			var globalText, profileText string
			if style == "block" {
				globalText = `# quoted merge-like key in extension fields
- insert:
    - id: mcp-user
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: user-mcp
        transport: streamable-http
        url: https://user.example/mcp
        "<<": keep
    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
        "<<": keep
`
				profileText = `- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        custom:
          "<<": keep
        models:
          - id: user/keep
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
`
			} else {
				globalText = `# quoted merge-like key in extension fields
- insert:
    - {id: mcp-user, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: user-mcp, transport: streamable-http, url: https://user.example/mcp, "<<": keep}}
    - {id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: magpie-web-search, transport: streamable-http, url: https://old.example/mcp/magpie/web-search, "<<": keep}}
`
				profileText = `- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, custom: {"<<": keep}, models: [{id: user/keep}]}
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
`
			}
			if err := os.WriteFile(globalPath, []byte(globalText), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(profilePath, []byte(profileText), 0o644); err != nil {
				t.Fatal(err)
			}
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if strings.Contains(stderr, "refusing") {
				t.Fatalf("quoted merge-like extension field was refused: %s", stderr)
			}
			items := yamlInsertItems(t, globalPath)
			ordinary := items["user-mcp"]
			if ordinary == nil {
				t.Fatalf("ordinary MCP item missing:\n%s", readFile(t, globalPath))
			}
			requireString(t, ordinary, "config.url", "https://user.example/mcp", "ordinary MCP url preserved")
			configVal, _ := ordinary.Get("config")
			requireString(t, configVal, "<<", "keep", "ordinary item quoted extension field")
			managed := items["magpie-web-search"]
			if managed == nil {
				t.Fatalf("managed MCP item missing:\n%s", readFile(t, globalPath))
			}
			requireString(t, managed, "config.url", testServer.URL+WebSearchPath, "managed MCP url updated")
			managedConfig, _ := managed.Get("config")
			requireString(t, managedConfig, "<<", "keep", "managed item quoted extension field")
			entries := yamlEntries(t, profilePath)
			llm := entries["llm-pi-ai"]
			requireString(t, llm, "config.providers.magpie.baseURL", testServer.URL, "managed provider updated")
			requireString(t, llm, "config.providers.magpie.custom.<<", "keep", "managed provider quoted extension field")
			for _, path := range []string{globalPath, profilePath} {
				rendered := readFile(t, path)
				if !strings.Contains(rendered, `"<<": keep`) {
					t.Errorf("quoted merge-like key was not preserved verbatim in %s:\n%s", path, rendered)
				}
			}
			afterFirst := takeSnapshot(t, filepath.Join(home, ".dsh"))
			secondStderr, secondCode := renderConfigStderr(t, testServer.URL)
			if secondCode != 0 {
				t.Fatalf("second exit code %d: %s", secondCode, secondStderr)
			}
			if afterSecond := takeSnapshot(t, filepath.Join(home, ".dsh")); !reflect.DeepEqual(afterFirst, afterSecond) {
				t.Fatal("quoted merge-like extension key render is not idempotent")
			}
		})
	}
}

func TestDSHQuotedMergeLikeMappingDoesNotSupplyOwnership(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		t.Run(style, func(t *testing.T) {
			home := setupTest(t)
			globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
			var globalText string
			if style == "block" {
				globalText = `# quoted merge-like mapping is ordinary extension data
- insert:
    - id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        transport: streamable-http
        url: https://user.example/mcp
        "<<":
          serverName: magpie-web-search
    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
`
			} else {
				globalText = `# quoted merge-like mapping is ordinary extension data
- insert:
    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: {transport: streamable-http, url: https://user.example/mcp, "<<": {serverName: magpie-web-search}}}
    - {id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: magpie-web-search, transport: streamable-http, url: https://old.example/mcp/magpie/web-search}}
`
			}
			if err := os.WriteFile(globalPath, []byte(globalText), 0o644); err != nil {
				t.Fatal(err)
			}
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if strings.Contains(stderr, "refusing") {
				t.Fatalf("quoted merge-like mapping was treated as merge ownership: %s", stderr)
			}
			var ordinary *Map
			if list, ok := loadYAMLFile(t, globalPath).([]any); ok {
				for _, rawEntry := range list {
					entry, _ := rawEntry.(*Map)
					insertValue, _ := entry.Get("insert")
					items, _ := insertValue.([]any)
					for _, rawItem := range items {
						item, _ := rawItem.(*Map)
						if id, _ := item.GetString("id"); id == "user-tool" {
							ordinary = item
						}
					}
				}
			}
			if ordinary == nil {
				t.Fatalf("ordinary item missing:\n%s", readFile(t, globalPath))
			}
			configVal, _ := ordinary.Get("config")
			mergeVal, ok := configVal.(*Map).Get("<<")
			if !ok {
				t.Fatalf("ordinary quoted extension mapping lost:\n%s", readFile(t, globalPath))
			}
			requireString(t, mergeVal, "serverName", "magpie-web-search", "ordinary quoted extension mapping")
			rendered := readFile(t, globalPath)
			if !strings.Contains(rendered, `"<<":`) {
				t.Errorf("quoted merge-like mapping key not preserved:\n%s", rendered)
			}
			managed := yamlInsertItems(t, globalPath)["magpie-web-search"]
			requireString(t, managed, "config.url", testServer.URL+WebSearchPath, "managed MCP url updated")
		})
	}
}

func TestDSHGlobalPatchPreservesUnmanagedDefaultModelReference(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		t.Run(style, func(t *testing.T) {
			home := setupTest(t)
			globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
			var globalText string
			if style == "block" {
				globalText = `# global patch default model is not managed this round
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
    model: &global-default-model keep-global-model
- insert:
    - id: mcp-user
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: user-mcp
        transport: streamable-http
        url: https://user.example/mcp
        copy: *global-default-model
    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
`
			} else {
				globalText = `# global patch default model is not managed this round
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}
- {id: agent-default-model, config: {provider: magpie, model: &global-default-model keep-global-model}}
- insert:
    - {id: mcp-user, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: user-mcp, transport: streamable-http, url: https://user.example/mcp, copy: *global-default-model}}
    - {id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: magpie-web-search, transport: streamable-http, url: https://old.example/mcp/magpie/web-search}}
`
			}
			if err := os.WriteFile(globalPath, []byte(globalText), 0o644); err != nil {
				t.Fatal(err)
			}
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if strings.Contains(stderr, "refusing") {
				t.Fatalf("global default model reference was refused: %s", stderr)
			}
			rendered := readFile(t, globalPath)
			for _, needle := range []string{"&global-default-model", "*global-default-model"} {
				if !strings.Contains(rendered, needle) {
					t.Fatalf("global patch lost %q:\n%s", needle, rendered)
				}
			}
			entries := yamlEntries(t, globalPath)
			requireString(t, entries["llm-pi-ai"], "config.providers.magpie.baseURL", testServer.URL, "global provider updated")
			requireString(t, entries["agent-default-model"], "config.model", "keep-global-model", "global default model preserved")
			items := yamlInsertItems(t, globalPath)
			requireString(t, items["user-mcp"], "config.copy", "keep-global-model", "ordinary MCP reference preserved")
			requireString(t, items["magpie-web-search"], "config.url", testServer.URL+WebSearchPath, "global managed MCP updated")
			afterFirst := takeSnapshot(t, filepath.Join(home, ".dsh"))
			secondStderr, secondCode := renderConfigStderr(t, testServer.URL)
			if secondCode != 0 {
				t.Fatalf("second exit code %d: %s", secondCode, secondStderr)
			}
			if afterSecond := takeSnapshot(t, filepath.Join(home, ".dsh")); !reflect.DeepEqual(afterFirst, afterSecond) {
				t.Fatal("global unmanaged default model render is not idempotent")
			}
		})
	}
}

func TestDSHMCPOnlyProfilePreservesProviderAndDefaultModelReferences(t *testing.T) {
	packageCases := []struct {
		name        string
		packageJSON string
	}{
		{name: "no package json"},
		{name: "package without base bundle", packageJSON: `{"dsh":{"profile":{"bundles":["@deepseek-ai/other-bundle"]}}}`},
	}
	for _, packageCase := range packageCases {
		for _, style := range []string{"block", "flow"} {
			t.Run(packageCase.name+"/"+style, func(t *testing.T) {
				home := setupTest(t)
				profileDir := filepath.Join(home, ".dsh", "profiles", "mcp-only")
				if err := os.MkdirAll(profileDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if packageCase.packageJSON != "" {
					if err := os.WriteFile(filepath.Join(profileDir, "package.json"), []byte(packageCase.packageJSON), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				profilePath := filepath.Join(profileDir, "cordis.patch.yml")
				var profileText string
				if style == "block" {
					profileText = `# MCP-only profile keeps provider and default model anchors
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        custom:
          note: &mcp-provider-note keep-provider
        models:
          - id: user/keep
- id: agent-default-model
  config:
    provider: magpie
    model: &mcp-default-model keep-default
- insert:
    - id: mcp-user
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: user-mcp
        transport: streamable-http
        url: https://user.example/mcp
        providerCopy: *mcp-provider-note
        modelCopy: *mcp-default-model
    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
`
				} else {
					profileText = `# MCP-only profile keeps provider and default model anchors
- {id: llm-pi-ai, name: "@deepseek-ai/dsh-llm-pi-ai", config: {providers: {magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, custom: {note: &mcp-provider-note keep-provider}, models: [{id: user/keep}]}}}}
- {id: agent-default-model, config: {provider: magpie, model: &mcp-default-model keep-default}}
- insert:
    - {id: mcp-user, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: user-mcp, transport: streamable-http, url: https://user.example/mcp, providerCopy: *mcp-provider-note, modelCopy: *mcp-default-model}}
    - {id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: magpie-web-search, transport: streamable-http, url: https://old.example/mcp/magpie/web-search}}
`
				}
				if err := os.WriteFile(profilePath, []byte(profileText), 0o644); err != nil {
					t.Fatal(err)
				}
				stderr, code := renderConfigStderr(t, testServer.URL)
				if code != 0 {
					t.Fatalf("exit code %d: %s", code, stderr)
				}
				if strings.Contains(stderr, "refusing") {
					t.Fatalf("MCP-only profile references were refused: %s", stderr)
				}
				rendered := readFile(t, profilePath)
				for _, needle := range []string{"&mcp-provider-note", "*mcp-provider-note", "&mcp-default-model", "*mcp-default-model"} {
					if !strings.Contains(rendered, needle) {
						t.Fatalf("MCP-only profile lost %q:\n%s", needle, rendered)
					}
				}
				entries := yamlEntries(t, profilePath)
				requireString(t, entries["llm-pi-ai"], "config.providers.magpie.baseURL", "https://old.example", "MCP-only provider unchanged")
				requireString(t, entries["agent-default-model"], "config.provider", "magpie", "MCP-only default provider unchanged")
				requireString(t, entries["agent-default-model"], "config.model", "keep-default", "MCP-only default model unchanged")
				items := yamlInsertItems(t, profilePath)
				requireString(t, items["user-mcp"], "config.providerCopy", "keep-provider", "MCP-only ordinary provider reference preserved")
				requireString(t, items["user-mcp"], "config.modelCopy", "keep-default", "MCP-only ordinary model reference preserved")
				requireString(t, items["magpie-web-search"], "config.url", testServer.URL+WebSearchPath, "MCP-only managed MCP updated")
				afterFirst := takeSnapshot(t, filepath.Join(home, ".dsh"))
				secondStderr, secondCode := renderConfigStderr(t, testServer.URL)
				if secondCode != 0 {
					t.Fatalf("second exit code %d: %s", secondCode, secondStderr)
				}
				if afterSecond := takeSnapshot(t, filepath.Join(home, ".dsh")); !reflect.DeepEqual(afterFirst, afterSecond) {
					t.Fatal("MCP-only profile render is not idempotent")
				}
			})
		}
	}
}

func TestDSHEligibleProfileWithoutConfiguredDefaultModelPreservesModelAnchor(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		t.Run(style, func(t *testing.T) {
			home := setupTest(t)
			t.Setenv("MAGPIE_DEFAULT_MODEL", "")
			profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
			var profileText string
			if style == "block" {
				profileText = `# eligible profile keeps its default model when none is configured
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
    model: &multica-default-model keep-default
- insert:
    - id: user-tool
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: user-tool
        transport: streamable-http
        url: https://user.example/mcp
        copy: *multica-default-model
`
			} else {
				profileText = `# eligible profile keeps its default model when none is configured
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}
- {id: agent-default-model, config: {provider: magpie, model: &multica-default-model keep-default}}
- insert:
    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: user-tool, transport: streamable-http, url: https://user.example/mcp, copy: *multica-default-model}}
`
			}
			if err := os.WriteFile(profilePath, []byte(profileText), 0o644); err != nil {
				t.Fatal(err)
			}
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if strings.Contains(stderr, "refusing") {
				t.Fatalf("unmanaged default model reference was refused: %s", stderr)
			}
			rendered := readFile(t, profilePath)
			for _, needle := range []string{"&multica-default-model", "*multica-default-model"} {
				if !strings.Contains(rendered, needle) {
					t.Fatalf("profile lost %q:\n%s", needle, rendered)
				}
			}
			entries := yamlEntries(t, profilePath)
			requireString(t, entries["llm-pi-ai"], "config.providers.magpie.baseURL", testServer.URL, "eligible provider updated")
			requireString(t, entries["agent-default-model"], "config.model", "keep-default", "unmanaged default model preserved")
			afterFirst := takeSnapshot(t, filepath.Join(home, ".dsh"))
			secondStderr, secondCode := renderConfigStderr(t, testServer.URL)
			if secondCode != 0 {
				t.Fatalf("second exit code %d: %s", secondCode, secondStderr)
			}
			if afterSecond := takeSnapshot(t, filepath.Join(home, ".dsh")); !reflect.DeepEqual(afterFirst, afterSecond) {
				t.Fatal("unconfigured default model render is not idempotent")
			}
		})
	}
}
