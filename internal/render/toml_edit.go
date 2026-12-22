package render

import (
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
)

type tomlEdit struct {
	start       int
	end         int
	replacement string
}

type tomlAppendTable struct {
	path  []string
	lines []string
}

type tomlExpectation struct {
	path    []string
	present bool
	value   any
}

type tomlPatcher struct {
	doc          *tomlASTDocument
	original     map[string]any
	edits        []tomlEdit
	inserts      map[int][]string
	removed      map[*tomlASTEntry]bool
	touched      [][]string
	expectations []tomlExpectation
	appendTables []tomlAppendTable
}

func newTOMLPatcher(doc *tomlASTDocument, original map[string]any) *tomlPatcher {
	return &tomlPatcher{
		doc:      doc,
		original: deepCopyMap(original),
		inserts:  make(map[int][]string),
		removed:  make(map[*tomlASTEntry]bool),
	}
}

func deepCopyMap(value map[string]any) map[string]any {
	if value == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(value))
	for key, item := range value {
		out[key] = deepCopyMapValue(item)
	}
	return out
}

func deepCopyMapValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return deepCopyMap(typed)
	case []any:
		out := make([]any, len(typed))
		for index, item := range typed {
			out[index] = deepCopyMapValue(item)
		}
		return out
	case []map[string]any:
		out := make([]any, len(typed))
		for index, item := range typed {
			out[index] = deepCopyMap(item)
		}
		return out
	default:
		return typed
	}
}

