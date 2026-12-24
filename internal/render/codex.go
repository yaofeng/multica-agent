package render

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var bareTomlKeyRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

type tomlKV struct {
	key   string
	value string
}

func tomlString(value string) string {
	return encodeJSONString(value)
}

func tomlKeyString(key string) string {
	if bareTomlKeyRe.MatchString(key) {
		return key
	}
	return tomlString(key)
}

func expandUser(path, home string) string {
	if path == "~" {
		return home
	}
	if strings.HasPrefix(path, "~/") {
		return filepath.Join(home, path[2:])
	}
	return path
}

func (r *Renderer) codexBuiltinCatalog() (*Map, error) {
	executable := r.cfg.CodexPath
	if executable == "" {
		if found, err := exec.LookPath("codex"); err == nil {
			executable = found
		}
	}
	if executable == "" {
		return nil, errors.New("the codex executable is not on PATH")
	}
	tmp, err := os.MkdirTemp("", "magpie-codex.")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	tmpCodexHome := filepath.Join(tmp, ".codex")
	if err := os.MkdirAll(tmpCodexHome, 0o755); err != nil {
		return nil, err
	}
	environment := make([]string, 0, len(r.cfg.Env)+2)
	for _, entry := range r.cfg.Env {
		name := entry
		if index := strings.IndexByte(entry, '='); index >= 0 {
			name = entry[:index]
		}
		if name == "HOME" || name == "CODEX_HOME" {
			continue
		}
		environment = append(environment, entry)
	}
	environment = append(environment, "HOME="+tmp, "CODEX_HOME="+tmpCodexHome)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, executable, "debug", "models")
	command.Env = environment
	var stdout, stderr strings.Builder
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, errors.New("codex debug models timed out")
		}
		message := strings.TrimSpace(stderr.String())
		if message == "" {
			message = "codex debug models failed"
		}
		return nil, errors.New(message)
	}
	value, err := parseJSONOrdered([]byte(stdout.String()))
	if err != nil {
		return nil, err
	}
	document, ok := value.(*Map)
	if !ok {
		return nil, errors.New("codex debug models returned an unexpected document")
	}
	modelsVal, ok := document.Get("models")
	if !ok {
		return nil, errors.New("codex debug models returned an unexpected document")
	}
	if _, ok := modelsVal.([]any); !ok {
		return nil, errors.New("codex debug models returned an unexpected document")
	}
	return document, nil
}

func asJSONInt(value any) (int64, bool) {
	switch typed := value.(type) {
	case json.Number:
		text := string(typed)
		if strings.ContainsAny(text, ".eE") {
			return 0, false
		}
		parsed, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return 0, false
		}
		return parsed, true
	case int:
		return int64(typed), true
	case int64:
		return typed, true
	default:
		return 0, false
	}
}

