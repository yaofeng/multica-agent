package render

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	toml "github.com/pelletier/go-toml/v2"
)

const (
	testKey     = "test-key"
	testDefault = "group/deepseek-v4.1-flash"
)

var (
	testRoot           string
	testFixtures       string
	testModelsJSON     []byte
	testServer         *httptest.Server
	testServerMu       sync.Mutex
	testSeen           [][2]string
	fixedCodexTemplate *Map
)

func TestMain(m *testing.M) {
	_, file, _, _ := runtime.Caller(0)
	testRoot = filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
	testFixtures = filepath.Join(testRoot, "tests", "fixtures")
	var err error
	testModelsJSON, err = os.ReadFile(filepath.Join(testFixtures, "models.json"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "read models fixture:", err)
		os.Exit(1)
	}
	testServer = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		testServerMu.Lock()
		testSeen = append(testSeen, [2]string{request.URL.Path, request.Header.Get("Authorization")})
		testServerMu.Unlock()
		if request.URL.Path != "/v1/models" {
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		if request.Header.Get("Authorization") != "Bearer "+testKey {
			writer.WriteHeader(http.StatusUnauthorized)
			_, _ = writer.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write(testModelsJSON)
	}))
	fixedCodexTemplate = loadFixedCodexTemplate()
	if fixedCodexTemplate == nil {
		fmt.Fprintln(os.Stderr, "load fixed codex template fixture failed")
		os.Exit(1)
	}
	code := m.Run()
	testServer.Close()
	os.Exit(code)
}

func loadFixedCodexTemplate() *Map {
	raw, err := os.ReadFile(filepath.Join(testFixtures, "image-check", "home", ".codex", "models.json"))
	if err != nil {
		return nil
	}
	value, err := parseJSONOrdered(raw)
	if err != nil {
		return nil
	}
	document, ok := value.(*Map)
	if !ok {
		return nil
	}
	modelsValue, ok := document.Get("models")
	if !ok {
		return nil
	}
	models, ok := modelsValue.([]any)
	if !ok || len(models) == 0 {
		return nil
	}
	template, ok := models[0].(*Map)
	if !ok {
		return nil
	}
	return template.Clone()
}

func buildTestEnv(overrides map[string]string) []string {
	out := make([]string, 0, len(os.Environ())+len(overrides))
	for _, entry := range os.Environ() {
		name := entry
		if index := strings.IndexByte(entry, '='); index >= 0 {
			name = entry[:index]
		}
		if _, replaced := overrides[name]; replaced {
			continue
		}
		out = append(out, entry)
	}
	keys := make([]string, 0, len(overrides))
	for key := range overrides {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		out = append(out, key+"="+overrides[key])
	}
	return out
}

func clearSeen() {
	testServerMu.Lock()
	testSeen = nil
	testServerMu.Unlock()
}

func seenRequests() [][2]string {
	testServerMu.Lock()
	defer testServerMu.Unlock()
	out := make([][2]string, len(testSeen))
	copy(out, testSeen)
	return out
}

func copyTree(t *testing.T, source, destination string) {
	t.Helper()
	err := filepath.WalkDir(source, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, relative)
		if entry.IsDir() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			return os.MkdirAll(target, info.Mode().Perm())
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, raw, info.Mode().Perm())
	})
	if err != nil {
		t.Fatalf("copy fixture: %v", err)
	}
}

type snapshotEntry struct {
	hash  [32]byte
	mtime int64
}

func takeSnapshot(t *testing.T, root string) map[string]snapshotEntry {
	t.Helper()
	out := make(map[string]snapshotEntry)
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		out[filepath.ToSlash(relative)] = snapshotEntry{hash: sha256.Sum256(raw), mtime: info.ModTime().UnixNano()}
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	return out
}

func setupTest(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	copyTree(t, filepath.Join(testFixtures, "home"), home)
	catalogPath := filepath.Join(home, ".codex", "models.json")
	template := fixedCodexTemplate.Clone()
	user := fixedCodexTemplate.Clone()
	user.Set("slug", "user/current")
	user.Set("display_name", "User Current")
	defaultEntry := fixedCodexTemplate.Clone()
	defaultEntry.Set("slug", testDefault)
	defaultEntry.Set("display_name", "DeepSeek V4.1 Flash")
	catalog := NewMap()
	catalog.Set("models", []any{template, user, defaultEntry})
	if err := os.WriteFile(catalogPath, []byte(formatJSON(catalog, false)), 0o644); err != nil {
		t.Fatalf("write codex template catalog: %v", err)
	}
	t.Setenv("HOME", home)
	t.Setenv("DSH_HOME", filepath.Join(home, ".dsh"))
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("MAGPIE_BASE_URL", "")
	t.Setenv("MAGPIE_API_KEY", testKey)
	t.Setenv("MAGPIE_DEFAULT_MODEL", testDefault)
	clearSeen()
	return home
}

func renderConfig(t *testing.T, base string) (string, string, int) {
	t.Helper()
	t.Setenv("MAGPIE_BASE_URL", base)
	cfg := LoadConfig()
	var stdout, stderr bytes.Buffer
	cfg.Stdout = &stdout
	cfg.Stderr = &stderr
	code := Run(cfg)
	return stdout.String(), stderr.String(), code
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(raw)
}

func loadYAMLFile(t *testing.T, path string) any {
	t.Helper()
	value, err := parseYAML(readFile(t, path))
	if err != nil {
		t.Fatalf("parse YAML %s: %v", path, err)
	}
	return value
}

func loadJSONFile(t *testing.T, path string) *Map {
	t.Helper()
	value, err := parseJSONOrdered([]byte(readFile(t, path)))
	if err != nil {
		t.Fatalf("parse JSON %s: %v", path, err)
	}
	object, ok := value.(*Map)
	if !ok {
		t.Fatalf("%s is not a JSON object", path)
	}
	return object
}

func writeJSONFile(t *testing.T, path string, value *Map) {
	t.Helper()
	if err := os.WriteFile(path, []byte(dumpJSON(value)), 0o600); err != nil {
		t.Fatalf("write JSON %s: %v", path, err)
	}
}

func loadTOMLFile(t *testing.T, path string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := toml.Unmarshal([]byte(readFile(t, path)), &out); err != nil {
		t.Fatalf("parse TOML %s: %v", path, err)
	}
	return out
}

func yamlEntries(t *testing.T, path string) map[string]*Map {
	t.Helper()
	value := loadYAMLFile(t, path)
	entries := make(map[string]*Map)
	list, _ := value.([]any)
	for _, raw := range list {
		entry, ok := raw.(*Map)
		if !ok {
			continue
		}
		if id, ok := entry.GetString("id"); ok {
			entries[id] = entry
		}
	}
	return entries
}

func yamlInsertItems(t *testing.T, path string) map[string]*Map {
	t.Helper()
	value := loadYAMLFile(t, path)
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
			if name, ok := configMap.GetString("serverName"); ok {
				out[name] = item
			}
		}
	}
	return out
}

func valueAt(t *testing.T, root any, path string) any {
	t.Helper()
	value, ok := getPath(root, path)
	if !ok {
		t.Fatalf("missing %s in %#v", path, root)
	}
	return value
}

func requireString(t *testing.T, root any, path, want string, label string) {
	t.Helper()
	value := valueAt(t, root, path)
	text, ok := value.(string)
	if !ok || text != want {
		t.Errorf("%s: got %#v want %q", label, value, want)
	}
}

func requireNumber(t *testing.T, root any, path string, want float64, label string) {
	t.Helper()
	value := valueAt(t, root, path)
	parsed, ok := testToFloat(value)
	if !ok || parsed != want {
		t.Errorf("%s: got %#v want %v", label, value, want)
	}
}

func requireMissing(t *testing.T, root any, path string, label string) {
	t.Helper()
	value, ok := getPath(root, path)
	if ok {
		t.Errorf("%s: expected %s absent, got %#v", label, path, value)
	}
}

func requireEmptyTOMLMap(t *testing.T, root any, path string, label string) {
	t.Helper()
	value, ok := getPath(root, path)
	if !ok {
		return
	}
	mapping, ok := value.(map[string]any)
	if !ok || len(mapping) != 0 {
		t.Errorf("%s: expected %s absent or empty, got %#v", label, path, value)
	}
}

func testToFloat(value any) (float64, bool) {
	switch typed := value.(type) {
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case float64:
		return typed, true
	case json.Number:
		parsed, err := typed.Float64()
		return parsed, err == nil
	default:
		return 0, false
	}
}

func requireSliceStrings(t *testing.T, value any, want []string, label string) {
	t.Helper()
	list, ok := value.([]any)
	if !ok {
		t.Errorf("%s: got %#v want %v", label, value, want)
		return
	}
	got := make([]string, 0, len(list))
	for _, item := range list {
		text, ok := item.(string)
		if !ok {
			t.Errorf("%s: non-string item %#v", label, item)
			return
		}
		got = append(got, text)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: got %v want %v", label, got, want)
	}
}

type claudePickerOptionWant struct {
	Model string
	Label string
}

func fixtureClaudePickerWant() []claudePickerOptionWant {
	return []claudePickerOptionWant{
		{Model: "group/deepseek-v4.1-flash", Label: "group/deepseek-v4.1-flash"},
		{Model: "group/glm-5.3-flash", Label: "GLM 5.3 Flash"},
		{Model: "nanogpt/z-ai/glm-5.3-uncensored", Label: "nanogpt/z-ai/glm-5.3-uncensored"},
	}
}

func requireClaudeModelPicker(t *testing.T, settings *Map, want []claudePickerOptionWant) {
	t.Helper()
	if _, exists := settings.Get("behavesAs"); exists {
		t.Errorf("Claude settings must not write top-level behavesAs: %s", dumpJSON(settings))
	}
	raw, exists := settings.Get("modelPicker")
	if !exists {
		t.Fatalf("missing Claude modelPicker: %s", dumpJSON(settings))
	}
	picker, ok := raw.(*Map)
	if !ok {
		t.Fatalf("Claude modelPicker is %T, want object", raw)
	}
	if _, exists := picker.Get("behavesAs"); exists {
		t.Errorf("Claude modelPicker must not write behavesAs: %s", dumpJSON(picker))
	}
	replaceValue, exists := picker.Get("replaceBuiltInOptions")
	replaceBuiltIn, ok := replaceValue.(bool)
	if !exists || !ok || !replaceBuiltIn {
		t.Errorf("Claude modelPicker.replaceBuiltInOptions = %#v, want true", replaceValue)
	}
	optionsValue, exists := picker.Get("options")
	options, ok := optionsValue.([]any)
	if !exists || !ok {
		t.Fatalf("Claude modelPicker.options = %#v, want array", optionsValue)
	}
	if len(options) != len(want) {
		t.Fatalf("Claude modelPicker.options len = %d, want %d: %s", len(options), len(want), dumpJSON(picker))
	}
	for index, rawOption := range options {
		option, ok := rawOption.(*Map)
		if !ok {
			t.Errorf("Claude modelPicker.options[%d] is %T, want object", index, rawOption)
			continue
		}
		if _, exists := option.Get("behavesAs"); exists {
			t.Errorf("Claude modelPicker.options[%d] must not write behavesAs: %s", index, dumpJSON(option))
		}
		model, _ := option.GetString("model")
		label, _ := option.GetString("label")
		description, _ := option.GetString("description")
		if model != want[index].Model {
			t.Errorf("Claude modelPicker.options[%d].model = %q, want %q", index, model, want[index].Model)
		}
		if label != want[index].Label {
			t.Errorf("Claude modelPicker.options[%d].label = %q, want %q", index, label, want[index].Label)
		}
		if description != "via Magpie" {
			t.Errorf("Claude modelPicker.options[%d].description = %q, want %q", index, description, "via Magpie")
		}
	}
}

func TestNoMagpieEnvIsANoop(t *testing.T) {
	home := setupTest(t)
	initial := takeSnapshot(t, home)
	_, _, code := renderConfig(t, "")
	if code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if after := takeSnapshot(t, home); !reflect.DeepEqual(initial, after) {
		t.Fatal("snapshot changed with no MAGPIE_BASE_URL")
	}
}

func TestRendersModelsAndMCPIntoAllTools(t *testing.T) {
	home := setupTest(t)
	_, stderr, code := renderConfig(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d, stderr=%s", code, stderr)
	}
	foundAuth := false
	for _, seen := range seenRequests() {
		if seen[0] == "/v1/models" && seen[1] == "Bearer "+testKey {
			foundAuth = true
		}
	}
	if !foundAuth {
		t.Fatalf("model request with bearer token not observed: %v", seenRequests())
	}

	profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	entries := yamlEntries(t, profilePath)
	llm := entries["llm-pi-ai"]
	if llm == nil {
		t.Fatal("missing llm-pi-ai")
	}
	requireString(t, llm, "config.providers.zhongshu.baseURL", "https://zhongshu.example/v1", "user provider")
	magpie := valueAt(t, llm, "config.providers.magpie")
	requireString(t, magpie, "baseURL", testServer.URL, "magpie baseURL")
	requireString(t, magpie, "api", "openai-completions", "magpie api")
	requireString(t, magpie, "apiKeyEnv", "MAGPIE_API_KEY", "magpie apiKeyEnv")
	requireNumber(t, magpie, "retryPolicy.maxRetries", 5, "magpie retryPolicy")
	modelsList, _ := valueAt(t, magpie, "models").([]any)
	modelsByID := make(map[string]*Map)
	for _, raw := range modelsList {
		model, ok := raw.(*Map)
		if !ok {
			continue
		}
		if id, ok := model.GetString("id"); ok {
			modelsByID[id] = model
		}
	}
	userModel := modelsByID["user/magpie-only-model"]
	if userModel == nil {
		t.Fatal("missing user/magpie-only-model")
	}
	requireNumber(t, userModel, "contextWindow", 4096, "user model context")
	defaultModel := modelsByID[testDefault]
	if defaultModel == nil {
		t.Fatal("missing default model in DSH")
	}
	requireNumber(t, defaultModel, "contextWindow", 1048576, "default context")
	requireNumber(t, defaultModel, "maxTokens", 393216, "default maxTokens")
	requireSliceStrings(t, valueAt(t, defaultModel, "input"), []string{"text", "image"}, "default input")
	glm := modelsByID["group/glm-5.3-flash"]
	if glm == nil {
		t.Fatal("missing glm model")
	}
	requireNumber(t, glm, "contextWindow", 1000000, "glm context")
	requireNumber(t, glm, "maxTokens", 131072, "glm maxTokens")
	nanogpt := modelsByID["nanogpt/z-ai/glm-5.3-uncensored"]
	if nanogpt == nil {
		t.Fatal("missing nanogpt model")
	}
	requireNumber(t, nanogpt, "contextWindow", 1048576, "nanogpt context")
	defaultEntry := entries["agent-default-model"]
	if defaultEntry == nil {
		t.Fatal("missing agent-default-model")
	}
	expectedConfig := NewMap()
	expectedConfig.Set("provider", "deepseek-official")
	expectedConfig.Set("model", "deepseek-flash")
	if configValue, _ := defaultEntry.Get("config"); !reflect.DeepEqual(configValue, expectedConfig) {
		t.Errorf("agent-default-model config = %#v", configValue)
	}
	profileText := readFile(t, profilePath)
	for _, comment := range []string{"# user profile comment: keep me", "# user comment between entries: keep me"} {
		if !strings.Contains(profileText, comment) {
			t.Errorf("profile missing comment %q", comment)
		}
	}

	globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
	servers := yamlInsertItems(t, globalPath)
	if _, ok := servers["user-mcp"]; !ok {
		t.Fatal("missing user-mcp in global patch")
	}
	for _, pair := range MCPServers {
		item := servers[pair.Name]
		if item == nil {
			t.Errorf("missing dsh MCP %s", pair.Name)
			continue
		}
		requireString(t, item, "config.url", testServer.URL+pair.Path, "dsh MCP url")
		authValue, ok := getPath(item, "config.headers.Authorization")
		if !ok {
			t.Errorf("dsh MCP %s missing Authorization", pair.Name)
			continue
		}
		if _, ok := authValue.(JsExpr); !ok {
			t.Errorf("dsh MCP %s Authorization is %T, want JsExpr", pair.Name, authValue)
		}
	}
	if !strings.Contains(readFile(t, globalPath), "# user global comment: keep me") {
		t.Error("global comment lost")
	}

	configPath := filepath.Join(home, ".codex", "config.toml")
	config := loadTOMLFile(t, configPath)
	requireString(t, config, "model_providers.user.base_url", "https://user.example/v1", "codex user provider")
	requireString(t, config, "model_providers.magpie.base_url", testServer.URL+"/v1", "codex magpie base_url")
	requireString(t, config, "model_providers.magpie.wire_api", "responses", "codex wire_api")
	requireString(t, config, "model_providers.magpie.env_key", "MAGPIE_API_KEY", "codex env_key")
	requireMissing(t, config, "model_providers.magpie.experimental_bearer_token", "codex plaintext token")
	requireString(t, config, "mcp_servers.user.command", "user-mcp", "codex user mcp")
	for _, pair := range MCPServers {
		requireString(t, config, "mcp_servers."+pair.Name+".url", testServer.URL+pair.Path, "codex MCP url")
		requireString(t, config, "mcp_servers."+pair.Name+".bearer_token_env_var", "MAGPIE_API_KEY", "codex MCP env")
		requireEmptyTOMLMap(t, config, "mcp_servers."+pair.Name+".http_headers", "codex MCP headers")
	}
	requireString(t, config, "model", testDefault, "codex model")
	requireString(t, config, "model_provider", "magpie", "codex model_provider")
	requireNumber(t, config, "model_context_window", 1048576, "codex context window")
	requireString(t, config, "approval_policy", "never", "codex approval")
	tools := valueAt(t, config, "tools")
	expectedTools := map[string]any{"web_search": false}
	if !reflect.DeepEqual(tools, expectedTools) {
		t.Errorf("tools = %#v, want %#v", tools, expectedTools)
	}
	requireString(t, config, "model_catalog_json", filepath.Join(home, ".codex", "models.json"), "codex catalog path")
	catalog := loadJSONFile(t, filepath.Join(home, ".codex", "models.json"))
	modelsValue, _ := catalog.Get("models")
	catalogModels, _ := modelsValue.([]any)
	bySlug := make(map[string]*Map)
	for _, raw := range catalogModels {
		entry, ok := raw.(*Map)
		if !ok {
			continue
		}
		if slug, ok := entry.GetString("slug"); ok {
			bySlug[slug] = entry
		}
	}
	if bySlug["user/current"] == nil {
		t.Error("user/current catalog entry lost")
	}
	requireNumber(t, bySlug[testDefault], "context_window", 1048576, "catalog default context")
	requireString(t, bySlug[testDefault], "display_name", "DeepSeek V4.1 Flash", "catalog display name kept")
	requireNumber(t, bySlug["group/glm-5.3-flash"], "context_window", 1000000, "catalog glm context")
	requireString(t, bySlug["group/glm-5.3-flash"], "display_name", "GLM 5.3 Flash", "catalog glm display")
	requireSliceStrings(t, valueAt(t, bySlug["nanogpt/z-ai/glm-5.3-uncensored"], "input_modalities"), []string{"text"}, "catalog nanogpt input")

	settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
	requireString(t, settings, "env.KEEP_ME", "yes", "claude user env")
	requireString(t, settings, "env.ANTHROPIC_BASE_URL", testServer.URL, "claude base")
	requireString(t, settings, "env.ANTHROPIC_AUTH_TOKEN", testKey, "claude token")
	for _, alias := range ClaudeAliases {
		requireString(t, settings, "env."+alias, testDefault, "claude alias "+alias)
	}
	requireSliceStrings(t, valueAt(t, settings, "permissions.allow"), []string{"Bash(ls:*)"}, "claude permissions")
	requireString(t, settings, "theme", "dark", "claude theme")
	requireClaudeModelPicker(t, settings, fixtureClaudePickerWant())

	claudeUser := loadJSONFile(t, filepath.Join(home, ".claude.json"))
	requireNumber(t, claudeUser, "numStartups", 7, "claude numStartups")
	requireSliceStrings(t, valueAt(t, claudeUser, "projects./workspace.allowedTools"), []string{}, "claude project tools")
	requireString(t, claudeUser, "mcpServers.user-mcp.command", "user-mcp", "claude user mcp")
	for _, pair := range MCPServers {
		requireString(t, claudeUser, "mcpServers."+pair.Name+".url", testServer.URL+pair.Path, "claude MCP url")
		requireString(t, claudeUser, "mcpServers."+pair.Name+".headers.Authorization", "Bearer "+testKey, "claude MCP auth")
	}
}

func TestSecondRunIsByteIdentical(t *testing.T) {
	home := setupTest(t)
	if _, stderr, code := renderConfig(t, testServer.URL); code != 0 {
		t.Fatalf("first render failed: %d %s", code, stderr)
	}
	afterFirst := takeSnapshot(t, home)
	if _, stderr, code := renderConfig(t, testServer.URL); code != 0 {
		t.Fatalf("second render failed: %d %s", code, stderr)
	}
	if afterSecond := takeSnapshot(t, home); !reflect.DeepEqual(afterFirst, afterSecond) {
		t.Fatal("second run changed files")
	}
}

func TestModelFetchFailureOnlyWarns(t *testing.T) {
	home := setupTest(t)
	settingsPath := filepath.Join(home, ".claude", "settings.json")
	settings := loadJSONFile(t, settingsPath)
	existingPickerValue, err := parseJSONOrdered([]byte(`{"options":[{"model":"user/keep-picker","label":"Keep Picker","description":"user"}],"replaceBuiltInOptions":false,"custom":true}`))
	if err != nil {
		t.Fatalf("parse existing modelPicker: %v", err)
	}
	existingPicker, ok := existingPickerValue.(*Map)
	if !ok {
		t.Fatal("existing modelPicker fixture is not an object")
	}
	settings.Set("modelPicker", existingPicker)
	writeJSONFile(t, settingsPath, settings)

	badBase := "http://127.0.0.1:1"
	_, stderr, code := renderConfig(t, badBase)
	if code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if !strings.Contains(strings.ToLower(stderr), "warning") {
		t.Fatalf("expected warning, got %q", stderr)
	}
	if !strings.Contains(stderr, "model list is empty") || !strings.Contains(stderr, "modelPicker") {
		t.Errorf("expected warning about preserved modelPicker, got %q", stderr)
	}
	profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	magpie := valueAt(t, yamlEntries(t, profilePath)["llm-pi-ai"], "config.providers.magpie")
	modelIDs := make(map[string]bool)
	modelsList, _ := valueAt(t, magpie, "models").([]any)
	for _, raw := range modelsList {
		if model, ok := raw.(*Map); ok {
			if id, ok := model.GetString("id"); ok {
				modelIDs[id] = true
			}
		}
	}
	if !modelIDs["user/magpie-only-model"] || !modelIDs[testDefault] {
		t.Errorf("missing preserved/default models: %v", modelIDs)
	}
	if modelIDs["group/glm-5.3-flash"] {
		t.Errorf("fetched model should not be invented: %v", modelIDs)
	}
	cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
	requireString(t, cfg, "model_providers.magpie.base_url", badBase+"/v1", "codex base")
	requireString(t, cfg, "model", testDefault, "codex model")
	settings = loadJSONFile(t, settingsPath)
	for _, alias := range ClaudeAliases {
		requireString(t, settings, "env."+alias, testDefault, "claude alias")
	}
	preservedPickerValue, exists := settings.Get("modelPicker")
	preservedPicker, ok := preservedPickerValue.(*Map)
	if !exists || !ok {
		t.Fatalf("existing modelPicker was not preserved: %s", dumpJSON(settings))
	}
	if got, want := dumpJSON(preservedPicker), dumpJSON(existingPicker); got != want {
		t.Errorf("existing modelPicker changed:\n got: %s\nwant: %s", got, want)
	}
	servers := yamlInsertItems(t, filepath.Join(home, ".dsh", "cordis.patch.yml"))
	for _, pair := range MCPServers {
		requireString(t, servers[pair.Name], "config.url", badBase+pair.Path, "dsh MCP url")
	}
}

func TestEmptyModelListPreservesClaudeModelPicker(t *testing.T) {
	newEmptyModelsServer := func(t *testing.T) *httptest.Server {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.URL.Path != "/v1/models" {
				writer.WriteHeader(http.StatusNotFound)
				return
			}
			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write([]byte(`{"data":[]}`))
		}))
		t.Cleanup(server.Close)
		return server
	}

	t.Run("existing picker preserved", func(t *testing.T) {
		home := setupTest(t)
		emptyServer := newEmptyModelsServer(t)
		settingsPath := filepath.Join(home, ".claude", "settings.json")
		settings := loadJSONFile(t, settingsPath)
		envValue, _ := settings.Get("env")
		envMap, ok := envValue.(*Map)
		if !ok {
			t.Fatalf("env is %T, want object", envValue)
		}
		envMap.Set("ANTHROPIC_BASE_URL", emptyServer.URL)
		envMap.Set("ANTHROPIC_AUTH_TOKEN", testKey)
		existingPickerValue, err := parseJSONOrdered([]byte(`{"options":[{"model":"user/keep-picker","label":"Keep Picker","description":"user"}],"replaceBuiltInOptions":false,"custom":true}`))
		if err != nil {
			t.Fatalf("parse existing modelPicker: %v", err)
		}
		existingPicker, ok := existingPickerValue.(*Map)
		if !ok {
			t.Fatal("existing modelPicker fixture is not an object")
		}
		settings.Set("modelPicker", existingPicker)
		writeJSONFile(t, settingsPath, settings)

		_, stderr, code := renderConfig(t, emptyServer.URL)
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		if !strings.Contains(strings.ToLower(stderr), "warning") || !strings.Contains(stderr, "model list is empty") || !strings.Contains(stderr, "modelPicker") {
			t.Errorf("expected warning about preserved modelPicker, got %q", stderr)
		}
		settings = loadJSONFile(t, settingsPath)
		preservedPickerValue, exists := settings.Get("modelPicker")
		preservedPicker, ok := preservedPickerValue.(*Map)
		if !exists || !ok {
			t.Fatalf("existing modelPicker was not preserved: %s", dumpJSON(settings))
		}
		if got, want := dumpJSON(preservedPicker), dumpJSON(existingPicker); got != want {
			t.Errorf("existing modelPicker changed:\n got: %s\nwant: %s", got, want)
		}
		requireString(t, settings, "env.ANTHROPIC_BASE_URL", emptyServer.URL, "claude base rendered on empty model list")
		requireString(t, settings, "env.ANTHROPIC_AUTH_TOKEN", testKey, "claude token rendered on empty model list")
		for _, alias := range ClaudeAliases {
			requireString(t, settings, "env."+alias, testDefault, "claude alias rendered on empty model list")
		}
	})

	t.Run("missing picker stays absent", func(t *testing.T) {
		home := setupTest(t)
		emptyServer := newEmptyModelsServer(t)
		settingsPath := filepath.Join(home, ".claude", "settings.json")

		_, stderr, code := renderConfig(t, emptyServer.URL)
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		if !strings.Contains(stderr, "model list is empty") || !strings.Contains(stderr, "modelPicker") {
			t.Errorf("expected warning about empty model list, got %q", stderr)
		}
		settings := loadJSONFile(t, settingsPath)
		requireMissing(t, settings, "modelPicker", "empty fetched list must not create modelPicker")
		for _, alias := range ClaudeAliases {
			requireString(t, settings, "env."+alias, testDefault, "claude alias rendered without modelPicker")
		}
	})
}

