package render

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"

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
			continue
		}
		_, comment := splitYAMLValueCommentRaw(line)
		if trimmed := strings.TrimSpace(comment); trimmed != "" {
			out = append(out, line[:leadingIndent(line)]+trimmed)
		}
	}
	return out
}

func dropEmptyFlowListLines(doc *dshLineDoc) {
	for index := len(doc.Lines()) - 1; index >= 0; index-- {
		line := doc.Lines()[index]
		if !emptyFlowRe.MatchString(line) {
			continue
		}
		replacement := dropEmptyFlowList([]string{line})
		doc.Replace(index, index+1, replacement)
	}
}

func insertLinesAt(lines []string, at int, block []string) []string {
	out := make([]string, 0, len(lines)+len(block))
	out = append(out, lines[:at]...)
	out = append(out, block...)
	out = append(out, lines[at:]...)
	return out
}

func (r *Renderer) mergeModels(existing any, fetched []Model) []any {
	if !r.modelsFetched {
		// Discovery failed or returned an invalid payload: leave the existing
		// magpie.models list untouched rather than deleting anything.
		if list, ok := existing.([]any); ok {
			out := make([]any, 0, len(list))
			for _, model := range list {
				out = append(out, deepCopyValue(model))
			}
			return out
		}
		return nil
	}
	// Authoritative gateway list: rebuild providers.magpie.models strictly from
	// the latest response (metadata included). No stale fields or custom model
	// entries survive; a legal empty list produces no models key.
	out := make([]any, 0, len(fetched))
	seen := make(map[string]bool, len(fetched))
	for _, meta := range fetched {
		id := strings.TrimSpace(meta.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		entry := NewMap()
		entry.Set("id", id)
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
		out = append(out, entry)
	}
	if r.cfg.DefaultModel != "" {
		for position, raw := range out {
			entry, ok := raw.(*Map)
			if !ok {
				continue
			}
			if id, _ := entry.GetString("id"); id == r.cfg.DefaultModel {
				if position > 0 {
					moved := out[position]
					copy(out[1:position+1], out[0:position])
					out[0] = moved
				}
				break
			}
		}
	}
	return out
}

func (r *Renderer) buildProvider(existing *Map) *Map {
	provider := NewMap()
	if r.cfg.APIKey != "" {
		provider.Set("apiKeyEnv", APIKeyEnv)
	}
	provider.Set("baseURL", r.cfg.BaseURL)
	provider.Set("api", "openai-completions")
	if r.modelsFetched {
		var existingModels any
		if existing != nil {
			existingModels, _ = existing.Get("models")
		}
		models := r.mergeModels(existingModels, r.fetched)
		if len(models) > 0 {
			provider.Set("models", models)
		}
	} else if existing != nil {
		if raw, ok := existing.Get("models"); ok && raw != nil {
			provider.Set("models", deepCopyValue(raw))
		}
	}
	if existing != nil {
		for _, key := range existing.keys {
			if key == "models" {
				continue
			}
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

func replaceMagpieBlock(doc *dshLineDoc, entry yamlEntrySpan, provider *Map) error {
	lines := doc.Lines()
	entryNode, err := yamlBlockMapping(entry.node, "entry")
	if err != nil {
		return err
	}
	entryIndent := yamlMappingChildIndent(entryNode, 0)
	configNode, hasConfig := yamlMappingLookup(entryNode, "config")
	if !hasConfig {
		insertAt := yamlMappingChildInsertIndex(lines, entryNode, entry.end, entryIndent)
		if insertAt < 0 {
			insertAt = entry.start + 1
		}
		block := dumpYAMLBlock(orderedMap("config", orderedMap("providers", orderedMap(Provider, provider))), entryIndent)
		doc.Insert(insertAt, block)
		return nil
	}
	configSpan, ok := yamlMappingKeySpan(lines, entryNode, entry.end, "config")
	if !ok {
		return fmt.Errorf("cannot locate direct config key")
	}
	if (configNode.Kind == yaml.ScalarNode && yamlScalarIsNull(configNode)) || yamlEmptyFlowMapping(configNode) {
		replaceKeyLineWithBlock(doc, configSpan.keyLine, configSpan.indent, orderedMap("config", orderedMap("providers", orderedMap(Provider, provider))))
		return nil
	}
	configNode, err = yamlBlockMapping(configNode, "direct config")
	if err != nil {
		return err
	}
	configChildIndent := yamlMappingChildIndent(configNode, configSpan.indent)
	providersNode, hasProviders := yamlMappingLookup(configNode, "providers")
	if !hasProviders {
		insertAt := yamlMappingChildInsertIndex(lines, configNode, configSpan.endLine, configChildIndent)
		if insertAt < 0 {
			insertAt = configSpan.keyLine + 1
		}
		block := dumpYAMLBlock(orderedMap("providers", orderedMap(Provider, provider)), configChildIndent)
		doc.Insert(insertAt, block)
		return nil
	}
	providersSpan, ok := yamlMappingKeySpan(lines, configNode, configSpan.endLine, "providers")
	if !ok {
		return fmt.Errorf("cannot locate direct providers key")
	}
	if (providersNode.Kind == yaml.ScalarNode && yamlScalarIsNull(providersNode)) || yamlEmptyFlowMapping(providersNode) {
		replaceKeyLineWithBlock(doc, providersSpan.keyLine, providersSpan.indent, orderedMap("providers", orderedMap(Provider, provider)))
		return nil
	}
	providersNode, err = yamlBlockMapping(providersNode, "direct providers")
	if err != nil {
		return err
	}
	providerChildIndent := yamlMappingChildIndent(providersNode, providersSpan.indent)
	magpieNode, hasMagpie := yamlMappingLookup(providersNode, Provider)
	if !hasMagpie {
		insertAt := yamlMappingChildInsertIndex(lines, providersNode, providersSpan.endLine, providerChildIndent)
		if insertAt < 0 {
			insertAt = providersSpan.keyLine + 1
		}
		block := dumpYAMLBlock(orderedMap(Provider, provider), providerChildIndent)
		doc.Insert(insertAt, block)
		return nil
	}
	magpieSpan, ok := yamlMappingKeySpan(lines, providersNode, providersSpan.endLine, Provider)
	if !ok {
		return fmt.Errorf("cannot locate direct %s provider key", Provider)
	}
	if (magpieNode.Kind == yaml.ScalarNode && yamlScalarIsNull(magpieNode)) || yamlEmptyFlowMapping(magpieNode) {
		replaceKeyLineWithBlock(doc, magpieSpan.keyLine, magpieSpan.indent, orderedMap(Provider, provider))
		return nil
	}
	if magpieNode.Kind == yaml.MappingNode && magpieNode.Style&yaml.FlowStyle != 0 {
		return fmt.Errorf("direct %s provider uses an inline mapping (unsupported layout)", Provider)
	}
	if magpieNode.Kind != yaml.MappingNode {
		return fmt.Errorf("direct %s provider is not a mapping (unsupported layout)", Provider)
	}
	magpieEnd := blockEnd(lines, magpieSpan.keyLine, providersSpan.endLine, magpieSpan.indent)
	bodyStart := magpieSpan.keyLine + 1
	bodyEnd := magpieEnd
	for bodyEnd > bodyStart && strings.TrimSpace(lines[bodyEnd-1]) == "" {
		bodyEnd--
	}
	fieldIndent := yamlMappingChildIndent(magpieNode, magpieSpan.indent)
	body := append([]string(nil), lines[bodyStart:bodyEnd]...)
	patched, err := patchProviderBody(body, fieldIndent, provider)
	if err != nil {
		return err
	}
	doc.Replace(bodyStart, bodyEnd, patched)
	return nil
}

func applyDSHDefaultUpdate(doc *dshLineDoc, plan *dshDefaultPlan, model string) bool {
	if model == "" || plan == nil || plan.configNode == nil {
		return false
	}
	lines := doc.Lines()
	if plan.hasModel {
		info, ok := parseYAMLLine(lines[plan.modelSpan.keyLine])
		if !ok {
			return false
		}
		doc.Replace(plan.modelSpan.keyLine, plan.modelSpan.keyLine+1, []string{info.render(formatYAMLValue(model))})
		return true
	}
	insertAt := yamlMappingChildInsertIndex(lines, plan.configNode, plan.configSpan.endLine, plan.configChildIndent)
	if insertAt < 0 {
		insertAt = plan.configSpan.keyLine + 1
	}
	line := strings.Repeat(" ", plan.configChildIndent) + "model: " + formatYAMLValue(model)
	doc.Insert(insertAt, []string{line})
	return true
}

func applyDSHDefaultSwitch(doc *dshLineDoc, plan *dshDefaultPlan, entry any, model string) bool {
	if plan == nil || plan.configNode == nil {
		return false
	}
	if !applyDSHDefaultUpdate(doc, plan, model) {
		return false
	}
	entryMap, ok := entry.(*Map)
	if !ok {
		return true
	}
	configValue, _ := entryMap.Get("config")
	configMap, _ := configValue.(*Map)
	if configMap != nil {
		if current, _ := configMap.GetString("provider"); current == Provider {
			return true
		}
	}
	lines := doc.Lines()
	if _, hasProvider := yamlMappingLookup(plan.configNode, "provider"); hasProvider {
		if span, ok := yamlMappingKeySpan(lines, plan.configNode, plan.configSpan.endLine, "provider"); ok {
			if info, ok := parseYAMLLine(lines[span.keyLine]); ok {
				doc.Replace(span.keyLine, span.keyLine+1, []string{info.render(formatYAMLValue(Provider))})
			}
		}
		return true
	}
	insertAt := yamlMappingChildInsertIndex(lines, plan.configNode, plan.configSpan.endLine, plan.configChildIndent)
	if insertAt < 0 {
		insertAt = plan.configSpan.keyLine + 1
	}
	doc.Insert(insertAt, []string{strings.Repeat(" ", plan.configChildIndent) + "provider: " + formatYAMLValue(Provider)})
	return true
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

func (r *Renderer) hasDSHRefusal() bool {
	return len(r.dshRefusedFiles) > 0
}

type dshWriteLocation struct {
	line int
	path string
}

type dshWritePlan struct {
	entry    fileTransactionEntry
	location dshWriteLocation
}

func pickDSHWriteLocation(current, candidate dshWriteLocation) dshWriteLocation {
	if current.line <= 0 {
		return candidate
	}
	if candidate.line <= 0 {
		return current
	}
	if candidate.line < current.line {
		return candidate
	}
	return current
}

func dshAppendedBlockStartLine(lines []string) int {
	line := len(lines) + 1
	if len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) != "" {
		line++
	}
	return line
}

func dshProviderWriteLocation(lines []string, span yamlEntrySpan, plan *dshProviderPlan) dshWriteLocation {
	line := span.start + 1
	if plan != nil && plan.hasMagpie {
		line = plan.magpieSpan.keyLine + 1
		if baseURLSpan, ok := yamlMappingKeySpan(lines, plan.magpieNode, plan.magpieSpan.endLine, "baseURL"); ok {
			line = baseURLSpan.keyLine + 1
		}
	}
	return dshWriteLocation{
		line: line,
		path: fmt.Sprintf("[%d].config.providers.magpie.baseURL", span.index),
	}
}

func dshDefaultWriteLocation(span yamlEntrySpan, plan *dshDefaultPlan) dshWriteLocation {
	line := span.start + 1
	if plan != nil && plan.hasModel {
		line = plan.modelSpan.keyLine + 1
	} else if plan != nil && plan.configNode != nil {
		line = plan.configSpan.keyLine + 1
	}
	return dshWriteLocation{
		line: line,
		path: fmt.Sprintf("[%d].config.model", span.index),
	}
}

func dshMCPItemWriteLocation(plan *dshMCPItemPlan, serverName string) dshWriteLocation {
	line := plan.span.start + 1
	if configNode, ok := yamlMappingLookup(plan.span.node, "config"); ok {
		if urlLine := yamlMappingKeyNodeLine(configNode, "url"); urlLine > 0 {
			line = urlLine
		}
	}
	return dshWriteLocation{
		line: line,
		path: "insert[id=mcp-" + serverName + "].config.url",
	}
}

func dshMissingWriteLocation(line int, server string) dshWriteLocation {
	if line <= 0 {
		line = 1
	}
	return dshWriteLocation{line: line, path: "insert[id=mcp-" + server + "]"}
}

const (
	dshWriteRefusalRemediation = "make the DSH file and its parent directory writable (remount read-write if it is a read-only mount) and rerun"
	dshDiskFullRemediation     = "free disk space and rerun"
)

func checkDSHWritePreflight(path string) error {
	info, err := os.Lstat(path)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("refusing to write non-regular DSH target %s", path)
		}
		file, openErr := os.OpenFile(path, os.O_WRONLY, 0)
		if openErr != nil {
			return openErr
		}
		if closeErr := file.Close(); closeErr != nil {
			return closeErr
		}
	case os.IsNotExist(err):
	default:
		return err
	}
	dir := filepath.Dir(path)
	for {
		info, statErr := os.Lstat(dir)
		if statErr == nil {
			if !info.IsDir() {
				return fmt.Errorf("%s is not a directory", dir)
			}
			if err := syscall.Access(dir, 2); err != nil {
				return fmt.Errorf("directory %s is not writable: %w", dir, err)
			}
			return nil
		}
		if !os.IsNotExist(statErr) {
			return statErr
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return statErr
		}
		dir = parent
	}
}

func (r *Renderer) warnDSHWriteRefusal(path string, location dshWriteLocation, cause error) {
	r.warnDSHWriteFailure(path, location, cause, fileGroupRollback{})
}

func (r *Renderer) warnDSHWriteFailure(path string, location dshWriteLocation, cause error, rollback fileGroupRollback) {
	line := location.line
	if line <= 0 {
		line = 1
	}
	keyPath := location.path
	if keyPath == "" {
		keyPath = "insert[id=mcp-" + MCPServers[0].Name + "]"
	}
	rawReason := strings.TrimSpace(cause.Error())
	reason := rawReason
	if prefix := "cannot write " + path + ": "; strings.HasPrefix(reason, prefix) {
		reason = strings.TrimPrefix(reason, prefix)
	}
	if reason == "" {
		reason = "write failed"
	}
	remediation := dshWriteRefusalRemediation
	if dshWriteCauseIsDiskFull(cause) {
		remediation = dshDiskFullRemediation
	}
	outcome := "leaving DSH profile unchanged"
	if rollback.attempted && len(rollback.failures) > 0 {
		details := make([]string, 0, len(rollback.failures))
		unrecovered := make([]string, 0, len(rollback.failures))
		for _, failure := range rollback.failures {
			details = append(details, fmt.Sprintf("%s: %v", failure.path, failure.err))
			unrecovered = append(unrecovered, failure.path)
		}
		outcome = "rollback incomplete; rollback failed for " + strings.Join(details, "; ") +
			"; not restored: " + strings.Join(unrecovered, ", ")
	} else if rollback.attempted {
		outcome = "rolled back previously written files (content restored, mtime not restored)"
	}
	message := sprintf("refusing %s:%d: key %s: %s; %s; %s",
		path, line, keyPath, reason, remediation, outcome)
	r.recordRefusal(classifyWriteCause(cause), path, message)
	r.warnf("%s", message)
	r.markDSHFileRefused(path)
}

func dshWriteCauseIsDiskFull(cause error) bool {
	return errors.Is(cause, syscall.ENOSPC)
}

func dshWriteLocationForPath(plans []dshWritePlan, path string) (string, dshWriteLocation) {
	cleanPath := filepath.Clean(path)
	for _, plan := range plans {
		if filepath.Clean(plan.entry.path) == cleanPath {
			return plan.entry.path, plan.location
		}
	}
	if len(plans) > 0 {
		return plans[0].entry.path, plans[0].location
	}
	return path, dshWriteLocation{line: 1, path: "insert[id=mcp-" + MCPServers[0].Name + "]"}
}

func dshWriteFailure(plans []dshWritePlan, err error) (string, dshWriteLocation, error, fileGroupRollback) {
	var writeErr *fileGroupWriteError
	if !errors.As(err, &writeErr) {
		return "", dshWriteLocation{}, err, fileGroupRollback{}
	}
	path, location := dshWriteLocationForPath(plans, writeErr.failedPath)
	return path, location, writeErr.cause, writeErr.rollback
}

func (r *Renderer) updateProfilePatch(path string, create, manageDefault bool, scope dshFileManagedScope) (bool, fileTransactionEntry, dshWriteLocation) {
	exists, pathErr := checkSafePath(r.cfg.DshHome, path, controlledPathFile)
	if pathErr != nil {
		r.warnRefusal(classifySafePathError(pathErr), path, "skipping DSH profile patch %s: %v", path, pathErr)
		return false, fileTransactionEntry{}, dshWriteLocation{}
	}
	text := ""
	if exists {
		raw, err := readFileString(path)
		if err != nil {
			r.warnRefusal(RefusalUnwritable, path, "cannot read %s: %v", path, err)
			return false, fileTransactionEntry{}, dshWriteLocation{}
		}
		text = raw
	} else if !create {
		return false, fileTransactionEntry{}, dshWriteLocation{}
	}
	refuse := func(failure *dshLayoutError) (bool, fileTransactionEntry, dshWriteLocation) {
		r.warnDSHLayoutRefusal(path, failure)
		return false, fileTransactionEntry{}, dshWriteLocation{}
	}
	if failure := dshMultipleDocumentFailure(text); failure != nil {
		return refuse(failure)
	}

	originalData, parseErr := ensurePatchList(text)
	if parseErr != nil {
		if failure := dshPatchRootFailure(text); failure != nil {
			return refuse(failure)
		}
		if failure := dshDuplicateMappingKeyFailure(text); failure != nil {
			return refuse(failure)
		}
		if failure := dshNonScalarJSFailure(text); failure != nil {
			return refuse(failure)
		}
		r.warnRefusal(RefusalParse, path, "refusing %s: cannot parse YAML: %v; fix the YAML syntax and rerun; leaving DSH profile unchanged", path, parseErr)
		r.markDSHFileRefused(path)
		return false, fileTransactionEntry{}, dshWriteLocation{}
	}
	root, nodeErr := parseYAMLNode(text)
	if nodeErr != nil {
		r.warnRefusal(RefusalParse, path, "refusing %s: cannot parse YAML: %v; fix the YAML syntax and rerun; leaving DSH profile unchanged", path, nodeErr)
		r.markDSHFileRefused(path)
		return false, fileTransactionEntry{}, dshWriteLocation{}
	}
	doc := newDSHLineDoc(text)
	lines := doc.Lines()
	if failure := validateDSHPatchStructure(lines, root); failure != nil {
		return refuse(failure)
	}
	if failure := validateDSHManagedOwnership(lines, root, scope); failure != nil {
		return refuse(failure)
	}
	if failure := validateDSHManagedPluginNames(lines, root); failure != nil {
		return refuse(failure)
	}
	if failure := validateDSHDefaultModelTypes(lines, root, scope); failure != nil {
		return refuse(failure)
	}
	if failure := validateDSHMCPItemTypesAll(lines, root); failure != nil {
		return refuse(failure)
	}
	if failure := validateDSHUnknownTagsAll(lines, root); failure != nil {
		return refuse(failure)
	}
	spans := yamlTopLevelEntries(lines, root)
	if len(spans) == 0 {
		dropEmptyFlowListLines(doc)
		lines = doc.Lines()
	}

	var providerSpans []yamlEntrySpan
	var defaultSpans []yamlEntrySpan
	for _, span := range spans {
		if span.hasID && span.id == "llm-pi-ai" {
			providerSpans = append(providerSpans, span)
		}
		if span.hasID && span.id == "agent-default-model" {
			defaultSpans = append(defaultSpans, span)
		}
	}
	if len(providerSpans) > 1 {
		return refuse(&dshLayoutError{
			line:        providerSpans[1].start + 1,
			path:        "id=llm-pi-ai",
			reason:      fmt.Sprintf("duplicate managed entry id %q (%d entries)", "llm-pi-ai", len(providerSpans)),
			remediation: "keep a single direct llm-pi-ai entry and rerun",
		})
	}
	if manageDefault && len(defaultSpans) > 1 {
		return refuse(&dshLayoutError{
			line:        defaultSpans[1].start + 1,
			path:        "id=agent-default-model",
			reason:      fmt.Sprintf("duplicate managed entry id %q (%d entries)", "agent-default-model", len(defaultSpans)),
			remediation: "keep a single direct agent-default-model entry and rerun",
		})
	}

	providerIndex := -1
	providerExists := len(providerSpans) > 0
	var providerSpan yamlEntrySpan
	var existingProvider *Map
	var providerPlan *dshProviderPlan
	var providerDesired *Map
	if providerExists {
		providerSpan = providerSpans[0]
		providerIndex = providerSpan.index
		var entry any
		if providerSpan.index < len(originalData) {
			entry = originalData[providerSpan.index]
		}
		existingProvider = providerMapFromEntry(entry)
		modelsLine := dshProviderModelsLine(lines, providerSpan)
		plan, layoutErr := locateDSHProviderPlan(lines, providerSpan)
		if layoutErr != nil {
			return refuse(layoutErr)
		}
		providerPlan = plan
		if duplicateID, duplicate := duplicateModelIDInProvider(existingProvider); duplicate {
			return refuse(&dshLayoutError{
				line:        modelsLine,
				path:        "config.providers.magpie.models",
				reason:      fmt.Sprintf("duplicate model id %q", duplicateID),
				remediation: "remove or rename one of the duplicate model entries (string models and mapping id share one rule) and rerun",
			})
		}
		providerDesired = r.buildProvider(existingProvider)
		if duplicateID, duplicate := duplicateModelIDInProvider(providerDesired); duplicate {
			path := "config.providers.magpie.models"
			firstIndex, secondIndex := 0, 0
			if modelsValue, ok := providerDesired.Get("models"); ok {
				if _, first, second, detailed := duplicateModelIDDetails(modelsValue); detailed {
					firstIndex, secondIndex = first, second
					path = fmt.Sprintf("config.providers.magpie.models[%d]", second)
				}
			}
			return refuse(&dshLayoutError{
				line:        modelsLine,
				path:        path,
				reason:      fmt.Sprintf("duplicate model id %q at indices %d and %d after merging model metadata", duplicateID, firstIndex, secondIndex),
				remediation: "remove or rename one of the duplicate model entries (string models and mapping id share one rule) and fix the model list and rerun",
			})
		}
	} else if create {
		providerDesired = r.buildProvider(nil)
	}

	defaultExists := len(defaultSpans) > 0
	defaultIndex := -1
	if defaultExists {
		defaultIndex = defaultSpans[0].index
	}
	var defaultPlan *dshDefaultPlan
	if manageDefault && r.cfg.DefaultModel != "" && defaultExists {
		span := defaultSpans[0]
		var entry any
		if span.index < len(originalData) {
			entry = originalData[span.index]
		}
		if entryProviderValue(entry) == Provider || r.forceDefaultModel {
			plan, layoutErr := locateDSHDefaultPlan(lines, span)
			if layoutErr != nil {
				return refuse(layoutErr)
			}
			defaultPlan = plan
		}
	}

	var defaultLoc dshWriteLocation
	if defaultExists {
		defaultLoc = dshDefaultWriteLocation(defaultSpans[0], defaultPlan)
	}
	var providerLoc dshWriteLocation
	providerUpdated := false
	providerCreated := false
	var expectedProvider *Map
	if providerDesired != nil {
		if providerExists {
			providerConflicted := false
			if !existingBaseMatches(existingProvider, r.cfg.BaseURL) {
				if keys := dshProviderRetainedCredentialKeys(providerDesired, r.cfg.APIKey != ""); len(keys) > 0 {
					r.warnCredentialConflictAt(path, "DSH provider in "+path, "baseURL", keys)
					providerConflicted = true
				}
			}
			if !providerConflicted && !dshProviderSemanticEqual(existingProvider, providerDesired) {
				providerLoc = dshProviderWriteLocation(lines, providerSpan, providerPlan)
				if updateErr := applyDSHProviderUpdate(doc, providerPlan, providerSpan, providerDesired); updateErr != nil {
					return refuse(&dshLayoutError{
						line:        providerSpan.start + 1,
						path:        "config.providers.magpie",
						reason:      updateErr.Error(),
						remediation: "write config.providers.magpie as a block mapping on its own line and rerun",
					})
				}
				providerUpdated = true
				expectedProvider = deepCopyValue(providerDesired).(*Map)
			}
		} else if create {
			newLines := dumpYAMLItems([]any{
				orderedMap(
					"id", "llm-pi-ai",
					"name", "@deepseek-ai/dsh-llm-pi-ai",
					"config", orderedMap("providers", orderedMap(Provider, providerDesired)),
				),
			}, 0)
			providerEntryLine := dshAppendedBlockStartLine(doc.Lines())
			doc.AppendSeparatedBlock(newLines)
			providerLoc = dshWriteLocation{
				line: providerEntryLine,
				path: fmt.Sprintf("[%d].config.providers.magpie.baseURL", len(originalData)),
			}
			providerUpdated = true
			providerCreated = true
			expectedProvider = deepCopyValue(providerDesired).(*Map)
		}
	}

	defaultUpdated := false
	defaultCreated := false
	if manageDefault && r.cfg.DefaultModel != "" {
		if defaultExists {
			currentText := doc.Text()
			currentData, err := ensurePatchList(currentText)
			if err != nil {
				r.warnRefusal(RefusalUnsafeEdit, path, "refusing to write invalid YAML to %s: %v; leaving DSH profile unchanged", path, err)
				r.markDSHFileRefused(path)
				return false, fileTransactionEntry{}, dshWriteLocation{}
			}
			currentRoot, err := parseYAMLNode(currentText)
			if err != nil {
				r.warnRefusal(RefusalParse, path, "cannot parse %s: %v", path, err)
				r.markDSHFileRefused(path)
				return false, fileTransactionEntry{}, dshWriteLocation{}
			}
			currentSpans := yamlTopLevelEntries(doc.Lines(), currentRoot)
			var span yamlEntrySpan
			foundDefault := false
			for _, candidate := range currentSpans {
				if candidate.hasID && candidate.id == "agent-default-model" {
					span = candidate
					foundDefault = true
					break
				}
			}
			if foundDefault {
				var entry any
				if span.index < len(currentData) {
					entry = currentData[span.index]
				}
				if (entryProviderValue(entry) == Provider || r.forceDefaultModel) && !entryDefaultModelMatches(entry, r.cfg.DefaultModel) {
					plan, layoutErr := locateDSHDefaultPlan(doc.Lines(), span)
					if layoutErr != nil {
						return refuse(layoutErr)
					}
					if r.forceDefaultModel && entryProviderValue(entry) != Provider {
						if applyDSHDefaultSwitch(doc, plan, entry, r.cfg.DefaultModel) {
							defaultUpdated = true
						}
					} else if applyDSHDefaultUpdate(doc, plan, r.cfg.DefaultModel) {
						defaultUpdated = true
					}
				}
			}
		} else {
			newLines := dumpYAMLItems([]any{
				orderedMap(
					"id", "agent-default-model",
					"name", "@deepseek-ai/dsh-agent-default-model",
					"config", orderedMap("provider", Provider, "model", r.cfg.DefaultModel),
				),
			}, 0)
			defaultEntryLine := dshAppendedBlockStartLine(doc.Lines())
			doc.AppendSeparatedBlock(newLines)
			defaultTopIndex := len(originalData)
			if providerCreated {
				defaultTopIndex++
			}
			defaultLoc = dshWriteLocation{
				line: defaultEntryLine,
				path: fmt.Sprintf("[%d].config.model", defaultTopIndex),
			}
			defaultUpdated = true
			defaultCreated = true
		}
	}

	if !providerUpdated && !defaultUpdated {
		return false, fileTransactionEntry{}, dshWriteLocation{}
	}
	newText := doc.Text()
	if _, err := ensurePatchList(newText); err != nil {
		r.warnRefusal(RefusalUnsafeEdit, path, "refusing to write invalid YAML to %s: %v; leaving DSH profile unchanged", path, err)
		r.markDSHFileRefused(path)
		return false, fileTransactionEntry{}, dshWriteLocation{}
	}
	defaultProvider := ""
	if r.forceDefaultModel && defaultUpdated && !defaultCreated {
		defaultProvider = Provider
	}
	expectedData := buildExpectedDSHProfile(originalData, providerIndex, providerUpdated, providerCreated, expectedProvider, defaultIndex, defaultUpdated, defaultCreated, r.cfg.DefaultModel, defaultProvider)
	if err := verifyDSHProfileCandidate(text, newText, expectedData); err != nil {
		r.warnRefusal(RefusalUnsafeEdit, path, "refusing to write %s: %v; leaving DSH profile unchanged", path, err)
		r.markDSHFileRefused(path)
		return false, fileTransactionEntry{}, dshWriteLocation{}
	}
	if _, err := checkSafePath(r.cfg.DshHome, path, controlledPathFile); err != nil {
		r.warnRefusal(classifySafePathError(err), path, "refusing to write %s: %v", path, err)
		r.markDSHFileRefused(path)
		return false, fileTransactionEntry{}, dshWriteLocation{}
	}
	location := dshWriteLocation{}
	if providerUpdated {
		location = pickDSHWriteLocation(location, providerLoc)
	}
	if defaultUpdated {
		location = pickDSHWriteLocation(location, defaultLoc)
	}
	return true, fileTransactionEntry{path: path, text: newText, newMode: 0o644}, location
}

func applyDSHProviderUpdate(doc *dshLineDoc, plan *dshProviderPlan, entry yamlEntrySpan, provider *Map) error {
	if plan == nil {
		return fmt.Errorf("missing validated provider layout")
	}
	lines := doc.Lines()
	if !plan.hasConfig {
		insertAt := yamlMappingChildInsertIndex(lines, plan.entryNode, entry.end, plan.entryIndent)
		if insertAt < 0 {
			insertAt = entry.start + 1
		}
		block := dumpYAMLBlock(orderedMap("config", orderedMap("providers", orderedMap(Provider, provider))), plan.entryIndent)
		doc.Insert(insertAt, block)
		return nil
	}
	if plan.configEmpty {
		replaceKeyLineWithBlock(doc, plan.configSpan.keyLine, plan.configSpan.indent, orderedMap("config", orderedMap("providers", orderedMap(Provider, provider))))
		return nil
	}
	if !plan.hasProviders {
		insertAt := yamlMappingChildInsertIndex(lines, plan.configNode, plan.configSpan.endLine, plan.configChildIndent)
		if insertAt < 0 {
			insertAt = plan.configSpan.keyLine + 1
		}
		block := dumpYAMLBlock(orderedMap("providers", orderedMap(Provider, provider)), plan.configChildIndent)
		doc.Insert(insertAt, block)
		return nil
	}
	if plan.providersEmpty {
		replaceKeyLineWithBlock(doc, plan.providersSpan.keyLine, plan.providersSpan.indent, orderedMap("providers", orderedMap(Provider, provider)))
		return nil
	}
	if !plan.hasMagpie {
		insertAt := yamlMappingChildInsertIndex(lines, plan.providersNode, plan.providersSpan.endLine, plan.providersChildIndent)
		if insertAt < 0 {
			insertAt = plan.providersSpan.keyLine + 1
		}
		block := dumpYAMLBlock(orderedMap(Provider, provider), plan.providersChildIndent)
		doc.Insert(insertAt, block)
		return nil
	}
	if plan.magpieEmpty {
		replaceKeyLineWithBlock(doc, plan.magpieSpan.keyLine, plan.magpieSpan.indent, orderedMap(Provider, provider))
		return nil
	}
	if plan.magpieFlow {
		rawTokens := yamlModelRawTokens(plan.magpieNode)
		block := dumpDSHProviderEntry(plan.magpieSpan.indent, provider, rawTokens, plan.magpieComment)
		doc.Replace(plan.magpieSpan.keyLine, plan.magpieFlowEnd+1, block)
		return nil
	}
	return replaceMagpieBlock(doc, entry, provider)
}

func replaceKeyLineWithBlock(doc *dshLineDoc, keyLine, indent int, mapping *Map) {
	lines := doc.Lines()
	block := dumpYAMLBlock(mapping, indent)
	if len(block) == 0 {
		return
	}
	if info, ok := parseYAMLLine(lines[keyLine]); ok && info.comment != "" {
		block[0] = strings.TrimRight(block[0], " ") + " " + info.comment
	}
	doc.Replace(keyLine, keyLine+1, block)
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

func buildExpectedDSHProfile(originalData []any, providerIndex int, providerUpdated, providerCreated bool, provider *Map, defaultIndex int, defaultUpdated, defaultCreated bool, defaultModel, defaultProvider string) []any {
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
			expected[defaultIndex] = expectedDSHDefaultModelEntry(entry, defaultModel, defaultProvider)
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

func (r *Renderer) profileFileManagedScope(name, directory string) dshFileManagedScope {
	eligible := r.profileIsEligible(name, directory)
	return dshFileManagedScope{
		providerManaged:     eligible,
		defaultModelManaged: eligible && r.cfg.DefaultModel != "",
	}
}

func dshGlobalFileManagedScope(exists bool) dshFileManagedScope {
	return dshFileManagedScope{providerManaged: exists}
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
		r.warnRefusal(classifySafePathError(err), "", "skipping DSH configuration: %v", err)
		return false, nil
	}
	profilesRoot := filepath.Join(r.cfg.DshHome, "profiles")
	directories := make(map[string]string)
	symlinkedProfileNames := make(map[string]bool)
	skippedProfileSymlinks := make(map[string]bool)
	skippedProfileSymlink := false
	warnSkippedProfile := func(directory string) {
		clean := filepath.Clean(directory)
		if skippedProfileSymlinks[clean] {
			return
		}
		skippedProfileSymlinks[clean] = true
		r.warnRefusal(RefusalPath, directory, "跳过 DSH profile %s（skipping DSH profile: symlink）：该目录是符号链接。其他安全候选照常校验与渲染，本轮暂停向全局补丁补齐 MCP 缺项。请改用容器内可见的真实目录或移除该链接后重试。", directory)
	}
	profilesSafe := true
	profilesExists, profilesErr := checkSafePath(r.cfg.DshHome, profilesRoot, controlledPathDir)
	if profilesErr != nil {
		r.warnRefusal(classifySafePathError(profilesErr), profilesRoot, "skipping DSH profiles directory %s: %v", profilesRoot, profilesErr)
		profilesSafe = false
	} else if profilesExists {
		entries, readErr := os.ReadDir(profilesRoot)
		if readErr != nil {
			r.warnRefusal(RefusalUnwritable, profilesRoot, "cannot read DSH profiles directory %s: %v", profilesRoot, readErr)
			profilesSafe = false
		} else {
			names := make([]string, 0, len(entries))
			for _, entry := range entries {
				directory := filepath.Join(profilesRoot, entry.Name())
				if entry.Type()&os.ModeSymlink != 0 {
					warnSkippedProfile(directory)
					symlinkedProfileNames[entry.Name()] = true
					skippedProfileSymlink = true
					continue
				}
				if !entry.IsDir() {
					continue
				}
				exists, pathErr := checkSafePath(r.cfg.DshHome, directory, controlledPathDir)
				if pathErr != nil {
					r.warnRefusal(classifySafePathError(pathErr), directory, "skipping DSH profile %s: %v", directory, pathErr)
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
		if _, ok := directories["multica"]; !ok && !symlinkedProfileNames["multica"] {
			directories["multica"] = filepath.Join(profilesRoot, "multica")
		}
	}

	names := make([]string, 0, len(directories))
	for name := range directories {
		names = append(names, name)
	}
	sort.Strings(names)

	fileScopes := make(map[string]dshFileManagedScope, len(names)+1)
	for _, name := range names {
		path := filepath.Join(directories[name], "cordis.patch.yml")
		fileScopes[filepath.Clean(path)] = r.profileFileManagedScope(name, directories[name])
	}
	globalPatch := filepath.Join(r.cfg.DshHome, "cordis.patch.yml")
	globalExists, globalErr := checkSafePath(r.cfg.DshHome, globalPatch, controlledPathFile)
	fileScopes[filepath.Clean(globalPatch)] = dshGlobalFileManagedScope(globalErr == nil && globalExists)

	providerPlans := make(map[string]fileTransactionEntry)
	providerLocations := make(map[string]dshWriteLocation)
	if r.selection.Models {
		for _, name := range names {
			directory := directories[name]
			path := filepath.Join(directory, "cordis.patch.yml")
			cleanPath := filepath.Clean(path)
			scope := fileScopes[cleanPath]
			if !scope.providerManaged {
				continue
			}
			exists, pathErr := checkSafePath(r.cfg.DshHome, path, controlledPathFile)
			if pathErr != nil {
				r.warnRefusal(classifySafePathError(pathErr), path, "skipping DSH profile patch %s: %v", path, pathErr)
				continue
			}
			create := name == "multica" || exists
			if planned, entry, location := r.updateProfilePatch(path, create, true, scope); planned {
				providerPlans[cleanPath] = entry
				providerLocations[cleanPath] = location
			}
			if r.hasDSHRefusal() {
				return false, nil
			}
		}

		if globalErr != nil {
			r.warnRefusal(classifySafePathError(globalErr), globalPatch, "skipping DSH profile patch %s: %v", globalPatch, globalErr)
		} else if globalExists {
			cleanGlobal := filepath.Clean(globalPatch)
			if planned, entry, location := r.updateProfilePatch(globalPatch, false, false, fileScopes[cleanGlobal]); planned {
				providerPlans[cleanGlobal] = entry
				providerLocations[cleanGlobal] = location
			}
			if r.hasDSHRefusal() {
				return false, nil
			}
		}
	}

	prepared := make([]preparedMCPFile, 0)
	if r.selection.MCP {
		patchFiles := []string{globalPatch}
		scanComplete := true
		mcpProfilesExists, mcpProfilesErr := checkSafePath(r.cfg.DshHome, profilesRoot, controlledPathDir)
		if mcpProfilesErr != nil {
			r.warnRefusal(classifySafePathError(mcpProfilesErr), profilesRoot, "skipping DSH profiles directory %s: %v", profilesRoot, mcpProfilesErr)
			scanComplete = false
		} else if mcpProfilesExists {
			entries, readErr := os.ReadDir(profilesRoot)
			if readErr != nil {
				r.warnRefusal(RefusalUnwritable, profilesRoot, "cannot read DSH profiles directory %s: %v", profilesRoot, readErr)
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
						r.warnRefusal(RefusalUnwritable, directory, "cannot inspect DSH profile %s: %v", directory, entryErr)
						scanComplete = false
						continue
					}
					if entryInfo.Mode()&os.ModeSymlink != 0 {
						warnSkippedProfile(directory)
						skippedProfileSymlink = true
						continue
					}
					if !entryInfo.IsDir() {
						continue
					}
					exists, pathErr := checkSafePath(r.cfg.DshHome, directory, controlledPathDir)
					if pathErr != nil {
						r.warnRefusal(classifySafePathError(pathErr), directory, "skipping DSH profile %s: %v", directory, pathErr)
						scanComplete = false
						continue
					}
					if !exists {
						continue
					}
					patch := filepath.Join(directory, "cordis.patch.yml")
					patchExists, patchErr := checkSafePath(r.cfg.DshHome, patch, controlledPathFile)
					if patchErr != nil {
						r.warnRefusal(classifySafePathError(patchErr), patch, "skipping DSH patch %s: %v", patch, patchErr)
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
		for _, patch := range patchFiles {
			cleanPath := filepath.Clean(patch)
			if r.isDSHFileRefused(cleanPath) {
				return false, nil
			}
			exists := false
			text := ""
			if planned, ok := providerPlans[cleanPath]; ok {
				text = planned.text
				exists = true
			} else {
				pathExists, pathErr := checkSafePath(r.cfg.DshHome, cleanPath, controlledPathFile)
				if pathErr != nil {
					r.warnRefusal(classifySafePathError(pathErr), cleanPath, "skipping DSH patch %s: %v", cleanPath, pathErr)
					return false, nil
				}
				if pathExists {
					raw, readErr := readFileString(cleanPath)
					if readErr != nil {
						r.warnRefusal(RefusalUnwritable, cleanPath, "cannot read %s: %v", cleanPath, readErr)
						return false, nil
					}
					text = raw
					exists = true
				}
			}
			patchFound, file := r.prepareMCPInText(cleanPath, text, exists, fileScopes[cleanPath])
			if file.changed {
				if location, ok := providerLocations[cleanPath]; ok {
					file.location = pickDSHWriteLocation(file.location, location)
				}
			}
			for name := range patchFound {
				found[name] = true
			}
			if file.failed || r.hasDSHRefusal() {
				return false, nil
			}
			prepared = append(prepared, file)
		}

		missing := make([]string, 0)
		for _, server := range r.activeMCPServers() {
			if !found[server.Name] {
				missing = append(missing, server.Name)
			}
		}
		if !skippedProfileSymlink && len(missing) > 0 && len(prepared) > 0 && filepath.Clean(prepared[0].path) == filepath.Clean(globalPatch) {
			baseText := prepared[0].text
			if !prepared[0].exists {
				baseText = defaultDSHGlobalHeader()
			}
			newText, missingLocation, err := r.addMissingMCPToText(baseText, missing)
			if err != nil {
				if layoutErr, ok := err.(*dshLayoutError); ok {
					r.warnDSHLayoutRefusal(globalPatch, layoutErr)
				} else {
					r.warnRefusal(RefusalUnsafeEdit, globalPatch, "cannot add missing DSH MCP servers to %s: %v", globalPatch, err)
					r.markDSHFileRefused(globalPatch)
				}
				return false, nil
			}
			prepared[0].text = newText
			prepared[0].changed = true
			prepared[0].exists = true
			prepared[0].location = pickDSHWriteLocation(prepared[0].location, missingLocation)
			for _, name := range missing {
				r.recordOwned("dsh", globalPatch, name, r.mcpItem(name))
			}
		}
		if r.hasDSHRefusal() {
			return false, nil
		}
	}

	final := make(map[string]fileTransactionEntry)
	locations := make(map[string]dshWriteLocation)
	for cleanPath, entry := range providerPlans {
		final[cleanPath] = fileTransactionEntry{path: entry.path, text: entry.text, newMode: 0o644}
		locations[cleanPath] = providerLocations[cleanPath]
	}
	for _, file := range prepared {
		if !file.changed {
			continue
		}
		cleanPath := filepath.Clean(file.path)
		final[cleanPath] = fileTransactionEntry{path: file.path, text: file.text, newMode: 0o644}
		locations[cleanPath] = pickDSHWriteLocation(locations[cleanPath], file.location)
	}
	if r.plan != nil {
		providerPaths := make([]string, 0, len(providerPlans))
		for cleanPath := range providerPlans {
			providerPaths = append(providerPaths, cleanPath)
		}
		sort.Strings(providerPaths)
		for _, cleanPath := range providerPaths {
			r.notePlanPath(cleanPath)
		}
		for _, file := range prepared {
			r.notePlanPath(file.path)
		}
		r.notePlanPath(globalPatch)
	}
	if len(final) == 0 {
		for _, file := range prepared {
			if file.exists {
				r.stepApplied = true
				break
			}
		}
		return false, nil
	}
	paths := make([]string, 0, len(final))
	for path := range final {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	writes := make([]fileTransactionEntry, 0, len(paths))
	writePlans := make([]dshWritePlan, 0, len(paths))
	for _, path := range paths {
		entry := final[path]
		writes = append(writes, entry)
		writePlans = append(writePlans, dshWritePlan{entry: entry, location: locations[path]})
	}
	var preflightPath string
	var preflightLocation dshWriteLocation
	var preflightErr error
	for _, plan := range writePlans {
		if _, err := checkSafePath(r.cfg.DshHome, plan.entry.path, controlledPathFile); err != nil {
			if preflightErr == nil {
				preflightPath = plan.entry.path
				preflightLocation = plan.location
				preflightErr = err
			}
			continue
		}
		preflight := checkDSHWritePreflight
		if r.plan != nil {
			preflight = checkSyncWritePreflight
		}
		if err := preflight(plan.entry.path); err != nil {
			if preflightErr == nil {
				preflightPath = plan.entry.path
				preflightLocation = plan.location
				preflightErr = err
			}
		}
	}
	if preflightErr != nil {
		r.warnDSHWriteRefusal(preflightPath, preflightLocation, preflightErr)
		for _, plan := range writePlans {
			r.markDSHFileRefused(plan.entry.path)
		}
		return false, nil
	}
	written, err := r.writeFileGroup(writes)
	if err != nil {
		failedPath, failedLocation, cause, rollback := dshWriteFailure(writePlans, err)
		if failedPath == "" {
			r.warnRefusal(classifyWriteCause(err), "", "cannot write DSH configuration: %v", err)
		} else {
			r.warnDSHWriteFailure(failedPath, failedLocation, cause, rollback)
		}
		for _, plan := range writePlans {
			r.markDSHFileRefused(plan.entry.path)
		}
		return false, nil
	}
	r.stepApplied = true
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
	return mcpPathLegacy(server)
}

func (r *Renderer) mcpItem(server string) *Map {
	config := NewMap()
	config.Set("serverName", server)
	config.Set("transport", "streamable-http")
	config.Set("url", r.cfg.BaseURL+r.mcpServerPath(server))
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
	config.Set("url", r.cfg.BaseURL+r.mcpServerPath(server))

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
	path     string
	text     string
	changed  bool
	failed   bool
	exists   bool
	location dshWriteLocation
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
	if item == nil {
		return ""
	}
	id, _ := item.GetString("id")
	configValue, _ := item.Get("config")
	config, _ := configValue.(*Map)
	serverName, _ := config.GetString("serverName")
	return dynamicDSHMCPServerPair(id, serverName)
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
					if desired, exists := expected[serverName]; exists {
						if desired == nil {
							continue
						}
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
	if span.hasID && span.hasServer {
		if server := dynamicDSHMCPServerPair(span.id, span.serverName); server != "" {
			return server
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

func validateDSHManagedFlowNode(lines []string, node *yaml.Node, path string, fallbackLine int) *dshLayoutError {
	endLine, _, internalComments, _, flowErr := findDSHFlowMappingEnd(lines, node.Line-1, node.Column-1)
	if flowErr != nil {
		return &dshLayoutError{
			line:        fallbackLine,
			path:        path,
			reason:      "flow mapping cannot be delimited safely: " + flowErr.Error(),
			remediation: "put the flow mapping on one line or rewrite it in block style and rerun",
		}
	}
	if len(internalComments) > 0 {
		return &dshLayoutError{
			line:        maxLine(node.Line, fallbackLine),
			path:        path,
			reason:      "inline mapping contains comments that cannot be preserved losslessly",
			remediation: "rewrite the mapping in block style or move comments outside the inline mapping and rerun",
		}
	}
	if endLine < 0 || endLine >= len(lines) {
		return &dshLayoutError{
			line:        fallbackLine,
			path:        path,
			reason:      "flow mapping boundary is ambiguous",
			remediation: "put the flow mapping on one line or rewrite it in block style and rerun",
		}
	}
	return nil
}

type dshMCPItemPlan struct {
	span       yamlMCPItemSpan
	serverName string
	existing   *Map
	merged     *Map
	exactEnd   int
	flow       bool
}

func (r *Renderer) locateDSHMCPItemPlan(lines []string, span yamlMCPItemSpan, serverName string) (*dshMCPItemPlan, *dshLayoutError) {
	basePath := "insert[id=mcp-" + serverName + "]"
	if span.node != nil {
		if line, foundPath, reason, ok := findDSHAnchorOrAlias(span.node, basePath); ok {
			return nil, &dshLayoutError{
				line:        maxLine(line, span.start+1),
				path:        foundPath,
				reason:      reason,
				remediation: "remove anchors, aliases, and merge keys from the managed MCP item and rerun",
			}
		}
	}
	if span.node == nil || span.node.Kind != yaml.MappingNode {
		return nil, &dshLayoutError{
			line:        span.start + 1,
			path:        basePath,
			reason:      "managed MCP item is not a YAML mapping",
			remediation: "write the MCP item as a block mapping and rerun",
		}
	}
	if failure := validateDSHMCPItemTypes(lines, span.node, basePath, span.start+1); failure != nil {
		return nil, failure
	}
	if span.node.Style&yaml.FlowStyle == 0 {
		if configNode, ok := yamlMappingLookup(span.node, "config"); ok && configNode != nil && configNode.Kind == yaml.MappingNode {
			if configNode.Style&yaml.FlowStyle != 0 {
				if layoutErr := validateDSHManagedFlowNode(lines, configNode, basePath+".config", span.start+1); layoutErr != nil {
					return nil, layoutErr
				}
			} else if headersNode, ok := yamlMappingLookup(configNode, "headers"); ok && headersNode != nil && headersNode.Kind == yaml.MappingNode && headersNode.Style&yaml.FlowStyle != 0 {
				if layoutErr := validateDSHManagedFlowNode(lines, headersNode, basePath+".config.headers", span.start+1); layoutErr != nil {
					return nil, layoutErr
				}
			}
		}
	}
	existing := parseItemBlock(lines, span.start, span.end, span.indent)
	if existing == nil {
		return nil, &dshLayoutError{
			line:        span.start + 1,
			path:        basePath,
			reason:      "cannot parse the managed MCP item",
			remediation: "write the MCP item as a block mapping with direct keys and rerun",
		}
	}
	plan := &dshMCPItemPlan{span: span, serverName: serverName, existing: existing, merged: r.mergeMCPItem(existing, serverName)}
	if span.node.Style&yaml.FlowStyle != 0 {
		plan.flow = true
		endLine, _, internalComments, _, flowErr := findDSHFlowMappingEnd(lines, span.node.Line-1, span.node.Column-1)
		if flowErr != nil {
			return nil, &dshLayoutError{
				line:        span.start + 1,
				path:        basePath,
				reason:      "flow MCP item cannot be delimited safely: " + flowErr.Error(),
				remediation: "put the flow MCP item on one line or rewrite it in block style and rerun",
			}
		}
		if len(internalComments) > 0 {
			return nil, &dshLayoutError{
				line:        maxLine(span.node.Line, span.start+1),
				path:        basePath + ".config",
				reason:      "inline MCP item contains comments that cannot be preserved losslessly",
				remediation: "rewrite the MCP item in block style or move comments outside the inline item and rerun",
			}
		}
		if endLine < span.start || endLine >= len(lines) {
			return nil, &dshLayoutError{
				line:        span.start + 1,
				path:        basePath,
				reason:      "flow MCP item boundary is ambiguous",
				remediation: "put the flow MCP item on one line or rewrite it in block style and rerun",
			}
		}
		plan.exactEnd = endLine + 1
	} else {
		plan.exactEnd = mcpItemExactEnd(lines, span)
		if plan.exactEnd <= span.start {
			return nil, &dshLayoutError{
				line:        span.start + 1,
				path:        basePath,
				reason:      "cannot locate the managed MCP item boundary",
				remediation: "write the MCP item as a standalone block sequence item and rerun",
			}
		}
	}
	return plan, nil
}

func (r *Renderer) prepareMCPInText(path, text string, exists bool, scope dshFileManagedScope) (map[string]bool, preparedMCPFile) {
	found := make(map[string]bool)
	file := preparedMCPFile{path: path, text: text, exists: exists}
	if !exists {
		return found, file
	}
	fail := func() (map[string]bool, preparedMCPFile) {
		file.text = text
		file.failed = true
		file.exists = true
		return found, file
	}
	if failure := dshMultipleDocumentFailure(text); failure != nil {
		r.warnDSHLayoutRefusal(path, failure)
		return fail()
	}
	if _, err := ensurePatchList(text); err != nil {
		if failure := dshPatchRootFailure(text); failure != nil {
			r.warnDSHLayoutRefusal(path, failure)
			return fail()
		}
		if failure := dshDuplicateMappingKeyFailure(text); failure != nil {
			r.warnDSHLayoutRefusal(path, failure)
			return fail()
		}
		if failure := dshNonScalarJSFailure(text); failure != nil {
			r.warnDSHLayoutRefusal(path, failure)
			return fail()
		}
		r.warnDSHLayoutRefusal(path, &dshLayoutError{
			line:        1,
			path:        "insert",
			reason:      fmt.Sprintf("cannot parse YAML: %v", err),
			remediation: "fix the YAML syntax and rerun",
		})
		return fail()
	}
	root, err := parseYAMLNode(text)
	if err != nil {
		r.warnDSHLayoutRefusal(path, &dshLayoutError{
			line:        1,
			path:        "insert",
			reason:      fmt.Sprintf("cannot parse YAML: %v", err),
			remediation: "fix the YAML syntax and rerun",
		})
		return fail()
	}
	doc := newDSHLineDoc(text)
	lines := doc.Lines()
	if failure := validateDSHPatchStructure(lines, root); failure != nil {
		r.warnDSHLayoutRefusal(path, failure)
		return fail()
	}
	if failure := validateDSHManagedOwnership(lines, root, scope); failure != nil {
		r.warnDSHLayoutRefusal(path, failure)
		return fail()
	}
	if failure := validateDSHManagedPluginNames(lines, root); failure != nil {
		r.warnDSHLayoutRefusal(path, failure)
		return fail()
	}
	if failure := validateDSHDefaultModelTypes(lines, root, scope); failure != nil {
		r.warnDSHLayoutRefusal(path, failure)
		return fail()
	}
	if failure := validateDSHMCPItemTypesAll(lines, root); failure != nil {
		r.warnDSHLayoutRefusal(path, failure)
		return fail()
	}
	if failure := validateDSHUnknownTagsAll(lines, root); failure != nil {
		r.warnDSHLayoutRefusal(path, failure)
		return fail()
	}
	spans := yamlMCPItemSpans(lines, root)
	selectedNames := make(map[string]bool)
	for _, server := range r.activeMCPServers() {
		selectedNames[server.Name] = true
	}
	cleanupInfo := make(map[string]MCPServer)
	for _, server := range r.mcpCleanupServices() {
		cleanupInfo[server.Name] = server
	}
	seen := make(map[string]bool)
	plans := make([]dshMCPItemPlan, 0, len(spans))
	for _, span := range spans {
		serverName := ""
		for name := range selectedNames {
			if (span.hasID && span.id == "mcp-"+name) || (span.hasServer && span.serverName == name) {
				serverName = name
				break
			}
		}
		if serverName == "" {
			for name := range cleanupInfo {
				if (span.hasID && span.id == "mcp-"+name) || (span.hasServer && span.serverName == name) {
					serverName = name
					break
				}
			}
		}
		if serverName == "" {
			continue
		}
		if seen[serverName] {
			r.warnDSHLayoutRefusal(path, &dshLayoutError{
				line:        span.start + 1,
				path:        "insert[id=mcp-" + serverName + "]",
				reason:      fmt.Sprintf("duplicate managed MCP item for %q", serverName),
				remediation: "keep a single managed MCP item for each server in this file and rerun",
			})
			return fail()
		}
		seen[serverName] = true
		plan, layoutErr := r.locateDSHMCPItemPlan(lines, span, serverName)
		if layoutErr != nil {
			r.warnDSHLayoutRefusal(path, layoutErr)
			return fail()
		}
		plans = append(plans, *plan)
	}

	changed := false
	expected := make(map[string]*Map)
	for planIndex := len(plans) - 1; planIndex >= 0; planIndex-- {
		plan := plans[planIndex]
		span := plan.span
		serverName := plan.serverName
		existing := plan.existing
		if !selectedNames[serverName] {
			// A previously managed service that is no longer selected. It is
			// only offered as a single-item cleanup candidate.
			server := cleanupInfo[serverName]
			legacyProof := r.dshLegacyMCPProof(existing, serverName)
			candidate := r.addCleanupCandidate("dsh", path, serverName, server.Title, legacyProof, canonicalFingerprint(existing))
			if candidate.Selected {
				file.location = pickDSHWriteLocation(file.location, dshMCPItemWriteLocation(&plan, serverName))
				doc.Replace(span.start, plan.exactEnd, nil)
				changed = true
				expected[serverName] = nil
			} else if candidate.Deletable {
				r.recordOwned("dsh", path, serverName, existing)
			}
			continue
		}
		found[serverName] = true
		owned, reason := r.selectedOwnership("dsh", path, serverName, canonicalFingerprint(existing), r.dshLegacyMCPProof(existing, serverName))
		if !owned {
			r.warnRefusal(RefusalUnsafeEdit, path, "refusing to overwrite DSH MCP item %s in %s: %s", serverName, path, reason)
			expected[serverName] = deepCopyValue(existing).(*Map)
			continue
		}
		merged := plan.merged
		if dshMCPAddressChanged(existing, r.cfg.BaseURL+r.mcpServerPath(serverName)) {
			if keys := dshMCPRetainedCredentialKeys(merged, r.cfg.APIKey != ""); len(keys) > 0 {
				r.warnCredentialConflictAt(path, "DSH MCP item "+serverName+" in "+path, "url", keys)
				expected[serverName] = deepCopyValue(existing).(*Map)
				r.recordOwned("dsh", path, serverName, existing)
				continue
			}
		}
		if yamlValuesEqualSemantic(existing, merged) {
			expected[serverName] = deepCopyValue(existing).(*Map)
			r.recordOwned("dsh", path, serverName, existing)
			continue
		}
		currentLines := doc.Lines()
		patched, itemChanged, supported := patchMCPItemBlock(currentLines[span.start:plan.exactEnd], span.indent, existing, merged)
		if supported {
			if itemChanged {
				file.location = pickDSHWriteLocation(file.location, dshMCPItemWriteLocation(&plan, serverName))
				doc.Replace(span.start, plan.exactEnd, patched)
				changed = true
				expected[serverName] = deepCopyValue(merged).(*Map)
				r.recordOwned("dsh", path, serverName, merged)
			} else {
				expected[serverName] = deepCopyValue(existing).(*Map)
				r.recordOwned("dsh", path, serverName, existing)
			}
			continue
		}
		itemLines := currentLines[span.start:plan.exactEnd]
		rendered := dumpYAMLItems([]any{merged}, span.indent)
		if rendered == nil {
			r.warnDSHLayoutRefusal(path, &dshLayoutError{
				line:        span.start + 1,
				path:        "insert[id=mcp-" + serverName + "]",
				reason:      "cannot render the managed MCP item as block YAML",
				remediation: "rewrite the MCP item as a block mapping and rerun",
			})
			return fail()
		}
		for _, comment := range yamlCommentTokens(strings.Join(itemLines, "\n")) {
			rendered = append(rendered, strings.Repeat(" ", span.indent)+comment)
		}
		file.location = pickDSHWriteLocation(file.location, dshMCPItemWriteLocation(&plan, serverName))
		doc.Replace(span.start, plan.exactEnd, rendered)
		changed = true
		expected[serverName] = deepCopyValue(merged).(*Map)
		r.recordOwned("dsh", path, serverName, merged)
	}
	if !changed {
		file.text = text
		file.exists = true
		return found, file
	}
	newText := doc.Text()
	if _, err := ensurePatchList(newText); err != nil {
		r.warnDSHLayoutRefusal(path, &dshLayoutError{
			line:        1,
			path:        "insert",
			reason:      fmt.Sprintf("refusing to write invalid YAML: %v", err),
			remediation: "fix the MCP patch layout and rerun",
		})
		return fail()
	}
	if err := verifyDSHMCPCandidate(text, newText, expected); err != nil {
		r.warnRefusal(RefusalUnsafeEdit, path, "refusing to write %s: %v; leaving it unchanged", path, err)
		r.markDSHFileRefused(path)
		return fail()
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

func (r *Renderer) addMissingMCPToText(baseText string, missing []string) (string, dshWriteLocation, error) {
	if len(missing) == 0 {
		return baseText, dshWriteLocation{}, nil
	}
	if _, err := ensurePatchList(baseText); err != nil {
		return "", dshWriteLocation{}, err
	}
	root, err := parseYAMLNode(baseText)
	if err != nil {
		return "", dshWriteLocation{}, err
	}
	doc := newDSHLineDoc(baseText)
	lines := doc.Lines()
	spans := yamlTopLevelEntries(lines, root)
	if len(spans) == 0 {
		dropEmptyFlowListLines(doc)
		lines = doc.Lines()
	}
	items := make([]any, 0, len(missing))
	for _, server := range missing {
		items = append(items, r.mcpItem(server))
	}
	insertLine := 1
	insertSpanIndex := -1
	for spanIndex, span := range spans {
		if _, ok := yamlMappingLookup(span.node, "insert"); ok {
			insertSpanIndex = spanIndex
			break
		}
	}
	if insertSpanIndex < 0 {
		block := append([]string{"- insert:"}, dumpYAMLItems(items, 4)...)
		currentLines := doc.Lines()
		insertIndex := len(currentLines)
		if len(currentLines) > 0 && strings.TrimSpace(currentLines[len(currentLines)-1]) != "" {
			insertIndex++
		}
		insertLine = insertIndex + 2
		doc.AppendSeparatedBlock(block)
	} else {
		span := spans[insertSpanIndex]
		insertValue, _ := yamlMappingLookup(span.node, "insert")
		if insertValue == nil || insertValue.Kind != yaml.SequenceNode {
			return "", dshWriteLocation{}, &dshLayoutError{
				line:        span.start + 1,
				path:        "insert",
				reason:      "direct insert block is not a YAML list (unsupported layout)",
				remediation: "write direct insert as a block YAML list on its own line and rerun",
			}
		}
		if len(insertValue.Content) == 0 {
			if !insertEmptyRe.MatchString(lines[span.start]) {
				return "", dshWriteLocation{}, &dshLayoutError{
					line:        span.start + 1,
					path:        "insert",
					reason:      "cannot append to empty insert block (unsupported layout)",
					remediation: "write insert as a block YAML list on its own line and rerun",
				}
			}
			header := "- insert:"
			if _, comment := splitYAMLValueCommentRaw(lines[span.start]); strings.TrimSpace(comment) != "" {
				header += " " + strings.TrimSpace(comment)
			}
			block := append([]string{header}, dumpYAMLItems(items, 4)...)
			insertLine = span.start + 2
			doc.Replace(span.start, span.start+1, block)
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
			insertLine = insertAt + 1
			doc.Insert(insertAt, dumpYAMLItems(items, indent))
		}
	}
	location := dshMissingWriteLocation(insertLine, missing[0])
	newText := doc.Text()
	if _, err := ensurePatchList(newText); err != nil {
		return "", dshWriteLocation{}, fmt.Errorf("refusing to write invalid YAML: %w", err)
	}
	baseData, err := ensurePatchList(baseText)
	if err != nil {
		return "", dshWriteLocation{}, fmt.Errorf("cannot verify base DSH MCP file: %w", err)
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
			return "", dshWriteLocation{}, fmt.Errorf("direct insert block is not a YAML list (unsupported layout)")
		}
		entry.Set("insert", append(items, missingItems...))
		break
	}
	if !insertFound {
		expectedData = append(expectedData, orderedMap("insert", missingItems))
	}
	if err := verifyDSHMCPCandidateExpected(baseText, newText, expectedData); err != nil {
		return "", dshWriteLocation{}, err
	}
	for _, server := range missing {
		if !dshMCPItemPresent(newText, server) {
			return "", dshWriteLocation{}, fmt.Errorf("generated DSH MCP item %s is missing", server)
		}
	}
	return newText, location, nil
}
