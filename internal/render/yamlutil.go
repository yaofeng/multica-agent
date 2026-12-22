package render

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// parseYAML decodes a YAML document into *Map / []any / scalar values. DSH's
// `!!js` tag is preserved as JsExpr; every other unknown tag is treated as a
// plain string.
func parseYAML(text string) (any, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	var document yaml.Node
	if err := yaml.Unmarshal([]byte(text), &document); err != nil {
		return nil, err
	}
	if document.Kind == 0 {
		return nil, nil
	}
	return nodeValue(&document, make(map[*yaml.Node]bool))
}

func nodeValue(node *yaml.Node, active map[*yaml.Node]bool) (any, error) {
	if node == nil {
		return nil, nil
	}
	if active[node] {
		return nil, fmt.Errorf("cyclic YAML alias")
	}
	active[node] = true
	defer delete(active, node)
	if node.Kind != yaml.ScalarNode && (isJsTag(node.Tag) || isJsTag(node.ShortTag())) {
		return nil, fmt.Errorf("non-scalar JS tag %q is not supported", node.Tag)
	}
	switch node.Kind {
	case yaml.DocumentNode:
		if len(node.Content) == 0 {
			return nil, nil
		}
		return nodeValue(node.Content[0], active)
	case yaml.AliasNode:
		if node.Alias == nil {
			return nil, fmt.Errorf("YAML alias has no target")
		}
		return nodeValue(node.Alias, active)
	case yaml.MappingNode:
		out := NewMap()
		seen := make(map[string]bool)
		for index := 0; index+1 < len(node.Content); index += 2 {
			keyNode := node.Content[index]
			valueNode := node.Content[index+1]
			key := keyNode.Value
			if seen[key] {
				return nil, fmt.Errorf("duplicate mapping key %q", key)
			}
			seen[key] = true
			value, err := nodeValue(valueNode, active)
			if err != nil {
				return nil, err
			}
			out.Set(key, value)
		}
		return out, nil
	case yaml.SequenceNode:
		out := make([]any, 0, len(node.Content))
		for _, child := range node.Content {
			value, err := nodeValue(child, active)
			if err != nil {
				return nil, err
			}
			out = append(out, value)
		}
		return out, nil
	case yaml.ScalarNode:
		return scalarValue(node), nil
	default:
		return nil, nil
	}
}

func scalarValue(node *yaml.Node) any {
	tag := node.ShortTag()
	if node.Tag != "" && !strings.HasPrefix(node.Tag, "!!") && !strings.HasPrefix(node.Tag, "tag:yaml.org,2002:") {
		// A local/custom tag such as `!!js` (reported as a short tag).
		if isJsTag(node.Tag) {
			return JsExpr(node.Value)
		}
		return node.Value
	}
	if isJsTag(node.Tag) || isJsTag(tag) {
		return JsExpr(node.Value)
	}
	switch tag {
	case "!!null":
		return nil
	case "!!bool":
		lower := strings.ToLower(node.Value)
		return lower == "true" || lower == "yes" || lower == "on"
	case "!!int":
		cleaned := strings.ReplaceAll(node.Value, "_", "")
		if parsed, err := strconv.ParseInt(cleaned, 0, 64); err == nil {
			return parsed
		}
		if parsed, err := strconv.ParseFloat(cleaned, 64); err == nil {
			return parsed
		}
		return node.Value
	case "!!float":
		cleaned := strings.ReplaceAll(node.Value, "_", "")
		if parsed, err := strconv.ParseFloat(cleaned, 64); err == nil {
			return parsed
		}
		return node.Value
	default:
		return node.Value
	}
}

func isJsTag(tag string) bool {
	return tag == "!!js" || tag == "!js" || tag == "tag:yaml.org,2002:js" || strings.HasSuffix(tag, ":js")
}

// dumpYAMLItems serializes items as a block YAML document and prefixes each
// non-empty line with indent spaces, mirroring the Python renderer's block
// insertion into line-based patch files.
func dumpYAMLItems(items any, indent int) []string {
	var buffer bytes.Buffer
	encoder := yaml.NewEncoder(&buffer)
	encoder.SetIndent(2)
	if err := encoder.Encode(valueToNode(items)); err != nil {
		return nil
	}
	_ = encoder.Close()
	text := strings.TrimRight(buffer.String(), "\n")
	lines := strings.Split(text, "\n")
	pad := strings.Repeat(" ", indent)
	for index, line := range lines {
		if strings.TrimSpace(line) != "" {
			lines[index] = pad + line
		}
	}
	return lines
}

func valueToNode(value any) *yaml.Node {
	switch typed := value.(type) {
	case nil:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"}
	case *Map:
		node := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		for _, key := range typed.keys {
			node.Content = append(node.Content,
				&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
				valueToNode(typed.vals[key]),
			)
		}
		return node
	case []any:
		node := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		for _, item := range typed {
			node.Content = append(node.Content, valueToNode(item))
		}
		return node
	case []string:
		items := make([]any, len(typed))
		for index, item := range typed {
			items[index] = item
		}
		return valueToNode(items)
	case JsExpr:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!js", Value: string(typed), Style: yaml.SingleQuotedStyle}
	case string:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: typed}
	case bool:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(typed)}
	case int:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(typed)}
	case int64:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.FormatInt(typed, 10)}
	case float64:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!float", Value: strconv.FormatFloat(typed, 'g', -1, 64)}
	default:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: fmt.Sprint(typed)}
	}
}

func dumpYAMLBlock(mapping *Map, indent int) []string {
	return dumpYAMLItems(mapping, indent)
}

// ensurePatchList validates a DSH patch file: it must be a YAML sequence (or
// empty / null). It returns the parsed items and a descriptive error for
// unsupported documents.
func ensurePatchList(text string) ([]any, error) {
	data, err := parseYAML(text)
	if err != nil {
		return nil, err
	}
	if data == nil {
		return []any{}, nil
	}
	list, ok := data.([]any)
	if !ok {
		return nil, fmt.Errorf("patch file is not a YAML list")
	}
	return list, nil
}
