package render

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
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

func lineOfNthText(t *testing.T, text, needle string, nth int) int {
	t.Helper()
	if nth < 1 {
		t.Fatalf("nth must be >= 1")
	}
	offset := 0
	index := -1
	for i := 0; i < nth; i++ {
		found := strings.Index(text[offset:], needle)
		if found < 0 {
			t.Fatalf("fixture does not contain occurrence %d of %q:\n%s", nth, needle, text)
		}
		index = offset + found
		offset = index + len(needle)
	}
	return strings.Count(text[:index], "\n") + 1
}

func dshProviderFieldsProfile(style string, overrides [][2]string) string {
	type field struct{ key, value string }
	fields := []field{
		{"apiKeyEnv", "OLD_MAGPIE_KEY"},
		{"baseURL", "https://old.example"},
		{"api", "openai-completions"},
		{"models", "[{id: user/keep}]"},
	}
	for _, override := range overrides {
		replaced := false
		for index := range fields {
			if fields[index].key == override[0] {
				fields[index].value = override[1]
				replaced = true
				break
			}
		}
		if !replaced {
			fields = append(fields, field{key: override[0], value: override[1]})
		}
	}
	var providerText string
	if style == "flow" {
		parts := make([]string, 0, len(fields))
		for _, entry := range fields {
			if entry.value == "__OMIT__" {
				continue
			}
			parts = append(parts, entry.key+": "+entry.value)
		}
		providerText = "      magpie: {" + strings.Join(parts, ", ") + "}\n"
	} else {
		var builder strings.Builder
		builder.WriteString("      magpie:\n")
		builder.WriteString("        apiKeyEnv: OLD_MAGPIE_KEY\n")
		builder.WriteString("        baseURL: https://old.example\n")
		builder.WriteString("        api: openai-completions\n")
		builder.WriteString("        models:\n          - id: user/keep\n")
		// Replace default keys when overridden and append extra fields.
		raw := builder.String()
		for _, override := range overrides {
			key := override[0]
			// Remove existing default line for replaced scalar key.
			if key == "apiKeyEnv" || key == "baseURL" || key == "api" {
				lines := strings.Split(raw, "\n")
				filtered := lines[:0]
				for _, line := range lines {
					if strings.HasPrefix(strings.TrimSpace(line), key+":") {
						continue
					}
					filtered = append(filtered, line)
				}
				raw = strings.Join(filtered, "\n")
			}
			if key == "models" {
				lines := strings.Split(raw, "\n")
				filtered := make([]string, 0, len(lines))
				for index := 0; index < len(lines); index++ {
					if strings.HasPrefix(strings.TrimSpace(lines[index]), "models:") {
						// drop models line and indented item lines
						for index+1 < len(lines) && strings.HasPrefix(lines[index+1], "          -") {
							index++
						}
						continue
					}
					filtered = append(filtered, lines[index])
				}
				raw = strings.Join(filtered, "\n")
			}
		}
		for _, override := range overrides {
			if override[1] == "__OMIT__" {
				continue
			}
			raw += "        " + override[0] + ": " + override[1] + "\n"
		}
		providerText = raw
	}
	return `# profile comment
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
` + providerText + `- id: agent-default-model
  config:
    provider: magpie
    model: old-default
`
}

func dshProviderParentProfile(parent, raw string) string {
	prefix := `# profile comment
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
`
	suffix := `- id: agent-default-model
  config:
    provider: magpie
    model: old-default
`
	switch parent {
	case "config":
		return prefix + "  " + raw + "\n" + suffix
	case "providers":
		return prefix + "  config:\n    " + raw + "\n" + suffix
	case "magpie":
		return prefix + "  config:\n    providers:\n      " + raw + "\n" + suffix
	}
	return ""
}

