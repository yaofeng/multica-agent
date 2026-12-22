package render

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestDSHPatchStructureSupportedEmptyAndComments(t *testing.T) {
	cases := []struct {
		name string
		text string
	}{
		{name: "empty", text: ""},
		{name: "comments", text: "# only a comment\n\n# another\n"},
		{name: "empty-list", text: "[]\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home, profilePath, _ := setupDSHRefusalFixture(t, tc.text)
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if strings.Contains(stderr, "refusing") {
				t.Fatalf("supported patch structure was refused: %s", stderr)
			}
			entries := yamlEntries(t, profilePath)
			requireString(t, entries["llm-pi-ai"], "config.providers.magpie.baseURL", testServer.URL, "provider created")
			requireString(t, entries["agent-default-model"], "config.model", testDefault, "default created")
			afterFirst := takeSnapshot(t, filepath.Join(home, ".dsh"))
			secondStderr, secondCode := renderConfigStderr(t, testServer.URL)
			if secondCode != 0 {
				t.Fatalf("second exit code %d: %s", secondCode, secondStderr)
			}
			if afterSecond := takeSnapshot(t, filepath.Join(home, ".dsh")); !reflect.DeepEqual(afterFirst, afterSecond) {
				t.Fatal("empty patch render is not idempotent")
			}
		})
	}
}

func TestDSHPatchStructureRefusedBlockAndFlow(t *testing.T) {
	cases := []struct {
		name       string
		block      string
		flow       string
		lineNeedle string
		parts      []string
	}{
		{
			name: "multi-document",
			block: `# first document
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
---
- id: extra
`,
			flow: `# first document
- {id: llm-pi-ai, name: '@deepseek-ai/dsh-llm-pi-ai', config: {providers: {magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}}}}
---
- {id: extra}
`,
			lineNeedle: "---",
			parts:      []string{"[1]", "single", "document", "rerun"},
		},
		{
			name: "non-sequence root mapping",
			block: `id: llm-pi-ai
name: "@deepseek-ai/dsh-llm-pi-ai"
config:
  providers:
    magpie:
      apiKeyEnv: OLD_MAGPIE_KEY
      baseURL: https://old.example
      api: openai-completions
`,
			flow: `{id: llm-pi-ai, name: '@deepseek-ai/dsh-llm-pi-ai', config: {providers: {magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions}}}}
`,
			lineNeedle: "id: llm-pi-ai",
			parts:      []string{"root", "sequence", "mapping", "rerun"},
		},
		{
			name: "non-sequence root scalar",
			block: `just-a-scalar
`,
			flow: `"just-a-scalar"
`,
			lineNeedle: "just-a-scalar",
			parts:      []string{"root", "sequence", "scalar", "rerun"},
		},
		{
			name: "top-level scalar item",
			block: `- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
- scalar-item
`,
			flow: `- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}
- scalar-item
`,
			lineNeedle: "- scalar-item",
			parts:      []string{"[1]", "top-level", "mapping", "scalar", "rerun"},
		},
		{
			name: "top-level sub-list item",
			block: `- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
- [nested, list]
`,
			flow: `- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}
- [nested, list]
`,
			lineNeedle: "- [nested, list]",
			parts:      []string{"[1]", "top-level", "mapping", "sequence", "rerun"},
		},
		{
			name: "insert mapping object",
			block: `- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
- insert:
    id: mcp-user
    name: '@deepseek-ai/dsh-mcp-client'
`,
			flow: `- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}
- {insert: {id: mcp-user, name: '@deepseek-ai/dsh-mcp-client'}}
`,
			lineNeedle: "insert:",
			parts:      []string{"[1].insert", "list", "mapping", "rerun"},
		},
		{
			name: "insert null",
			block: `- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
- insert: null
`,
			flow: `- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}
- {insert: null}
`,
			lineNeedle: "insert: null",
			parts:      []string{"[1].insert", "list", "null", "rerun"},
		},
		{
			name: "insert scalar",
			block: `- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
- insert: user
`,
			flow: `- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}
- {insert: user}
`,
			lineNeedle: "insert: user",
			parts:      []string{"[1].insert", "list", "scalar", "rerun"},
		},
		{
			name: "insert item scalar",
			block: `- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
- insert:
    - scalar-item
`,
			flow: `- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}
- insert: [scalar-item]
`,
			lineNeedle: "    - scalar-item",
			parts:      []string{"[1].insert[0]", "mapping", "scalar", "rerun"},
		},
		{
			name: "insert item sub-list",
			block: `- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
- insert:
    - [nested, list]
`,
			flow: `- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}
- insert: [[nested, list]]
`,
			lineNeedle: "    - [nested, list]",
			parts:      []string{"[1].insert[0]", "mapping", "sequence", "rerun"},
		},
	}
	for _, tc := range cases {
		for _, style := range []string{"block", "flow"} {
			t.Run(tc.name+"/"+style, func(t *testing.T) {
				profileText := tc.flow
				lineNeedle := tc.lineNeedle
				if style == "block" {
					profileText = tc.block
				} else if tc.name == "insert item scalar" || tc.name == "insert item sub-list" {
					lineNeedle = "- insert:"
				}
				runDSHRefusalCase(t, profileText, lineNeedle, tc.parts)
			})
		}
	}
}

