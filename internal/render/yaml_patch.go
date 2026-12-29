package render

import (
	"fmt"

	"go.yaml.in/yaml/v3"
	"reflect"
	"strconv"
	"strings"
)

type yamlKeyLine struct {
	linePrefix string
	indent     int
	rawKey     string
	key        string
	leading    string
	value      string
	afterValue string
	comment    string
}

func (line yamlKeyLine) render(newValue string) string {
	return line.linePrefix + line.rawKey + ":" + line.leading + newValue + line.afterValue + line.comment
}

func splitYAMLValueComment(rest string) (before, comment string) {
	inSingle := false
	inDouble := false
	escaped := false
	for index := 0; index < len(rest); index++ {
		ch := rest[index]
		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if ch == '\'' {
				if index+1 < len(rest) && rest[index+1] == '\'' {
					index++
					continue
				}
				inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '#':
			if index == 0 || rest[index-1] == ' ' || rest[index-1] == '\t' {
				return rest[:index], rest[index:]
			}
		}
	}
	return rest, ""
}

func parseYAMLMappingContent(content, linePrefix string, indent int) (yamlKeyLine, bool) {
	if content == "" || strings.HasPrefix(content, "#") || strings.HasPrefix(content, "- ") {
		return yamlKeyLine{}, false
	}
	colon := -1
	inSingle := false
	inDouble := false
	escaped := false
	for index := 0; index < len(content); index++ {
		ch := content[index]
		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if ch == '\'' {
				if index+1 < len(content) && content[index+1] == '\'' {
					index++
					continue
				}
				inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case ':':
			colon = index
		}
		if colon >= 0 {
			break
		}
	}
	if colon < 0 {
		return yamlKeyLine{}, false
	}
	rawKey := strings.TrimSpace(content[:colon])
	if rawKey == "" {
		return yamlKeyLine{}, false
	}
	key := rawKey
	if len(key) >= 2 {
		if (key[0] == '\'' && key[len(key)-1] == '\'') || (key[0] == '"' && key[len(key)-1] == '"') {
			key = key[1 : len(key)-1]
		}
	}
	rest := content[colon+1:]
	before, comment := splitYAMLValueComment(rest)
	value := strings.TrimSpace(before)
	leftTrimmed := strings.TrimLeft(before, " \t")
	leading := before[:len(before)-len(leftTrimmed)]
	if leading == "" {
		leading = " "
	}
	rightTrimmed := strings.TrimRight(before, " \t")
	afterValue := before[len(rightTrimmed):]
	if afterValue == "" && comment != "" {
		afterValue = " "
	}
	return yamlKeyLine{
		linePrefix: linePrefix,
		indent:     indent,
		rawKey:     rawKey,
		key:        key,
		leading:    leading,
		value:      value,
		afterValue: afterValue,
		comment:    comment,
	}, true
}

func parseYAMLLine(line string) (yamlKeyLine, bool) {
	indent := leadingIndent(line)
	prefix := line[:indent]
	return parseYAMLMappingContent(line[indent:], prefix, indent)
}

func parseYAMLSequenceItemLine(line string, itemIndent int) (yamlKeyLine, bool) {
	prefix := strings.Repeat(" ", itemIndent) + "- "
	if !strings.HasPrefix(line, prefix) {
		return yamlKeyLine{}, false
	}
	return parseYAMLMappingContent(line[len(prefix):], prefix, itemIndent+2)
}

func findYAMLKeyLine(lines []string, start, end, indent int, key string, fold bool, sequenceFirst bool, itemIndent int) (int, yamlKeyLine, bool) {
	for index := start; index < end && index < len(lines); index++ {
		var info yamlKeyLine
		var ok bool
		if sequenceFirst && index == start {
			info, ok = parseYAMLSequenceItemLine(lines[index], itemIndent)
		} else {
			info, ok = parseYAMLLine(lines[index])
		}
		if !ok || info.indent != indent {
			continue
		}
		if info.key == key || (fold && equalFoldASCII(info.key, key)) {
			return index, info, true
		}
	}
	return 0, yamlKeyLine{}, false
}

