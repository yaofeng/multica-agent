package render

import (
	"fmt"
	"reflect"
	"strings"

	"go.yaml.in/yaml/v3"
)

type dshLayoutError struct {
	line        int
	path        string
	reason      string
	remediation string
}

func (e *dshLayoutError) Error() string {
	return e.reason
}

type dshProviderPlan struct {
	entrySpan   yamlEntrySpan
	entryNode   *yaml.Node
	entryIndent int

	hasConfig         bool
	configSpan        yamlKeySpan
	configNode        *yaml.Node
	configEmpty       bool
	configChildIndent int

	hasProviders         bool
	providersSpan        yamlKeySpan
	providersNode        *yaml.Node
	providersEmpty       bool
	providersChildIndent int

	hasMagpie        bool
	magpieSpan       yamlKeySpan
	magpieNode       *yaml.Node
	magpieEmpty      bool
	magpieFlow       bool
	magpieFlowEnd    int
	magpieComment    string
	magpieBlock      bool
	modelsChildBlock bool
}

func yamlKeyIsMerge(node *yaml.Node) bool {
	return node != nil && node.Kind == yaml.ScalarNode && node.ShortTag() == "!!merge"
}

func yamlMappingHasDirectMergeKey(node *yaml.Node) (int, bool) {
	if node == nil || node.Kind != yaml.MappingNode {
		return 0, false
	}
	for index := 0; index+1 < len(node.Content); index += 2 {
		if yamlKeyIsMerge(node.Content[index]) {
			return node.Content[index].Line, true
		}
	}
	return 0, false
}

func findDSHAnchorOrAlias(node *yaml.Node, path string) (int, string, string, bool) {
	if node == nil {
		return 0, "", "", false
	}
	if node.Kind == yaml.AliasNode {
		line := node.Line
		if line <= 0 && node.Alias != nil {
			line = node.Alias.Line
		}
		return line, path, "cross-boundary YAML alias is not allowed in managed DSH configuration", true
	}
	if node.Anchor != "" {
		return node.Line, path, "YAML anchor is not allowed in managed DSH configuration", true
	}
	if node.Kind == yaml.MappingNode {
		for index := 0; index+1 < len(node.Content); index += 2 {
			keyNode := node.Content[index]
			keyText := keyNode.Value
			if keyNode.Kind == yaml.AliasNode {
				if target := followYAMLNodeAlias(keyNode); target != nil && target.Value != "" {
					keyText = target.Value
				}
			}
			keyPath := path
			if keyText != "" {
				keyPath = dshNodePathChild(path, keyText)
			}
			if keyNode.Kind == yaml.AliasNode {
				return keyNode.Line, keyPath, "cross-boundary YAML alias is not allowed as a mapping key in managed DSH configuration", true
			}
			if keyNode.Anchor != "" {
				return keyNode.Line, keyPath, "YAML anchor is not allowed on a mapping key in managed DSH configuration", true
			}
			if yamlKeyIsMerge(keyNode) {
				return keyNode.Line, path, "YAML merge key \"<<\" determines managed ownership ambiguously", true
			}
			childPath := path
			if childPath != "" {
				childPath += "."
			}
			childPath += keyNode.Value
			if line, foundPath, reason, ok := findDSHAnchorOrAlias(node.Content[index+1], childPath); ok {
				return line, foundPath, reason, ok
			}
		}
		return 0, "", "", false
	}
	if node.Kind == yaml.SequenceNode {
		for index, child := range node.Content {
			childPath := fmt.Sprintf("%s[%d]", path, index)
			if line, foundPath, reason, ok := findDSHAnchorOrAlias(child, childPath); ok {
				return line, foundPath, reason, ok
			}
		}
	}
	return 0, "", "", false
}

func lineIsOwnMappingKey(line string, indent int, key string) bool {
	if leadingIndent(line) != indent {
		return false
	}
	trimmed := strings.TrimSpace(line)
	return strings.HasPrefix(trimmed, key+":")
}

