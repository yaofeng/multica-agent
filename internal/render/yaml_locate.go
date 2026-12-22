package render

import (
	"strings"

	"go.yaml.in/yaml/v3"
)

// parseYAMLNode parses text into a yaml.Node tree for locating direct
// parent/child relationships. Callers that need duplicate-key and JS-tag
// validation still call ensurePatchList/parseYAML first.
func parseYAMLNode(text string) (*yaml.Node, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	var document yaml.Node
	if err := yaml.Unmarshal([]byte(text), &document); err != nil {
		return nil, err
	}
	if document.Kind == yaml.DocumentNode {
		if len(document.Content) == 0 {
			return nil, nil
		}
		return document.Content[0], nil
	}
	return &document, nil
}

func isSequenceDashLine(line string) bool {
	trimmed := strings.TrimLeft(line, " \t")
	return trimmed == "-" || strings.HasPrefix(trimmed, "- ")
}

func yamlSequenceItemStartLine(lines []string, item *yaml.Node) int {
	if item == nil {
		return -1
	}
	candidate := item.Line - 1
	if candidate >= 0 && candidate < len(lines) && isSequenceDashLine(lines[candidate]) {
		return candidate
	}
	// A sequence entry whose mapping starts on the line after its dash, for
	// example `- &anchor` followed by indented keys.
	keyIndent := item.Column - 1
	for cursor := candidate - 1; cursor >= 0 && cursor >= candidate-8; cursor-- {
		line := lines[cursor]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := leadingIndent(line)
		if isSequenceDashLine(line) && indent <= keyIndent {
			return cursor
		}
		if indent < keyIndent {
			break
		}
	}
	if candidate < 0 {
		return 0
	}
	return candidate
}

func yamlMappingLookup(mapping *yaml.Node, key string) (*yaml.Node, bool) {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil, false
	}
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		if mapping.Content[index].Value == key {
			return mapping.Content[index+1], true
		}
	}
	return nil, false
}

func yamlNodeScalarString(node *yaml.Node) (string, bool) {
	if node == nil {
		return "", false
	}
	for node.Kind == yaml.AliasNode && node.Alias != nil {
		node = node.Alias
	}
	if node.Kind != yaml.ScalarNode {
		return "", false
	}
	return node.Value, true
}

func yamlDirectScalar(mapping *yaml.Node, key string) (string, bool) {
	value, ok := yamlMappingLookup(mapping, key)
	if !ok {
		return "", false
	}
	return yamlNodeScalarString(value)
}

type yamlKeySpan struct {
	keyLine int
	endLine int
	indent  int
	value   *yaml.Node
}

func yamlMappingKeySpan(lines []string, mapping *yaml.Node, mappingEnd int, key string) (yamlKeySpan, bool) {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return yamlKeySpan{}, false
	}
	if mappingEnd > len(lines) {
		mappingEnd = len(lines)
	}
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		keyNode := mapping.Content[index]
		if keyNode.Value != key {
			continue
		}
		keyLine := keyNode.Line - 1
		if keyLine < 0 || keyLine >= len(lines) {
			return yamlKeySpan{}, false
		}
		indent := keyNode.Column - 1
		if indent < 0 {
			indent = leadingIndent(lines[keyLine])
		}
		endLine := mappingEnd
		for sibling := 0; sibling+1 < len(mapping.Content); sibling += 2 {
			siblingLine := mapping.Content[sibling].Line - 1
			if siblingLine > keyLine && siblingLine < endLine {
				endLine = siblingLine
			}
		}
		if endLine <= keyLine {
			endLine = keyLine + 1
		}
		return yamlKeySpan{
			keyLine: keyLine,
			endLine: endLine,
			indent:  indent,
			value:   mapping.Content[index+1],
		}, true
	}
	return yamlKeySpan{}, false
}

type yamlEntrySpan struct {
	index int
	node  *yaml.Node
	start int
	end   int
	id    string
	hasID bool
}