func TestClaudeModelPickerPreservesPrefixedAndDottedModelIDs(t *testing.T) {
	home := setupTest(t)
	customServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/v1/models" {
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"data":[
			{"id":"magpie-home/group/deepseek-v4.1-flash","display_name":"  DeepSeek V4.1 Flash  "},
			{"id":"magpie-home/openrouter/anthropic/claude-sonnet-5.5","display_name":"   "},
			{"id":"claude-sonnet-5.5"},
			{"id":"magpie-home/group/kimi-k2","display_name":"Kimi K2"}
		]}`))
	}))
	defer customServer.Close()

	settingsPath := filepath.Join(home, ".claude", "settings.json")
	settings := loadJSONFile(t, settingsPath)
	envValue, _ := settings.Get("env")
	envMap, ok := envValue.(*Map)
	if !ok {
		t.Fatalf("env is %T, want object", envValue)
	}
	envMap.Set("ANTHROPIC_BASE_URL", customServer.URL)
	envMap.Set("ANTHROPIC_AUTH_TOKEN", testKey)
	customValue, err := parseJSONOrdered([]byte(`{"keep":"yes","nested":{"flag":true}}`))
	if err != nil {
		t.Fatalf("parse custom section: %v", err)
	}
	settings.Set("customSection", customValue)
	stalePickerValue, err := parseJSONOrdered([]byte(`{"options":[{"model":"stale-model","label":"Stale","description":"old"}],"replaceBuiltInOptions":false}`))
	if err != nil {
		t.Fatalf("parse stale modelPicker: %v", err)
	}
	settings.Set("modelPicker", stalePickerValue)
	writeJSONFile(t, settingsPath, settings)

	_, stderr, code := renderConfig(t, customServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	settings = loadJSONFile(t, settingsPath)
	requireClaudeModelPicker(t, settings, []claudePickerOptionWant{
		{Model: "magpie-home/group/deepseek-v4.1-flash", Label: "DeepSeek V4.1 Flash"},
		{Model: "magpie-home/openrouter/anthropic/claude-sonnet-5.5", Label: "magpie-home/openrouter/anthropic/claude-sonnet-5.5"},
		{Model: "claude-sonnet-5.5", Label: "claude-sonnet-5.5"},
		{Model: "magpie-home/group/kimi-k2", Label: "Kimi K2"},
	})
	requireString(t, settings, "customSection.keep", "yes", "custom top-level section preserved")
	requireString(t, settings, "theme", "dark", "unknown top-level key preserved")
	requireString(t, settings, "env.KEEP_ME", "yes", "claude user env preserved")
	if raw := readFile(t, settingsPath); strings.Contains(raw, "stale-model") {
		t.Errorf("stale modelPicker option survived replacement: %s", raw)
	}
}

func TestCreatesMagpieDSHProfileAndDefaultModel(t *testing.T) {
	home := setupTest(t)
	if err := os.RemoveAll(filepath.Join(home, ".dsh")); err != nil {
		t.Fatal(err)
	}
	if _, stderr, code := renderConfig(t, testServer.URL); code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	entries := yamlEntries(t, filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml"))
	magpie := valueAt(t, entries["llm-pi-ai"], "config.providers.magpie")
	requireString(t, magpie, "baseURL", testServer.URL, "new profile baseURL")
	modelsList, _ := valueAt(t, magpie, "models").([]any)
	if len(modelsList) == 0 {
		t.Fatal("no models generated")
	}
	first, _ := modelsList[0].(*Map)
	if first == nil {
		t.Fatal("first model is not a map")
	}
	firstID, _ := first.GetString("id")
	if firstID != testDefault {
		t.Errorf("first model id = %q, want %q", firstID, testDefault)
	}
	defaultEntry := entries["agent-default-model"]
	if defaultEntry == nil {
		t.Fatal("missing created agent-default-model")
	}
	expected := NewMap()
	expected.Set("provider", "magpie")
	expected.Set("model", testDefault)
	if configValue, _ := defaultEntry.Get("config"); !reflect.DeepEqual(configValue, expected) {
		t.Errorf("agent-default-model config = %#v", configValue)
	}
	servers := yamlInsertItems(t, filepath.Join(home, ".dsh", "cordis.patch.yml"))
	for _, pair := range MCPServers {
		requireString(t, servers[pair.Name], "config.url", testServer.URL+pair.Path, "created dsh MCP url")
	}
}

func TestProfileScopedMCPIsUpdatedNotDuplicated(t *testing.T) {
	home := setupTest(t)
	globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
	globalText := "# user global comment: keep me\n" +
		"- insert:\n" +
		"    - id: mcp-user\n" +
		"      name: '@deepseek-ai/dsh-mcp-client'\n" +
		"      config:\n" +
		"        serverName: user-mcp\n" +
		"        transport: streamable-http\n" +
		"        url: https://user.example/mcp\n"
	if err := os.WriteFile(globalPath, []byte(globalText), 0o644); err != nil {
		t.Fatal(err)
	}
	profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	profileText := readFile(t, profilePath) +
		"\n- insert:\n" +
		"    - id: mcp-magpie-web-search\n" +
		"      name: '@deepseek-ai/dsh-mcp-client'\n" +
		"      config:\n" +
		"        serverName: magpie-web-search\n" +
		"        transport: streamable-http\n" +
		"        url: https://old.example/mcp/magpie/web-search\n"
	if err := os.WriteFile(profilePath, []byte(profileText), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, stderr, code := renderConfig(t, testServer.URL); code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	profileServers := yamlInsertItems(t, profilePath)
	requireString(t, profileServers["magpie-web-search"], "config.url", testServer.URL+"/mcp/magpie/web-search", "profile MCP url")
	globalServers := yamlInsertItems(t, globalPath)
	if _, exists := globalServers["magpie-web-search"]; exists {
		t.Error("profile-scoped web-search duplicated into global patch")
	}
	for _, name := range []string{"magpie-image-gen", "magpie-vision", "magpie-hub"} {
		if globalServers[name] == nil {
			t.Errorf("missing global %s", name)
		}
	}
}

func TestCodexCatalogIsGeneratedWhenMissing(t *testing.T) {
	if _, err := exec.LookPath("codex"); err != nil {
		t.Skip("codex CLI not available")
	}
	home := setupTest(t)
	if err := os.Remove(filepath.Join(home, ".codex", "models.json")); err != nil {
		t.Fatal(err)
	}
	if _, stderr, code := renderConfig(t, testServer.URL); code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	} else if strings.Contains(stderr, "cannot update the Codex model catalog") {
		t.Fatalf("catalog generation with installed codex CLI failed: %s", stderr)
	}
	catalog := loadJSONFile(t, filepath.Join(home, ".codex", "models.json"))
	modelsValue, _ := catalog.Get("models")
	catalogModels, _ := modelsValue.([]any)
	bySlug := make(map[string]*Map)
	for _, raw := range catalogModels {
		if entry, ok := raw.(*Map); ok {
			if slug, ok := entry.GetString("slug"); ok {
				bySlug[slug] = entry
			}
		}
	}
	for _, slug := range []string{testDefault, "group/glm-5.3-flash"} {
		if bySlug[slug] == nil {
			t.Errorf("generated catalog missing %s", slug)
		}
	}
	requireNumber(t, bySlug[testDefault], "context_window", 1048576, "generated catalog default context")
	cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
	requireString(t, cfg, "model_catalog_json", filepath.Join(home, ".codex", "models.json"), "generated catalog path")
}

func TestDefaultModelMissingFromCatalogIsAddedFirst(t *testing.T) {
	home := setupTest(t)
	if _, stderr, code := renderConfig(t, testServer.URL); code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	entries := yamlEntries(t, filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml"))
	modelsList, _ := valueAt(t, entries["llm-pi-ai"], "config.providers.magpie.models").([]any)
	if len(modelsList) == 0 {
		t.Fatal("no models")
	}
	if model, ok := modelsList[0].(*Map); !ok {
		t.Fatal("first model not map")
	} else if id, _ := model.GetString("id"); id != testDefault {
		t.Errorf("first model = %q, want %q", id, testDefault)
	}
}

func TestCodexTableCommentsAndUserKeysArePreserved(t *testing.T) {
	home := setupTest(t)
	if _, stderr, code := renderConfig(t, testServer.URL); code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	configPath := filepath.Join(home, ".codex", "config.toml")
	text := readFile(t, configPath)
	for _, comment := range []string{
		"# user comment inside magpie provider: keep me",
		"# user comment after magpie provider: keep me",
		"# user comment after magpie web-search: keep me",
		"# user comment after magpie hub: keep me",
	} {
		if !strings.Contains(text, comment) {
			t.Errorf("missing comment %q", comment)
		}
	}
	if strings.Index(text, "# user comment after magpie provider: keep me") > strings.Index(text, "[mcp_servers.user]") {
		t.Error("comment moved past [mcp_servers.user]")
	}
	cfg := loadTOMLFile(t, configPath)
	requireNumber(t, cfg, "model_providers.magpie.request_max_retries", 3, "magpie retries")
	requireNumber(t, cfg, "mcp_servers.magpie-web-search.startup_timeout_sec", 42, "web timeout")
	requireNumber(t, cfg, "mcp_servers.magpie-hub.startup_timeout_sec", 17, "hub timeout")
	requireMissing(t, cfg, "model_providers.magpie.experimental_bearer_token", "magpie token")
	for _, server := range []string{"magpie-web-search", "magpie-hub"} {
		requireEmptyTOMLMap(t, cfg, "mcp_servers."+server+".http_headers", "web http headers")
	}
}

func TestCodexCatalogPathIsRestrictedToCodexHome(t *testing.T) {
	t.Run("relative escape", func(t *testing.T) {
		home := setupTest(t)
		outside := filepath.Join(home, "outside.json")
		original := `{"models":[{"slug":"outside-range"}]}`
		if err := os.WriteFile(outside, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		configPath := filepath.Join(home, ".codex", "config.toml")
		text := `model_catalog_json = "../outside.json"` + "\n" + readFile(t, configPath)
		if err := os.WriteFile(configPath, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		_, stderr, code := renderConfig(t, testServer.URL)
		if code != 0 {
			t.Fatalf("exit code %d", code)
		}
		if !strings.Contains(stderr, "CODEX_HOME") && !strings.Contains(stderr, "outside") {
			t.Errorf("expected catalog path warning, got %q", stderr)
		}
		if got := readFile(t, outside); got != original {
			t.Fatalf("catalog outside CODEX_HOME was modified: %s", got)
		}
	})

	t.Run("absolute outside", func(t *testing.T) {
		home := setupTest(t)
		outside := filepath.Join(t.TempDir(), "abs-outside.json")
		original := `{"models":[{"slug":"abs-outside-range"}]}`
		if err := os.WriteFile(outside, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		configPath := filepath.Join(home, ".codex", "config.toml")
		text := "model_catalog_json = " + tomlString(outside) + "\n" + readFile(t, configPath)
		if err := os.WriteFile(configPath, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		_, stderr, code := renderConfig(t, testServer.URL)
		if code != 0 {
			t.Fatalf("exit code %d", code)
		}
		if !strings.Contains(stderr, "CODEX_HOME") && !strings.Contains(stderr, "outside") {
			t.Errorf("expected catalog path warning, got %q", stderr)
		}
		if got := readFile(t, outside); got != original {
			t.Fatalf("catalog outside CODEX_HOME was modified: %s", got)
		}
	})

	t.Run("symlink catalog", func(t *testing.T) {
		home := setupTest(t)
		catalogPath := filepath.Join(home, ".codex", "models.json")
		outside := filepath.Join(home, "outside-link-target.json")
		original := `{"models":[{"slug":"symlink-outside-range"}]}`
		if err := os.WriteFile(outside, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(catalogPath)
		if err := os.Symlink(outside, catalogPath); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		_, stderr, code := renderConfig(t, testServer.URL)
		if code != 0 {
			t.Fatalf("exit code %d", code)
		}
		if !strings.Contains(strings.ToLower(stderr), "symlink") && !strings.Contains(stderr, "link") {
			t.Errorf("expected symlink warning, got %q", stderr)
		}
		if got := readFile(t, outside); got != original {
			t.Fatalf("symlinked catalog target was modified: %s", got)
		}
		if info, err := os.Lstat(catalogPath); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("catalog symlink was replaced: %v, %v", info, err)
		}
	})
}

func TestInvalidBaseURLIsRejectedWithoutWritesOrSecrets(t *testing.T) {
	home := setupTest(t)
	host := strings.TrimPrefix(testServer.URL, "http://")
	before := takeSnapshot(t, home)
	_, stderr, code := renderConfig(t, "http://user:very-secret@"+host)
	if code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if !strings.Contains(strings.ToLower(stderr), "warning") {
		t.Errorf("expected warning, got %q", stderr)
	}
	if strings.Contains(stderr, "very-secret") {
		t.Fatalf("credentials leaked to stderr: %q", stderr)
	}
	if after := takeSnapshot(t, home); !reflect.DeepEqual(before, after) {
		t.Fatal("files changed for invalid MAGPIE_BASE_URL")
	}
	for _, base := range []string{
		testServer.URL + "?token=secret",
		testServer.URL + "#fragment",
	} {
		_, stderr, code := renderConfig(t, base)
		if code != 0 {
			t.Fatalf("exit code %d for %s", code, base)
		}
		if !strings.Contains(strings.ToLower(stderr), "warning") {
			t.Errorf("expected warning for %s, got %q", base, stderr)
		}
		if after := takeSnapshot(t, home); !reflect.DeepEqual(before, after) {
			t.Fatalf("files changed for invalid base %s", base)
		}
	}
}

func TestModelFetchDoesNotFollowRedirects(t *testing.T) {
	home := setupTest(t)
	var hits int
	target := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		hits++
		writer.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, target.URL+"/v1/models", http.StatusFound)
	}))
	defer redirect.Close()
	_, stderr, code := renderConfig(t, redirect.URL)
	if code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if hits != 0 {
		t.Fatalf("redirect target was requested %d times", hits)
	}
	if !strings.Contains(stderr, "HTTP Error 302") {
		t.Errorf("expected redirect warning, got %q", stderr)
	}
	if !fileExists(filepath.Join(home, ".codex", "config.toml")) {
		t.Fatal("codex config missing")
	}
}

func TestBaseURLWithV1AndTrailingSlashIsNormalized(t *testing.T) {
	home := setupTest(t)
	if _, stderr, code := renderConfig(t, testServer.URL+"/v1/"); code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
	requireString(t, cfg, "model_providers.magpie.base_url", testServer.URL+"/v1", "normalized base")
	for _, pair := range MCPServers {
		requireString(t, cfg, "mcp_servers."+pair.Name+".url", testServer.URL+pair.Path, "normalized MCP url")
	}
}

func TestWithoutAPIKeyOmitsAuthButRendersEntries(t *testing.T) {
	home := setupTest(t)
	t.Setenv("MAGPIE_API_KEY", "")
	if _, stderr, code := renderConfig(t, testServer.URL); code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	servers := yamlInsertItems(t, filepath.Join(home, ".dsh", "cordis.patch.yml"))
	cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
	requireMissing(t, cfg, "model_providers.magpie.env_key", "no env_key")
	claude := loadJSONFile(t, filepath.Join(home, ".claude.json"))
	for _, pair := range MCPServers {
		requireMissing(t, servers[pair.Name], "config.headers", "dsh headers omitted")
		requireMissing(t, cfg, "mcp_servers."+pair.Name+".bearer_token_env_var", "codex token env omitted")
		requireMissing(t, claude, "mcpServers."+pair.Name+".headers", "claude headers omitted")
	}
}

func TestWithoutDefaultModelLeavesModelSelectionAlone(t *testing.T) {
	t.Run("preserves existing aliases", func(t *testing.T) {
		home := setupTest(t)
		settingsPath := filepath.Join(home, ".claude", "settings.json")
		settings := loadJSONFile(t, settingsPath)
		envValue, _ := settings.Get("env")
		envMap, ok := envValue.(*Map)
		if !ok {
			t.Fatalf("env is %T, want object", envValue)
		}
		expectedAliases := make(map[string]string, len(ClaudeAliases))
		for index, alias := range ClaudeAliases {
			value := fmt.Sprintf("user-alias-%d", index)
			envMap.Set(alias, value)
			expectedAliases[alias] = value
		}
		writeJSONFile(t, settingsPath, settings)

		t.Setenv("MAGPIE_DEFAULT_MODEL", "")
		if _, stderr, code := renderConfig(t, testServer.URL); code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
		requireString(t, cfg, "model", "user/current", "model untouched")
		requireString(t, cfg, "model_provider", "user", "provider untouched")
		settings = loadJSONFile(t, settingsPath)
		for alias, value := range expectedAliases {
			requireString(t, settings, "env."+alias, value, "existing claude alias untouched")
		}
		requireClaudeModelPicker(t, settings, fixtureClaudePickerWant())
	})

	t.Run("does not invent aliases", func(t *testing.T) {
		home := setupTest(t)
		t.Setenv("MAGPIE_DEFAULT_MODEL", "")
		if _, stderr, code := renderConfig(t, testServer.URL); code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
		for _, alias := range ClaudeAliases {
			requireMissing(t, settings, "env."+alias, "claude alias not invented")
		}
		requireClaudeModelPicker(t, settings, fixtureClaudePickerWant())
		requireString(t, settings, "env.ANTHROPIC_BASE_URL", testServer.URL, "claude base rendered")
	})
}

func TestBrokenDSHPatchDoesNotBlockOtherTools(t *testing.T) {
	home := setupTest(t)
	if err := os.WriteFile(filepath.Join(home, ".dsh", "cordis.patch.yml"), []byte("not: [valid yaml\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := renderConfig(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if !strings.Contains(strings.ToLower(stderr), "warning") {
		t.Errorf("expected warning, got %q", stderr)
	}
	cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
	requireString(t, cfg, "model", testDefault, "codex model")
	settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
	requireString(t, settings, "env.ANTHROPIC_MODEL", testDefault, "claude model")
}

func TestCorruptClaudeUserConfigDoesNotWriteSettings(t *testing.T) {
	home := setupTest(t)
	t.Setenv("MAGPIE_API_KEY", "new-key-must-not-leak")
	claudePath := filepath.Join(home, ".claude.json")
	if err := os.WriteFile(claudePath, []byte("{not valid json"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := takeSnapshot(t, home)
	_, stderr, code := renderConfig(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if !strings.Contains(strings.ToLower(stderr), "warning") {
		t.Errorf("expected warning, got %q", stderr)
	}
	settingsPath := filepath.Join(home, ".claude", "settings.json")
	if strings.Contains(readFile(t, settingsPath), "new-key-must-not-leak") {
		t.Fatal("settings.json was rewritten despite corrupt ~/.claude.json")
	}
	after := takeSnapshot(t, home)
	for _, path := range []string{filepath.Join(".claude", "settings.json"), ".claude.json"} {
		if before[path] != after[path] {
			t.Errorf("%s changed despite corrupt Claude user config", path)
		}
	}
}

func TestCustomMCPFieldsAndHeadersArePreserved(t *testing.T) {
	t.Run("with api key", func(t *testing.T) {
		home := setupTest(t)
		prepareCustomMCPFixture(t, home)
		if _, stderr, code := renderConfig(t, testServer.URL); code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		assertCustomMCPFixture(t, home, true)
		afterFirst := takeSnapshot(t, home)
		if _, stderr, code := renderConfig(t, testServer.URL); code != 0 {
			t.Fatalf("second exit code %d: %s", code, stderr)
		}
		if afterSecond := takeSnapshot(t, home); !reflect.DeepEqual(afterFirst, afterSecond) {
			t.Fatal("custom MCP fixture render is not idempotent")
		}
	})
	t.Run("without api key", func(t *testing.T) {
		home := setupTest(t)
		t.Setenv("MAGPIE_API_KEY", "")
		prepareCustomMCPFixture(t, home)
		_, stderr, code := renderConfig(t, testServer.URL)
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		if !strings.Contains(strings.ToLower(stderr), "warning") {
			t.Errorf("expected credential conflict warning, got %q", stderr)
		}
		assertCustomMCPFixture(t, home, false)
	})
}

func prepareCustomMCPFixture(t *testing.T, home string) {
	t.Helper()
	globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
	text := "# user global comment: keep me\n" +
		"- insert:\n" +
		"    - id: mcp-magpie-web-search\n" +
		"      name: '@deepseek-ai/dsh-mcp-client'\n" +
		"      customTopLevel: keep-me\n" +
		"      config:\n" +
		"        serverName: magpie-web-search\n" +
		"        transport: streamable-http\n" +
		"        url: https://old.example/mcp/magpie/web-search\n" +
		"        timeoutMs: 1500\n" +
		"        headers:\n" +
		"          Authorization: Bearer old-token\n" +
		"          X-Dsh-Custom: keep-dsh\n"
	if err := os.WriteFile(globalPath, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	codexPath := filepath.Join(home, ".codex", "config.toml")
	codexText := readFile(t, codexPath)
	codexText = strings.Replace(codexText,
		`http_headers = { Authorization = "Bearer old-token" }`,
		`http_headers = { Authorization = "Bearer old-token", "X-Codex-Custom" = "keep-codex" }`, 1)
	codexText += "\n[mcp_servers.magpie-vision]\n" +
		`url = "https://old.example/mcp/magpie/vision"` + "\n" +
		"startup_timeout_sec = 9\n\n" +
		"[mcp_servers.magpie-vision.http_headers]\n" +
		`Authorization = "Bearer old-token"` + "\n" +
		`X-Vision-Custom = "keep-vision"` + "\n"
	if err := os.WriteFile(codexPath, []byte(codexText), 0o644); err != nil {
		t.Fatal(err)
	}
	claudePath := filepath.Join(home, ".claude.json")
	claude := loadJSONFile(t, claudePath)
	serversValue, _ := claude.Get("mcpServers")
	servers, _ := serversValue.(*Map)
	entryValue, _ := servers.Get("magpie-vision")
	entry, _ := entryValue.(*Map)
	entry.Set("timeout", 42)
	headersValue, _ := entry.Get("headers")
	headers, _ := headersValue.(*Map)
	headers.Set("X-Claude-Custom", "keep-claude")
	if err := os.WriteFile(claudePath, []byte(dumpJSON(claude)), 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertCustomMCPFixture(t *testing.T, home string, withKey bool) {
	t.Helper()
	servers := yamlInsertItems(t, filepath.Join(home, ".dsh", "cordis.patch.yml"))
	item := servers["magpie-web-search"]
	if item == nil {
		t.Fatal("missing dsh web-search item")
	}
	requireString(t, item, "customTopLevel", "keep-me", "dsh custom top-level field")
	requireNumber(t, item, "config.timeoutMs", 1500, "dsh custom config field")
	requireString(t, item, "config.headers.X-Dsh-Custom", "keep-dsh", "dsh custom header")
	if withKey {
		authValue, _ := getPath(item, "config.headers.Authorization")
		if _, ok := authValue.(JsExpr); !ok {
			t.Errorf("dsh Authorization is %T, want JsExpr", authValue)
		}
	} else {
		requireMissing(t, item, "config.headers.Authorization", "dsh auth removed without key")
	}

	cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
	requireString(t, cfg, "mcp_servers.magpie-web-search.http_headers.X-Codex-Custom", "keep-codex", "codex inline custom header")
	requireString(t, cfg, "mcp_servers.magpie-vision.http_headers.X-Vision-Custom", "keep-vision", "codex nested custom header")
	if withKey {
		requireString(t, cfg, "mcp_servers.magpie-web-search.url", testServer.URL+"/mcp/magpie/web-search", "codex inline URL updated")
		requireString(t, cfg, "mcp_servers.magpie-vision.url", testServer.URL+"/mcp/magpie/vision", "codex nested URL updated")
		requireMissing(t, cfg, "mcp_servers.magpie-web-search.http_headers.Authorization", "codex inline auth removed")
		requireMissing(t, cfg, "mcp_servers.magpie-vision.http_headers.Authorization", "codex nested auth removed")
		requireString(t, cfg, "mcp_servers.magpie-web-search.bearer_token_env_var", "MAGPIE_API_KEY", "codex env ref")
	} else {
		// Changing the address while a handwritten Authorization header exists
		// must skip the conflicting entry instead of carrying the old token to
		// the new gateway.
		requireString(t, cfg, "mcp_servers.magpie-web-search.url", "https://old.example/mcp/magpie/web-search", "conflicting codex inline URL kept")
		requireString(t, cfg, "mcp_servers.magpie-vision.url", "https://old.example/mcp/magpie/vision", "conflicting codex nested URL kept")
		requireString(t, cfg, "mcp_servers.magpie-web-search.http_headers.Authorization", "Bearer old-token", "codex inline auth preserved")
		requireString(t, cfg, "mcp_servers.magpie-vision.http_headers.Authorization", "Bearer old-token", "codex nested auth preserved")
		requireMissing(t, cfg, "mcp_servers.magpie-web-search.bearer_token_env_var", "codex env ref omitted")
	}

	claude := loadJSONFile(t, filepath.Join(home, ".claude.json"))
	requireNumber(t, claude, "mcpServers.magpie-vision.timeout", 42, "claude custom field")
	requireString(t, claude, "mcpServers.magpie-vision.headers.X-Claude-Custom", "keep-claude", "claude custom header")
	if withKey {
		requireString(t, claude, "mcpServers.magpie-vision.headers.Authorization", "Bearer "+testKey, "claude auth replaced")
	} else {
		requireMissing(t, claude, "mcpServers.magpie-vision.headers.Authorization", "claude auth removed")
	}
	// The stale plaintext token must not survive in any managed entry file.
	// (Without an API key the legacy renderer leaves the provider-level
	// experimental_bearer_token alone, so only check Codex when the key is set.)
	stalePaths := []string{
		filepath.Join(home, ".dsh", "cordis.patch.yml"),
		filepath.Join(home, ".claude.json"),
	}
	if withKey {
		stalePaths = append(stalePaths, filepath.Join(home, ".codex", "config.toml"))
	}
	for _, path := range stalePaths {
		if strings.Contains(readFile(t, path), "old-token") {
			t.Errorf("stale token remains in %s", path)
		}
	}
}

func TestLegacyEntryAllowsPathEndingInMe(t *testing.T) {
	home := setupTest(t)
	base := testServer.URL + "/proxy/me"
	_, stderr, code := renderConfig(t, base)
	if code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if strings.Contains(stderr, "invalid MAGPIE_BASE_URL") {
		t.Fatalf("legacy entry rejected /me path prefix: %q", stderr)
	}
	cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
	requireString(t, cfg, "model_providers.magpie.base_url", base+"/v1", "codex base with /me prefix")
	for _, pair := range MCPServers {
		requireString(t, cfg, "mcp_servers."+pair.Name+".url", base+pair.Path, "codex MCP with /me prefix")
	}
}

func TestOldEntryHTTPClientHonorsEnvironmentProxy(t *testing.T) {
	command := exec.Command(os.Args[0], "-test.run=^TestProxyHelperProcess$")
	command.Env = buildTestEnv(map[string]string{
		"MAGPIE_PROXY_HELPER": "1",
		"HTTP_PROXY":          "http://proxy.example:3128",
		"HTTPS_PROXY":         "http://secure-proxy.example:3129",
		"NO_PROXY":            "no-proxy.example",
		"http_proxy":          "",
		"https_proxy":         "",
		"no_proxy":            "",
		"ALL_PROXY":           "",
		"all_proxy":           "",
	})
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("proxy helper failed: %v\n%s", err, output)
	}
}

func TestProxyHelperProcess(t *testing.T) {
	if os.Getenv("MAGPIE_PROXY_HELPER") != "1" {
		t.Skip("subprocess helper")
	}
	client := newHTTPClient()
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport.Proxy == nil {
		t.Fatal("renderer HTTP client has no environment proxy function")
	}
	cases := []struct {
		target string
		want   string
	}{
		{"http://magpie.example/v1/models", "http://proxy.example:3128"},
		{"https://magpie.example/v1/models", "http://secure-proxy.example:3129"},
		{"http://no-proxy.example/v1/models", ""},
	}
	for _, testCase := range cases {
		request, err := http.NewRequest(http.MethodGet, testCase.target, nil)
		if err != nil {
			t.Fatal(err)
		}
		proxyURL, err := transport.Proxy(request)
		if err != nil {
			t.Fatalf("proxy lookup for %s: %v", testCase.target, err)
		}
		got := ""
		if proxyURL != nil {
			got = proxyURL.String()
		}
		if got != testCase.want {
			t.Errorf("proxy for %s = %q, want %q", testCase.target, got, testCase.want)
		}
	}
	if transport.TLSClientConfig == nil || transport.TLSClientConfig.MinVersion < tls.VersionTLS12 {
		t.Errorf("TLS minimum version = %v, want TLS 1.2 or newer", transport.TLSClientConfig)
	}
}

func TestCodexNoKeyKeepsHandwrittenHeadersAtSameAddress(t *testing.T) {
	home := setupTest(t)
	t.Setenv("MAGPIE_API_KEY", "")
	configPath := filepath.Join(home, ".codex", "config.toml")
	text := strings.ReplaceAll(readFile(t, configPath), "https://old.example", testServer.URL)
	text = strings.Replace(text,
		`http_headers = { Authorization = "Bearer old-token" }`,
		`http_headers = { Authorization = "Bearer handwritten-token", "X-Custom" = "keep" }`, 1)
	if err := os.WriteFile(configPath, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, stderr, code := renderConfig(t, testServer.URL); code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	cfg := loadTOMLFile(t, configPath)
	requireString(t, cfg, "mcp_servers.magpie-web-search.http_headers.Authorization", "Bearer handwritten-token", "handwritten inline auth kept")
	requireString(t, cfg, "mcp_servers.magpie-web-search.http_headers.X-Custom", "keep", "custom inline header kept")
	requireString(t, cfg, "mcp_servers.magpie-hub.http_headers.Authorization", "Bearer old-token", "same-address hub auth kept")
	requireString(t, cfg, "model_providers.magpie.experimental_bearer_token", "old-token", "same-address provider token kept")
	for _, pair := range MCPServers {
		requireMissing(t, cfg, "mcp_servers."+pair.Name+".bearer_token_env_var", "no managed env ref without key")
	}
	requireMissing(t, cfg, "model_providers.magpie.env_key", "no managed provider env ref without key")
}

func TestNoKeyAddressChangeSkipsCredentialConflicts(t *testing.T) {
	home := setupTest(t)
	t.Setenv("MAGPIE_API_KEY", "")
	_, stderr, code := renderConfig(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	if !strings.Contains(strings.ToLower(stderr), "warning") {
		t.Fatalf("expected conflict warning, got %q", stderr)
	}
	cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
	requireString(t, cfg, "model_providers.magpie.base_url", "https://old.example/v1", "conflicting provider base kept")
	requireString(t, cfg, "model_providers.magpie.experimental_bearer_token", "old-token", "conflicting provider token kept")
	requireString(t, cfg, "mcp_servers.magpie-web-search.url", "https://old.example/mcp/magpie/web-search", "conflicting web-search URL kept")
	requireString(t, cfg, "mcp_servers.magpie-web-search.http_headers.Authorization", "Bearer old-token", "conflicting web-search auth kept")
	requireString(t, cfg, "mcp_servers.magpie-hub.url", "https://old.example/mcp/magpie/hub", "conflicting hub URL kept")
	requireString(t, cfg, "mcp_servers.magpie-hub.http_headers.Authorization", "Bearer old-token", "conflicting hub auth kept")
	requireString(t, cfg, "mcp_servers.magpie-image-gen.url", testServer.URL+"/mcp/magpie/image", "new image MCP uses new URL")
	requireString(t, cfg, "mcp_servers.magpie-vision.url", testServer.URL+"/mcp/magpie/vision", "new vision MCP uses new URL")

	settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
	requireString(t, settings, "env.ANTHROPIC_BASE_URL", "https://old.example", "conflicting Claude base kept")
	requireString(t, settings, "env.ANTHROPIC_AUTH_TOKEN", "old-token", "conflicting Claude token kept")
	for _, alias := range ClaudeAliases {
		requireString(t, settings, "env."+alias, testDefault, "safe Claude alias updated")
	}
	claudeUser := loadJSONFile(t, filepath.Join(home, ".claude.json"))
	requireString(t, claudeUser, "mcpServers.magpie-vision.url", testServer.URL+"/mcp/magpie/vision", "Claude MCP URL updated after auth removal")
	requireMissing(t, claudeUser, "mcpServers.magpie-vision.headers.Authorization", "Claude MCP auth removed without key")
}

func renderConfigWithLimit(t *testing.T, base string, limit int64) (string, string, int) {
	t.Helper()
	t.Setenv("MAGPIE_BASE_URL", base)
	cfg := LoadConfig()
	cfg.MaxModelsResponseBytes = limit
	var stdout, stderr bytes.Buffer
	cfg.Stdout = &stdout
	cfg.Stderr = &stderr
	code := Run(cfg)
	return stdout.String(), stderr.String(), code
}

func dshModelIDs(t *testing.T, home string) map[string]bool {
	t.Helper()
	entries := yamlEntries(t, filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml"))
	magpie := valueAt(t, entries["llm-pi-ai"], "config.providers.magpie")
	modelsList, _ := valueAt(t, magpie, "models").([]any)
	ids := make(map[string]bool)
	for _, raw := range modelsList {
		if model, ok := raw.(*Map); ok {
			if id, ok := model.GetString("id"); ok {
				ids[id] = true
			}
		}
	}
	return ids
}

func TestModelFetchRejectsTrailingData(t *testing.T) {
	home := setupTest(t)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write(append(append([]byte(nil), testModelsJSON...), []byte(" trailing-garbage")...))
	}))
	defer server.Close()
	_, stderr, code := renderConfigWithLimit(t, server.URL, 0)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	if !strings.Contains(strings.ToLower(stderr), "warning") {
		t.Fatalf("expected warning, got %q", stderr)
	}
	ids := dshModelIDs(t, home)
	if ids["group/glm-5.3-flash"] {
		t.Fatal("models from a response with trailing data were accepted")
	}
	if !ids["user/magpie-only-model"] || !ids[testDefault] {
		t.Fatalf("existing/default models lost: %v", ids)
	}
}

func TestModelFetchResponseLimit(t *testing.T) {
	t.Run("over configured limit is rejected", func(t *testing.T) {
		home := setupTest(t)
		_, stderr, code := renderConfigWithLimit(t, testServer.URL, int64(len(testModelsJSON)-1))
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		if !strings.Contains(stderr, "configured limit") {
			t.Fatalf("expected limit warning, got %q", stderr)
		}
		if dshModelIDs(t, home)["group/glm-5.3-flash"] {
			t.Fatal("oversized model response was accepted")
		}
	})

	t.Run("response exactly at the limit is accepted", func(t *testing.T) {
		home := setupTest(t)
		_, stderr, code := renderConfigWithLimit(t, testServer.URL, int64(len(testModelsJSON)))
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		if strings.Contains(stderr, "could not fetch the model list") || strings.Contains(stderr, "configured limit") {
			t.Fatalf("exact-limit response rejected: %q", stderr)
		}
		if !dshModelIDs(t, home)["group/glm-5.3-flash"] {
			t.Fatal("exact-limit model response was not accepted")
		}
	})

	t.Run("legacy entry has no fixed 8 MiB cap", func(t *testing.T) {
		home := setupTest(t)
		big := strings.Repeat("x", 8<<20+128)
		body := `{"data":[{"id":"group/glm-5.3-flash","description":"` + big + `"}]}`
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write([]byte(body))
		}))
		defer server.Close()
		_, stderr, code := renderConfigWithLimit(t, server.URL, 0)
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		if !dshModelIDs(t, home)["group/glm-5.3-flash"] {
			t.Fatalf("legacy entry rejected a response over 8 MiB: %s", stderr)
		}
	})
}

func TestCodexTomlEditsUseParsedPathsAndPreserveComments(t *testing.T) {
	home := setupTest(t)
	configPath := filepath.Join(home, ".codex", "config.toml")
	text := readFile(t, configPath)
	text = "developer_instructions = \"\"\"\nExample text:\nmodel = \"example/keep-inside-string\"\nmodel_provider = \"example-provider\"\n\"\"\"\n" + text
	text = strings.Replace(text,
		`base_url = "https://old.example/v1"`,
		`base_url = "https://old.example/v1" # keep provider url comment`, 1)
	text = strings.Replace(text,
		`url = "https://old.example/mcp/magpie/web-search"`,
		`url = "https://old.example/mcp/magpie/web-search" # keep mcp url comment`, 1)
	text = strings.Replace(text,
		`http_headers = { Authorization = "Bearer old-token" }`+"\n# user comment after magpie web-search: keep me",
		"http_headers.Authorization = \"Bearer old-token\"\n"+
			"http_headers.X-Point-Custom = \"keep-point\"\n"+
			"# user comment after magpie web-search: keep me", 1)
	text = strings.Replace(text,
		`http_headers = { Authorization = "Bearer old-token" }`+"\n# user comment after magpie hub: keep me",
		"[mcp_servers.magpie-hub.http_headers]\n"+
			"Authorization = \"Bearer old-token\"\n"+
			"X-Nested-Custom = \"keep-nested\"\n"+
			"# user comment after magpie hub: keep me", 1)
	if err := os.WriteFile(configPath, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, stderr, code := renderConfig(t, testServer.URL); code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	rendered := readFile(t, configPath)
	for _, snippet := range []string{
		`model = "example/keep-inside-string"`,
		`model_provider = "example-provider"`,
		"# keep provider url comment",
		"# keep mcp url comment",
		"# user comment after magpie web-search: keep me",
		"# user comment after magpie hub: keep me",
	} {
		if !strings.Contains(rendered, snippet) {
			t.Errorf("rendered config lost %q:\n%s", snippet, rendered)
		}
	}
	cfg := loadTOMLFile(t, configPath)
	requireString(t, cfg, "model", testDefault, "top-level model updated")
	requireString(t, cfg, "model_provider", "magpie", "top-level provider updated")
	requireNumber(t, cfg, "model_context_window", 1048576, "top-level context updated")
	requireString(t, cfg, "model_providers.magpie.base_url", testServer.URL+"/v1", "provider base updated")
	requireString(t, cfg, "model_providers.magpie.wire_api", "responses", "provider wire_api")
	requireString(t, cfg, "model_providers.magpie.env_key", "MAGPIE_API_KEY", "provider env_key")
	requireMissing(t, cfg, "model_providers.magpie.experimental_bearer_token", "provider plaintext removed")
	requireNumber(t, cfg, "model_providers.magpie.request_max_retries", 3, "provider custom key kept")

	requireString(t, cfg, "mcp_servers.magpie-web-search.url", testServer.URL+"/mcp/magpie/web-search", "web-search URL updated")
	requireMissing(t, cfg, "mcp_servers.magpie-web-search.http_headers.Authorization", "point-style Authorization removed")
	requireString(t, cfg, "mcp_servers.magpie-web-search.http_headers.X-Point-Custom", "keep-point", "point-style custom header kept")
	requireString(t, cfg, "mcp_servers.magpie-web-search.bearer_token_env_var", "MAGPIE_API_KEY", "web-search env ref")

	requireString(t, cfg, "mcp_servers.magpie-hub.url", testServer.URL+"/mcp/magpie/hub", "hub URL updated")
	requireMissing(t, cfg, "mcp_servers.magpie-hub.http_headers.Authorization", "nested Authorization removed")
	requireString(t, cfg, "mcp_servers.magpie-hub.http_headers.X-Nested-Custom", "keep-nested", "nested custom header kept")
	requireString(t, cfg, "mcp_servers.magpie-hub.bearer_token_env_var", "MAGPIE_API_KEY", "hub env ref")
	requireNumber(t, cfg, "mcp_servers.magpie-web-search.startup_timeout_sec", 42, "web-search custom key kept")
}