func findDSHFlowMappingEnd(lines []string, startLine, startCol int) (endLine, endCol int, comments []string, afterClose string, err error) {
	if startLine < 0 || startLine >= len(lines) {
		return 0, 0, nil, "", fmt.Errorf("flow mapping starts outside file")
	}
	line := lines[startLine]
	if startCol < 0 || startCol >= len(line) {
		startCol = strings.IndexByte(line, '{')
	}
	if startCol < 0 || startCol >= len(line) || line[startCol] != '{' {
		idx := strings.IndexByte(line[startCol:], '{')
		if idx < 0 {
			return 0, 0, nil, "", fmt.Errorf("cannot locate opening brace")
		}
		startCol += idx
	}
	depth := 0
	inSingle := false
	inDouble := false
	escaped := false
	for lineIndex := startLine; lineIndex < len(lines); lineIndex++ {
		text := lines[lineIndex]
		start := 0
		if lineIndex == startLine {
			start = startCol
		}
		for index := start; index < len(text); index++ {
			ch := text[index]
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
					if index+1 < len(text) && text[index+1] == '\'' {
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
				if index == 0 || text[index-1] == ' ' || text[index-1] == '\t' {
					comment := strings.TrimRight(text[index:], " \t\r")
					if depth > 0 {
						comments = append(comments, comment)
					} else {
						afterClose = comment
					}
					index = len(text)
				}
			case '{':
				depth++
			case '}':
				depth--
				if depth == 0 {
					rest := strings.TrimSpace(text[index+1:])
					if rest != "" && !strings.HasPrefix(rest, "#") {
						return 0, 0, nil, "", fmt.Errorf("flow mapping shares its line with other content")
					}
					if strings.HasPrefix(rest, "#") {
						afterClose = strings.TrimSpace(rest)
					}
					return lineIndex, index, comments, afterClose, nil
				}
				if depth < 0 {
					return 0, 0, nil, "", fmt.Errorf("unbalanced flow mapping")
				}
			}
		}
	}
	return 0, 0, nil, "", fmt.Errorf("flow mapping is not closed")
}

func (r *Renderer) warnDSHLayoutRefusal(path string, failure *dshLayoutError) {
	line := failure.line
	if line <= 0 {
		line = 1
	}
	message := sprintf("refusing %s:%d: key %s: %s; %s; leaving DSH profile unchanged",
		path, line, failure.path, failure.reason, failure.remediation)
	class := RefusalUnsafeEdit
	if strings.Contains(failure.reason, "cannot parse") {
		class = RefusalParse
	}
	r.recordRefusal(class, path, message)
	r.warnf("%s", message)
	r.markDSHFileRefused(path)
}

