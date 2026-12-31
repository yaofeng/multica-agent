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

const codexManagedDescriptionPrefix = "Magpie gateway model "

func codexEntryManaged(entry *Map, previous map[string]bool) bool {
	if entry == nil {
		return false
	}
	if slug, _ := entry.GetString("slug"); slug != "" && previous[slug] {
		return true
	}
	description, _ := entry.GetString("description")
	if strings.HasPrefix(description, codexManagedDescriptionPrefix) {
		return strings.TrimSpace(strings.TrimPrefix(description, codexManagedDescriptionPrefix)) != ""
	}
	return false
}

func codexUnmanagedLabel(entry *Map) string {
	if entry == nil {
		return ""
	}
	if slug, _ := entry.GetString("slug"); strings.TrimSpace(slug) != "" {
		return strings.TrimSpace(slug)
	}
	if display, _ := entry.GetString("display_name"); strings.TrimSpace(display) != "" {
		return strings.TrimSpace(display)
	}
	return ""
}

func codexFetchedModels(fetched []Model) ([]Model, map[string]Model) {
	ordered := make([]Model, 0, len(fetched))
	byID := make(map[string]Model, len(fetched))
	for _, meta := range fetched {
		id := strings.TrimSpace(meta.ID)
		if id == "" {
			continue
		}
		if _, exists := byID[id]; exists {
			continue
		}
		meta.ID = id
		ordered = append(ordered, meta)
		byID[id] = meta
	}
	return ordered, byID
}

func applyCodexModelMetadata(entry *Map, meta Model) {
	entry.Set("slug", meta.ID)
	displayName := ""
	if meta.DisplayName != nil {
		displayName = strings.TrimSpace(*meta.DisplayName)
	}
	if displayName == "" {
		if existing, ok := entry.GetString("display_name"); ok && strings.TrimSpace(existing) != "" {
			displayName = strings.TrimSpace(existing)
		}
	}
	if displayName == "" {
		displayName = meta.ID
	}
	entry.Set("display_name", displayName)
	entry.Set("description", codexManagedDescriptionPrefix+meta.ID)
	if meta.ContextWindow != nil && *meta.ContextWindow != 0 {
		entry.Set("context_window", *meta.ContextWindow)
		entry.Set("max_context_window", *meta.ContextWindow)
	} else {
		entry.Delete("context_window")
		entry.Delete("max_context_window")
	}
	if len(meta.Input) > 0 {
		input := make([]any, len(meta.Input))
		for index, item := range meta.Input {
			input[index] = item
		}
		entry.Set("input_modalities", input)
	} else {
		entry.Delete("input_modalities")
	}
}

func newCodexModelEntry(template *Map, meta Model, priority int64) *Map {
	var entry *Map
	if template != nil {
		entry = template.Clone()
		entry.Delete("context_window")
		entry.Delete("max_context_window")
		entry.Delete("input_modalities")
	} else {
		entry = NewMap()
	}
	applyCodexModelMetadata(entry, meta)
	entry.Set("priority", priority)
	return entry
}

