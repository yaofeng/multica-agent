package render

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var (
	topEntryRe     = regexp.MustCompile(`^-(?:\s|$)`)
	entryIDRe      = regexp.MustCompile(`^-\s+id:\s*(.+?)\s*$`)
	entryInsertRe  = regexp.MustCompile(`^-\s+insert:\s*(.*)$`)
	emptyFlowRe    = regexp.MustCompile(`^\s*\[\s*\]\s*(?:#.*)?$`)
	insertEmptyRe  = regexp.MustCompile(`^-\s+insert:\s*\[\s*\]\s*(?:#.*)?$`)
	insertItemLine = regexp.MustCompile(`^(\s*)- (.*)$`)
	itemIDRe       = regexp.MustCompile(`^\s*-\s+id:\s*(.+?)\s*$`)
	serverNameRe   = regexp.MustCompile(`^\s*serverName:\s*(.+?)\s*$`)
	nameLineRe     = regexp.MustCompile(`^\s+name:`)
)

func orderedMap(pairs ...any) *Map {
	out := NewMap()
	for index := 0; index+1 < len(pairs); index += 2 {
		out.Set(pairs[index].(string), pairs[index+1])
	}
	return out
}

func topLevelEntries(lines []string) [][2]int {
	var spans [][2]int
	start := -1
	for index, line := range lines {
		if topEntryRe.MatchString(line) {
			if start >= 0 {
				spans = append(spans, [2]int{start, index})
			}
			start = index
		}
	}
	if start >= 0 {
		spans = append(spans, [2]int{start, len(lines)})
	}
	return spans
}

func entryID(lines []string, start int) string {
	match := entryIDRe.FindStringSubmatch(lines[start])
	if match == nil {
		return ""
	}
	return parseScalar(match[1])
}

func entryHasID(lines []string, start int) bool {
	return entryIDRe.MatchString(lines[start])
}

func entryIsInsert(lines []string, start int) bool {
	return entryInsertRe.MatchString(lines[start])
}

func parseScalar(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if raw[0] == '\'' || raw[0] == '"' {
		quote := raw[0]
		if end := strings.IndexByte(raw[1:], quote); end != -1 {
			return raw[1 : 1+end]
		}
		return raw[1:]
	}
	if index := strings.Index(raw, " #"); index != -1 {
		raw = raw[:index]
	}
	return strings.TrimSpace(raw)
}

type keyMatch struct {
	index  int
	indent int
	rest   string
}

func findKey(lines []string, start, end int, key string, minIndent int) (keyMatch, bool) {
	pattern := regexp.MustCompile(`^(\s*)` + regexp.QuoteMeta(key) + `:(.*)$`)
	for index := start; index < end; index++ {
		match := pattern.FindStringSubmatch(lines[index])
		if match != nil && len(match[1]) >= minIndent {
			return keyMatch{index: index, indent: len(match[1]), rest: match[2]}, true
		}
	}
	return keyMatch{}, false
}

func leadingIndent(line string) int {
	return len(line) - len(strings.TrimLeft(line, " \t"))
}

func blockEnd(lines []string, index, end, indent int) int {
	cursor := index + 1
	for cursor < end {
		line := lines[cursor]
		if strings.TrimSpace(line) == "" {
			cursor++
			continue
		}
		if leadingIndent(line) <= indent {
			break
		}
		cursor++
	}
	return cursor
}

type insertItemSpan struct {
	start      int
	end        int
	id         string
	hasID      bool
	serverName string
	hasServer  bool
}