func locateDSHProviderPlan(lines []string, entry yamlEntrySpan) (*dshProviderPlan, *dshLayoutError) {
	plan := &dshProviderPlan{entrySpan: entry, entryNode: entry.node}
	if entry.node == nil || entry.node.Kind != yaml.MappingNode || entry.node.Style&yaml.FlowStyle != 0 {
		return nil, &dshLayoutError{
			line:        entry.start + 1,
			path:        "id=llm-pi-ai",
			reason:      "managed top-level entry is not a block-style YAML mapping",
			remediation: "write the llm-pi-ai entry as a block mapping so it can be updated without rewriting other entries",
		}
	}
	plan.entryIndent = yamlMappingChildIndent(entry.node, 0)
	configNode, hasConfig := yamlMappingLookup(entry.node, "config")
	if !hasConfig {
		return plan, nil
	}
	configSpan, ok := yamlMappingKeySpan(lines, entry.node, entry.end, "config")
	if !ok {
		return nil, &dshLayoutError{
			line:        entry.start + 1,
			path:        "config",
			reason:      "cannot locate the direct config key in the managed entry",
			remediation: "use a block-style config mapping with the key on its own line",
		}
	}
	plan.hasConfig = true
	plan.configSpan = configSpan
	plan.configNode = configNode
	configPath := "config"
	if failure := validateDSHMappingKeyReferences(configNode, configPath); failure != nil {
		return nil, failure
	}
	if configNode.Kind == yaml.AliasNode {
		return nil, &dshLayoutError{
			line:        maxLine(configNode.Line, configSpan.keyLine+1),
			path:        configPath,
			reason:      "direct config uses a cross-boundary YAML alias",
			remediation: "remove the alias and write config as a block mapping",
		}
	}
	if configNode.Anchor != "" {
		return nil, &dshLayoutError{
			line:        maxLine(configNode.Line, configSpan.keyLine+1),
			path:        configPath,
			reason:      "direct config carries a YAML anchor that would be lost when expanded",
			remediation: "remove the anchor and use an explicit config mapping",
		}
	}
	if (configNode.Kind == yaml.ScalarNode && yamlScalarIsNull(configNode)) || yamlEmptyFlowMapping(configNode) {
		if !lineIsOwnMappingKey(lines[configSpan.keyLine], configSpan.indent, "config") {
			return nil, &dshLayoutError{
				line:        configSpan.keyLine + 1,
				path:        configPath,
				reason:      "empty config parent shares its line with other content",
				remediation: "move config onto its own line and rerun",
			}
		}
		plan.configEmpty = true
		return plan, nil
	}
	if configNode.Kind != yaml.MappingNode {
		return nil, &dshLayoutError{
			line:        maxLine(configSpan.keyLine+1, configNode.Line),
			path:        configPath,
			reason:      fmt.Sprintf("direct config must be a YAML mapping (got %s)", dshOwnershipNodeKindDescription(configNode)),
			remediation: "write config as a YAML mapping or remove it and rerun",
		}
	}
	if configNode.Style&yaml.FlowStyle != 0 {
		return nil, &dshLayoutError{
			line:        configSpan.keyLine + 1,
			path:        configPath,
			reason:      "direct config uses a non-empty flow mapping that cannot be split safely",
			remediation: "move config.providers.magpie onto its own line in block style and rerun",
		}
	}
	if mergeLine, merge := yamlMappingHasDirectMergeKey(configNode); merge {
		return nil, &dshLayoutError{
			line:        mergeLine,
			path:        configPath,
			reason:      "YAML merge key \"<<\" makes direct config ownership ambiguous",
			remediation: "remove merge keys and spell out config fields explicitly",
		}
	}
	plan.configChildIndent = yamlMappingChildIndent(configNode, configSpan.indent)
	providersNode, hasProviders := yamlMappingLookup(configNode, "providers")
	if !hasProviders {
		return plan, nil
	}
	providersSpan, ok := yamlMappingKeySpan(lines, configNode, configSpan.endLine, "providers")
	if !ok {
		return nil, &dshLayoutError{
			line:        configSpan.keyLine + 1,
			path:        "config.providers",
			reason:      "cannot locate the direct providers key in the managed entry",
			remediation: "use a block-style providers mapping with the key on its own line",
		}
	}
	plan.hasProviders = true
	plan.providersSpan = providersSpan
	plan.providersNode = providersNode
	providersPath := "config.providers"
	if failure := validateDSHMappingKeyReferences(providersNode, providersPath); failure != nil {
		return nil, failure
	}
	if providersNode.Kind == yaml.AliasNode {
		return nil, &dshLayoutError{
			line:        maxLine(providersNode.Line, providersSpan.keyLine+1),
			path:        providersPath,
			reason:      "direct providers uses a cross-boundary YAML alias",
			remediation: "remove the alias and write providers as a block mapping",
		}
	}
	if providersNode.Anchor != "" {
		return nil, &dshLayoutError{
			line:        maxLine(providersNode.Line, providersSpan.keyLine+1),
			path:        providersPath,
			reason:      "direct providers carries a YAML anchor that would be lost when expanded",
			remediation: "remove the anchor and use an explicit providers mapping",
		}
	}
	if (providersNode.Kind == yaml.ScalarNode && yamlScalarIsNull(providersNode)) || yamlEmptyFlowMapping(providersNode) {
		if !lineIsOwnMappingKey(lines[providersSpan.keyLine], providersSpan.indent, "providers") {
			return nil, &dshLayoutError{
				line:        providersSpan.keyLine + 1,
				path:        providersPath,
				reason:      "empty providers parent shares its line with other content",
				remediation: "move providers onto its own line and rerun",
			}
		}
		plan.providersEmpty = true
		return plan, nil
	}
	if providersNode.Kind != yaml.MappingNode {
		return nil, &dshLayoutError{
			line:        maxLine(providersSpan.keyLine+1, providersNode.Line),
			path:        providersPath,
			reason:      fmt.Sprintf("direct providers must be a YAML mapping (got %s)", dshOwnershipNodeKindDescription(providersNode)),
			remediation: "write providers as a YAML mapping or remove it and rerun",
		}
	}
	if providersNode.Style&yaml.FlowStyle != 0 {
		return nil, &dshLayoutError{
			line:        providersSpan.keyLine + 1,
			path:        providersPath,
			reason:      "direct providers uses a non-empty flow mapping shared with other content and cannot be split safely",
			remediation: "move config.providers.magpie onto its own line in block style and rerun",
		}
	}
	if mergeLine, merge := yamlMappingHasDirectMergeKey(providersNode); merge {
		return nil, &dshLayoutError{
			line:        mergeLine,
			path:        providersPath,
			reason:      "YAML merge key \"<<\" makes providers ownership ambiguous",
			remediation: "remove merge keys and spell out providers explicitly",
		}
	}
	plan.providersChildIndent = yamlMappingChildIndent(providersNode, providersSpan.indent)
	magpieNode, hasMagpie := yamlMappingLookup(providersNode, Provider)
	if !hasMagpie {
		return plan, nil
	}
	magpieSpan, ok := yamlMappingKeySpan(lines, providersNode, providersSpan.endLine, Provider)
	if !ok {
		return nil, &dshLayoutError{
			line:        providersSpan.keyLine + 1,
			path:        "config.providers.magpie",
			reason:      "cannot locate the direct magpie provider key",
			remediation: "use a block-style providers mapping with magpie on its own line",
		}
	}
	plan.hasMagpie = true
	plan.magpieSpan = magpieSpan
	plan.magpieNode = magpieNode
	magpiePath := "config.providers.magpie"
	if line, foundPath, reason, ok := findDSHAnchorOrAlias(magpieNode, magpiePath); ok {
		return nil, &dshLayoutError{
			line:        maxLine(line, magpieSpan.keyLine+1),
			path:        foundPath,
			reason:      reason,
			remediation: "remove anchors, aliases, and merge keys from the managed provider and rerun",
		}
	}
	if (magpieNode.Kind == yaml.ScalarNode && yamlScalarIsNull(magpieNode)) || yamlEmptyFlowMapping(magpieNode) {
		if !lineIsOwnMappingKey(lines[magpieSpan.keyLine], magpieSpan.indent, Provider) {
			return nil, &dshLayoutError{
				line:        magpieSpan.keyLine + 1,
				path:        magpiePath,
				reason:      "empty magpie provider shares its line with other content",
				remediation: "move config.providers.magpie onto its own line and rerun",
			}
		}
		plan.magpieEmpty = true
		return plan, nil
	}
	if magpieNode.Kind == yaml.MappingNode && magpieNode.Style&yaml.FlowStyle != 0 {
		if !lineIsOwnMappingKey(lines[magpieSpan.keyLine], magpieSpan.indent, Provider) {
			return nil, &dshLayoutError{
				line:        magpieSpan.keyLine + 1,
				path:        magpiePath,
				reason:      "flow magpie provider shares its line with other content",
				remediation: "move config.providers.magpie onto its own line and rerun",
			}
		}
		valueStartLine := magpieNode.Line - 1
		valueStartCol := magpieNode.Column - 1
		if valueStartLine < magpieSpan.keyLine {
			valueStartLine = magpieSpan.keyLine
		}
		endLine, _, internalComments, afterClose, flowErr := findDSHFlowMappingEnd(lines, valueStartLine, valueStartCol)
		if flowErr != nil {
			return nil, &dshLayoutError{
				line:        magpieSpan.keyLine + 1,
				path:        magpiePath,
				reason:      "flow magpie provider cannot be delimited safely: " + flowErr.Error(),
				remediation: "move config.providers.magpie onto its own line in block style and rerun",
			}
		}
		if len(internalComments) > 0 {
			return nil, &dshLayoutError{
				line:        magpieNode.Line,
				path:        magpiePath,
				reason:      "inline magpie provider contains comments that cannot be preserved losslessly",
				remediation: "move the provider to block style or remove inline comments and rerun",
			}
		}
		if afterClose != "" && !strings.HasPrefix(afterClose, "#") {
			return nil, &dshLayoutError{
				line:        endLine + 1,
				path:        magpiePath,
				reason:      "flow magpie provider shares its line with other content",
				remediation: "move config.providers.magpie onto its own line and rerun",
			}
		}
		plan.magpieFlow = true
		plan.magpieFlowEnd = endLine
		plan.magpieComment = strings.TrimSpace(afterClose)
		if comment := inlineLineComment(lines[magpieSpan.keyLine]); comment != "" && plan.magpieComment == "" {
			plan.magpieComment = comment
		}
		if failure := validateDSHProviderTypes(lines, magpieNode, magpiePath); failure != nil {
			return nil, failure
		}
		return plan, nil
	}
	if magpieNode.Kind != yaml.MappingNode {
		return nil, &dshLayoutError{
			line:        maxLine(magpieSpan.keyLine+1, magpieNode.Line),
			path:        magpiePath,
			reason:      fmt.Sprintf("direct magpie provider must be a YAML mapping (got %s)", dshOwnershipNodeKindDescription(magpieNode)),
			remediation: "replace config.providers.magpie with a mapping or remove it and rerun",
		}
	}
	plan.magpieBlock = true
	if modelsNode, ok := yamlMappingLookup(magpieNode, "models"); ok && modelsNode != nil {
		if modelsNode.Kind == yaml.AliasNode {
			return nil, &dshLayoutError{
				line:        maxLine(modelsNode.Line, magpieSpan.keyLine+1),
				path:        magpiePath + ".models",
				reason:      "models uses a cross-boundary YAML alias",
				remediation: "remove the alias and list model entries inline",
			}
		}
		if modelsNode.Kind == yaml.SequenceNode && modelsNode.Style&yaml.FlowStyle != 0 {
			modelsSpan, hasSpan := yamlMappingKeySpan(lines, magpieNode, magpieSpan.endLine, "models")
			if hasSpan {
				endLine, flowErr := findFlowSequenceEnd(lines, modelsNode.Line-1, modelsNode.Column-1)
				if flowErr != nil || endLine != modelsSpan.keyLine {
					return nil, &dshLayoutError{
						line:        modelsSpan.keyLine + 1,
						path:        magpiePath + ".models",
						reason:      "models uses a multi-line flow sequence that cannot be rewritten safely",
						remediation: "put the flow models sequence on one line or use block-style model items",
					}
				}
			}
		}
	}
	if failure := validateDSHProviderTypes(lines, magpieNode, magpiePath); failure != nil {
		return nil, failure
	}
	return plan, nil
}