func mergeCodexCatalog(catalog *Map, fetched []Model, defaultModel string) error {
	entriesVal, ok := catalog.Get("models")
	entries, ok2 := entriesVal.([]any)
	if !ok || !ok2 {
		return errors.New("catalog has no models array")
	}
	for _, raw := range entries {
		if _, ok := raw.(*Map); !ok {
			return errors.New("catalog models entries must be JSON objects")
		}
	}
	bySlug := make(map[string]*Map)
	for _, raw := range entries {
		entry, ok := raw.(*Map)
		if !ok {
			continue
		}
		if slug, ok := entry.GetString("slug"); ok {
			bySlug[slug] = entry
		}
	}
	var template *Map
	if len(entries) > 0 {
		if first, ok := entries[0].(*Map); ok {
			template = first
		}
	}
	var maxPriority int64
	var hasPriority bool
	for _, raw := range entries {
		entry, ok := raw.(*Map)
		if !ok {
			continue
		}
		if value, ok := entry.Get("priority"); ok {
			if priority, ok := asJSONInt(value); ok {
				if !hasPriority || priority > maxPriority {
					maxPriority = priority
					hasPriority = true
				}
			}
		}
	}
	nextPriority := int64(1)
	if hasPriority {
		nextPriority = maxPriority + 1
	}

	models := make([]Model, len(fetched))
	copy(models, fetched)
	if defaultModel != "" {
		found := false
		for _, model := range models {
			if model.ID == defaultModel {
				found = true
				break
			}
		}
		if !found {
			models = append([]Model{{ID: defaultModel}}, models...)
		}
	}

	appended := false
	for _, meta := range models {
		entry, exists := bySlug[meta.ID]
		if !exists {
			if template == nil {
				continue
			}
			entry = template.Clone()
			entry.Set("slug", meta.ID)
			displayName := meta.ID
			if meta.DisplayName != nil && *meta.DisplayName != "" {
				displayName = *meta.DisplayName
			}
			entry.Set("display_name", displayName)
			entry.Set("description", "Magpie gateway model "+meta.ID)
			entry.Set("priority", nextPriority)
			nextPriority++
			entries = append(entries, entry)
			bySlug[meta.ID] = entry
			appended = true
		}
		if meta.DisplayName != nil && *meta.DisplayName != "" {
			entry.Set("display_name", *meta.DisplayName)
		}
		if meta.ContextWindow != nil && *meta.ContextWindow != 0 {
			entry.Set("context_window", *meta.ContextWindow)
			entry.Set("max_context_window", *meta.ContextWindow)
		}
		if len(meta.Input) > 0 {
			input := make([]any, len(meta.Input))
			for index, item := range meta.Input {
				input[index] = item
			}
			entry.Set("input_modalities", input)
		}
	}
	if appended {
		catalog.Set("models", entries)
	}
	return nil
}

