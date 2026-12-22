package render

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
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

func yamlBlockMapping(node *yaml.Node, label string) (*yaml.Node, error) {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s is not a YAML mapping (unsupported layout)", label)
	}
	if node.Style&yaml.FlowStyle != 0 {
		return nil, fmt.Errorf("%s uses an inline mapping (unsupported layout)", label)
	}
	return node, nil
}

func replaceMagpieBlock(lines []string, entry yamlEntrySpan, provider *Map) ([]string, bool, error) {
	entryNode, err := yamlBlockMapping(entry.node, "entry")
	if err != nil {
		return lines, false, err
	}
	entryIndent := yamlMappingChildIndent(entryNode, 0)
	configNode, hasConfig := yamlMappingLookup(entryNode, "config")
	if !hasConfig {
		insertAt := yamlMappingChildInsertIndex(lines, entryNode, entry.end, entryIndent)
		if insertAt < 0 {
			insertAt = entry.start + 1
		}
		block := dumpYAMLBlock(orderedMap("config", orderedMap("providers", orderedMap(Provider, provider))), entryIndent)
		return insertLinesAt(lines, insertAt, block), true, nil
	}
	configSpan, ok := yamlMappingKeySpan(lines, entryNode, entry.end, "config")
	if !ok {
		return lines, false, fmt.Errorf("cannot locate direct config key")
	}
	if (configNode.Kind == yaml.ScalarNode && yamlScalarIsNull(configNode)) || yamlEmptyFlowMapping(configNode) {
		return yamlReplaceKeyLineWithBlock(lines, configSpan.keyLine, configSpan.indent, orderedMap("config", orderedMap("providers", orderedMap(Provider, provider)))), true, nil
	}
	configNode, err = yamlBlockMapping(configNode, "direct config")
	if err != nil {
		return lines, false, err
	}
	configChildIndent := yamlMappingChildIndent(configNode, configSpan.indent)
	providersNode, hasProviders := yamlMappingLookup(configNode, "providers")
	if !hasProviders {
		insertAt := yamlMappingChildInsertIndex(lines, configNode, configSpan.endLine, configChildIndent)
		if insertAt < 0 {
			insertAt = configSpan.keyLine + 1
		}
		block := dumpYAMLBlock(orderedMap("providers", orderedMap(Provider, provider)), configChildIndent)
		return insertLinesAt(lines, insertAt, block), true, nil
	}
	providersSpan, ok := yamlMappingKeySpan(lines, configNode, configSpan.endLine, "providers")
	if !ok {
		return lines, false, fmt.Errorf("cannot locate direct providers key")
	}
	if (providersNode.Kind == yaml.ScalarNode && yamlScalarIsNull(providersNode)) || yamlEmptyFlowMapping(providersNode) {
		return yamlReplaceKeyLineWithBlock(lines, providersSpan.keyLine, providersSpan.indent, orderedMap("providers", orderedMap(Provider, provider))), true, nil
	}
	providersNode, err = yamlBlockMapping(providersNode, "direct providers")
	if err != nil {
		return lines, false, err
	}
	providerChildIndent := yamlMappingChildIndent(providersNode, providersSpan.indent)
	magpieNode, hasMagpie := yamlMappingLookup(providersNode, Provider)
	if !hasMagpie {
		insertAt := yamlMappingChildInsertIndex(lines, providersNode, providersSpan.endLine, providerChildIndent)
		if insertAt < 0 {
			insertAt = providersSpan.keyLine + 1
		}
		block := dumpYAMLBlock(orderedMap(Provider, provider), providerChildIndent)
		return insertLinesAt(lines, insertAt, block), true, nil
	}
	magpieSpan, ok := yamlMappingKeySpan(lines, providersNode, providersSpan.endLine, Provider)
	if !ok {
		return lines, false, fmt.Errorf("cannot locate direct %s provider key", Provider)
	}
	if (magpieNode.Kind == yaml.ScalarNode && yamlScalarIsNull(magpieNode)) || yamlEmptyFlowMapping(magpieNode) {
		return yamlReplaceKeyLineWithBlock(lines, magpieSpan.keyLine, magpieSpan.indent, orderedMap(Provider, provider)), true, nil
	}
	if magpieNode.Kind == yaml.MappingNode && magpieNode.Style&yaml.FlowStyle != 0 {
		if magpieNode.Line-1 != magpieSpan.keyLine {
			return lines, false, fmt.Errorf("direct %s provider uses a multi-line inline mapping (unsupported layout)", Provider)
		}
		return yamlReplaceKeyLineWithBlock(lines, magpieSpan.keyLine, magpieSpan.indent, orderedMap(Provider, provider)), true, nil
	}
	if magpieNode.Kind != yaml.MappingNode {
		return lines, false, fmt.Errorf("direct %s provider is not a mapping (unsupported layout)", Provider)
	}
	magpieEnd := blockEnd(lines, magpieSpan.keyLine, providersSpan.endLine, magpieSpan.indent)
	fieldIndent := yamlMappingChildIndent(magpieNode, magpieSpan.indent)
	body := append([]string(nil), lines[magpieSpan.keyLine+1:magpieEnd]...)
	var trailing []string
	for len(body) > 0 && strings.TrimSpace(body[len(body)-1]) == "" {
		trailing = append([]string{body[len(body)-1]}, trailing...)
		body = body[:len(body)-1]
	}
	patched, err := patchProviderBody(body, fieldIndent, provider)
	if err != nil {
		return lines, false, err
	}
	patched = append(patched, trailing...)
	lines = replaceLineRange(lines, magpieSpan.keyLine+1, magpieEnd, patched)
	return lines, true, nil
}

