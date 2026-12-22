package render

import (
	"fmt"
	"strings"

	toml "github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
)

// This file is the only place that touches go-toml's unstable AST parser.
// The dependency is pinned in go.mod; when upgrading go-toml/v2, rerun the
// renderer fixtures and tests because the unstable API and error messages may
// change.

// validateTOMLSyntax walks every expression through the unstable parser.
func validateTOMLSyntax(text string) error {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	parser := &unstable.Parser{}
	parser.Reset([]byte(text))
	for parser.NextExpression() {
		_ = parser.Expression()
	}
	if err := parser.Error(); err != nil {
		return err
	}
	return nil
}

// parseTOMLDocument validates TOML syntax and semantics (duplicate keys,
// conflicting tables) and returns the decoded top-level table.
func parseTOMLDocument(text string) (map[string]any, error) {
	if strings.TrimSpace(text) == "" {
		return map[string]any{}, nil
	}
	if err := validateTOMLSyntax(text); err != nil {
		return nil, err
	}
	out := map[string]any{}
	if err := toml.Unmarshal([]byte(text), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// tomlValueString renders a decoded TOML value in TOML syntax. Decoded tables
// are emitted as inline tables with sorted keys for deterministic output.
func tomlValueString(value any) string {
	switch typed := value.(type) {
	case string:
		return tomlString(typed)
	case bool:
		if typed {
			return "true"
		}
		return "false"
	case int64:
		return fmt.Sprintf("%d", typed)
	case int:
		return fmt.Sprintf("%d", typed)
	case float64:
		return fmt.Sprintf("%v", typed)
	case []any:
		parts := make([]string, 0, len(typed))
		for _, item := range typed {
			parts = append(parts, tomlValueString(item))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sortStrings(keys)
		parts := make([]string, 0, len(keys))
		for _, key := range keys {
			parts = append(parts, tomlKeyString(key)+" = "+tomlValueString(typed[key]))
		}
		return "{ " + strings.Join(parts, ", ") + " }"
	default:
		return tomlString(fmt.Sprintf("%v", typed))
	}
}

func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}

type tomlEntryKind int

const (
	tomlEntryOther tomlEntryKind = iota
	tomlEntryInlineTable
)

// tomlASTEntry is a key/value expression from the parser AST together with
// its effective full key path and byte ranges in the source document.
type tomlInlinePart struct {
	Key     string
	Start   int
	End     int
	Comment bool
}

type tomlASTEntry struct {
	Path           []string
	KeyParts       []string
	TablePath      []string
	ValueStart     int
	ValueEnd       int
	StatementStart int
	StatementEnd   int
	ValueKind      tomlEntryKind
	InlineParts    []tomlInlinePart
	Table          *tomlASTTable
}

type tomlASTTable struct {
	Path        []string
	HeaderStart int
	HeaderEnd   int
	SectionEnd  int
	Array       bool
}

type tomlASTDocument struct {
	text    string
	entries []*tomlASTEntry
	tables  []*tomlASTTable
	byPath  map[string]*tomlASTTable
}

func tomlPathKey(parts []string) string {
	return strings.Join(parts, "\x00")
}

func copyStringSlice(values []string) []string {
	if values == nil {
		return nil
	}
	out := make([]string, len(values))
	copy(out, values)
	return out
}

func tomlLineStart(text string, offset int) int {
	if offset < 0 {
		offset = 0
	}
	if offset > len(text) {
		offset = len(text)
	}
	index := strings.LastIndexByte(text[:offset], '\n')
	if index < 0 {
		return 0
	}
	return index + 1
}

func tomlLineEndIncludingNewline(text string, offset int) int {
	if offset < 0 {
		offset = 0
	}
	if offset > len(text) {
		offset = len(text)
	}
	index := strings.IndexByte(text[offset:], '\n')
	if index < 0 {
		return len(text)
	}
	return offset + index + 1
}

func tomlNodeKeyParts(node *unstable.Node) []string {
	var parts []string
	iterator := node.Key()
	for iterator.Next() {
		keyNode := iterator.Node()
		if keyNode == nil {
			continue
		}
		parts = append(parts, string(keyNode.Data))
	}
	return parts
}

func tomlNodeRange(node *unstable.Node) (int, int) {
	if node == nil {
		return 0, 0
	}
	start := int(node.Raw.Offset)
	return start, start + int(node.Raw.Length)
}

// parseTOMLForEdit walks the TOML AST and records key paths plus exact byte
// spans. It is the only unstable-parser consumer; callers edit byte ranges
// instead of matching lines.
func parseTOMLForEdit(text string) (*tomlASTDocument, error) {
	document := &tomlASTDocument{
		text:   text,
		byPath: make(map[string]*tomlASTTable),
	}
	if strings.TrimSpace(text) == "" {
		return document, nil
	}
	data := []byte(text)
	parser := &unstable.Parser{KeepComments: true}
	parser.Reset(data)
	var currentTable *tomlASTTable
	for parser.NextExpression() {
		expression := parser.Expression()
		if expression == nil {
			continue
		}
		switch expression.Kind {
		case unstable.Table, unstable.ArrayTable:
			parts := tomlNodeKeyParts(expression)
			if len(parts) == 0 {
				continue
			}
			firstStart := 0
			iterator := expression.Key()
			if iterator.Next() {
				firstStart, _ = tomlNodeRange(iterator.Node())
			}
			table := &tomlASTTable{
				Path:        parts,
				HeaderStart: tomlLineStart(text, firstStart),
				HeaderEnd:   tomlLineEndIncludingNewline(text, firstStart),
				SectionEnd:  len(text),
				Array:       expression.Kind == unstable.ArrayTable,
			}
			document.tables = append(document.tables, table)
			if _, exists := document.byPath[tomlPathKey(parts)]; !exists {
				document.byPath[tomlPathKey(parts)] = table
			}
			currentTable = table
		case unstable.KeyValue:
			keyParts := tomlNodeKeyParts(expression)
			if len(keyParts) == 0 {
				continue
			}
			valueNode := expression.Value()
			if valueNode == nil {
				continue
			}
			valueStart, _ := tomlNodeRange(valueNode)
			expressionStart, expressionEnd := tomlNodeRange(expression)
			if valueStart < expressionStart {
				valueStart = expressionStart
			}
			if expressionEnd < valueStart {
				expressionEnd = valueStart
			}
			entry := &tomlASTEntry{
				KeyParts:       keyParts,
				ValueStart:     valueStart,
				ValueEnd:       expressionEnd,
				StatementStart: tomlLineStart(text, expressionStart),
				StatementEnd:   tomlLineEndIncludingNewline(text, expressionEnd),
				Table:          currentTable,
			}
			if currentTable != nil {
				entry.TablePath = copyStringSlice(currentTable.Path)
				entry.Path = append(copyStringSlice(currentTable.Path), keyParts...)
			} else {
				entry.Path = copyStringSlice(keyParts)
			}
			if valueNode.Kind == unstable.InlineTable {
				entry.ValueKind = tomlEntryInlineTable
				for child := valueNode.Child(); child != nil; child = child.Next() {
					start, end := tomlNodeRange(child)
					switch child.Kind {
					case unstable.KeyValue:
						keys := tomlNodeKeyParts(child)
						if len(keys) == 0 {
							continue
						}
						entry.InlineParts = append(entry.InlineParts, tomlInlinePart{
							Key:   strings.Join(keys, "."),
							Start: start,
							End:   end,
						})
					case unstable.Comment:
						entry.InlineParts = append(entry.InlineParts, tomlInlinePart{
							Start:   start,
							End:     end,
							Comment: true,
						})
					}
				}
			}
			document.entries = append(document.entries, entry)
		}
	}
	if err := parser.Error(); err != nil {
		return nil, err
	}
	for index, table := range document.tables {
		if index+1 < len(document.tables) {
			table.SectionEnd = document.tables[index+1].HeaderStart
		}
	}
	return document, nil
}