func insertItems(lines []string, start, end int) (int, []insertItemSpan) {
	itemIndent := -1
	type pair struct{ start, end int }
	var pairs []pair
	current := -1
	for index := start + 1; index < end; index++ {
		match := insertItemLine.FindStringSubmatch(lines[index])
		if match != nil && (itemIndent < 0 || len(match[1]) == itemIndent) {
			if itemIndent < 0 {
				itemIndent = len(match[1])
			}
			if current >= 0 {
				pairs = append(pairs, pair{current, index})
			}
			current = index
		}
	}
	if current >= 0 {
		pairs = append(pairs, pair{current, end})
	}
	items := make([]insertItemSpan, 0, len(pairs))
	for _, span := range pairs {
		item := insertItemSpan{start: span.start, end: span.end}
		for _, line := range lines[span.start:span.end] {
			if !item.hasID {
				if match := itemIDRe.FindStringSubmatch(line); match != nil {
					item.id = parseScalar(match[1])
					item.hasID = true
				}
			}
			if !item.hasServer {
				if match := serverNameRe.FindStringSubmatch(line); match != nil {
					item.serverName = parseScalar(match[1])
					item.hasServer = true
				}
			}
		}
		items = append(items, item)
	}
	return itemIndent, items
}

func dropEmptyFlowList(lines []string) []string {
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if !emptyFlowRe.MatchString(line) {
			out = append(out, line)
		}
	}
	return out
}

func insertLinesAt(lines []string, at int, block []string) []string {
	out := make([]string, 0, len(lines)+len(block))
	out = append(out, lines[:at]...)
	out = append(out, block...)
	out = append(out, lines[at:]...)
	return out
}

func (r *Renderer) mergeModels(existing any, fetched []Model) []any {
	var out []any
	if list, ok := existing.([]any); ok {
		out = make([]any, 0, len(list))
		for _, model := range list {
			out = append(out, deepCopyValue(model))
		}
	}
	index := make(map[string]int)
	scalarIDs := make(map[string]bool)
	for position, raw := range out {
		switch typed := raw.(type) {
		case *Map:
			if id, ok := typed.GetString("id"); ok {
				index[id] = position
			}
		case string:
			scalarIDs[typed] = true
		}
	}

	applyMeta := func(entry *Map, meta Model) {
		entry.Set("id", meta.ID)
		if meta.ContextWindow != nil && *meta.ContextWindow != 0 {
			entry.Set("contextWindow", *meta.ContextWindow)
		}
		if meta.MaxTokens != nil && *meta.MaxTokens != 0 {
			entry.Set("maxTokens", *meta.MaxTokens)
		}
		if len(meta.Input) > 0 {
			input := make([]any, len(meta.Input))
			for index, item := range meta.Input {
				input[index] = item
			}
			entry.Set("input", input)
		}
	}

	for _, meta := range fetched {
		if scalarIDs[meta.ID] {
			continue
		}
		position, exists := index[meta.ID]
		if !exists {
			entry := NewMap()
			applyMeta(entry, meta)
			out = append(out, entry)
			index[meta.ID] = len(out) - 1
		} else if entry, ok := out[position].(*Map); ok {
			applyMeta(entry, meta)
		} else {
			// A non-mapping entry cannot carry model metadata; leave it alone.
			continue
		}
	}
	if r.cfg.DefaultModel != "" && !hasKey(index, r.cfg.DefaultModel) && !scalarIDs[r.cfg.DefaultModel] {
		entry := NewMap()
		entry.Set("id", r.cfg.DefaultModel)
		if meta := defaultMeta(fetched, r.cfg.DefaultModel); meta != nil {
			applyMeta(entry, *meta)
		}
		out = append([]any{entry}, out...)
		// Rebuild index positions after inserting at the front.
		for id, position := range index {
			index[id] = position + 1
		}
		index[r.cfg.DefaultModel] = 0
	} else if r.cfg.DefaultModel != "" && hasKey(index, r.cfg.DefaultModel) {
		position := index[r.cfg.DefaultModel]
		if position > 0 {
			moved := out[position]
			out = append(out[:position], out[position+1:]...)
			out = append([]any{moved}, out...)
		}
	}
	return out
}

func hasKey(m map[string]int, key string) bool {
	_, ok := m[key]
	return ok
}