func yamlTopLevelEntries(lines []string, root *yaml.Node) []yamlEntrySpan {
	if root == nil || root.Kind != yaml.SequenceNode {
		return nil
	}
	entries := make([]yamlEntrySpan, 0, len(root.Content))
	for index, item := range root.Content {
		start := yamlSequenceItemStartLine(lines, item)
		if start < 0 || start >= len(lines) {
			continue
		}
		entries = append(entries, yamlEntrySpan{index: index, node: item, start: start})
	}
	for index := range entries {
		if index+1 < len(entries) {
			entries[index].end = entries[index+1].start
		} else {
			entries[index].end = len(lines)
		}
		if id, ok := yamlDirectScalar(entries[index].node, "id"); ok {
			entries[index].id = id
			entries[index].hasID = true
		}
	}
	return entries
}

type yamlMCPItemSpan struct {
	start      int
	end        int
	indent     int
	node       *yaml.Node
	id         string
	hasID      bool
	serverName string
	hasServer  bool
}

func yamlMCPItemSpans(lines []string, root *yaml.Node) []yamlMCPItemSpan {
	if root == nil || root.Kind != yaml.SequenceNode {
		return nil
	}
	topEntries := yamlTopLevelEntries(lines, root)
	var spans []yamlMCPItemSpan
	for _, entry := range topEntries {
		insertValue, ok := yamlMappingLookup(entry.node, "insert")
		if !ok || insertValue == nil {
			continue
		}
		for insertValue.Kind == yaml.AliasNode && insertValue.Alias != nil {
			insertValue = insertValue.Alias
		}
		if insertValue.Kind != yaml.SequenceNode {
			continue
		}
		insertSpan, hasInsertSpan := yamlMappingKeySpan(lines, entry.node, entry.end, "insert")
		insertEnd := entry.end
		if hasInsertSpan {
			insertEnd = insertSpan.endLine
		}
		for _, item := range insertValue.Content {
			start := yamlSequenceItemStartLine(lines, item)
			if start < 0 || start >= len(lines) || start >= insertEnd {
				continue
			}
			span := yamlMCPItemSpan{start: start, indent: leadingIndent(lines[start]), node: item}
			if id, ok := yamlDirectScalar(item, "id"); ok {
				span.id = id
				span.hasID = true
			}
			if configNode, ok := yamlMappingLookup(item, "config"); ok {
				if serverName, ok := yamlDirectScalar(configNode, "serverName"); ok {
					span.serverName = serverName
					span.hasServer = true
				}
			}
			spans = append(spans, span)
		}
	}
	for index := range spans {
		// End at the next item in the same insert sequence or at the insert
		// block end. Spans from different top-level entries never overlap.
		end := len(lines)
		for next := index + 1; next < len(spans); next++ {
			if spans[next].start > spans[index].start {
				end = spans[next].start
				break
			}
		}
		// If the next top-level entry starts before the next insert item, stop
		// at that entry instead.
		for _, entry := range topEntries {
			if entry.start > spans[index].start && entry.start < end {
				end = entry.start
			}
		}
		spans[index].end = end
		if spans[index].end <= spans[index].start {
			spans[index].end = spans[index].start + 1
		}
	}
	return spans
}

func yamlMappingChildIndent(mapping *yaml.Node, parentIndent int) int {
	if mapping != nil && mapping.Kind == yaml.MappingNode && len(mapping.Content) > 0 {
		if indent := mapping.Content[0].Column - 1; indent > parentIndent {
			return indent
		}
	}
	return parentIndent + 2
}

func yamlMappingChildInsertIndex(lines []string, mapping *yaml.Node, mappingEnd, childIndent int) int {
	if mapping == nil || mapping.Kind != yaml.MappingNode || len(mapping.Content) == 0 {
		return -1
	}
	lastKeyLine := -1
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		line := mapping.Content[index].Line - 1
		if line > lastKeyLine {
			lastKeyLine = line
		}
	}
	if lastKeyLine < 0 || lastKeyLine >= len(lines) {
		return -1
	}
	if mappingEnd > len(lines) {
		mappingEnd = len(lines)
	}
	end := yamlEntryEnd(lines, lastKeyLine, mappingEnd, childIndent)
	if end < lastKeyLine+1 {
		end = lastKeyLine + 1
	}
	if end > mappingEnd {
		end = mappingEnd
	}
	return end
}

func yamlScalarIsNull(node *yaml.Node) bool {
	if node == nil || node.Kind != yaml.ScalarNode || node.Style&yaml.FlowStyle != 0 {
		return false
	}
	return node.ShortTag() == "!!null"
}