func yamlMappingKeyNodeLine(mapping *yaml.Node, key string) int {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return 0
	}
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		if mapping.Content[index].Value == key {
			return mapping.Content[index].Line
		}
	}
	return 0
}

func yamlNodeKindLabel(node *yaml.Node) string {
	if node == nil {
		return "missing"
	}
	switch node.Kind {
	case yaml.MappingNode:
		return "mapping"
	case yaml.SequenceNode:
		return "sequence"
	case yaml.ScalarNode:
		if yamlScalarIsNull(node) || node.ShortTag() == "!!null" {
			return "null"
		}
		return "scalar"
	case yaml.AliasNode:
		return "alias"
	default:
		return "unknown"
	}
}

func findFlowSequenceEnd(lines []string, startLine, startCol int) (int, error) {
	if startLine < 0 || startLine >= len(lines) {
		return 0, fmt.Errorf("flow sequence starts outside file")
	}
	line := lines[startLine]
	if startCol < 0 || startCol >= len(line) {
		startCol = strings.IndexByte(line, '[')
	}
	if startCol < 0 || startCol >= len(line) || line[startCol] != '[' {
		idx := strings.IndexByte(line[startCol:], '[')
		if idx < 0 {
			return 0, fmt.Errorf("cannot locate opening bracket")
		}
		startCol += idx
	}
	depth := 0
	inSingle := false
	inDouble := false
	escaped := false
	for lineIndex := startLine; lineIndex < len(lines); lineIndex++ {
		text := lines[lineIndex]
		start := 0
		if lineIndex == startLine {
			start = startCol
		}
		for index := start; index < len(text); index++ {
			ch := text[index]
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
					if index+1 < len(text) && text[index+1] == '\'' {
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
				if index == 0 || text[index-1] == ' ' || text[index-1] == '\t' {
					index = len(text)
				}
			case '[':
				depth++
			case ']':
				depth--
				if depth == 0 {
					return lineIndex, nil
				}
			}
		}
	}
	return 0, fmt.Errorf("flow sequence is not closed")
}