func (r *Renderer) buildProvider(existing *Map) *Map {
	provider := NewMap()
	if r.cfg.APIKey != "" {
		provider.Set("apiKeyEnv", APIKeyEnv)
	}
	provider.Set("baseURL", r.cfg.BaseURL)
	provider.Set("api", "openai-completions")
	var existingModels any
	if existing != nil {
		existingModels, _ = existing.Get("models")
	}
	models := r.mergeModels(existingModels, r.fetched)
	if len(models) > 0 {
		provider.Set("models", models)
	}
	if existing != nil {
		for _, key := range existing.keys {
			if !provider.Has(key) {
				provider.Set(key, deepCopyValue(existing.vals[key]))
			}
		}
	}
	return provider
}

func replaceMagpieBlock(lines []string, start, end int, provider *Map) ([]string, bool) {
	if providers, ok := findKey(lines, start, end, "providers", 0); ok {
		providersEnd := blockEnd(lines, providers.index, end, providers.indent)
		if magpie, ok := findKey(lines, providers.index+1, providersEnd, Provider, 0); ok {
			rest := strings.TrimSpace(magpie.rest)
			if rest != "" && !strings.HasPrefix(rest, "#") {
				block := dumpYAMLBlock(orderedMap(Provider, provider), magpie.indent)
				lines = replaceLineRange(lines, magpie.index, magpie.index+1, block)
				return lines, true
			}
			magpieEnd := blockEnd(lines, magpie.index, providersEnd, magpie.indent)
			body := append([]string(nil), lines[magpie.index+1:magpieEnd]...)
			var trailing []string
			for len(body) > 0 && strings.TrimSpace(body[len(body)-1]) == "" {
				trailing = append([]string{body[len(body)-1]}, trailing...)
				body = body[:len(body)-1]
			}
			body = patchProviderBody(body, magpie.indent+2, provider)
			body = append(body, trailing...)
			lines = replaceLineRange(lines, magpie.index+1, magpieEnd, body)
			return lines, true
		}
		block := dumpYAMLBlock(orderedMap(Provider, provider), providers.indent+2)
		lines = insertLinesAt(lines, providers.index+1, block)
		return lines, true
	}

	if config, ok := findKey(lines, start, end, "config", 0); ok {
		rest := strings.TrimSpace(config.rest)
		if rest != "" && !strings.HasPrefix(rest, "#") {
			return lines, false
		}
		block := dumpYAMLBlock(orderedMap("providers", orderedMap(Provider, provider)), config.indent+2)
		lines = insertLinesAt(lines, config.index+1, block)
		return lines, true
	}

	insertAt := start + 1
	if insertAt < end && nameLineRe.MatchString(lines[insertAt]) {
		insertAt++
	}
	block := dumpYAMLBlock(
		orderedMap("config", orderedMap("providers", orderedMap(Provider, provider))),
		2,
	)
	lines = insertLinesAt(lines, insertAt, block)
	return lines, true
}

func (r *Renderer) updateAgentDefault(lines []string, start, end int) ([]string, bool) {
	if r.cfg.DefaultModel == "" {
		return lines, false
	}
	providerValue := ""
	configEnd := end
	if config, ok := findKey(lines, start, end, "config", 0); ok {
		configEnd = blockEnd(lines, config.index, end, config.indent)
		if provider, ok := findKey(lines, config.index+1, configEnd, "provider", 0); ok {
			providerValue = parseScalar(provider.rest)
		}
	}
	if providerValue != Provider {
		return lines, false
	}
	if model, ok := findKey(lines, start, configEnd, "model", 0); ok {
		lines[model.index] = strings.Repeat(" ", model.indent) + "model: " + r.cfg.DefaultModel
		return lines, true
	}
	insertAt := start + 1
	indent := 2
	if provider, ok := findKey(lines, start, configEnd, "provider", 0); ok {
		insertAt = provider.index + 1
		indent = provider.indent
	}
	lines = insertLinesAt(lines, insertAt, []string{strings.Repeat(" ", indent) + "model: " + r.cfg.DefaultModel})
	return lines, true
}

