package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	toml "github.com/pelletier/go-toml/v2"
	"go.yaml.in/yaml/v3"
)

const (
	oldToken        = "sk-old-plaintext-token"
	rendererTimeout = 120 * time.Second
	catalogTimeout  = 60 * time.Second
)

var (
	claudeAliases = []string{
		"ANTHROPIC_MODEL",
		"ANTHROPIC_DEFAULT_OPUS_MODEL",
		"ANTHROPIC_DEFAULT_SONNET_MODEL",
		"ANTHROPIC_DEFAULT_HAIKU_MODEL",
		"ANTHROPIC_DEFAULT_FABLE_MODEL",
	}
	mcpPaths = [][2]string{
		{"magpie-web-search", "/mcp/magpie/web-search"},
		{"magpie-image-gen", "/mcp/magpie/image"},
		{"magpie-vision", "/mcp/magpie/vision"},
		{"magpie-hub", "/mcp/magpie/hub"},
	}
)

var (
	checksRun int
	failures  []string
)

func check(condition bool, message string) {
	checksRun++
	if condition {
		fmt.Printf("ok   %s\n", message)
	} else {
		fmt.Printf("FAIL %s\n", message)
		failures = append(failures, message)
	}
}

func resolvePath(path string) string {
	if path == "" {
		path = "."
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		absolute = path
	}
	if resolved, err := filepath.EvalSymlinks(absolute); err == nil {
		return resolved
	}
	return absolute
}

func loadYAMLDocument(path string) any {
	raw, err := os.ReadFile(path)
	if err != nil {
		check(false, fmt.Sprintf("%s is valid YAML: %v", filepath.Base(path), err))
		return []any{}
	}
	var document yaml.Node
	if err := yaml.Unmarshal(raw, &document); err != nil {
		check(false, fmt.Sprintf("%s is valid YAML: %v", filepath.Base(path), err))
		return []any{}
	}
	if document.Kind == 0 {
		return nil
	}
	return yamlNodeToValue(&document)
}

func yamlNodeToValue(node *yaml.Node) any {
	if node == nil {
		return nil
	}
	switch node.Kind {
	case yaml.DocumentNode:
		if len(node.Content) == 0 {
			return nil
		}
		return yamlNodeToValue(node.Content[0])
	case yaml.AliasNode:
		return yamlNodeToValue(node.Alias)
	case yaml.MappingNode:
		out := make(map[string]any)
		for index := 0; index+1 < len(node.Content); index += 2 {
			key := node.Content[index].Value
			out[key] = yamlNodeToValue(node.Content[index+1])
		}
		return out
	case yaml.SequenceNode:
		out := make([]any, 0, len(node.Content))
		for _, child := range node.Content {
			out = append(out, yamlNodeToValue(child))
		}
		return out
	case yaml.ScalarNode:
		tag := node.ShortTag()
		if tag == "!!js" || node.Tag == "!!js" || strings.HasSuffix(node.Tag, ":js") {
			return node.Value
		}
		var value any
		if err := node.Decode(&value); err != nil {
			return node.Value
		}
		return value
	default:
		return nil
	}
}

func loadJSONDocument(path string) map[string]any {
	raw, err := os.ReadFile(path)
	if err != nil {
		check(false, fmt.Sprintf("%s is valid JSON: %v", path, err))
		return map[string]any{}
	}
	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		check(false, fmt.Sprintf("%s is valid JSON: %v", path, err))
		return map[string]any{}
	}
	if document == nil {
		return map[string]any{}
	}
	return document
}

func asMap(value any) map[string]any {
	if value == nil {
		return nil
	}
	mapping, _ := value.(map[string]any)
	return mapping
}

func codexHeadersAbsentOrEmpty(table map[string]any) bool {
	raw, exists := table["http_headers"]
	if !exists {
		return true
	}
	headers, ok := raw.(map[string]any)
	return ok && len(headers) == 0
}

func dig(value any, keys ...string) (any, bool) {
	current := value
	for _, key := range keys {
		mapping, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		next, exists := mapping[key]
		if !exists {
			return nil, false
		}
		current = next
	}
	return current, true
}