func inlineLineComment(line string) string {
	_, comment := splitYAMLValueCommentRaw(line)
	return strings.TrimSpace(comment)
}

// splitYAMLValueCommentRaw returns the part before any comment marker and the
// comment text, including the leading '#'. The existing splitYAMLValueComment
// works on the value after a mapping colon; this variant handles a full line.
func splitYAMLValueCommentRaw(line string) (string, string) {
	inSingle := false
	inDouble := false
	escaped := false
	for index := 0; index < len(line); index++ {
		ch := line[index]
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
				if index+1 < len(line) && line[index+1] == '\'' {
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
			if index == 0 || line[index-1] == ' ' || line[index-1] == '\t' {
				return line[:index], line[index:]
			}
		}
	}
	return line, ""
}

func maxLine(line, fallback int) int {
	if line > 0 {
		return line
	}
	return fallback
}

func yamlScalarRawToken(node *yaml.Node) string {
	switch node.Style {
	case yaml.SingleQuotedStyle:
		return "'" + strings.ReplaceAll(node.Value, "'", "''") + "'"
	case yaml.DoubleQuotedStyle:
		var builder strings.Builder
		builder.WriteByte('"')
		for _, ch := range node.Value {
			switch ch {
			case '\\':
				builder.WriteString(`\\`)
			case '"':
				builder.WriteString(`\"`)
			case '\n':
				builder.WriteString(`\n`)
			case '\r':
				builder.WriteString(`\r`)
			case '\t':
				builder.WriteString(`\t`)
			default:
				builder.WriteRune(ch)
			}
		}
		builder.WriteByte('"')
		return builder.String()
	default:
		if yamlPlainSafe(node.Value) {
			return node.Value
		}
		return formatYAMLString(node.Value)
	}
}