func yamlEntryEnd(lines []string, index, end, indent int) int {
	info, ok := parseYAMLLine(lines[index])
	if ok && info.value != "" {
		return index + 1
	}
	if info, ok := parseYAMLSequenceItemLine(lines[index], indent-2); ok && info.value != "" {
		return index + 1
	}
	return blockEnd(lines, index, end, indent)
}

func replaceStringLines(lines []string, start, end int, block []string) []string {
	out := make([]string, 0, len(lines)-(end-start)+len(block))
	out = append(out, lines[:start]...)
	out = append(out, block...)
	out = append(out, lines[end:]...)
	return out
}

func equalStringSlices(left, right []string) bool {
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

func duplicateModelID(models []any) (string, bool) {
	seen := make(map[string]bool)
	for _, raw := range models {
		var id string
		switch typed := raw.(type) {
		case *Map:
			if typed != nil {
				id, _ = typed.GetString("id")
			}
		case string:
			id = typed
		}
		if id == "" {
			continue
		}
		if seen[id] {
			return id, true
		}
		seen[id] = true
	}
	return "", false
}

func splitFlowSequenceItems(value string) []string {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, "[") || !strings.HasSuffix(value, "]") {
		return nil
	}
	inner := value[1 : len(value)-1]
	var items []string
	start := 0
	depth := 0
	inSingle := false
	inDouble := false
	escaped := false
	for index := 0; index < len(inner); index++ {
		ch := inner[index]
		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if ch == '\'' {
				if index+1 < len(inner) && inner[index+1] == '\'' {
					index++
					continue
				}
				inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '[', '{':
			depth++
		case ']', '}':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				items = append(items, strings.TrimSpace(inner[start:index]))
				start = index + 1
			}
		}
	}
	last := strings.TrimSpace(inner[start:])
	if last != "" {
		items = append(items, last)
	}
	return items
}

func decodeYAMLScalarToken(token string) (string, bool) {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" || strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		return "", false
	}
	if strings.HasPrefix(trimmed, "'") && strings.HasSuffix(trimmed, "'") && len(trimmed) >= 2 {
		return strings.ReplaceAll(trimmed[1:len(trimmed)-1], "''", "'"), true
	}
	var node yaml.Node
	if err := yaml.Unmarshal([]byte("value: "+trimmed), &node); err == nil && len(node.Content) == 1 && len(node.Content[0].Content) >= 2 {
		scalar := node.Content[0].Content[1]
		if scalar.Kind == yaml.ScalarNode {
			return scalar.Value, true
		}
	}
	return "", false
}

func flowScalarTokens(value string) map[string][]string {
	items := splitFlowSequenceItems(value)
	if items == nil {
		return nil
	}
	out := make(map[string][]string)
	for _, item := range items {
		decoded, ok := decodeYAMLScalarToken(item)
		if !ok {
			continue
		}
		out[decoded] = append(out[decoded], item)
	}
	return out
}

func dumpYAMLModelsWithRawScalars(models []any, indent int, rawTokens map[string][]string) []string {
	queues := make(map[string][]string, len(rawTokens))
	for key, tokens := range rawTokens {
		queues[key] = append([]string(nil), tokens...)
	}
	out := make([]string, 0, len(models))
	for _, raw := range models {
		if scalar, ok := raw.(string); ok && len(queues[scalar]) > 0 {
			token := queues[scalar][0]
			queues[scalar] = queues[scalar][1:]
			out = append(out, strings.Repeat(" ", indent)+"- "+token)
			continue
		}
		out = append(out, dumpYAMLItems([]any{raw}, indent)...)
	}
	return out
}

func yamlEmptyFlowMapping(node *yaml.Node) bool {
	return node != nil && node.Kind == yaml.MappingNode && node.Style&yaml.FlowStyle != 0 && len(node.Content) == 0
}

func yamlReplaceKeyLineWithBlock(lines []string, keyLine, indent int, mapping *Map) []string {
	block := dumpYAMLBlock(mapping, indent)
	if len(block) == 0 {
		return lines
	}
	if info, ok := parseYAMLLine(lines[keyLine]); ok && info.comment != "" {
		block[0] = strings.TrimRight(block[0], " ") + " " + info.comment
	}
	return replaceLineRange(lines, keyLine, keyLine+1, block)
}