func providerMapFromEntry(entry any) *Map {
	entryMap, ok := entry.(*Map)
	if !ok {
		return NewMap()
	}
	config, ok := entryMap.Get("config")
	if !ok {
		return NewMap()
	}
	configMap, ok := config.(*Map)
	if !ok {
		return NewMap()
	}
	providers, ok := configMap.Get("providers")
	if !ok {
		return NewMap()
	}
	providersMap, ok := providers.(*Map)
	if !ok {
		return NewMap()
	}
	magpie, ok := providersMap.Get(Provider)
	if !ok {
		return NewMap()
	}
	magpieMap, ok := magpie.(*Map)
	if !ok {
		return NewMap()
	}
	return magpieMap
}

func entryProviderValue(entry any) string {
	entryMap, ok := entry.(*Map)
	if !ok {
		return ""
	}
	config, ok := entryMap.Get("config")
	if !ok {
		return ""
	}
	configMap, ok := config.(*Map)
	if !ok {
		return ""
	}
	value, ok := configMap.Get("provider")
	if !ok {
		return ""
	}
	text, ok := value.(string)
	if !ok {
		return ""
	}
	return text
}

func (r *Renderer) updateProfilePatch(path string, create, manageDefault bool) bool {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			r.warnf("skipping DSH profile patch %s: symlink or non-regular file", path)
			return false
		}
	} else if !os.IsNotExist(err) {
		r.warnf("cannot inspect %s: %v", path, err)
		return false
	}
	text, err := readFileString(path)
	if err != nil {
		if os.IsNotExist(err) {
			if !create {
				return false
			}
			text = ""
		} else {
			r.warnf("cannot read %s: %v", path, err)
			return false
		}
	}

	data, parseErr := ensurePatchList(text)
	if parseErr != nil {
		r.warnf("cannot parse %s: %v", path, parseErr)
		return false
	}

	lines := splitLines(text)
	if len(lines) == 0 || strings.TrimSpace(text) == "[]" {
		lines = nil
	}
	if len(topLevelEntries(lines)) == 0 {
		lines = dropEmptyFlowList(lines)
	}

	spans := topLevelEntries(lines)
	providerIndex := -1
	for spanIndex, span := range spans {
		if !entryHasID(lines, span[0]) {
			continue
		}
		if entryID(lines, span[0]) == "llm-pi-ai" {
			providerIndex = spanIndex
		}
	}

	changed := false
	if providerIndex >= 0 {
		span := spans[providerIndex]
		var entry any
		if providerIndex < len(data) {
			entry = data[providerIndex]
		}
		existing := providerMapFromEntry(entry)
		provider := r.buildProvider(existing)
		var ok bool
		lines, ok = replaceMagpieBlock(lines, span[0], span[1], provider)
		if ok {
			changed = true
		} else {
			r.warnf("could not update the %s provider in %s; unsupported layout", Provider, path)
		}
	} else if create {
		provider := r.buildProvider(nil)
		newLines := dumpYAMLItems([]any{
			orderedMap(
				"id", "llm-pi-ai",
				"name", "@deepseek-ai/dsh-llm-pi-ai",
				"config", orderedMap("providers", orderedMap(Provider, provider)),
			),
		}, 0)
		if len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) != "" {
			lines = append(lines, "")
		}
		lines = append(lines, newLines...)
		changed = true
	}

	if manageDefault && r.cfg.DefaultModel != "" {
		spans = topLevelEntries(lines)
		defaultIndex := -1
		for spanIndex, span := range spans {
			if entryHasID(lines, span[0]) && entryID(lines, span[0]) == "agent-default-model" {
				defaultIndex = spanIndex
			}
		}
		if defaultIndex >= 0 {
			span := spans[defaultIndex]
			currentData, err := ensurePatchList(strings.Join(lines, "\n"))
			if err != nil {
				r.warnf("cannot parse %s: %v", path, err)
				return false
			}
			var entry any
			if defaultIndex < len(currentData) {
				entry = currentData[defaultIndex]
			}
			if entryProviderValue(entry) == Provider {
				var ok bool
				lines, ok = r.updateAgentDefault(lines, span[0], span[1])
				if ok {
					changed = true
				}
			}
		} else {
			if len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) != "" {
				lines = append(lines, "")
			}
			lines = append(lines, dumpYAMLItems([]any{
				orderedMap(
					"id", "agent-default-model",
					"name", "@deepseek-ai/dsh-agent-default-model",
					"config", orderedMap("provider", Provider, "model", r.cfg.DefaultModel),
				),
			}, 0)...)
			changed = true
		}
	}

	if !changed {
		return false
	}
	newText := joinLines(lines)
	if _, err := ensurePatchList(newText); err != nil {
		r.warnf("refusing to write invalid YAML to %s: %v", path, err)
		return false
	}
	written, err := r.writeIfChanged(path, newText, 0o644)
	if err != nil {
		r.warnf("cannot write %s: %v", path, err)
		return false
	}
	return written
}