func yamlModelRawTokens(providerNode *yaml.Node) map[string][]string {
	if providerNode == nil {
		return nil
	}
	modelsNode, ok := yamlMappingLookup(providerNode, "models")
	if !ok || modelsNode == nil {
		return nil
	}
	for modelsNode.Kind == yaml.AliasNode && modelsNode.Alias != nil {
		modelsNode = modelsNode.Alias
	}
	if modelsNode.Kind != yaml.SequenceNode {
		return nil
	}
	out := make(map[string][]string)
	for _, child := range modelsNode.Content {
		if child == nil || child.Kind != yaml.ScalarNode {
			continue
		}
		if isJsTag(child.Tag) || isJsTag(child.ShortTag()) {
			continue
		}
		value := scalarValue(child)
		text, ok := value.(string)
		if !ok {
			continue
		}
		out[text] = append(out[text], yamlScalarRawToken(child))
	}
	return out
}

func dumpDSHProviderEntry(indent int, provider *Map, rawModelTokens map[string][]string, headerComment string) []string {
	header := strings.Repeat(" ", indent) + Provider + ":"
	if headerComment != "" {
		header += " " + headerComment
	}
	lines := []string{header}
	fieldIndent := indent + 2
	for _, key := range provider.keys {
		value := provider.vals[key]
		if key == "models" {
			if models, ok := value.([]any); ok && len(models) > 0 {
				lines = append(lines, strings.Repeat(" ", fieldIndent)+"models:")
				lines = append(lines, dumpYAMLModelsWithRawScalars(models, fieldIndent+2, rawModelTokens)...)
				continue
			}
		}
		lines = append(lines, dumpYAMLItems(orderedMap(key, value), fieldIndent)...)
	}
	return lines
}

func yamlValuesEqualSemantic(left, right any) bool {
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
			if !yamlValuesEqualSemantic(typed[index], other[index]) {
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
			if !yamlValuesEqualSemantic(typed[index], other[index]) {
				return false
			}
		}
		return true
	case *Map:
		other, ok := right.(*Map)
		if !ok || typed == nil || other == nil {
			return typed == other
		}
		if typed.Len() != other.Len() {
			return false
		}
		for _, key := range typed.keys {
			otherValue, exists := other.Get(key)
			if !exists {
				return false
			}
			if !yamlValuesEqualSemantic(typed.vals[key], otherValue) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(left, right)
	}
}

func yamlCommentTokens(text string) []string {
	var tokens []string
	for _, line := range strings.Split(text, "\n") {
		_, comment := splitYAMLValueCommentRaw(line)
		if comment == "" {
			continue
		}
		tokens = append(tokens, strings.TrimRight(comment, " \t\r"))
	}
	return tokens
}

func ensureCommentsPreserved(originalText, newText string) error {
	original := yamlCommentTokens(originalText)
	if len(original) == 0 {
		return nil
	}
	available := make(map[string]int)
	for _, token := range yamlCommentTokens(newText) {
		available[token]++
	}
	for _, token := range original {
		if available[token] == 0 {
			return fmt.Errorf("rendered YAML lost comment %q", token)
		}
		available[token]--
	}
	return nil
}

func findDuplicateYAMLKey(node *yaml.Node, prefix string) (string, int, int, string, bool) {
	if node == nil {
		return "", 0, 0, "", false
	}
	switch node.Kind {
	case yaml.DocumentNode:
		for _, child := range node.Content {
			if path, firstLine, secondLine, key, ok := findDuplicateYAMLKey(child, prefix); ok {
				return path, firstLine, secondLine, key, ok
			}
		}
	case yaml.MappingNode:
		seen := make(map[string]int)
		for index := 0; index+1 < len(node.Content); index += 2 {
			keyNode := node.Content[index]
			valueNode := node.Content[index+1]
			childPath := dshNodePathChild(prefix, keyNode.Value)
			if firstLine, exists := seen[keyNode.Value]; exists {
				return childPath, firstLine, keyNode.Line, keyNode.Value, true
			}
			seen[keyNode.Value] = keyNode.Line
			if path, firstLine, secondLine, key, ok := findDuplicateYAMLKey(valueNode, childPath); ok {
				return path, firstLine, secondLine, key, ok
			}
		}
	case yaml.SequenceNode:
		for index, child := range node.Content {
			childPath := fmt.Sprintf("%s[%d]", prefix, index)
			if path, firstLine, secondLine, key, ok := findDuplicateYAMLKey(child, childPath); ok {
				return path, firstLine, secondLine, key, ok
			}
		}
	}
	return "", 0, 0, "", false
}