// resolveCodexCatalogPath resolves model_catalog_json (or models.json) under
// CODEX_HOME and rejects paths that escape that directory or traverse
// symlinks/non-regular files.
func (r *Renderer) resolveCodexCatalogPath(configured string) (string, error) {
	root := strings.TrimSpace(r.cfg.CodexHome)
	if root == "" {
		return "", errors.New("CODEX_HOME is not set")
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	rootClean := filepath.Clean(rootAbs)
	configured = strings.TrimSpace(configured)
	var candidate string
	if configured != "" {
		expanded := expandUser(configured, r.cfg.Home)
		if filepath.IsAbs(expanded) {
			candidate = filepath.Clean(expanded)
		} else {
			candidate = filepath.Clean(filepath.Join(rootClean, expanded))
		}
	} else {
		candidate = filepath.Join(rootClean, "models.json")
	}

	rel, err := filepath.Rel(rootClean, candidate)
	if err != nil {
		return "", err
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("model_catalog_json path %s is outside CODEX_HOME", candidate)
	}
	if _, err := checkSafePath(rootClean, candidate, controlledPathFile); err != nil {
		return "", fmt.Errorf("model_catalog_json path %s is unsafe: %w", candidate, err)
	}
	return candidate, nil
}

type codexCatalogPlan struct {
	path        string
	rendered    string
	before      string
	existed     bool
	writeTarget bool
	usable      bool
	deferred    bool
	stopCodex   bool
}

func (r *Renderer) validateCodexCatalogCandidate(catalogPath, rendered string) bool {
	if _, err := parseJSONOrdered([]byte(rendered)); err != nil {
		r.warnRefusal(RefusalUnsafeEdit, catalogPath, "cannot update the Codex model catalog at %s: generated catalog is invalid: %v", catalogPath, err)
		return false
	}
	return true
}

// generateCodexCatalog builds a new catalog from the bundled Codex template
// and merges the fetched models and optional default model into it.
func (r *Renderer) generateCodexCatalog() (string, error) {
	data, err := r.codexBuiltinCatalog()
	if err != nil {
		return "", err
	}
	if err := mergeCodexCatalog(data, r.fetched, r.cfg.DefaultModel); err != nil {
		return "", err
	}
	return formatJSON(data, false), nil
}

// planCodexCatalog builds and validates the catalog candidate without writing
// it. Existing corrupt catalogs stop all Codex writes; a missing catalog whose
// built-in template cannot be generated degrades to legacy TOML rendering.
func (r *Renderer) planCodexCatalog(config map[string]any) codexCatalogPlan {
	configured, _ := config["model_catalog_json"].(string)
	catalogPath, err := r.resolveCodexCatalogPath(configured)
	if err != nil {
		r.warnRefusal(RefusalPath, "", "cannot update the Codex model catalog: %v", err)
		return codexCatalogPlan{stopCodex: true}
	}

	info, statErr := os.Lstat(catalogPath)
	if statErr == nil && !info.IsDir() {
		raw, err := os.ReadFile(catalogPath)
		if err != nil {
			r.warnRefusal(RefusalUnwritable, catalogPath, "cannot update the Codex model catalog at %s: %v", catalogPath, err)
			return codexCatalogPlan{path: catalogPath, stopCodex: true}
		}
		value, err := parseJSONOrdered(raw)
		if err != nil {
			r.warnRefusal(RefusalParse, catalogPath, "cannot update the Codex model catalog at %s: %v", catalogPath, err)
			return codexCatalogPlan{path: catalogPath, stopCodex: true}
		}
		data, ok := value.(*Map)
		if !ok {
			r.warnRefusal(RefusalUnsafeEdit, catalogPath, "cannot update the Codex model catalog at %s: catalog is not a JSON object", catalogPath)
			return codexCatalogPlan{path: catalogPath, stopCodex: true}
		}
		if err := mergeCodexCatalog(data, r.fetched, r.cfg.DefaultModel); err != nil {
			r.warnRefusal(RefusalUnsafeEdit, catalogPath, "cannot update the Codex model catalog at %s: %v", catalogPath, err)
			return codexCatalogPlan{path: catalogPath, stopCodex: true}
		}
		rendered := formatJSON(data, false)
		if !r.validateCodexCatalogCandidate(catalogPath, rendered) {
			return codexCatalogPlan{path: catalogPath, stopCodex: true}
		}
		return codexCatalogPlan{
			path:        catalogPath,
			rendered:    rendered,
			before:      string(raw),
			existed:     true,
			writeTarget: true,
			usable:      true,
		}
	} else if statErr != nil && !os.IsNotExist(statErr) {
		r.warnRefusal(RefusalUnwritable, catalogPath, "cannot update the Codex model catalog at %s: %v", catalogPath, statErr)
		return codexCatalogPlan{path: catalogPath, stopCodex: true}
	}
	if r.plan != nil {
		// Preview must not create temporary directories or run the codex
		// binary. List the missing catalog as generated at apply time after
		// checking the target path offline; apply performs the real generation.
		if err := checkSyncWritePreflight(catalogPath); err != nil {
			r.warnRefusal(classifyWriteCause(err), catalogPath, "cannot write %s: %v", catalogPath, err)
			return codexCatalogPlan{path: catalogPath, stopCodex: true}
		}
		return codexCatalogPlan{path: catalogPath, usable: true, deferred: true}
	}
	rendered, err := r.generateCodexCatalog()
	if err != nil {
		r.warnf("cannot update the Codex model catalog at %s: %v", catalogPath, err)
		return codexCatalogPlan{path: catalogPath}
	}
	if !r.validateCodexCatalogCandidate(catalogPath, rendered) {
		return codexCatalogPlan{path: catalogPath, stopCodex: true}
	}
	return codexCatalogPlan{
		path:        catalogPath,
		rendered:    rendered,
		writeTarget: true,
		usable:      true,
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func (r *Renderer) defaultContextWindow() *int {
	if r.cfg.DefaultModel == "" {
		return nil
	}
	meta := defaultMeta(r.fetched, r.cfg.DefaultModel)
	if meta == nil {
		return nil
	}
	return meta.ContextWindow
}

func configString(value any) string {
	text, _ := value.(string)
	return text
}

func hasNonEmptyStringValue(value any) bool {
	text, ok := value.(string)
	return ok && strings.TrimSpace(text) != ""
}

func isCredentialHeaderName(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	return lower == "authorization" || lower == "proxy-authorization" ||
		lower == "cookie" || lower == "x-api-key" || lower == "api-key" ||
		lower == "x-auth-token" || strings.Contains(lower, "secret") ||
		strings.Contains(lower, "auth") || strings.Contains(lower, "token") ||
		strings.HasSuffix(lower, "-key") || strings.HasSuffix(lower, "_key") ||
		strings.HasSuffix(lower, "api-key") || strings.HasSuffix(lower, "api_key")
}

func sameServiceBase(a, b string) bool {
	return strings.TrimRight(strings.TrimSpace(a), "/") == strings.TrimRight(strings.TrimSpace(b), "/")
}

type headerPair struct {
	key   string
	value string
}

func mcpHeadersFromConfig(config map[string]any, server string) ([]headerPair, bool) {
	servers, ok := config["mcp_servers"].(map[string]any)
	if !ok {
		return nil, false
	}
	serverMap, ok := servers[server].(map[string]any)
	if !ok {
		return nil, false
	}
	raw, exists := serverMap["http_headers"]
	if !exists {
		return nil, false
	}
	headers, ok := raw.(map[string]any)
	if !ok {
		return nil, true
	}
	keys := make([]string, 0, len(headers))
	for key := range headers {
		if equalFoldASCII(key, "Authorization") {
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	pairs := make([]headerPair, 0, len(keys))
	for _, key := range keys {
		pairs = append(pairs, headerPair{key: key, value: tomlValueString(headers[key])})
	}
	return pairs, true
}

func formatInlineHeaders(pairs []headerPair) string {
	parts := make([]string, 0, len(pairs))
	for _, pair := range pairs {
		parts = append(parts, tomlKeyString(pair.key)+" = "+pair.value)
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

func (r *Renderer) renderCodex() (bool, error) {
	path := filepath.Join(r.cfg.CodexHome, "config.toml")
	configExists, pathErr := checkSafePath(r.cfg.CodexHome, path, controlledPathFile)
	if pathErr != nil {
		r.warnRefusal(classifySafePathError(pathErr), path, "skipping Codex configuration %s: %v", path, pathErr)
		return false, nil
	}
	text := ""
	if configExists {
		var readErr error
		text, readErr = readFileString(path)
		if readErr != nil {
			r.warnRefusal(RefusalUnwritable, path, "cannot read %s: %v", path, readErr)
			return false, nil
		}
	}
	config, err := parseTOMLDocument(text)
	if err != nil {
		r.warnRefusal(RefusalParse, path, "cannot parse %s: %v", path, err)
		return false, nil
	}
	document, err := parseTOMLForEdit(text)
	if err != nil {
		r.warnRefusal(RefusalParse, path, "cannot parse %s: %v", path, err)
		return false, nil
	}
	patcher := newTOMLPatcher(document, config)

	var catalogPlan codexCatalogPlan
	if r.selection.Models {
		catalogPlan = r.planCodexCatalog(config)
		if catalogPlan.stopCodex {
			return false, nil
		}
	}

	if r.selection.Models && r.cfg.DefaultModel != "" {
		patcher.setTopLevelValue("model", tomlString(r.cfg.DefaultModel))
		patcher.setTopLevelValue("model_provider", tomlString(Provider))
		if contextWindow := r.defaultContextWindow(); contextWindow != nil && *contextWindow != 0 {
			patcher.setTopLevelValue("model_context_window", strconv.Itoa(*contextWindow))
		}
	}
	if r.selection.Models && catalogPlan.usable {
		patcher.setTopLevelValue("model_catalog_json", tomlString(catalogPlan.path))
	}

	providerBasePath := "model_providers." + Provider + ".base_url"
	providerTargetBase := r.cfg.BaseURL + "/v1"
	providerConflicted := false
	if r.selection.Models {
		existingBase, hasBase := getPath(config, providerBasePath)
		baseChanged := !hasBase || !sameServiceBase(configString(existingBase), providerTargetBase)
		if baseChanged {
			if keys := codexProviderRetainedCredentialKeys(config, r.cfg.APIKey != ""); len(keys) > 0 {
				r.warnCredentialConflictAt(path, "Codex model_providers."+Provider, "base_url", keys)
				providerConflicted = true
			}
		}
	}
	if r.selection.Models && !providerConflicted {
		providerManaged := []tomlKV{
			{"name", tomlString("magpie")},
			{"base_url", tomlString(providerTargetBase)},
			{"wire_api", tomlString("responses")},
		}
		if r.cfg.APIKey != "" {
			providerManaged = append(providerManaged, tomlKV{"env_key", tomlString(APIKeyEnv)})
		}
		providerManaged = append(providerManaged, tomlKV{"requires_openai_auth", "false"})
		providerRemove := map[string]bool{}
		if r.cfg.APIKey != "" {
			providerRemove["experimental_bearer_token"] = true
		} else {
			providerRemove["env_key"] = true
		}
		patcher.upsertTable([]string{"model_providers", Provider}, providerManaged, providerRemove)
	}

	for _, server := range MCPServers {
		if !r.selection.MCP {
			break
		}
		targetURL := r.cfg.BaseURL + server.Path
		serverPath := "mcp_servers." + server.Name
		if keys := codexMCPRetainedCredentialKeys(config, server.Name, r.cfg.APIKey != ""); len(keys) > 0 {
			existingURL, hasURL := getPath(config, serverPath+".url")
			if !hasURL || configString(existingURL) != targetURL {
				r.warnCredentialConflictAt(path, "Codex MCP server "+server.Name, "url", keys)
				continue
			}
		}
		managed := []tomlKV{{"url", tomlString(targetURL)}}
		remove := map[string]bool{}
		if r.cfg.APIKey != "" {
			managed = append(managed, tomlKV{"bearer_token_env_var", tomlString(APIKeyEnv)})
		} else {
			remove["bearer_token_env_var"] = true
		}
		tablePath := []string{"mcp_servers", server.Name}
		patcher.upsertTable(tablePath, managed, remove)
		if r.cfg.APIKey != "" {
			patcher.sanitizeCodexMCPHeaders(tablePath, config, server.Name)
		}
	}

	if patcher.inlineError != nil {
		r.warnRefusal(RefusalUnsafeEdit, path, "refusing to write TOML to %s: %v", path, patcher.inlineError)
		return false, nil
	}
	rendered, _, err := patcher.apply()
	if err != nil {
		r.warnRefusal(RefusalUnsafeEdit, path, "refusing to write TOML to %s: %v", path, err)
		return false, nil
	}
	renderedConfig, err := parseTOMLDocument(rendered)
	if err != nil {
		r.warnRefusal(RefusalUnsafeEdit, path, "refusing to write invalid TOML to %s: %v", path, err)
		return false, nil
	}
	if err := patcher.verifyNonManaged(renderedConfig); err != nil {
		r.warnRefusal(RefusalUnsafeEdit, path, "refusing to write TOML to %s: %v", path, err)
		return false, nil
	}

	if _, err := checkSafePath(r.cfg.CodexHome, path, controlledPathFile); err != nil {
		r.warnRefusal(classifySafePathError(err), path, "refusing to write %s: %v", path, err)
		return false, nil
	}
	writes := make([]fileTransactionEntry, 0, 2)
	if r.selection.Models && catalogPlan.writeTarget {
		if _, err := checkSafePath(r.cfg.CodexHome, catalogPlan.path, controlledPathFile); err != nil {
			r.warnRefusal(classifySafePathError(err), catalogPlan.path, "refusing to write Codex model catalog %s: %v", catalogPlan.path, err)
			return false, nil
		}
		writes = append(writes, fileTransactionEntry{path: catalogPlan.path, text: catalogPlan.rendered, newMode: 0o600})
	}
	if !r.selection.Models && !r.selection.MCP {
		return false, nil
	}
	if catalogPlan.deferred {
		r.noteDeferredPlanFile(catalogPlan.path)
	}
	writes = append(writes, fileTransactionEntry{path: path, text: rendered, newMode: 0o600})
	changed, err := r.writeFileGroup(writes)
	if err != nil {
		r.warnf("%v", err)
		return false, nil
	}
	r.stepApplied = true
	return changed, nil
}