func readFileString(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func (r *Renderer) profileIsEligible(name, directory string) bool {
	if name == "multica" {
		return true
	}
	raw, err := os.ReadFile(filepath.Join(directory, "package.json"))
	if err != nil {
		return false
	}
	var data any
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	if err := decoder.Decode(&data); err != nil {
		return false
	}
	object, ok := data.(map[string]any)
	if !ok {
		return false
	}
	dsh, _ := object["dsh"].(map[string]any)
	profile, _ := dsh["profile"].(map[string]any)
	bundles, _ := profile["bundles"].([]any)
	for _, bundle := range bundles {
		if text, ok := bundle.(string); ok && text == "@deepseek-ai/dsh-base" {
			return true
		}
	}
	return false
}

func (r *Renderer) renderDSH() (bool, error) {
	profilesRoot := filepath.Join(r.cfg.DshHome, "profiles")
	directories := make(map[string]string)
	profilesSafe := true
	if info, err := os.Lstat(profilesRoot); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			r.warnf("skipping DSH profiles directory %s: symlink or non-directory", profilesRoot)
			profilesSafe = false
		} else if entries, readErr := os.ReadDir(profilesRoot); readErr != nil {
			r.warnf("cannot read DSH profiles directory %s: %v", profilesRoot, readErr)
			profilesSafe = false
		} else {
			names := make([]string, 0, len(entries))
			for _, entry := range entries {
				directory := filepath.Join(profilesRoot, entry.Name())
				info, err := os.Lstat(directory)
				if err != nil {
					r.warnf("cannot inspect DSH profile %s: %v", directory, err)
					continue
				}
				if info.Mode()&os.ModeSymlink != 0 {
					r.warnf("skipping DSH profile %s: symlink", directory)
					continue
				}
				if info.IsDir() {
					names = append(names, entry.Name())
				}
			}
			sort.Strings(names)
			for _, name := range names {
				directories[name] = filepath.Join(profilesRoot, name)
			}
		}
	} else if !os.IsNotExist(err) {
		r.warnf("cannot inspect DSH profiles directory %s: %v", profilesRoot, err)
		profilesSafe = false
	}
	if profilesSafe {
		if _, ok := directories["multica"]; !ok {
			directories["multica"] = filepath.Join(profilesRoot, "multica")
		}
	}

	names := make([]string, 0, len(directories))
	for name := range directories {
		names = append(names, name)
	}
	sort.Strings(names)

	changed := false
	for _, name := range names {
		directory := directories[name]
		if !r.profileIsEligible(name, directory) {
			continue
		}
		path := filepath.Join(directory, "cordis.patch.yml")
		info, statErr := os.Lstat(path)
		if statErr == nil && (info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular()) {
			r.warnf("skipping DSH profile patch %s: symlink or non-regular file", path)
			continue
		}
		if statErr != nil && !os.IsNotExist(statErr) {
			r.warnf("cannot inspect %s: %v", path, statErr)
			continue
		}
		create := name == "multica" || statErr == nil
		if r.updateProfilePatch(path, create, true) {
			changed = true
		}
	}

	globalPatch := filepath.Join(r.cfg.DshHome, "cordis.patch.yml")
	if info, err := os.Lstat(globalPatch); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			r.warnf("skipping DSH profile patch %s: symlink or non-regular file", globalPatch)
		} else if r.updateProfilePatch(globalPatch, false, false) {
			changed = true
		}
	} else if !os.IsNotExist(err) {
		r.warnf("cannot inspect %s: %v", globalPatch, err)
	}
	return changed, nil
}