func (r *Renderer) updateAgentDefault(lines []string, entry yamlEntrySpan, model string) ([]string, bool, error) {
	if model == "" {
		return lines, false, nil
	}
	entryNode, err := yamlBlockMapping(entry.node, "entry")
	if err != nil {
		return lines, false, err
	}
	configNode, hasConfig := yamlMappingLookup(entryNode, "config")
	if !hasConfig {
		return lines, false, nil
	}
	configSpan, ok := yamlMappingKeySpan(lines, entryNode, entry.end, "config")
	if !ok {
		return lines, false, fmt.Errorf("cannot locate direct config key")
	}
	configNode, err = yamlBlockMapping(configNode, "direct config")
	if err != nil {
		return lines, false, err
	}
	providerNode, hasProvider := yamlMappingLookup(configNode, "provider")
	if !hasProvider {
		return lines, false, nil
	}
	providerValue, ok := yamlNodeScalarString(providerNode)
	if !ok || providerValue != Provider {
		return lines, false, nil
	}
	configChildIndent := yamlMappingChildIndent(configNode, configSpan.indent)
	if modelNode, hasModel := yamlMappingLookup(configNode, "model"); hasModel {
		if modelNode.Kind != yaml.ScalarNode || modelNode.Style&yaml.FlowStyle != 0 {
			return lines, false, fmt.Errorf("direct config.model is not a scalar (unsupported layout)")
		}
		modelSpan, ok := yamlMappingKeySpan(lines, configNode, configSpan.endLine, "model")
		if !ok {
			return lines, false, fmt.Errorf("cannot locate direct config.model key")
		}
		if modelNode.Line-1 != modelSpan.keyLine {
			return lines, false, fmt.Errorf("direct config.model uses an unsupported layout")
		}
		info, ok := parseYAMLLine(lines[modelSpan.keyLine])
		if !ok {
			return lines, false, fmt.Errorf("cannot patch direct config.model line")
		}
		lines = replaceLineRange(lines, modelSpan.keyLine, modelSpan.keyLine+1, []string{info.render(formatYAMLValue(model))})
		return lines, true, nil
	}
	insertAt := yamlMappingChildInsertIndex(lines, configNode, configSpan.endLine, configChildIndent)
	if insertAt < 0 {
		insertAt = configSpan.keyLine + 1
	}
	line := strings.Repeat(" ", configChildIndent) + "model: " + formatYAMLValue(model)
	return insertLinesAt(lines, insertAt, []string{line}), true, nil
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

func existingBaseMatches(provider *Map, baseURL string) bool {
	if provider == nil {
		return false
	}
	value, ok := provider.GetString("baseURL")
	return ok && sameServiceBase(value, baseURL)
}

func (r *Renderer) markDSHFileRefused(path string) {
	if r.dshRefusedFiles == nil {
		r.dshRefusedFiles = make(map[string]bool)
	}
	r.dshRefusedFiles[filepath.Clean(path)] = true
}

func (r *Renderer) isDSHFileRefused(path string) bool {
	return r.dshRefusedFiles[filepath.Clean(path)]
}

func (r *Renderer) updateProfilePatch(path string, create, manageDefault bool) (bool, fileTransactionEntry) {
	exists, pathErr := checkSafePath(r.cfg.DshHome, path, controlledPathFile)
	if pathErr != nil {
		r.warnf("skipping DSH profile patch %s: %v", path, pathErr)
		return false, fileTransactionEntry{}
	}
	text := ""
	if exists {
		raw, err := readFileString(path)
		if err != nil {
			r.warnf("cannot read %s: %v", path, err)
			return false, fileTransactionEntry{}
		}
		text = raw
	} else if !create {
		return false, fileTransactionEntry{}
	}

	originalData, parseErr := ensurePatchList(text)
	if parseErr != nil {
		if strings.Contains(parseErr.Error(), "duplicate mapping key") {
			if root, nodeErr := parseYAMLNode(text); nodeErr == nil {
				if keyPath, line, keyName, ok := findDuplicateYAMLKey(root, ""); ok {
					r.warnDSHLayoutRefusal(path, &dshLayoutError{
						line:        line,
						path:        keyPath,
						reason:      fmt.Sprintf("duplicate mapping key %q", keyName),
						remediation: "remove or rename the duplicate key and rerun",
					})
					return false, fileTransactionEntry{}
				}
			}
		}
		r.warnf("refusing %s: cannot parse YAML: %v; fix the YAML syntax and rerun; leaving DSH profile unchanged", path, parseErr)
		r.markDSHFileRefused(path)
		return false, fileTransactionEntry{}
	}
	root, nodeErr := parseYAMLNode(text)
	if nodeErr != nil {
		r.warnf("refusing %s: cannot parse YAML: %v; fix the YAML syntax and rerun; leaving DSH profile unchanged", path, nodeErr)
		r.markDSHFileRefused(path)
		return false, fileTransactionEntry{}
	}
	lines := splitLines(text)
	spans := yamlTopLevelEntries(lines, root)
	if len(spans) == 0 {
		lines = dropEmptyFlowList(lines)
	}
	providerIndex := -1
	for spanIndex, span := range spans {
		if span.hasID && span.id == "llm-pi-ai" {
			providerIndex = spanIndex
		}
	}

	providerUpdated := false
	providerCreated := false
	var expectedProvider *Map
	if providerIndex >= 0 {
		span := spans[providerIndex]
		var entry any
		if span.index < len(originalData) {
			entry = originalData[span.index]
		}
		existing := providerMapFromEntry(entry)
		modelsLine := dshProviderModelsLine(lines, span)
		if duplicateID, duplicate := duplicateModelIDInProvider(existing); duplicate {
			r.warnDSHLayoutRefusal(path, &dshLayoutError{
				line:        modelsLine,
				path:        "config.providers.magpie.models",
				reason:      fmt.Sprintf("duplicate model id %q", duplicateID),
				remediation: "remove or rename one of the duplicate model entries (string models and mapping id share one rule) and rerun",
			})
			return false, fileTransactionEntry{}
		}
		provider := r.buildProvider(existing)
		if duplicateID, duplicate := duplicateModelIDInProvider(provider); duplicate {
			r.warnDSHLayoutRefusal(path, &dshLayoutError{
				line:        modelsLine,
				path:        "config.providers.magpie.models",
				reason:      fmt.Sprintf("duplicate model id %q after merging model metadata", duplicateID),
				remediation: "fix the duplicate model entries or model list response and rerun",
			})
			return false, fileTransactionEntry{}
		}
		plan, layoutErr := locateDSHProviderPlan(lines, span)
		if layoutErr != nil {
			r.warnDSHLayoutRefusal(path, layoutErr)
			return false, fileTransactionEntry{}
		}
		providerConflicted := false
		if !existingBaseMatches(existing, r.cfg.BaseURL) {
			if keys := dshProviderRetainedCredentialKeys(provider, r.cfg.APIKey != ""); len(keys) > 0 {
				r.warnCredentialConflict("DSH provider in "+path, "baseURL", keys)
				providerConflicted = true
			}
		}
		if !providerConflicted && !dshProviderSemanticEqual(existing, provider) {
			updated, ok, updateErr := applyDSHProviderUpdate(lines, plan, span, provider)
			if updateErr != nil {
				r.warnDSHLayoutRefusal(path, &dshLayoutError{
					line:        span.start + 1,
					path:        "config.providers.magpie",
					reason:      updateErr.Error(),
					remediation: "write config.providers.magpie as a block mapping on its own line and rerun",
				})
				return false, fileTransactionEntry{}
			}
			if ok {
				lines = updated
				providerUpdated = true
				expectedProvider = deepCopyValue(provider).(*Map)
			}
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
		providerUpdated = true
		providerCreated = true
		expectedProvider = deepCopyValue(provider).(*Map)
	}

	defaultUpdated := false
	defaultCreated := false
	defaultIndex := -1
	if manageDefault && r.cfg.DefaultModel != "" {
		currentText := joinLines(lines)
		currentData, err := ensurePatchList(currentText)
		if err != nil {
			r.warnf("refusing to write invalid YAML to %s: %v; leaving DSH profile unchanged", path, err)
			r.markDSHFileRefused(path)
			return false, fileTransactionEntry{}
		}
		currentRoot, err := parseYAMLNode(currentText)
		if err != nil {
			r.warnf("cannot parse %s: %v", path, err)
			r.markDSHFileRefused(path)
			return false, fileTransactionEntry{}
		}
		spans := yamlTopLevelEntries(lines, currentRoot)
		for spanIndex, span := range spans {
			if span.hasID && span.id == "agent-default-model" {
				defaultIndex = spanIndex
			}
		}
		if defaultIndex >= 0 {
			span := spans[defaultIndex]
			var entry any
			if span.index < len(currentData) {
				entry = currentData[span.index]
			}
			if entryProviderValue(entry) == Provider {
				if !entryDefaultModelMatches(entry, r.cfg.DefaultModel) {
					updated, ok, updateErr := r.updateAgentDefault(lines, span, r.cfg.DefaultModel)
					if updateErr != nil {
						r.warnDSHLayoutRefusal(path, &dshLayoutError{
							line:        span.start + 1,
							path:        "id=agent-default-model.config.model",
							reason:      updateErr.Error(),
							remediation: "write direct config.model as a plain scalar on its own line and rerun",
						})
						return false, fileTransactionEntry{}
					}
					if ok {
						lines = updated
						defaultUpdated = true
					}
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
			defaultUpdated = true
			defaultCreated = true
		}
	}

	if !providerUpdated && !defaultUpdated {
		return false, fileTransactionEntry{}
	}
	newText := joinLines(lines)
	if _, err := ensurePatchList(newText); err != nil {
		r.warnf("refusing to write invalid YAML to %s: %v; leaving DSH profile unchanged", path, err)
		r.markDSHFileRefused(path)
		return false, fileTransactionEntry{}
	}
	expectedData := buildExpectedDSHProfile(originalData, providerIndex, providerUpdated, providerCreated, expectedProvider, defaultIndex, defaultUpdated, defaultCreated, r.cfg.DefaultModel)
	if err := verifyDSHProfileCandidate(text, newText, expectedData); err != nil {
		r.warnf("refusing to write %s: %v; leaving DSH profile unchanged", path, err)
		r.markDSHFileRefused(path)
		return false, fileTransactionEntry{}
	}
	if _, err := checkSafePath(r.cfg.DshHome, path, controlledPathFile); err != nil {
		r.warnf("refusing to write %s: %v", path, err)
		r.markDSHFileRefused(path)
		return false, fileTransactionEntry{}
	}
	return true, fileTransactionEntry{path: path, text: newText, newMode: 0o644}
}

func applyDSHProviderUpdate(lines []string, plan *dshProviderPlan, entry yamlEntrySpan, provider *Map) ([]string, bool, error) {
	if plan == nil {
		return lines, false, fmt.Errorf("missing validated provider layout")
	}
	if !plan.hasConfig {
		insertAt := yamlMappingChildInsertIndex(lines, plan.entryNode, entry.end, plan.entryIndent)
		if insertAt < 0 {
			insertAt = entry.start + 1
		}
		block := dumpYAMLBlock(orderedMap("config", orderedMap("providers", orderedMap(Provider, provider))), plan.entryIndent)
		return insertLinesAt(lines, insertAt, block), true, nil
	}
	if plan.configEmpty {
		return yamlReplaceKeyLineWithBlock(lines, plan.configSpan.keyLine, plan.configSpan.indent, orderedMap("config", orderedMap("providers", orderedMap(Provider, provider)))), true, nil
	}
	if !plan.hasProviders {
		insertAt := yamlMappingChildInsertIndex(lines, plan.configNode, plan.configSpan.endLine, plan.configChildIndent)
		if insertAt < 0 {
			insertAt = plan.configSpan.keyLine + 1
		}
		block := dumpYAMLBlock(orderedMap("providers", orderedMap(Provider, provider)), plan.configChildIndent)
		return insertLinesAt(lines, insertAt, block), true, nil
	}
	if plan.providersEmpty {
		return yamlReplaceKeyLineWithBlock(lines, plan.providersSpan.keyLine, plan.providersSpan.indent, orderedMap("providers", orderedMap(Provider, provider))), true, nil
	}
	if !plan.hasMagpie {
		insertAt := yamlMappingChildInsertIndex(lines, plan.providersNode, plan.providersSpan.endLine, plan.providersChildIndent)
		if insertAt < 0 {
			insertAt = plan.providersSpan.keyLine + 1
		}
		block := dumpYAMLBlock(orderedMap(Provider, provider), plan.providersChildIndent)
		return insertLinesAt(lines, insertAt, block), true, nil
	}
	if plan.magpieEmpty {
		return yamlReplaceKeyLineWithBlock(lines, plan.magpieSpan.keyLine, plan.magpieSpan.indent, orderedMap(Provider, provider)), true, nil
	}
	if plan.magpieFlow {
		rawTokens := yamlModelRawTokens(plan.magpieNode)
		block := dumpDSHProviderEntry(plan.magpieSpan.indent, provider, rawTokens, plan.magpieComment)
		return replaceLineRange(lines, plan.magpieSpan.keyLine, plan.magpieFlowEnd+1, block), true, nil
	}
	return replaceMagpieBlock(lines, entry, provider)
}

func entryDefaultModelMatches(entry any, model string) bool {
	entryMap, ok := entry.(*Map)
	if !ok {
		return false
	}
	configValue, ok := entryMap.Get("config")
	if !ok {
		return false
	}
	configMap, ok := configValue.(*Map)
	if !ok {
		return false
	}
	value, ok := configMap.Get("model")
	if !ok {
		return false
	}
	text, ok := value.(string)
	return ok && text == model
}

func buildExpectedDSHProfile(originalData []any, providerIndex int, providerUpdated, providerCreated bool, provider *Map, defaultIndex int, defaultUpdated, defaultCreated bool, defaultModel string) []any {
	expected := make([]any, len(originalData))
	for index := range originalData {
		expected[index] = deepCopyValue(originalData[index])
	}
	if providerUpdated && !providerCreated && providerIndex >= 0 && providerIndex < len(expected) {
		if entry, ok := expected[providerIndex].(*Map); ok && provider != nil {
			expected[providerIndex] = expectedDSHProviderEntry(entry, provider)
		}
	}
	if providerCreated && provider != nil {
		expected = append(expected, orderedMap(
			"id", "llm-pi-ai",
			"name", "@deepseek-ai/dsh-llm-pi-ai",
			"config", orderedMap("providers", orderedMap(Provider, deepCopyValue(provider))),
		))
	}
	if defaultUpdated && !defaultCreated && defaultIndex >= 0 && defaultIndex < len(expected) {
		if entry, ok := expected[defaultIndex].(*Map); ok {
			expected[defaultIndex] = expectedDSHDefaultModelEntry(entry, defaultModel)
		}
	}
	if defaultCreated {
		expected = append(expected, orderedMap(
			"id", "agent-default-model",
			"name", "@deepseek-ai/dsh-agent-default-model",
			"config", orderedMap("provider", Provider, "model", defaultModel),
		))
	}
	return expected
}

func verifyDSHProfileCandidate(originalText, newText string, expectedData []any) error {
	candidate, err := ensurePatchList(newText)
	if err != nil {
		return fmt.Errorf("cannot verify rendered DSH profile: %w", err)
	}
	if len(candidate) != len(expectedData) {
		return fmt.Errorf("rendered DSH profile has %d top-level entries, want %d", len(candidate), len(expectedData))
	}
	for index := range expectedData {
		if !yamlValuesEqualSemantic(expectedData[index], candidate[index]) {
			return fmt.Errorf("rendered DSH profile changed content outside the expected managed fields at entry %d", index+1)
		}
	}
	if err := ensureCommentsPreserved(originalText, newText); err != nil {
		return fmt.Errorf("rendered DSH profile changed comments: %w", err)
	}
	return nil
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
	packagePath := filepath.Join(directory, "package.json")
	exists, pathErr := checkSafePath(r.cfg.DshHome, packagePath, controlledPathFile)
	if pathErr != nil || !exists {
		return false
	}
	raw, err := os.ReadFile(packagePath)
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
	if _, err := checkSafePath(r.cfg.DshHome, r.cfg.DshHome, controlledPathDir); err != nil {
		r.warnf("skipping DSH configuration: %v", err)
		return false, nil
	}
	profilesRoot := filepath.Join(r.cfg.DshHome, "profiles")
	directories := make(map[string]string)
	profilesSafe := true
	profilesExists, profilesErr := checkSafePath(r.cfg.DshHome, profilesRoot, controlledPathDir)
	if profilesErr != nil {
		r.warnf("skipping DSH profiles directory %s: %v", profilesRoot, profilesErr)
		profilesSafe = false
	} else if profilesExists {
		entries, readErr := os.ReadDir(profilesRoot)
		if readErr != nil {
			r.warnf("cannot read DSH profiles directory %s: %v", profilesRoot, readErr)
			profilesSafe = false
		} else {
			names := make([]string, 0, len(entries))
			for _, entry := range entries {
				directory := filepath.Join(profilesRoot, entry.Name())
				if entry.Type()&os.ModeSymlink != 0 {
					r.warnf("skipping DSH profile %s: symlink", directory)
					continue
				}
				if !entry.IsDir() {
					continue
				}
				exists, pathErr := checkSafePath(r.cfg.DshHome, directory, controlledPathDir)
				if pathErr != nil {
					r.warnf("skipping DSH profile %s: %v", directory, pathErr)
					continue
				}
				if exists {
					names = append(names, entry.Name())
				}
			}
			sort.Strings(names)
			for _, name := range names {
				directories[name] = filepath.Join(profilesRoot, name)
			}
		}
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

	providerPlans := make(map[string]fileTransactionEntry)
	for _, name := range names {
		directory := directories[name]
		if !r.profileIsEligible(name, directory) {
			continue
		}
		path := filepath.Join(directory, "cordis.patch.yml")
		exists, pathErr := checkSafePath(r.cfg.DshHome, path, controlledPathFile)
		if pathErr != nil {
			r.warnf("skipping DSH profile patch %s: %v", path, pathErr)
			continue
		}
		create := name == "multica" || exists
		if planned, entry := r.updateProfilePatch(path, create, true); planned {
			providerPlans[filepath.Clean(path)] = entry
		}
	}

	globalPatch := filepath.Join(r.cfg.DshHome, "cordis.patch.yml")
	globalExists, globalErr := checkSafePath(r.cfg.DshHome, globalPatch, controlledPathFile)
	if globalErr != nil {
		r.warnf("skipping DSH profile patch %s: %v", globalPatch, globalErr)
	} else if globalExists {
		if planned, entry := r.updateProfilePatch(globalPatch, false, false); planned {
			providerPlans[filepath.Clean(globalPatch)] = entry
		}
	}

	patchFiles := []string{globalPatch}
	scanComplete := true
	mcpProfilesExists, mcpProfilesErr := checkSafePath(r.cfg.DshHome, profilesRoot, controlledPathDir)
	if mcpProfilesErr != nil {
		r.warnf("skipping DSH profiles directory %s: %v", profilesRoot, mcpProfilesErr)
		scanComplete = false
	} else if mcpProfilesExists {
		entries, readErr := os.ReadDir(profilesRoot)
		if readErr != nil {
			r.warnf("cannot read DSH profiles directory %s: %v", profilesRoot, readErr)
			scanComplete = false
		} else {
			profileNames := make([]string, 0, len(entries))
			for _, entry := range entries {
				profileNames = append(profileNames, entry.Name())
			}
			sort.Strings(profileNames)
			for _, name := range profileNames {
				directory := filepath.Join(profilesRoot, name)
				entryInfo, entryErr := os.Lstat(directory)
				if entryErr != nil {
					r.warnf("cannot inspect DSH profile %s: %v", directory, entryErr)
					scanComplete = false
					continue
				}
				if entryInfo.Mode()&os.ModeSymlink != 0 {
					r.warnf("skipping DSH profile %s: symlink", directory)
					scanComplete = false
					continue
				}
				if !entryInfo.IsDir() {
					continue
				}
				exists, pathErr := checkSafePath(r.cfg.DshHome, directory, controlledPathDir)
				if pathErr != nil {
					r.warnf("skipping DSH profile %s: %v", directory, pathErr)
					scanComplete = false
					continue
				}
				if !exists {
					continue
				}
				patch := filepath.Join(directory, "cordis.patch.yml")
				patchExists, patchErr := checkSafePath(r.cfg.DshHome, patch, controlledPathFile)
				if patchErr != nil {
					r.warnf("skipping DSH patch %s: %v", patch, patchErr)
					scanComplete = false
					continue
				}
				if patchExists {
					patchFiles = append(patchFiles, patch)
				}
			}
		}
	}
	if !scanComplete {
		return false, nil
	}

	found := make(map[string]bool)
	prepared := make([]preparedMCPFile, 0, len(patchFiles))
	anyFailed := false
	globalRefused := false
	for _, patch := range patchFiles {
		cleanPath := filepath.Clean(patch)
		if r.isDSHFileRefused(cleanPath) {
			text, readErr := readFileString(cleanPath)
			if readErr != nil {
				anyFailed = true
			} else if _, parseErr := ensurePatchList(text); parseErr != nil {
				anyFailed = true
			} else {
				for _, server := range MCPServers {
					if dshMCPItemPresent(text, server.Name) {
						found[server.Name] = true
					}
				}
			}
			if cleanPath == filepath.Clean(globalPatch) {
				globalRefused = true
			}
			continue
		}
		exists := false
		text := ""
		if planned, ok := providerPlans[cleanPath]; ok {
			text = planned.text
			exists = true
		} else {
			pathExists, pathErr := checkSafePath(r.cfg.DshHome, cleanPath, controlledPathFile)
			if pathErr != nil {
				r.warnf("skipping DSH patch %s: %v", cleanPath, pathErr)
				anyFailed = true
				continue
			}
			if pathExists {
				raw, readErr := readFileString(cleanPath)
				if readErr != nil {
					r.warnf("cannot read %s: %v", cleanPath, readErr)
					anyFailed = true
					continue
				}
				text = raw
				exists = true
			}
		}
		patchFound, file := r.prepareMCPInText(cleanPath, text, exists)
		for name := range patchFound {
			found[name] = true
		}
		if file.failed {
			anyFailed = true
		}
		prepared = append(prepared, file)
	}
	if anyFailed {
		return false, nil
	}

	missing := make([]string, 0)
	for _, server := range MCPServers {
		if !found[server.Name] {
			missing = append(missing, server.Name)
		}
	}
	if len(missing) > 0 && !globalRefused && len(prepared) > 0 && filepath.Clean(prepared[0].path) == filepath.Clean(globalPatch) {
		baseText := prepared[0].text
		if !prepared[0].exists {
			baseText = defaultDSHGlobalHeader()
		}
		newText, err := r.addMissingMCPToText(baseText, missing)
		if err != nil {
			r.warnf("cannot add missing DSH MCP servers to %s: %v", globalPatch, err)
			return false, nil
		}
		prepared[0].text = newText
		prepared[0].changed = true
		prepared[0].exists = true
	}

	final := make(map[string]fileTransactionEntry)
	for cleanPath, entry := range providerPlans {
		final[cleanPath] = fileTransactionEntry{path: entry.path, text: entry.text, newMode: 0o644}
	}
	for _, file := range prepared {
		if !file.changed {
			continue
		}
		cleanPath := filepath.Clean(file.path)
		final[cleanPath] = fileTransactionEntry{path: file.path, text: file.text, newMode: 0o644}
	}
	if len(final) == 0 {
		return false, nil
	}
	paths := make([]string, 0, len(final))
	for path := range final {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	writes := make([]fileTransactionEntry, 0, len(paths))
	for _, path := range paths {
		writes = append(writes, final[path])
	}
	for _, entry := range writes {
		if _, err := checkSafePath(r.cfg.DshHome, entry.path, controlledPathFile); err != nil {
			r.warnf("refusing to write %s: %v", entry.path, err)
			for _, write := range writes {
				r.markDSHFileRefused(write.path)
			}
			return false, nil
		}
	}
	written, err := r.writeFileGroup(writes)
	if err != nil {
		r.warnf("%v", err)
		for _, entry := range writes {
			r.markDSHFileRefused(entry.path)
		}
		return false, nil
	}
	return written, nil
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

type preparedMCPFile struct {
	path    string
	text    string
	changed bool
	failed  bool
	exists  bool
}

func mapMCPMatchesServer(item *Map, server string) bool {
	if item == nil {
		return false
	}
	if id, ok := item.GetString("id"); ok && id == "mcp-"+server {
		return true
	}
	if configValue, ok := item.Get("config"); ok {
		if config, ok := configValue.(*Map); ok {
			if serverName, ok := config.GetString("serverName"); ok && serverName == server {
				return true
			}
		}
	}
	return false
}

func isManagedMCPMap(item *Map) bool {
	for _, server := range MCPServers {
		if mapMCPMatchesServer(item, server.Name) {
			return true
		}
	}
	return false
}

func dshMCPItemPresent(text, server string) bool {
	list, err := ensurePatchList(text)
	if err != nil {
		return false
	}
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
			if item, ok := rawItem.(*Map); ok && mapMCPMatchesServer(item, server) {
				return true
			}
		}
	}
	return false
}

func managedMCPServerName(item *Map) string {
	for _, server := range MCPServers {
		if mapMCPMatchesServer(item, server.Name) {
			return server.Name
		}
	}
	return ""
}

func buildExpectedDSHMCPList(originalData []any, expected map[string]*Map) []any {
	out := make([]any, 0, len(originalData))
	for _, rawEntry := range originalData {
		cloned := deepCopyValue(rawEntry)
		entry, ok := cloned.(*Map)
		if !ok {
			out = append(out, cloned)
			continue
		}
		insertValue, hasInsert := entry.Get("insert")
		if !hasInsert {
			out = append(out, entry)
			continue
		}
		items, ok := insertValue.([]any)
		if !ok {
			out = append(out, entry)
			continue
		}
		newItems := make([]any, 0, len(items))
		for _, rawItem := range items {
			item, ok := rawItem.(*Map)
			if ok {
				if serverName := managedMCPServerName(item); serverName != "" {
					if desired, exists := expected[serverName]; exists && desired != nil {
						newItems = append(newItems, deepCopyValue(desired))
						continue
					}
				}
			}
			newItems = append(newItems, deepCopyValue(rawItem))
		}
		entry.Set("insert", newItems)
		out = append(out, entry)
	}
	return out
}

func verifyDSHMCPCandidateExpected(originalText, newText string, expectedData []any) error {
	candidate, err := ensurePatchList(newText)
	if err != nil {
		return fmt.Errorf("cannot verify rendered DSH MCP file: %w", err)
	}
	if len(candidate) != len(expectedData) {
		return fmt.Errorf("rendered DSH MCP file has %d top-level entries, want %d", len(candidate), len(expectedData))
	}
	for index := range expectedData {
		if !yamlValuesEqualSemantic(expectedData[index], candidate[index]) {
			return fmt.Errorf("rendered DSH MCP file changed content outside the expected managed MCP items at entry %d", index+1)
		}
	}
	if err := ensureCommentsPreserved(originalText, newText); err != nil {
		return fmt.Errorf("rendered DSH MCP file changed comments: %w", err)
	}
	return nil
}

func verifyDSHMCPCandidate(originalText, newText string, expected map[string]*Map) error {
	originalData, err := ensurePatchList(originalText)
	if err != nil {
		return fmt.Errorf("cannot verify original DSH MCP file: %w", err)
	}
	expectedData := buildExpectedDSHMCPList(originalData, expected)
	return verifyDSHMCPCandidateExpected(originalText, newText, expectedData)
}

func managedMCPServerForSpan(span yamlMCPItemSpan) string {
	for _, server := range MCPServers {
		if (span.hasID && span.id == "mcp-"+server.Name) || (span.hasServer && span.serverName == server.Name) {
			return server.Name
		}
	}
	return ""
}

func mcpItemExactEnd(lines []string, span yamlMCPItemSpan) int {
	if span.node != nil && span.node.Kind == yaml.MappingNode && span.node.Style&yaml.FlowStyle != 0 {
		endLine, _, _, _, err := findDSHFlowMappingEnd(lines, span.node.Line-1, span.node.Column-1)
		if err == nil && endLine >= span.start && endLine+1 <= len(lines) {
			return endLine + 1
		}
	}
	last := span.start + 1
	for index := span.start + 1; index < span.end && index < len(lines); index++ {
		line := lines[index]
		if strings.TrimSpace(line) == "" {
			continue
		}
		if leadingIndent(line) <= span.indent {
			break
		}
		last = index + 1
	}
	return last
}

func (r *Renderer) prepareMCPInFile(path string) (map[string]bool, preparedMCPFile) {
	exists, pathErr := checkSafePath(r.cfg.DshHome, path, controlledPathFile)
	if pathErr != nil {
		r.warnf("skipping DSH patch %s: %v", path, pathErr)
		return map[string]bool{}, preparedMCPFile{path: path, failed: true, exists: true}
	}
	if !exists {
		return map[string]bool{}, preparedMCPFile{path: path}
	}
	text, err := readFileString(path)
	if err != nil {
		r.warnf("cannot read %s: %v", path, err)
		return map[string]bool{}, preparedMCPFile{path: path, failed: true, exists: true}
	}
	return r.prepareMCPInText(path, text, true)
}

func (r *Renderer) prepareMCPInText(path, text string, exists bool) (map[string]bool, preparedMCPFile) {
	found := make(map[string]bool)
	file := preparedMCPFile{path: path, text: text, exists: exists}
	if !exists {
		return found, file
	}
	if _, err := ensurePatchList(text); err != nil {
		r.warnf("cannot parse %s: %v", path, err)
		file.failed = true
		return found, file
	}
	root, err := parseYAMLNode(text)
	if err != nil {
		r.warnf("cannot parse %s: %v", path, err)
		file.failed = true
		return found, file
	}
	lines := splitLines(text)
	spans := yamlMCPItemSpans(lines, root)
	changed := false
	failed := false
	expected := make(map[string]*Map)
	for spanIndex := len(spans) - 1; spanIndex >= 0; spanIndex-- {
		span := spans[spanIndex]
		serverName := managedMCPServerForSpan(span)
		if serverName == "" {
			continue
		}
		found[serverName] = true
		if span.node != nil {
			if line, _, reason, anchored := findDSHAnchorOrAlias(span.node, "mcp."+serverName); anchored {
				r.warnf("cannot parse MCP item %s in %s:%d (%s); leaving it unchanged", serverName, path, maxLine(line, span.start+1), reason)
				failed = true
				continue
			}
		}
		existing := parseItemBlock(lines, span.start, span.end, span.indent)
		if existing == nil {
			r.warnf("cannot parse MCP item %s in %s; leaving it unchanged", serverName, path)
			failed = true
			continue
		}
		merged := r.mergeMCPItem(existing, serverName)
		if dshMCPAddressChanged(existing, r.cfg.BaseURL+mcpPath(serverName)) {
			if keys := dshMCPRetainedCredentialKeys(merged, r.cfg.APIKey != ""); len(keys) > 0 {
				r.warnCredentialConflict("DSH MCP item "+serverName+" in "+path, "url", keys)
				expected[serverName] = deepCopyValue(existing).(*Map)
				continue
			}
		}
		if yamlValuesEqualSemantic(existing, merged) {
			expected[serverName] = deepCopyValue(existing).(*Map)
			continue
		}
		patched, itemChanged, supported := patchMCPItemBlock(lines[span.start:span.end], span.indent, existing, merged)
		if supported {
			if itemChanged {
				lines = replaceLineRange(lines, span.start, span.end, patched)
				changed = true
				expected[serverName] = deepCopyValue(merged).(*Map)
			} else {
				expected[serverName] = deepCopyValue(existing).(*Map)
			}
			continue
		}
		if span.node == nil || span.node.Kind != yaml.MappingNode {
			r.warnf("cannot update MCP item %s in %s (unsupported YAML item layout); leaving it unchanged", serverName, path)
			failed = true
			continue
		}
		if span.node.Style&yaml.FlowStyle != 0 {
			endLine, _, internalComments, _, flowErr := findDSHFlowMappingEnd(lines, span.node.Line-1, span.node.Column-1)
			if flowErr != nil {
				r.warnf("cannot update MCP item %s in %s (%v); leaving it unchanged", serverName, path, flowErr)
				failed = true
				continue
			}
			if len(internalComments) > 0 {
				r.warnf("cannot update MCP item %s in %s (inline MCP comments cannot be preserved losslessly); leaving it unchanged", serverName, path)
				failed = true
				continue
			}
			if endLine < span.start || endLine >= len(lines) {
				r.warnf("cannot update MCP item %s in %s (flow item boundary is ambiguous); leaving it unchanged", serverName, path)
				failed = true
				continue
			}
		}
		exactEnd := mcpItemExactEnd(lines, span)
		if exactEnd <= span.start {
			r.warnf("cannot update MCP item %s in %s (cannot locate item boundary); leaving it unchanged", serverName, path)
			failed = true
			continue
		}
		itemLines := lines[span.start:exactEnd]
		rendered := dumpYAMLItems([]any{merged}, span.indent)
		if rendered == nil {
			r.warnf("cannot update MCP item %s in %s (cannot render block item); leaving it unchanged", serverName, path)
			failed = true
			continue
		}
		for _, comment := range yamlCommentTokens(strings.Join(itemLines, "\n")) {
			rendered = append(rendered, strings.Repeat(" ", span.indent)+comment)
		}
		lines = replaceLineRange(lines, span.start, exactEnd, rendered)
		changed = true
		expected[serverName] = deepCopyValue(merged).(*Map)
	}
	if failed {
		file.text = text
		file.failed = true
		file.exists = true
		return found, file
	}
	if !changed {
		file.text = text
		file.exists = true
		return found, file
	}
	newText := joinLines(lines)
	if _, err := ensurePatchList(newText); err != nil {
		r.warnf("refusing to write invalid YAML to %s: %v; leaving it unchanged", path, err)
		file.text = text
		file.failed = true
		file.exists = true
		return found, file
	}
	if err := verifyDSHMCPCandidate(text, newText, expected); err != nil {
		r.warnf("refusing to write %s: %v; leaving it unchanged", path, err)
		file.text = text
		file.failed = true
		file.exists = true
		return found, file
	}
	file.text = newText
	file.changed = true
	file.exists = true
	return found, file
}

func defaultDSHGlobalHeader() string {
	return "# Magpie MCP servers are managed by the container entrypoint\n" +
		"# (runtime-manager render-config). Everything else in this file is preserved.\n"
}

func (r *Renderer) addMissingMCPToText(baseText string, missing []string) (string, error) {
	if len(missing) == 0 {
		return baseText, nil
	}
	if _, err := ensurePatchList(baseText); err != nil {
		return "", err
	}
	root, err := parseYAMLNode(baseText)
	if err != nil {
		return "", err
	}
	lines := splitLines(baseText)
	spans := yamlTopLevelEntries(lines, root)
	if len(spans) == 0 {
		lines = dropEmptyFlowList(lines)
	}
	items := make([]any, 0, len(missing))
	for _, server := range missing {
		items = append(items, r.mcpItem(server))
	}
	insertSpanIndex := -1
	for spanIndex, span := range spans {
		if _, ok := yamlMappingLookup(span.node, "insert"); ok {
			insertSpanIndex = spanIndex
			break
		}
	}
	if insertSpanIndex < 0 {
		if len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) != "" {
			lines = append(lines, "")
		}
		lines = append(lines, "- insert:")
		lines = append(lines, dumpYAMLItems(items, 4)...)
	} else {
		span := spans[insertSpanIndex]
		insertValue, _ := yamlMappingLookup(span.node, "insert")
		if insertValue == nil || insertValue.Kind != yaml.SequenceNode {
			return "", fmt.Errorf("direct insert block is not a YAML list (unsupported layout)")
		}
		if len(insertValue.Content) == 0 {
			if !insertEmptyRe.MatchString(lines[span.start]) {
				return "", fmt.Errorf("cannot append to empty insert block (unsupported layout)")
			}
			block := append([]string{"- insert:"}, dumpYAMLItems(items, 4)...)
			lines = replaceLineRange(lines, span.start, span.start+1, block)
		} else {
			firstStart := yamlSequenceItemStartLine(lines, insertValue.Content[0])
			indent := 4
			if firstStart >= 0 && firstStart < len(lines) {
				indent = leadingIndent(lines[firstStart])
			}
			insertAt := span.end
			if insertAt > len(lines) {
				insertAt = len(lines)
			}
			for insertAt > span.start+1 && strings.TrimSpace(lines[insertAt-1]) == "" {
				insertAt--
			}
			lines = insertLinesAt(lines, insertAt, dumpYAMLItems(items, indent))
		}
	}
	newText := joinLines(lines)
	if _, err := ensurePatchList(newText); err != nil {
		return "", fmt.Errorf("refusing to write invalid YAML: %w", err)
	}
	baseData, err := ensurePatchList(baseText)
	if err != nil {
		return "", fmt.Errorf("cannot verify base DSH MCP file: %w", err)
	}
	expectedData := buildExpectedDSHMCPList(baseData, nil)
	missingItems := make([]any, 0, len(missing))
	for _, server := range missing {
		missingItems = append(missingItems, r.mcpItem(server))
	}
	insertFound := false
	for _, rawEntry := range expectedData {
		entry, ok := rawEntry.(*Map)
		if !ok {
			continue
		}
		insertValue, hasInsert := entry.Get("insert")
		if !hasInsert {
			continue
		}
		insertFound = true
		items, ok := insertValue.([]any)
		if !ok {
			return "", fmt.Errorf("direct insert block is not a YAML list (unsupported layout)")
		}
		entry.Set("insert", append(items, missingItems...))
		break
	}
	if !insertFound {
		expectedData = append(expectedData, orderedMap("insert", missingItems))
	}
	if err := verifyDSHMCPCandidateExpected(baseText, newText, expectedData); err != nil {
		return "", err
	}
	for _, server := range missing {
		if !dshMCPItemPresent(newText, server) {
			return "", fmt.Errorf("generated DSH MCP item %s is missing", server)
		}
	}
	return newText, nil
}