func dshDuplicateMappingKeyFailure(text string) *dshLayoutError {
	root, err := parseYAMLNode(text)
	if err != nil || root == nil {
		return nil
	}
	keyPath, firstLine, secondLine, keyName, ok := findDuplicateYAMLKey(root, "")
	if !ok {
		return nil
	}
	return &dshLayoutError{
		line:        maxLine(secondLine, 1),
		path:        keyPath,
		reason:      fmt.Sprintf("duplicate mapping key %q at lines %d and %d", keyName, firstLine, secondLine),
		remediation: "remove or rename the duplicate key and rerun",
	}
}

func dshProviderModelsLine(lines []string, span yamlEntrySpan) int {
	node := span.node
	if node != nil {
		if configNode, ok := yamlMappingLookup(node, "config"); ok {
			if providersNode, ok := yamlMappingLookup(configNode, "providers"); ok {
				if magpieNode, ok := yamlMappingLookup(providersNode, Provider); ok {
					if modelsNode, ok := yamlMappingLookup(magpieNode, "models"); ok && modelsNode != nil && modelsNode.Line > 0 {
						return modelsNode.Line
					}
				}
			}
		}
	}
	return span.start + 1
}

func duplicateModelIDInProvider(provider *Map) (string, bool) {
	if provider == nil {
		return "", false
	}
	value, ok := provider.Get("models")
	if !ok {
		return "", false
	}
	models, ok := value.([]any)
	if !ok {
		return "", false
	}
	return duplicateModelID(models)
}

func dshProviderSemanticEqual(existing, desired *Map) bool {
	if existing == nil {
		return false
	}
	return yamlValuesEqualSemantic(existing, desired)
}

func expectedDSHProviderEntry(entry *Map, provider *Map) *Map {
	clone := entry.Clone()
	configValue, hasConfig := clone.Get("config")
	var config *Map
	if hasConfig {
		if typed, ok := configValue.(*Map); ok && typed != nil {
			config = typed.Clone()
		}
	}
	if config == nil {
		config = NewMap()
	}
	providersValue, hasProviders := config.Get("providers")
	var providers *Map
	if hasProviders {
		if typed, ok := providersValue.(*Map); ok && typed != nil {
			providers = typed.Clone()
		}
	}
	if providers == nil {
		providers = NewMap()
	}
	providers.Set(Provider, deepCopyValue(provider))
	config.Set("providers", providers)
	clone.Set("config", config)
	return clone
}

func expectedDSHDefaultModelEntry(entry *Map, model, provider string) *Map {
	clone := entry.Clone()
	configValue, hasConfig := clone.Get("config")
	var config *Map
	if hasConfig {
		if typed, ok := configValue.(*Map); ok && typed != nil {
			config = typed.Clone()
		}
	}
	if config == nil {
		config = NewMap()
	}
	config.Set("model", model)
	if provider != "" {
		config.Set("provider", provider)
	}
	clone.Set("config", config)
	return clone
}

type dshDefaultPlan struct {
	entrySpan         yamlEntrySpan
	configSpan        yamlKeySpan
	configNode        *yaml.Node
	configChildIndent int
	hasModel          bool
	modelSpan         yamlKeySpan
}