func TestTomlPatcherRejectsNonManagedReadbackChanges(t *testing.T) {
	originalText := strings.Join([]string{
		`model = "user/current"`,
		`approval_policy = "never"`,
		``,
		`[model_providers.magpie]`,
		`base_url = "https://old.example/v1"`,
		`request_max_retries = 3`,
		``,
	}, "\n")
	original, err := parseTOMLDocument(originalText)
	if err != nil {
		t.Fatal(err)
	}
	document, err := parseTOMLForEdit(originalText)
	if err != nil {
		t.Fatal(err)
	}
	patcher := newTOMLPatcher(document, original)
	patcher.recordTouched([]string{"model_providers", "magpie", "base_url"})

	changedText := strings.Replace(originalText, `approval_policy = "never"`, `approval_policy = "on-request"`, 1)
	changed, err := parseTOMLDocument(changedText)
	if err != nil {
		t.Fatal(err)
	}
	if err := patcher.verifyNonManaged(changed); err == nil {
		t.Fatal("verifyNonManaged accepted a change to an unmanaged field")
	}

	managedText := strings.Replace(originalText, `https://old.example/v1`, `https://new.example/v1`, 1)
	managed, err := parseTOMLDocument(managedText)
	if err != nil {
		t.Fatal(err)
	}
	if err := patcher.verifyNonManaged(managed); err != nil {
		t.Fatalf("verifyNonManaged rejected a managed-only change: %v", err)
	}
}