func formatYAMLString(value string) string {
	if yamlPlainSafe(value) {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func yamlPlainSafe(value string) bool {
	if value == "" || strings.TrimSpace(value) != value {
		return false
	}
	switch strings.ToLower(value) {
	case "null", "~", "true", "false", "yes", "no", "on", "off":
		return false
	}
	if strings.ContainsRune("-?:,[]{}#&*!|>'\"%@`", rune(value[0])) {
		return false
	}
	if strings.Contains(value, ": ") || strings.HasSuffix(value, ":") || strings.Contains(value, " #") ||
		strings.ContainsAny(value, "\n\r\t") {
		return false
	}
	if _, err := strconv.ParseFloat(value, 64); err == nil {
		return false
	}
	return true
}

func formatYAMLValue(value any) string {
	switch typed := value.(type) {
	case nil:
		return "null"
	case bool:
		return strconv.FormatBool(typed)
	case int:
		return strconv.Itoa(typed)
	case int64:
		return strconv.FormatInt(typed, 10)
	case float64:
		return strconv.FormatFloat(typed, 'g', -1, 64)
	case JsExpr:
		return "!!js '" + strings.ReplaceAll(string(typed), "'", "''") + "'"
	case string:
		return formatYAMLString(typed)
	case []string:
		parts := make([]string, len(typed))
		for index, item := range typed {
			parts[index] = formatYAMLValue(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case []any:
		parts := make([]string, len(typed))
		for index, item := range typed {
			parts[index] = formatYAMLValue(item)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	default:
		return formatYAMLString(fmt.Sprint(typed))
	}
}

func yamlNumberValue(value any) (int64, float64, bool, bool) {
	switch typed := value.(type) {
	case int:
		return int64(typed), float64(typed), true, true
	case int64:
		return typed, float64(typed), true, true
	case float64:
		return 0, typed, false, true
	default:
		return 0, 0, false, false
	}
}

func yamlValuesEqual(left, right any) bool {
	if li, lf, lint, lok := yamlNumberValue(left); lok {
		if ri, rf, rint, rok := yamlNumberValue(right); rok {
			if lint && rint {
				return li == ri
			}
			return lf == rf
		}
		return false
	}
	switch typed := left.(type) {
	case nil:
		return right == nil
	case bool:
		other, ok := right.(bool)
		return ok && typed == other
	case string:
		if _, isExpr := right.(JsExpr); isExpr {
			return false
		}
		other, ok := right.(string)
		return ok && typed == other
	case JsExpr:
		other, ok := right.(JsExpr)
		return ok && typed == other
	case []any:
		other, ok := right.([]any)
		if !ok || len(typed) != len(other) {
			return false
		}
		for index := range typed {
			if !yamlValuesEqual(typed[index], other[index]) {
				return false
			}
		}
		return true
	case []string:
		other, ok := right.([]any)
		if !ok || len(typed) != len(other) {
			return false
		}
		for index := range typed {
			if !yamlValuesEqual(typed[index], other[index]) {
				return false
			}
		}
		return true
	case *Map:
		other, ok := right.(*Map)
		if !ok || typed == nil || other == nil {
			return typed == other
		}
		if len(typed.keys) != len(other.keys) {
			return false
		}
		for index, key := range typed.keys {
			if other.keys[index] != key {
				return false
			}
			if !yamlValuesEqual(typed.vals[key], other.vals[key]) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(left, right)
	}
}

func yamlMappingAppendIndex(lines []string, start, end, indent int) int {
	endTrim := end
	for endTrim > start && strings.TrimSpace(lines[endTrim-1]) == "" {
		endTrim--
	}
	if endTrim <= start {
		return start
	}
	lastKey := -1
	for index := start; index < endTrim; index++ {
		if info, ok := parseYAMLLine(lines[index]); ok && info.indent == indent {
			lastKey = index
		}
	}
	if lastKey < 0 {
		return start
	}
	entryEnd := yamlEntryEnd(lines, lastKey, endTrim, indent)
	if entryEnd > endTrim {
		entryEnd = endTrim
	}
	return entryEnd
}

func yamlTopInsertIndex(lines []string, start, end int) int {
	index := start
	for index < end {
		trimmed := strings.TrimSpace(lines[index])
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			index++
			continue
		}
		break
	}
	return index
}

func yamlSetScalarLine(lines []string, start, end, indent int, key, newValue string, fold bool) []string {
	index, info, ok := findYAMLKeyLine(lines, start, end, indent, key, fold, false, 0)
	if !ok {
		return lines
	}
	entryEnd := yamlEntryEnd(lines, index, end, indent)
	return replaceStringLines(lines, index, entryEnd, []string{info.render(newValue)})
}

func yamlInsertScalarLine(lines []string, insertAt int, indent int, key, newValue string) []string {
	line := strings.Repeat(" ", indent) + key + ": " + newValue
	return insertLinesAt(lines, insertAt, []string{line})
}

func yamlRemoveKeyLine(lines []string, start, end, indent int, key string, fold bool) ([]string, bool) {
	index, info, ok := findYAMLKeyLine(lines, start, end, indent, key, fold, false, 0)
	if !ok {
		return lines, false
	}
	entryEnd := yamlEntryEnd(lines, index, end, indent)
	var replacement []string
	if info.comment != "" {
		replacement = append(replacement, strings.Repeat(" ", indent)+info.comment)
	}
	return replaceStringLines(lines, index, entryEnd, replacement), true
}

func patchProviderBody(body []string, fieldIndent int, provider *Map) ([]string, error) {
	upsertString := func(key string, present bool) {
		value, _ := provider.GetString(key)
		_, info, ok := findYAMLKeyLine(body, 0, len(body), fieldIndent, key, false, false, 0)
		if !present {
			if ok {
				body, _ = yamlRemoveKeyLine(body, 0, len(body), fieldIndent, key, false)
			}
			return
		}
		if ok {
			if parseScalar(info.value) == value {
				return
			}
			body = yamlSetScalarLine(body, 0, len(body), fieldIndent, key, formatYAMLValue(value), false)
			return
		}
		insertAt := yamlTopInsertIndex(body, 0, len(body))
		body = yamlInsertScalarLine(body, insertAt, fieldIndent, key, formatYAMLValue(value))
	}
	_, hasKey := provider.Get("apiKeyEnv")
	upsertString("apiKeyEnv", hasKey)
	upsertString("baseURL", true)
	upsertString("api", true)

	modelsValue, hasModels := provider.Get("models")
	desiredModels, _ := modelsValue.([]any)
	if duplicateID, duplicate := duplicateModelID(desiredModels); duplicate {
		return nil, fmt.Errorf("duplicate model id %q in models block", duplicateID)
	}
	index, info, hasModelsLine := findYAMLKeyLine(body, 0, len(body), fieldIndent, "models", false, false, 0)
	if !hasModels || len(desiredModels) == 0 {
		if hasModelsLine {
			entryEnd := yamlEntryEnd(body, index, len(body), fieldIndent)
			var replacement []string
			if info.comment != "" {
				replacement = append(replacement, strings.Repeat(" ", fieldIndent)+info.comment)
			}
			// Removing a strict models list must not lose user comments inside
			// the removed block; keep them as standalone comments.
			for _, comment := range yamlCommentTokens(strings.Join(body[index+1:entryEnd], "\n")) {
				replacement = append(replacement, strings.Repeat(" ", fieldIndent)+comment)
			}
			body = replaceStringLines(body, index, entryEnd, replacement)
		}
	} else if !hasModelsLine {
		insertAt := yamlMappingAppendIndex(body, 0, len(body), fieldIndent)
		block := append([]string{strings.Repeat(" ", fieldIndent) + "models:"}, dumpYAMLItems(desiredModels, fieldIndent+2)...)
		body = insertLinesAt(body, insertAt, block)
	} else if info.value != "" {
		header := strings.Repeat(" ", fieldIndent) + "models:"
		if info.comment != "" {
			header += " " + info.comment
		}
		block := append([]string{header}, dumpYAMLModelsWithRawScalars(desiredModels, fieldIndent+2, flowScalarTokens(info.value))...)
		body = replaceStringLines(body, index, index+1, block)
	} else {
		entryEnd := yamlEntryEnd(body, index, len(body), fieldIndent)
		innerEnd := entryEnd
		var trailing []string
		for innerEnd > index+1 && strings.TrimSpace(body[innerEnd-1]) == "" {
			innerEnd--
			trailing = append([]string{body[innerEnd]}, trailing...)
		}
		children := append([]string(nil), body[index+1:innerEnd]...)
		patched, err := patchYAMLModelsBlock(children, fieldIndent+2, desiredModels)
		if err != nil {
			return nil, err
		}
		replacement := append(patched, trailing...)
		body = replaceStringLines(body, index+1, entryEnd, replacement)
	}
	return body, nil
}

func patchYAMLModelsBlock(children []string, defaultItemIndent int, desired []any) ([]string, error) {
	joined := strings.Join(children, "\n")
	var sequence *yaml.Node
	if strings.TrimSpace(joined) != "" {
		root, err := parseYAMLNode(joined)
		if err != nil {
			return nil, fmt.Errorf("cannot parse models block: %w", err)
		}
		if root != nil {
			if root.Kind != yaml.SequenceNode {
				return nil, fmt.Errorf("models block is not a YAML list")
			}
			sequence = root
		}
	}
	var starts []int
	var nodes []*yaml.Node
	if sequence != nil {
		for _, child := range sequence.Content {
			start := yamlSequenceItemStartLine(children, child)
			if start < 0 || start >= len(children) {
				return nil, fmt.Errorf("cannot locate model item in models block")
			}
			starts = append(starts, start)
			nodes = append(nodes, child)
		}
	}
	itemIndent := defaultItemIndent
	if len(starts) > 0 {
		itemIndent = leadingIndent(children[starts[0]])
	}

	type modelSpan struct {
		start       int
		end         int
		id          string
		parsed      *Map
		scalar      bool
		scalarValue string
	}
	spans := make([]modelSpan, 0, len(starts))
	seenIDs := make(map[string]bool)
	for index, start := range starts {
		end := len(children)
		if index+1 < len(starts) {
			end = starts[index+1]
		}
		node := nodes[index]
		if node != nil && node.Kind == yaml.ScalarNode {
			value, _ := yamlNodeScalarString(node)
			spans = append(spans, modelSpan{start: start, end: end, scalar: true, scalarValue: value})
			continue
		}
		parsed := parseItemBlock(children, start, end, itemIndent)
		if parsed == nil {
			return nil, fmt.Errorf("model sub-block at line %d cannot be parsed independently (external anchor or unsupported layout)", start+1)
		}
		id, _ := parsed.GetString("id")
		if id != "" {
			if seenIDs[id] {
				return nil, fmt.Errorf("duplicate model id %q in models block", id)
			}
			seenIDs[id] = true
		}
		spans = append(spans, modelSpan{start: start, end: end, id: id, parsed: parsed})
	}
	prefixEnd := len(children)
	if len(starts) > 0 {
		prefixEnd = starts[0]
	}
	prefix := append([]string(nil), children[:prefixEnd]...)
	spanByID := make(map[string]int, len(spans))
	for index, span := range spans {
		if span.id != "" {
			spanByID[span.id] = index
		}
	}
	used := make([]bool, len(spans))
	scalarSpans := make(map[string][]int)
	for index, span := range spans {
		if span.scalar {
			scalarSpans[span.scalarValue] = append(scalarSpans[span.scalarValue], index)
		}
	}
	out := append([]string(nil), prefix...)
	for _, raw := range desired {
		if model, ok := raw.(*Map); ok {
			id, hasID := model.GetString("id")
			if !hasID || id == "" {
				continue
			}
			if spanIndex, exists := spanByID[id]; exists {
				span := spans[spanIndex]
				split := dumpYAMLItems([]any{model}, itemIndent)
				// Strict rebuild: keep comment tokens from the replaced item as
				// standalone comments so user annotations are never silently lost.
				for _, comment := range yamlCommentTokens(strings.Join(children[span.start:span.end], "\n")) {
					split = append(split, strings.Repeat(" ", itemIndent)+comment)
				}
				out = append(out, split...)
				used[spanIndex] = true
				continue
			}
			out = append(out, dumpYAMLItems([]any{model}, itemIndent)...)
			continue
		}
		if scalar, ok := raw.(string); ok {
			if indexes := scalarSpans[scalar]; len(indexes) > 0 {
				spanIndex := indexes[0]
				scalarSpans[scalar] = indexes[1:]
				span := spans[spanIndex]
				out = append(out, children[span.start:span.end]...)
				used[spanIndex] = true
				continue
			}
			out = append(out, dumpYAMLItems([]any{scalar}, itemIndent)...)
		}
	}
	for index, span := range spans {
		if used[index] {
			continue
		}
		// Removed model entries are dropped from the strict list, but their
		// comments are retained as standalone lines.
		for _, comment := range yamlCommentTokens(strings.Join(children[span.start:span.end], "\n")) {
			out = append(out, strings.Repeat(" ", itemIndent)+comment)
		}
	}
	return out, nil
}

func patchYAMLModelItem(span []string, itemIndent int, existing *Map, desired *Map) []string {
	if existing == nil {
		return span
	}
	fieldIndent := itemIndent + 2
	patched := append([]string(nil), span...)
	for _, key := range []string{"id", "contextWindow", "maxTokens", "input"} {
		desiredValue, hasDesired := desired.Get(key)
		if !hasDesired {
			continue
		}
		existingValue, hasExisting := existing.Get(key)
		if hasExisting && yamlValuesEqual(existingValue, desiredValue) {
			continue
		}
		if key == "id" && hasExisting {
			continue
		}
		valueText := formatYAMLValue(desiredValue)
		index, info, found := findYAMLKeyLine(patched, 0, len(patched), fieldIndent, key, false, false, 0)
		if found {
			entryEnd := yamlEntryEnd(patched, index, len(patched), fieldIndent)
			patched = replaceStringLines(patched, index, entryEnd, []string{info.render(valueText)})
			continue
		}
		if index, info, found := findYAMLKeyLine(patched, 0, 1, fieldIndent, key, false, true, itemIndent); found && index == 0 {
			entryEnd := 1
			if info.value == "" {
				entryEnd = blockEnd(patched, 0, len(patched), fieldIndent)
			}
			patched = replaceStringLines(patched, 0, entryEnd, []string{info.render(valueText)})
			continue
		}
		insertAt := yamlModelFieldInsertIndex(patched, itemIndent, fieldIndent)
		patched = insertLinesAt(patched, insertAt, []string{strings.Repeat(" ", fieldIndent) + key + ": " + valueText})
	}
	return patched
}

func yamlModelFieldInsertIndex(span []string, itemIndent, fieldIndent int) int {
	lastEnd := 0
	if len(span) > 0 {
		if _, ok := parseYAMLSequenceItemLine(span[0], itemIndent); ok {
			lastEnd = 1
		}
	}
	for index := 0; index < len(span); {
		if index == 0 {
			if _, ok := parseYAMLSequenceItemLine(span[0], itemIndent); ok {
				index++
				continue
			}
		}
		info, ok := parseYAMLLine(span[index])
		if ok && info.indent == fieldIndent {
			entryEnd := yamlEntryEnd(span, index, len(span), fieldIndent)
			if entryEnd > lastEnd {
				lastEnd = entryEnd
			}
			index = entryEnd
			continue
		}
		index++
	}
	if lastEnd <= 0 {
		return 0
	}
	return lastEnd
}

func patchYAMLItemTopLevel(span []string, itemIndent int, desired *Map) []string {
	fieldIndent := itemIndent + 2
	for _, key := range []string{"id", "name"} {
		desiredValue, exists := desired.Get(key)
		if !exists {
			continue
		}
		valueText, ok := desiredValue.(string)
		if !ok {
			continue
		}
		index, info, found := findYAMLKeyLine(span, 0, len(span), fieldIndent, key, false, true, itemIndent)
		if found {
			if parseScalar(info.value) == valueText {
				continue
			}
			entryEnd := yamlEntryEnd(span, index, len(span), fieldIndent)
			span = replaceStringLines(span, index, entryEnd, []string{info.render(formatYAMLValue(valueText))})
			continue
		}
		insertAt := 1
		if len(span) == 0 {
			insertAt = 0
		}
		span = insertLinesAt(span, insertAt, []string{strings.Repeat(" ", fieldIndent) + key + ": " + formatYAMLValue(valueText)})
	}
	return span
}

func patchMCPConfigBlock(configLines []string, childIndent int, existing *Map, desired *Map) []string {
	if len(configLines) == 0 {
		return configLines
	}
	inner := append([]string(nil), configLines[1:]...)
	for _, key := range []string{"serverName", "transport", "url", "failOnStartupError"} {
		desiredValue, hasDesired := desired.Get(key)
		existingValue, hasExisting := existing.Get(key)
		if !hasDesired {
			if hasExisting {
				if updated, removed := yamlRemoveKeyLine(inner, 0, len(inner), childIndent, key, false); removed {
					inner = updated
				}
			}
			continue
		}
		if hasExisting && yamlValuesEqual(existingValue, desiredValue) {
			continue
		}
		valueText := formatYAMLValue(desiredValue)
		if _, _, found := findYAMLKeyLine(inner, 0, len(inner), childIndent, key, false, false, 0); found {
			inner = yamlSetScalarLine(inner, 0, len(inner), childIndent, key, valueText, false)
			continue
		}
		insertAt := yamlMappingAppendIndex(inner, 0, len(inner), childIndent)
		inner = yamlInsertScalarLine(inner, insertAt, childIndent, key, valueText)
	}
	inner = patchMCPHeaders(inner, childIndent, existing, desired)
	return append([]string{configLines[0]}, inner...)
}

func patchMCPHeaders(inner []string, configIndent int, existing *Map, desired *Map) []string {
	headerIndent := configIndent + 2
	existingHeaders, _ := existing.Get("headers")
	existingHeaderMap, _ := existingHeaders.(*Map)
	desiredHeaders, hasDesiredHeaders := desired.Get("headers")
	desiredHeaderMap, _ := desiredHeaders.(*Map)
	index, info, found := findYAMLKeyLine(inner, 0, len(inner), configIndent, "headers", false, false, 0)
	if !hasDesiredHeaders || desiredHeaderMap == nil || desiredHeaderMap.Len() == 0 {
		if !found {
			return inner
		}
		entryEnd := yamlEntryEnd(inner, index, len(inner), configIndent)
		var kept []string
		if info.comment != "" {
			kept = append(kept, strings.Repeat(" ", configIndent)+info.comment)
		}
		for _, line := range inner[index+1 : entryEnd] {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "#") {
				kept = append(kept, line)
				continue
			}
			if authInfo, ok := parseYAMLLine(line); ok && authInfo.comment != "" && equalFoldASCII(authInfo.key, "Authorization") {
				kept = append(kept, strings.Repeat(" ", authInfo.indent)+authInfo.comment)
			}
		}
		return replaceStringLines(inner, index, entryEnd, kept)
	}
	if !found {
		var block []string
		block = append(block, strings.Repeat(" ", configIndent)+"headers:")
		block = append(block, dumpYAMLItems(desiredHeaderMap, headerIndent)...)
		insertAt := yamlMappingAppendIndex(inner, 0, len(inner), configIndent)
		return insertLinesAt(inner, insertAt, block)
	}
	if info.value != "" {
		var block []string
		block = append(block, strings.Repeat(" ", configIndent)+"headers:"+info.comment)
		block = append(block, dumpYAMLItems(desiredHeaderMap, headerIndent)...)
		return replaceStringLines(inner, index, index+1, block)
	}
	entryEnd := yamlEntryEnd(inner, index, len(inner), configIndent)
	headerChildren := append([]string(nil), inner[index+1:entryEnd]...)
	desiredAuth, hasDesiredAuth := findMapKeyFold(desiredHeaderMap, "Authorization")
	authIndex := -1
	var authInfo yamlKeyLine
	for childIndex, line := range headerChildren {
		childInfo, ok := parseYAMLLine(line)
		if ok && childInfo.indent == headerIndent && equalFoldASCII(childInfo.key, "Authorization") {
			authIndex = childIndex
			authInfo = childInfo
			break
		}
	}
	if hasDesiredAuth {
		valueText := formatYAMLValue(desiredAuth)
		existingAuth, hasExistingAuth := findMapKeyFold(existingHeaderMap, "Authorization")
		needsUpdate := !hasExistingAuth || !yamlValuesEqual(existingAuth, desiredAuth) || authIndex < 0
		if !needsUpdate {
			return inner
		}
		if authIndex >= 0 {
			headerChildren[authIndex] = authInfo.render(valueText)
		} else {
			insertAt := yamlMappingAppendIndex(headerChildren, 0, len(headerChildren), headerIndent)
			headerChildren = insertLinesAt(headerChildren, insertAt,
				[]string{strings.Repeat(" ", headerIndent) + "Authorization: " + valueText})
		}
		return replaceStringLines(inner, index+1, entryEnd, headerChildren)
	}
	if authIndex < 0 {
		return inner
	}
	var replacement []string
	authEntryEnd := yamlEntryEnd(headerChildren, authIndex, len(headerChildren), headerIndent)
	if authInfo.comment != "" {
		replacement = append(replacement, strings.Repeat(" ", headerIndent)+authInfo.comment)
	}
	headerChildren = replaceStringLines(headerChildren, authIndex, authEntryEnd, replacement)
	remainingKeys := 0
	for _, line := range headerChildren {
		lineInfo, ok := parseYAMLLine(line)
		if ok && lineInfo.indent == headerIndent {
			remainingKeys++
		}
	}
	if remainingKeys == 0 {
		var kept []string
		if info.comment != "" {
			kept = append(kept, strings.Repeat(" ", configIndent)+info.comment)
		}
		for _, line := range headerChildren {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				kept = append(kept, line)
			}
		}
		return replaceStringLines(inner, index, entryEnd, kept)
	}
	return replaceStringLines(inner, index+1, entryEnd, headerChildren)
}

func findMapKeyFold(mapping *Map, key string) (any, bool) {
	if mapping == nil {
		return nil, false
	}
	if value, ok := mapping.Get(key); ok {
		return value, true
	}
	for _, existingKey := range mapping.keys {
		if equalFoldASCII(existingKey, key) {
			return mapping.vals[existingKey], true
		}
	}
	return nil, false
}

func patchMCPItemBlock(span []string, itemIndent int, existing *Map, desired *Map) ([]string, bool, bool) {
	if existing == nil || desired == nil {
		return span, false, false
	}
	original := append([]string(nil), span...)
	span = patchYAMLItemTopLevel(span, itemIndent, desired)
	var configIndex int
	var configInfo yamlKeyLine
	var found bool
	fieldIndent := itemIndent + 2
	configIndex, configInfo, found = findYAMLKeyLine(span, 0, len(span), fieldIndent, "config", false, false, 0)
	if !found || configInfo.value != "" {
		return original, false, false
	}
	configEnd := yamlEntryEnd(span, configIndex, len(span), fieldIndent)
	configLines := append([]string(nil), span[configIndex:configEnd]...)
	var trailing []string
	innerEnd := len(configLines)
	for innerEnd > 1 && strings.TrimSpace(configLines[innerEnd-1]) == "" {
		innerEnd--
		trailing = append([]string{configLines[innerEnd]}, trailing...)
	}
	configLines = append(configLines[:innerEnd], trailing...)
	// Keep trailing blank lines outside the patched config inner mapping.
	bodyEnd := len(configLines) - len(trailing)
	configHeader := configLines[0]
	configBody := append([]string(nil), configLines[1:bodyEnd]...)
	desiredConfigVal, _ := desired.Get("config")
	desiredConfig, _ := desiredConfigVal.(*Map)
	existingConfigVal, _ := existing.Get("config")
	existingConfig, _ := existingConfigVal.(*Map)
	if desiredConfig == nil {
		return original, false, false
	}
	patchedBody := patchMCPConfigBlock(append([]string{configHeader}, configBody...), fieldIndent+2, existingConfig, desiredConfig)
	// The helper returns the config header followed by patched children.
	patchedConfigLines := append([]string(nil), patchedBody...)
	patchedConfigLines = append(patchedConfigLines, configLines[bodyEnd:]...)
	span = replaceStringLines(span, configIndex, configEnd, patchedConfigLines)
	return span, !equalStringSlices(original, span), true
}