func (r *Renderer) mergeCodexCatalog(catalog *Map, fetched []Model, generated bool) error {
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

	var previous map[string]bool
	if !generated {
		previous = r.previousModelIDs()
	}
	orderedFetched, fetchedByID := codexFetchedModels(fetched)

	type entryInfo struct {
		entry   *Map
		slug    string
		managed bool
	}
	infos := make([]entryInfo, 0, len(entries))
	for _, raw := range entries {
		entry, _ := raw.(*Map)
		slug, _ := entry.GetString("slug")
		slug = strings.TrimSpace(slug)
		managed := codexEntryManaged(entry, previous)
		infos = append(infos, entryInfo{entry: entry, slug: slug, managed: managed})
		if !managed && !generated {
			if label := codexUnmanagedLabel(entry); label != "" {
				r.recordUnmanagedModel(label)
			} else {
				r.recordUnmanagedModel("")
			}
		}
	}

	out := make([]any, 0, len(infos)+len(orderedFetched))
	keptSlugs := make(map[string]bool, len(infos)+len(orderedFetched))
	for _, info := range infos {
		if info.managed {
			meta, exists := fetchedByID[info.slug]
			if !exists {
				// Stale managed entry: strict sync removes it.
				continue
			}
			applyCodexModelMetadata(info.entry, meta)
			out = append(out, info.entry)
			keptSlugs[info.slug] = true
			continue
		}
		if r.overwriteUnmanaged {
			continue
		}
		// Unmanaged entry is preserved by default. A fetched model with the
		// same slug is skipped and must not become a managed snapshot ID.
		out = append(out, info.entry)
		if info.slug != "" {
			keptSlugs[info.slug] = true
			if _, collision := fetchedByID[info.slug]; collision {
				r.recordUnmanagedConflict(info.slug)
			}
		}
	}
	for _, meta := range orderedFetched {
		if keptSlugs[meta.ID] {
			continue
		}
		entry := newCodexModelEntry(template, meta, nextPriority)
		nextPriority++
		out = append(out, entry)
		keptSlugs[meta.ID] = true
	}
	catalog.Set("models", out)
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
// and merges the fetched models into it. The configured default model is no
// longer injected; only a warning is emitted when it is absent from /v1/models.
func (r *Renderer) generateCodexCatalog() (string, error) {
	data, err := r.codexBuiltinCatalog()
	if err != nil {
		return "", err
	}
	if err := r.mergeCodexCatalog(data, r.fetched, true); err != nil {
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
		if err := r.mergeCodexCatalog(data, r.fetched, false); err != nil {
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

func codexProviderDefined(config map[string]any) bool {
	value, ok := getPath(config, "model_providers."+Provider)
	if !ok {
		return false
	}
	_, isMap := value.(map[string]any)
	return isMap
}

func codexProviderSelected(config map[string]any) bool {
	value, ok := getPath(config, "model_provider")
	return ok && configString(value) == Provider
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
	if r.selection.Models && r.modelsFetched {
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

	providerSync := r.selection.Models || r.selection.Provider
	providerBasePath := "model_providers." + Provider + ".base_url"
	providerTargetBase := r.cfg.BaseURL + "/v1"
	providerConflicted := false
	if providerSync {
		existingBase, hasBase := getPath(config, providerBasePath)
		baseChanged := !hasBase || !sameServiceBase(configString(existingBase), providerTargetBase)
		if baseChanged {
			if keys := codexProviderRetainedCredentialKeys(config, r.cfg.APIKey != ""); len(keys) > 0 {
				r.warnCredentialConflictAt(path, "Codex model_providers."+Provider, "base_url", keys)
				providerConflicted = true
			}
		}
	}
	providerWritten := providerSync && !providerConflicted
	if providerWritten {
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
		if !(r.selection.Models && r.cfg.DefaultModel != "") {
			patcher.setTopLevelValue("model_provider", tomlString(Provider))
		}
	}
	if r.plan != nil && codexProviderDefined(config) && !codexProviderSelected(config) {
		if (r.selection.Models && r.cfg.DefaultModel != "") || providerWritten {
			r.warnf("Codex 已定义 model_providers.%s 但未选用（顶层 model_provider 未设为 %s），本次同步将自动切换为 %s。", Provider, Provider, Provider)
		} else {
			r.warnf("Codex 已定义 model_providers.%s 但未选用（顶层 model_provider 未设为 %s），Codex 会回落到默认 provider；请同步模型和网关配置或单独选择 Codex provider。", Provider, Provider)
		}
	}

	selectedMCP := r.activeMCPServers()
	skippedMCP := make(map[string]bool)
	retainedOwned := make(map[string]bool)
	if r.selection.MCP {
		// Scan previously synced services that are not selected for single-item
		// cleanup. Only unchanged owned entries are deletable; the delete only
		// happens when the candidate id was explicitly selected.
		for _, server := range r.mcpCleanupServices() {
			rawEntry, present := getPath(config, "mcp_servers."+server.Name)
			if !present {
				continue
			}
			currentMap, mapOK := rawEntry.(map[string]any)
			fpValue := rawEntry
			if mapOK {
				fpValue = currentMap
			}
			legacyProof := mapOK && r.codexLegacyMCPProof(currentMap, server.Name)
			candidate := r.addCleanupCandidate("codex", path, server.Name, server.Title, legacyProof, canonicalFingerprint(fpValue))
			if candidate.Selected {
				patcher.deleteTable([]string{"mcp_servers", server.Name})
				continue
			}
			if candidate.Deletable {
				retainedOwned[server.Name] = true
			}
		}
		for _, server := range selectedMCP {
			targetURL := r.cfg.BaseURL + server.Path
			serverPath := "mcp_servers." + server.Name
			existingMap, exists := codexMCPServerMap(config, server.Name)
			if exists {
				legacyProof := existingMap != nil && r.codexLegacyMCPProof(existingMap, server.Name)
				owned, reason := r.selectedOwnership("codex", path, server.Name, canonicalFingerprint(existingMap), legacyProof)
				if !owned {
					r.warnRefusal(RefusalUnsafeEdit, path, "refusing to overwrite Codex MCP server %s in %s: %s", server.Name, path, reason)
					skippedMCP[server.Name] = true
					continue
				}
			}
			if keys := codexMCPRetainedCredentialKeys(config, server.Name, r.cfg.APIKey != ""); len(keys) > 0 {
				existingURL, hasURL := getPath(config, serverPath+".url")
				if !hasURL || configString(existingURL) != targetURL {
					r.warnCredentialConflictAt(path, "Codex MCP server "+server.Name, "url", keys)
					skippedMCP[server.Name] = true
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
	if r.selection.MCP {
		for _, server := range selectedMCP {
			if skippedMCP[server.Name] {
				continue
			}
			if entry, present := codexMCPServerMap(renderedConfig, server.Name); present && entry != nil {
				r.recordOwned("codex", path, server.Name, entry)
			}
		}
		for name := range retainedOwned {
			if entry, present := codexMCPServerMap(renderedConfig, name); present && entry != nil {
				r.recordOwned("codex", path, name, entry)
			}
		}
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
	if !r.selection.Models && !r.selection.MCP && !r.selection.Provider {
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