func tomlPathsEqual(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func tomlPathHasPrefix(path, prefix []string) bool {
	if len(path) < len(prefix) {
		return false
	}
	for index := range prefix {
		if path[index] != prefix[index] {
			return false
		}
	}
	return true
}

func (p *tomlPatcher) entriesWithPath(path []string) []*tomlASTEntry {
	var out []*tomlASTEntry
	for _, entry := range p.doc.entries {
		if tomlPathsEqual(entry.Path, path) {
			out = append(out, entry)
		}
	}
	return out
}

func (p *tomlPatcher) recordTouched(path []string) {
	p.touched = append(p.touched, copyStringSlice(path))
}

func parseTOMLValueLiteral(literal string) (any, bool) {
	document, err := parseTOMLDocument("value = " + literal)
	if err != nil {
		return nil, false
	}
	value, ok := document["value"]
	return value, ok
}

func (p *tomlPatcher) expectValue(path []string, literal string) {
	value, ok := parseTOMLValueLiteral(literal)
	if !ok {
		return
	}
	p.expectations = append(p.expectations, tomlExpectation{
		path:    copyStringSlice(path),
		present: true,
		value:   value,
	})
}

func (p *tomlPatcher) expectAbsent(path []string) {
	p.expectations = append(p.expectations, tomlExpectation{
		path:    copyStringSlice(path),
		present: false,
	})
}

func (p *tomlPatcher) replaceValue(entry *tomlASTEntry, value string) bool {
	raw := p.doc.text[entry.ValueStart:entry.ValueEnd]
	if raw == value {
		return false
	}
	p.edits = append(p.edits, tomlEdit{start: entry.ValueStart, end: entry.ValueEnd, replacement: value})
	p.recordTouched(entry.Path)
	p.expectValue(entry.Path, value)
	return true
}

func (p *tomlPatcher) removeEntry(entry *tomlASTEntry) bool {
	if p.removed[entry] {
		return false
	}
	p.removed[entry] = true
	p.edits = append(p.edits, tomlEdit{start: entry.StatementStart, end: entry.StatementEnd, replacement: ""})
	p.recordTouched(entry.Path)
	p.expectAbsent(entry.Path)
	return true
}

func (p *tomlPatcher) addInsert(offset int, line string) {
	if line == "" {
		return
	}
	p.inserts[offset] = append(p.inserts[offset], line)
}

func (p *tomlPatcher) rootInsertionOffset() int {
	offset := -1
	for _, entry := range p.doc.entries {
		if entry.Table == nil && !p.removed[entry] {
			if entry.StatementEnd > offset {
				offset = entry.StatementEnd
			}
		}
	}
	if offset >= 0 {
		return offset
	}
	if len(p.doc.tables) > 0 {
		return p.doc.tables[0].HeaderStart
	}
	return len(p.doc.text)
}

func (p *tomlPatcher) setTopLevelValue(key, value string) {
	path := []string{key}
	entries := p.entriesWithPath(path)
	if len(entries) > 0 {
		p.replaceValue(entries[0], value)
		return
	}
	p.addInsert(p.rootInsertionOffset(), tomlKeyString(key)+" = "+value+"\n")
	p.recordTouched(path)
	p.expectValue(path, value)
}

func tomlPathExpression(parts []string) string {
	quoted := make([]string, len(parts))
	for index, part := range parts {
		quoted[index] = tomlKeyString(part)
	}
	return strings.Join(quoted, ".")
}

func (p *tomlPatcher) tableSectionEntries(table *tomlASTTable) []*tomlASTEntry {
	var out []*tomlASTEntry
	for _, entry := range p.doc.entries {
		if entry.StatementStart >= table.HeaderEnd && entry.StatementStart < table.SectionEnd {
			out = append(out, entry)
		}
	}
	return out
}

func (p *tomlPatcher) tableInsertionOffset(table *tomlASTTable) int {
	offset := table.HeaderEnd
	for _, entry := range p.tableSectionEntries(table) {
		if p.removed[entry] {
			continue
		}
		if entry.StatementEnd > offset {
			offset = entry.StatementEnd
		}
	}
	return offset
}

func (p *tomlPatcher) nearestAncestorTable(tablePath []string) *tomlASTTable {
	var best *tomlASTTable
	for _, table := range p.doc.tables {
		if table.Array {
			continue
		}
		if len(table.Path) >= len(tablePath) || !tomlPathHasPrefix(tablePath, table.Path) {
			continue
		}
		if best == nil || len(table.Path) > len(best.Path) {
			best = table
		}
	}
	return best
}

func (p *tomlPatcher) hasRootEntriesWithPrefix(prefix []string) bool {
	for _, entry := range p.doc.entries {
		if entry.Table == nil && !p.removed[entry] && tomlPathHasPrefix(entry.Path, prefix) {
			return true
		}
	}
	return false
}

func (p *tomlPatcher) upsertTable(tablePath []string, managed []tomlKV, removeKeys map[string]bool) {
	if removeKeys == nil {
		removeKeys = map[string]bool{}
	}
	removeNames := make([]string, 0, len(removeKeys))
	for key := range removeKeys {
		removeNames = append(removeNames, key)
	}
	sort.Strings(removeNames)
	for _, key := range removeNames {
		path := append(copyStringSlice(tablePath), key)
		for _, entry := range p.entriesWithPath(path) {
			p.removeEntry(entry)
		}
	}
	for _, kv := range managed {
		path := append(copyStringSlice(tablePath), kv.key)
		entries := p.entriesWithPath(path)
		if len(entries) > 0 {
			p.replaceValue(entries[0], kv.value)
			continue
		}
		p.addMissingTableKey(tablePath, kv.key, kv.value)
	}
}

func (p *tomlPatcher) addMissingTableKey(tablePath []string, key, value string) {
	targetPath := append(copyStringSlice(tablePath), key)
	if table := p.doc.byPath[tomlPathKey(tablePath)]; table != nil && !table.Array {
		p.addInsert(p.tableInsertionOffset(table), tomlKeyString(key)+" = "+value+"\n")
		p.recordTouched(targetPath)
		p.expectValue(targetPath, value)
		return
	}
	if ancestor := p.nearestAncestorTable(tablePath); ancestor != nil {
		relative := append(copyStringSlice(tablePath[len(ancestor.Path):]), key)
		p.addInsert(p.tableInsertionOffset(ancestor), tomlPathExpression(relative)+" = "+value+"\n")
		p.recordTouched(targetPath)
		p.expectValue(targetPath, value)
		return
	}
	if p.hasRootEntriesWithPrefix(tablePath) {
		p.addInsert(p.rootInsertionOffset(), tomlPathExpression(targetPath)+" = "+value+"\n")
		p.recordTouched(targetPath)
		p.expectValue(targetPath, value)
		return
	}
	line := tomlKeyString(key) + " = " + value + "\n"
	for index := range p.appendTables {
		if tomlPathsEqual(p.appendTables[index].path, tablePath) {
			p.appendTables[index].lines = append(p.appendTables[index].lines, line)
			p.recordTouched(targetPath)
			p.expectValue(targetPath, value)
			return
		}
	}
	p.appendTables = append(p.appendTables, tomlAppendTable{
		path:  copyStringSlice(tablePath),
		lines: []string{line},
	})
	p.recordTouched(targetPath)
	p.expectValue(targetPath, value)
}

func (p *tomlPatcher) removeEmptyHeaderTable(tablePath []string) {
	table := p.doc.byPath[tomlPathKey(tablePath)]
	if table == nil || table.Array {
		return
	}
	for _, entry := range p.tableSectionEntries(table) {
		if !p.removed[entry] {
			return
		}
	}
	for _, other := range p.doc.tables {
		if len(other.Path) > len(tablePath) && tomlPathHasPrefix(other.Path, tablePath) {
			return
		}
	}
	p.edits = append(p.edits, tomlEdit{start: table.HeaderStart, end: table.HeaderEnd, replacement: ""})
}

// addInlineEntriesDelete is used by verifyNonManaged; it records the logical
// Authorization path removed from an inline http_headers table.
func appendUniquePath(paths [][]string, path []string) [][]string {
	for _, existing := range paths {
		if tomlPathsEqual(existing, path) {
			return paths
		}
	}
	return append(paths, copyStringSlice(path))
}

func findInlineComma(text string, start, end int, comments []tomlInlinePart) int {
	for index := start; index < end && index < len(text); index++ {
		skipped := false
		for _, comment := range comments {
			if comment.Comment && index >= comment.Start && index < comment.End {
				index = comment.End - 1
				skipped = true
				break
			}
		}
		if skipped {
			continue
		}
		if text[index] == ',' {
			return index
		}
	}
	return -1
}

func inlineLineEnd(text string, offset int) (int, int) {
	index := strings.IndexByte(text[offset:], '\n')
	if index < 0 {
		return len(text), len(text)
	}
	lineEnd := offset + index
	return lineEnd, lineEnd + 1
}

func onlyInlineSeparatorAndComment(suffix string) bool {
	trimmed := strings.TrimSpace(suffix)
	if strings.HasPrefix(trimmed, ",") {
		trimmed = strings.TrimSpace(trimmed[1:])
	}
	return trimmed == "" || strings.HasPrefix(trimmed, "#")
}

func (p *tomlPatcher) removeInlineKeyEdits(entry *tomlASTEntry, key string) ([]tomlEdit, bool) {
	text := p.doc.text
	targetIndex := -1
	for index := range entry.InlineParts {
		part := entry.InlineParts[index]
		if !part.Comment && equalFoldASCII(strings.TrimSpace(part.Key), key) {
			targetIndex = index
			break
		}
	}
	if targetIndex < 0 {
		return nil, false
	}
	target := entry.InlineParts[targetIndex]
	var prevPart, nextPart *tomlInlinePart
	comments := make([]tomlInlinePart, 0)
	for index := range entry.InlineParts {
		part := entry.InlineParts[index]
		if part.Comment {
			comments = append(comments, part)
			continue
		}
		if part.End <= target.Start && (prevPart == nil || part.End > prevPart.End) {
			selected := entry.InlineParts[index]
			prevPart = &selected
		}
		if part.Start >= target.End && (nextPart == nil || part.Start < nextPart.Start) {
			selected := entry.InlineParts[index]
			nextPart = &selected
		}
	}
	if prevPart != nil && prevPart.Start == target.Start {
		return nil, false
	}
	lineStart := tomlLineStart(text, target.Start)
	lineEnd, lineEndWithNewline := inlineLineEnd(text, target.End)
	prefix := text[lineStart:target.Start]
	suffix := text[target.End:lineEnd]
	if lineStart >= entry.ValueStart+1 && lineEnd <= entry.ValueEnd &&
		strings.TrimSpace(prefix) == "" && onlyInlineSeparatorAndComment(suffix) {
		edits := []tomlEdit{{start: lineStart, end: lineEndWithNewline, replacement: ""}}
		if nextPart == nil && prevPart != nil {
			comma := findInlineComma(text, prevPart.End, target.Start, comments)
			if comma < 0 {
				return nil, false
			}
			edits = append(edits, tomlEdit{start: comma, end: comma + 1, replacement: ""})
		}
		return edits, true
	}
	if nextPart != nil {
		comma := findInlineComma(text, target.End, nextPart.Start, comments)
		if comma < 0 {
			return nil, false
		}
		end := comma + 1
		for end < len(text) && (text[end] == ' ' || text[end] == '\t') {
			end++
		}
		return []tomlEdit{{start: target.Start, end: end, replacement: ""}}, true
	}
	if prevPart != nil {
		comma := findInlineComma(text, prevPart.End, target.Start, comments)
		if comma < 0 {
			return nil, false
		}
		return []tomlEdit{{start: comma, end: target.End, replacement: ""}}, true
	}
	return nil, false
}

func (p *tomlPatcher) sanitizeCodexMCPHeaders(tablePath []string, config map[string]any, server string) {
	headerPath := append(copyStringSlice(tablePath), "http_headers")
	inlineFound := false
	for _, entry := range p.entriesWithPath(headerPath) {
		if entry.ValueKind != tomlEntryInlineTable {
			continue
		}
		inlineFound = true
		remaining, present := mcpHeadersFromConfig(config, server)
		if !present {
			continue
		}
		authPath := append(copyStringSlice(headerPath), "Authorization")
		if len(remaining) == 0 {
			p.removeEntry(entry)
			continue
		}
		edits, ok := p.removeInlineKeyEdits(entry, "Authorization")
		if !ok {
			continue
		}
		p.edits = append(p.edits, edits...)
		p.recordTouched(authPath)
		p.expectAbsent(authPath)
	}
	if inlineFound {
		return
	}
	removedAuthorization := false
	for _, entry := range p.doc.entries {
		if len(entry.Path) != len(headerPath)+1 || !tomlPathHasPrefix(entry.Path, headerPath) {
			continue
		}
		if !equalFoldASCII(entry.Path[len(headerPath)], "Authorization") {
			continue
		}
		if p.removeEntry(entry) {
			removedAuthorization = true
		}
	}
	if removedAuthorization {
		p.removeEmptyHeaderTable(headerPath)
	}
}

func (p *tomlPatcher) apply() (string, bool, error) {
	if len(p.appendTables) > 0 {
		var appended strings.Builder
		text := p.doc.text
		if text != "" && !strings.HasSuffix(text, "\n") {
			appended.WriteString("\n")
		}
		if text != "" && !strings.HasSuffix(text, "\n\n") {
			appended.WriteString("\n")
		}
		for index, table := range p.appendTables {
			if index > 0 {
				appended.WriteString("\n")
			}
			appended.WriteString("[" + tomlPathExpression(table.path) + "]\n")
			for _, line := range table.lines {
				appended.WriteString(line)
			}
		}
		p.addInsert(len(text), appended.String())
	}
	for offset, lines := range p.inserts {
		replacement := strings.Join(lines, "")
		if offset > 0 && offset <= len(p.doc.text) && replacement != "" &&
			p.doc.text[offset-1] != '\n' && !strings.HasPrefix(replacement, "\n") {
			replacement = "\n" + replacement
		}
		p.edits = append(p.edits, tomlEdit{start: offset, end: offset, replacement: replacement})
	}
	if len(p.edits) == 0 {
		return p.doc.text, false, nil
	}
	edits := append([]tomlEdit(nil), p.edits...)
	sort.Slice(edits, func(i, j int) bool {
		if edits[i].start != edits[j].start {
			return edits[i].start < edits[j].start
		}
		return edits[i].end < edits[j].end
	})
	for index := 1; index < len(edits); index++ {
		if edits[index].start < edits[index-1].end {
			return "", false, errors.New("overlapping TOML edits")
		}
	}
	sort.Slice(edits, func(i, j int) bool {
		if edits[i].start != edits[j].start {
			return edits[i].start > edits[j].start
		}
		return edits[i].end > edits[j].end
	})
	result := p.doc.text
	for _, edit := range edits {
		if edit.start < 0 || edit.end > len(result) || edit.start > edit.end {
			return "", false, fmt.Errorf("invalid TOML edit range [%d,%d)", edit.start, edit.end)
		}
		result = result[:edit.start] + edit.replacement + result[edit.end:]
	}
	return result, true, nil
}

func deleteConfigPath(root map[string]any, path []string) {
	if len(path) == 0 {
		return
	}
	current := root
	for index, part := range path {
		if index == len(path)-1 {
			delete(current, part)
			return
		}
		next, ok := current[part]
		if !ok {
			return
		}
		nextMap, ok := next.(map[string]any)
		if !ok {
			return
		}
		current = nextMap
	}
}

func removeEmptyConfigMaps(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		for key, item := range typed {
			cleaned := removeEmptyConfigMaps(item)
			if child, ok := cleaned.(map[string]any); ok && len(child) == 0 {
				delete(typed, key)
				continue
			}
			typed[key] = cleaned
		}
		return typed
	case []any:
		for index, item := range typed {
			typed[index] = removeEmptyConfigMaps(item)
		}
		return typed
	default:
		return value
	}
}

func tomlLookupPath(root map[string]any, path []string) (any, bool) {
	var current any = root
	for _, part := range path {
		currentMap, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		next, ok := currentMap[part]
		if !ok {
			return nil, false
		}
		current = next
	}
	return current, true
}

func (p *tomlPatcher) verifyNonManaged(rendered map[string]any) error {
	for _, expectation := range p.expectations {
		value, ok := tomlLookupPath(rendered, expectation.path)
		if expectation.present {
			if !ok || !reflect.DeepEqual(value, expectation.value) {
				return fmt.Errorf("managed TOML value %s did not take effect", strings.Join(expectation.path, "."))
			}
		} else if ok {
			return fmt.Errorf("managed TOML key %s was not removed", strings.Join(expectation.path, "."))
		}
	}
	original := deepCopyMap(p.original)
	renderedCopy := deepCopyMap(rendered)
	for _, path := range p.touched {
		deleteConfigPath(original, path)
		deleteConfigPath(renderedCopy, path)
	}
	originalClean := removeEmptyConfigMaps(original)
	renderedClean := removeEmptyConfigMaps(renderedCopy)
	if !reflect.DeepEqual(originalClean, renderedClean) {
		return errors.New("non-managed TOML fields changed")
	}
	return nil
}