func toFloat(value any) (float64, bool) {
	switch typed := value.(type) {
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case uint64:
		return float64(typed), true
	case float64:
		return typed, true
	case json.Number:
		parsed, err := strconv.ParseFloat(string(typed), 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

func numEquals(value any, want float64) bool {
	parsed, ok := toFloat(value)
	return ok && parsed == want
}

func stringEquals(value any, want string) bool {
	text, ok := value.(string)
	return ok && text == want
}

func listEqualsStrings(value any, want []string) bool {
	list, ok := value.([]any)
	if !ok || len(list) != len(want) {
		return false
	}
	for index, item := range list {
		text, ok := item.(string)
		if !ok || text != want[index] {
			return false
		}
	}
	return true
}

func containsString(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

func truncateRunes(text string, limit int) string {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) > limit {
		runes = runes[:limit]
	}
	return string(runes)
}

type commandResult struct {
	returncode int
	stdout     string
	stderr     string
}

func runCommand(timeout time.Duration, executable string, args []string, environment []string) commandResult {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	command := exec.CommandContext(ctx, executable, args...)
	command.Env = environment
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	result := commandResult{stdout: stdout.String(), stderr: stderr.String()}
	if err == nil {
		return result
	}
	var exitError *exec.ExitError
	if errors.As(err, &exitError) {
		result.returncode = exitError.ExitCode()
	} else {
		result.returncode = -1
		if result.stderr == "" {
			result.stderr = err.Error()
		}
	}
	return result
}

func buildEnvironment(overrides map[string]string) []string {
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

type seenRequest struct {
	path string
	auth string
}

type modelsHandler struct {
	mu     sync.Mutex
	seen   []seenRequest
	models []byte
	key    string
}

func (h *modelsHandler) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	h.mu.Lock()
	h.seen = append(h.seen, seenRequest{path: request.URL.Path, auth: request.Header.Get("Authorization")})
	h.mu.Unlock()
	if request.URL.Path != "/v1/models" {
		writer.WriteHeader(http.StatusNotFound)
		return
	}
	if h.key != "" && request.Header.Get("Authorization") != "Bearer "+h.key {
		writer.WriteHeader(http.StatusUnauthorized)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	writer.Header().Set("Content-Length", strconv.Itoa(len(h.models)))
	_, _ = writer.Write(h.models)
}

func (h *modelsHandler) snapshotSeen() []seenRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]seenRequest, len(h.seen))
	copy(out, h.seen)
	return out
}

type fileState struct {
	hash  string
	mtime int64
}

func snapshotTree(root string) (map[string]fileState, error) {
	state := make(map[string]fileState)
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
		sum := sha256.Sum256(raw)
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		state[filepath.ToSlash(relative)] = fileState{
			hash:  hex.EncodeToString(sum[:]),
			mtime: info.ModTime().UnixNano(),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return state, nil
}

func runCheck() int {
	home := resolvePath(os.Getenv("HOME"))
	dshHomeEnv := os.Getenv("DSH_HOME")
	if dshHomeEnv == "" {
		dshHomeEnv = filepath.Join(home, ".dsh")
	}
	dshHome := resolvePath(dshHomeEnv)
	codexHomeEnv := os.Getenv("CODEX_HOME")
	if codexHomeEnv == "" {
		codexHomeEnv = filepath.Join(home, ".codex")
	}
	codexHome := resolvePath(codexHomeEnv)
	apiKey := os.Getenv("MAGPIE_API_KEY")
	defaultModel := os.Getenv("MAGPIE_DEFAULT_MODEL")
	modelsFixture := os.Getenv("MAGPIE_MODELS_FIXTURE")
	renderer := os.Getenv("RENDER_CONFIG")
	if renderer == "" {
		renderer = "/usr/local/bin/render-config"
	}

	// The copied fixture carries @HOME@ in paths that must match the container.
	_ = filepath.WalkDir(home, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() >= 1_000_000 {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil || !utf8.Valid(raw) || !bytes.Contains(raw, []byte("@HOME@")) {
			return nil
		}
		updated := bytes.ReplaceAll(raw, []byte("@HOME@"), []byte(home))
		_ = os.WriteFile(path, updated, info.Mode().Perm())
		return nil
	})

	if info, err := os.Stat(renderer); err == nil && !info.IsDir() {
		check(true, fmt.Sprintf("%s exists", renderer))
	} else {
		check(false, fmt.Sprintf("%s exists", renderer))
	}
	if info, err := os.Stat(renderer); err == nil && info.Mode().Perm()&0o111 != 0 {
		check(true, fmt.Sprintf("%s is executable", renderer))
	} else {
		check(false, fmt.Sprintf("%s is executable", renderer))
	}

	modelsRaw, err := os.ReadFile(modelsFixture)
	if err != nil {
		check(false, fmt.Sprintf("models fixture %s is readable: %v", modelsFixture, err))
		return 1
	}
	var modelsDocument struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(modelsRaw, &modelsDocument); err != nil {
		check(false, fmt.Sprintf("models fixture %s is valid JSON: %v", modelsFixture, err))
		return 1
	}
	expectedModels := make([]string, 0, len(modelsDocument.Data))
	for _, item := range modelsDocument.Data {
		expectedModels = append(expectedModels, item.ID)
	}

	handler := &modelsHandler{models: modelsRaw, key: apiKey}
	server := httptest.NewServer(handler)
	defer server.Close()
	base := server.URL

	environment := buildEnvironment(map[string]string{
		"HOME":                 home,
		"DSH_HOME":             dshHome,
		"CODEX_HOME":           codexHome,
		"MAGPIE_BASE_URL":      base,
		"MAGPIE_API_KEY":       apiKey,
		"MAGPIE_DEFAULT_MODEL": defaultModel,
	})

	render := func() commandResult {
		return runCommand(rendererTimeout, renderer, nil, environment)
	}

	first := render()
	check(first.returncode == 0, fmt.Sprintf("render-config exits 0: %s", truncateRunes(first.stderr, 300)))
	seen := handler.snapshotSeen()
	fetched := false
	for _, request := range seen {
		if request.path == "/v1/models" {
			fetched = true
		}
	}
	check(fetched, "render-config fetched /v1/models")
	sentBearer := false
	for _, request := range seen {
		if request.auth == "Bearer "+apiKey {
			sentBearer = true
		}
	}
	check(sentBearer, "render-config sent the bearer token to /v1/models")

	// --- DSH provider/models ------------------------------------------------
	profilePath := filepath.Join(dshHome, "profiles", "multica", "cordis.patch.yml")
	profileValue := loadYAMLDocument(profilePath)
	entries := make(map[string]map[string]any)
	if profileList, ok := profileValue.([]any); ok {
		for _, rawEntry := range profileList {
			entry, ok := rawEntry.(map[string]any)
			if !ok {
				continue
			}
			if id, ok := entry["id"].(string); ok {
				entries[id] = entry
			}
		}
	}
	llmEntry, hasLLM := entries["llm-pi-ai"]
	check(hasLLM, "dsh profile has llm-pi-ai")
	if hasLLM {
		providers := asMap(func() any { value, _ := dig(llmEntry, "config", "providers"); return value }())
		_, hasZhongshu := providers["zhongshu"]
		check(hasZhongshu, "dsh user provider zhongshu preserved")
		zhongshu := asMap(providers["zhongshu"])
		check(stringEquals(zhongshu["baseURL"], "https://zhongshu.example/v1"), "dsh user provider is unchanged")
		magpie := asMap(providers["magpie"])
		check(stringEquals(magpie["baseURL"], base), "dsh magpie baseURL rendered")
		check(stringEquals(magpie["apiKeyEnv"], "MAGPIE_API_KEY"), "dsh magpie uses MAGPIE_API_KEY")
		retry := asMap(magpie["retryPolicy"])
		check(numEquals(retry["maxRetries"], 5), "dsh magpie retryPolicy preserved")
		var modelIDs []string
		if modelList, ok := magpie["models"].([]any); ok {
			for _, rawModel := range modelList {
				if model, ok := rawModel.(map[string]any); ok {
					if id, ok := model["id"].(string); ok {
						modelIDs = append(modelIDs, id)
					}
				}
			}
		}
		firstMatches := len(modelIDs) >= 1 && modelIDs[0] == defaultModel
		firstShown := []string{}
		if len(modelIDs) > 0 {
			firstShown = modelIDs[:1]
		}
		check(firstMatches, fmt.Sprintf("dsh default model is first: %v", firstShown))
		for _, modelID := range expectedModels {
			check(containsString(modelIDs, modelID), fmt.Sprintf("dsh model %s rendered", modelID))
		}
		strictWant := make([]string, 0, len(expectedModels))
		if defaultModel != "" && containsString(expectedModels, defaultModel) {
			strictWant = append(strictWant, defaultModel)
		}
		for _, modelID := range expectedModels {
			if modelID != defaultModel {
				strictWant = append(strictWant, modelID)
			}
		}
		if defaultModel == "" || !containsString(expectedModels, defaultModel) {
			// No default model reordering: gateway order is authoritative.
			strictWant = append([]string{}, expectedModels...)
		}
		check(reflect.DeepEqual(modelIDs, strictWant), fmt.Sprintf("dsh magpie models strictly match /v1/models: %v", modelIDs))
		check(!containsString(modelIDs, "user/magpie-only-model"), "dsh unmarked model under magpie removed by strict sync")
	}
	defaultEntry := entries["agent-default-model"]
	expectedDefaultConfig := map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"}
	var defaultConfig any
	if defaultEntry != nil {
		defaultConfig = defaultEntry["config"]
	}
	check(reflect.DeepEqual(defaultConfig, expectedDefaultConfig), "dsh user agent-default-model preserved")
	profileRaw, _ := os.ReadFile(profilePath)
	profileText := string(profileRaw)
	check(strings.Contains(profileText, "# user profile comment: keep me"), "dsh profile comment kept")
	check(strings.Contains(profileText, "# user comment between entries: keep me"), "dsh comment between entries kept")
	check(!strings.Contains(profileText, apiKey), "dsh profile has no literal API key")
	check(!strings.Contains(profileText, oldToken), "dsh profile has no old literal token")

	// --- DSH MCP ------------------------------------------------------------
	globalPath := filepath.Join(dshHome, "cordis.patch.yml")
	globalValue := loadYAMLDocument(globalPath)
	servers := make(map[string]map[string]any)
	if globalList, ok := globalValue.([]any); ok {
		for _, rawEntry := range globalList {
			entry, ok := rawEntry.(map[string]any)
			if !ok {
				continue
			}
			insertList, ok := entry["insert"].([]any)
			if !ok {
				continue
			}
			for _, rawItem := range insertList {
				item, ok := rawItem.(map[string]any)
				if !ok {
					continue
				}
				config := asMap(item["config"])
				if name, ok := config["serverName"].(string); ok {
					servers[name] = item
				}
			}
		}
	}
	_, hasUserMCP := servers["user-mcp"]
	check(hasUserMCP, "dsh user MCP server preserved")
	for _, pair := range mcpPaths {
		serverName, suffix := pair[0], pair[1]
		item := servers[serverName]
		check(item != nil, fmt.Sprintf("dsh MCP %s rendered", serverName))
		if item != nil {
			config := asMap(item["config"])
			check(stringEquals(config["url"], base+suffix), fmt.Sprintf("dsh MCP %s URL rendered", serverName))
			headers := asMap(config["headers"])
			authorization := fmt.Sprintf("%v", headers["Authorization"])
			check(strings.Contains(authorization, "process.env.MAGPIE_API_KEY"), fmt.Sprintf("dsh MCP %s uses the environment credential", serverName))
		}
	}
	globalRaw, _ := os.ReadFile(globalPath)
	globalText := string(globalRaw)
	check(strings.Contains(globalText, "# user global comment: keep me"), "dsh global comment kept")
	check(!strings.Contains(globalText, apiKey), "dsh global patch has no literal API key")
	check(!strings.Contains(globalText, oldToken), "dsh global patch has no old literal token")

	// --- Codex --------------------------------------------------------------
	configPath := filepath.Join(codexHome, "config.toml")
	configRaw, _ := os.ReadFile(configPath)
	configText := string(configRaw)
	config := map[string]any{}
	if err := toml.Unmarshal(configRaw, &config); err != nil {
		check(false, fmt.Sprintf("Codex config.toml parses: %v", err))
	}
	userProvider := asMap(func() any { value, _ := dig(config, "model_providers", "user"); return value }())
	check(stringEquals(userProvider["base_url"], "https://user.example/v1"), "Codex user provider preserved")
	magpieConfig := asMap(func() any { value, _ := dig(config, "model_providers", "magpie"); return value }())
	check(stringEquals(magpieConfig["base_url"], base+"/v1"), "Codex magpie base_url rendered")
	check(stringEquals(magpieConfig["env_key"], "MAGPIE_API_KEY"), "Codex magpie uses env_key")
	_, hasExperimental := magpieConfig["experimental_bearer_token"]
	check(!hasExperimental, "Codex magpie plaintext token removed")
	check(numEquals(magpieConfig["request_max_retries"], 3), "Codex user key inside magpie table preserved")
	userMCP := asMap(func() any { value, _ := dig(config, "mcp_servers", "user"); return value }())
	check(stringEquals(userMCP["command"], "user-mcp"), "Codex user MCP preserved")
	for _, pair := range mcpPaths {
		serverName, suffix := pair[0], pair[1]
		table := asMap(func() any { value, _ := dig(config, "mcp_servers", serverName); return value }())
		check(stringEquals(table["url"], base+suffix), fmt.Sprintf("Codex MCP %s URL rendered", serverName))
		check(stringEquals(table["bearer_token_env_var"], "MAGPIE_API_KEY"), fmt.Sprintf("Codex MCP %s uses the env credential", serverName))
		check(codexHeadersAbsentOrEmpty(table), fmt.Sprintf("Codex MCP %s has no plaintext headers", serverName))
	}
	web := asMap(func() any { value, _ := dig(config, "mcp_servers", "magpie-web-search"); return value }())
	check(numEquals(web["startup_timeout_sec"], 42), "Codex user key inside MCP table preserved")
	hub := asMap(func() any { value, _ := dig(config, "mcp_servers", "magpie-hub"); return value }())
	check(numEquals(hub["startup_timeout_sec"], 17), "Codex user key inside hub MCP table preserved")
	check(stringEquals(config["model"], defaultModel), "Codex default model rendered")
	check(stringEquals(config["model_provider"], "magpie"), "Codex provider is magpie")
	catalogPathRaw, _ := config["model_catalog_json"].(string)
	catalogResolved := resolvePath(catalogPathRaw)
	check(catalogResolved == resolvePath(filepath.Join(codexHome, "models.json")), "Codex model_catalog_json points at the fixture catalog")
	for _, comment := range []string{
		"# user comment inside magpie provider: keep me",
		"# user comment after magpie provider: keep me",
		"# user comment after magpie web-search: keep me",
		"# user comment after magpie hub: keep me",
	} {
		check(strings.Contains(configText, comment), fmt.Sprintf("Codex comment kept: %s", comment))
	}
	check(!strings.Contains(configText, apiKey), "Codex config has no literal API key")
	check(!strings.Contains(configText, oldToken), "Codex config has no old literal token")

	catalog := loadJSONDocument(filepath.Join(codexHome, "models.json"))
	var slugs []string
	if catalogModels, ok := catalog["models"].([]any); ok {
		for _, rawEntry := range catalogModels {
			if entry, ok := rawEntry.(map[string]any); ok {
				if slug, ok := entry["slug"].(string); ok {
					slugs = append(slugs, slug)
				}
			}
		}
	}
	for _, modelID := range expectedModels {
		check(containsString(slugs, modelID), fmt.Sprintf("Codex catalog model %s rendered", modelID))
	}
	check(containsString(slugs, "user/custom-model"), "Codex user catalog model preserved")

	codex, codexErr := exec.LookPath("codex")
	check(codexErr == nil && codex != "", "codex executable is available in the image")
	if codexErr == nil && codex != "" {
		parsed := runCommand(catalogTimeout, codex, []string{"debug", "models"}, environment)
		check(parsed.returncode == 0, fmt.Sprintf("codex parses the merged catalog: %s", truncateRunes(parsed.stderr, 300)))
		if parsed.returncode == 0 {
			var parsedDocument map[string]any
			if err := json.Unmarshal([]byte(parsed.stdout), &parsedDocument); err == nil {
				var parsedSlugs []string
				if parsedModels, ok := parsedDocument["models"].([]any); ok {
					for _, rawEntry := range parsedModels {
						if entry, ok := rawEntry.(map[string]any); ok {
							if slug, ok := entry["slug"].(string); ok {
								parsedSlugs = append(parsedSlugs, slug)
							}
						}
					}
				}
				check(containsString(parsedSlugs, defaultModel), "codex sees the rendered default model")
			} else {
				check(false, fmt.Sprintf("codex debug models output parses: %v", err))
			}
		}
	}

	// --- Claude Code --------------------------------------------------------
	settingsPath := filepath.Join(home, ".claude", "settings.json")
	settings := loadJSONDocument(settingsPath)
	environmentMap := asMap(settings["env"])
	check(stringEquals(environmentMap["KEEP_ME"], "yes"), "Claude user env key preserved")
	check(stringEquals(environmentMap["ANTHROPIC_BASE_URL"], base), "Claude base URL rendered")
	check(stringEquals(environmentMap["ANTHROPIC_AUTH_TOKEN"], apiKey), "Claude auth token rendered")
	for _, alias := range claudeAliases {
		check(stringEquals(environmentMap[alias], defaultModel), fmt.Sprintf("Claude %s rendered", alias))
	}
	permissions := asMap(settings["permissions"])
	check(listEqualsStrings(permissions["allow"], []string{"Bash(ls:*)"}), "Claude user settings preserved")
	picker := asMap(settings["modelPicker"])
	pickerOptions, _ := picker["options"].([]any)
	pickerModels := make([]string, 0, len(pickerOptions))
	for _, rawOption := range pickerOptions {
		option := asMap(rawOption)
		if id, ok := option["model"].(string); ok {
			pickerModels = append(pickerModels, id)
		}
	}
	replaceBuiltIn, _ := picker["replaceBuiltInOptions"].(bool)
	check(len(pickerOptions) > 0, "Claude modelPicker.options is non-empty")
	check(len(pickerModels) == len(expectedModels), "Claude modelPicker.options covers every /v1/models entry")
	check(reflect.DeepEqual(pickerModels, expectedModels), "Claude modelPicker model IDs match /v1/models")
	check(replaceBuiltIn, "Claude modelPicker replaces built-in options")
	check(containsString(pickerModels, defaultModel), "Claude modelPicker includes MAGPIE_DEFAULT_MODEL")

	claudePath := filepath.Join(home, ".claude.json")
	claude := loadJSONDocument(claudePath)
	claudeServers := asMap(claude["mcpServers"])
	_, hasClaudeUserMCP := claudeServers["user-mcp"]
	check(hasClaudeUserMCP, "Claude user MCP server preserved")
	for _, pair := range mcpPaths {
		serverName, suffix := pair[0], pair[1]
		entry := asMap(claudeServers[serverName])
		check(stringEquals(entry["url"], base+suffix), fmt.Sprintf("Claude MCP %s URL rendered", serverName))
		headers := asMap(entry["headers"])
		check(stringEquals(headers["Authorization"], "Bearer "+apiKey), fmt.Sprintf("Claude MCP %s uses the bearer token", serverName))
	}
	check(numEquals(claude["numStartups"], 7), "Claude user state preserved")
	settingsRaw, _ := os.ReadFile(settingsPath)
	check(!strings.Contains(string(settingsRaw), oldToken), "Claude settings old token replaced")
	claudeRaw, _ := os.ReadFile(claudePath)
	check(!strings.Contains(string(claudeRaw), oldToken), "Claude MCP old token replaced")

	// --- Idempotency: a second run must not write anything ------------------
	before, beforeErr := snapshotTree(home)
	if beforeErr != nil {
		check(false, fmt.Sprintf("snapshot before second render succeeds: %v", beforeErr))
	}
	second := render()
	check(second.returncode == 0, fmt.Sprintf("second render-config exits 0: %s", truncateRunes(second.stderr, 300)))
	after, afterErr := snapshotTree(home)
	if afterErr != nil {
		check(false, fmt.Sprintf("snapshot after second render succeeds: %v", afterErr))
	}
	same := beforeErr == nil && afterErr == nil && len(before) == len(after)
	if same {
		for name, state := range before {
			if afterState, ok := after[name]; !ok || afterState != state {
				same = false
				break
			}
		}
	}
	check(same, "second render-config run made no file changes")
	if !same {
		names := make([]string, 0, len(before)+len(after))
		for name := range before {
			names = append(names, name)
		}
		for name := range after {
			if _, exists := before[name]; !exists {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		for _, name := range names {
			beforeState, beforeOK := before[name]
			afterState, afterOK := after[name]
			if !beforeOK || !afterOK || beforeState != afterState {
				fmt.Printf("     changed on second run: %s\n", name)
			}
		}
	}

	fmt.Println()
	if len(failures) > 0 {
		fmt.Printf("FAIL: %d of %d checks failed\n", len(failures), checksRun)
		return 1
	}
	fmt.Printf("PASS: %d checks passed\n", checksRun)
	return 0
}