func TestDSHManagedPluginNameSupported(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		for _, nameMode := range []string{"missing", "matching"} {
			t.Run(style+"/"+nameMode, func(t *testing.T) {
				providerName := ""
				defaultName := ""
				mcpName := ""
				if nameMode == "matching" {
					providerName = "  name: \"@deepseek-ai/dsh-llm-pi-ai\"\n"
					defaultName = "  name: \"@deepseek-ai/dsh-agent-default-model\"\n"
					mcpName = "name: '@deepseek-ai/dsh-mcp-client', "
				}
				itemBlock := `- insert:
    - {id: mcp-magpie-web-search, ` + mcpName + `config: {serverName: magpie-web-search, transport: streamable-http, url: https://old.example/mcp/magpie/web-search}}
`
				if style == "block" {
					namePrefix := ""
					if mcpName != "" {
						namePrefix = "      name: '@deepseek-ai/dsh-mcp-client'\n"
					}
					itemBlock = `- insert:
    - id: mcp-magpie-web-search
` + namePrefix + `      config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
`
				}
				providerConfig := `  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}
`
				if style == "block" {
					providerConfig = `  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
`
				}
				profileText := `- id: llm-pi-ai
` + providerName + providerConfig + `- id: agent-default-model
` + defaultName + `  config:
    provider: magpie
    model: old-default
` + itemBlock
				home, profilePath, _ := setupDSHRefusalFixture(t, profileText)
				stderr, code := renderConfigStderr(t, testServer.URL)
				if code != 0 {
					t.Fatalf("exit code %d: %s", code, stderr)
				}
				if strings.Contains(stderr, "refusing") {
					t.Fatalf("supported managed plugin name was refused: %s", stderr)
				}
				entries := yamlEntries(t, profilePath)
				requireString(t, entries["llm-pi-ai"], "config.providers.magpie.baseURL", testServer.URL, "provider updated")
				items := yamlInsertItems(t, profilePath)
				requireString(t, items["magpie-web-search"], "config.url", testServer.URL+WebSearchPath, "MCP updated")
				afterFirst := takeSnapshot(t, filepath.Join(home, ".dsh"))
				secondStderr, secondCode := renderConfigStderr(t, testServer.URL)
				if secondCode != 0 {
					t.Fatalf("second exit code %d: %s", secondCode, secondStderr)
				}
				if afterSecond := takeSnapshot(t, filepath.Join(home, ".dsh")); !reflect.DeepEqual(afterFirst, afterSecond) {
					t.Fatal("managed name supported render is not idempotent")
				}
			})
		}
	}
}

func TestDSHManagedPluginNameConflictRefusedBlockAndFlow(t *testing.T) {
	cases := []struct {
		name            string
		block           string
		flow            string
		lineNeedle      string
		parts           []string
		expectedPlugin  string
		conflictingName string
	}{
		{
			name: "provider conflict",
			block: `- id: llm-pi-ai
  name: "@user/custom-llm"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
`,
			flow: `- id: llm-pi-ai
  name: "@user/custom-llm"
  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}
`,
			lineNeedle:     `name: "@user/custom-llm"`,
			parts:          []string{"id=llm-pi-ai.name", "plugin", "@deepseek-ai/dsh-llm-pi-ai", "@user/custom-llm", "rerun"},
			expectedPlugin: "@deepseek-ai/dsh-llm-pi-ai",
		},
		{
			name: "default conflict",
			block: `- id: agent-default-model
  name: "@user/custom-default"
  config:
    provider: magpie
    model: old-default
`,
			flow: `- id: agent-default-model
  name: "@user/custom-default"
  config:
    provider: magpie
    model: old-default
`,
			lineNeedle:     `name: "@user/custom-default"`,
			parts:          []string{"id=agent-default-model.name", "plugin", "@deepseek-ai/dsh-agent-default-model", "@user/custom-default", "rerun"},
			expectedPlugin: "@deepseek-ai/dsh-agent-default-model",
		},
		{
			name: "mcp conflict",
			block: `- insert:
    - id: mcp-magpie-web-search
      name: '@user/custom-mcp'
      config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
`,
			flow: `- insert:
    - {id: mcp-magpie-web-search, name: '@user/custom-mcp', config: {serverName: magpie-web-search, transport: streamable-http, url: https://old.example/mcp/magpie/web-search}}
`,
			lineNeedle:     "name: '@user/custom-mcp'",
			parts:          []string{"insert[id=mcp-magpie-web-search].name", "plugin", "@deepseek-ai/dsh-mcp-client", "@user/custom-mcp", "rerun"},
			expectedPlugin: "@deepseek-ai/dsh-mcp-client",
		},
		{
			name: "provider non-string name",
			block: `- id: llm-pi-ai
  name: 123
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
`,
			flow: `- id: llm-pi-ai
  name: 123
  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}
`,
			lineNeedle: "name: 123",
			parts:      []string{"id=llm-pi-ai.name", "plugin", "string", "scalar", "rerun"},
		},
		{
			name: "mcp non-string name",
			block: `- insert:
    - id: mcp-magpie-web-search
      name:
        nested: value
      config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
`,
			flow: `- insert:
    - {id: mcp-magpie-web-search, name: {nested: value}, config: {serverName: magpie-web-search, transport: streamable-http, url: https://old.example/mcp/magpie/web-search}}
`,
			lineNeedle: "name:",
			parts:      []string{"insert[id=mcp-magpie-web-search].name", "plugin", "string", "mapping", "rerun"},
		},
	}
	for _, tc := range cases {
		for _, style := range []string{"block", "flow"} {
			t.Run(tc.name+"/"+style, func(t *testing.T) {
				profileText := tc.flow
				lineNeedle := tc.lineNeedle
				if style == "block" {
					profileText = tc.block
				}
				runDSHRefusalCase(t, profileText, lineNeedle, tc.parts)
			})
		}
	}
}