func TestCodexDottedManagedKeysAreUpdatedInPlace(t *testing.T) {
	home := setupTest(t)
	configPath := filepath.Join(home, ".codex", "config.toml")
	text := strings.Join([]string{
		`model = "user/current"`,
		`model_provider = "user"`,
		`model_context_window = 4096`,
		`model_providers.magpie.base_url = "https://old.example/v1" # dotted provider comment`,
		`model_providers.magpie.request_max_retries = 3`,
		`mcp_servers.magpie-web-search.url = "https://old.example/mcp/magpie/web-search" # dotted mcp comment`,
		`mcp_servers.magpie-web-search.startup_timeout_sec = 42`,
		``,
		`[tools]`,
		`web_search = false`,
		``,
	}, "\n")
	if err := os.WriteFile(configPath, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, stderr, code := renderConfig(t, testServer.URL); code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	rendered := readFile(t, configPath)
	for _, comment := range []string{"# dotted provider comment", "# dotted mcp comment"} {
		if !strings.Contains(rendered, comment) {
			t.Errorf("dotted comment lost %q:\n%s", comment, rendered)
		}
	}
	cfg := loadTOMLFile(t, configPath)
	requireString(t, cfg, "model", testDefault, "dotted top-level model")
	requireString(t, cfg, "model_providers.magpie.base_url", testServer.URL+"/v1", "dotted provider base")
	requireString(t, cfg, "model_providers.magpie.wire_api", "responses", "dotted provider wire_api")
	requireNumber(t, cfg, "model_providers.magpie.request_max_retries", 3, "dotted provider custom key")
	requireString(t, cfg, "mcp_servers.magpie-web-search.url", testServer.URL+"/mcp/magpie/web-search", "dotted mcp URL")
	requireString(t, cfg, "mcp_servers.magpie-web-search.bearer_token_env_var", "MAGPIE_API_KEY", "dotted mcp env ref")
	requireNumber(t, cfg, "mcp_servers.magpie-web-search.startup_timeout_sec", 42, "dotted mcp custom key")
	for _, pair := range MCPServers {
		requireString(t, cfg, "mcp_servers."+pair.Name+".url", testServer.URL+pair.Path, "all MCP URLs rendered")
	}
}

func writeMinimalCodexCatalog(t *testing.T, home string) string {
	t.Helper()
	path := filepath.Join(home, ".codex", "models.json")
	content := "{\n  \"models\": [\n    {\"slug\": \"user/current\", \"display_name\": \"User Current\"}\n  ]\n}\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return content
}

func TestCodexCorruptCatalogStopsAllCodexWrites(t *testing.T) {
	cases := []struct {
		name        string
		content     string
		warningPart string
	}{
		{"invalid JSON", "{not-json", "cannot update the Codex model catalog"},
		{"not an object", "[]\n", "catalog is not a JSON object"},
		{"merge failure", "{\"models\": {}}\n", "catalog has no models array"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := setupTest(t)
			catalogPath := filepath.Join(home, ".codex", "models.json")
			if err := os.WriteFile(catalogPath, []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			configPath := filepath.Join(home, ".codex", "config.toml")
			originalConfig := readFile(t, configPath)
			_, stderr, code := renderConfig(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if !strings.Contains(stderr, tc.warningPart) {
				t.Fatalf("expected warning containing %q, got %q", tc.warningPart, stderr)
			}
			if got := readFile(t, configPath); got != originalConfig {
				t.Fatalf("config.toml was modified despite corrupt catalog:\n%s", got)
			}
			if got := readFile(t, catalogPath); got != tc.content {
				t.Fatalf("corrupt catalog was overwritten: %q", got)
			}
			if !dshModelIDs(t, home)["group/glm-5.3-flash"] {
				t.Fatal("DSH was not rendered after a Codex catalog error")
			}
			settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
			requireString(t, settings, "env.ANTHROPIC_BASE_URL", testServer.URL, "Claude rendered after Codex catalog error")
		})
	}
}

func TestCodexInvalidTomlCandidateLeavesCatalogUntouched(t *testing.T) {
	home := setupTest(t)
	catalogPath := filepath.Join(home, ".codex", "models.json")
	originalCatalog := writeMinimalCodexCatalog(t, home)
	configPath := filepath.Join(home, ".codex", "config.toml")
	originalConfig := strings.Join([]string{
		`model = "user/current"`,
		`model_provider = "user"`,
		`model_providers = "conflict"`,
		``,
	}, "\n")
	if err := os.WriteFile(configPath, []byte(originalConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := renderConfig(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	if !strings.Contains(stderr, "refusing to write invalid TOML") {
		t.Fatalf("expected invalid TOML warning, got %q", stderr)
	}
	if got := readFile(t, configPath); got != originalConfig {
		t.Fatalf("invalid config.toml candidate was written:\n%s", got)
	}
	if got := readFile(t, catalogPath); got != originalCatalog {
		t.Fatalf("catalog changed although config.toml was rejected:\n%s", got)
	}
	if !dshModelIDs(t, home)["group/glm-5.3-flash"] {
		t.Fatal("DSH was not rendered after a Codex TOML error")
	}
	settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
	requireString(t, settings, "env.ANTHROPIC_BASE_URL", testServer.URL, "Claude rendered after Codex TOML error")
}

func TestCodexMissingCatalogTemplateFailureStillRendersToml(t *testing.T) {
	home := setupTest(t)
	catalogPath := filepath.Join(home, ".codex", "models.json")
	if err := os.Remove(catalogPath); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	configPath := filepath.Join(home, ".codex", "config.toml")
	_, stderr, code := renderConfig(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	if !strings.Contains(stderr, "cannot update the Codex model catalog") {
		t.Fatalf("expected catalog warning, got %q", stderr)
	}
	if _, err := os.Stat(catalogPath); !os.IsNotExist(err) {
		t.Fatalf("catalog should not be created when template generation fails: %v", err)
	}
	cfg := loadTOMLFile(t, configPath)
	requireString(t, cfg, "model", testDefault, "top-level model rendered without catalog")
	requireString(t, cfg, "model_providers.magpie.base_url", testServer.URL+"/v1", "provider rendered without catalog")
	requireString(t, cfg, "mcp_servers.magpie-web-search.url", testServer.URL+"/mcp/magpie/web-search", "MCP rendered without catalog")
}

func TestParseYAMLRejectsDuplicateKeys(t *testing.T) {
	cases := []string{
		"a: 1\na: 2\n",
		"root:\n  a: 1\n  a: 2\n",
		"list:\n  - id: one\n    id: two\n",
	}
	for _, input := range cases {
		if _, err := parseYAML(input); err == nil {
			t.Errorf("parseYAML accepted duplicate mapping key in %q", input)
		}
	}
}

func TestParseYAMLRejectsNonScalarJsTag(t *testing.T) {
	cases := []string{
		"value: !!js [one, two]\n",
		"value: !!js {nested: true}\n",
	}
	for _, input := range cases {
		if _, err := parseYAML(input); err == nil {
			t.Errorf("parseYAML accepted non-scalar JS tag in %q", input)
		}
	}
	if value, err := parseYAML("value: !!js '() => 1'\n"); err != nil {
		t.Fatalf("scalar JS tag rejected: %v", err)
	} else if root, ok := value.(*Map); !ok {
		t.Fatal("scalar JS document is not a map")
	} else if expr, ok := valueAt(t, root, "value").(JsExpr); !ok || string(expr) != "() => 1" {
		t.Fatalf("scalar JS tag = %#v", valueAt(t, root, "value"))
	}
}

func TestParseYAMLRejectsCyclicAliases(t *testing.T) {
	cases := []string{
		"a: &a\n  self: *a\n",
		"a: &a\n  - *a\n",
	}
	for _, input := range cases {
		if _, err := parseYAML(input); err == nil {
			t.Errorf("parseYAML accepted cyclic alias in %q", input)
		}
	}
}

func TestParseJSONOrderedRejectsDuplicateKeys(t *testing.T) {
	cases := []string{
		`{"a": 1, "a": 2}`,
		`{"outer": {"x": 1, "x": 2}}`,
	}
	for _, input := range cases {
		if _, err := parseJSONOrdered([]byte(input)); err == nil {
			t.Errorf("parseJSONOrdered accepted duplicate key in %s", input)
		}
	}
}

func TestDSHPreservesCommentsInsideManagedProvider(t *testing.T) {
	home := setupTest(t)
	profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	oldBlock := `      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/magpie-only-model
            contextWindow: 4096
          - id: group/deepseek-v4.1-flash
            contextWindow: 1
            maxTokens: 1
        retryPolicy:`
	newBlock := `      magpie:
        # keep provider comment
        apiKeyEnv: OLD_MAGPIE_KEY # keep apiKey comment
        baseURL: https://old.example # keep baseURL comment
        api: openai-completions
        # keep models comment
        models:
          - id: user/magpie-only-model # keep model comment
            # keep model inner comment
            contextWindow: 4096 # keep context comment
            customField: keep-model-custom
          - id: group/deepseek-v4.1-flash
            contextWindow: 1 # keep default context comment
            maxTokens: 1
        retryPolicy:`
	text := readFile(t, profilePath)
	if !strings.Contains(text, oldBlock) {
		t.Fatal("profile fixture does not contain expected magpie block")
	}
	text = strings.Replace(text, oldBlock, newBlock, 1)
	if err := os.WriteFile(profilePath, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, stderr, code := renderConfig(t, testServer.URL); code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	rendered := readFile(t, profilePath)
	for _, comment := range []string{
		"# keep provider comment",
		"# keep apiKey comment",
		"# keep baseURL comment",
		"# keep models comment",
		"# keep model comment",
		"# keep model inner comment",
		"# keep context comment",
		"# keep default context comment",
	} {
		if !strings.Contains(rendered, comment) {
			t.Errorf("DSH provider lost comment %q:\n%s", comment, rendered)
		}
	}
	if !strings.Contains(rendered, "customField: keep-model-custom") {
		t.Errorf("DSH provider lost custom model field:\n%s", rendered)
	}
	entries := yamlEntries(t, profilePath)
	magpie := valueAt(t, entries["llm-pi-ai"], "config.providers.magpie")
	requireString(t, magpie, "baseURL", testServer.URL, "provider baseURL")
	requireString(t, magpie, "apiKeyEnv", "MAGPIE_API_KEY", "provider apiKeyEnv")
	requireNumber(t, magpie, "retryPolicy.maxRetries", 5, "provider custom retryPolicy")
	modelsList, _ := valueAt(t, magpie, "models").([]any)
	if len(modelsList) == 0 {
		t.Fatal("no models rendered")
	}
	first, _ := modelsList[0].(*Map)
	requireString(t, first, "id", testDefault, "default model first")
	requireNumber(t, first, "contextWindow", 1048576, "default model context updated")
	byID := make(map[string]*Map)
	for _, raw := range modelsList {
		if model, ok := raw.(*Map); ok {
			if id, ok := model.GetString("id"); ok {
				byID[id] = model
			}
		}
	}
	requireString(t, byID["user/magpie-only-model"], "customField", "keep-model-custom", "custom model field kept")
	afterFirst := takeSnapshot(t, home)
	if _, stderr, code := renderConfig(t, testServer.URL); code != 0 {
		t.Fatalf("second exit code %d: %s", code, stderr)
	}
	if afterSecond := takeSnapshot(t, home); !reflect.DeepEqual(afterFirst, afterSecond) {
		t.Fatal("DSH provider render is not idempotent")
	}
}

func dshCommentsGlobalFixture() string {
	return `# user global comment: keep me
- insert:
    - id: mcp-user
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: user-mcp
        transport: streamable-http
        url: https://user.example/mcp
    - id: mcp-magpie-web-search
      # keep mcp item comment
      name: '@deepseek-ai/dsh-mcp-client' # keep name comment
      config:
        # keep config comment
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search # keep url comment
        timeoutMs: 1500 # keep custom comment
        headers:
          # keep headers comment
          Authorization: Bearer old-token # keep auth comment
          X-Dsh-Custom: keep-dsh # keep custom header comment
`
}

func TestDSHPreservesCommentsInsideMCPItems(t *testing.T) {
	for _, withKey := range []bool{true, false} {
		name := "without api key"
		if withKey {
			name = "with api key"
		}
		t.Run(name, func(t *testing.T) {
			home := setupTest(t)
			if !withKey {
				t.Setenv("MAGPIE_API_KEY", "")
			}
			globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
			if err := os.WriteFile(globalPath, []byte(dshCommentsGlobalFixture()), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, stderr, code := renderConfig(t, testServer.URL); code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			rendered := readFile(t, globalPath)
			for _, comment := range []string{
				"# keep mcp item comment",
				"# keep name comment",
				"# keep config comment",
				"# keep url comment",
				"# keep custom comment",
				"# keep headers comment",
				"# keep custom header comment",
			} {
				if !strings.Contains(rendered, comment) {
					t.Errorf("DSH MCP item lost comment %q:\n%s", comment, rendered)
				}
			}
			if withKey && !strings.Contains(rendered, "# keep auth comment") {
				t.Errorf("DSH MCP item lost replaced Authorization comment:\n%s", rendered)
			}
			servers := yamlInsertItems(t, globalPath)
			item := servers["magpie-web-search"]
			if item == nil {
				t.Fatal("missing dsh web-search item")
			}
			requireString(t, item, "config.url", testServer.URL+"/mcp/magpie/web-search", "web-search URL")
			requireNumber(t, item, "config.timeoutMs", 1500, "custom timeout kept")
			requireString(t, item, "config.headers.X-Dsh-Custom", "keep-dsh", "custom header kept")
			requireString(t, item, "config.serverName", "magpie-web-search", "server name kept")
			if enabled, ok := valueAt(t, item, "config.failOnStartupError").(bool); !ok || enabled {
				t.Errorf("failOnStartupError = %#v, want false", valueAt(t, item, "config.failOnStartupError"))
			}
			authValue, hasAuth := getPath(item, "config.headers.Authorization")
			if withKey {
				if expr, ok := authValue.(JsExpr); !ok || !strings.Contains(string(expr), "MAGPIE_API_KEY") {
					t.Errorf("Authorization = %#v, want JsExpr", authValue)
				}
			} else if hasAuth {
				t.Errorf("Authorization not removed without key: %#v", authValue)
			}
			afterFirst := takeSnapshot(t, home)
			if _, stderr, code := renderConfig(t, testServer.URL); code != 0 {
				t.Fatalf("second exit code %d: %s", code, stderr)
			}
			if afterSecond := takeSnapshot(t, home); !reflect.DeepEqual(afterFirst, afterSecond) {
				t.Fatal("DSH MCP render is not idempotent")
			}
		})
	}
}

func TestDSHMCPSubblockParseFailureDoesNotOverwrite(t *testing.T) {
	home := setupTest(t)
	globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
	original := `# user global comment: keep me
- insert:
    - id: mcp-user
      name: &mcp-name '@deepseek-ai/dsh-mcp-client'
      marker: &custom-marker keep-anchor
      config:
        serverName: user-mcp
        transport: streamable-http
        url: https://user.example/mcp
    - id: mcp-magpie-web-search
      name: *mcp-name
      customTopLevel: *custom-marker
      config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
        # keep mcp comment
`
	if err := os.WriteFile(globalPath, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := renderConfig(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	lineWarning, ok := warningLineContaining(stderr, "refusing")
	if !ok {
		t.Fatalf("expected structured refusal warning for unparseable MCP sub-block, got %q", stderr)
	}
	expectedLine := lineOfText(t, original, "name: *mcp-name")
	if locationNeedle := fmt.Sprintf("%s:%d:", globalPath, expectedLine); !strings.Contains(lineWarning, locationNeedle) {
		t.Errorf("warning %q missing file/use line %q", lineWarning, locationNeedle)
	}
	if !strings.Contains(lineWarning, "key insert[id=mcp-magpie-web-search].name:") {
		t.Errorf("warning %q missing indexed key path", lineWarning)
	}
	for _, part := range []string{"warning", "magpie-web-search", "insert[id=mcp-magpie-web-search]", "alias", "remove", "leaving DSH profile unchanged"} {
		needle := strings.ToLower(part)
		if !strings.Contains(strings.ToLower(lineWarning), needle) {
			t.Fatalf("expected structured refusal warning containing %q for unparseable MCP sub-block, got %q", part, lineWarning)
		}
	}
	rendered := readFile(t, globalPath)
	for _, snippet := range []string{
		"name: *mcp-name",
		"customTopLevel: *custom-marker",
		"url: https://old.example/mcp/magpie/web-search",
		"# keep mcp comment",
	} {
		if !strings.Contains(rendered, snippet) {
			t.Errorf("unparseable MCP item was overwritten; missing %q:\n%s", snippet, rendered)
		}
	}
}

func TestWriteIfChangedDoesNotReusePredictableTempSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "settings.json")
	victim := filepath.Join(dir, "victim.txt")
	if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(victim, []byte("victim"), 0o600); err != nil {
		t.Fatal(err)
	}
	predictable := filepath.Join(dir, fmt.Sprintf(".settings.json.tmp.%d", os.Getpid()))
	if err := os.Symlink(victim, predictable); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	renderer := NewRenderer(Config{})
	changed, err := renderer.writeIfChanged(target, "new", 0o600)
	if err != nil {
		t.Fatalf("writeIfChanged: %v", err)
	}
	if !changed {
		t.Fatal("writeIfChanged reported no change")
	}
	if got := readFile(t, target); got != "new" {
		t.Fatalf("target content = %q, want new", got)
	}
	if info, err := os.Lstat(target); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		t.Fatalf("target is not a regular file after write: %v, %v", info, err)
	}
	if got := readFile(t, victim); got != "victim" {
		t.Fatalf("victim was modified through predictable temp symlink: %q", got)
	}
}

func TestWriteIfChangedRejectsSymlinkTarget(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim.txt")
	if err := os.WriteFile(victim, []byte("victim"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "settings.json")
	if err := os.Symlink(victim, target); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	renderer := NewRenderer(Config{})
	changed, err := renderer.writeIfChanged(target, "new", 0o600)
	if err == nil {
		t.Fatal("writeIfChanged followed and replaced a symlink target")
	}
	if changed {
		t.Fatal("writeIfChanged reported change on symlink rejection")
	}
	if got := readFile(t, victim); got != "victim" {
		t.Fatalf("symlink target victim modified: %q", got)
	}
	if info, err := os.Lstat(target); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("target symlink was replaced: %v, %v", info, err)
	}
}

func TestWriteIfChangedRejectsSymlinkParent(t *testing.T) {
	dir := t.TempDir()
	realDir := filepath.Join(dir, "real")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(dir, "linked")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	target := filepath.Join(linkDir, "settings.json")
	renderer := NewRenderer(Config{})
	changed, err := renderer.writeIfChanged(target, "new", 0o600)
	if err == nil {
		t.Fatal("writeIfChanged wrote through a symlinked parent directory")
	}
	if changed {
		t.Fatal("writeIfChanged reported change on parent symlink rejection")
	}
	if _, statErr := os.Lstat(filepath.Join(realDir, "settings.json")); !os.IsNotExist(statErr) {
		t.Fatalf("file was created through symlinked parent: %v", statErr)
	}
}

func TestWriteIfChangedSeparatesUnchangedFromFailure(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(target, []byte("same"), 0o600); err != nil {
		t.Fatal(err)
	}
	renderer := NewRenderer(Config{})
	changed, err := renderer.writeIfChanged(target, "same", 0o600)
	if err != nil || changed {
		t.Fatalf("unchanged write = (%v, %v), want (false, nil)", changed, err)
	}
	changed, err = renderer.writeIfChanged(dir, "new", 0o600)
	if err == nil {
		t.Fatal("writing over a directory should fail")
	}
	if changed {
		t.Fatal("failed write reported a change")
	}
}

func dshEligiblePackageJSON() string {
	return `{"dsh":{"profile":{"bundles":["@deepseek-ai/dsh-base"]}}}`
}

func TestDSHRejectsSymlinkedProfilesAndPatches(t *testing.T) {
	profileWithExistingMCP := func(t *testing.T, profilePath string) {
		t.Helper()
		text := readFile(t, profilePath)
		text = strings.Replace(text,
			"    provider: deepseek-official\n    model: deepseek-flash",
			"    provider: magpie\n    model: old-default", 1)
		if !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		text += `- insert:
    - id: mcp-magpie-hub
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-hub
        transport: streamable-http
        url: https://old.example/mcp/magpie/hub
`
		if err := os.WriteFile(profilePath, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeLinkedProfile := func(t *testing.T, home, name string, putGlobal bool) (string, string, string) {
		t.Helper()
		outside := filepath.Join(t.TempDir(), "outside-profile")
		if err := os.MkdirAll(outside, 0o755); err != nil {
			t.Fatal(err)
		}
		pkgPath := filepath.Join(outside, "package.json")
		if err := os.WriteFile(pkgPath, []byte(dshEligiblePackageJSON()), 0o644); err != nil {
			t.Fatal(err)
		}
		outsidePatch := filepath.Join(outside, "cordis.patch.yml")
		original := `# outside profile must stay untouched
- id: user-entry
  config: {}
- insert:
    - id: mcp-magpie-image-gen
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-image-gen
        transport: streamable-http
        url: https://old.example/mcp/magpie/image
`
		if err := os.WriteFile(outsidePatch, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(home, ".dsh", "profiles", name)
		if err := os.Symlink(outside, linkDir); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if !putGlobal {
			if err := os.Remove(filepath.Join(home, ".dsh", "cordis.patch.yml")); err != nil {
				t.Fatal(err)
			}
		}
		return linkDir, outsidePatch, pkgPath
	}

	assertLinkedProfileWarning := func(t *testing.T, stderr, linkPath string) {
		t.Helper()
		if got := countLinesContaining(stderr, "[magpie] warning:"); got != 1 {
			t.Fatalf("expected exactly one warning line, got %d: %s", got, stderr)
		}
		for _, part := range []string{"skipping DSH profile", linkPath, "符号链接", "全局补丁", "真实目录", "移除该链接"} {
			if !strings.Contains(stderr, part) {
				t.Errorf("DSH symlink warning missing %q: %s", part, stderr)
			}
		}
	}

	t.Run("profile directory symlink", func(t *testing.T) {
		home := setupTest(t)
		profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
		profileWithExistingMCP(t, profilePath)
		linkDir, outsidePatch, pkgPath := writeLinkedProfile(t, home, "linked-profile", true)
		outsidePatchBefore := readFile(t, outsidePatch)
		outsidePatchMtime := fileMtime(t, outsidePatch)
		pkgBefore := readFile(t, pkgPath)
		pkgMtime := fileMtime(t, pkgPath)
		linkTargetBefore, err := os.Readlink(linkDir)
		if err != nil {
			t.Fatal(err)
		}
		globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")

		_, stderr, code := renderConfig(t, testServer.URL)
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		assertLinkedProfileWarning(t, stderr, linkDir)
		if got := readFile(t, outsidePatch); got != outsidePatchBefore {
			t.Fatalf("symlinked profile patch was modified:\n%s", got)
		}
		if got := fileMtime(t, outsidePatch); got != outsidePatchMtime {
			t.Fatalf("symlinked profile patch mtime changed: %d -> %d", outsidePatchMtime, got)
		}
		if got := readFile(t, pkgPath); got != pkgBefore {
			t.Fatalf("symlinked profile package.json was modified:\n%s", got)
		}
		if got := fileMtime(t, pkgPath); got != pkgMtime {
			t.Fatalf("symlinked profile package.json mtime changed: %d -> %d", pkgMtime, got)
		}
		if got, err := os.Readlink(linkDir); err != nil || got != linkTargetBefore {
			t.Fatalf("symlinked profile link changed: %q (%v), want %q", got, err, linkTargetBefore)
		}

		entries := yamlEntries(t, profilePath)
		llm := entries["llm-pi-ai"]
		if llm == nil {
			t.Fatal("missing llm-pi-ai in real profile")
		}
		requireString(t, valueAt(t, llm, "config.providers.magpie"), "baseURL", testServer.URL, "real profile provider baseURL")
		defaultEntry := entries["agent-default-model"]
		if defaultEntry == nil {
			t.Fatal("missing agent-default-model in real profile")
		}
		requireString(t, defaultEntry, "config.provider", "magpie", "real profile default provider")
		requireString(t, defaultEntry, "config.model", testDefault, "real profile default model")
		profileServers := yamlInsertItems(t, profilePath)
		hub := profileServers["magpie-hub"]
		if hub == nil {
			t.Fatal("real profile missing existing magpie-hub MCP item")
		}
		requireString(t, hub, "config.url", testServer.URL+"/mcp/magpie/hub", "real profile existing MCP url")

		globalServers := yamlInsertItems(t, globalPath)
		for _, server := range []string{"magpie-web-search", "magpie-vision"} {
			item := globalServers[server]
			if item == nil {
				t.Fatalf("existing global MCP item %s disappeared:\n%s", server, readFile(t, globalPath))
			}
			requireString(t, item, "config.url", testServer.URL+mcpPath(server), "existing global MCP "+server)
		}
		if _, exists := globalServers["magpie-image-gen"]; exists {
			t.Fatalf("link-only MCP was supplemented into global patch:\n%s", readFile(t, globalPath))
		}
	})

	t.Run("profile directory symlink does not create absent global patch", func(t *testing.T) {
		home := setupTest(t)
		linkDir, outsidePatch, pkgPath := writeLinkedProfile(t, home, "linked-profile", false)
		outsidePatchBefore := readFile(t, outsidePatch)
		outsidePatchMtime := fileMtime(t, outsidePatch)
		pkgMtime := fileMtime(t, pkgPath)
		globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")

		_, stderr, code := renderConfig(t, testServer.URL)
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		assertLinkedProfileWarning(t, stderr, linkDir)
		if _, err := os.Lstat(globalPath); !os.IsNotExist(err) {
			t.Fatalf("global patch was created despite skipped symlinked profile (err=%v)", err)
		}
		if got := readFile(t, outsidePatch); got != outsidePatchBefore {
			t.Fatalf("symlinked profile patch was modified:\n%s", got)
		}
		if got := fileMtime(t, outsidePatch); got != outsidePatchMtime {
			t.Fatalf("symlinked profile patch mtime changed: %d -> %d", outsidePatchMtime, got)
		}
		if got := fileMtime(t, pkgPath); got != pkgMtime {
			t.Fatalf("symlinked profile package.json mtime changed: %d -> %d", pkgMtime, got)
		}
		entries := yamlEntries(t, filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml"))
		requireString(t, valueAt(t, entries["llm-pi-ai"], "config.providers.magpie"), "baseURL", testServer.URL, "real profile provider still rendered")
	})

	t.Run("no symlink control still supplements missing MCPs", func(t *testing.T) {
		home := setupTest(t)
		profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
		profileWithExistingMCP(t, profilePath)
		_, stderr, code := renderConfig(t, testServer.URL)
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		if strings.Contains(stderr, "skipping DSH profile") {
			t.Fatalf("unexpected DSH symlink warning without symlink: %s", stderr)
		}
		globalServers := yamlInsertItems(t, filepath.Join(home, ".dsh", "cordis.patch.yml"))
		imageGen := globalServers["magpie-image-gen"]
		if imageGen == nil {
			t.Fatal("control run did not supplement missing magpie-image-gen")
		}
		requireString(t, imageGen, "config.url", testServer.URL+"/mcp/magpie/image", "supplemented MCP url")
	})

	t.Run("multica profile symlink is not re-added for creation", func(t *testing.T) {
		home := setupTest(t)
		outside := filepath.Join(t.TempDir(), "outside-multica")
		if err := os.MkdirAll(outside, 0o755); err != nil {
			t.Fatal(err)
		}
		pkgPath := filepath.Join(outside, "package.json")
		if err := os.WriteFile(pkgPath, []byte(dshEligiblePackageJSON()), 0o644); err != nil {
			t.Fatal(err)
		}
		outsidePatch := filepath.Join(outside, "cordis.patch.yml")
		original := "# outside multica profile must stay untouched\n- id: user-entry\n  config: {}\n"
		if err := os.WriteFile(outsidePatch, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		profileDir := filepath.Join(home, ".dsh", "profiles", "multica")
		if err := os.RemoveAll(profileDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, profileDir); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		patchMtime := fileMtime(t, outsidePatch)
		pkgMtime := fileMtime(t, pkgPath)

		_, stderr, code := renderConfig(t, testServer.URL)
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		assertLinkedProfileWarning(t, stderr, profileDir)
		if info, err := os.Lstat(profileDir); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlinked multica profile was replaced: info=%v err=%v", info, err)
		}
		if got := readFile(t, outsidePatch); got != original {
			t.Fatalf("symlinked multica profile patch was modified:\n%s", got)
		}
		if got := fileMtime(t, outsidePatch); got != patchMtime {
			t.Fatalf("symlinked multica profile patch mtime changed: %d -> %d", patchMtime, got)
		}
		if got := fileMtime(t, pkgPath); got != pkgMtime {
			t.Fatalf("symlinked multica profile package.json mtime changed: %d -> %d", pkgMtime, got)
		}
	})

	t.Run("patch file symlink", func(t *testing.T) {
		home := setupTest(t)
		outsidePatch := filepath.Join(t.TempDir(), "outside-patch.yml")
		original := `# outside patch must stay untouched
- insert:
    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-web-search
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
`
		if err := os.WriteFile(outsidePatch, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		profileDir := filepath.Join(home, ".dsh", "profiles", "linked-patch")
		if err := os.MkdirAll(profileDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(profileDir, "package.json"), []byte(dshEligiblePackageJSON()), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsidePatch, filepath.Join(profileDir, "cordis.patch.yml")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		_, stderr, code := renderConfig(t, testServer.URL)
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		if got := readFile(t, outsidePatch); got != original {
			t.Fatalf("symlinked patch file was modified:\n%s", got)
		}
		if !strings.Contains(stderr, "skipping DSH profile patch") {
			t.Errorf("expected DSH patch symlink skip warning, got %q", stderr)
		}
	})

	t.Run("profiles root symlink", func(t *testing.T) {
		home := setupTest(t)
		profilesRoot := filepath.Join(home, ".dsh", "profiles")
		if err := os.RemoveAll(profilesRoot); err != nil {
			t.Fatal(err)
		}
		outsideRoot := filepath.Join(t.TempDir(), "outside-profiles")
		outsideProfile := filepath.Join(outsideRoot, "multica")
		if err := os.MkdirAll(outsideProfile, 0o755); err != nil {
			t.Fatal(err)
		}
		outsidePatch := filepath.Join(outsideProfile, "cordis.patch.yml")
		original := "# outside profiles root must stay untouched\n- id: user-entry\n  config: {}\n"
		if err := os.WriteFile(outsidePatch, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideRoot, profilesRoot); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		_, stderr, code := renderConfig(t, testServer.URL)
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		if got := readFile(t, outsidePatch); got != original {
			t.Fatalf("patch under symlinked profiles root was modified:\n%s", got)
		}
		if !strings.Contains(stderr, "skipping DSH profiles directory") {
			t.Errorf("expected DSH profiles root symlink skip warning, got %q", stderr)
		}
	})
}

func TestNoKeyAddressChangeSkipsAllRetainedCredentialHeaders(t *testing.T) {
	home := setupTest(t)
	t.Setenv("MAGPIE_API_KEY", "")

	codexPath := filepath.Join(home, ".codex", "config.toml")
	codexText := readFile(t, codexPath)
	codexText = strings.Replace(codexText,
		"experimental_bearer_token = \"old-token\"\n",
		"http_headers = { Authorization = \"Bearer provider-old\", \"X-Custom\" = \"keep-provider\" }\n", 1)
	codexText = strings.Replace(codexText,
		"[mcp_servers.magpie-hub]\nurl = \"https://old.example/mcp/magpie/hub\"\nstartup_timeout_sec = 17\nhttp_headers = { Authorization = \"Bearer old-token\" }",
		"[mcp_servers.magpie-hub]\nurl = \"https://old.example/mcp/magpie/hub\"\nstartup_timeout_sec = 17\nenv_http_headers = { Authorization = \"OLD_HUB_TOKEN\" }", 1)
	if err := os.WriteFile(codexPath, []byte(codexText), 0o644); err != nil {
		t.Fatal(err)
	}

	dshPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
	dshText := readFile(t, dshPath)
	dshText = strings.Replace(dshText,
		"        headers:\n          Authorization: Bearer old-token\n    - id: mcp-magpie-vision",
		"        headers:\n          Authorization: Bearer old-token\n          X-Api-Key: dsh-old-key\n    - id: mcp-magpie-vision", 1)
	if err := os.WriteFile(dshPath, []byte(dshText), 0o644); err != nil {
		t.Fatal(err)
	}

	claudePath := filepath.Join(home, ".claude.json")
	claude := loadJSONFile(t, claudePath)
	serversValue, _ := claude.Get("mcpServers")
	servers, _ := serversValue.(*Map)
	visionValue, _ := servers.Get("magpie-vision")
	vision, _ := visionValue.(*Map)
	visionHeadersValue, _ := vision.Get("headers")
	visionHeaders, _ := visionHeadersValue.(*Map)
	visionHeaders.Set("X-Api-Key", "claude-old-key")
	if err := os.WriteFile(claudePath, []byte(dumpJSON(claude)), 0o644); err != nil {
		t.Fatal(err)
	}

	_, stderr, code := renderConfig(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	if !strings.Contains(strings.ToLower(stderr), "warning") {
		t.Fatalf("expected credential conflict warnings, got %q", stderr)
	}

	cfg := loadTOMLFile(t, codexPath)
	requireString(t, cfg, "model_providers.magpie.base_url", "https://old.example/v1", "provider with http auth keeps old base URL")
	requireString(t, cfg, "model_providers.magpie.http_headers.Authorization", "Bearer provider-old", "provider old auth header kept with old base URL")
	requireString(t, cfg, "model_providers.magpie.http_headers.X-Custom", "keep-provider", "provider custom header preserved")
	requireString(t, cfg, "mcp_servers.magpie-hub.url", "https://old.example/mcp/magpie/hub", "env_http_headers conflict keeps old MCP URL")
	requireString(t, cfg, "mcp_servers.magpie-hub.env_http_headers.Authorization", "OLD_HUB_TOKEN", "env_http_headers credential preserved with old URL")
	requireString(t, cfg, "mcp_servers.magpie-web-search.url", "https://old.example/mcp/magpie/web-search", "web-search old URL kept")
	requireString(t, cfg, "mcp_servers.magpie-vision.url", testServer.URL+"/mcp/magpie/vision", "new vision MCP still created")

	dshItems := yamlInsertItems(t, dshPath)
	webSearch := dshItems["magpie-web-search"]
	if webSearch == nil {
		t.Fatal("missing dsh web-search item")
	}
	requireString(t, webSearch, "config.url", "https://old.example/mcp/magpie/web-search", "dsh header conflict keeps old URL")
	requireString(t, webSearch, "config.headers.X-Api-Key", "dsh-old-key", "dsh old credential header preserved with old URL")
	requireString(t, webSearch, "config.headers.Authorization", "Bearer old-token", "dsh old Authorization preserved when update skipped")
	visionItem := dshItems["magpie-vision"]
	if visionItem == nil {
		t.Fatal("missing dsh vision item")
	}
	requireString(t, visionItem, "config.url", testServer.URL+"/mcp/magpie/vision", "dsh item without retained credentials updates URL")
	requireMissing(t, visionItem, "config.headers.Authorization", "dsh Authorization removed without key")

	claudeUser := loadJSONFile(t, claudePath)
	requireString(t, claudeUser, "mcpServers.magpie-vision.url", "https://old.example/mcp/magpie/vision", "claude header conflict keeps old URL")
	requireString(t, claudeUser, "mcpServers.magpie-vision.headers.X-Api-Key", "claude-old-key", "claude old credential header preserved with old URL")
	requireString(t, claudeUser, "mcpServers.magpie-vision.headers.Authorization", "Bearer old-token", "claude old Authorization preserved when update skipped")
	requireString(t, claudeUser, "mcpServers.magpie-image-gen.url", testServer.URL+"/mcp/magpie/image", "claude entry without retained credentials updates URL")
	requireMissing(t, claudeUser, "mcpServers.magpie-image-gen.headers.Authorization", "claude Authorization removed without key")
}

func TestWithKeySkipsMCPUpdatesRetainingOldCredentialHeaders(t *testing.T) {
	home := setupTest(t)

	codexPath := filepath.Join(home, ".codex", "config.toml")
	codexText := readFile(t, codexPath)
	codexText = strings.Replace(codexText,
		"[mcp_servers.magpie-hub]\nurl = \"https://old.example/mcp/magpie/hub\"\nstartup_timeout_sec = 17\nhttp_headers = { Authorization = \"Bearer old-token\" }",
		"[mcp_servers.magpie-hub]\nurl = \"https://old.example/mcp/magpie/hub\"\nstartup_timeout_sec = 17\nhttp_headers = { Authorization = \"Bearer old-token\", \"X-Api-Key\" = \"old-hub-key\" }", 1)
	if err := os.WriteFile(codexPath, []byte(codexText), 0o644); err != nil {
		t.Fatal(err)
	}

	dshPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
	dshText := readFile(t, dshPath)
	dshText = strings.Replace(dshText,
		"        headers:\n          Authorization: Bearer old-token\n    - id: mcp-magpie-vision",
		"        headers:\n          Authorization: Bearer old-token\n          X-Api-Key: dsh-old-key\n    - id: mcp-magpie-vision", 1)
	if err := os.WriteFile(dshPath, []byte(dshText), 0o644); err != nil {
		t.Fatal(err)
	}

	claudePath := filepath.Join(home, ".claude.json")
	claude := loadJSONFile(t, claudePath)
	serversValue, _ := claude.Get("mcpServers")
	servers, _ := serversValue.(*Map)
	visionValue, _ := servers.Get("magpie-vision")
	vision, _ := visionValue.(*Map)
	visionHeadersValue, _ := vision.Get("headers")
	visionHeaders, _ := visionHeadersValue.(*Map)
	visionHeaders.Set("X-Api-Key", "claude-old-key")
	if err := os.WriteFile(claudePath, []byte(dumpJSON(claude)), 0o644); err != nil {
		t.Fatal(err)
	}

	_, stderr, code := renderConfig(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	if !strings.Contains(strings.ToLower(stderr), "warning") {
		t.Fatalf("expected credential conflict warnings, got %q", stderr)
	}

	cfg := loadTOMLFile(t, codexPath)
	requireString(t, cfg, "mcp_servers.magpie-hub.url", "https://old.example/mcp/magpie/hub", "with-key codex custom header conflict keeps old URL")
	requireString(t, cfg, "mcp_servers.magpie-hub.http_headers.X-Api-Key", "old-hub-key", "with-key codex old custom credential kept only at old URL")
	requireMissing(t, cfg, "mcp_servers.magpie-hub.bearer_token_env_var", "skipped codex server not given managed env ref")
	requireString(t, cfg, "mcp_servers.magpie-web-search.url", testServer.URL+"/mcp/magpie/web-search", "codex server with only managed Authorization updates URL")
	requireMissing(t, cfg, "mcp_servers.magpie-web-search.http_headers.Authorization", "managed Authorization removed after key added")
	requireString(t, cfg, "mcp_servers.magpie-web-search.bearer_token_env_var", APIKeyEnv, "updated codex server uses managed env ref")

	dshItems := yamlInsertItems(t, dshPath)
	webSearch := dshItems["magpie-web-search"]
	requireString(t, webSearch, "config.url", "https://old.example/mcp/magpie/web-search", "with-key dsh custom header conflict keeps old URL")
	requireString(t, webSearch, "config.headers.X-Api-Key", "dsh-old-key", "with-key dsh old custom credential kept only at old URL")
	requireString(t, webSearch, "config.headers.Authorization", "Bearer old-token", "skipped dsh item keeps old Authorization")
	visionItem := dshItems["magpie-vision"]
	requireString(t, visionItem, "config.url", testServer.URL+"/mcp/magpie/vision", "dsh server with only managed Authorization updates URL")
	visionAuth, _ := getPath(visionItem, "config.headers.Authorization")
	if expr, ok := visionAuth.(JsExpr); !ok || !strings.Contains(string(expr), APIKeyEnv) {
		t.Errorf("dsh updated Authorization = %#v, want managed env expression", visionAuth)
	}

	claudeUser := loadJSONFile(t, claudePath)
	requireString(t, claudeUser, "mcpServers.magpie-vision.url", "https://old.example/mcp/magpie/vision", "with-key claude custom header conflict keeps old URL")
	requireString(t, claudeUser, "mcpServers.magpie-vision.headers.X-Api-Key", "claude-old-key", "with-key claude old custom credential kept only at old URL")
	requireString(t, claudeUser, "mcpServers.magpie-vision.headers.Authorization", "Bearer old-token", "skipped claude item keeps old Authorization")
	requireString(t, claudeUser, "mcpServers.magpie-image-gen.url", testServer.URL+"/mcp/magpie/image", "claude server with only managed Authorization updates URL")
	requireString(t, claudeUser, "mcpServers.magpie-image-gen.headers.Authorization", "Bearer "+testKey, "claude updated Authorization uses new key")
}

func TestCodexTomlInsertAddsLineSeparatorAtUnterminatedEnd(t *testing.T) {
	for _, testCase := range []struct {
		name string
		text string
	}{
		{name: "with trailing comment", text: `model = "old" # keep`},
		{name: "without trailing comment", text: `model = "old"`},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			home := setupTest(t)
			path := filepath.Join(home, ".codex", "config.toml")
			if err := os.WriteFile(path, []byte(testCase.text), 0o644); err != nil {
				t.Fatal(err)
			}
			_, stderr, code := renderConfig(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if strings.Contains(stderr, "refusing to write TOML") {
				t.Fatalf("unexpected refusal: %s", stderr)
			}
			rendered := readFile(t, path)
			if strings.Contains(testCase.text, "# keep") && !strings.Contains(rendered, "# keep\nmodel_provider = \"magpie\"") {
				t.Fatalf("trailing comment was not separated from inserted key:\n%s", rendered)
			}
			cfg := loadTOMLFile(t, path)
			requireString(t, cfg, "model", testDefault, "managed model updated")
			requireString(t, cfg, "model_provider", "magpie", "managed provider inserted")
			requireString(t, cfg, "mcp_servers.magpie-web-search.url", testServer.URL+"/mcp/magpie/web-search", "MCP table still rendered")
		})
	}
}

func TestCodexMultilineInlineHeadersKeepCustomComments(t *testing.T) {
	home := setupTest(t)
	path := filepath.Join(home, ".codex", "config.toml")
	text := readFile(t, path)
	text = strings.Replace(text,
		`http_headers = { Authorization = "Bearer old-token" }`+"\n# user comment after magpie web-search: keep me",
		"http_headers = {\n"+
			"  Authorization = \"Bearer old-token\", # auth web-search comment\n"+
			"  \"X-Custom\" = \"keep\" # custom web-search comment\n"+
			"}\n# user comment after magpie web-search: keep me", 1)
	text = strings.Replace(text,
		`http_headers = { Authorization = "Bearer old-token" }`+"\n# user comment after magpie hub: keep me",
		"http_headers = {\n"+
			"  \"X-Api-Custom\" = \"keep-hub\", # custom hub comment\n"+
			"  Authorization = \"Bearer old-token\" # auth hub comment\n"+
			"}\n# user comment after magpie hub: keep me", 1)
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := renderConfig(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	if strings.Contains(stderr, "refusing to write TOML") {
		t.Fatalf("unexpected refusal: %s", stderr)
	}
	rendered := readFile(t, path)
	for _, comment := range []string{"# custom web-search comment", "# custom hub comment"} {
		if !strings.Contains(rendered, comment) {
			t.Errorf("multiline inline custom header comment lost: %q\n%s", comment, rendered)
		}
	}
	cfg := loadTOMLFile(t, path)
	requireMissing(t, cfg, "mcp_servers.magpie-web-search.http_headers.Authorization", "web-search Authorization removed")
	requireString(t, cfg, "mcp_servers.magpie-web-search.http_headers.X-Custom", "keep", "web-search custom header preserved")
	requireMissing(t, cfg, "mcp_servers.magpie-hub.http_headers.Authorization", "hub Authorization removed")
	requireString(t, cfg, "mcp_servers.magpie-hub.http_headers.X-Api-Custom", "keep-hub", "hub custom header preserved")
}

func TestTomlPatcherInlineHeaderReadbackKeepsCustomHeadersManaged(t *testing.T) {
	originalText := strings.Join([]string{
		`[mcp_servers.magpie-web-search]`,
		`http_headers = {`,
		`  Authorization = "Bearer old-token", # auth comment`,
		`  "X-Custom" = "keep" # custom comment`,
		`}`,
		``,
	}, "\n")
	original, err := parseTOMLDocument(originalText)
	if err != nil {
		t.Fatal(err)
	}
	document, err := parseTOMLForEdit(originalText)
	if err != nil {
		t.Fatal(err)
	}
	patcher := newTOMLPatcher(document, original)
	patcher.sanitizeCodexMCPHeaders([]string{"mcp_servers", "magpie-web-search"}, original, "magpie-web-search")
	rendered, changed, err := patcher.apply()
	if err != nil {
		t.Fatal(err)
	}
	if !changed || strings.Contains(rendered, "Authorization") {
		t.Fatalf("inline Authorization was not removed:\n%s", rendered)
	}
	renderedConfig, err := parseTOMLDocument(rendered)
	if err != nil {
		t.Fatal(err)
	}
	if err := patcher.verifyNonManaged(renderedConfig); err != nil {
		t.Fatalf("verifyNonManaged rejected unchanged custom header: %v", err)
	}
	servers := renderedConfig["mcp_servers"].(map[string]any)
	server := servers["magpie-web-search"].(map[string]any)
	headers := server["http_headers"].(map[string]any)
	headers["X-Custom"] = "tampered"
	if err := patcher.verifyNonManaged(renderedConfig); err == nil {
		t.Fatal("verifyNonManaged ignored a change to a custom inline header")
	}
}

func TestTomlPatcherVerifiesManagedValuesTookEffect(t *testing.T) {
	originalText := "model = \"user/current\"\n"
	original, err := parseTOMLDocument(originalText)
	if err != nil {
		t.Fatal(err)
	}
	document, err := parseTOMLForEdit(originalText)
	if err != nil {
		t.Fatal(err)
	}
	patcher := newTOMLPatcher(document, original)
	patcher.setTopLevelValue("model_provider", `"magpie"`)
	rendered, _, err := patcher.apply()
	if err != nil {
		t.Fatal(err)
	}
	renderedConfig, err := parseTOMLDocument(rendered)
	if err != nil {
		t.Fatal(err)
	}
	if err := patcher.verifyNonManaged(renderedConfig); err != nil {
		t.Fatalf("verifyNonManaged rejected correct managed value: %v", err)
	}
	delete(renderedConfig, "model_provider")
	if err := patcher.verifyNonManaged(renderedConfig); err == nil {
		t.Fatal("verifyNonManaged accepted a candidate whose managed value was not applied")
	}
}

func TestCodexCatalogPathRejectionsStopAllCodexWrites(t *testing.T) {
	t.Run("relative escape", func(t *testing.T) {
		home := setupTest(t)
		outside := filepath.Join(home, "outside.json")
		original := `{"models":[{"slug":"outside-range"}]}`
		if err := os.WriteFile(outside, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		configPath := filepath.Join(home, ".codex", "config.toml")
		configText := `model_catalog_json = "../outside.json"` + "\n" + readFile(t, configPath)
		if err := os.WriteFile(configPath, []byte(configText), 0o644); err != nil {
			t.Fatal(err)
		}
		_, stderr, code := renderConfig(t, testServer.URL)
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		if !strings.Contains(strings.ToLower(stderr), "warning") {
			t.Fatalf("expected catalog path warning, got %q", stderr)
		}
		if got := readFile(t, configPath); got != configText {
			t.Fatalf("config.toml changed despite rejected catalog path:\n%s", got)
		}
		if got := readFile(t, outside); got != original {
			t.Fatalf("outside catalog changed: %s", got)
		}
		if !dshModelIDs(t, home)["group/glm-5.3-flash"] {
			t.Fatal("DSH was not rendered after Codex catalog path rejection")
		}
		settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
		requireString(t, settings, "env.ANTHROPIC_BASE_URL", testServer.URL, "Claude rendered after Codex catalog path rejection")
	})

	t.Run("symlink catalog file", func(t *testing.T) {
		home := setupTest(t)
		catalogPath := filepath.Join(home, ".codex", "models.json")
		outside := filepath.Join(home, "outside-link-target.json")
		original := `{"models":[{"slug":"symlink-outside-range"}]}`
		if err := os.WriteFile(outside, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(catalogPath)
		if err := os.Symlink(outside, catalogPath); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		configPath := filepath.Join(home, ".codex", "config.toml")
		configText := readFile(t, configPath)
		_, stderr, code := renderConfig(t, testServer.URL)
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		if !strings.Contains(strings.ToLower(stderr), "symlink") && !strings.Contains(strings.ToLower(stderr), "link") {
			t.Fatalf("expected symlink warning, got %q", stderr)
		}
		if got := readFile(t, configPath); got != configText {
			t.Fatalf("config.toml changed despite symlinked catalog:\n%s", got)
		}
		if got := readFile(t, outside); got != original {
			t.Fatalf("symlinked catalog target changed: %s", got)
		}
		if info, err := os.Lstat(catalogPath); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("catalog symlink was replaced: %v, %v", info, err)
		}
		if !dshModelIDs(t, home)["group/glm-5.3-flash"] {
			t.Fatal("DSH was not rendered after Codex catalog symlink rejection")
		}
	})

	t.Run("symlink catalog directory", func(t *testing.T) {
		home := setupTest(t)
		outsideDir := filepath.Join(t.TempDir(), "outside-dir")
		if err := os.MkdirAll(outsideDir, 0o755); err != nil {
			t.Fatal(err)
		}
		outsideCatalog := filepath.Join(outsideDir, "models.json")
		original := `{"models":[{"slug":"outside-dir-range"}]}`
		if err := os.WriteFile(outsideCatalog, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(home, ".codex", "catalog-link")
		if err := os.Symlink(outsideDir, linkDir); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		configPath := filepath.Join(home, ".codex", "config.toml")
		configText := `model_catalog_json = "catalog-link/models.json"` + "\n" + readFile(t, configPath)
		if err := os.WriteFile(configPath, []byte(configText), 0o644); err != nil {
			t.Fatal(err)
		}
		_, stderr, code := renderConfig(t, testServer.URL)
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		if !strings.Contains(strings.ToLower(stderr), "symlink") && !strings.Contains(strings.ToLower(stderr), "link") {
			t.Fatalf("expected symlink directory warning, got %q", stderr)
		}
		if got := readFile(t, configPath); got != configText {
			t.Fatalf("config.toml changed despite symlinked catalog directory:\n%s", got)
		}
		if got := readFile(t, outsideCatalog); got != original {
			t.Fatalf("catalog in symlinked directory changed: %s", got)
		}
		if info, err := os.Lstat(linkDir); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("catalog directory symlink was replaced: %v, %v", info, err)
		}
		if !dshModelIDs(t, home)["group/glm-5.3-flash"] {
			t.Fatal("DSH was not rendered after Codex catalog directory rejection")
		}
	})
}

func TestCodexCatalogNonObjectEntryStopsAllCodexWrites(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		content string
	}{
		{name: "null entry", content: "{\"models\":[null]}\n"},
		{name: "string entry", content: "{\"models\":[{\"slug\":\"user/current\"}, \"bad\"]}\n"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			home := setupTest(t)
			catalogPath := filepath.Join(home, ".codex", "models.json")
			if err := os.WriteFile(catalogPath, []byte(testCase.content), 0o644); err != nil {
				t.Fatal(err)
			}
			configPath := filepath.Join(home, ".codex", "config.toml")
			originalConfig := readFile(t, configPath)
			_, stderr, code := renderConfig(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if !strings.Contains(stderr, "cannot update the Codex model catalog") {
				t.Fatalf("expected catalog warning, got %q", stderr)
			}
			if got := readFile(t, configPath); got != originalConfig {
				t.Fatalf("config.toml changed despite corrupt catalog entries:\n%s", got)
			}
			if got := readFile(t, catalogPath); got != testCase.content {
				t.Fatalf("catalog with corrupt entries was overwritten: %q", got)
			}
			if !dshModelIDs(t, home)["group/glm-5.3-flash"] {
				t.Fatal("DSH was not rendered after Codex catalog corruption")
			}
			settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
			requireString(t, settings, "env.ANTHROPIC_BASE_URL", testServer.URL, "Claude rendered after Codex catalog corruption")
		})
	}
}

func TestDSHProfileMCPFailureDoesNotSupplementGlobal(t *testing.T) {
	home := setupTest(t)
	profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	broken := "not: [valid yaml\n"
	if err := os.WriteFile(profilePath, []byte(broken), 0o644); err != nil {
		t.Fatal(err)
	}
	globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
	_, stderr, code := renderConfig(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	if !strings.Contains(strings.ToLower(stderr), "warning") {
		t.Fatalf("expected warning for broken profile, got %q", stderr)
	}
	items := yamlInsertItems(t, globalPath)
	for _, unexpected := range []string{"magpie-hub", "magpie-image-gen"} {
		if items[unexpected] != nil {
			t.Errorf("broken profile triggered global supplement for %s:\n%s", unexpected, readFile(t, globalPath))
		}
	}
	if got := readFile(t, profilePath); got != broken {
		t.Fatalf("broken profile was rewritten:\n%s", got)
	}
}

func TestDSHMPCUsesDirectServerNameNotDescriptionText(t *testing.T) {
	home := setupTest(t)
	globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
	original := `# user global comment: keep me
- insert:
    - id: mcp-user
      name: '@deepseek-ai/dsh-mcp-client'
      description: |
        Documentation for the user MCP server.
        serverName: magpie-hub
        id: mcp-magpie-hub
      config:
        serverName: user-mcp
        transport: streamable-http
        url: https://user.example/mcp
        customTimeout: 123
`
	if err := os.WriteFile(globalPath, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := renderConfig(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	value := loadYAMLFile(t, globalPath)
	list, _ := value.([]any)
	var userItem *Map
	for _, rawEntry := range list {
		entry, _ := rawEntry.(*Map)
		if entry == nil {
			continue
		}
		insertValue, _ := entry.Get("insert")
		items, _ := insertValue.([]any)
		for _, rawItem := range items {
			item, _ := rawItem.(*Map)
			if item == nil {
				continue
			}
			if id, _ := item.GetString("id"); id == "mcp-user" {
				userItem = item
			}
		}
	}
	if userItem == nil {
		t.Fatalf("user MCP item disappeared:\n%s", readFile(t, globalPath))
	}
	requireString(t, userItem, "config.serverName", "user-mcp", "user MCP serverName kept")
	requireString(t, userItem, "config.url", "https://user.example/mcp", "user MCP URL kept")
	requireNumber(t, userItem, "config.customTimeout", 123, "user MCP custom field kept")
	descriptionValue, _ := userItem.Get("description")
	if description, _ := descriptionValue.(string); !strings.Contains(description, "serverName: magpie-hub") {
		t.Fatalf("user MCP description changed: %q", descriptionValue)
	}
	servers := yamlInsertItems(t, globalPath)
	if servers["user-mcp"] == nil {
		t.Fatal("user MCP item no longer maps to user-mcp")
	}
	if servers["magpie-hub"] == nil {
		t.Fatalf("missing separately added magpie-hub item:\n%s", readFile(t, globalPath))
	}
	requireString(t, servers["magpie-hub"], "config.url", testServer.URL+"/mcp/magpie/hub", "separate hub item URL")
}

func TestDSHProfileUsesDirectProviderAndDefaultModelPaths(t *testing.T) {
	home := setupTest(t)
	profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	text := `# user profile comment: keep me
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      other:
        magpie:
          apiKeyEnv: OTHER_KEY
          baseURL: https://other.example
          api: openai-completions
          models:
            - id: other-model
              contextWindow: 9
- id: agent-default-model
  config:
    provider: magpie
    custom:
      model: nested-custom-model
    model: old-default
`
	if err := os.WriteFile(profilePath, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := renderConfig(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	if strings.Contains(stderr, "unsupported layout") {
		t.Fatalf("direct provider layout was rejected: %s", stderr)
	}
	entries := yamlEntries(t, profilePath)
	llm := entries["llm-pi-ai"]
	if llm == nil {
		t.Fatal("missing llm-pi-ai entry")
	}
	other := valueAt(t, llm, "config.providers.other.magpie")
	requireString(t, other, "apiKeyEnv", "OTHER_KEY", "nested other.magpie apiKeyEnv untouched")
	requireString(t, other, "baseURL", "https://other.example", "nested other.magpie baseURL untouched")
	modelsList, _ := valueAt(t, other, "models").([]any)
	if len(modelsList) != 1 {
		t.Fatalf("nested other.magpie models changed: %#v", modelsList)
	}
	direct := valueAt(t, llm, "config.providers.magpie")
	if direct == nil {
		t.Fatalf("direct providers.magpie was not created:\n%s", readFile(t, profilePath))
	}
	requireString(t, direct, "baseURL", testServer.URL, "direct magpie baseURL")
	requireString(t, direct, "apiKeyEnv", APIKeyEnv, "direct magpie apiKeyEnv")
	defaultEntry := entries["agent-default-model"]
	if defaultEntry == nil {
		t.Fatal("missing agent-default-model entry")
	}
	requireString(t, defaultEntry, "config.provider", "magpie", "default provider kept")
	requireString(t, defaultEntry, "config.model", testDefault, "direct default model updated")
	requireString(t, defaultEntry, "config.custom.model", "nested-custom-model", "nested custom.model untouched")
}

func TestDSHDuplicateModelIDsWarnAndDoNotWrite(t *testing.T) {
	home := setupTest(t)
	profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	text := readFile(t, profilePath)
	oldModels := `        models:
          - id: user/magpie-only-model
            contextWindow: 4096
          - id: group/deepseek-v4.1-flash
            contextWindow: 1
            maxTokens: 1
`
	newModels := `        models:
          - id: group/deepseek-v4.1-flash
            contextWindow: 1
            maxTokens: 1
            customLabel: first
          - id: group/deepseek-v4.1-flash
            contextWindow: 2
            maxTokens: 2
            customLabel: second
`
	if !strings.Contains(text, oldModels) {
		t.Fatal("fixture profile does not contain expected models block")
	}
	text = strings.Replace(text, oldModels, newModels, 1)
	if err := os.WriteFile(profilePath, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := renderConfig(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	lower := strings.ToLower(stderr)
	if !strings.Contains(lower, "duplicate") && !strings.Contains(lower, "ambiguous") && !strings.Contains(lower, "conflict") {
		t.Fatalf("expected duplicate model id warning, got %q", stderr)
	}
	if got := readFile(t, profilePath); got != text {
		t.Fatalf("profile with duplicate model ids was rewritten:\n%s", got)
	}
	cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
	requireString(t, cfg, "model", testDefault, "Codex still rendered after DSH duplicate refusal")
}

func TestDSHAnchoredModelOutsideBlockWarnsAndDoesNotWrite(t *testing.T) {
	home := setupTest(t)
	profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	text := `# user profile comment: keep me
- &shared-model
  id: user/shared-model
  contextWindow: 7
  customLabel: shared
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - *shared-model
          - id: user/magpie-only-model
            contextWindow: 4096
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
`
	if err := os.WriteFile(profilePath, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := renderConfig(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	lower := strings.ToLower(stderr)
	if !strings.Contains(lower, "warning") || (!strings.Contains(lower, "parse") && !strings.Contains(lower, "anchor") && !strings.Contains(lower, "alias")) {
		t.Fatalf("expected warning for model anchored outside block, got %q", stderr)
	}
	if got := readFile(t, profilePath); got != text {
		t.Fatalf("profile with externally anchored model was rewritten:\n%s", got)
	}
	settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
	requireString(t, settings, "env.ANTHROPIC_BASE_URL", testServer.URL, "Claude still rendered after DSH anchored model refusal")
}

func TestFIFORenderHelper(t *testing.T) {
	if os.Getenv("MUL_FIFO_HELPER") != "1" {
		return
	}
	cfg := LoadConfig()
	var stdout, stderr bytes.Buffer
	cfg.Stdout = &stdout
	cfg.Stderr = &stderr
	code := Run(cfg)
	result := fmt.Sprintf("code=%d\nstdout=%s\nstderr=%s\n", code, stdout.String(), stderr.String())
	if err := os.WriteFile(os.Getenv("MUL_FIFO_RESULT"), []byte(result), 0o600); err != nil {
		t.Fatal(err)
	}
}

func runRenderSubprocess(t *testing.T, home string, timeout time.Duration) (string, error) {
	t.Helper()
	resultPath := filepath.Join(t.TempDir(), "render-result.txt")
	overrides := map[string]string{
		"HOME":                 home,
		"DSH_HOME":             filepath.Join(home, ".dsh"),
		"CODEX_HOME":           filepath.Join(home, ".codex"),
		"MAGPIE_BASE_URL":      testServer.URL,
		"MAGPIE_API_KEY":       testKey,
		"MAGPIE_DEFAULT_MODEL": testDefault,
		"MUL_FIFO_HELPER":      "1",
		"MUL_FIFO_RESULT":      resultPath,
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFIFORenderHelper$", "-test.count=1")
	cmd.Env = buildTestEnv(overrides)
	output, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return "", fmt.Errorf("renderer blocked on FIFO for %s", timeout)
	}
	if err != nil {
		return "", fmt.Errorf("helper failed: %v\n%s", err, output)
	}
	raw, err := os.ReadFile(resultPath)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func TestRendererDoesNotBlockOnFIFOConfigFiles(t *testing.T) {
	cases := []struct {
		name string
		path string
	}{
		{name: "codex config.toml", path: ".codex/config.toml"},
		{name: "claude .claude.json", path: ".claude.json"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			home := setupTest(t)
			fifoPath := filepath.Join(home, filepath.FromSlash(testCase.path))
			if err := os.Remove(fifoPath); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
				t.Skipf("mkfifo unavailable: %v", err)
			}
			settingsPath := filepath.Join(home, ".claude", "settings.json")
			settingsBefore := readFile(t, settingsPath)
			result, err := runRenderSubprocess(t, home, 1500*time.Millisecond)
			if err != nil {
				t.Fatalf("renderer did not finish on %s: %v", testCase.name, err)
			}
			if !strings.Contains(result, "code=0") || !strings.Contains(strings.ToLower(result), "warning") {
				t.Fatalf("expected warning and exit 0, got %q", result)
			}
			info, statErr := os.Lstat(fifoPath)
			if statErr != nil || info.Mode()&os.ModeNamedPipe == 0 {
				t.Fatalf("%s was replaced or removed: %v %v", testCase.path, info, statErr)
			}
			if testCase.path == ".claude.json" {
				if got := readFile(t, settingsPath); got != settingsBefore {
					t.Fatalf("settings.json was written despite unsafe .claude.json:\n%s", got)
				}
				cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
				requireString(t, cfg, "model_providers.magpie.base_url", testServer.URL+"/v1", "Codex rendered when .claude.json was a FIFO")
			} else {
				settings := loadJSONFile(t, settingsPath)
				requireString(t, settings, "env.ANTHROPIC_BASE_URL", testServer.URL, "Claude rendered when Codex config was a FIFO")
			}
			entries := yamlEntries(t, filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml"))
			requireString(t, valueAt(t, entries["llm-pi-ai"], "config.providers.magpie"), "baseURL", testServer.URL, "DSH rendered when another config was a FIFO")
		})
	}
}

func TestUnsafeClaudeUserConfigSymlinkDoesNotWriteSettings(t *testing.T) {
	home := setupTest(t)
	settingsPath := filepath.Join(home, ".claude", "settings.json")
	settingsBefore := readFile(t, settingsPath)
	userConfigPath := filepath.Join(home, ".claude.json")
	outside := filepath.Join(t.TempDir(), "outside-claude.json")
	if err := os.Rename(userConfigPath, outside); err != nil {
		t.Fatal(err)
	}
	outsideBefore := readFile(t, outside)
	if err := os.Symlink(outside, userConfigPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	_, stderr, code := renderConfig(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	if !strings.Contains(strings.ToLower(stderr), "warning") {
		t.Fatalf("expected warning for symlinked .claude.json, got %q", stderr)
	}
	if got := readFile(t, settingsPath); got != settingsBefore {
		t.Fatalf("settings.json was written despite symlinked .claude.json:\n%s", got)
	}
	if got := readFile(t, outside); got != outsideBefore {
		t.Fatalf("symlink target .claude.json was modified:\n%s", got)
	}
	if info, err := os.Lstat(userConfigPath); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf(".claude.json symlink was replaced: %v %v", info, err)
	}
	cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
	requireString(t, cfg, "model_providers.magpie.base_url", testServer.URL+"/v1", "Codex rendered despite symlinked .claude.json")
	entries := yamlEntries(t, filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml"))
	requireString(t, valueAt(t, entries["llm-pi-ai"], "config.providers.magpie"), "baseURL", testServer.URL, "DSH rendered despite symlinked .claude.json")
}

func TestDSHSymlinkedRootDoesNotWriteThroughLink(t *testing.T) {
	home := setupTest(t)
	dshHome := filepath.Join(home, ".dsh")
	outsideRoot := filepath.Join(t.TempDir(), "outside")
	outsideDSH := filepath.Join(outsideRoot, ".dsh")
	copyTree(t, dshHome, outsideDSH)
	if err := os.RemoveAll(dshHome); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDSH, dshHome); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	beforeOutside := takeSnapshot(t, outsideDSH)
	_, stderr, code := renderConfig(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	if afterOutside := takeSnapshot(t, outsideDSH); !reflect.DeepEqual(beforeOutside, afterOutside) {
		t.Fatalf("wrote through symlinked .dsh root:\n%s", readFile(t, filepath.Join(outsideDSH, "profiles", "multica", "cordis.patch.yml")))
	}
	lower := strings.ToLower(stderr)
	if !strings.Contains(lower, "warning") || !strings.Contains(lower, "skipping dsh") {
		t.Fatalf("expected DSH symlink root warning, got %q", stderr)
	}
	if info, err := os.Lstat(dshHome); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf(".dsh symlink was replaced: %v %v", info, err)
	}
	cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
	requireString(t, cfg, "model_providers.magpie.base_url", testServer.URL+"/v1", "Codex rendered despite symlinked .dsh root")
	settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
	requireString(t, settings, "env.ANTHROPIC_BASE_URL", testServer.URL, "Claude rendered despite symlinked .dsh root")
}

func TestRenderSecondPassWritesNothing(t *testing.T) {
	duplicateModelsSetup := func(t *testing.T, home string) {
		profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
		text := readFile(t, profilePath)
		oldModels := `        models:
          - id: user/magpie-only-model
            contextWindow: 4096
          - id: group/deepseek-v4.1-flash
            contextWindow: 1
            maxTokens: 1
`
		newModels := `        models:
          - id: group/deepseek-v4.1-flash
            contextWindow: 1
            maxTokens: 1
            customLabel: first
          - id: group/deepseek-v4.1-flash
            contextWindow: 2
            maxTokens: 2
            customLabel: second
`
		if !strings.Contains(text, oldModels) {
			t.Fatal("fixture profile does not contain expected models block")
		}
		text = strings.Replace(text, oldModels, newModels, 1)
		if err := os.WriteFile(profilePath, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	anchoredModelSetup := func(t *testing.T, home string) {
		profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
		text := `# user profile comment: keep me
- &shared-model
  id: user/shared-model
  contextWindow: 7
  customLabel: shared
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - *shared-model
          - id: user/magpie-only-model
            contextWindow: 4096
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
`
		if err := os.WriteFile(profilePath, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	wholeInlineDuplicateSetup := func(t *testing.T, home string) {
		profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
		text := `# user profile comment: keep me
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie: {apiKeyEnv: OLD_MAGPIE_KEY, baseURL: https://old.example, api: openai-completions, customField: keep, models: [{id: group/deepseek-v4.1-flash, contextWindow: 1}, {id: group/deepseek-v4.1-flash, contextWindow: 2}]}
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
		if err := os.WriteFile(profilePath, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	noKeyAddressChangeSetup := func(t *testing.T, home string) {
		t.Setenv("MAGPIE_API_KEY", "")
		codexPath := filepath.Join(home, ".codex", "config.toml")
		codexText := readFile(t, codexPath)
		codexText = strings.Replace(codexText,
			"experimental_bearer_token = \"old-token\"\n",
			"http_headers = { Authorization = \"Bearer provider-old\", \"X-Custom\" = \"keep-provider\" }\n", 1)
		if err := os.WriteFile(codexPath, []byte(codexText), 0o644); err != nil {
			t.Fatal(err)
		}
		dshPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
		dshText := readFile(t, dshPath)
		dshText = strings.Replace(dshText,
			"        headers:\n          Authorization: Bearer old-token\n    - id: mcp-magpie-vision",
			"        headers:\n          Authorization: Bearer old-token\n          X-Api-Key: dsh-old-key\n    - id: mcp-magpie-vision", 1)
		if err := os.WriteFile(dshPath, []byte(dshText), 0o644); err != nil {
			t.Fatal(err)
		}
		claudePath := filepath.Join(home, ".claude.json")
		claude := loadJSONFile(t, claudePath)
		serversValue, _ := claude.Get("mcpServers")
		servers, _ := serversValue.(*Map)
		visionValue, _ := servers.Get("magpie-vision")
		vision, _ := visionValue.(*Map)
		visionHeadersValue, _ := vision.Get("headers")
		visionHeaders, _ := visionHeadersValue.(*Map)
		visionHeaders.Set("X-Api-Key", "claude-old-key")
		if err := os.WriteFile(claudePath, []byte(dumpJSON(claude)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	profileRel := ".dsh/profiles/multica/cordis.patch.yml"
	scenarios := []struct {
		name             string
		setup            func(*testing.T, string)
		expectNoWarnings bool
		verifyFirst      func(*testing.T, string, string, map[string]snapshotEntry)
	}{
		{
			name:             "normal",
			expectNoWarnings: true,
			verifyFirst: func(t *testing.T, home, stderr string, before map[string]snapshotEntry) {
				t.Helper()
				if strings.Contains(strings.ToLower(stderr), "warning") {
					t.Fatalf("success render emitted unexpected warning: %s", stderr)
				}
				cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
				requireString(t, cfg, "model", testDefault, "Codex model")
				requireString(t, cfg, "model_providers.magpie.base_url", testServer.URL+"/v1", "Codex base_url")
				settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
				requireString(t, settings, "env.ANTHROPIC_BASE_URL", testServer.URL, "Claude base URL")
				requireString(t, settings, "env.ANTHROPIC_AUTH_TOKEN", testKey, "Claude auth token")
				requireString(t, settings, "env.ANTHROPIC_MODEL", testDefault, "Claude model alias")
				entries := yamlEntries(t, filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml"))
				llm := entries["llm-pi-ai"]
				requireString(t, llm, "config.providers.magpie.baseURL", testServer.URL, "DSH profile baseURL")
				requireString(t, llm, "config.providers.magpie.apiKeyEnv", APIKeyEnv, "DSH profile apiKeyEnv")
				globalServers := yamlInsertItems(t, filepath.Join(home, ".dsh", "cordis.patch.yml"))
				requireString(t, globalServers["magpie-web-search"], "config.url", testServer.URL+"/mcp/magpie/web-search", "DSH web-search URL")
				claudeUser := loadJSONFile(t, filepath.Join(home, ".claude.json"))
				requireString(t, claudeUser, "mcpServers.magpie-vision.url", testServer.URL+"/mcp/magpie/vision", "Claude vision URL")
			},
		},
		{
			name:             "duplicate model ids with different custom values",
			setup:            duplicateModelsSetup,
			expectNoWarnings: false,
			verifyFirst: func(t *testing.T, home, stderr string, before map[string]snapshotEntry) {
				t.Helper()
				if got := takeSnapshot(t, home)[profileRel]; got != before[profileRel] {
					t.Fatalf("duplicate-model profile changed in first round")
				}
				if count := countWarningLinesContaining(stderr, "duplicate model id", "remove or rename"); count != 1 {
					t.Fatalf("expected one duplicate warning, got %d: %s", count, stderr)
				}
				cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
				requireString(t, cfg, "model_providers.magpie.base_url", testServer.URL+"/v1", "Codex rendered in first round")
				settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
				requireString(t, settings, "env.ANTHROPIC_BASE_URL", testServer.URL, "Claude rendered in first round")
			},
		},
		{
			name:             "model anchored outside referenced block",
			setup:            anchoredModelSetup,
			expectNoWarnings: false,
			verifyFirst: func(t *testing.T, home, stderr string, before map[string]snapshotEntry) {
				t.Helper()
				if got := takeSnapshot(t, home)[profileRel]; got != before[profileRel] {
					t.Fatalf("anchored-model profile changed in first round")
				}
				lower := strings.ToLower(stderr)
				if !strings.Contains(lower, "warning") || (!strings.Contains(lower, "parse") && !strings.Contains(lower, "anchor") && !strings.Contains(lower, "alias")) {
					t.Fatalf("expected anchored-model warning, got %q", stderr)
				}
				cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
				requireString(t, cfg, "model_providers.magpie.base_url", testServer.URL+"/v1", "Codex rendered in first round")
				settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
				requireString(t, settings, "env.ANTHROPIC_BASE_URL", testServer.URL, "Claude rendered in first round")
			},
		},
		{
			name:             "whole-inline provider duplicate model ids",
			setup:            wholeInlineDuplicateSetup,
			expectNoWarnings: false,
			verifyFirst: func(t *testing.T, home, stderr string, before map[string]snapshotEntry) {
				t.Helper()
				if got := takeSnapshot(t, home)[profileRel]; got != before[profileRel] {
					t.Fatalf("whole-inline duplicate-model profile changed in first round")
				}
				if count := countWarningLinesContaining(stderr, "duplicate model id", "remove or rename"); count != 1 {
					t.Fatalf("expected one duplicate warning, got %d: %s", count, stderr)
				}
				if line, ok := warningLineContaining(stderr, "duplicate", profileRel, "config.providers.magpie"); !ok {
					t.Fatalf("duplicate warning missing file or key path: %q (line %q)", stderr, line)
				}
				cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
				requireString(t, cfg, "model_providers.magpie.base_url", testServer.URL+"/v1", "Codex rendered in first round")
				settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
				requireString(t, settings, "env.ANTHROPIC_BASE_URL", testServer.URL, "Claude rendered in first round")
			},
		},
		{
			name:             "no key address change with retained credentials",
			setup:            noKeyAddressChangeSetup,
			expectNoWarnings: false,
			verifyFirst: func(t *testing.T, home, stderr string, before map[string]snapshotEntry) {
				t.Helper()
				lower := strings.ToLower(stderr)
				if !strings.Contains(lower, "warning") || !strings.Contains(stderr, "existing credential") {
					t.Fatalf("expected retained-credential warning, got %q", stderr)
				}
				cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
				requireString(t, cfg, "model", testDefault, "Codex model still rendered")
				requireString(t, cfg, "model_providers.magpie.base_url", "https://old.example/v1", "Codex conflicting provider kept old base_url")
				requireString(t, cfg, "model_providers.magpie.http_headers.Authorization", "Bearer provider-old", "Codex provider credential kept")
				settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
				requireString(t, settings, "env.ANTHROPIC_BASE_URL", "https://old.example", "Claude conflicting base kept")
				requireString(t, settings, "env.ANTHROPIC_MODEL", testDefault, "Claude alias still updated")
				entries := yamlEntries(t, filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml"))
				llm := entries["llm-pi-ai"]
				requireString(t, llm, "config.providers.magpie.baseURL", "https://old.example", "DSH provider kept old baseURL")
				requireString(t, llm, "config.providers.magpie.apiKeyEnv", "OLD_MAGPIE_KEY", "DSH provider kept old apiKeyEnv")
				globalServers := yamlInsertItems(t, filepath.Join(home, ".dsh", "cordis.patch.yml"))
				requireString(t, globalServers["magpie-web-search"], "config.url", "https://old.example/mcp/magpie/web-search", "DSH MCP conflicting item kept old URL")
				requireString(t, globalServers["magpie-web-search"], "config.headers.X-Api-Key", "dsh-old-key", "DSH MCP conflicting item kept credential")
				requireString(t, globalServers["magpie-vision"], "config.url", testServer.URL+"/mcp/magpie/vision", "DSH MCP non-conflicting item rendered")
			},
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			home := setupTest(t)
			if scenario.setup != nil {
				scenario.setup(t, home)
			}
			before := takeSnapshot(t, home)
			_, stderrFirst, code := renderConfig(t, testServer.URL)
			if code != 0 {
				t.Fatalf("first exit code %d: %s", code, stderrFirst)
			}
			if scenario.verifyFirst != nil {
				scenario.verifyFirst(t, home, stderrFirst, before)
			}
			if scenario.expectNoWarnings && strings.Contains(strings.ToLower(stderrFirst), "warning") {
				t.Fatalf("first successful render emitted unexpected warning: %s", stderrFirst)
			}
			afterFirst := takeSnapshot(t, home)
			if scenario.expectNoWarnings && reflect.DeepEqual(before, afterFirst) {
				t.Fatal("first successful render did not write target files")
			}
			_, stderrSecond, code := renderConfig(t, testServer.URL)
			if code != 0 {
				t.Fatalf("second exit code %d: %s", code, stderrSecond)
			}
			if scenario.expectNoWarnings {
				if strings.Contains(strings.ToLower(stderrSecond), "warning") {
					t.Fatalf("second successful render emitted unexpected warning: %s", stderrSecond)
				}
			} else if !strings.Contains(strings.ToLower(stderrSecond), "warning") {
				t.Fatalf("second render lost expected rejection/conflict warning: %s", stderrSecond)
			}
			afterSecond := takeSnapshot(t, home)
			if !reflect.DeepEqual(afterFirst, afterSecond) {
				for path, entry := range afterSecond {
					if previous, ok := afterFirst[path]; !ok || previous != entry {
						t.Errorf("second render rewrote %s (before %v, after %v)", path, previous, entry)
					}
				}
				for path := range afterFirst {
					if _, ok := afterSecond[path]; !ok {
						t.Errorf("second render removed %s", path)
					}
				}
				t.Fatal("second render wrote files")
			}
		})
	}
}
func warningLinesContaining(stderr string, parts ...string) []string {
	var matches []string
	for _, line := range strings.Split(stderr, "\n") {
		if !strings.Contains(strings.ToLower(line), "warning") {
			continue
		}
		matched := true
		for _, part := range parts {
			if !strings.Contains(line, part) {
				matched = false
				break
			}
		}
		if matched {
			matches = append(matches, line)
		}
	}
	return matches
}

func warningLineContaining(stderr string, parts ...string) (string, bool) {
	matches := warningLinesContaining(stderr, parts...)
	if len(matches) == 0 {
		return "", false
	}
	return matches[0], true
}

func countWarningLinesContaining(stderr string, parts ...string) int {
	return len(warningLinesContaining(stderr, parts...))
}

func TestCredentialProtectionAcrossToolsAndAddressChanges(t *testing.T) {
	t.Run("DSH provider", func(t *testing.T) {
		credentials := []string{"apiKeyEnv", "static-api-key", "static-header", "none"}
		for _, credential := range credentials {
			for _, withKey := range []bool{false, true} {
				for _, addressChanged := range []bool{false, true} {
					name := fmt.Sprintf("%s/key=%v/addressChanged=%v", credential, withKey, addressChanged)
					t.Run(name, func(t *testing.T) {
						home := setupTest(t)
						if !withKey {
							t.Setenv("MAGPIE_API_KEY", "")
						}
						profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
						text := readFile(t, profilePath)
						targetBase := testServer.URL
						base := "https://old.example"
						if !addressChanged {
							base = targetBase
						}
						text = strings.Replace(text, "baseURL: https://old.example", "baseURL: "+base, 1)
						switch credential {
						case "static-api-key":
							text = strings.Replace(text, "        apiKeyEnv: OLD_MAGPIE_KEY\n", "        apiKeyEnv: OLD_MAGPIE_KEY\n        apiKey: old-provider-key\n", 1)
						case "static-header":
							text = strings.Replace(text, "        apiKeyEnv: OLD_MAGPIE_KEY\n", "        apiKeyEnv: OLD_MAGPIE_KEY\n        headers:\n          X-Provider-Key: old-provider-header\n", 1)
						case "none":
							text = strings.Replace(text, "        apiKeyEnv: OLD_MAGPIE_KEY\n", "", 1)
						}
						if err := os.WriteFile(profilePath, []byte(text), 0o644); err != nil {
							t.Fatal(err)
						}
						wantConflict := addressChanged && (credential != "none") && (!withKey || credential != "apiKeyEnv")
						_, stderr, code := renderConfig(t, testServer.URL)
						if code != 0 {
							t.Fatalf("exit code %d: %s", code, stderr)
						}
						magpie := valueAt(t, yamlEntries(t, profilePath)["llm-pi-ai"], "config.providers.magpie")
						if wantConflict {
							line, ok := warningLineContaining(stderr, "DSH provider")
							if !ok {
								t.Fatalf("expected DSH provider conflict warning, got %q", stderr)
							}
							if !strings.Contains(strings.ToLower(line), "remove or update") {
								t.Errorf("conflict warning does not say what to do: %q", line)
							}
							requireString(t, magpie, "baseURL", "https://old.example", "conflicting DSH provider keeps old baseURL")
							switch credential {
							case "apiKeyEnv":
								requireString(t, magpie, "apiKeyEnv", "OLD_MAGPIE_KEY", "conflicting apiKeyEnv kept")
								if !strings.Contains(line, "apiKeyEnv") {
									t.Errorf("warning does not name apiKeyEnv: %q", line)
								}
							case "static-api-key":
								if !strings.Contains(line, "apiKey") {
									t.Errorf("warning does not name apiKey: %q", line)
								}
								requireString(t, magpie, "apiKey", "old-provider-key", "conflicting static apiKey kept")
								requireString(t, magpie, "apiKeyEnv", "OLD_MAGPIE_KEY", "conflicting provider keeps original apiKeyEnv")
							case "static-header":
								if !strings.Contains(line, "X-Provider-Key") {
									t.Errorf("warning does not name X-Provider-Key: %q", line)
								}
								requireString(t, magpie, "headers.X-Provider-Key", "old-provider-header", "conflicting provider header kept")
								requireString(t, magpie, "apiKeyEnv", "OLD_MAGPIE_KEY", "conflicting provider keeps original apiKeyEnv")
							}
						} else {
							if line, ok := warningLineContaining(stderr, "DSH provider"); ok {
								t.Errorf("unexpected DSH provider conflict warning: %q", line)
							}
							requireString(t, magpie, "baseURL", targetBase, "non-conflicting DSH provider baseURL")
							if !addressChanged && credential != "none" {
								if credential == "apiKeyEnv" || credential == "static-api-key" || credential == "static-header" {
									if withKey {
										requireString(t, magpie, "apiKeyEnv", APIKeyEnv, "with key always registers managed apiKeyEnv")
									}
								}
							}
							switch credential {
							case "apiKeyEnv":
								if withKey {
									requireString(t, magpie, "apiKeyEnv", APIKeyEnv, "with-key DSH provider uses managed apiKeyEnv")
								} else {
									requireString(t, magpie, "apiKeyEnv", "OLD_MAGPIE_KEY", "same-address apiKeyEnv preserved")
								}
							case "static-api-key":
								requireString(t, magpie, "apiKey", "old-provider-key", "non-conflicting static apiKey preserved")
								if withKey {
									requireString(t, magpie, "apiKeyEnv", APIKeyEnv, "with-key provider adds managed apiKeyEnv alongside static key")
								}
							case "static-header":
								requireString(t, magpie, "headers.X-Provider-Key", "old-provider-header", "non-conflicting provider header preserved")
								if withKey {
									requireString(t, magpie, "apiKeyEnv", APIKeyEnv, "with-key provider adds managed apiKeyEnv alongside header")
								}
							case "none":
								if withKey {
									requireString(t, magpie, "apiKeyEnv", APIKeyEnv, "with-key provider adds apiKeyEnv")
								} else {
									requireMissing(t, magpie, "apiKeyEnv", "no-key provider without existing reference has no apiKeyEnv")
								}
							}
						}
					})
				}
			}
		}
	})

	t.Run("DSH MCP", func(t *testing.T) {
		credentials := []string{"static-header", "env-header", "managed-auth", "none"}
		for _, credential := range credentials {
			for _, withKey := range []bool{false, true} {
				for _, addressChanged := range []bool{false, true} {
					name := fmt.Sprintf("%s/key=%v/addressChanged=%v", credential, withKey, addressChanged)
					t.Run(name, func(t *testing.T) {
						home := setupTest(t)
						if !withKey {
							t.Setenv("MAGPIE_API_KEY", "")
						}
						globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
						targetURL := testServer.URL + WebSearchPath
						url := "https://old.example" + WebSearchPath
						if !addressChanged {
							url = targetURL
						}
						var extra string
						switch credential {
						case "static-header":
							extra = "          X-Api-Key: dsh-old-key\n"
						case "env-header":
							extra = "          X-Credential: !!js process.env.OLD_DSH_SECRET\n"
						case "managed-auth", "none":
						}
						headers := ""
						if credential != "none" {
							headers = "        headers:\n          Authorization: Bearer old-token\n" + extra
						}
						text := "- insert:\n" +
							"    - id: mcp-magpie-web-search\n" +
							"      name: '@deepseek-ai/dsh-mcp-client'\n" +
							"      config:\n" +
							"        serverName: magpie-web-search\n" +
							"        transport: streamable-http\n" +
							"        url: " + url + "\n" +
							headers
						if err := os.WriteFile(globalPath, []byte(text), 0o644); err != nil {
							t.Fatal(err)
						}
						wantConflict := addressChanged && (credential == "static-header" || credential == "env-header")
						_, stderr, code := renderConfig(t, testServer.URL)
						if code != 0 {
							t.Fatalf("exit code %d: %s", code, stderr)
						}
						item := yamlInsertItems(t, globalPath)["magpie-web-search"]
						if item == nil {
							t.Fatalf("missing DSH web-search item:\n%s", readFile(t, globalPath))
						}
						if wantConflict {
							line, ok := warningLineContaining(stderr, "DSH MCP item magpie-web-search")
							if !ok {
								t.Fatalf("expected DSH MCP conflict warning, got %q", stderr)
							}
							if !strings.Contains(strings.ToLower(line), "remove or update") {
								t.Errorf("DSH MCP warning does not say what to do: %q", line)
							}
							requireString(t, item, "config.url", "https://old.example"+WebSearchPath, "conflicting DSH MCP item keeps old URL")
							requireString(t, item, "config.headers.Authorization", "Bearer old-token", "conflicting DSH MCP keeps old Authorization")
							if credential == "static-header" {
								if !strings.Contains(line, "X-Api-Key") {
									t.Errorf("DSH MCP warning does not name X-Api-Key: %q", line)
								}
								requireString(t, item, "config.headers.X-Api-Key", "dsh-old-key", "conflicting DSH MCP keeps custom header")
							} else {
								if !strings.Contains(line, "X-Credential") {
									t.Errorf("DSH MCP warning does not name X-Credential: %q", line)
								}
								envRef, ok := valueAt(t, item, "config.headers.X-Credential").(JsExpr)
								if !ok || string(envRef) != "process.env.OLD_DSH_SECRET" {
									t.Errorf("conflicting DSH MCP env header changed: %#v", valueAt(t, item, "config.headers.X-Credential"))
								}
							}
						} else {
							if line, ok := warningLineContaining(stderr, "DSH MCP item magpie-web-search"); ok {
								t.Errorf("unexpected DSH MCP conflict warning: %q", line)
							}
							requireString(t, item, "config.url", targetURL, "DSH MCP URL for non-conflicting item")
							switch credential {
							case "static-header":
								requireString(t, item, "config.headers.X-Api-Key", "dsh-old-key", "DSH MCP static header preserved")
							case "env-header":
								envRef, ok := valueAt(t, item, "config.headers.X-Credential").(JsExpr)
								if !ok || string(envRef) != "process.env.OLD_DSH_SECRET" {
									t.Errorf("DSH MCP env header changed: %#v", valueAt(t, item, "config.headers.X-Credential"))
								}
							}
							if withKey {
								authValue, _ := getPath(item, "config.headers.Authorization")
								if expr, ok := authValue.(JsExpr); !ok || !strings.Contains(string(expr), APIKeyEnv) {
									t.Errorf("with-key DSH MCP Authorization = %#v, want managed env expression", authValue)
								}
							} else {
								requireMissing(t, item, "config.headers.Authorization", "no-key DSH MCP Authorization removed")
							}
						}
					})
				}
			}
		}
	})

	t.Run("Codex provider", func(t *testing.T) {
		credentials := []string{"experimental-token", "static-header", "env-header", "env-key", "none"}
		for _, credential := range credentials {
			for _, withKey := range []bool{false, true} {
				for _, addressChanged := range []bool{false, true} {
					name := fmt.Sprintf("%s/key=%v/addressChanged=%v", credential, withKey, addressChanged)
					t.Run(name, func(t *testing.T) {
						home := setupTest(t)
						if !withKey {
							t.Setenv("MAGPIE_API_KEY", "")
						}
						base := "https://old.example"
						if !addressChanged {
							base = testServer.URL
						}
						var extra string
						switch credential {
						case "experimental-token":
							extra = "experimental_bearer_token = \"old-provider-token\"\n"
						case "static-header":
							extra = "http_headers = { Authorization = \"Bearer old-provider-token\", \"X-Custom\" = \"keep-provider\" }\n"
						case "env-header":
							extra = "env_http_headers = { X-Custom = \"OLD_PROVIDER_ENV\" }\n"
						case "env-key":
							extra = "env_key = \"OLD_PROVIDER_KEY\"\n"
						}
						text := "[model_providers.magpie]\n" +
							"name = \"magpie\"\n" +
							"base_url = \"" + base + "/v1\"\n" +
							"wire_api = \"responses\"\n" +
							"requires_openai_auth = false\n" +
							extra
						path := filepath.Join(home, ".codex", "config.toml")
						if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
							t.Fatal(err)
						}
						wantConflict := addressChanged &&
							(credential == "static-header" || credential == "env-header" ||
								(credential == "experimental-token" && !withKey))
						_, stderr, code := renderConfig(t, testServer.URL)
						if code != 0 {
							t.Fatalf("exit code %d: %s", code, stderr)
						}
						cfg := loadTOMLFile(t, path)
						if wantConflict {
							line, ok := warningLineContaining(stderr, "Codex model_providers.magpie")
							if !ok {
								t.Fatalf("expected Codex provider conflict warning, got %q", stderr)
							}
							if !strings.Contains(strings.ToLower(line), "remove or update") {
								t.Errorf("Codex provider warning does not say what to do: %q", line)
							}
							requireString(t, cfg, "model_providers.magpie.base_url", "https://old.example/v1", "conflicting Codex provider keeps old base_url")
							switch credential {
							case "experimental-token":
								if !strings.Contains(line, "experimental_bearer_token") {
									t.Errorf("warning does not name experimental_bearer_token: %q", line)
								}
								requireString(t, cfg, "model_providers.magpie.experimental_bearer_token", "old-provider-token", "conflicting provider token kept")
							case "static-header":
								if !strings.Contains(line, "Authorization") {
									t.Errorf("warning does not name Authorization: %q", line)
								}
								requireString(t, cfg, "model_providers.magpie.http_headers.Authorization", "Bearer old-provider-token", "conflicting provider header kept")
								requireString(t, cfg, "model_providers.magpie.http_headers.X-Custom", "keep-provider", "conflicting provider custom header kept")
							case "env-header":
								if !strings.Contains(line, "X-Custom") {
									t.Errorf("warning does not name X-Custom: %q", line)
								}
								requireString(t, cfg, "model_providers.magpie.env_http_headers.X-Custom", "OLD_PROVIDER_ENV", "conflicting provider env header kept")
							}
						} else {
							if line, ok := warningLineContaining(stderr, "Codex model_providers.magpie"); ok {
								t.Errorf("unexpected Codex provider conflict warning: %q", line)
							}
							requireString(t, cfg, "model_providers.magpie.base_url", testServer.URL+"/v1", "non-conflicting Codex provider base_url")
							switch credential {
							case "experimental-token":
								if withKey {
									requireMissing(t, cfg, "model_providers.magpie.experimental_bearer_token", "with-key removes old plaintext token")
									requireString(t, cfg, "model_providers.magpie.env_key", APIKeyEnv, "with-key adds env_key")
								} else {
									requireString(t, cfg, "model_providers.magpie.experimental_bearer_token", "old-provider-token", "same-address plaintext token preserved without key")
								}
							case "static-header":
								requireString(t, cfg, "model_providers.magpie.http_headers.X-Custom", "keep-provider", "provider custom header preserved")
							case "env-header":
								requireString(t, cfg, "model_providers.magpie.env_http_headers.X-Custom", "OLD_PROVIDER_ENV", "provider env header preserved")
							case "env-key":
								if withKey {
									requireString(t, cfg, "model_providers.magpie.env_key", APIKeyEnv, "with-key overwrites env_key")
								} else {
									requireMissing(t, cfg, "model_providers.magpie.env_key", "no-key removes env_key")
								}
							case "none":
								if withKey {
									requireString(t, cfg, "model_providers.magpie.env_key", APIKeyEnv, "with-key sets env_key")
								}
							}
						}
					})
				}
			}
		}
	})

	t.Run("Codex MCP", func(t *testing.T) {
		credentials := []string{"static-header", "env-header", "managed-auth", "env-ref", "none"}
		for _, credential := range credentials {
			for _, withKey := range []bool{false, true} {
				for _, addressChanged := range []bool{false, true} {
					name := fmt.Sprintf("%s/key=%v/addressChanged=%v", credential, withKey, addressChanged)
					t.Run(name, func(t *testing.T) {
						home := setupTest(t)
						if !withKey {
							t.Setenv("MAGPIE_API_KEY", "")
						}
						targetURL := testServer.URL + WebSearchPath
						url := "https://old.example" + WebSearchPath
						if !addressChanged {
							url = targetURL
						}
						var extra string
						switch credential {
						case "static-header":
							extra = "http_headers = { Authorization = \"Bearer old-web\", \"X-Api-Key\" = \"old-key\" }\n"
						case "env-header":
							extra = "env_http_headers = { X-Custom = \"OLD_MCP_ENV\" }\n"
						case "managed-auth":
							extra = "http_headers = { Authorization = \"Bearer old-web\" }\n"
						case "env-ref":
							extra = "bearer_token_env_var = \"OLD_TOKEN_ENV\"\n"
						}
						text := "[mcp_servers.magpie-web-search]\n" +
							"url = \"" + url + "\"\n" +
							extra
						path := filepath.Join(home, ".codex", "config.toml")
						if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
							t.Fatal(err)
						}
						wantConflict := addressChanged &&
							(credential == "static-header" || credential == "env-header" ||
								(credential == "managed-auth" && !withKey))
						_, stderr, code := renderConfig(t, testServer.URL)
						if code != 0 {
							t.Fatalf("exit code %d: %s", code, stderr)
						}
						cfg := loadTOMLFile(t, path)
						if wantConflict {
							line, ok := warningLineContaining(stderr, "Codex MCP server magpie-web-search")
							if !ok {
								t.Fatalf("expected Codex MCP conflict warning, got %q", stderr)
							}
							if !strings.Contains(strings.ToLower(line), "remove or update") {
								t.Errorf("Codex MCP warning does not say what to do: %q", line)
							}
							requireString(t, cfg, "mcp_servers.magpie-web-search.url", "https://old.example"+WebSearchPath, "conflicting Codex MCP keeps old URL")
							switch credential {
							case "static-header":
								if !strings.Contains(line, "X-Api-Key") {
									t.Errorf("warning does not name X-Api-Key: %q", line)
								}
								requireString(t, cfg, "mcp_servers.magpie-web-search.http_headers.X-Api-Key", "old-key", "conflicting Codex MCP keeps custom header")
								requireString(t, cfg, "mcp_servers.magpie-web-search.http_headers.Authorization", "Bearer old-web", "conflicting Codex MCP keeps old auth")
							case "env-header":
								if !strings.Contains(line, "X-Custom") {
									t.Errorf("warning does not name X-Custom: %q", line)
								}
								requireString(t, cfg, "mcp_servers.magpie-web-search.env_http_headers.X-Custom", "OLD_MCP_ENV", "conflicting Codex MCP keeps env header")
							case "managed-auth":
								if !strings.Contains(line, "Authorization") {
									t.Errorf("warning does not name Authorization: %q", line)
								}
								requireString(t, cfg, "mcp_servers.magpie-web-search.http_headers.Authorization", "Bearer old-web", "conflicting Codex MCP keeps managed auth without key")
							}
						} else {
							if line, ok := warningLineContaining(stderr, "Codex MCP server magpie-web-search"); ok {
								t.Errorf("unexpected Codex MCP conflict warning: %q", line)
							}
							requireString(t, cfg, "mcp_servers.magpie-web-search.url", targetURL, "Codex MCP URL for non-conflicting item")
							switch credential {
							case "static-header":
								requireString(t, cfg, "mcp_servers.magpie-web-search.http_headers.X-Api-Key", "old-key", "Codex MCP custom header preserved")
							case "env-header":
								requireString(t, cfg, "mcp_servers.magpie-web-search.env_http_headers.X-Custom", "OLD_MCP_ENV", "Codex MCP env header preserved")
							case "env-ref":
								if withKey {
									requireString(t, cfg, "mcp_servers.magpie-web-search.bearer_token_env_var", APIKeyEnv, "with-key overwrites MCP env ref")
								} else {
									requireMissing(t, cfg, "mcp_servers.magpie-web-search.bearer_token_env_var", "no-key removes MCP env ref")
								}
							case "none":
								if withKey {
									requireString(t, cfg, "mcp_servers.magpie-web-search.bearer_token_env_var", APIKeyEnv, "with-key adds MCP env ref")
								}
							}
							if withKey {
								requireString(t, cfg, "mcp_servers.magpie-web-search.bearer_token_env_var", APIKeyEnv, "with-key Codex MCP env ref")
								requireMissing(t, cfg, "mcp_servers.magpie-web-search.http_headers.Authorization", "with-key managed Authorization removed")
							} else {
								requireMissing(t, cfg, "mcp_servers.magpie-web-search.bearer_token_env_var", "no-key Codex MCP removes env ref")
								if credential == "managed-auth" {
									requireString(t, cfg, "mcp_servers.magpie-web-search.http_headers.Authorization", "Bearer old-web", "same-address no-key handwritten auth preserved")
								}
							}
						}
					})
				}
			}
		}
	})

	t.Run("Claude Code settings", func(t *testing.T) {
		credentials := []string{"ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY", "none"}
		for _, credential := range credentials {
			for _, withKey := range []bool{false, true} {
				for _, addressChanged := range []bool{false, true} {
					name := fmt.Sprintf("%s/key=%v/addressChanged=%v", credential, withKey, addressChanged)
					t.Run(name, func(t *testing.T) {
						home := setupTest(t)
						if !withKey {
							t.Setenv("MAGPIE_API_KEY", "")
						}
						settingsPath := filepath.Join(home, ".claude", "settings.json")
						settings := loadJSONFile(t, settingsPath)
						envValue, _ := settings.Get("env")
						envMap, _ := envValue.(*Map)
						base := "https://old.example"
						if !addressChanged {
							base = testServer.URL
						}
						envMap.Set("ANTHROPIC_BASE_URL", base)
						envMap.Delete("ANTHROPIC_AUTH_TOKEN")
						envMap.Delete("ANTHROPIC_API_KEY")
						switch credential {
						case "ANTHROPIC_AUTH_TOKEN":
							envMap.Set("ANTHROPIC_AUTH_TOKEN", "old-token")
						case "ANTHROPIC_API_KEY":
							envMap.Set("ANTHROPIC_AUTH_TOKEN", "old-token")
							envMap.Set("ANTHROPIC_API_KEY", "user-old-api-key")
						}
						if err := os.WriteFile(settingsPath, []byte(dumpJSON(settings)), 0o644); err != nil {
							t.Fatal(err)
						}
						wantConflict := addressChanged &&
							(credential == "ANTHROPIC_API_KEY" || (credential == "ANTHROPIC_AUTH_TOKEN" && !withKey))
						_, stderr, code := renderConfig(t, testServer.URL)
						if code != 0 {
							t.Fatalf("exit code %d: %s", code, stderr)
						}
						got := loadJSONFile(t, settingsPath)
						if wantConflict {
							line, ok := warningLineContaining(stderr, "skipping Claude Code", "ANTHROPIC_BASE_URL", "existing credential")
							if !ok {
								t.Fatalf("expected Claude settings conflict warning, got %q", stderr)
							}
							if !strings.Contains(strings.ToLower(line), "remove or update") {
								t.Errorf("Claude settings warning does not say what to do: %q", line)
							}
							if !strings.Contains(line, credential) {
								t.Errorf("Claude settings warning does not name %s: %q", credential, line)
							}
							requireString(t, got, "env.ANTHROPIC_BASE_URL", "https://old.example", "conflicting Claude settings keeps old base URL")
							requireString(t, got, "env.ANTHROPIC_AUTH_TOKEN", "old-token", "conflicting Claude settings keeps original AUTH_TOKEN")
							if credential == "ANTHROPIC_API_KEY" {
								requireString(t, got, "env.ANTHROPIC_API_KEY", "user-old-api-key", "conflicting Claude settings keeps user API key")
							}
							for _, alias := range ClaudeAliases {
								requireString(t, got, "env."+alias, testDefault, "Claude alias still updated during credential conflict")
							}
							requireString(t, got, "env.KEEP_ME", "yes", "Claude unrelated env preserved")
						} else {
							if line, ok := warningLineContaining(stderr, "skipping Claude Code", "ANTHROPIC_BASE_URL", "existing credential"); ok {
								t.Errorf("unexpected Claude settings conflict warning: %q", line)
							}
							requireString(t, got, "env.ANTHROPIC_BASE_URL", testServer.URL, "non-conflicting Claude base URL")
							if withKey {
								requireString(t, got, "env.ANTHROPIC_AUTH_TOKEN", testKey, "with-key Claude AUTH_TOKEN")
							} else if credential == "none" {
								requireMissing(t, got, "env.ANTHROPIC_AUTH_TOKEN", "no-key/no-token Claude AUTH_TOKEN absent")
							} else {
								requireString(t, got, "env.ANTHROPIC_AUTH_TOKEN", "old-token", "same-address no-key Claude token preserved")
							}
							if credential == "ANTHROPIC_API_KEY" {
								requireString(t, got, "env.ANTHROPIC_API_KEY", "user-old-api-key", "same-address user API key preserved")
							}
							for _, alias := range ClaudeAliases {
								requireString(t, got, "env."+alias, testDefault, "Claude alias updated")
							}
						}
					})
				}
			}
		}
	})

	t.Run("Claude Code settings unrelated env is ignored", func(t *testing.T) {
		for _, withKey := range []bool{false, true} {
			for _, addressChanged := range []bool{false, true} {
				name := fmt.Sprintf("key=%v/addressChanged=%v", withKey, addressChanged)
				t.Run(name, func(t *testing.T) {
					home := setupTest(t)
					if !withKey {
						t.Setenv("MAGPIE_API_KEY", "")
					}
					settingsPath := filepath.Join(home, ".claude", "settings.json")
					settings := loadJSONFile(t, settingsPath)
					envValue, _ := settings.Get("env")
					envMap, _ := envValue.(*Map)
					base := "https://old.example"
					if !addressChanged {
						base = testServer.URL
					}
					envMap.Set("ANTHROPIC_BASE_URL", base)
					envMap.Delete("ANTHROPIC_AUTH_TOKEN")
					envMap.Delete("ANTHROPIC_API_KEY")
					envMap.Set("GITHUB_TOKEN", "ghp-unrelated")
					envMap.Set("OPENAI_API_KEY", "sk-unrelated")
					envMap.Set("CUSTOM_SECRET", "unrelated-secret")
					if err := os.WriteFile(settingsPath, []byte(dumpJSON(settings)), 0o644); err != nil {
						t.Fatal(err)
					}
					_, stderr, code := renderConfig(t, testServer.URL)
					if code != 0 {
						t.Fatalf("exit code %d: %s", code, stderr)
					}
					if line, ok := warningLineContaining(stderr, "skipping Claude Code", "ANTHROPIC_BASE_URL", "existing credential"); ok {
						t.Fatalf("unrelated env triggered Claude settings conflict warning: %q", line)
					}
					got := loadJSONFile(t, settingsPath)
					requireString(t, got, "env.ANTHROPIC_BASE_URL", testServer.URL, "unrelated env does not block base URL update")
					if withKey {
						requireString(t, got, "env.ANTHROPIC_AUTH_TOKEN", testKey, "unrelated env does not block new key injection")
					} else {
						requireMissing(t, got, "env.ANTHROPIC_AUTH_TOKEN", "no-key no AUTH_TOKEN")
					}
					requireString(t, got, "env.GITHUB_TOKEN", "ghp-unrelated", "unrelated GITHUB_TOKEN preserved")
					requireString(t, got, "env.OPENAI_API_KEY", "sk-unrelated", "unrelated OPENAI_API_KEY preserved")
					requireString(t, got, "env.CUSTOM_SECRET", "unrelated-secret", "unrelated CUSTOM_SECRET preserved")
					for _, alias := range ClaudeAliases {
						requireString(t, got, "env."+alias, testDefault, "Claude alias updated despite unrelated env")
					}
				})
			}
		}
	})

	t.Run("Claude MCP", func(t *testing.T) {
		credentials := []string{"static-header", "env-header", "managed-auth", "none"}
		for _, credential := range credentials {
			for _, withKey := range []bool{false, true} {
				for _, addressChanged := range []bool{false, true} {
					name := fmt.Sprintf("%s/key=%v/addressChanged=%v", credential, withKey, addressChanged)
					t.Run(name, func(t *testing.T) {
						home := setupTest(t)
						if !withKey {
							t.Setenv("MAGPIE_API_KEY", "")
						}
						claudePath := filepath.Join(home, ".claude.json")
						claude := loadJSONFile(t, claudePath)
						serversValue, _ := claude.Get("mcpServers")
						servers, _ := serversValue.(*Map)
						visionValue, _ := servers.Get("magpie-vision")
						vision, _ := visionValue.(*Map)
						targetURL := testServer.URL + VisionPath
						url := "https://old.example" + VisionPath
						if !addressChanged {
							url = targetURL
						}
						vision.Set("url", url)
						vision.Delete("headers")
						headers := NewMap()
						switch credential {
						case "static-header":
							headers.Set("Authorization", "Bearer old-vision")
							headers.Set("X-Api-Key", "old-claude-key")
						case "env-header":
							headers.Set("Authorization", "Bearer old-vision")
							headers.Set("X-Credential", "${OLD_CLAUDE_SECRET}")
						case "managed-auth":
							headers.Set("Authorization", "Bearer old-vision")
						}
						if headers.Len() > 0 {
							vision.Set("headers", headers)
						}
						if err := os.WriteFile(claudePath, []byte(dumpJSON(claude)), 0o644); err != nil {
							t.Fatal(err)
						}
						wantConflict := addressChanged && (credential == "static-header" || credential == "env-header")
						_, stderr, code := renderConfig(t, testServer.URL)
						if code != 0 {
							t.Fatalf("exit code %d: %s", code, stderr)
						}
						got := loadJSONFile(t, claudePath)
						if wantConflict {
							line, ok := warningLineContaining(stderr, "Claude MCP server magpie-vision")
							if !ok {
								t.Fatalf("expected Claude MCP conflict warning, got %q", stderr)
							}
							if !strings.Contains(strings.ToLower(line), "remove or update") {
								t.Errorf("Claude MCP warning does not say what to do: %q", line)
							}
							requireString(t, got, "mcpServers.magpie-vision.url", "https://old.example"+VisionPath, "conflicting Claude MCP keeps old URL")
							requireString(t, got, "mcpServers.magpie-vision.headers.Authorization", "Bearer old-vision", "conflicting Claude MCP keeps old Authorization")
							if credential == "static-header" {
								if !strings.Contains(line, "X-Api-Key") {
									t.Errorf("Claude MCP warning does not name X-Api-Key: %q", line)
								}
								requireString(t, got, "mcpServers.magpie-vision.headers.X-Api-Key", "old-claude-key", "conflicting Claude MCP keeps custom header")
							} else {
								if !strings.Contains(line, "X-Credential") {
									t.Errorf("Claude MCP warning does not name X-Credential: %q", line)
								}
								requireString(t, got, "mcpServers.magpie-vision.headers.X-Credential", "${OLD_CLAUDE_SECRET}", "conflicting Claude MCP keeps env header")
							}
						} else {
							if line, ok := warningLineContaining(stderr, "Claude MCP server magpie-vision"); ok {
								t.Errorf("unexpected Claude MCP conflict warning: %q", line)
							}
							requireString(t, got, "mcpServers.magpie-vision.url", targetURL, "Claude MCP URL for non-conflicting item")
							switch credential {
							case "static-header":
								requireString(t, got, "mcpServers.magpie-vision.headers.X-Api-Key", "old-claude-key", "Claude MCP custom header preserved")
							case "env-header":
								requireString(t, got, "mcpServers.magpie-vision.headers.X-Credential", "${OLD_CLAUDE_SECRET}", "Claude MCP env header preserved")
							}
							if withKey {
								requireString(t, got, "mcpServers.magpie-vision.headers.Authorization", "Bearer "+testKey, "with-key Claude MCP managed auth")
							} else {
								requireMissing(t, got, "mcpServers.magpie-vision.headers.Authorization", "no-key Claude MCP managed auth removed")
							}
						}
					})
				}
			}
		}
	})
}

type inlineHeaderLayoutSpec struct {
	keyToken    string
	keySpelling string
	position    int
	mode        string
	comment     string
}

func buildInlineHeaderTOML(spec inlineHeaderLayoutSpec) (text string, targetRaw string, comments []string, ok bool) {
	nonTarget := []string{`"X-One" = "keep-one"`, `"X-Two" = "keep-two"`}
	targetRaw = spec.keyToken + ` = "old"`
	entries := make([]string, 0, 3)
	nextNonTarget := 0
	for index := 0; index < 3; index++ {
		if index == spec.position {
			entries = append(entries, targetRaw)
			continue
		}
		entries = append(entries, nonTarget[nextNonTarget])
		nextNonTarget++
	}
	if spec.mode == "single-line" {
		if spec.comment != "none" && spec.comment != "trailing-line" {
			return "", "", nil, false
		}
		line := "http_headers = { " + strings.Join(entries, ", ") + " }"
		if spec.comment == "trailing-line" {
			line += " # trailing line comment"
			comments = append(comments, "# trailing line comment")
		}
		return "[mcp_servers.magpie-web-search]\n" + line + "\n", targetRaw, comments, true
	}
	if spec.mode != "multi-own-brace" && spec.mode != "multi-brace-after-value" {
		return "", "", nil, false
	}
	if spec.comment == "after-previous-comma" && spec.position == 0 {
		return "", "", nil, false
	}
	if spec.mode == "multi-brace-after-value" && spec.comment == "after-value" && spec.position == 2 {
		return "", "", nil, false
	}
	if spec.mode == "multi-brace-after-value" && spec.comment == "after-value" {
		// A comment cannot appear before a brace that shares the value's line;
		// this combination is represented by multi-own-brace.
		return "", "", nil, false
	}
	lines := []string{"http_headers = {"}
	for index, raw := range entries {
		comma := ""
		if index < len(entries)-1 {
			comma = ","
		}
		line := "  " + raw + comma
		if spec.mode == "multi-brace-after-value" && index == len(entries)-1 {
			line += " }"
		}
		if spec.comment == "after-value" && index == spec.position && !(spec.mode == "multi-brace-after-value" && index == len(entries)-1) {
			line += " # comment after value"
			comments = append(comments, "# comment after value")
		}
		lines = append(lines, line)
	}
	if spec.comment == "after-previous-comma" {
		previousLine := spec.position // lines[0] is header
		lines[previousLine] += " # comment after previous comma"
		comments = append(comments, "# comment after previous comma")
	}
	if spec.comment == "before-brace" {
		commentLine := "  # comment before brace"
		comments = append(comments, "# comment before brace")
		if spec.mode == "multi-own-brace" {
			lines = append(lines, commentLine, "}")
		} else {
			// Closing brace follows the last value; place the standalone
			// comment line immediately before that value so it remains before
			// the brace in source order.
			lastEntryIndex := len(lines) - 1
			lines = insertLinesAt(lines, lastEntryIndex, []string{commentLine})
		}
	} else if spec.mode == "multi-own-brace" {
		lines = append(lines, "}")
	}
	return "[mcp_servers.magpie-web-search]\n" + strings.Join(lines, "\n") + "\n", targetRaw, comments, true
}

func inlineHeaderLayoutMatrix() []inlineHeaderLayoutSpec {
	casings := []struct {
		token    string
		spelling string
	}{
		{"Authorization", "Authorization"},
		{"authorization", "authorization"},
		{"AUTHORIZATION", "AUTHORIZATION"},
		{`"Authorization"`, "Authorization"},
	}
	modes := []string{"single-line", "multi-own-brace", "multi-brace-after-value"}
	comments := []string{"none", "after-previous-comma", "after-value", "before-brace"}
	var rows []inlineHeaderLayoutSpec
	for _, casing := range casings {
		for position := 0; position < 3; position++ {
			for _, mode := range modes {
				for _, comment := range comments {
					rows = append(rows, inlineHeaderLayoutSpec{
						keyToken:    casing.token,
						keySpelling: casing.spelling,
						position:    position,
						mode:        mode,
						comment:     comment,
					})
				}
			}
		}
	}
	return rows
}

func TestTomlInlineHeaderRemovalIsLexicalMatrix(t *testing.T) {
	ran := 0
	for _, spec := range inlineHeaderLayoutMatrix() {
		text, targetRaw, comments, ok := buildInlineHeaderTOML(spec)
		if !ok {
			continue
		}
		ran++
		name := fmt.Sprintf("%s/pos=%d/%s/%s", spec.keyToken, spec.position, spec.mode, spec.comment)
		t.Run(name, func(t *testing.T) {
			original, err := parseTOMLDocument(text)
			if err != nil {
				t.Fatalf("generated TOML is invalid: %v\n%s", err, text)
			}
			document, err := parseTOMLForEdit(text)
			if err != nil {
				t.Fatal(err)
			}
			patcher := newTOMLPatcher(document, original)
			patcher.sanitizeCodexMCPHeaders([]string{"mcp_servers", "magpie-web-search"}, original, "magpie-web-search")
			rendered, changed, err := patcher.apply()
			if err != nil {
				t.Fatalf("apply: %v", err)
			}
			if !changed {
				t.Fatalf("inline Authorization was not changed:\n%s", rendered)
			}
			renderedConfig, err := parseTOMLDocument(rendered)
			if err != nil {
				t.Fatalf("rendered TOML is invalid: %v\n%s", err, rendered)
			}
			if err := patcher.verifyNonManaged(renderedConfig); err != nil {
				t.Fatalf("verifyNonManaged rejected lexical edit for actual key %q: %v\n%s", spec.keySpelling, err, rendered)
			}
			servers := renderedConfig["mcp_servers"].(map[string]any)
			server := servers["magpie-web-search"].(map[string]any)
			headers := server["http_headers"].(map[string]any)
			for key := range headers {
				if equalFoldASCII(key, "Authorization") {
					t.Errorf("managed Authorization key %q survived:\n%s", key, rendered)
				}
			}
			if headers["X-One"] != "keep-one" || headers["X-Two"] != "keep-two" {
				t.Errorf("other headers changed: %#v\n%s", headers, rendered)
			}
			for _, comment := range comments {
				if strings.Count(rendered, comment) != 1 {
					t.Errorf("comment %q was not preserved exactly once:\n%s", comment, rendered)
				}
			}
			if strings.Contains(rendered, targetRaw) {
				t.Errorf("target lexical span %q survived:\n%s", targetRaw, rendered)
			}
			stripped := strings.Replace(text, targetRaw, "", 1)
			matched := false
			for index := 0; index < len(stripped); index++ {
				if stripped[index] == ',' {
					candidate := stripped[:index] + stripped[index+1:]
					if rendered == candidate {
						matched = true
						break
					}
				}
			}
			if !matched {
				t.Errorf("render changed bytes outside the managed key/equals/value and one separator:\noriginal:\n%s\nrendered:\n%s", text, rendered)
			}
			if strings.Count(rendered, ",") != strings.Count(text, ",")-1 {
				t.Errorf("expected exactly one separator removed, original commas=%d rendered commas=%d\n%s", strings.Count(text, ","), strings.Count(rendered, ","), rendered)
			}
		})
	}
	if ran == 0 {
		t.Fatal("inline layout matrix generated no cases")
	}
}

func TestCodexInlineHeaderLayoutsRenderWithoutRefusal(t *testing.T) {
	ran := 0
	for _, spec := range inlineHeaderLayoutMatrix() {
		text, targetRaw, comments, ok := buildInlineHeaderTOML(spec)
		if !ok {
			continue
		}
		ran++
		name := fmt.Sprintf("%s/pos=%d/%s/%s", spec.keyToken, spec.position, spec.mode, spec.comment)
		t.Run(name, func(t *testing.T) {
			home := setupTest(t)
			path := filepath.Join(home, ".codex", "config.toml")
			if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
			_, stderr, code := renderConfig(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if strings.Contains(strings.ToLower(stderr), "refusing") || strings.Contains(stderr, "cannot update") {
				t.Fatalf("Codex unexpectedly refused inline layout: %s", stderr)
			}
			if strings.Contains(strings.ToLower(stderr), "warning") {
				t.Fatalf("unexpected warning while rendering valid inline layout: %s", stderr)
			}
			rendered := readFile(t, path)
			cfg := loadTOMLFile(t, path)
			headersValue, ok := getPath(cfg, "mcp_servers.magpie-web-search.http_headers")
			if !ok {
				t.Fatalf("http_headers disappeared:\n%s", rendered)
			}
			headers, _ := headersValue.(map[string]any)
			for key := range headers {
				if equalFoldASCII(key, "Authorization") {
					t.Errorf("managed Authorization key %q survived:\n%s", key, rendered)
				}
			}
			if headers["X-One"] != "keep-one" || headers["X-Two"] != "keep-two" {
				t.Errorf("other headers changed: %#v\n%s", headers, rendered)
			}
			if strings.Contains(rendered, targetRaw) {
				t.Errorf("target lexical span %q survived:\n%s", targetRaw, rendered)
			}
			for _, comment := range comments {
				if !strings.Contains(rendered, comment) {
					t.Errorf("comment %q lost:\n%s", comment, rendered)
				}
			}
			requireString(t, cfg, "mcp_servers.magpie-web-search.bearer_token_env_var", APIKeyEnv, "managed Codex MCP env ref")
		})
	}
	if ran == 0 {
		t.Fatal("inline layout matrix generated no integration cases")
	}
}

func TestTomlInlineHeaderRemovalRefusesUncertainSeparator(t *testing.T) {
	text := "[mcp_servers.magpie-web-search]\nhttp_headers = { Authorization = \"old\" }\n"
	original, err := parseTOMLDocument(text)
	if err != nil {
		t.Fatal(err)
	}
	document, err := parseTOMLForEdit(text)
	if err != nil {
		t.Fatal(err)
	}
	patcher := newTOMLPatcher(document, original)
	// Fabricate a decoded header map that claims another header exists even
	// though the source layout has no separator we can attribute safely.
	mismatched := map[string]any{
		"mcp_servers": map[string]any{
			"magpie-web-search": map[string]any{
				"http_headers": map[string]any{
					"Authorization": "old",
					"X-Keep":        "keep",
				},
			},
		},
	}
	patcher.sanitizeCodexMCPHeaders([]string{"mcp_servers", "magpie-web-search"}, mismatched, "magpie-web-search")
	if patcher.inlineError == nil {
		t.Fatal("expected uncertain separator to be refused")
	}
	message := patcher.inlineError.Error()
	for _, want := range []string{"magpie-web-search", "Authorization", "unchanged"} {
		if !strings.Contains(message, want) {
			t.Errorf("refusal message %q does not mention %q", message, want)
		}
	}
	rendered, changed, err := patcher.apply()
	if err != nil {
		t.Fatal(err)
	}
	if changed || rendered != text {
		t.Fatalf("uncertain range must leave the document unchanged:\n%s", rendered)
	}
}

func TestTomlInlineHeaderRemovalLeavesEmptyInlineTable(t *testing.T) {
	type layout struct {
		name     string
		body     string
		comments []string
		trailing string
	}
	layouts := []layout{
		{
			name: "single",
			body: `http_headers = { %s = "old" }`,
		},
		{
			name:     "single-trailing-comment",
			body:     `http_headers = { %s = "old" } # trailing line comment`,
			comments: []string{"# trailing line comment"},
			trailing: "# trailing line comment",
		},
		{
			name: "multi-own-brace",
			body: `http_headers = {
  # comment before value
  %s = "old"
  # comment after value
}`,
			comments: []string{"# comment before value", "# comment after value"},
		},
		{
			name: "multi-value-comment",
			body: `http_headers = {
  %s = "old" # value line comment
}`,
			comments: []string{"# value line comment"},
		},
		{
			name: "multi-brace-after-value",
			body: `http_headers = {
  %s = "old" }`,
		},
		{
			name: "multi-trailing-comment",
			body: `http_headers = {
  # inside comment
  %s = "old"
} # trailing after brace`,
			comments: []string{"# inside comment", "# trailing after brace"},
			trailing: "# trailing after brace",
		},
	}
	casings := []struct {
		token    string
		spelling string
	}{
		{"Authorization", "Authorization"},
		{"authorization", "authorization"},
		{"AUTHORIZATION", "AUTHORIZATION"},
		{`"Authorization"`, "Authorization"},
	}
	ran := 0
	for _, casing := range casings {
		for _, layout := range layouts {
			ran++
			name := casing.token + "/" + layout.name
			t.Run(name, func(t *testing.T) {
				text := "[mcp_servers.magpie-web-search]\n" + fmt.Sprintf(layout.body, casing.token) + "\n"
				original, err := parseTOMLDocument(text)
				if err != nil {
					t.Fatalf("generated TOML is invalid: %v\n%s", err, text)
				}
				document, err := parseTOMLForEdit(text)
				if err != nil {
					t.Fatal(err)
				}
				patcher := newTOMLPatcher(document, original)
				patcher.sanitizeCodexMCPHeaders([]string{"mcp_servers", "magpie-web-search"}, original, "magpie-web-search")
				if patcher.inlineError != nil {
					t.Fatalf("unexpected refusal for zero-remaining inline table: %v", patcher.inlineError)
				}
				rendered, changed, err := patcher.apply()
				if err != nil {
					t.Fatalf("apply: %v", err)
				}
				if !changed {
					t.Fatalf("expected inline Authorization removal to change the document:\n%s", rendered)
				}
				renderedConfig, err := parseTOMLDocument(rendered)
				if err != nil {
					t.Fatalf("rendered TOML is invalid under the same parser: %v\n%s", err, rendered)
				}
				if err := patcher.verifyNonManaged(renderedConfig); err != nil {
					t.Fatalf("verifyNonManaged rejected empty-inline-table edit: %v\n%s", err, rendered)
				}
				headersValue, ok := getPath(renderedConfig, "mcp_servers.magpie-web-search.http_headers")
				if !ok {
					t.Fatalf("http_headers statement was deleted instead of becoming an empty inline table:\n%s", rendered)
				}
				headers, ok := headersValue.(map[string]any)
				if !ok || len(headers) != 0 {
					t.Fatalf("expected empty inline http_headers table, got %#v\n%s", headersValue, rendered)
				}
				if !strings.Contains(rendered, "http_headers = {}") {
					t.Fatalf("expected empty inline table spelling http_headers = {}:\n%s", rendered)
				}
				target := casing.token + ` = "old"`
				if strings.Contains(rendered, target) {
					t.Fatalf("managed auth key span %q survived:\n%s", target, rendered)
				}
				for _, comment := range layout.comments {
					if strings.Count(rendered, comment) != 1 {
						t.Errorf("comment %q not preserved exactly once:\n%s", comment, rendered)
					}
				}
				if layout.trailing != "" {
					found := false
					for _, line := range strings.Split(rendered, "\n") {
						if strings.Contains(line, layout.trailing) {
							found = true
							if !strings.Contains(line, "http_headers = {}") {
								t.Errorf("trailing comment did not stay on the statement line: %q\n%s", line, rendered)
							}
						}
					}
					if !found {
						t.Errorf("trailing comment %q not found on any line:\n%s", layout.trailing, rendered)
					}
				}
				for _, comment := range layout.comments {
					if comment == layout.trailing {
						continue
					}
					for _, line := range strings.Split(rendered, "\n") {
						if strings.Contains(line, comment) && strings.Contains(line, "http_headers = {}") {
							t.Errorf("interior comment %q was not moved to a standalone comment line: %q\n%s", comment, line, rendered)
						}
					}
				}
			})
		}
	}
	if ran == 0 {
		t.Fatal("zero-remaining inline layout matrix generated no cases")
	}
}

func TestCodexInlineOnlyAuthHeaderRenders(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		comments []string
	}{
		{
			name:     "single trailing comment",
			body:     `http_headers = { Authorization = "old" } # keep this trailing comment`,
			comments: []string{"# keep this trailing comment"},
		},
		{
			name: "multi comments",
			body: `http_headers = {
  # keep before
  Authorization = "old"
  # keep after
}`,
			comments: []string{"# keep before", "# keep after"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := setupTest(t)
			path := filepath.Join(home, ".codex", "config.toml")
			text := "[mcp_servers.magpie-web-search]\n" + tc.body + "\n"
			if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
			_, stderr, code := renderConfig(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if strings.Contains(strings.ToLower(stderr), "warning") || strings.Contains(strings.ToLower(stderr), "refusing") {
				t.Fatalf("unexpected warning while rendering zero-remaining inline table: %s", stderr)
			}
			rendered := readFile(t, path)
			cfg, err := parseTOMLDocument(rendered)
			if err != nil {
				t.Fatalf("rendered TOML invalid: %v\n%s", err, rendered)
			}
			headersValue, ok := getPath(cfg, "mcp_servers.magpie-web-search.http_headers")
			if !ok {
				t.Fatalf("http_headers disappeared:\n%s", rendered)
			}
			if headers, ok := headersValue.(map[string]any); !ok || len(headers) != 0 {
				t.Fatalf("expected empty inline http_headers, got %#v\n%s", headersValue, rendered)
			}
			if !strings.Contains(rendered, "http_headers = {}") {
				t.Fatalf("expected empty inline table spelling:\n%s", rendered)
			}
			for _, comment := range tc.comments {
				if strings.Count(rendered, comment) != 1 {
					t.Errorf("expected comment %q preserved exactly once:\n%s", comment, rendered)
				}
			}
			requireString(t, cfg, "mcp_servers.magpie-web-search.bearer_token_env_var", APIKeyEnv, "managed Codex MCP env ref")
		})
	}
}

func TestTomlInlineHeaderRemovalMultipleCaseVariants(t *testing.T) {
	text := "[mcp_servers.magpie-web-search]\nhttp_headers = {\n  Authorization = \"old-a\",\n  authorization = \"old-b\",\n  \"X-Keep\" = \"keep\"\n}\n"
	original, err := parseTOMLDocument(text)
	if err != nil {
		t.Fatal(err)
	}
	document, err := parseTOMLForEdit(text)
	if err != nil {
		t.Fatal(err)
	}
	patcher := newTOMLPatcher(document, original)
	patcher.sanitizeCodexMCPHeaders([]string{"mcp_servers", "magpie-web-search"}, original, "magpie-web-search")
	rendered, changed, err := patcher.apply()
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected managed case variants to be removed")
	}
	cfg, err := parseTOMLDocument(rendered)
	if err != nil {
		t.Fatalf("rendered TOML invalid: %v\n%s", err, rendered)
	}
	if err := patcher.verifyNonManaged(cfg); err != nil {
		t.Fatalf("verifyNonManaged: %v\n%s", err, rendered)
	}
	headers := cfg["mcp_servers"].(map[string]any)["magpie-web-search"].(map[string]any)["http_headers"].(map[string]any)
	if len(headers) != 1 || headers["X-Keep"] != "keep" {
		t.Fatalf("unexpected remaining headers: %#v\n%s", headers, rendered)
	}
	if strings.Contains(rendered, "old-a") || strings.Contains(rendered, "old-b") {
		t.Fatalf("managed values survived:\n%s", rendered)
	}
}

type dshModelsProfileSpec struct {
	syntax     string
	entryStyle string
	duplicate  bool
}

func buildDSHModelsProfileText(spec dshModelsProfileSpec) (text string, scalarBlockLines []string) {
	scalarBlockLines = []string{}
	var blockEntries []string
	var flowEntries []string
	addMapping := func(id string, contextWindow, maxTokens int, label string) {
		blockEntries = append(blockEntries,
			fmt.Sprintf("          - id: %s", id),
			fmt.Sprintf("            contextWindow: %d", contextWindow),
			fmt.Sprintf("            maxTokens: %d", maxTokens),
			fmt.Sprintf("            customLabel: %s", label),
		)
		flowEntries = append(flowEntries, fmt.Sprintf("{id: %s, contextWindow: %d, maxTokens: %d, customLabel: %s}", id, contextWindow, maxTokens, label))
	}
	addScalar := func(token, value string) {
		blockEntries = append(blockEntries, "          - "+token)
		flowEntries = append(flowEntries, token)
		scalarBlockLines = append(scalarBlockLines, "          - "+token)
	}
	switch spec.entryStyle {
	case "mapping":
		addMapping("user/magpie-only-model", 4096, 0, "user-keep")
		if spec.duplicate {
			addMapping(testDefault, 1, 1, "first")
			addMapping(testDefault, 2, 2, "second")
		} else {
			addMapping(testDefault, 1, 1, "first")
		}
	case "scalar":
		if spec.duplicate {
			addScalar("user/scalar-alpha", "user/scalar-alpha")
			addScalar("user/scalar-alpha", "user/scalar-alpha")
		} else {
			addScalar("user/scalar-alpha", "user/scalar-alpha")
			addScalar("'user/quoted-alpha'", "user/quoted-alpha")
		}
	case "mixed":
		addMapping("user/magpie-only-model", 4096, 0, "user-keep")
		addScalar("'user/quoted-alpha'", "user/quoted-alpha")
		if spec.duplicate {
			addMapping(testDefault, 1, 1, "first")
			addMapping(testDefault, 2, 2, "second")
		} else {
			addMapping(testDefault, 1, 1, "first")
		}
		addScalar("user/plain-beta", "user/plain-beta")
	default:
		panic("unknown entryStyle " + spec.entryStyle)
	}
	var modelsLine string
	switch spec.syntax {
	case "flow":
		modelsLine = "        models: [" + strings.Join(flowEntries, ", ") + "]"
	case "block":
		modelsLine = "        models:\n" + strings.Join(blockEntries, "\n")
	default:
		panic("unknown syntax " + spec.syntax)
	}
	text = `# user profile comment: keep me
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      other:
        apiKeyEnv: OTHER_KEY
        baseURL: https://other.example
        api: openai-completions
        models:
          - id: other-model
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
` + modelsLine + `
        retryPolicy:
          mode: normal
          maxRetries: 5
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
`
	return text, scalarBlockLines
}

func dshModelEntries(t *testing.T, profilePath string) (mapEntries map[string]*Map, scalars []string) {
	t.Helper()
	entries := yamlEntries(t, profilePath)
	llm := entries["llm-pi-ai"]
	if llm == nil {
		t.Fatalf("missing llm-pi-ai entry:\n%s", readFile(t, profilePath))
	}
	modelsValue := valueAt(t, llm, "config.providers.magpie.models")
	if modelsValue == nil {
		t.Fatalf("missing magpie models:\n%s", readFile(t, profilePath))
	}
	list, ok := modelsValue.([]any)
	if !ok {
		t.Fatalf("magpie models is not a list: %#v", modelsValue)
	}
	mapEntries = make(map[string]*Map)
	for _, raw := range list {
		switch typed := raw.(type) {
		case *Map:
			id, _ := typed.GetString("id")
			if id != "" {
				if _, exists := mapEntries[id]; exists {
					t.Fatalf("duplicate model id %q in rendered models: %#v", id, list)
				}
				mapEntries[id] = typed
			}
		case string:
			scalars = append(scalars, typed)
		}
	}
	return mapEntries, scalars
}

func renderConfigStderr(t *testing.T, base string) (string, int) {
	t.Helper()
	_, stderr, code := renderConfig(t, base)
	return stderr, code
}

func countLinesContaining(text, needle string) int {
	count := 0
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(strings.ToLower(line), needle) {
			count++
		}
	}
	return count
}

func TestDSHModelsLayoutMatrix(t *testing.T) {
	for _, syntax := range []string{"flow", "block"} {
		for _, style := range []string{"mapping", "scalar", "mixed"} {
			for _, duplicate := range []bool{false, true} {
				spec := dshModelsProfileSpec{syntax: syntax, entryStyle: style, duplicate: duplicate}
				name := fmt.Sprintf("%s/%s/duplicate=%t", syntax, style, duplicate)
				t.Run(name, func(t *testing.T) {
					home := setupTest(t)
					profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
					profileText, scalarLines := buildDSHModelsProfileText(spec)
					if err := os.WriteFile(profilePath, []byte(profileText), 0o644); err != nil {
						t.Fatal(err)
					}
					stderr, code := renderConfigStderr(t, testServer.URL)
					if code != 0 {
						t.Fatalf("exit code %d: %s", code, stderr)
					}
					if duplicate {
						if got := readFile(t, profilePath); got != profileText {
							t.Fatalf("duplicate model profile was rewritten:\n%s", got)
						}
						if count := countWarningLinesContaining(stderr, "duplicate model id", "remove or rename"); count != 1 {
							t.Fatalf("expected exactly one duplicate warning line, got %d: %s", count, stderr)
						}
						if _, ok := warningLineContaining(stderr, "duplicate model id", "remove or rename"); !ok {
							t.Fatalf("expected duplicate warning line: %s", stderr)
						}
						cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
						requireString(t, cfg, "model_providers.magpie.base_url", testServer.URL+"/v1", "Codex rendered after DSH duplicate refusal")
						settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
						requireString(t, settings, "env.ANTHROPIC_BASE_URL", testServer.URL, "Claude rendered after DSH duplicate refusal")
						return
					}
					if strings.Contains(strings.ToLower(stderr), "warning") {
						t.Fatalf("unexpected warning for valid DSH model layout: %s", stderr)
					}
					rendered := readFile(t, profilePath)
					for _, scalarLine := range scalarLines {
						if strings.Count(rendered, scalarLine) != 1 {
							t.Errorf("scalar entry %q was not preserved verbatim exactly once:\n%s", scalarLine, rendered)
						}
					}
					entries := yamlEntries(t, profilePath)
					llm := entries["llm-pi-ai"]
					requireString(t, llm, "config.providers.magpie.baseURL", testServer.URL, "DSH baseURL")
					requireString(t, llm, "config.providers.magpie.apiKeyEnv", APIKeyEnv, "DSH apiKeyEnv")
					mapEntries, scalars := dshModelEntries(t, profilePath)
					if mapEntries[testDefault] == nil {
						t.Fatalf("default model mapping missing: %v\n%s", scalars, rendered)
					}
					requireNumber(t, mapEntries[testDefault], "contextWindow", 1048576, "default model contextWindow")
					if style != "scalar" && mapEntries["user/magpie-only-model"] == nil {
						t.Fatalf("existing mapping model dropped: %#v\n%s", mapEntries, rendered)
					}
					if style == "scalar" || style == "mixed" {
						wantScalars := 2
						if style == "scalar" {
							wantScalars = 2
						}
						if style == "mixed" {
							wantScalars = 2
						}
						if len(scalars) != wantScalars {
							t.Errorf("scalar entries count = %d, want %d: %#v\n%s", len(scalars), wantScalars, scalars, rendered)
						}
					}
					other := valueAt(t, llm, "config.providers.other")
					if other == nil {
						t.Fatalf("other provider dropped:\n%s", rendered)
					}
					requireString(t, other, "baseURL", "https://other.example", "other provider baseURL")
				})
			}
		}
	}
}

func TestDSHParentLayersMatrix(t *testing.T) {
	states := []struct {
		name         string
		body         string
		expectCustom bool
		expectOther  bool
	}{
		{name: "config-missing", body: ""},
		{name: "config-empty-line", body: "  config:\n"},
		{name: "config-null", body: "  config: null\n"},
		{name: "config-empty-flow", body: "  config: {}\n"},
		{name: "providers-missing", body: "  config:\n    custom: keep-me\n", expectCustom: true},
		{name: "providers-empty-line", body: "  config:\n    custom: keep-me\n    providers:\n", expectCustom: true},
		{name: "providers-null", body: "  config:\n    custom: keep-me\n    providers: null\n", expectCustom: true},
		{name: "providers-empty-flow", body: "  config:\n    custom: keep-me\n    providers: {}\n", expectCustom: true},
		{name: "magpie-missing", body: "  config:\n    custom: keep-me\n    providers:\n      other:\n        apiKeyEnv: OTHER_KEY\n        baseURL: https://other.example\n", expectCustom: true, expectOther: true},
		{name: "magpie-empty-line", body: "  config:\n    custom: keep-me\n    providers:\n      other:\n        apiKeyEnv: OTHER_KEY\n        baseURL: https://other.example\n      magpie:\n", expectCustom: true, expectOther: true},
		{name: "magpie-null", body: "  config:\n    custom: keep-me\n    providers:\n      other:\n        apiKeyEnv: OTHER_KEY\n        baseURL: https://other.example\n      magpie: null\n", expectCustom: true, expectOther: true},
		{name: "magpie-empty-flow", body: "  config:\n    custom: keep-me\n    providers:\n      other:\n        apiKeyEnv: OTHER_KEY\n        baseURL: https://other.example\n      magpie: {}\n", expectCustom: true, expectOther: true},
	}
	for _, state := range states {
		t.Run(state.name, func(t *testing.T) {
			home := setupTest(t)
			profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
			text := `# user profile comment: keep me
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
` + state.body + `- id: agent-default-model
  config:
    provider: magpie
    model: old-default
`
			if err := os.WriteFile(profilePath, []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if strings.Contains(strings.ToLower(stderr), "warning") {
				t.Fatalf("unexpected warning for %s: %s", state.name, stderr)
			}
			rendered := readFile(t, profilePath)
			entries := yamlEntries(t, profilePath)
			llm := entries["llm-pi-ai"]
			if llm == nil {
				t.Fatalf("llm-pi-ai entry missing:\n%s", rendered)
			}
			requireString(t, llm, "config.providers.magpie.baseURL", testServer.URL, "filled magpie baseURL")
			requireString(t, llm, "config.providers.magpie.apiKeyEnv", APIKeyEnv, "filled magpie apiKeyEnv")
			requireString(t, llm, "config.providers.magpie.api", "openai-completions", "filled magpie api")
			modelsValue := valueAt(t, llm, "config.providers.magpie.models")
			models, _ := modelsValue.([]any)
			if len(models) == 0 {
				t.Fatalf("filled magpie models missing:\n%s", rendered)
			}
			if state.expectCustom {
				requireString(t, llm, "config.custom", "keep-me", "existing config custom field")
			}
			if state.expectOther {
				other := valueAt(t, llm, "config.providers.other")
				if other == nil {
					t.Fatalf("other provider missing:\n%s", rendered)
				}
				requireString(t, other, "baseURL", "https://other.example", "other provider baseURL")
			}
			defaultEntry := entries["agent-default-model"]
			if defaultEntry == nil {
				t.Fatalf("agent-default-model missing:\n%s", rendered)
			}
			requireString(t, defaultEntry, "config.model", testDefault, "default model updated with parent fill")
		})
	}
}

func TestDSHDuplicateModelsWithMCPUpdateRefusesWholeProfile(t *testing.T) {
	for _, syntax := range []string{"flow", "block"} {
		t.Run(syntax, func(t *testing.T) {
			home := setupTest(t)
			globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
			globalText := "# user global comment: keep me\n" +
				"- insert:\n" +
				"    - id: mcp-user\n" +
				"      name: '@deepseek-ai/dsh-mcp-client'\n" +
				"      config:\n" +
				"        serverName: user-mcp\n" +
				"        transport: streamable-http\n" +
				"        url: https://user.example/mcp\n"
			if err := os.WriteFile(globalPath, []byte(globalText), 0o644); err != nil {
				t.Fatal(err)
			}
			profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
			var modelsLine string
			if syntax == "flow" {
				modelsLine = "        models: [{id: group/deepseek-v4.1-flash, label: first}, {id: group/deepseek-v4.1-flash, label: second}]"
			} else {
				modelsLine = "        models:\n          - id: group/deepseek-v4.1-flash\n            label: first\n          - id: group/deepseek-v4.1-flash\n            label: second"
			}
			profileText := `# user profile comment: keep me
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
` + modelsLine + `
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
			before := takeSnapshot(t, filepath.Join(home, ".dsh"))
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if after := takeSnapshot(t, filepath.Join(home, ".dsh")); !reflect.DeepEqual(before, after) {
				t.Fatal("DSH candidate group changed after duplicate model refusal")
			}
			if got := readFile(t, profilePath); got != profileText {
				t.Fatalf("profile with duplicate models was modified by provider or MCP stage:\n%s", got)
			}
			if count := countWarningLinesContaining(stderr, "duplicate model id", "remove or rename"); count != 1 {
				t.Fatalf("expected duplicate warning line once, got %d: %s", count, stderr)
			}
			globalServers := yamlInsertItems(t, globalPath)
			if _, exists := globalServers["magpie-web-search"]; exists {
				t.Fatalf("profile-scoped MCP server was duplicated into global patch:\n%s", readFile(t, globalPath))
			}
			if globalServers["magpie-hub"] != nil {
				t.Fatalf("global MCP supplement ran after refused profile:\n%s", readFile(t, globalPath))
			}
			cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
			requireString(t, cfg, "model_providers.magpie.base_url", testServer.URL+"/v1", "Codex rendered after refused profile")
			settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
			requireString(t, settings, "env.ANTHROPIC_BASE_URL", testServer.URL, "Claude rendered after refused profile")
		})
	}
}

func TestDSHScanIncompleteStopsMCPAndGlobalSupplement(t *testing.T) {
	cases := []struct {
		name         string
		setup        func(*testing.T, string)
		warningParts []string
	}{
		{
			name: "profiles-root-symlink",
			setup: func(t *testing.T, home string) {
				profiles := filepath.Join(home, ".dsh", "profiles")
				outside := filepath.Join(t.TempDir(), "outside-profiles")
				if err := os.Rename(profiles, outside); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, profiles); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			},
			warningParts: []string{"dsh", "profiles", "symlink"},
		},
		{
			name: "non-regular-patch",
			setup: func(t *testing.T, home string) {
				dir := filepath.Join(home, ".dsh", "profiles", "odd")
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				patchPath := filepath.Join(dir, "cordis.patch.yml")
				if err := syscall.Mkfifo(patchPath, 0o600); err != nil {
					t.Skipf("mkfifo unavailable: %v", err)
				}
			},
			warningParts: []string{"dsh", "patch", "regular"},
		},
		{
			name: "profiles-directory-read-failure",
			setup: func(t *testing.T, home string) {
				profiles := filepath.Join(home, ".dsh", "profiles")
				if err := os.Chmod(profiles, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(profiles, 0o755) })
			},
			warningParts: []string{"dsh", "profiles"},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			home := setupTest(t)
			if testCase.setup != nil {
				testCase.setup(t, home)
			}
			globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
			globalBefore := readFile(t, globalPath)
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			lower := strings.ToLower(stderr)
			if !strings.Contains(lower, "warning") {
				t.Fatalf("expected warning for incomplete DSH scan, got %q", stderr)
			}
			for _, part := range testCase.warningParts {
				if !strings.Contains(lower, strings.ToLower(part)) {
					t.Fatalf("warning %q missing %q", stderr, part)
				}
			}
			if got := readFile(t, globalPath); got != globalBefore {
				t.Fatalf("DSH global patch was supplemented/changed despite incomplete scan:\n%s", got)
			}
			cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
			requireString(t, cfg, "model_providers.magpie.base_url", testServer.URL+"/v1", "Codex rendered after DSH scan failure")
			settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
			requireString(t, settings, "env.ANTHROPIC_BASE_URL", testServer.URL, "Claude rendered after DSH scan failure")
		})
	}
}

func fileMtime(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.ModTime().UnixNano()
}

func TestMultiFileWriteGroupsStopWithoutPartialWrites(t *testing.T) {
	t.Run("claude settings staging failure leaves user config untouched", func(t *testing.T) {
		home := setupTest(t)
		settingsPath := filepath.Join(home, ".claude", "settings.json")
		userPath := filepath.Join(home, ".claude.json")
		claudeDir := filepath.Join(home, ".claude")
		settingsBefore := readFile(t, settingsPath)
		userBefore := readFile(t, userPath)
		if err := os.Chmod(claudeDir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(claudeDir, 0o755) })
		stderr, code := renderConfigStderr(t, testServer.URL)
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		if !strings.Contains(strings.ToLower(stderr), "warning") {
			t.Fatalf("expected write warning: %s", stderr)
		}
		if got := readFile(t, settingsPath); got != settingsBefore {
			t.Fatalf("settings.json changed despite staging failure:\n%s", got)
		}
		if got := readFile(t, userPath); got != userBefore {
			t.Fatalf(".claude.json changed after settings staging failure:\n%s", got)
		}
		cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
		requireString(t, cfg, "model_providers.magpie.base_url", testServer.URL+"/v1", "Codex rendered when Claude settings staging failed")
		entries := yamlEntries(t, filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml"))
		requireString(t, valueAt(t, entries["llm-pi-ai"], "config.providers.magpie"), "baseURL", testServer.URL, "DSH rendered when Claude settings staging failed")
	})

	t.Run("claude user config staging failure leaves settings untouched", func(t *testing.T) {
		home := setupTest(t)
		settingsPath := filepath.Join(home, ".claude", "settings.json")
		userPath := filepath.Join(home, ".claude.json")
		settingsBefore := readFile(t, settingsPath)
		userBefore := readFile(t, userPath)
		if err := os.Chmod(home, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(home, 0o755) })
		stderr, code := renderConfigStderr(t, testServer.URL)
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		if !strings.Contains(strings.ToLower(stderr), "warning") {
			t.Fatalf("expected write warning: %s", stderr)
		}
		if got := readFile(t, settingsPath); got != settingsBefore {
			t.Fatalf("settings.json changed despite user config staging failure:\n%s", got)
		}
		if got := readFile(t, userPath); got != userBefore {
			t.Fatalf(".claude.json changed despite staging failure:\n%s", got)
		}
		cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
		requireString(t, cfg, "model_providers.magpie.base_url", testServer.URL+"/v1", "Codex rendered when Claude user config staging failed")
	})

	t.Run("dsh provider group failure leaves profile and global untouched", func(t *testing.T) {
		home := setupTest(t)
		globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
		globalText := readFile(t, globalPath) + `
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_GLOBAL_KEY
        baseURL: https://old-global.example
        api: openai-completions
`
		if err := os.WriteFile(globalPath, []byte(globalText), 0o644); err != nil {
			t.Fatal(err)
		}
		profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
		profileBefore := readFile(t, profilePath)
		globalBefore := globalText
		dshHome := filepath.Join(home, ".dsh")
		if err := os.Chmod(dshHome, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dshHome, 0o755) })
		stderr, code := renderConfigStderr(t, testServer.URL)
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		if !strings.Contains(strings.ToLower(stderr), "warning") {
			t.Fatalf("expected write warning: %s", stderr)
		}
		if got := readFile(t, profilePath); got != profileBefore {
			t.Fatalf("profile changed despite DSH provider group staging failure:\n%s", got)
		}
		if got := readFile(t, globalPath); got != globalBefore {
			t.Fatalf("global patch changed despite DSH provider group staging failure:\n%s", got)
		}
		cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
		requireString(t, cfg, "model_providers.magpie.base_url", testServer.URL+"/v1", "Codex rendered when DSH provider group failed")
		settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
		requireString(t, settings, "env.ANTHROPIC_BASE_URL", testServer.URL, "Claude rendered when DSH provider group failed")
	})

	t.Run("dsh mcp group failure leaves all patch files untouched", func(t *testing.T) {
		home := setupTest(t)
		globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
		globalBefore := readFile(t, globalPath)
		aaaDir := filepath.Join(home, ".dsh", "profiles", "aaa")
		if err := os.MkdirAll(aaaDir, 0o755); err != nil {
			t.Fatal(err)
		}
		aaaPath := filepath.Join(aaaDir, "cordis.patch.yml")
		aaaText := `- insert:
    - id: mcp-magpie-hub
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-hub
        transport: streamable-http
        url: https://old.example/mcp/magpie/hub
`
		if err := os.WriteFile(aaaPath, []byte(aaaText), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(aaaDir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(aaaDir, 0o755) })
		stderr, code := renderConfigStderr(t, testServer.URL)
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		if !strings.Contains(strings.ToLower(stderr), "warning") {
			t.Fatalf("expected write warning: %s", stderr)
		}
		if got := readFile(t, globalPath); got != globalBefore {
			t.Fatalf("global MCP patch changed despite group staging failure:\n%s", got)
		}
		if got := readFile(t, aaaPath); got != aaaText {
			t.Fatalf("profile MCP patch changed despite group staging failure:\n%s", got)
		}
		cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
		requireString(t, cfg, "model_providers.magpie.base_url", testServer.URL+"/v1", "Codex rendered when DSH MCP group failed")
		settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
		requireString(t, settings, "env.ANTHROPIC_BASE_URL", testServer.URL, "Claude rendered when DSH MCP group failed")
	})

	t.Run("codex group staging failure leaves catalog mtime and config untouched", func(t *testing.T) {
		home := setupTest(t)
		codexHome := filepath.Join(home, ".codex")
		configPath := filepath.Join(codexHome, "config.toml")
		catalogDir := filepath.Join(codexHome, "catalog")
		if err := os.MkdirAll(catalogDir, 0o755); err != nil {
			t.Fatal(err)
		}
		catalogPath := filepath.Join(catalogDir, "models.json")
		if err := os.Rename(filepath.Join(codexHome, "models.json"), catalogPath); err != nil {
			t.Fatal(err)
		}
		configText := "model_catalog_json = \"catalog/models.json\"\n" + readFile(t, configPath)
		if err := os.WriteFile(configPath, []byte(configText), 0o644); err != nil {
			t.Fatal(err)
		}
		configBefore := readFile(t, configPath)
		catalogBefore := readFile(t, catalogPath)
		catalogMtime := fileMtime(t, catalogPath)
		if err := os.Chmod(codexHome, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(codexHome, 0o755) })
		stderr, code := renderConfigStderr(t, testServer.URL)
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		if !strings.Contains(strings.ToLower(stderr), "warning") {
			t.Fatalf("expected write warning: %s", stderr)
		}
		if got := readFile(t, configPath); got != configBefore {
			t.Fatalf("Codex config changed despite group staging failure:\n%s", got)
		}
		if got := readFile(t, catalogPath); got != catalogBefore {
			t.Fatalf("Codex catalog content changed despite group staging failure:\n%s", got)
		}
		if got := fileMtime(t, catalogPath); got != catalogMtime {
			t.Fatalf("Codex catalog was rewritten during rollback (mtime changed)")
		}
		entries := yamlEntries(t, filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml"))
		requireString(t, valueAt(t, entries["llm-pi-ai"], "config.providers.magpie"), "baseURL", testServer.URL, "DSH rendered when Codex group failed")
		settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
		requireString(t, settings, "env.ANTHROPIC_BASE_URL", testServer.URL, "Claude rendered when Codex group failed")
	})
}

func TestFileWriteGroupCommitFailureRollsBackCommittedFiles(t *testing.T) {
	dir := t.TempDir()
	aPath := filepath.Join(dir, "a.txt")
	bPath := filepath.Join(dir, "b.txt")
	newPath := filepath.Join(dir, "new.txt")
	if err := os.WriteFile(aPath, []byte("old-a"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bPath, []byte("old-b"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &Renderer{}
	entries := []fileTransactionEntry{
		{path: aPath, text: "new-a", newMode: 0o600},
		{path: newPath, text: "new-file", newMode: 0o600},
		{path: bPath, text: "new-b", newMode: 0o600},
	}
	staged, err := r.stageFileGroup(entries)
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	rename := func(oldName, newName string) error {
		if newName == bPath {
			return fmt.Errorf("injected rename failure")
		}
		return os.Rename(oldName, newName)
	}
	changed, err := r.commitStagedFileGroup(staged, rename)
	if changed {
		t.Fatal("commit reported changed despite failure")
	}
	if err == nil || !strings.Contains(err.Error(), bPath) || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("unexpected commit error: %v", err)
	}
	if got := readFile(t, aPath); got != "old-a" {
		t.Fatalf("a.txt was not rolled back: %q", got)
	}
	if got := readFile(t, bPath); got != "old-b" {
		t.Fatalf("b.txt changed despite failed commit: %q", got)
	}
	if _, err := os.Lstat(newPath); !os.IsNotExist(err) {
		t.Fatalf("newly committed file was not removed during rollback: %v", err)
	}
	entriesInDir, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entriesInDir {
		if strings.Contains(entry.Name(), ".tmp.") || strings.Contains(entry.Name(), ".rollback.") {
			t.Errorf("temporary file left behind after rollback: %s", entry.Name())
		}
	}
	info, err := os.Lstat(aPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o640 {
		t.Errorf("rollback did not restore original mode: %v", info.Mode().Perm())
	}
}
