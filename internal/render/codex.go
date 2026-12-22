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
	stopCodex   bool
}

func (r *Renderer) validateCodexCatalogCandidate(catalogPath, rendered string) bool {
	if _, err := parseJSONOrdered([]byte(rendered)); err != nil {
		r.warnf("cannot update the Codex model catalog at %s: generated catalog is invalid: %v", catalogPath, err)
		return false
	}
	return true
}

// planCodexCatalog builds and validates the catalog candidate without writing
// it. Existing corrupt catalogs stop all Codex writes; a missing catalog whose
// built-in template cannot be generated degrades to legacy TOML rendering.
func (r *Renderer) planCodexCatalog(config map[string]any) codexCatalogPlan {
	configured, _ := config["model_catalog_json"].(string)
	catalogPath, err := r.resolveCodexCatalogPath(configured)
	if err != nil {
		r.warnf("cannot update the Codex model catalog: %v", err)
		return codexCatalogPlan{stopCodex: true}
	}

	info, statErr := os.Lstat(catalogPath)
	if statErr == nil && !info.IsDir() {
		raw, err := os.ReadFile(catalogPath)
		if err != nil {
			r.warnf("cannot update the Codex model catalog at %s: %v", catalogPath, err)
			return codexCatalogPlan{path: catalogPath, stopCodex: true}
		}
		value, err := parseJSONOrdered(raw)
		if err != nil {
			r.warnf("cannot update the Codex model catalog at %s: %v", catalogPath, err)
			return codexCatalogPlan{path: catalogPath, stopCodex: true}
		}
		data, ok := value.(*Map)
		if !ok {
			r.warnf("cannot update the Codex model catalog at %s: catalog is not a JSON object", catalogPath)
			return codexCatalogPlan{path: catalogPath, stopCodex: true}
		}
		if err := mergeCodexCatalog(data, r.fetched, r.cfg.DefaultModel); err != nil {
			r.warnf("cannot update the Codex model catalog at %s: %v", catalogPath, err)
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
		r.warnf("cannot update the Codex model catalog at %s: %v", catalogPath, statErr)
		return codexCatalogPlan{path: catalogPath, stopCodex: true}
	}

	data, err := r.codexBuiltinCatalog()
	if err != nil {
		r.warnf("cannot update the Codex model catalog at %s: %v", catalogPath, err)
		return codexCatalogPlan{path: catalogPath}
	}
	if err := mergeCodexCatalog(data, r.fetched, r.cfg.DefaultModel); err != nil {
		r.warnf("cannot update the Codex model catalog at %s: %v", catalogPath, err)
		return codexCatalogPlan{path: catalogPath}
	}
	rendered := formatJSON(data, false)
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

func (r *Renderer) writeCodexCatalogPlan(plan codexCatalogPlan) (bool, error) {
	if !plan.writeTarget {
		return false, nil
	}
	return r.writeIfChanged(plan.path, plan.rendered, 0o600)
}

func (r *Renderer) rollbackCodexCatalogPlan(plan codexCatalogPlan) {
	if !plan.writeTarget {
		return
	}
	if plan.existed {
		if _, err := r.writeIfChanged(plan.path, plan.before, 0o600); err != nil {
			r.warnf("cannot restore Codex model catalog %s: %v", plan.path, err)
		}
		return
	}
	if err := os.Remove(plan.path); err != nil && !os.IsNotExist(err) {
		r.warnf("cannot remove Codex model catalog %s during rollback: %v", plan.path, err)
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
		strings.HasSuffix(lower, "token") || strings.HasSuffix(lower, "api-key")
}

func hasCredentialHeader(headers map[string]any) bool {
	return mapHasRetainedCredentialHeaders(headers, false)
}

func mapHasRetainedCredentialHeaders(headers map[string]any, skipAuthorization bool) bool {
	for key, raw := range headers {
		if skipAuthorization && equalFoldASCII(strings.TrimSpace(key), "Authorization") {
			continue
		}
		if !hasNonEmptyStringValue(raw) || !isCredentialHeaderName(key) {
			continue
		}
		return true
	}
	return false
}

func renderMapHasRetainedCredentialHeaders(headers *Map, skipAuthorization bool) bool {
	if headers == nil {
		return false
	}
	for _, key := range headers.Keys() {
		if skipAuthorization && equalFoldASCII(strings.TrimSpace(key), "Authorization") {
			continue
		}
		value, _ := headers.Get(key)
		nonEmpty := false
		switch typed := value.(type) {
		case string:
			nonEmpty = strings.TrimSpace(typed) != ""
		case JsExpr:
			nonEmpty = strings.TrimSpace(string(typed)) != ""
		}
		if nonEmpty && isCredentialHeaderName(key) {
			return true
		}
	}
	return false
}

func rawMapsHaveRetainedCredentialHeaders(config map[string]any, pathPrefix string, withKey bool) bool {
	for _, field := range []string{"http_headers", "env_http_headers"} {
		value, ok := getPath(config, pathPrefix+"."+field)
		if !ok {
			continue
		}
		headers, ok := value.(map[string]any)
		if !ok {
			continue
		}
		skipAuthorization := withKey && field == "http_headers"
		if mapHasRetainedCredentialHeaders(headers, skipAuthorization) {
			return true
		}
	}
	return false
}

func codexProviderHasRetainedCredentials(config map[string]any, withKey bool) bool {
	providerPath := "model_providers." + Provider
	if !withKey {
		if value, ok := getPath(config, providerPath+".experimental_bearer_token"); ok && hasNonEmptyStringValue(value) {
			return true
		}
	}
	return rawMapsHaveRetainedCredentialHeaders(config, providerPath, false)
}

func codexMCPHasRetainedCredentials(config map[string]any, server string, withKey bool) bool {
	return rawMapsHaveRetainedCredentialHeaders(config, "mcp_servers."+server, withKey)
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
		r.warnf("skipping Codex configuration %s: %v", path, pathErr)
		return false, nil
	}
	text := ""
	if configExists {
		var readErr error
		text, readErr = readFileString(path)
		if readErr != nil {
			r.warnf("cannot read %s: %v", path, readErr)
			return false, nil
		}
	}
	config, err := parseTOMLDocument(text)
	if err != nil {
		r.warnf("cannot parse %s: %v", path, err)
		return false, nil
	}
	document, err := parseTOMLForEdit(text)
	if err != nil {
		r.warnf("cannot parse %s: %v", path, err)
		return false, nil
	}
	patcher := newTOMLPatcher(document, config)

	catalogPlan := r.planCodexCatalog(config)
	if catalogPlan.stopCodex {
		return false, nil
	}

	if r.cfg.DefaultModel != "" {
		patcher.setTopLevelValue("model", tomlString(r.cfg.DefaultModel))
		patcher.setTopLevelValue("model_provider", tomlString(Provider))
		if contextWindow := r.defaultContextWindow(); contextWindow != nil && *contextWindow != 0 {
			patcher.setTopLevelValue("model_context_window", strconv.Itoa(*contextWindow))
		}
	}
	if catalogPlan.usable {
		patcher.setTopLevelValue("model_catalog_json", tomlString(catalogPlan.path))
	}

	providerBasePath := "model_providers." + Provider + ".base_url"
	providerTargetBase := r.cfg.BaseURL + "/v1"
	providerConflicted := false
	existingBase, hasBase := getPath(config, providerBasePath)
	baseChanged := !hasBase || !sameServiceBase(configString(existingBase), providerTargetBase)
	if baseChanged && codexProviderHasRetainedCredentials(config, r.cfg.APIKey != "") {
		r.warnf("skipping Codex model_providers.%s update: changing base_url would send existing credentials to the new address", Provider)
		providerConflicted = true
	}
	if !providerConflicted {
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
		targetURL := r.cfg.BaseURL + server.Path
		serverPath := "mcp_servers." + server.Name
		if codexMCPHasRetainedCredentials(config, server.Name, r.cfg.APIKey != "") {
			existingURL, hasURL := getPath(config, serverPath+".url")
			if !hasURL || configString(existingURL) != targetURL {
				r.warnf("skipping Codex MCP server %s update: changing url would send existing credentials to the new address", server.Name)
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

	rendered, _, err := patcher.apply()
	if err != nil {
		r.warnf("refusing to write TOML to %s: %v", path, err)
		return false, nil
	}
	renderedConfig, err := parseTOMLDocument(rendered)
	if err != nil {
		r.warnf("refusing to write invalid TOML to %s: %v", path, err)
		return false, nil
	}
	if err := patcher.verifyNonManaged(renderedConfig); err != nil {
		r.warnf("refusing to write TOML to %s: %v", path, err)
		return false, nil
	}

	if _, err := checkSafePath(r.cfg.CodexHome, path, controlledPathFile); err != nil {
		r.warnf("refusing to write %s: %v", path, err)
		return false, nil
	}
	if catalogPlan.writeTarget {
		if _, err := checkSafePath(r.cfg.CodexHome, catalogPlan.path, controlledPathFile); err != nil {
			r.warnf("refusing to write Codex model catalog %s: %v", catalogPlan.path, err)
			return false, nil
		}
	}
	catalogChanged, err := r.writeCodexCatalogPlan(catalogPlan)
	if err != nil {
		r.warnf("cannot write Codex model catalog %s: %v", catalogPlan.path, err)
		return false, nil
	}
	changed, err := r.writeIfChanged(path, rendered, 0o600)
	if err != nil {
		r.warnf("cannot write %s: %v", path, err)
		if catalogChanged {
			r.rollbackCodexCatalogPlan(catalogPlan)
		}
		return false, nil
	}
	return changed || catalogChanged, nil
}