func isMCPItemMatch(item insertItemSpan, server string) bool {
	return (item.hasID && item.id == "mcp-"+server) || (item.hasServer && item.serverName == server)
}

func dshMCPAddressChanged(existing *Map, targetURL string) bool {
	value, exists := getPath(existing, "config.url")
	if !exists {
		return true
	}
	return configString(value) != targetURL
}

func mcpPath(server string) string {
	for _, entry := range MCPServers {
		if entry.Name == server {
			return entry.Path
		}
	}
	return ""
}

func (r *Renderer) mcpItem(server string) *Map {
	config := NewMap()
	config.Set("serverName", server)
	config.Set("transport", "streamable-http")
	config.Set("url", r.cfg.BaseURL+mcpPath(server))
	if r.cfg.APIKey != "" {
		headers := NewMap()
		headers.Set("Authorization", JsExpr("`Bearer ${process.env.MAGPIE_API_KEY}`"))
		config.Set("headers", headers)
	}
	config.Set("failOnStartupError", false)
	return orderedMap(
		"id", "mcp-"+server,
		"name", "@deepseek-ai/dsh-mcp-client",
		"config", config,
	)
}

func setAuthorizationHeader(headers *Map, value any) {
	if headers.Has("Authorization") {
		headers.Set("Authorization", value)
		return
	}
	headers.DeleteFold("Authorization")
	headers.Set("Authorization", value)
}

func (r *Renderer) mergeMCPItem(existing *Map, server string) *Map {
	item := NewMap()
	if existing != nil {
		item = existing.Clone()
	}
	item.Set("id", "mcp-"+server)
	item.Set("name", "@deepseek-ai/dsh-mcp-client")

	config := NewMap()
	if existing != nil {
		if value, ok := existing.Get("config"); ok {
			if configMap, ok := value.(*Map); ok {
				config = configMap.Clone()
			}
		}
	}
	config.Set("serverName", server)
	config.Set("transport", "streamable-http")
	config.Set("url", r.cfg.BaseURL+mcpPath(server))

	var headers *Map
	if value, ok := config.Get("headers"); ok {
		if headersMap, ok := value.(*Map); ok {
			headers = headersMap.Clone()
		}
	}
	if r.cfg.APIKey != "" {
		if headers == nil {
			headers = NewMap()
		}
		setAuthorizationHeader(headers, JsExpr("`Bearer ${process.env.MAGPIE_API_KEY}`"))
	} else if headers != nil {
		headers.DeleteFold("Authorization")
	}
	if headers != nil {
		if headers.Len() == 0 {
			config.Delete("headers")
		} else {
			config.Set("headers", headers)
		}
	}
	config.Set("failOnStartupError", false)
	item.Set("config", config)
	return item
}

func parseItemBlock(lines []string, start, end, itemIndent int) *Map {
	block := make([]string, 0, end-start)
	pad := strings.Repeat(" ", itemIndent)
	for _, line := range lines[start:end] {
		if len(line) >= itemIndent && strings.HasPrefix(line, pad) {
			block = append(block, line[itemIndent:])
		} else {
			block = append(block, line)
		}
	}
	value, err := parseYAML(strings.Join(block, "\n"))
	if err != nil {
		return nil
	}
	list, ok := value.([]any)
	if !ok || len(list) == 0 {
		return nil
	}
	item, _ := list[0].(*Map)
	return item
}

