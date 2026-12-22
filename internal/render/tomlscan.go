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