func dshModelsListProfile(style, flowItems, blockItems string) string {
	if style == "flow" {
		return dshBaseProviderFlow("models: [" + flowItems + "]")
	}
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
` + blockItems + `- id: agent-default-model
  config:
    provider: magpie
    model: old-default
`
}

func TestDSHProviderParentTypesRefusedBlockAndFlow(t *testing.T) {
	kinds := []struct {
		name       string
		raw        string
		kindNeedle string
	}{
		{name: "string", raw: "plain-text", kindNeedle: "scalar"},
		{name: "bool", raw: "true", kindNeedle: "scalar"},
		{name: "number", raw: "123", kindNeedle: "scalar"},
		{name: "sequence", raw: "[one]", kindNeedle: "sequence"},
	}
	parents := []struct {
		parent string
		key    string
		path   string
	}{
		{parent: "config", key: "config", path: "config"},
		{parent: "providers", key: "providers", path: "config.providers"},
		{parent: "magpie", key: "magpie", path: "config.providers.magpie"},
	}
	for _, parent := range parents {
		for _, kind := range kinds {
			for _, style := range []string{"block", "flow"} {
				t.Run(parent.parent+"/"+kind.name+"/"+style, func(t *testing.T) {
					profileText := dshProviderParentProfile(parent.parent, parent.key+": "+kind.raw)
					runDSHRefusalCase(t, profileText, parent.key+":", []string{
						parent.path, "mapping", kind.kindNeedle, "rerun",
					})
				})
			}
		}
	}
}

func TestDSHProviderScalarAndHeaderTypesRefusedBlockAndFlow(t *testing.T) {
	cases := []struct {
		name       string
		key        string
		value      string
		path       string
		lineNeedle string
		parts      []string
	}{
		{name: "baseURL mapping", key: "baseURL", value: "{url: x}", path: "config.providers.magpie.baseURL", parts: []string{"string", "mapping", "rerun"}},
		{name: "baseURL null", key: "baseURL", value: "null", path: "config.providers.magpie.baseURL", parts: []string{"string", "null", "rerun"}},
		{name: "baseURL bool", key: "baseURL", value: "true", path: "config.providers.magpie.baseURL", parts: []string{"string", "scalar", "rerun"}},
		{name: "baseURL int", key: "baseURL", value: "123", path: "config.providers.magpie.baseURL", parts: []string{"string", "scalar", "rerun"}},
		{name: "baseURL sequence", key: "baseURL", value: "[https://x.example]", path: "config.providers.magpie.baseURL", parts: []string{"string", "sequence", "rerun"}},
		{name: "baseURL js", key: "baseURL", value: "!!js 'process.env.URL'", path: "config.providers.magpie.baseURL", parts: []string{"string", "dynamic", "rerun"}},
		{name: "baseURL empty", key: "baseURL", value: `""`, path: "config.providers.magpie.baseURL", parts: []string{"string", "empty", "rerun"}},
		{name: "baseURL whitespace", key: "baseURL", value: `" https://x.example "`, path: "config.providers.magpie.baseURL", parts: []string{"string", "whitespace", "rerun"}},
		{name: "api mapping", key: "api", value: "{name: openai-completions}", path: "config.providers.magpie.api", parts: []string{"string", "mapping", "rerun"}},
		{name: "api bool", key: "api", value: "false", path: "config.providers.magpie.api", parts: []string{"string", "scalar", "rerun"}},
		{name: "api js", key: "api", value: "!!js 'protocol'", path: "config.providers.magpie.api", parts: []string{"string", "dynamic", "rerun"}},
		{name: "apiKeyEnv int", key: "apiKeyEnv", value: "123", path: "config.providers.magpie.apiKeyEnv", parts: []string{"environment", "scalar", "rerun"}},
		{name: "apiKeyEnv js", key: "apiKeyEnv", value: "!!js 'KEY'", path: "config.providers.magpie.apiKeyEnv", parts: []string{"environment", "dynamic", "rerun"}},
		{name: "apiKeyEnv blank", key: "apiKeyEnv", value: `""`, path: "config.providers.magpie.apiKeyEnv", parts: []string{"environment", "empty", "rerun"}},
		{name: "apiKeyEnv bad name", key: "apiKeyEnv", value: `"BAD-NAME"`, path: "config.providers.magpie.apiKeyEnv", parts: []string{"environment", "rerun"}},
		{name: "apiKey int", key: "apiKey", value: "123", path: "config.providers.magpie.apiKey", parts: []string{"apiKey", "!!js", "rerun"}},
		{name: "apiKey mapping", key: "apiKey", value: "{value: x}", path: "config.providers.magpie.apiKey", parts: []string{"apiKey", "!!js", "rerun"}},
		{name: "apiKey sequence", key: "apiKey", value: "[x]", path: "config.providers.magpie.apiKey", parts: []string{"apiKey", "!!js", "rerun"}},
		{name: "apiKey empty", key: "apiKey", value: `""`, path: "config.providers.magpie.apiKey", parts: []string{"apiKey", "!!js", "rerun"}},
		{name: "headers scalar", key: "headers", value: "plain", path: "config.providers.magpie.headers", parts: []string{"mapping", "rerun"}},
		{name: "headers null", key: "headers", value: "null", path: "config.providers.magpie.headers", parts: []string{"mapping", "null", "rerun"}},
		{name: "headers collection value", key: "headers", value: "{X-Test: [one]}", path: "config.providers.magpie.headers.X-Test", parts: []string{"header", "scalar", "!!js", "rerun"}},
		{name: "headers mapping value", key: "headers", value: "{X-Test: {nested: value}}", path: "config.providers.magpie.headers.X-Test", parts: []string{"header", "scalar", "mapping", "rerun"}},
		{name: "headers duplicate case", key: "headers", value: "{Authorization: 'Bearer a', authorization: 'Bearer b'}", path: "config.providers.magpie.headers", parts: []string{"duplicate", "Authorization", "authorization", "rerun"}},
		{name: "env headers scalar", key: "env_http_headers", value: "plain", path: "config.providers.magpie.env_http_headers", parts: []string{"mapping", "rerun"}},
		{name: "env headers js", key: "env_http_headers", value: "{X-Test: !!js 'KEY'}", path: "config.providers.magpie.env_http_headers.X-Test", parts: []string{"environment", "dynamic", "rerun"}},
		{name: "env headers bad name", key: "env_http_headers", value: "{X-Test: BAD-NAME}", path: "config.providers.magpie.env_http_headers.X-Test", parts: []string{"environment", "variable", "rerun"}},
		{name: "env headers collection", key: "env_http_headers", value: "{X-Test: [KEY]}", path: "config.providers.magpie.env_http_headers.X-Test", parts: []string{"environment", "string", "sequence", "rerun"}},
		{name: "env headers duplicate case", key: "env_http_headers", value: "{X-Test: KEY_ONE, x-test: KEY_TWO}", path: "config.providers.magpie.env_http_headers", parts: []string{"duplicate", "X-Test", "x-test", "rerun"}},
	}
	for _, tc := range cases {
		for _, style := range []string{"block", "flow"} {
			t.Run(tc.name+"/"+style, func(t *testing.T) {
				profileText := dshProviderFieldsProfile(style, [][2]string{{tc.key, tc.value}})
				lineNeedle := tc.key + ":"
				if tc.key == "headers" || tc.key == "env_http_headers" {
					lineNeedle = tc.key + ":"
				}
				parts := append([]string{tc.path}, tc.parts...)
				runDSHRefusalCase(t, profileText, lineNeedle, parts)
			})
		}
	}
}

func TestDSHProviderHeadersApiKeySupportedBlockAndFlow(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		t.Run(style, func(t *testing.T) {
			overrides := [][2]string{
				{"baseURL", testServer.URL},
				{"apiKey", "!!js 'process.env.OLD_KEY'"},
				{"headers", "{Authorization: 'Bearer token', X-Custom: !!js 'process.env.CUSTOM'}"},
				{"env_http_headers", "{X-Env: ENV_VAR_NAME}"},
				{"retryPolicy", "{mode: normal, maxRetries: 5}"},
			}
			profileText := dshProviderFieldsProfile(style, overrides)
			home, profilePath, _ := setupDSHRefusalFixture(t, profileText)
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if strings.Contains(stderr, "refusing") {
				t.Fatalf("supported provider fields refused: %s", stderr)
			}
			rendered := readFile(t, profilePath)
			for _, preserved := range []string{"X-Custom", "ENV_VAR_NAME", "process.env.CUSTOM", "retryPolicy", "apiKey: !!js 'process.env.OLD_KEY'"} {
				if !strings.Contains(rendered, preserved) {
					t.Errorf("supported provider field %q lost:\n%s", preserved, rendered)
				}
			}
			entries := yamlEntries(t, profilePath)
			apiKeyValue := valueAt(t, entries["llm-pi-ai"], "config.providers.magpie.apiKey")
			if expr, ok := apiKeyValue.(JsExpr); !ok || string(expr) != "process.env.OLD_KEY" {
				t.Errorf("apiKey scalar !!js expression = %#v, want JsExpr(process.env.OLD_KEY)", apiKeyValue)
			}
			afterFirst := takeSnapshot(t, filepath.Join(home, ".dsh"))
			secondStderr, secondCode := renderConfigStderr(t, testServer.URL)
			if secondCode != 0 {
				t.Fatalf("second exit code %d: %s", secondCode, secondStderr)
			}
			if afterSecond := takeSnapshot(t, filepath.Join(home, ".dsh")); !reflect.DeepEqual(afterFirst, afterSecond) {
				t.Fatal("supported provider fields render is not idempotent")
			}
		})
	}
}

func TestDSHModelEntryTypesRefusedBlockAndFlow(t *testing.T) {
	cases := []struct {
		name         string
		flowItems    string
		blockItems   string
		lineNeedle   string
		blockLine    string
		expectedPath string
		parts        []string
	}{
		{name: "empty mapping", flowItems: "{}", blockItems: "          - {}\n", blockLine: "- {}", expectedPath: "models[0]", parts: []string{"id", "mapping", "rerun"}},
		{name: "missing id", flowItems: "{label: keep}", blockItems: "          - label: keep\n", blockLine: "- label: keep", expectedPath: "models[0]", parts: []string{"id", "mapping", "rerun"}},
		{name: "nested-only id", flowItems: "{config: {id: user/nested}}", blockItems: "          - config:\n              id: user/nested\n", blockLine: "- config:", expectedPath: "models[0]", parts: []string{"id", "direct", "rerun"}},
		{name: "non-string id", flowItems: "{id: 123}", blockItems: "          - id: 123\n", blockLine: "- id: 123", expectedPath: "models[0].id", parts: []string{"string", "scalar", "rerun"}},
		{name: "blank id", flowItems: `{id: ""}`, blockItems: "          - id: \"\"\n", blockLine: "- id:", expectedPath: "models[0].id", parts: []string{"string", "empty", "rerun"}},
		{name: "whitespace id", flowItems: `{id: " user/x "}`, blockItems: "          - id: \" user/x \"\n", blockLine: "- id:", expectedPath: "models[0].id", parts: []string{"string", "whitespace", "rerun"}},
		{name: "dynamic id", flowItems: "{id: !!js 'user/x'}", blockItems: "          - id: !!js 'user/x'\n", blockLine: "- id:", expectedPath: "models[0].id", parts: []string{"string", "dynamic", "rerun"}},
		{name: "null id", flowItems: "{id: null}", blockItems: "          - id: null\n", blockLine: "- id: null", expectedPath: "models[0].id", parts: []string{"string", "null", "rerun"}},
		{name: "sub-list", flowItems: "[user/keep]", blockItems: "          - [user/keep]\n", blockLine: "- [user/keep]", expectedPath: "models[0]", parts: []string{"string", "mapping", "sequence", "rerun"}},
		{name: "non-string scalar", flowItems: "123", blockItems: "          - 123\n", blockLine: "- 123", expectedPath: "models[0]", parts: []string{"string", "mapping", "scalar", "rerun"}},
		{name: "bool scalar", flowItems: "true", blockItems: "          - true\n", blockLine: "- true", expectedPath: "models[0]", parts: []string{"string", "mapping", "scalar", "rerun"}},
		{name: "null item", flowItems: "null", blockItems: "          - null\n", blockLine: "- null", expectedPath: "models[0]", parts: []string{"string", "mapping", "null", "rerun"}},
		{name: "empty string", flowItems: `""`, blockItems: "          - \"\"\n", blockLine: "-", expectedPath: "models[0]", parts: []string{"string", "empty", "rerun"}},
		{name: "unknown tag", flowItems: "!custom user/keep", blockItems: "          - !custom user/keep\n", blockLine: "!custom user/keep", expectedPath: "models[0]", parts: []string{"string", "rerun"}},
	}
	for _, tc := range cases {
		for _, style := range []string{"flow", "block"} {
			t.Run(tc.name+"/"+style, func(t *testing.T) {
				profileText := dshModelsListProfile(style, tc.flowItems, tc.blockItems)
				lineNeedle := "models:"
				if style == "block" {
					lineNeedle = strings.Split(strings.TrimSuffix(tc.blockItems, "\n"), "\n")[0]
				}
				parts := append([]string{tc.expectedPath}, tc.parts...)
				runDSHRefusalCase(t, profileText, lineNeedle, parts)
			})
		}
	}
}

func TestDSHModelMetadataTypesRefusedBlockAndFlow(t *testing.T) {
	numericBad := []struct {
		name string
		raw  string
		kind string
	}{
		{name: "negative", raw: "-1", kind: "negative"},
		{name: "quoted", raw: `"4096"`, kind: "scalar"},
		{name: "float", raw: "1.5", kind: "float"},
		{name: "bool", raw: "true", kind: "scalar"},
		{name: "null", raw: "null", kind: "null"},
		{name: "sequence", raw: "[1]", kind: "sequence"},
		{name: "mapping", raw: "{value: 1}", kind: "mapping"},
		{name: "js", raw: "!!js '1'", kind: "dynamic"},
	}
	for _, field := range []string{"contextWindow", "maxTokens"} {
		for _, bad := range numericBad {
			for _, style := range []string{"flow", "block"} {
				t.Run(field+"/"+bad.name+"/"+style, func(t *testing.T) {
					flowItems := "{id: user/keep, " + field + ": " + bad.raw + "}"
					blockItems := "          - id: user/keep\n            " + field + ": " + bad.raw + "\n"
					profileText := dshModelsListProfile(style, flowItems, blockItems)
					lineNeedle := field + ":"
					runDSHRefusalCase(t, profileText, lineNeedle, []string{
						"config.providers.magpie.models[0]." + field, "integer", bad.kind, "rerun",
					})
				})
			}
		}
	}
	inputCases := []struct {
		name       string
		raw        string
		kind       string
		pathSuffix string
		lineSuffix string
	}{
		{name: "scalar", raw: "text", kind: "scalar", pathSuffix: ".input"},
		{name: "mapping", raw: "{value: text}", kind: "mapping", pathSuffix: ".input"},
		{name: "item int", raw: "[1]", kind: "scalar", pathSuffix: ".input[0]", lineSuffix: "input:"},
		{name: "item bool", raw: "[true]", kind: "scalar", pathSuffix: ".input[0]"},
		{name: "item null", raw: "[null]", kind: "null", pathSuffix: ".input[0]"},
		{name: "item mapping", raw: "[{a: b}]", kind: "mapping", pathSuffix: ".input[0]"},
		{name: "item empty", raw: `[""]`, kind: "empty", pathSuffix: ".input[0]"},
		{name: "item js", raw: "[!!js 'x']", kind: "dynamic", pathSuffix: ".input[0]"},
	}
	for _, tc := range inputCases {
		for _, style := range []string{"flow", "block"} {
			t.Run("input/"+tc.name+"/"+style, func(t *testing.T) {
				flowItems := "{id: user/keep, input: " + tc.raw + "}"
				blockItems := "          - id: user/keep\n            input: " + tc.raw + "\n"
				profileText := dshModelsListProfile(style, flowItems, blockItems)
				lineNeedle := "input:"
				runDSHRefusalCase(t, profileText, lineNeedle, []string{
					"config.providers.magpie.models[0]" + tc.pathSuffix, "string", tc.kind, "rerun",
				})
			})
		}
	}
}

func TestDSHModelMetadataTypesSupportedBlockAndFlow(t *testing.T) {
	for _, style := range []string{"flow", "block"} {
		t.Run(style, func(t *testing.T) {
			flowItems := "{id: user/keep, contextWindow: 0, maxTokens: 0, input: []}, {id: user/other, contextWindow: 128000, maxTokens: 8192, input: ['text', \"image\"], customLabel: keep}, 'user/quoted'"
			blockItems := "          - id: user/keep\n            contextWindow: 0\n            maxTokens: 0\n            input: []\n          - id: user/other\n            contextWindow: 128000\n            maxTokens: 8192\n            input:\n              - text\n              - image\n            customLabel: keep\n          - 'user/quoted'\n"
			profileText := dshModelsListProfile(style, flowItems, blockItems)
			home, profilePath, _ := setupDSHRefusalFixture(t, profileText)
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if strings.Contains(stderr, "refusing") {
				t.Fatalf("supported model metadata refused: %s", stderr)
			}
			entries := yamlEntries(t, profilePath)
			models, _ := valueAt(t, entries["llm-pi-ai"], "config.providers.magpie.models").([]any)
			zero := findModelMap(t, models, "user/keep")
			if zero == nil {
				t.Fatalf("zero metadata model missing:\n%s", readFile(t, profilePath))
			}
			requireNumber(t, zero, "contextWindow", 0, "zero contextWindow")
			requireNumber(t, zero, "maxTokens", 0, "zero maxTokens")
			if input, ok := zero.Get("input"); !ok {
				t.Fatal("empty input list was dropped")
			} else if list, ok := input.([]any); !ok || len(list) != 0 {
				t.Fatalf("empty input list = %#v", input)
			}
			other := findModelMap(t, models, "user/other")
			if other == nil {
				t.Fatalf("metadata model missing:\n%s", readFile(t, profilePath))
			}
			requireNumber(t, other, "contextWindow", 128000, "contextWindow")
			requireNumber(t, other, "maxTokens", 8192, "maxTokens")
			input, _ := valueAt(t, other, "input").([]any)
			if len(input) != 2 || input[0] != "text" || input[1] != "image" {
				t.Fatalf("input list = %#v", input)
			}
			requireString(t, other, "customLabel", "keep", "custom label")
			afterFirst := takeSnapshot(t, filepath.Join(home, ".dsh"))
			secondStderr, secondCode := renderConfigStderr(t, testServer.URL)
			if secondCode != 0 {
				t.Fatalf("second exit code %d: %s", secondCode, secondStderr)
			}
			if afterSecond := takeSnapshot(t, filepath.Join(home, ".dsh")); !reflect.DeepEqual(afterFirst, afterSecond) {
				t.Fatal("supported model metadata render is not idempotent")
			}
		})
	}
}

func TestDSHModelDuplicateIDsReportIndicesBlockAndFlow(t *testing.T) {
	cases := []struct {
		name        string
		flowItems   string
		blockItems  string
		blockNeedle string
		blockNth    int
	}{
		{name: "string and string", flowItems: "'user/dup', 'user/dup'", blockItems: "          - 'user/dup'\n          - 'user/dup'\n", blockNeedle: "- 'user/dup'", blockNth: 2},
		{name: "string and mapping", flowItems: "'user/dup', {id: user/dup, label: keep}", blockItems: "          - 'user/dup'\n          - id: user/dup\n            label: keep\n", blockNeedle: "- id: user/dup", blockNth: 1},
		{name: "mapping and mapping", flowItems: "{id: user/dup, label: one}, {id: user/dup, label: two}", blockItems: "          - id: user/dup\n            label: one\n          - id: user/dup\n            label: two\n", blockNeedle: "- id: user/dup", blockNth: 2},
	}
	for _, tc := range cases {
		for _, style := range []string{"flow", "block"} {
			t.Run(tc.name+"/"+style, func(t *testing.T) {
				profileText := dshModelsListProfile(style, tc.flowItems, tc.blockItems)
				lineNeedle := "models:"
				if style == "block" {
					lineNeedle = tc.blockNeedle
				}
				line := lineOfText(t, profileText, lineNeedle)
				if style == "block" {
					line = lineOfNthText(t, profileText, tc.blockNeedle, tc.blockNth)
				}
				home, profilePath, before := setupDSHRefusalFixture(t, profileText)
				stderr, code := renderConfigStderr(t, testServer.URL)
				if code != 0 {
					t.Fatalf("exit code %d: %s", code, stderr)
				}
				assertDSHRefusalUnchanged(t, home, stderr, profilePath, line, []string{
					"config.providers.magpie.models[1]", "duplicate", "user/dup", "indices 0 and 1", "remove or rename", "rerun",
				})
				assertDSHSnapshotUnchanged(t, home, before)
				assertOtherToolsRendered(t, home)
			})
		}
	}
}

func dshDefaultProviderProfile(style, raw string) string {
	if style == "flow" {
		return `- id: agent-default-model
  name: "@deepseek-ai/dsh-agent-default-model"
  config: {provider: ` + raw + `, model: old-default}
`
	}
	return `- id: agent-default-model
  name: "@deepseek-ai/dsh-agent-default-model"
  config:
    provider: ` + raw + `
    model: old-default
`
}

func dshDefaultModelProfile(style, raw string) string {
	if style == "flow" {
		return `- id: agent-default-model
  name: "@deepseek-ai/dsh-agent-default-model"
  config: {provider: magpie, model: ` + raw + `}
`
	}
	return `- id: agent-default-model
  name: "@deepseek-ai/dsh-agent-default-model"
  config:
    provider: magpie
    model: ` + raw + `
`
}

func TestDSHDefaultModelTypesRefusedBlockAndFlow(t *testing.T) {
	type testCase struct {
		name       string
		block      string
		flow       string
		lineNeedle string
		path       string
		parts      []string
	}
	makeCase := func(name, block, flow, lineNeedle, path string, parts ...string) testCase {
		return testCase{name: name, block: block, flow: flow, lineNeedle: lineNeedle, path: path, parts: parts}
	}
	cases := []testCase{
		makeCase("missing config",
			"- id: agent-default-model\n  name: \"@deepseek-ai/dsh-agent-default-model\"\n",
			"- id: agent-default-model\n  name: \"@deepseek-ai/dsh-agent-default-model\"\n",
			"- id: agent-default-model", "id=agent-default-model.config", "config", "provider", "rerun"),
		makeCase("empty config mapping",
			"- id: agent-default-model\n  name: \"@deepseek-ai/dsh-agent-default-model\"\n  config: {}\n",
			"- id: agent-default-model\n  name: \"@deepseek-ai/dsh-agent-default-model\"\n  config: {}\n",
			"config:", "id=agent-default-model.config", "provider", "missing", "rerun"),
		makeCase("null config",
			"- id: agent-default-model\n  name: \"@deepseek-ai/dsh-agent-default-model\"\n  config: null\n",
			"- id: agent-default-model\n  name: \"@deepseek-ai/dsh-agent-default-model\"\n  config: null\n",
			"config:", "id=agent-default-model.config", "config", "null", "rerun"),
		makeCase("config scalar",
			"- id: agent-default-model\n  name: \"@deepseek-ai/dsh-agent-default-model\"\n  config: plain\n",
			"- id: agent-default-model\n  name: \"@deepseek-ai/dsh-agent-default-model\"\n  config: plain\n",
			"config:", "id=agent-default-model.config", "mapping", "scalar", "rerun"),
		makeCase("config sequence",
			"- id: agent-default-model\n  name: \"@deepseek-ai/dsh-agent-default-model\"\n  config: [one]\n",
			"- id: agent-default-model\n  name: \"@deepseek-ai/dsh-agent-default-model\"\n  config: [one]\n",
			"config:", "id=agent-default-model.config", "mapping", "sequence", "rerun"),
		makeCase("missing provider",
			"- id: agent-default-model\n  name: \"@deepseek-ai/dsh-agent-default-model\"\n  config:\n    model: old-default\n",
			"- id: agent-default-model\n  name: \"@deepseek-ai/dsh-agent-default-model\"\n  config: {model: old-default}\n",
			"config", "id=agent-default-model.config.provider", "provider", "missing", "rerun"),
		makeCase("provider null",
			dshDefaultProviderProfile("block", "null"),
			dshDefaultProviderProfile("flow", "null"),
			"provider:", "id=agent-default-model.config.provider", "string", "null", "rerun"),
		makeCase("provider bool",
			dshDefaultProviderProfile("block", "true"),
			dshDefaultProviderProfile("flow", "true"),
			"provider:", "id=agent-default-model.config.provider", "string", "scalar", "rerun"),
		makeCase("provider int",
			dshDefaultProviderProfile("block", "123"),
			dshDefaultProviderProfile("flow", "123"),
			"provider:", "id=agent-default-model.config.provider", "string", "scalar", "rerun"),
		makeCase("provider mapping",
			dshDefaultProviderProfile("block", "{name: magpie}"),
			dshDefaultProviderProfile("flow", "{name: magpie}"),
			"provider:", "id=agent-default-model.config.provider", "string", "mapping", "rerun"),
		makeCase("provider sequence",
			dshDefaultProviderProfile("block", "[magpie]"),
			dshDefaultProviderProfile("flow", "[magpie]"),
			"provider:", "id=agent-default-model.config.provider", "string", "sequence", "rerun"),
		makeCase("provider js",
			dshDefaultProviderProfile("block", "!!js 'provider'"),
			dshDefaultProviderProfile("flow", "!!js 'provider'"),
			"provider:", "id=agent-default-model.config.provider", "string", "dynamic", "rerun"),
		makeCase("provider empty",
			dshDefaultProviderProfile("block", `""`),
			dshDefaultProviderProfile("flow", `""`),
			"provider:", "id=agent-default-model.config.provider", "string", "empty", "rerun"),
		makeCase("provider whitespace",
			dshDefaultProviderProfile("block", `" magpie "`),
			dshDefaultProviderProfile("flow", `" magpie "`),
			"provider:", "id=agent-default-model.config.provider", "string", "whitespace", "rerun"),
		makeCase("model null",
			dshDefaultModelProfile("block", "null"),
			dshDefaultModelProfile("flow", "null"),
			"model:", "id=agent-default-model.config.model", "string", "null", "rerun"),
		makeCase("model bool",
			dshDefaultModelProfile("block", "true"),
			dshDefaultModelProfile("flow", "true"),
			"model:", "id=agent-default-model.config.model", "string", "scalar", "rerun"),
		makeCase("model int",
			dshDefaultModelProfile("block", "123"),
			dshDefaultModelProfile("flow", "123"),
			"model:", "id=agent-default-model.config.model", "string", "scalar", "rerun"),
		makeCase("model mapping",
			dshDefaultModelProfile("block", "{name: old-default}"),
			dshDefaultModelProfile("flow", "{name: old-default}"),
			"model:", "id=agent-default-model.config.model", "string", "mapping", "rerun"),
		makeCase("model sequence",
			dshDefaultModelProfile("block", "[old-default]"),
			dshDefaultModelProfile("flow", "[old-default]"),
			"model:", "id=agent-default-model.config.model", "string", "sequence", "rerun"),
		makeCase("model js",
			dshDefaultModelProfile("block", "!!js 'model'"),
			dshDefaultModelProfile("flow", "!!js 'model'"),
			"model:", "id=agent-default-model.config.model", "string", "dynamic", "rerun"),
		makeCase("model empty",
			dshDefaultModelProfile("block", `""`),
			dshDefaultModelProfile("flow", `""`),
			"model:", "id=agent-default-model.config.model", "string", "empty", "rerun"),
		makeCase("model whitespace",
			dshDefaultModelProfile("block", `" model "`),
			dshDefaultModelProfile("flow", `" model "`),
			"model:", "id=agent-default-model.config.model", "string", "whitespace", "rerun"),
	}
	for _, tc := range cases {
		for _, style := range []string{"block", "flow"} {
			t.Run(tc.name+"/"+style, func(t *testing.T) {
				profileText := tc.flow
				if style == "block" {
					profileText = tc.block
				}
				parts := append([]string{tc.path}, tc.parts...)
				runDSHRefusalCase(t, profileText, tc.lineNeedle, parts)
			})
		}
	}
}

func TestDSHDefaultModelTypesSupportedBlockAndFlow(t *testing.T) {
	t.Run("existing magpie updates and keeps custom fields", func(t *testing.T) {
		profileText := `- id: agent-default-model
  name: "@deepseek-ai/dsh-agent-default-model"
  config:
    provider: magpie
    model: old-default
    custom:
      model: keep-nested
`
		home, profilePath, _ := setupDSHRefusalFixture(t, profileText)
		stderr, code := renderConfigStderr(t, testServer.URL)
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		if strings.Contains(stderr, "refusing") {
			t.Fatalf("supported default entry refused: %s", stderr)
		}
		entries := yamlEntries(t, profilePath)
		requireString(t, entries["agent-default-model"], "config.provider", "magpie", "provider preserved")
		requireString(t, entries["agent-default-model"], "config.model", testDefault, "model updated")
		requireString(t, entries["agent-default-model"], "config.custom.model", "keep-nested", "nested custom model preserved")
		afterFirst := takeSnapshot(t, filepath.Join(home, ".dsh"))
		secondStderr, secondCode := renderConfigStderr(t, testServer.URL)
		if secondCode != 0 {
			t.Fatalf("second exit code %d: %s", secondCode, secondStderr)
		}
		if afterSecond := takeSnapshot(t, filepath.Join(home, ".dsh")); !reflect.DeepEqual(afterFirst, afterSecond) {
			t.Fatal("supported default entry render is not idempotent")
		}
	})
	for _, style := range []string{"block", "flow"} {
		t.Run("missing model filled/"+style, func(t *testing.T) {
			var profileText string
			if style == "flow" {
				profileText = `- id: agent-default-model
  name: "@deepseek-ai/dsh-agent-default-model"
  config:
    provider: magpie
    custom: keep
`
			} else {
				profileText = `- id: agent-default-model
  name: "@deepseek-ai/dsh-agent-default-model"
  config:
    provider: magpie
    custom: keep
`
			}
			home, profilePath, _ := setupDSHRefusalFixture(t, profileText)
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if strings.Contains(stderr, "refusing") {
				t.Fatalf("default entry without model refused: %s", stderr)
			}
			entries := yamlEntries(t, profilePath)
			requireString(t, entries["agent-default-model"], "config.model", testDefault, "model filled")
			requireString(t, entries["agent-default-model"], "config.custom", "keep", "custom preserved")
			afterFirst := takeSnapshot(t, filepath.Join(home, ".dsh"))
			secondStderr, secondCode := renderConfigStderr(t, testServer.URL)
			if secondCode != 0 {
				t.Fatalf("second exit code %d: %s", secondCode, secondStderr)
			}
			if afterSecond := takeSnapshot(t, filepath.Join(home, ".dsh")); !reflect.DeepEqual(afterFirst, afterSecond) {
				t.Fatal("default entry without model render is not idempotent")
			}
		})
		t.Run("other provider preserved/"+style, func(t *testing.T) {
			profileText := dshDefaultProviderProfile(style, "other")
			profileText = strings.Replace(profileText, "model: old-default", "model: keep-other", 1)
			_, profilePath, _ := setupDSHRefusalFixture(t, profileText)
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if strings.Contains(stderr, "refusing") {
				t.Fatalf("other default provider refused: %s", stderr)
			}
			entries := yamlEntries(t, profilePath)
			requireString(t, entries["agent-default-model"], "config.provider", "other", "other provider preserved")
			requireString(t, entries["agent-default-model"], "config.model", "keep-other", "other model preserved")
		})
		t.Run("missing default entry created/"+style, func(t *testing.T) {
			profileText := dshProviderFieldsProfile(style, nil)
			// Drop the default entry from the generated profile.
			cut := strings.Index(profileText, "- id: agent-default-model")
			if cut < 0 {
				t.Fatalf("generated profile missing default entry:\n%s", profileText)
			}
			profileText = profileText[:cut]
			home, profilePath, _ := setupDSHRefusalFixture(t, profileText)
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if strings.Contains(stderr, "refusing") {
				t.Fatalf("missing default entry refused: %s", stderr)
			}
			entries := yamlEntries(t, profilePath)
			if entries["agent-default-model"] == nil {
				t.Fatalf("default entry was not created:\n%s", readFile(t, profilePath))
			}
			requireString(t, entries["agent-default-model"], "config.provider", "magpie", "created provider")
			requireString(t, entries["agent-default-model"], "config.model", testDefault, "created model")
			afterFirst := takeSnapshot(t, filepath.Join(home, ".dsh"))
			secondStderr, secondCode := renderConfigStderr(t, testServer.URL)
			if secondCode != 0 {
				t.Fatalf("second exit code %d: %s", secondCode, secondStderr)
			}
			if afterSecond := takeSnapshot(t, filepath.Join(home, ".dsh")); !reflect.DeepEqual(afterFirst, afterSecond) {
				t.Fatal("created default entry render is not idempotent")
			}
		})
	}
}

func dshMCPProfileWithFields(style string, fields [][2]string) string {
	var blockFields, flowFields strings.Builder
	for _, field := range fields {
		fmt.Fprintf(&blockFields, "        %s: %s\n", field[0], field[1])
		if flowFields.Len() > 0 {
			flowFields.WriteString(", ")
		}
		fmt.Fprintf(&flowFields, "%s: %s", field[0], field[1])
	}
	if style == "flow" {
		return dshBaseProfileWith("- insert:\n    - {id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', config: {serverName: magpie-web-search, " + flowFields.String() + "}}\n")
	}
	return dshBaseProfileWith("- insert:\n    - id: mcp-magpie-web-search\n      name: '@deepseek-ai/dsh-mcp-client'\n      config:\n        serverName: magpie-web-search\n" + blockFields.String())
}

func dshMCPProfileConfigRaw(style, raw string) string {
	if style == "flow" {
		return dshBaseProfileWith("- insert:\n    - {id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', config: " + raw + "}\n")
	}
	return dshBaseProfileWith("- insert:\n    - id: mcp-magpie-web-search\n      name: '@deepseek-ai/dsh-mcp-client'\n      config: " + raw + "\n")
}

func TestDSHMCPConfigTypesRefusedBlockAndFlow(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		for _, tc := range []struct {
			name string
			raw  string
			kind string
		}{
			{"null", "null", "null"},
			{"scalar", "plain", "scalar"},
			{"sequence", "[one]", "sequence"},
			{"bool", "true", "scalar"},
		} {
			t.Run("config/"+tc.name+"/"+style, func(t *testing.T) {
				profileText := dshMCPProfileConfigRaw(style, tc.raw)
				line := lineOfNthText(t, profileText, "config:", 3)
				runDSHRefusalCaseAtLine(t, profileText, line, []string{
					"insert[id=mcp-magpie-web-search].config", "mapping", tc.kind, "rerun",
				})
			})
		}
		for _, tc := range []struct {
			name string
			raw  string
			kind string
		}{
			{"null", "null", "null"},
			{"scalar", "plain", "scalar"},
			{"sequence", "[one]", "sequence"},
		} {
			t.Run("ordinary config shape/"+tc.name+"/"+style, func(t *testing.T) {
				var profileText string
				if style == "flow" {
					profileText = dshBaseProfileWith("- insert:\n    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', config: " + tc.raw + "}\n")
				} else {
					profileText = dshBaseProfileWith("- insert:\n    - id: user-tool\n      name: '@deepseek-ai/dsh-mcp-client'\n      config: " + tc.raw + "\n")
				}
				line := lineOfNthText(t, profileText, "config:", 3)
				runDSHRefusalCaseAtLine(t, profileText, line, []string{
					"[2].insert[0].config", "mapping", tc.kind, "rerun",
				})
			})
		}
		for _, tc := range []struct {
			name string
			raw  string
			kind string
		}{
			{"null", "null", "null"},
			{"bool", "true", "scalar"},
			{"int", "123", "scalar"},
			{"mapping", "{value: x}", "mapping"},
			{"sequence", "[x]", "sequence"},
			{"js", "!!js 'url'", "dynamic"},
			{"empty", `""`, "empty"},
			{"whitespace", `" https://x "`, "whitespace"},
		} {
			for _, field := range []string{"url", "transport"} {
				t.Run(field+"/"+tc.name+"/"+style, func(t *testing.T) {
					fields := [][2]string{{"url", "https://old.example/mcp/magpie/web-search"}, {"transport", "streamable-http"}}
					replaced := false
					for index := range fields {
						if fields[index][0] == field {
							fields[index][1] = tc.raw
							replaced = true
						}
					}
					if !replaced {
						t.Fatal("unknown field")
					}
					profileText := dshMCPProfileWithFields(style, fields)
					runDSHRefusalCase(t, profileText, field+":", []string{
						"insert[id=mcp-magpie-web-search].config." + field, "string", tc.kind, "rerun",
					})
				})
			}
		}
		for _, tc := range []struct {
			name string
			raw  string
			kind string
		}{
			{"string false", `"false"`, "scalar"},
			{"string true", `"true"`, "scalar"},
			{"number zero", "0", "scalar"},
			{"number one", "1", "scalar"},
			{"null", "null", "null"},
			{"mapping", "{value: true}", "mapping"},
			{"sequence", "[true]", "sequence"},
			{"js", "!!js 'false'", "dynamic"},
			{"empty", `""`, "empty"},
		} {
			t.Run("failOnStartupError/"+tc.name+"/"+style, func(t *testing.T) {
				profileText := dshMCPProfileWithFields(style, [][2]string{
					{"url", "https://old.example/mcp/magpie/web-search"},
					{"transport", "streamable-http"},
					{"failOnStartupError", tc.raw},
				})
				runDSHRefusalCase(t, profileText, "failOnStartupError:", []string{
					"insert[id=mcp-magpie-web-search].config.failOnStartupError", "boolean", tc.kind, "rerun",
				})
			})
		}
		for _, tc := range []struct {
			name string
			raw  string
			kind string
		}{
			{"null", "null", "null"},
			{"int", "123", "scalar"},
			{"bool", "true", "scalar"},
			{"mapping", "{name: ENV}", "mapping"},
			{"sequence", "[ENV]", "sequence"},
			{"js", "!!js 'SECRET_ENV_VALUE'", "dynamic"},
			{"empty", `""`, "empty"},
			{"blank", `"   "`, "blank"},
			{"whitespace", `" OLD_MCP_KEY "`, "whitespace"},
			{"invalid leading digit", `"1BAD"`, "scalar"},
			{"invalid hyphen", `"BAD-NAME"`, "scalar"},
		} {
			t.Run("apiKeyEnv/"+tc.name+"/"+style, func(t *testing.T) {
				profileText := dshMCPProfileWithFields(style, [][2]string{
					{"url", "https://old.example/mcp/magpie/web-search"},
					{"transport", "streamable-http"},
					{"apiKeyEnv", tc.raw},
				})
				home, profilePath, before := setupDSHRefusalFixture(t, profileText)
				stderr, code := renderConfigStderr(t, testServer.URL)
				if code != 0 {
					t.Fatalf("exit code %d: %s", code, stderr)
				}
				line := lineOfNthText(t, profileText, "apiKeyEnv:", 2)
				assertDSHRefusalUnchanged(t, home, stderr, profilePath, line, []string{
					"insert[id=mcp-magpie-web-search].config.apiKeyEnv", "environment", "variable", "name", "rerun",
				})
				if strings.Contains(stderr, "SECRET_ENV_VALUE") {
					t.Errorf("warning printed apiKeyEnv expression value: %s", stderr)
				}
				assertDSHSnapshotUnchanged(t, home, before)
				assertOtherToolsRendered(t, home)
			})
		}
		for _, tc := range []struct {
			name string
			raw  string
			kind string
		}{
			{"null", "null", "null"},
			{"scalar", "plain", "scalar"},
			{"sequence", "[one]", "sequence"},
			{"bool", "true", "scalar"},
			{"int", "123", "scalar"},
			{"js", "!!js 'headers'", "dynamic"},
		} {
			t.Run("headers shape/"+tc.name+"/"+style, func(t *testing.T) {
				profileText := dshMCPProfileWithFields(style, [][2]string{
					{"url", "https://old.example/mcp/magpie/web-search"},
					{"transport", "streamable-http"},
					{"headers", tc.raw},
				})
				runDSHRefusalCase(t, profileText, "headers:", []string{
					"insert[id=mcp-magpie-web-search].config.headers", "mapping", tc.kind, "rerun",
				})
			})
		}
		t.Run("headers duplicate case/"+style, func(t *testing.T) {
			profileText := dshMCPProfileWithFields(style, [][2]string{
				{"url", "https://old.example/mcp/magpie/web-search"},
				{"transport", "streamable-http"},
				{"headers", "{X-Test: one, x-test: two}"},
			})
			runDSHRefusalCase(t, profileText, "x-test:", []string{
				"insert[id=mcp-magpie-web-search].config.headers", "duplicate", "x-test", "X-Test", "ignoring case", "rerun",
			})
		})
		t.Run("headers non-string key/"+style, func(t *testing.T) {
			profileText := dshMCPProfileWithFields(style, [][2]string{
				{"url", "https://old.example/mcp/magpie/web-search"},
				{"transport", "streamable-http"},
				{"headers", "{1: value}"},
			})
			runDSHRefusalCase(t, profileText, "headers:", []string{
				"insert[id=mcp-magpie-web-search].config.headers", "header name", "string", "rerun",
			})
		})
		for _, tc := range []struct {
			name string
			raw  string
			kind string
		}{
			{"null", "null", "null"},
			{"bool", "true", "scalar"},
			{"int", "123", "scalar"},
			{"mapping", "{value: x}", "mapping"},
			{"sequence", "[a, b]", "sequence"},
			{"empty", `""`, "empty"},
			{"whitespace", `" token "`, "whitespace"},
		} {
			t.Run("headers value/"+tc.name+"/"+style, func(t *testing.T) {
				profileText := dshMCPProfileWithFields(style, [][2]string{
					{"url", "https://old.example/mcp/magpie/web-search"},
					{"transport", "streamable-http"},
					{"headers", "{X-Test: " + tc.raw + "}"},
				})
				runDSHRefusalCase(t, profileText, "X-Test:", []string{
					"insert[id=mcp-magpie-web-search].config.headers.X-Test", "scalar", tc.kind, "rerun",
				})
			})
		}
	}
}

func TestDSHMCPConfigHeadersSupportedBlockAndFlow(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		t.Run("fields preserved/"+style, func(t *testing.T) {
			profileText := dshMCPProfileWithFields(style, [][2]string{
				{"transport", `"streamable-http"`},
				{"url", `"` + testServer.URL + WebSearchPath + `"`},
				{"failOnStartupError", "true"},
				{"apiKeyEnv", "OLD_MCP_KEY"},
				{"headers", "{Authorization: 'Bearer old', X-Custom: keep-mcp, X-Expr: !!js 'process.env.MCP_CUSTOM'}"},
				{"timeoutMs", "1500"},
			})
			home, profilePath, _ := setupDSHRefusalFixture(t, profileText)
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if strings.Contains(stderr, "refusing") {
				t.Fatalf("supported MCP config refused: %s", stderr)
			}
			item := yamlInsertItems(t, profilePath)["magpie-web-search"]
			if item == nil {
				t.Fatalf("managed MCP item missing:\n%s", readFile(t, profilePath))
			}
			requireString(t, item, "id", "mcp-magpie-web-search", "id")
			requireString(t, item, "config.serverName", "magpie-web-search", "serverName")
			requireString(t, item, "config.transport", "streamable-http", "transport")
			requireString(t, item, "config.url", testServer.URL+WebSearchPath, "url updated")
			requireNumber(t, item, "config.timeoutMs", 1500, "custom config preserved")
			requireString(t, item, "config.apiKeyEnv", "OLD_MCP_KEY", "apiKeyEnv preserved")
			failValue, ok := getPath(item, "config.failOnStartupError")
			if !ok || failValue != false {
				t.Errorf("failOnStartupError = %#v, want false", failValue)
			}
			requireString(t, item, "config.headers.X-Custom", "keep-mcp", "custom header preserved")
			for _, key := range []string{"config.headers.Authorization", "config.headers.X-Expr"} {
				value, ok := getPath(item, key)
				if !ok {
					t.Fatalf("%s missing", key)
				}
				if _, ok := value.(JsExpr); !ok {
					t.Errorf("%s = %#v, want JsExpr", key, value)
				}
			}
			afterFirst := takeSnapshot(t, filepath.Join(home, ".dsh"))
			secondStderr, secondCode := renderConfigStderr(t, testServer.URL)
			if secondCode != 0 {
				t.Fatalf("second exit code %d: %s", secondCode, secondStderr)
			}
			if afterSecond := takeSnapshot(t, filepath.Join(home, ".dsh")); !reflect.DeepEqual(afterFirst, afterSecond) {
				t.Fatal("supported MCP config render is not idempotent")
			}
		})
		for _, missing := range []string{"absent", "empty mapping"} {
			t.Run("missing config "+missing+"/"+style, func(t *testing.T) {
				var profileText string
				if style == "flow" {
					profileText = dshBaseProfileWith("- insert:\n    - {id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client'}\n")
					if missing == "empty mapping" {
						profileText = dshBaseProfileWith("- insert:\n    - {id: mcp-magpie-web-search, name: '@deepseek-ai/dsh-mcp-client', config: {}}\n")
					}
				} else {
					profileText = dshBaseProfileWith("- insert:\n    - id: mcp-magpie-web-search\n      name: '@deepseek-ai/dsh-mcp-client'\n")
					if missing == "empty mapping" {
						profileText = dshBaseProfileWith("- insert:\n    - id: mcp-magpie-web-search\n      name: '@deepseek-ai/dsh-mcp-client'\n      config: {}\n")
					}
				}
				home, profilePath, _ := setupDSHRefusalFixture(t, profileText)
				stderr, code := renderConfigStderr(t, testServer.URL)
				if code != 0 {
					t.Fatalf("exit code %d: %s", code, stderr)
				}
				if strings.Contains(stderr, "refusing") {
					t.Fatalf("missing MCP config refused: %s", stderr)
				}
				item := yamlInsertItems(t, profilePath)["magpie-web-search"]
				if item == nil {
					t.Fatalf("managed MCP item missing:\n%s", readFile(t, profilePath))
				}
				requireString(t, item, "config.serverName", "magpie-web-search", "serverName filled")
				requireString(t, item, "config.url", testServer.URL+WebSearchPath, "url filled")
				afterFirst := takeSnapshot(t, filepath.Join(home, ".dsh"))
				secondStderr, secondCode := renderConfigStderr(t, testServer.URL)
				if secondCode != 0 {
					t.Fatalf("second exit code %d: %s", secondCode, secondStderr)
				}
				if afterSecond := takeSnapshot(t, filepath.Join(home, ".dsh")); !reflect.DeepEqual(afterFirst, afterSecond) {
					t.Fatal("missing MCP config render is not idempotent")
				}
			})
		}
		t.Run("ordinary item without config preserved/"+style, func(t *testing.T) {
			profileText := dshBaseProfileWith("- insert:\n    - id: user-tool\n      name: '@deepseek-ai/dsh-mcp-client'\n      description: keep ordinary item\n")
			if style == "flow" {
				profileText = dshBaseProfileWith("- insert:\n    - {id: user-tool, name: '@deepseek-ai/dsh-mcp-client', description: keep ordinary item}\n")
			}
			_, profilePath, _ := setupDSHRefusalFixture(t, profileText)
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if strings.Contains(stderr, "refusing") {
				t.Fatalf("ordinary insert item refused: %s", stderr)
			}
			rendered := readFile(t, profilePath)
			if !strings.Contains(rendered, "description: keep ordinary item") {
				t.Errorf("ordinary item without config was altered:\n%s", rendered)
			}
		})
	}
}

func TestDSHUnknownTagsRefusedBlockAndFlow(t *testing.T) {
	providerBlock := `# profile comment
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  description: !custom keep
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
`
	providerFlow := `# profile comment
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  description: !custom keep
  config: {providers: {magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, models: [{id: user/keep}]}}}