func (r *Renderer) updateMCPInFile(path string) (map[string]bool, bool) {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			r.warnf("skipping DSH patch %s: symlink or non-regular file", path)
			return map[string]bool{}, false
		}
	} else if !os.IsNotExist(err) {
		r.warnf("cannot inspect %s: %v", path, err)
		return map[string]bool{}, false
	}
	text, err := readFileString(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]bool{}, false
		}
		r.warnf("cannot read %s: %v", path, err)
		return map[string]bool{}, false
	}
	if _, err := ensurePatchList(text); err != nil {
		r.warnf("cannot parse %s: %v", path, err)
		return map[string]bool{}, false
	}

	lines := splitLines(text)
	found := make(map[string]bool)
	changed := false
	spans := topLevelEntries(lines)
	for spanIndex := len(spans) - 1; spanIndex >= 0; spanIndex-- {
		span := spans[spanIndex]
		if !entryIsInsert(lines, span[0]) {
			continue
		}
		itemIndent, items := insertItems(lines, span[0], span[1])
		for itemIndex := len(items) - 1; itemIndex >= 0; itemIndex-- {
			item := items[itemIndex]
			for _, server := range MCPServers {
				if !isMCPItemMatch(item, server.Name) {
					continue
				}
				if itemIndent < 0 {
					continue
				}
				existing := parseItemBlock(lines, item.start, item.end, itemIndent)
				if existing == nil {
					r.warnf("cannot parse MCP item %s in %s; leaving it unchanged", server.Name, path)
					found[server.Name] = true
					continue
				}
				merged := r.mergeMCPItem(existing, server.Name)
				if dshMCPAddressChanged(existing, r.cfg.BaseURL+mcpPath(server.Name)) {
					mergedHeaders, _ := getPath(merged, "config.headers")
					headers, _ := mergedHeaders.(*Map)
					if renderMapHasRetainedCredentialHeaders(headers, r.cfg.APIKey != "") {
						r.warnf("skipping DSH MCP item %s in %s update: changing url would send existing credentials to the new address", server.Name, path)
						found[server.Name] = true
						continue
					}
				}
				patched, itemChanged, supported := patchMCPItemBlock(lines[item.start:item.end], itemIndent, existing, merged)
				if !supported {
					r.warnf("cannot update MCP item %s in %s; leaving it unchanged", server.Name, path)
					found[server.Name] = true
					continue
				}
				if itemChanged {
					lines = replaceLineRange(lines, item.start, item.end, patched)
					changed = true
				}
				found[server.Name] = true
			}
		}
	}
	if !changed {
		return found, false
	}
	newText := joinLines(lines)
	if _, err := ensurePatchList(newText); err != nil {
		r.warnf("refusing to write invalid YAML to %s: %v", path, err)
		return found, false
	}
	written, err := r.writeIfChanged(path, newText, 0o644)
	if err != nil {
		r.warnf("cannot write %s: %v", path, err)
		return found, false
	}
	return found, written
}

