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

var (
	tableHeaderRe = regexp.MustCompile(`^\s*\[\[?([^\]]+)\]\]?\s*(?:#.*)?$`)
	tomlKeyRe     = regexp.MustCompile(
		`^(\s*)((?:[A-Za-z0-9_-]+|"[^"]+"|'[^']+')(?:\s*\.\s*(?:[A-Za-z0-9_-]+|"[^"]+"|'[^']+'))*)\s*=`,
	)
	topTableLineRe = regexp.MustCompile(`^\s*\[`)
	bareTomlKeyRe  = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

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

func tomlKeyName(raw string) string {
	parts := strings.Split(strings.TrimSpace(raw), ".")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if len(part) >= 2 && part[0] == part[len(part)-1] && (part[0] == '"' || part[0] == '\'') {
			part = part[1 : len(part)-1]
		}
		out = append(out, part)
	}
	return strings.Join(out, ".")
}

func normalizeTableName(raw string) string {
	parts := strings.Split(raw, ".")
	for index, part := range parts {
		part = strings.TrimSpace(part)
		part = strings.Trim(part, `"`)
		part = strings.Trim(part, `'`)
		parts[index] = part
	}
	return strings.Join(parts, ".")
}

func findTable(lines []string, name string) (int, int, bool) {
	for index, line := range lines {
		match := tableHeaderRe.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		if normalizeTableName(match[1]) != name {
			continue
		}
		end := index + 1
		for end < len(lines) && !tableHeaderRe.MatchString(lines[end]) {
			end++
		}
		return index, end, true
	}
	return 0, 0, false
}

type tomlGroup struct {
	isKey  bool
	key    string
	indent string
	lines  []string
}

func tomlTableGroups(lines []string, start, end int) []tomlGroup {
	var groups []tomlGroup
	cursor := start + 1
	for cursor < end {
		line := lines[cursor]
		stripped := strings.TrimSpace(line)
		if stripped == "" || strings.HasPrefix(stripped, "#") {
			groups = append(groups, tomlGroup{isKey: false, lines: []string{line}})
			cursor++
			continue
		}
		match := tomlKeyRe.FindStringSubmatch(line)
		if match == nil {
			groups = append(groups, tomlGroup{isKey: false, lines: []string{line}})
			cursor++
			continue
		}
		key := tomlKeyName(match[2])
		indent := match[1]
		groupLines := []string{line}
		cursor++
		for cursor < end {
			following := lines[cursor]
			if tomlKeyRe.MatchString(following) || tableHeaderRe.MatchString(following) {
				break
			}
			if strings.TrimSpace(following) == "" || strings.HasPrefix(strings.TrimLeft(following, " \t"), "#") {
				break
			}
			groupLines = append(groupLines, following)
			cursor++
		}
		groups = append(groups, tomlGroup{isKey: true, key: key, indent: indent, lines: groupLines})
	}
	return groups
}

// upsertTable merges managed keys into one TOML table without disturbing
// comments, blank lines or keys the user added inside the table.
func upsertTable(lines *[]string, name string, managed []tomlKV, remove map[string]bool) {
	start, end, ok := findTable(*lines, name)
	if !ok {
		if len(*lines) > 0 && strings.TrimSpace((*lines)[len(*lines)-1]) != "" {
			*lines = append(*lines, "")
		}
		*lines = append(*lines, "["+name+"]")
		for _, kv := range managed {
			*lines = append(*lines, kv.key+" = "+kv.value)
		}
		return
	}

	managedMap := make(map[string]string, len(managed))
	for _, kv := range managed {
		managedMap[kv.key] = kv.value
	}
	groups := tomlTableGroups(*lines, start, end)
	var body []string
	seen := make(map[string]bool)
	lastKeyEnd := 0
	for _, group := range groups {
		if !group.isKey {
			body = append(body, group.lines...)
			continue
		}
		if remove[group.key] {
			continue
		}
		if value, ok := managedMap[group.key]; ok {
			body = append(body, group.indent+group.key+" = "+value)
			seen[group.key] = true
		} else {
			body = append(body, group.lines...)
		}
		lastKeyEnd = len(body)
	}
	var missing []string
	for _, kv := range managed {
		if !seen[kv.key] {
			missing = append(missing, kv.key+" = "+kv.value)
		}
	}
	if len(missing) > 0 {
		body = insertLinesAt(body, lastKeyEnd, missing)
	}
	*lines = replaceLineRange(*lines, start, end, append([]string{(*lines)[start]}, body...))
}