`
	defaultOtherBlock := `- id: llm-pi-ai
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
    custom: !custom keep
`
	defaultOtherFlow := `- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
- {id: agent-default-model, config: {provider: other, custom: !custom keep}}
`
	for _, style := range []string{"block", "flow"} {
		t.Run("provider top-level description/"+style, func(t *testing.T) {
			profileText := dshBaseProfileWith("")
			if style == "block" {
				profileText = providerBlock
			} else {
				profileText = providerFlow
			}
			runDSHRefusalCase(t, profileText, "description:", []string{
				"[0].description", "unknown", "tag", "!custom", "scalar", "scalar string", "rerun",
			})
		})
		t.Run("provider extension/"+style, func(t *testing.T) {
			profileText := dshProviderFieldsProfile(style, [][2]string{{"retryPolicy", "!custom {mode: normal}"}})
			runDSHRefusalCase(t, profileText, "retryPolicy:", []string{
				"config.providers.magpie.retryPolicy", "unknown", "tag", "!custom", "mapping", "rerun",
			})
		})
		t.Run("MCP extension/"+style, func(t *testing.T) {
			profileText := dshMCPProfileWithFields(style, [][2]string{
				{"url", "https://old.example/mcp/magpie/web-search"},
				{"transport", "streamable-http"},
				{"timeoutMs", "!custom 1500"},
			})
			runDSHRefusalCase(t, profileText, "timeoutMs:", []string{
				"[2].insert[0].config.timeoutMs", "unknown", "tag", "!custom", "scalar", "rerun",
			})
		})
		t.Run("default custom extension/"+style, func(t *testing.T) {
			profileText := defaultOtherBlock
			if style == "flow" {
				profileText = defaultOtherFlow
			}
			runDSHRefusalCase(t, profileText, "custom:", []string{
				"config.custom", "unknown", "tag", "!custom", "scalar", "rerun",
			})
		})
	}
}

func TestDSHNonScalarJSRefusedBlockAndFlow(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		t.Run("provider apiKey/"+style, func(t *testing.T) {
			profileText := dshProviderFieldsProfile(style, [][2]string{{"apiKey", "!!js {token: SECRET_JS_VALUE}"}})
			home, profilePath, before := setupDSHRefusalFixture(t, profileText)
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			line := lineOfText(t, profileText, "apiKey:")
			assertDSHRefusalUnchanged(t, home, stderr, profilePath, line, []string{
				"config.providers.magpie.apiKey", "non-scalar", "!!js", "mapping", "scalar", "rerun",
			})
			if strings.Contains(stderr, "SECRET_JS_VALUE") {
				t.Errorf("warning printed non-scalar JS value: %s", stderr)
			}
			assertDSHSnapshotUnchanged(t, home, before)
			assertOtherToolsRendered(t, home)
		})
		t.Run("provider header value/"+style, func(t *testing.T) {
			profileText := dshProviderFieldsProfile(style, [][2]string{{"headers", "{Authorization: !!js [secret]}"}})
			runDSHRefusalCase(t, profileText, "Authorization:", []string{
				"config.providers.magpie.headers.Authorization", "non-scalar", "!!js", "sequence", "scalar", "rerun",
			})
		})
		t.Run("MCP header value/"+style, func(t *testing.T) {
			profileText := dshMCPProfileWithFields(style, [][2]string{
				{"url", "https://old.example/mcp/magpie/web-search"},
				{"transport", "streamable-http"},
				{"headers", "{X-Test: !!js [secret]}"},
			})
			runDSHRefusalCase(t, profileText, "X-Test:", []string{
				"[2].insert[0].config.headers.X-Test", "non-scalar", "!!js", "sequence", "scalar", "rerun",
			})
		})
		t.Run("default model/"+style, func(t *testing.T) {
			profileText := dshDefaultModelProfile(style, "!!js {name: old-default}")
			runDSHRefusalCase(t, profileText, "model:", []string{
				"[0].config.model", "non-scalar", "!!js", "mapping", "scalar", "rerun",
			})
		})
		t.Run("model input item/"+style, func(t *testing.T) {
			flowItems := "{id: user/keep, input: [!!js {x: y}]}"
			blockItems := "          - id: user/keep\n            input: [!!js {x: y}]\n"
			profileText := dshModelsListProfile(style, flowItems, blockItems)
			runDSHRefusalCase(t, profileText, "input:", []string{
				"config.providers.magpie.models[0].input[0]", "non-scalar", "!!js", "mapping", "scalar", "rerun",
			})
		})
	}
}

func TestDSHUnsupportedYAMLTagsAndNonStringKeysRefusedBlockAndFlow(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		t.Run("provider timestamp/"+style, func(t *testing.T) {
			profileText := dshProviderFieldsProfile(style, [][2]string{{"retryPolicy", "!!timestamp 2020-01-01"}})
			runDSHRefusalCase(t, profileText, "retryPolicy:", []string{
				"config.providers.magpie.retryPolicy", "tag", "!!timestamp", "scalar", "rerun",
			})
		})
		t.Run("MCP binary/"+style, func(t *testing.T) {
			profileText := dshMCPProfileWithFields(style, [][2]string{
				{"url", "https://old.example/mcp/magpie/web-search"},
				{"transport", "streamable-http"},
				{"timeoutMs", "!!binary SGVsbG8="},
			})
			runDSHRefusalCase(t, profileText, "timeoutMs:", []string{
				"[2].insert[0].config.timeoutMs", "tag", "!!binary", "scalar", "rerun",
			})
		})
		t.Run("provider non-string mapping key/"+style, func(t *testing.T) {
			profileText := dshProviderFieldsProfile(style, [][2]string{{"retryPolicy", "{1: keep}"}})
			runDSHRefusalCase(t, profileText, "retryPolicy:", []string{
				"config.providers.magpie.retryPolicy", "mapping key", "string", "scalar", "rerun",
			})
		})
	}
}

func TestDSHMCPServerNameFilledWhenOnlyIDMatchesBlockAndFlow(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		t.Run(style, func(t *testing.T) {
			profileText := dshMCPProfileConfigRaw(style, "{transport: streamable-http, url: https://old.example/mcp/magpie/web-search, timeoutMs: 1500}")
			home, profilePath, _ := setupDSHRefusalFixture(t, profileText)
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if strings.Contains(stderr, "refusing") {
				t.Fatalf("id-only MCP item with existing config refused: %s", stderr)
			}
			item := yamlInsertItems(t, profilePath)["magpie-web-search"]
			if item == nil {
				t.Fatalf("managed MCP item missing:\n%s", readFile(t, profilePath))
			}
			requireString(t, item, "config.serverName", "magpie-web-search", "serverName filled")
			requireString(t, item, "config.url", testServer.URL+WebSearchPath, "url updated")
			requireNumber(t, item, "config.timeoutMs", 1500, "custom field preserved")
			afterFirst := takeSnapshot(t, filepath.Join(home, ".dsh"))
			secondStderr, secondCode := renderConfigStderr(t, testServer.URL)
			if secondCode != 0 {
				t.Fatalf("second exit code %d: %s", secondCode, secondStderr)
			}
			if afterSecond := takeSnapshot(t, filepath.Join(home, ".dsh")); !reflect.DeepEqual(afterFirst, afterSecond) {
				t.Fatal("serverName fill render is not idempotent")
			}
		})
	}
}

func TestDSHMultipleDocumentCorruptSecondRefused(t *testing.T) {
	profileText := `- id: llm-pi-ai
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
  config: [unterminated
`
	runDSHRefusalCase(t, profileText, "---", []string{
		"[1]", "cannot parse", "single", "document", "rerun",
	})
}

func TestDSHMultipleDocumentFirstWithSeparatorCorruptSecondRefused(t *testing.T) {
	profileText := `---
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
  config: [unterminated
`
	line := lineOfNthText(t, profileText, "---", 2)
	runDSHRefusalCaseAtLine(t, profileText, line, []string{
		"[1]", "cannot parse", "single", "document", "rerun",
	})
}

func TestDSHMultipleDocumentFirstWithSeparatorValidSecondRefused(t *testing.T) {
	profileText := `---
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
`
	line := lineOfNthText(t, profileText, "---", 2)
	runDSHRefusalCaseAtLine(t, profileText, line, []string{
		"[1]", "single", "document", "multiple", "rerun",
	})
}

func TestDSHEmptyListTrailingCommentsPreserved(t *testing.T) {
	t.Run("profile empty list root", func(t *testing.T) {
		home, profilePath, _ := setupDSHRefusalFixture(t, "[] # keep profile comment\n")
		stderr, code := renderConfigStderr(t, testServer.URL)
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		if strings.Contains(stderr, "refusing") || strings.Contains(stderr, "changed comments") {
			t.Fatalf("profile empty list trailing comment was refused: %s", stderr)
		}
		rendered := readFile(t, profilePath)
		if !strings.Contains(rendered, "# keep profile comment") {
			t.Fatalf("profile empty list trailing comment lost:\n%s", rendered)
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
			t.Fatal("profile empty list trailing comment render is not idempotent")
		}
	})
	for _, tc := range []struct {
		name   string
		global string
		prefix string
		suffix string
	}{
		{
			name:   "global empty insert list",
			global: "  # keep global header  \r\n   \r\n- insert: [] # keep insert comment\r\n\r\n  # keep global footer  \r\n",
			prefix: "  # keep global header  \r\n   \r\n- insert: # keep insert comment\r\n",
			suffix: "\r\n\r\n  # keep global footer  \r\n",
		},
		{
			name:   "global empty list root",
			global: "  # keep global header  \r\n   \r\n[] # keep global root comment\r\n\r\n  # keep global footer  \r\n",
			prefix: "  # keep global header  \r\n   \r\n# keep global root comment\r\n\r\n  # keep global footer  \r\n\r\n- insert:\r\n",
			suffix: "\r\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, _, _ := setupDSHRefusalFixture(t, dshBaseProfileWith(""))
			globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
			if err := os.WriteFile(globalPath, []byte(tc.global), 0o644); err != nil {
				t.Fatal(err)
			}
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if strings.Contains(stderr, "refusing") || strings.Contains(stderr, "changed comments") || strings.Contains(stderr, "cannot add missing") {
				t.Fatalf("global empty list trailing comment was refused: %s", stderr)
			}
			rendered := readFile(t, globalPath)
			if !strings.HasPrefix(rendered, tc.prefix) {
				t.Fatalf("global empty list comment/boundary prefix mismatch:\ngot=%q\nwant prefix=%q\nfull:\n%s", rendered, tc.prefix, rendered)
			}
			if !strings.HasSuffix(rendered, tc.suffix) {
				t.Fatalf("global empty list boundary suffix mismatch:\ngot=%q\nwant suffix=%q\nfull:\n%s", rendered, tc.suffix, rendered)
			}
			if strings.Contains(strings.ReplaceAll(rendered, "\r\n", ""), "\n") {
				t.Fatalf("global empty list render introduced bare LF:\n%q", rendered)
			}
			if strings.Contains(rendered, "insert: []") || strings.Contains(rendered, "[] #") {
				t.Fatalf("global empty list marker was not replaced:\n%s", rendered)
			}
			for _, server := range []string{"mcp-magpie-web-search", "mcp-magpie-image-gen", "mcp-magpie-vision", "mcp-magpie-hub"} {
				if !strings.Contains(rendered, server) {
					t.Fatalf("global missing MCP item %s not added:\n%s", server, rendered)
				}
			}
			afterFirst := takeSnapshot(t, filepath.Join(home, ".dsh"))
			secondStderr, secondCode := renderConfigStderr(t, testServer.URL)
			if secondCode != 0 {
				t.Fatalf("second exit code %d: %s", secondCode, secondStderr)
			}
			if afterSecond := takeSnapshot(t, filepath.Join(home, ".dsh")); !reflect.DeepEqual(afterFirst, afterSecond) {
				t.Fatal("global empty list trailing comment render is not idempotent")
			}
		})
	}
}

func TestDSHMCPFailOnStartupErrorExplicitBoolValueValidated(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		for _, raw := range []string{"!!bool invalid", "!!bool yes", "!!bool 1"} {
			t.Run("invalid/"+raw+"/"+style, func(t *testing.T) {
				profileText := dshMCPProfileWithFields(style, [][2]string{
					{"url", "https://old.example/mcp/magpie/web-search"},
					{"transport", "streamable-http"},
					{"failOnStartupError", raw},
				})
				runDSHRefusalCase(t, profileText, "failOnStartupError:", []string{
					"insert[id=mcp-magpie-web-search].config.failOnStartupError", "boolean", "true or false", "rerun",
				})
			})
		}
		for _, raw := range []string{"true", "TRUE", "false", "FALSE"} {
			t.Run("valid/"+raw+"/"+style, func(t *testing.T) {
				profileText := dshMCPProfileWithFields(style, [][2]string{
					{"url", "https://old.example/mcp/magpie/web-search"},
					{"transport", "streamable-http"},
					{"failOnStartupError", raw},
				})
				_, profilePath, _ := setupDSHRefusalFixture(t, profileText)
				stderr, code := renderConfigStderr(t, testServer.URL)
				if code != 0 {
					t.Fatalf("exit code %d: %s", code, stderr)
				}
				if strings.Contains(stderr, "refusing") {
					t.Fatalf("valid boolean %q was refused: %s", raw, stderr)
				}
				if item := yamlInsertItems(t, profilePath)["magpie-web-search"]; item == nil {
					t.Fatalf("managed MCP item missing after valid boolean %q:\n%s", raw, readFile(t, profilePath))
				}
			})
		}
	}
}

func TestDSHProviderEmptyModelsListFilledAndIdempotentBlockAndFlow(t *testing.T) {
	for _, style := range []string{"block", "flow"} {
		t.Run(style, func(t *testing.T) {
			profileText := dshProviderFieldsProfile(style, [][2]string{{"models", "[]"}})
			home, profilePath, _ := setupDSHRefusalFixture(t, profileText)
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if strings.Contains(stderr, "refusing") {
				t.Fatalf("empty models list was refused: %s", stderr)
			}
			entries := yamlEntries(t, profilePath)
			magpie := valueAt(t, entries["llm-pi-ai"], "config.providers.magpie")
			requireString(t, magpie, "baseURL", testServer.URL, "baseURL updated")
			modelsValue, ok := magpie.(*Map)
			if !ok {
				t.Fatalf("magpie provider = %#v", magpie)
			}
			models, ok := valueAt(t, modelsValue, "models").([]any)
			if !ok || len(models) == 0 {
				t.Fatalf("empty models list was not filled: %#v\n%s", models, readFile(t, profilePath))
			}
			ids := dshModelIDs(t, home)
			for _, modelID := range []string{testDefault, "group/glm-5.3-flash"} {
				if !ids[modelID] {
					t.Errorf("filled models missing %q: %v\n%s", modelID, ids, readFile(t, profilePath))
				}
			}
			afterFirst := takeSnapshot(t, filepath.Join(home, ".dsh"))
			secondStderr, secondCode := renderConfigStderr(t, testServer.URL)
			if secondCode != 0 {
				t.Fatalf("second exit code %d: %s", secondCode, secondStderr)
			}
			if strings.Contains(secondStderr, "refusing") {
				t.Fatalf("second render refused filled models: %s", secondStderr)
			}
			if afterSecond := takeSnapshot(t, filepath.Join(home, ".dsh")); !reflect.DeepEqual(afterFirst, afterSecond) {
				t.Fatal("filled empty models render is not idempotent")
			}
		})
	}
}

func TestDSHDuplicateModelsRefusedWhenUpstreamModelsEmptyBlockAndFlow(t *testing.T) {
	for _, upstream := range []string{"[]", `{"data":[]}`} {
		t.Run("upstream="+upstream, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path != "/v1/models" {
					writer.WriteHeader(http.StatusNotFound)
					return
				}
				writer.Header().Set("Content-Type", "application/json")
				_, _ = writer.Write([]byte(upstream))
			}))
			defer server.Close()
			for _, style := range []string{"flow", "block"} {
				t.Run(style, func(t *testing.T) {
					flowItems := "{id: user/dup, label: one}, {id: user/dup, label: two}"
					blockItems := "          - id: user/dup\n            label: one\n          - id: user/dup\n            label: two\n"
					profileText := dshModelsListProfile(style, flowItems, blockItems) + "- insert:\n    - id: mcp-magpie-web-search\n      name: '@deepseek-ai/dsh-mcp-client'\n      config:\n        serverName: magpie-web-search\n        transport: streamable-http\n        url: https://old.example/mcp/magpie/web-search\n"
					home, profilePath, before := setupDSHRefusalFixture(t, profileText)
					stderr, code := renderConfigStderr(t, server.URL)
					if code != 0 {
						t.Fatalf("exit code %d: %s", code, stderr)
					}
					if !strings.Contains(strings.ToLower(stderr), "was empty") {
						t.Fatalf("expected empty upstream model list warning, got %q", stderr)
					}
					lineNeedle := "models:"
					if style == "block" {
						lineNeedle = "- id: user/dup"
					}
					line := lineOfText(t, profileText, lineNeedle)
					if style == "block" {
						line = lineOfNthText(t, profileText, lineNeedle, 2)
					}
					assertDSHRefusalUnchanged(t, home, stderr, profilePath, line, []string{
						"config.providers.magpie.models[1]", "duplicate", "user/dup", "indices 0 and 1", "remove or rename", "rerun",
					})
					assertDSHSnapshotUnchanged(t, home, before)
					cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
					requireString(t, cfg, "model_providers.magpie.base_url", server.URL+"/v1", "Codex rendered after duplicate refusal")
					settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
					requireString(t, settings, "env.ANTHROPIC_BASE_URL", server.URL, "Claude rendered after duplicate refusal")
				})
			}
		})
	}
}