func (r *Renderer) addMissingMCPToGlobal(missing []string) bool {
	if len(missing) == 0 {
		return false
	}
	path := filepath.Join(r.cfg.DshHome, "cordis.patch.yml")
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			r.warnf("skipping DSH patch %s: symlink or non-regular file", path)
			return false
		}
	} else if !os.IsNotExist(err) {
		r.warnf("cannot inspect %s: %v", path, err)
		return false
	}
	text, err := readFileString(path)
	if err != nil {
		if os.IsNotExist(err) {
			text = "# Magpie MCP servers are managed by the container entrypoint\n" +
				"# (runtime-manager render-config). Everything else in this file is preserved.\n"
		} else {
			r.warnf("cannot read %s: %v", path, err)
			return false
		}
	}
	if _, err := ensurePatchList(text); err != nil {
		r.warnf("cannot parse %s: %v", path, err)
		return false
	}

	lines := splitLines(text)
	if len(topLevelEntries(lines)) == 0 {
		lines = dropEmptyFlowList(lines)
	}
	items := make([]any, 0, len(missing))
	for _, server := range missing {
		items = append(items, r.mcpItem(server))
	}
	insertIndex := -1
	spans := topLevelEntries(lines)
	for spanIndex, span := range spans {
		if entryIsInsert(lines, span[0]) {
			insertIndex = spanIndex
			break
		}
	}

	if insertIndex < 0 {
		if len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) != "" {
			lines = append(lines, "")
		}
		lines = append(lines, "- insert:")
		lines = append(lines, dumpYAMLItems(items, 4)...)
	} else {
		span := spans[insertIndex]
		start, end := span[0], span[1]
		if insertEmptyRe.MatchString(lines[start]) {
			block := append([]string{"- insert:"}, dumpYAMLItems(items, 4)...)
			lines = replaceLineRange(lines, start, start+1, block)
		} else {
			itemIndent, _ := insertItems(lines, start, end)
			indent := 4
			if itemIndent >= 0 {
				indent = itemIndent
			}
			insertAt := end
			for insertAt > start+1 && strings.TrimSpace(lines[insertAt-1]) == "" {
				insertAt--
			}
			lines = insertLinesAt(lines, insertAt, dumpYAMLItems(items, indent))
		}
	}

	newText := joinLines(lines)
	if _, err := ensurePatchList(newText); err != nil {
		r.warnf("refusing to write invalid YAML to %s: %v", path, err)
		return false
	}
	written, err := r.writeIfChanged(path, newText, 0o644)
	if err != nil {
		r.warnf("cannot write %s: %v", path, err)
		return false
	}
	return written
}

func (r *Renderer) renderDSHMCP() (bool, error) {
	globalPatch := filepath.Join(r.cfg.DshHome, "cordis.patch.yml")
	patchFiles := []string{globalPatch}
	profilesRoot := filepath.Join(r.cfg.DshHome, "profiles")
	if info, err := os.Lstat(profilesRoot); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			r.warnf("skipping DSH profiles directory %s: symlink or non-directory", profilesRoot)
		} else if entries, readErr := os.ReadDir(profilesRoot); readErr != nil {
			r.warnf("cannot read DSH profiles directory %s: %v", profilesRoot, readErr)
		} else {
			names := make([]string, 0, len(entries))
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			sort.Strings(names)
			for _, name := range names {
				directory := filepath.Join(profilesRoot, name)
				dirInfo, dirErr := os.Lstat(directory)
				if dirErr != nil {
					r.warnf("cannot inspect DSH profile %s: %v", directory, dirErr)
					continue
				}
				if dirInfo.Mode()&os.ModeSymlink != 0 {
					r.warnf("skipping DSH profile %s: symlink", directory)
					continue
				}
				if !dirInfo.IsDir() {
					continue
				}
				patch := filepath.Join(directory, "cordis.patch.yml")
				patchInfo, patchErr := os.Lstat(patch)
				if patchErr == nil {
					if patchInfo.Mode()&os.ModeSymlink != 0 || !patchInfo.Mode().IsRegular() {
						r.warnf("skipping DSH patch %s: symlink or non-regular file", patch)
						continue
					}
					patchFiles = append(patchFiles, patch)
				} else if !os.IsNotExist(patchErr) {
					r.warnf("cannot inspect %s: %v", patch, patchErr)
				}
			}
		}
	} else if !os.IsNotExist(err) {
		r.warnf("cannot inspect DSH profiles directory %s: %v", profilesRoot, err)
	}
	found := make(map[string]bool)
	changed := false
	for _, patch := range patchFiles {
		patchFound, patchChanged := r.updateMCPInFile(patch)
		for name := range patchFound {
			found[name] = true
		}
		changed = changed || patchChanged
	}
	missing := make([]string, 0)
	for _, server := range MCPServers {
		if !found[server.Name] {
			missing = append(missing, server.Name)
		}
	}
	if r.addMissingMCPToGlobal(missing) {
		changed = true
	}
	return changed, nil
}