func setTopLevel(lines []string, key, value string) []string {
	firstTable := len(lines)
	for index, line := range lines {
		if topTableLineRe.MatchString(line) {
			firstTable = index
			break
		}
	}
	pattern := regexp.MustCompile(`^\s*` + regexp.QuoteMeta(key) + `\s*=`)
	for index := 0; index < firstTable; index++ {
		if pattern.MatchString(lines[index]) {
			lines[index] = key + " = " + value
			return lines
		}
	}
	insertAt := firstTable
	for insertAt > 0 && strings.TrimSpace(lines[insertAt-1]) == "" {
		insertAt--
	}
	return insertLinesAt(lines, insertAt, []string{key + " = " + value})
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
	parts := strings.Split(rel, string(filepath.Separator))
	current := rootClean
	for index, part := range parts {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			break
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("model_catalog_json path %s contains a symlink", current)
		}
		if index == len(parts)-1 {
			if !info.Mode().IsRegular() {
				return "", fmt.Errorf("model_catalog_json path %s is not a regular file", current)
			}
		} else if !info.IsDir() {
			return "", fmt.Errorf("model_catalog_json parent %s is not a directory", current)
		}
	}
	return candidate, nil
}

func (r *Renderer) renderCodexCatalog(config map[string]any) (string, bool, bool) {
	configured, _ := config["model_catalog_json"].(string)
	catalogPath, err := r.resolveCodexCatalogPath(configured)
	if err != nil {
		r.warnf("cannot update the Codex model catalog: %v", err)
		return "", false, false
	}

	if info, err := os.Stat(catalogPath); err == nil && !info.IsDir() {
		raw, err := os.ReadFile(catalogPath)
		if err != nil {
			r.warnf("cannot update the Codex model catalog at %s: %v", catalogPath, err)
			return catalogPath, false, false
		}
		value, err := parseJSONOrdered(raw)
		if err != nil {
			r.warnf("cannot update the Codex model catalog at %s: %v", catalogPath, err)
			return catalogPath, false, false
		}
		data, ok := value.(*Map)
		if !ok {
			r.warnf("cannot update the Codex model catalog at %s: catalog is not a JSON object", catalogPath)
			return catalogPath, false, false
		}
		if err := mergeCodexCatalog(data, r.fetched, r.cfg.DefaultModel); err != nil {
			r.warnf("cannot update the Codex model catalog at %s: %v", catalogPath, err)
			return catalogPath, false, false
		}
		rendered := formatJSON(data, false)
		changed := r.writeIfChanged(catalogPath, rendered, 0o600)
		return catalogPath, fileExists(catalogPath), changed
	} else {
		data, err := r.codexBuiltinCatalog()
		if err != nil {
			r.warnf("cannot update the Codex model catalog at %s: %v", catalogPath, err)
			return catalogPath, false, false
		}
		if err := mergeCodexCatalog(data, r.fetched, r.cfg.DefaultModel); err != nil {
			r.warnf("cannot update the Codex model catalog at %s: %v", catalogPath, err)
			return catalogPath, false, false
		}
		rendered := formatJSON(data, false)
		changed := r.writeIfChanged(catalogPath, rendered, 0o600)
		return catalogPath, fileExists(catalogPath), changed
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

func hasCredentialHeader(headers map[string]any) bool {
	for key, raw := range headers {
		if !hasNonEmptyStringValue(raw) {
			continue
		}
		lower := strings.ToLower(strings.TrimSpace(key))
		if lower == "authorization" || lower == "proxy-authorization" ||
			lower == "cookie" || lower == "x-api-key" || lower == "api-key" ||
			lower == "x-auth-token" || strings.Contains(lower, "secret") ||
			strings.HasSuffix(lower, "token") || strings.HasSuffix(lower, "api-key") {
			return true
		}
	}
	return false
}

func codexMCPHasExistingCredentials(config map[string]any, server string) bool {
	value, ok := getPath(config, "mcp_servers."+server+".http_headers")
	if !ok {
		return false
	}
	headers, ok := value.(map[string]any)
	if !ok {
		return false
	}
	return hasCredentialHeader(headers)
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

func rewriteInlineHeaders(lines []string, server string, remaining []headerPair) ([]string, bool) {
	start, end, ok := findTable(lines, "mcp_servers."+server)
	if !ok {
		return lines, false
	}
	var body []string
	found := false
	cursor := start + 1
	for cursor < end {
		line := lines[cursor]
		stripped := strings.TrimSpace(line)
		if stripped == "" || strings.HasPrefix(stripped, "#") {
			body = append(body, line)
			cursor++
			continue
		}
		match := tomlKeyRe.FindStringSubmatch(line)
		if match == nil {
			body = append(body, line)
			cursor++
			continue
		}
		key := tomlKeyName(match[2])
		indent := match[1]
		groupStart := cursor
		cursor++
		for cursor < end {
			following := lines[cursor]
			if tomlKeyRe.MatchString(following) || tableHeaderRe.MatchString(following) {
				break
			}
			if strings.TrimSpace(following) == "" || strings.HasPrefix(strings.TrimLeft(following, " \t"), "#") {
				break
			}
			cursor++
		}
		if key == "http_headers" {
			found = true
			if len(remaining) > 0 {
				body = append(body, indent+"http_headers = "+formatInlineHeaders(remaining))
			}
			continue
		}
		body = append(body, lines[groupStart:cursor]...)
	}
	if !found {
		return lines, false
	}
	return replaceLineRange(lines, start, end, append([]string{lines[start]}, body...)), true
}

func sanitizeNestedHeaders(lines []string, fullName string) []string {
	start, end, ok := findTable(lines, fullName)
	if !ok {
		return lines
	}
	groups := tomlTableGroups(lines, start, end)
	var body []string
	keptKeys := 0
	for _, group := range groups {
		if group.isKey {
			if equalFoldASCII(group.key, "Authorization") {
				continue
			}
			keptKeys++
			body = append(body, group.lines...)
		} else {
			body = append(body, group.lines...)
		}
	}
	if keptKeys == 0 {
		return replaceLineRange(lines, start, end, body)
	}
	return replaceLineRange(lines, start, end, append([]string{lines[start]}, body...))
}

func (r *Renderer) sanitizeMCPHeaders(lines []string, server string, config map[string]any) []string {
	remaining, present := mcpHeadersFromConfig(config, server)
	if !present {
		return lines
	}
	if updated, found := rewriteInlineHeaders(lines, server, remaining); found {
		return updated
	}
	return sanitizeNestedHeaders(lines, "mcp_servers."+server+".http_headers")
}

func (r *Renderer) renderCodex() (bool, error) {
	path := filepath.Join(r.cfg.CodexHome, "config.toml")
	text, err := readFileString(path)
	if err != nil {
		if os.IsNotExist(err) {
			text = ""
		} else {
			r.warnf("cannot read %s: %v", path, err)
			return false, nil
		}
	}
	config, err := parseTOMLDocument(text)
	if err != nil {
		r.warnf("cannot parse %s: %v", path, err)
		return false, nil
	}

	catalogPath, catalogUsable, catalogChanged := r.renderCodexCatalog(config)
	lines := splitLines(text)

	if r.cfg.DefaultModel != "" {
		lines = setTopLevel(lines, "model", tomlString(r.cfg.DefaultModel))
		lines = setTopLevel(lines, "model_provider", tomlString(Provider))
		if contextWindow := r.defaultContextWindow(); contextWindow != nil && *contextWindow != 0 {
			lines = setTopLevel(lines, "model_context_window", strconv.Itoa(*contextWindow))
		}
	}
	if catalogUsable {
		lines = setTopLevel(lines, "model_catalog_json", tomlString(catalogPath))
	}

	providerBasePath := "model_providers." + Provider + ".base_url"
	providerTokenPath := "model_providers." + Provider + ".experimental_bearer_token"
	providerTargetBase := r.cfg.BaseURL + "/v1"
	providerConflicted := false
	if r.cfg.APIKey == "" {
		existingBase, hasBase := getPath(config, providerBasePath)
		existingToken, hasToken := getPath(config, providerTokenPath)
		baseChanged := !hasBase || !sameServiceBase(configString(existingBase), providerTargetBase)
		if baseChanged && hasToken && hasNonEmptyStringValue(existingToken) {
			r.warnf("skipping Codex model_providers.%s update: changing base_url would send the existing experimental_bearer_token to the new address", Provider)
			providerConflicted = true
		}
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
		upsertTable(&lines, "model_providers."+Provider, providerManaged, providerRemove)
	}

	for _, server := range MCPServers {
		targetURL := r.cfg.BaseURL + server.Path
		serverPath := "mcp_servers." + server.Name
		if r.cfg.APIKey == "" && codexMCPHasExistingCredentials(config, server.Name) {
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
		upsertTable(&lines, serverPath, managed, remove)
		if r.cfg.APIKey != "" {
			lines = r.sanitizeMCPHeaders(lines, server.Name, config)
		}
	}

	rendered := joinLines(lines)
	if _, err := parseTOMLDocument(rendered); err != nil {
		r.warnf("refusing to write invalid TOML to %s: %v", path, err)
		return false, nil
	}
	changed := r.writeIfChanged(path, rendered, 0o600)
	return changed || catalogChanged, nil
}