func locateDSHDefaultPlan(lines []string, entry yamlEntrySpan) (*dshDefaultPlan, *dshLayoutError) {
	plan := &dshDefaultPlan{entrySpan: entry}
	if entry.node == nil || entry.node.Kind != yaml.MappingNode || entry.node.Style&yaml.FlowStyle != 0 {
		return nil, &dshLayoutError{
			line:        entry.start + 1,
			path:        "id=agent-default-model",
			reason:      "managed top-level entry is not a block-style YAML mapping",
			remediation: "write the agent-default-model entry as a block mapping so it can be updated without rewriting other entries",
		}
	}
	configNode, hasConfig := yamlMappingLookup(entry.node, "config")
	if !hasConfig {
		return plan, nil
	}
	configSpan, ok := yamlMappingKeySpan(lines, entry.node, entry.end, "config")
	if !ok {
		return nil, &dshLayoutError{
			line:        entry.start + 1,
			path:        "id=agent-default-model.config",
			reason:      "cannot locate the direct config key in the managed default-model entry",
			remediation: "write direct config as a block mapping with the key on its own line and rerun",
		}
	}
	plan.configSpan = configSpan
	plan.configNode = configNode
	if configNode.Kind == yaml.AliasNode || configNode.Anchor != "" {
		if line, foundPath, reason, ok := findDSHAnchorOrAlias(configNode, "id=agent-default-model.config"); ok {
			return nil, &dshLayoutError{
				line:        maxLine(line, configSpan.keyLine+1),
				path:        foundPath,
				reason:      reason,
				remediation: "remove anchors and aliases from direct config and write config.model explicitly",
			}
		}
	}
	if configNode.Kind != yaml.MappingNode {
		return nil, &dshLayoutError{
			line:        maxLine(configNode.Line, configSpan.keyLine+1),
			path:        "id=agent-default-model.config",
			reason:      "direct config is not a YAML mapping (unsupported layout)",
			remediation: "write direct config.provider and config.model as a block mapping on separate lines and rerun",
		}
	}
	if configNode.Style&yaml.FlowStyle != 0 {
		return nil, &dshLayoutError{
			line:        configSpan.keyLine + 1,
			path:        "id=agent-default-model.config",
			reason:      "direct config uses a non-empty flow mapping that cannot be rewritten safely",
			remediation: "move direct config.provider and config.model onto their own lines in block style and rerun",
		}
	}
	plan.configChildIndent = yamlMappingChildIndent(configNode, configSpan.indent)
	modelNode, hasModel := yamlMappingLookup(configNode, "model")
	if !hasModel {
		return plan, nil
	}
	modelSpan, ok := yamlMappingKeySpan(lines, configNode, configSpan.endLine, "model")
	if !ok {
		return nil, &dshLayoutError{
			line:        configSpan.keyLine + 1,
			path:        "id=agent-default-model.config.model",
			reason:      "cannot locate the direct config.model key",
			remediation: "write direct config.model on its own line and rerun",
		}
	}
	if line, foundPath, reason, ok := findDSHAnchorOrAlias(modelNode, "id=agent-default-model.config.model"); ok {
		return nil, &dshLayoutError{
			line:        maxLine(line, modelSpan.keyLine+1),
			path:        foundPath,
			reason:      reason,
			remediation: "remove anchors, aliases, and merge keys from direct config.model and rerun",
		}
	}
	if modelNode.Kind != yaml.ScalarNode || modelNode.Style&yaml.FlowStyle != 0 {
		return nil, &dshLayoutError{
			line:        maxLine(modelNode.Line, modelSpan.keyLine+1),
			path:        "id=agent-default-model.config.model",
			reason:      "direct config.model is not a scalar (unsupported layout)",
			remediation: "write direct config.model as a plain scalar on its own line and rerun",
		}
	}
	if modelNode.Line-1 != modelSpan.keyLine {
		return nil, &dshLayoutError{
			line:        modelSpan.keyLine + 1,
			path:        "id=agent-default-model.config.model",
			reason:      "direct config.model uses an unsupported layout",
			remediation: "write direct config.model as a plain scalar on its own line and rerun",
		}
	}
	if !lineIsOwnMappingKey(lines[modelSpan.keyLine], modelSpan.indent, "model") {
		return nil, &dshLayoutError{
			line:        modelSpan.keyLine + 1,
			path:        "id=agent-default-model.config.model",
			reason:      "direct config.model shares its line with other content",
			remediation: "put direct config.model on its own line and rerun",
		}
	}
	if _, ok := parseYAMLLine(lines[modelSpan.keyLine]); !ok {
		return nil, &dshLayoutError{
			line:        modelSpan.keyLine + 1,
			path:        "id=agent-default-model.config.model",
			reason:      "cannot patch the direct config.model line",
			remediation: "write direct config.model as a plain scalar on its own line and rerun",
		}
	}
	plan.hasModel = true
	plan.modelSpan = modelSpan
	return plan, nil
}

func setModelScalarUnchanged(existing any, desired string) bool {
	if existing == nil {
		return false
	}
	if text, ok := existing.(string); ok {
		return text == desired
	}
	return false
}
