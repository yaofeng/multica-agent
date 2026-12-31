package render

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

func followYAMLNodeAlias(node *yaml.Node) *yaml.Node {
	seen := make(map[*yaml.Node]bool)
	for node != nil && node.Kind == yaml.AliasNode {
		if node.Alias == nil || seen[node] {
			return nil
		}
		seen[node] = true
		node = node.Alias
	}
	return node
}

func dynamicDSHMCPServerPair(id, serverName string) string {
	if serverName == "" || !validMCPServerName(serverName) || id != "mcp-"+serverName {
		return ""
	}
	return serverName
}

func managedServerFromID(id string) string {
	for _, server := range MCPServers {
		if id == "mcp-"+server.Name {
			return server.Name
		}
	}
	return ""
}

func managedServerFromServerName(name string) string {
	for _, server := range MCPServers {
		if name == server.Name {
			return server.Name
		}
	}
	return ""
}

func managedTopLevelID(id string) bool {
	return id == "llm-pi-ai" || id == "agent-default-model"
}

func yamlScalarTextNonEmpty(value string) bool {
	return value != "" && strings.TrimSpace(value) == value
}

func validYAMLBooleanScalarValue(value string) bool {
	switch value {
	case "true", "True", "TRUE", "false", "False", "FALSE":
		return true
	default:
		return false
	}
}

func yamlScalarStringValue(node *yaml.Node) (string, bool) {
	if node == nil || node.Kind != yaml.ScalarNode || node.ShortTag() != "!!str" {
		return "", false
	}
	if !yamlScalarTextNonEmpty(node.Value) {
		return "", false
	}
	return node.Value, true
}

func dshOwnershipNodeKindDescription(node *yaml.Node) string {
	if node == nil {
		return "missing"
	}
	if node.Kind != yaml.ScalarNode {
		return yamlNodeKindLabel(node)
	}
	if isJsTag(node.Tag) || isJsTag(node.ShortTag()) {
		return "dynamic expression"
	}
	if node.ShortTag() == "!!str" {
		switch {
		case node.Value == "":
			return "empty string"
		case strings.TrimSpace(node.Value) == "":
			return "blank string"
		case strings.TrimSpace(node.Value) != node.Value:
			return "whitespace-padded string"
		}
	}
	if yamlScalarIsNull(node) || node.ShortTag() == "!!null" {
		return "null"
	}
	if isUnknownYAMLTag(node) {
		return "scalar with unknown tag " + node.Tag
	}
	return "scalar with tag " + node.ShortTag()
}

func isUnknownYAMLTag(node *yaml.Node) bool {
	if node == nil || node.Tag == "" {
		return false
	}
	if isJsTag(node.Tag) || isJsTag(node.ShortTag()) {
		return false
	}
	switch node.ShortTag() {
	case "", "!!str", "!!int", "!!float", "!!bool", "!!null", "!!map", "!!seq", "!!merge":
		return false
	default:
		return true
	}
}

type yamlEffectiveLookup struct {
	node      *yaml.Node
	keyLine   int
	viaMerge  bool
	mergeLine int
}

func yamlLookupEffective(mapping *yaml.Node, key string, seen map[*yaml.Node]bool) (yamlEffectiveLookup, bool) {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return yamlEffectiveLookup{}, false
	}
	if seen == nil {
		seen = make(map[*yaml.Node]bool)
	}
	if seen[mapping] {
		return yamlEffectiveLookup{}, false
	}
	seen[mapping] = true
	defer delete(seen, mapping)
	var mergeValue *yaml.Node
	var mergeLine int
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		keyNode := mapping.Content[index]
		if keyNode.Value == key {
			return yamlEffectiveLookup{node: mapping.Content[index+1], keyLine: keyNode.Line}, true
		}
		if yamlKeyIsMerge(keyNode) {
			mergeValue = mapping.Content[index+1]
			mergeLine = keyNode.Line
		}
	}
	if mergeValue == nil {
		return yamlEffectiveLookup{}, false
	}
	resolved := followYAMLNodeAlias(mergeValue)
	var sources []*yaml.Node
	if resolved != nil && resolved.Kind == yaml.MappingNode {
		sources = append(sources, resolved)
	} else if resolved != nil && resolved.Kind == yaml.SequenceNode {
		for _, child := range resolved.Content {
			if childMap := followYAMLNodeAlias(child); childMap != nil && childMap.Kind == yaml.MappingNode {
				sources = append(sources, childMap)
			}
		}
	}
	for _, source := range sources {
		if found, ok := yamlLookupEffective(source, key, seen); ok {
			return yamlEffectiveLookup{node: found.node, keyLine: found.keyLine, viaMerge: true, mergeLine: mergeLine}, true
		}
	}
	return yamlEffectiveLookup{}, false
}

func yamlFieldLooseText(mapping *yaml.Node, key string) (string, bool) {
	found, ok := yamlLookupEffective(mapping, key, nil)
	if !ok {
		return "", false
	}
	resolved := followYAMLNodeAlias(found.node)
	if resolved == nil || resolved.Kind != yaml.ScalarNode {
		return "", false
	}
	return resolved.Value, true
}

func quickDSHMCPOwner(raw *yaml.Node) string {
	mapping := followYAMLNodeAlias(raw)
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return ""
	}
	if id, ok := yamlFieldLooseText(mapping, "id"); ok {
		if server := managedServerFromID(id); server != "" {
			return server
		}
	}
	configFound, ok := yamlLookupEffective(mapping, "config", nil)
	if !ok {
		return ""
	}
	config := followYAMLNodeAlias(configFound.node)
	if config == nil || config.Kind != yaml.MappingNode {
		return ""
	}
	if serverName, ok := yamlFieldLooseText(config, "serverName"); ok {
		if server := managedServerFromServerName(serverName); server != "" {
			return server
		}
		if idText, idOK := yamlFieldLooseText(mapping, "id"); idOK {
			if server := dynamicDSHMCPServerPair(idText, serverName); server != "" {
				return server
			}
		}
	}
	return ""
}

func quickTopLevelManagedID(mapping *yaml.Node) string {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return ""
	}
	if id, ok := yamlFieldLooseText(mapping, "id"); ok && managedTopLevelID(id) {
		return id
	}
	return ""
}

func quickTopLevelInsertServer(mapping *yaml.Node) string {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return ""
	}
	found, ok := yamlLookupEffective(mapping, "insert", nil)
	if !ok {
		return ""
	}
	sequence := followYAMLNodeAlias(found.node)
	if sequence == nil || sequence.Kind != yaml.SequenceNode {
		return ""
	}
	for _, rawItem := range sequence.Content {
		if server := quickDSHMCPOwner(rawItem); server != "" {
			return server
		}
	}
	return ""
}

type dshOwnershipField struct {
	present    bool
	raw        *yaml.Node
	resolved   *yaml.Node
	keyLine    int
	viaMerge   bool
	mergeLine  int
	alias      bool
	anchor     bool
	invalid    bool
	invalidWhy string
	text       string
}

func readDSHOwnershipField(mapping *yaml.Node, key, expectedKind string) dshOwnershipField {
	found, ok := yamlLookupEffective(mapping, key, nil)
	if !ok {
		return dshOwnershipField{}
	}
	field := dshOwnershipField{
		present:   true,
		raw:       found.node,
		keyLine:   found.keyLine,
		viaMerge:  found.viaMerge,
		mergeLine: found.mergeLine,
	}
	if found.node != nil && found.node.Kind == yaml.AliasNode {
		field.alias = true
	}
	if found.node != nil && found.node.Anchor != "" {
		field.anchor = true
	}
	field.resolved = followYAMLNodeAlias(found.node)
	if text, ok := yamlScalarStringValue(field.resolved); ok {
		field.text = text
		return field
	}
	field.invalid = true
	field.invalidWhy = fmt.Sprintf("%s has unexpected type %s; expected %s", key, dshOwnershipNodeKindDescription(field.resolved), expectedKind)
	return field
}

type dshMCPItemCheck struct {
	owner       string
	managedErr  *dshLayoutError
	fallbackErr *dshLayoutError
}

// dshFileManagedScope records which managed fields this render pass may replace
// in one DSH patch file. Provider and default-model replacement depend on the
// file role; MCP items are managed in every existing patch file.
type dshFileManagedScope struct {
	providerManaged     bool
	defaultModelManaged bool
}

type dshManagedScopeIndex struct {
	nodes        map[*yaml.Node]bool
	aliasTargets map[*yaml.Node]bool
}

func markYAMLNodeTree(node *yaml.Node, nodes map[*yaml.Node]bool) {
	if node == nil || nodes[node] {
		return
	}
	nodes[node] = true
	for _, child := range node.Content {
		markYAMLNodeTree(child, nodes)
	}
}

func markYAMLMappingPairTree(mapping *yaml.Node, key string, nodes map[*yaml.Node]bool) bool {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return false
	}
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		if mapping.Content[index].Value != key {
			continue
		}
		markYAMLNodeTree(mapping.Content[index], nodes)
		markYAMLNodeTree(mapping.Content[index+1], nodes)
		return true
	}
	return false
}

func markDSHManagedTopLevelScope(top *yaml.Node, nodes map[*yaml.Node]bool, scope dshFileManagedScope) {
	managedID := quickTopLevelManagedID(top)
	switch managedID {
	case "llm-pi-ai":
		if !scope.providerManaged {
			return
		}
		configNode, _ := yamlMappingLookup(top, "config")
		providersNode, _ := yamlMappingLookup(configNode, "providers")
		markYAMLMappingPairTree(providersNode, Provider, nodes)
	case "agent-default-model":
		if !scope.defaultModelManaged {
			return
		}
		configNode, _ := yamlMappingLookup(top, "config")
		providerNode, _ := yamlMappingLookup(configNode, "provider")
		if provider, ok := yamlScalarStringValue(providerNode); ok && provider == Provider {
			markYAMLMappingPairTree(configNode, "model", nodes)
		}
	}
}

func buildDSHManagedScopeIndex(root *yaml.Node, scope dshFileManagedScope) *dshManagedScopeIndex {
	index := &dshManagedScopeIndex{
		nodes:        make(map[*yaml.Node]bool),
		aliasTargets: make(map[*yaml.Node]bool),
	}
	if root == nil || root.Kind != yaml.SequenceNode {
		return index
	}
	for _, rawTop := range root.Content {
		top := followYAMLNodeAlias(rawTop)
		if top == nil || top.Kind != yaml.MappingNode {
			continue
		}
		markDSHManagedTopLevelScope(top, index.nodes, scope)
		insertNode, hasInsert := yamlMappingLookup(top, "insert")
		if !hasInsert {
			continue
		}
		sequence := followYAMLNodeAlias(insertNode)
		if sequence == nil || sequence.Kind != yaml.SequenceNode {
			continue
		}
		for _, rawItem := range sequence.Content {
			if quickDSHMCPOwner(rawItem) != "" {
				markYAMLNodeTree(rawItem, index.nodes)
			}
		}
	}
	for node := range index.nodes {
		if node.Kind == yaml.AliasNode && node.Alias != nil {
			index.aliasTargets[node.Alias] = true
		}
	}
	return index
}

func dshUnrelatedReferenceFailure(node *yaml.Node, path string, scopes *dshManagedScopeIndex) *dshLayoutError {
	if node == nil || scopes == nil {
		return nil
	}
	displayPath := path
	if displayPath == "" {
		displayPath = "$"
	}
	if node.Kind == yaml.AliasNode && node.Alias != nil && scopes.nodes[node.Alias] {
		return &dshLayoutError{
			line:        maxLine(node.Line, 1),
			path:        displayPath,
			reason:      "cross-boundary YAML alias points into a managed DSH replacement scope; unrelated insert items may only reference data within their own extension",
			remediation: "remove the cross-boundary alias or keep anchors and aliases inside the unrelated insert item, then rerun",
		}
	}
	if node.Anchor != "" && scopes.aliasTargets[node] {
		return &dshLayoutError{
			line:        maxLine(node.Line, 1),
			path:        displayPath,
			reason:      "YAML anchor is referenced from a managed DSH replacement scope; cross-boundary references are not allowed",
			remediation: "remove the cross-boundary reference or keep anchors and aliases inside the unrelated insert item, then rerun",
		}
	}
	switch node.Kind {
	case yaml.MappingNode:
		for index := 0; index+1 < len(node.Content); index += 2 {
			keyNode := node.Content[index]
			valueNode := node.Content[index+1]
			keyPath := displayPath
			if keyNode != nil && keyNode.Value != "" {
				keyPath = dshNodePathChild(displayPath, keyNode.Value)
			}
			if failure := dshUnrelatedReferenceFailure(keyNode, keyPath, scopes); failure != nil {
				return failure
			}
			if failure := dshUnrelatedReferenceFailure(valueNode, keyPath, scopes); failure != nil {
				return failure
			}
		}
	case yaml.SequenceNode:
		for index, child := range node.Content {
			childPath := fmt.Sprintf("%s[%d]", displayPath, index)
			if failure := dshUnrelatedReferenceFailure(child, childPath, scopes); failure != nil {
				return failure
			}
		}
	}
	return nil
}

func dshOwnershipReferenceFailure(fieldName, path string, field dshOwnershipField, fallbackLine int) *dshLayoutError {
	line := maxLine(field.keyLine, fallbackLine)
	var reason, remediation string
	switch {
	case field.viaMerge:
		line = maxLine(field.mergeLine, fallbackLine)
		reason = fmt.Sprintf("YAML merge key \"<<\" supplies ownership field %s; refusing before ownership filtering", fieldName)
		remediation = "remove the merge key and write " + fieldName + " as a direct declaration, then rerun"
	case field.alias:
		if field.raw != nil && field.raw.Line > 0 {
			line = maxLine(line, field.raw.Line)
		}
		reason = fmt.Sprintf("cross-boundary YAML alias is not allowed in ownership field %s; refusing before ownership filtering", fieldName)
		remediation = "remove the alias and write " + fieldName + " as a direct declaration, then rerun"
	case field.anchor:
		if field.raw != nil && field.raw.Line > 0 {
			line = maxLine(line, field.raw.Line)
		}
		reason = fmt.Sprintf("YAML anchor is not allowed in ownership field %s; refusing before ownership filtering", fieldName)
		remediation = "remove the anchor and write " + fieldName + " as a direct declaration, then rerun"
	default:
		return nil
	}
	return &dshLayoutError{line: line, path: path, reason: reason, remediation: remediation}
}

func dshOwnershipMappingKeyReferenceFailure(mapping *yaml.Node, field, path string, fallbackLine int) *dshLayoutError {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		keyNode := mapping.Content[index]
		if keyNode == nil {
			continue
		}
		keyText := keyNode.Value
		if keyNode.Kind == yaml.AliasNode {
			if target := followYAMLNodeAlias(keyNode); target != nil && target.Value != "" {
				keyText = target.Value
			}
		}
		if keyText != field {
			continue
		}
		if keyNode.Kind == yaml.AliasNode {
			return &dshLayoutError{
				line:        maxLine(keyNode.Line, fallbackLine),
				path:        path,
				reason:      fmt.Sprintf("cross-boundary YAML alias is not allowed as ownership mapping key %s; refusing before ownership filtering", field),
				remediation: "remove the alias and write " + field + " as a direct mapping key, then rerun",
			}
		}
		if keyNode.Anchor != "" {
			return &dshLayoutError{
				line:        maxLine(keyNode.Line, fallbackLine),
				path:        path,
				reason:      fmt.Sprintf("YAML anchor is not allowed on ownership mapping key %s; refusing before ownership filtering", field),
				remediation: "remove the anchor and write " + field + " as a direct mapping key, then rerun",
			}
		}
	}
	return nil
}

func analyzeDSHMCPItem(rawItem *yaml.Node, entryIndex, itemIndex int, scopes *dshManagedScopeIndex) dshMCPItemCheck {
	item := rawItem
	if item == nil || item.Kind != yaml.MappingNode {
		return dshMCPItemCheck{}
	}
	fallbackPath := fmt.Sprintf("[%d].insert[%d]", entryIndex, itemIndex)
	if item.Anchor != "" {
		owner := quickDSHMCPOwner(item)
		displayPath := fallbackPath
		if owner != "" {
			displayPath = "insert[id=mcp-" + owner + "]"
		}
		return dshMCPItemCheck{owner: owner, managedErr: &dshLayoutError{
			line:        maxLine(item.Line, 1),
			path:        displayPath,
			reason:      "YAML anchor is not allowed on an MCP insert item; refusing before ownership filtering",
			remediation: "remove the anchor and write the MCP insert item as a direct declaration, then rerun",
		}}
	}
	if failure := validateDSHMappingKeyReferences(item, fallbackPath); failure != nil {
		return dshMCPItemCheck{fallbackErr: failure}
	}
	idField := readDSHOwnershipField(item, "id", "a non-empty string scalar")
	idServer := ""
	if idField.present && !idField.invalid {
		idServer = managedServerFromID(idField.text)
	}

	configFound, hasConfig := yamlLookupEffective(item, "config", nil)
	var configResolved *yaml.Node
	configAlias := false
	configAnchor := false
	configViaMerge := false
	configKeyLine := 0
	var serverField dshOwnershipField
	if hasConfig {
		configKeyLine = configFound.keyLine
		configViaMerge = configFound.viaMerge
		if configFound.node != nil && configFound.node.Kind == yaml.AliasNode {
			configAlias = true
		}
		if configFound.node != nil && configFound.node.Anchor != "" {
			configAnchor = true
		}
		configResolved = followYAMLNodeAlias(configFound.node)
		if configResolved != nil && configResolved.Kind == yaml.MappingNode {
			serverField = readDSHOwnershipField(configResolved, "serverName", "a non-empty string scalar")
		}
	}
	nameServer := ""
	if serverField.present && !serverField.invalid {
		nameServer = managedServerFromServerName(serverField.text)
	}
	if idServer == "" && nameServer == "" && idField.present && !idField.invalid && serverField.present && !serverField.invalid {
		if server := dynamicDSHMCPServerPair(idField.text, serverField.text); server != "" {
			idServer = server
			nameServer = server
		}
	}
	owner := idServer
	if owner == "" {
		owner = nameServer
	}
	pathBase := fallbackPath
	if owner != "" {
		pathBase = "insert[id=mcp-" + owner + "]"
	}

	if failure := dshOwnershipReferenceFailure("id", pathBase+".id", idField, rawItem.Line); failure != nil {
		return dshMCPItemCheck{owner: owner, managedErr: failure}
	}
	if hasConfig {
		configField := dshOwnershipField{
			present:   true,
			raw:       configFound.node,
			keyLine:   configKeyLine,
			viaMerge:  configViaMerge,
			mergeLine: configFound.mergeLine,
			alias:     configAlias,
			anchor:    configAnchor,
		}
		if failure := dshOwnershipReferenceFailure("config", pathBase+".config", configField, rawItem.Line); failure != nil {
			return dshMCPItemCheck{owner: owner, managedErr: failure}
		}
	}
	if configResolved != nil && configResolved.Kind == yaml.MappingNode {
		if failure := dshOwnershipMappingKeyReferenceFailure(configResolved, "serverName", pathBase+".config.serverName", rawItem.Line); failure != nil {
			return dshMCPItemCheck{owner: owner, managedErr: failure}
		}
	}
	if failure := dshOwnershipReferenceFailure("config.serverName", pathBase+".config.serverName", serverField, rawItem.Line); failure != nil {
		return dshMCPItemCheck{owner: owner, managedErr: failure}
	}
	if mergeLine, hasMerge := yamlMappingHasDirectMergeKey(item); hasMerge {
		return dshMCPItemCheck{owner: owner, managedErr: &dshLayoutError{
			line:        maxLine(mergeLine, rawItem.Line),
			path:        pathBase,
			reason:      "YAML merge key \"<<\" is not allowed in an MCP insert item; refusing before ownership filtering",
			remediation: "remove the merge key and write the MCP insert item as a direct declaration, then rerun",
		}}
	}
	if configResolved != nil && configResolved.Kind == yaml.MappingNode {
		if mergeLine, hasMerge := yamlMappingHasDirectMergeKey(configResolved); hasMerge {
			return dshMCPItemCheck{owner: owner, managedErr: &dshLayoutError{
				line:        maxLine(mergeLine, rawItem.Line),
				path:        pathBase + ".config",
				reason:      "YAML merge key \"<<\" is not allowed in MCP insert config; refusing before ownership filtering",
				remediation: "remove the merge key and write config as a direct mapping, then rerun",
			}}
		}
	}

	if idField.present && idField.invalid {
		return dshMCPItemCheck{owner: owner, managedErr: &dshLayoutError{
			line:        maxLine(idField.keyLine, rawItem.Line),
			path:        pathBase + ".id",
			reason:      idField.invalidWhy + "; refusing instead of falling back to another identifier",
			remediation: "write id as a direct non-empty string scalar such as mcp-" + serverHint(owner) + " and rerun",
		}}
	}
	if serverField.present && serverField.invalid {
		return dshMCPItemCheck{owner: owner, managedErr: &dshLayoutError{
			line:        maxLine(serverField.keyLine, configKeyLine),
			path:        pathBase + ".config.serverName",
			reason:      serverField.invalidWhy + "; refusing instead of skipping this item",
			remediation: "write config.serverName as a direct non-empty string scalar matching the managed server and rerun",
		}}
	}
	if hasConfig && !configAlias && !configAnchor && !configViaMerge && (configResolved == nil || configResolved.Kind != yaml.MappingNode) {
		line := maxLine(configKeyLine, rawItem.Line)
		if configFound.node != nil {
			line = maxLine(line, configFound.node.Line)
		}
		reason := fmt.Sprintf("insert item config must be a YAML mapping (got %s); an explicit non-mapping config cannot be inspected for serverName and is not treated as missing", dshOwnershipNodeKindDescription(configResolved))
		remediation := "write the insert item config as a YAML mapping, or remove the config key when only a managed id matches, and rerun"
		if owner != "" {
			return dshMCPItemCheck{owner: owner, managedErr: &dshLayoutError{
				line:        line,
				path:        pathBase + ".config",
				reason:      reason,
				remediation: remediation,
			}}
		}
		return dshMCPItemCheck{owner: "", fallbackErr: &dshLayoutError{
			line:        line,
			path:        fallbackPath + ".config",
			reason:      reason,
			remediation: remediation,
		}}
	}

	if owner == "" {
		if failure := dshUnrelatedReferenceFailure(rawItem, fallbackPath, scopes); failure != nil {
			return dshMCPItemCheck{fallbackErr: failure}
		}
		return dshMCPItemCheck{}
	}

	if idField.present && serverField.present {
		if idServer == "" || nameServer == "" || idServer != nameServer {
			idPath := idField.text
			if idPath == "" {
				idPath = idServer
			}
			if idPath == "" {
				idPath = nameServer
			}
			return dshMCPItemCheck{owner: owner, managedErr: &dshLayoutError{
				line: maxLine(serverField.keyLine, rawItem.Line),
				path: "insert[id=" + idPath + "].config.serverName",
				reason: fmt.Sprintf("conflicting MCP ownership: id %q and config.serverName %q refer to different services; refusing to choose by traversal order",
					idField.text, serverField.text),
				remediation: "make id and config.serverName refer to the same managed server and rerun",
			}}
		}
	}

	if line, path, reason, ok := findDSHAnchorOrAlias(rawItem, pathBase); ok {
		return dshMCPItemCheck{owner: owner, managedErr: &dshLayoutError{
			line:        maxLine(line, rawItem.Line),
			path:        path,
			reason:      reason,
			remediation: "remove anchors, aliases, and merge keys from the managed MCP item, write it as a direct declaration, and rerun",
		}}
	}
	return dshMCPItemCheck{owner: owner}
}

func serverHint(owner string) string {
	if owner == "" {
		return "S"
	}
	return owner
}

func validateDSHManagedOwnership(lines []string, root *yaml.Node, scope dshFileManagedScope) *dshLayoutError {
	if root == nil || root.Kind != yaml.SequenceNode {
		return nil
	}
	seenIDs := make(map[string]int)
	seenMCP := make(map[string]int)
	scopes := buildDSHManagedScopeIndex(root, scope)
	var fallback *dshLayoutError
	recordFallback := func(failure *dshLayoutError) {
		if fallback == nil && failure != nil {
			fallback = failure
		}
	}
	for topIndex, rawTop := range root.Content {
		topStartLine := rawTop.Line
		if start := yamlSequenceItemStartLine(lines, rawTop); start >= 0 {
			topStartLine = start + 1
		}
		if rawTop.Kind == yaml.AliasNode {
			resolved := followYAMLNodeAlias(rawTop)
			if resolved != nil && resolved.Kind == yaml.MappingNode {
				if id := quickTopLevelManagedID(resolved); id != "" {
					return &dshLayoutError{
						line:        maxLine(rawTop.Line, topStartLine),
						path:        fmt.Sprintf("[%d]", topIndex),
						reason:      fmt.Sprintf("cross-boundary YAML alias uses a managed top-level entry id %q; refusing before ownership filtering", id),
						remediation: "remove the alias and write the managed entry directly, then rerun",
					}
				}
				if server := quickTopLevelInsertServer(resolved); server != "" {
					return &dshLayoutError{
						line:        maxLine(rawTop.Line, topStartLine),
						path:        fmt.Sprintf("[%d]", topIndex),
						reason:      fmt.Sprintf("cross-boundary YAML alias uses an insert containing managed MCP server %q; refusing before ownership filtering", server),
						remediation: "remove the alias and write the insert list directly, then rerun",
					}
				}
			}
			recordFallback(&dshLayoutError{
				line:        maxLine(rawTop.Line, topStartLine),
				path:        fmt.Sprintf("[%d]", topIndex),
				reason:      "cross-boundary YAML alias is not allowed at a top-level patch entry",
				remediation: "remove the alias and write the entry directly, then rerun",
			})
			continue
		}
		if rawTop.Kind != yaml.MappingNode {
			continue
		}
		if failure := validateDSHMappingKeyReferences(rawTop, fmt.Sprintf("[%d]", topIndex)); failure != nil {
			return failure
		}
		mergeLine, hasMerge := yamlMappingHasDirectMergeKey(rawTop)

		var managedID string
		var idLine int
		if directID, hasDirectID := yamlMappingLookup(rawTop, "id"); hasDirectID {
			idLine = yamlMappingKeyNodeLine(rawTop, "id")
			if directID != nil && directID.Kind == yaml.AliasNode {
				return &dshLayoutError{
					line:        maxLine(directID.Line, idLine),
					path:        fmt.Sprintf("[%d].id", topIndex),
					reason:      "top-level ownership key id uses a cross-boundary YAML alias; refusing before ownership filtering",
					remediation: "remove the alias and write id as a direct string scalar, then rerun",
				}
			}
			if directID != nil && directID.Anchor != "" {
				return &dshLayoutError{
					line:        maxLine(directID.Line, idLine),
					path:        fmt.Sprintf("[%d].id", topIndex),
					reason:      "top-level ownership key id carries a YAML anchor that makes ownership indirect",
					remediation: "remove the anchor and write id as a direct string scalar, then rerun",
				}
			}
			text, valid := yamlScalarStringValue(directID)
			if !valid {
				return &dshLayoutError{
					line:        maxLine(idLine, topStartLine),
					path:        fmt.Sprintf("[%d].id", topIndex),
					reason:      fmt.Sprintf("top-level ownership key id has unexpected type %s; expected a non-empty string scalar", dshOwnershipNodeKindDescription(directID)),
					remediation: "write top-level id as a direct non-empty string scalar or remove the key and rerun",
				}
			}
			if managedTopLevelID(text) {
				managedID = text
			}
		} else if effectiveID, ok := yamlLookupEffective(rawTop, "id", nil); ok {
			if effectiveID.viaMerge {
				text, valid := yamlScalarStringValue(followYAMLNodeAlias(effectiveID.node))
				if valid && managedTopLevelID(text) {
					return &dshLayoutError{
						line:        maxLine(effectiveID.mergeLine, topStartLine),
						path:        fmt.Sprintf("[%d].<<", topIndex),
						reason:      fmt.Sprintf("YAML merge key \"<<\" supplies managed top-level id %q and makes ownership ambiguous", text),
						remediation: "remove the merge key and write the managed entry directly, then rerun",
					}
				}
			}
		}

		insertFound, hasInsert := yamlLookupEffective(rawTop, "insert", nil)
		insertManaged := false
		insertOwner := ""
		if hasInsert {
			if insertFound.node != nil && insertFound.node.Kind == yaml.AliasNode {
				if sequence := followYAMLNodeAlias(insertFound.node); sequence != nil && sequence.Kind == yaml.SequenceNode {
					for _, rawItem := range sequence.Content {
						if server := quickDSHMCPOwner(rawItem); server != "" {
							insertManaged = true
							insertOwner = server
							break
						}
					}
				}
				return &dshLayoutError{
					line:        maxLine(insertFound.node.Line, insertFound.keyLine),
					path:        fmt.Sprintf("[%d].insert", topIndex),
					reason:      "insert list uses a cross-boundary YAML alias; refusing before ownership filtering",
					remediation: "remove the alias and write the insert list directly, then rerun",
				}
			}
			if sequence := followYAMLNodeAlias(insertFound.node); sequence != nil && sequence.Kind == yaml.SequenceNode {
				for _, rawItem := range sequence.Content {
					if server := quickDSHMCPOwner(rawItem); server != "" {
						insertManaged = true
						insertOwner = server
						break
					}
				}
				if insertFound.viaMerge && insertManaged {
					return &dshLayoutError{
						line:        maxLine(insertFound.mergeLine, topStartLine),
						path:        fmt.Sprintf("[%d].insert", topIndex),
						reason:      fmt.Sprintf("YAML merge key \"<<\" supplies insert ownership for managed MCP server %q", insertOwner),
						remediation: "remove the merge key and write the insert list directly, then rerun",
					}
				}
			}
		}

		if managedID != "" || insertManaged {
			if hasMerge {
				ownerLabel := fmt.Sprintf("id %q", managedID)
				if managedID == "" {
					ownerLabel = fmt.Sprintf("insert for managed MCP server %q", insertOwner)
				}
				return &dshLayoutError{
					line:        maxLine(mergeLine, topStartLine),
					path:        fmt.Sprintf("[%d].<<", topIndex),
					reason:      fmt.Sprintf("YAML merge key \"<<\" makes managed top-level entry %s ambiguous", ownerLabel),
					remediation: "remove the merge key, spell out the managed entry explicitly, and rerun",
				}
			}
			if rawTop.Anchor != "" {
				path := fmt.Sprintf("[%d]", topIndex)
				if managedID != "" {
					path = "id=" + managedID
				} else {
					path = "insert[id=mcp-" + insertOwner + "]"
				}
				return &dshLayoutError{
					line:        maxLine(rawTop.Line, topStartLine),
					path:        path,
					reason:      "YAML anchor is not allowed on a managed top-level entry",
					remediation: "remove the anchor and write the managed entry directly, then rerun",
				}
			}
			if managedID != "" {
				if firstLine, exists := seenIDs[managedID]; exists {
					return &dshLayoutError{
						line:        maxLine(idLine, topStartLine),
						path:        "id=" + managedID,
						reason:      fmt.Sprintf("duplicate managed entry id %q at lines %d and %d", managedID, firstLine, maxLine(idLine, topStartLine)),
						remediation: fmt.Sprintf("keep a single direct %s entry and rerun", managedID),
					}
				}
				seenIDs[managedID] = maxLine(idLine, topStartLine)
			}
		} else {
			if hasMerge {
				recordFallback(&dshLayoutError{
					line:        maxLine(mergeLine, topStartLine),
					path:        fmt.Sprintf("[%d].<<", topIndex),
					reason:      "YAML merge key \"<<\" is not allowed in a top-level patch entry",
					remediation: "remove the merge key and spell out the entry explicitly, then rerun",
				})
			}
			if rawTop.Anchor != "" {
				recordFallback(&dshLayoutError{
					line:        maxLine(rawTop.Line, topStartLine),
					path:        fmt.Sprintf("[%d]", topIndex),
					reason:      "YAML anchor is not allowed on a top-level patch entry",
					remediation: "remove the anchor and write the entry directly, then rerun",
				})
			}
		}

		if !hasInsert || insertFound.viaMerge || (insertFound.node != nil && insertFound.node.Kind == yaml.AliasNode) {
			continue
		}
		sequence := followYAMLNodeAlias(insertFound.node)
		if sequence == nil || sequence.Kind != yaml.SequenceNode {
			continue
		}
		if sequence.Anchor != "" {
			if insertManaged {
				return &dshLayoutError{
					line:        maxLine(insertFound.keyLine, topStartLine),
					path:        fmt.Sprintf("[%d].insert", topIndex),
					reason:      "YAML anchor is not allowed on an insert list containing managed MCP items",
					remediation: "remove the anchor and write the insert list directly, then rerun",
				}
			}
			recordFallback(&dshLayoutError{
				line:        maxLine(insertFound.keyLine, topStartLine),
				path:        fmt.Sprintf("[%d].insert", topIndex),
				reason:      "YAML anchor is not allowed on a top-level insert list",
				remediation: "remove the anchor and write the insert list directly, then rerun",
			})
		}
		for itemIndex, rawItem := range sequence.Content {
			if rawItem == nil {
				continue
			}
			itemStartLine := rawItem.Line
			if start := yamlSequenceItemStartLine(lines, rawItem); start >= 0 {
				itemStartLine = start + 1
			}
			if rawItem.Kind == yaml.AliasNode {
				if server := quickDSHMCPOwner(rawItem); server != "" {
					return &dshLayoutError{
						line:        maxLine(rawItem.Line, itemStartLine),
						path:        "insert[id=mcp-" + server + "]",
						reason:      fmt.Sprintf("cross-boundary YAML alias in insert item points to managed MCP server %q", server),
						remediation: "remove the alias and write the managed MCP item as a direct declaration, then rerun",
					}
				}
				recordFallback(&dshLayoutError{
					line:        maxLine(rawItem.Line, itemStartLine),
					path:        fmt.Sprintf("[%d].insert[%d]", topIndex, itemIndex),
					reason:      "cross-boundary YAML alias is not allowed as an insert item",
					remediation: "remove the alias and write the insert item directly, then rerun",
				})
				continue
			}
			if rawItem.Kind != yaml.MappingNode {
				continue
			}
			check := analyzeDSHMCPItem(rawItem, topIndex, itemIndex, scopes)
			if check.managedErr != nil {
				return check.managedErr
			}
			recordFallback(check.fallbackErr)
			if check.owner == "" {
				continue
			}
			if firstLine, exists := seenMCP[check.owner]; exists {
				return &dshLayoutError{
					line:        maxLine(itemStartLine, rawItem.Line),
					path:        "insert[id=mcp-" + check.owner + "]",
					reason:      fmt.Sprintf("duplicate managed MCP item for %q at lines %d and %d", check.owner, firstLine, maxLine(itemStartLine, rawItem.Line)),
					remediation: "keep a single managed MCP item for each server in this file and rerun",
				}
			}
			seenMCP[check.owner] = maxLine(itemStartLine, rawItem.Line)
		}
	}
	return fallback
}

var yamlDecodeErrorLineRe = regexp.MustCompile(`yaml: line ([0-9]+)`)

func isDSHDocumentSeparatorLine(rawLine string) bool {
	return rawLine == "---" || strings.HasPrefix(rawLine, "--- ") || strings.HasPrefix(rawLine, "---\t")
}

func dshDocumentSeparatorLine(lines []string) int {
	for index, rawLine := range lines {
		if isDSHDocumentSeparatorLine(rawLine) {
			return index + 1
		}
	}
	return 0
}

func dshFirstDocumentStartsWithSeparator(lines []string, firstSeparatorLine int) bool {
	for index := 0; index < firstSeparatorLine-1; index++ {
		trimmed := strings.TrimSpace(lines[index])
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "%") {
			continue
		}
		return false
	}
	return true
}

func dshSecondDocumentStartLine(lines []string) int {
	first := dshDocumentSeparatorLine(lines)
	if first == 0 {
		return 0
	}
	if !dshFirstDocumentStartsWithSeparator(lines, first) {
		return first
	}
	for index := first; index < len(lines); index++ {
		if isDSHDocumentSeparatorLine(lines[index]) {
			return index + 1
		}
	}
	return 0
}

func dshMultipleDocumentFailure(text string) *dshLayoutError {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	decoder := yaml.NewDecoder(strings.NewReader(text))
	count := 0
	for {
		var document yaml.Node
		err := decoder.Decode(&document)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			lines := newDSHLineDoc(text).Lines()
			line := 0
			path := "$"
			if count > 0 {
				path = "[1]"
				line = dshSecondDocumentStartLine(lines)
			}
			if line == 0 {
				if match := yamlDecodeErrorLineRe.FindStringSubmatch(err.Error()); match != nil {
					if parsed, parseErr := strconv.Atoi(match[1]); parseErr == nil && parsed > 0 {
						line = parsed
					}
				}
			}
			if line == 0 {
				line = 1
			}
			return &dshLayoutError{
				line:        line,
				path:        path,
				reason:      fmt.Sprintf("cannot parse YAML document: %v; patch file must contain a single valid YAML document", err),
				remediation: "fix the YAML syntax and keep one top-level YAML sequence document, then rerun",
			}
		}
		if document.Kind == 0 {
			continue
		}
		count++
		if count > 1 {
			break
		}
	}
	if count <= 1 {
		return nil
	}
	line := dshSecondDocumentStartLine(newDSHLineDoc(text).Lines())
	if line == 0 {
		line = 1
	}
	return &dshLayoutError{
		line:        line,
		path:        "[1]",
		reason:      "patch file must contain a single YAML document; multiple documents are not supported",
		remediation: "keep one top-level YAML sequence document and rerun",
	}
}

func dshPatchRootFailure(text string) *dshLayoutError {
	root, err := parseYAMLNode(text)
	if err != nil || root == nil || root.Kind == yaml.SequenceNode {
		return nil
	}
	return &dshLayoutError{
		line:        maxLine(root.Line, 1),
		path:        "$",
		reason:      fmt.Sprintf("patch file root must be a YAML sequence of mapping items (got %s)", dshOwnershipNodeKindDescription(root)),
		remediation: "write the patch file as a top-level YAML sequence of mappings and rerun",
	}
}

func dshRootIsEmptyDocument(root *yaml.Node) bool {
	return root == nil || root.Kind == 0 || (root.Kind == yaml.DocumentNode && len(root.Content) == 0)
}

func validateDSHPatchStructure(lines []string, root *yaml.Node) *dshLayoutError {
	if dshRootIsEmptyDocument(root) {
		return nil
	}
	if root.Kind != yaml.SequenceNode {
		return &dshLayoutError{
			line:        maxLine(root.Line, 1),
			path:        "$",
			reason:      fmt.Sprintf("patch file root must be a YAML sequence of mapping items (got %s)", dshOwnershipNodeKindDescription(root)),
			remediation: "write the patch file as a top-level YAML sequence of mappings and rerun",
		}
	}
	for topIndex, rawTop := range root.Content {
		topStart := rawTop.Line
		if start := yamlSequenceItemStartLine(lines, rawTop); start >= 0 {
			topStart = start + 1
		}
		resolvedTop := followYAMLNodeAlias(rawTop)
		if resolvedTop == nil || resolvedTop.Kind != yaml.MappingNode {
			return &dshLayoutError{
				line:        maxLine(topStart, rawTop.Line),
				path:        fmt.Sprintf("[%d]", topIndex),
				reason:      fmt.Sprintf("top-level patch item must be a YAML mapping (got %s)", dshOwnershipNodeKindDescription(resolvedTop)),
				remediation: "write each top-level patch item as a YAML mapping and rerun",
			}
		}
		insertNode, hasInsert := yamlMappingLookup(resolvedTop, "insert")
		if !hasInsert {
			continue
		}
		insertLine := yamlMappingKeyNodeLine(resolvedTop, "insert")
		if insertLine == 0 {
			insertLine = topStart
		}
		resolvedInsert := followYAMLNodeAlias(insertNode)
		if resolvedInsert == nil || resolvedInsert.Kind != yaml.SequenceNode {
			return &dshLayoutError{
				line:        maxLine(insertLine, topStart),
				path:        fmt.Sprintf("[%d].insert", topIndex),
				reason:      fmt.Sprintf("insert must be a YAML list of mapping items (got %s)", dshOwnershipNodeKindDescription(resolvedInsert)),
				remediation: "write insert as a YAML list of mapping items or remove the key and rerun",
			}
		}
		for itemIndex, rawItem := range resolvedInsert.Content {
			itemStart := rawItem.Line
			if start := yamlSequenceItemStartLine(lines, rawItem); start >= 0 {
				itemStart = start + 1
			}
			resolvedItem := followYAMLNodeAlias(rawItem)
			if resolvedItem == nil || resolvedItem.Kind != yaml.MappingNode {
				return &dshLayoutError{
					line:        maxLine(itemStart, rawItem.Line),
					path:        fmt.Sprintf("[%d].insert[%d]", topIndex, itemIndex),
					reason:      fmt.Sprintf("insert item must be a YAML mapping (got %s)", dshOwnershipNodeKindDescription(resolvedItem)),
					remediation: "write every insert item as a YAML mapping and rerun",
				}
			}
		}
	}
	return nil
}

func managedPluginNameForID(id string) string {
	switch id {
	case "llm-pi-ai":
		return "@deepseek-ai/dsh-llm-pi-ai"
	case "agent-default-model":
		return "@deepseek-ai/dsh-agent-default-model"
	default:
		return ""
	}
}

func validateDSHManagedPluginName(mapping *yaml.Node, expected, path string, fallbackLine int) *dshLayoutError {
	found, ok := yamlLookupEffective(mapping, "name", nil)
	if !ok {
		return nil
	}
	line := maxLine(found.keyLine, fallbackLine)
	if found.node != nil {
		if found.node.Kind == yaml.AliasNode {
			return &dshLayoutError{
				line:        maxLine(found.node.Line, line),
				path:        path + ".name",
				reason:      "cross-boundary YAML alias is not allowed in a managed plugin name",
				remediation: fmt.Sprintf("remove the alias and write name as the direct plugin string %q, then rerun", expected),
			}
		}
		if found.node.Anchor != "" {
			return &dshLayoutError{
				line:        maxLine(found.node.Line, line),
				path:        path + ".name",
				reason:      "YAML anchor is not allowed in a managed plugin name",
				remediation: fmt.Sprintf("remove the anchor and write name as the direct plugin string %q, then rerun", expected),
			}
		}
		line = maxLine(line, found.node.Line)
	}
	if found.viaMerge {
		return &dshLayoutError{
			line:        maxLine(found.mergeLine, line),
			path:        path + ".name",
			reason:      "YAML merge key \"<<\" supplies a managed plugin name and makes ownership ambiguous",
			remediation: fmt.Sprintf("remove the merge key and write name as the direct plugin string %q, then rerun", expected),
		}
	}
	resolved := followYAMLNodeAlias(found.node)
	text, valid := yamlScalarStringValue(resolved)
	if !valid {
		return &dshLayoutError{
			line:        line,
			path:        path + ".name",
			reason:      fmt.Sprintf("managed plugin name must be a string matching plugin %q or missing (got %s)", expected, dshOwnershipNodeKindDescription(resolved)),
			remediation: fmt.Sprintf("set name to %q or remove the name key and rerun", expected),
		}
	}
	if text != expected {
		return &dshLayoutError{
			line:        line,
			path:        path + ".name",
			reason:      fmt.Sprintf("conflicting plugin name %q: managed entry requires plugin %q; refusing to overwrite another plugin name", text, expected),
			remediation: fmt.Sprintf("set name to %q or remove the name key and rerun", expected),
		}
	}
	return nil
}

func validateDSHManagedPluginNames(lines []string, root *yaml.Node) *dshLayoutError {
	if dshRootIsEmptyDocument(root) || root.Kind != yaml.SequenceNode {
		return nil
	}
	for _, rawTop := range root.Content {
		top := followYAMLNodeAlias(rawTop)
		if top == nil || top.Kind != yaml.MappingNode {
			continue
		}
		if idNode, hasID := yamlMappingLookup(top, "id"); hasID {
			if id, ok := yamlScalarStringValue(followYAMLNodeAlias(idNode)); ok {
				if expected := managedPluginNameForID(id); expected != "" {
					startLine := rawTop.Line
					if start := yamlSequenceItemStartLine(lines, rawTop); start >= 0 {
						startLine = start + 1
					}
					if failure := validateDSHManagedPluginName(top, expected, "id="+id, startLine); failure != nil {
						return failure
					}
				}
			}
		}
		insertNode, hasInsert := yamlMappingLookup(top, "insert")
		if !hasInsert {
			continue
		}
		sequence := followYAMLNodeAlias(insertNode)
		if sequence == nil || sequence.Kind != yaml.SequenceNode {
			continue
		}
		for _, rawItem := range sequence.Content {
			item := followYAMLNodeAlias(rawItem)
			if item == nil || item.Kind != yaml.MappingNode {
				continue
			}
			owner := quickDSHMCPOwner(item)
			if owner == "" {
				continue
			}
			itemLine := rawItem.Line
			if start := yamlSequenceItemStartLine(lines, rawItem); start >= 0 {
				itemLine = start + 1
			}
			if failure := validateDSHManagedPluginName(item, "@deepseek-ai/dsh-mcp-client", "insert[id=mcp-"+owner+"]", itemLine); failure != nil {
				return failure
			}
		}
	}
	return nil
}

func validateDSHEnvVarName(name string) bool {
	if name == "" {
		return false
	}
	for index, ch := range name {
		if index == 0 {
			if !(ch == '_' || (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z')) {
				return false
			}
			continue
		}
		if !(ch == '_' || (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9')) {
			return false
		}
	}
	return true
}

func dshProviderFieldLine(mapping *yaml.Node, key string, value *yaml.Node) int {
	line := yamlMappingKeyNodeLine(mapping, key)
	if value != nil {
		line = maxLine(line, value.Line)
	}
	return maxLine(line, 1)
}

func validateDSHHeaderMapping(mapping *yaml.Node, basePath string, envNames bool, fallbackLine int) *dshLayoutError {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		line := fallbackLine
		if mapping != nil {
			line = maxLine(mapping.Line, fallbackLine)
		}
		return &dshLayoutError{
			line:        line,
			path:        basePath,
			reason:      fmt.Sprintf("header table must be a YAML mapping (got %s)", dshOwnershipNodeKindDescription(mapping)),
			remediation: "write the header table as a YAML mapping or remove it and rerun",
		}
	}
	seen := make(map[string]string)
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		keyNode := mapping.Content[index]
		valueNode := mapping.Content[index+1]
		line := maxLine(keyNode.Line, fallbackLine)
		if keyNode.Kind != yaml.ScalarNode || keyNode.ShortTag() != "!!str" || !yamlScalarTextNonEmpty(keyNode.Value) {
			return &dshLayoutError{
				line:        line,
				path:        basePath,
				reason:      fmt.Sprintf("header name must be a non-empty string scalar (got %s)", dshOwnershipNodeKindDescription(keyNode)),
				remediation: "write each header name as a non-empty string and rerun",
			}
		}
		folded := strings.ToLower(keyNode.Value)
		if previous, exists := seen[folded]; exists {
			return &dshLayoutError{
				line:        line,
				path:        basePath,
				reason:      fmt.Sprintf("duplicate header name %q conflicts with %q ignoring case in the same header table", keyNode.Value, previous),
				remediation: "keep one scalar value per header name and rerun",
			}
		}
		seen[folded] = keyNode.Value
		resolved := followYAMLNodeAlias(valueNode)
		valueLine := maxLine(line, valueNode.Line)
		if resolved == nil {
			resolved = valueNode
		}
		valueLine = maxLine(valueLine, resolved.Line)
		if envNames {
			text, valid := yamlScalarStringValue(resolved)
			if !valid || !validateDSHEnvVarName(text) {
				return &dshLayoutError{
					line:        valueLine,
					path:        basePath + "." + keyNode.Value,
					reason:      fmt.Sprintf("header %q environment value must be an environment variable name string (got %s)", keyNode.Value, dshOwnershipNodeKindDescription(resolved)),
					remediation: "write the header value as an environment variable name string and rerun",
				}
			}
			continue
		}
		valid := false
		if resolved != nil && resolved.Kind == yaml.ScalarNode {
			if _, ok := yamlScalarStringValue(resolved); ok {
				valid = true
			} else if isJsTag(resolved.Tag) || isJsTag(resolved.ShortTag()) {
				valid = true
			}
		}
		if !valid {
			return &dshLayoutError{
				line:        valueLine,
				path:        basePath + "." + keyNode.Value,
				reason:      fmt.Sprintf("header %q value must be a scalar string or scalar !!js expression (got %s)", keyNode.Value, dshOwnershipNodeKindDescription(resolved)),
				remediation: "write one scalar string or scalar !!js expression per header value and rerun",
			}
		}
	}
	return nil
}

func validateDSHProviderValueTypes(lines []string, magpieNode *yaml.Node, magpiePath string) *dshLayoutError {
	if magpieNode == nil || magpieNode.Kind != yaml.MappingNode {
		return nil
	}
	for _, key := range []string{"baseURL", "api", "apiKeyEnv"} {
		valueNode, has := yamlMappingLookup(magpieNode, key)
		if !has {
			continue
		}
		line := dshProviderFieldLine(magpieNode, key, valueNode)
		resolved := followYAMLNodeAlias(valueNode)
		text, valid := yamlScalarStringValue(resolved)
		if key == "apiKeyEnv" {
			if !valid || !validateDSHEnvVarName(text) {
				return &dshLayoutError{
					line:        line,
					path:        magpiePath + "." + key,
					reason:      fmt.Sprintf("%s must be an environment variable name string (got %s)", key, dshOwnershipNodeKindDescription(resolved)),
					remediation: fmt.Sprintf("write %s as a literal environment variable name such as MAGPIE_API_KEY and rerun", key),
				}
			}
			continue
		}
		if !valid {
			return &dshLayoutError{
				line:        line,
				path:        magpiePath + "." + key,
				reason:      fmt.Sprintf("%s must be a non-empty string scalar (got %s)", key, dshOwnershipNodeKindDescription(resolved)),
				remediation: fmt.Sprintf("write %s as a literal string scalar and rerun", key),
			}
		}
	}
	if valueNode, has := yamlMappingLookup(magpieNode, "apiKey"); has {
		line := dshProviderFieldLine(magpieNode, "apiKey", valueNode)
		resolved := followYAMLNodeAlias(valueNode)
		valid := false
		if resolved != nil && resolved.Kind == yaml.ScalarNode {
			if _, ok := yamlScalarStringValue(resolved); ok {
				valid = true
			} else if isJsTag(resolved.Tag) || isJsTag(resolved.ShortTag()) {
				valid = true
			}
		}
		if !valid {
			return &dshLayoutError{
				line:        line,
				path:        magpiePath + ".apiKey",
				reason:      fmt.Sprintf("apiKey must be a non-empty string scalar or scalar !!js expression (got %s)", dshOwnershipNodeKindDescription(resolved)),
				remediation: "write apiKey as a string or scalar !!js expression, or remove it and rerun",
			}
		}
	}
	if valueNode, has := yamlMappingLookup(magpieNode, "headers"); has {
		line := dshProviderFieldLine(magpieNode, "headers", valueNode)
		resolved := followYAMLNodeAlias(valueNode)
		if resolved == nil || resolved.Kind != yaml.MappingNode {
			return &dshLayoutError{
				line:        line,
				path:        magpiePath + ".headers",
				reason:      fmt.Sprintf("headers must be a YAML mapping (got %s)", dshOwnershipNodeKindDescription(resolved)),
				remediation: "write headers as a YAML mapping or remove it and rerun",
			}
		}
		if failure := validateDSHHeaderMapping(resolved, magpiePath+".headers", false, line); failure != nil {
			return failure
		}
	}
	if valueNode, has := yamlMappingLookup(magpieNode, "env_http_headers"); has {
		line := dshProviderFieldLine(magpieNode, "env_http_headers", valueNode)
		resolved := followYAMLNodeAlias(valueNode)
		if resolved == nil || resolved.Kind != yaml.MappingNode {
			return &dshLayoutError{
				line:        line,
				path:        magpiePath + ".env_http_headers",
				reason:      fmt.Sprintf("env_http_headers must be a YAML mapping (got %s)", dshOwnershipNodeKindDescription(resolved)),
				remediation: "write env_http_headers as a YAML mapping or remove it and rerun",
			}
		}
		if failure := validateDSHHeaderMapping(resolved, magpiePath+".env_http_headers", true, line); failure != nil {
			return failure
		}
	}
	_ = lines
	return nil
}

func dshModelValueDescription(node *yaml.Node) string {
	if node != nil && node.Kind == yaml.ScalarNode && node.ShortTag() == "!!int" {
		cleaned := strings.ReplaceAll(node.Value, "_", "")
		if parsed, err := strconv.ParseInt(cleaned, 0, 64); err == nil {
			if parsed < 0 {
				return "negative integer"
			}
			return "integer"
		}
		return "invalid integer scalar"
	}
	return dshOwnershipNodeKindDescription(node)
}

func validateDSHModelMetadata(lines []string, mapping *yaml.Node, basePath string, itemLine int) *dshLayoutError {
	for _, field := range []string{"contextWindow", "maxTokens"} {
		valueNode, has := yamlMappingLookup(mapping, field)
		if !has {
			continue
		}
		keyLine := maxLine(yamlMappingKeyNodeLine(mapping, field), itemLine)
		resolved := followYAMLNodeAlias(valueNode)
		valid := false
		if resolved != nil && resolved.Kind == yaml.ScalarNode && resolved.ShortTag() == "!!int" {
			cleaned := strings.ReplaceAll(resolved.Value, "_", "")
			if parsed, err := strconv.ParseInt(cleaned, 0, 64); err == nil && parsed >= 0 {
				valid = true
			}
		}
		if !valid {
			return &dshLayoutError{
				line:        maxLine(keyLine, valueNode.Line),
				path:        basePath + "." + field,
				reason:      fmt.Sprintf("%s must be a non-negative integer scalar (got %s)", field, dshModelValueDescription(resolved)),
				remediation: fmt.Sprintf("write %s as a non-negative integer without quotes and rerun", field),
			}
		}
	}
	if valueNode, has := yamlMappingLookup(mapping, "input"); has {
		keyLine := maxLine(yamlMappingKeyNodeLine(mapping, "input"), itemLine)
		resolved := followYAMLNodeAlias(valueNode)
		if resolved == nil || resolved.Kind != yaml.SequenceNode {
			return &dshLayoutError{
				line:        maxLine(keyLine, valueNode.Line),
				path:        basePath + ".input",
				reason:      fmt.Sprintf("input must be a sequence of non-empty strings (got %s)", dshOwnershipNodeKindDescription(resolved)),
				remediation: "write input as a YAML list of non-empty strings or remove it and rerun",
			}
		}
		for index, rawItem := range resolved.Content {
			item := followYAMLNodeAlias(rawItem)
			if _, ok := yamlScalarStringValue(item); !ok {
				itemLine := maxLine(rawItem.Line, keyLine)
				return &dshLayoutError{
					line:        itemLine,
					path:        fmt.Sprintf("%s.input[%d]", basePath, index),
					reason:      fmt.Sprintf("input item must be a non-empty string scalar (got %s)", dshOwnershipNodeKindDescription(item)),
					remediation: "write every input entry as a non-empty string and rerun",
				}
			}
		}
	}
	return nil
}

func validateDSHProviderModelsType(lines []string, magpieNode *yaml.Node, magpiePath string) *dshLayoutError {
	modelsNode, hasModels := yamlMappingLookup(magpieNode, "models")
	if !hasModels || modelsNode == nil {
		return nil
	}
	if modelsNode.Kind != yaml.SequenceNode {
		line := maxLine(yamlMappingKeyNodeLine(magpieNode, "models"), modelsNode.Line)
		return &dshLayoutError{
			line:        line,
			path:        magpiePath + ".models",
			reason:      fmt.Sprintf("models is not a YAML list (unsupported type: %s); refusing rather than treating it as empty", yamlNodeKindLabel(modelsNode)),
			remediation: "write models as a YAML list such as [] or [{id: local, label: keep}] and rerun",
		}
	}
	seen := make(map[string]int)
	for index, rawItem := range modelsNode.Content {
		itemLine := maxLine(rawItem.Line, 1)
		path := fmt.Sprintf("%s.models[%d]", magpiePath, index)
		resolved := followYAMLNodeAlias(rawItem)
		modelID := ""
		if resolved == nil {
			return &dshLayoutError{
				line:        itemLine,
				path:        path,
				reason:      "model item must be a non-empty string scalar or a mapping with a direct string id (got missing)",
				remediation: "write model entries as strings or mappings with a direct string id and rerun",
			}
		}
		switch resolved.Kind {
		case yaml.ScalarNode:
			text, ok := yamlScalarStringValue(resolved)
			if !ok {
				return &dshLayoutError{
					line:        itemLine,
					path:        path,
					reason:      fmt.Sprintf("model item must be a non-empty string scalar or a mapping with a direct string id (got %s)", dshOwnershipNodeKindDescription(resolved)),
					remediation: "write model entries as strings or mappings with a direct string id and rerun",
				}
			}
			modelID = text
		case yaml.MappingNode:
			idNode, hasID := yamlMappingLookup(resolved, "id")
			if !hasID {
				return &dshLayoutError{
					line:        itemLine,
					path:        path,
					reason:      "model mapping is missing a direct string id; nested-only or indirect ids are not allowed",
					remediation: "write each model mapping with a direct string id or use a string model entry and rerun",
				}
			}
			idLine := maxLine(yamlMappingKeyNodeLine(resolved, "id"), itemLine)
			idText, ok := yamlScalarStringValue(followYAMLNodeAlias(idNode))
			if !ok {
				return &dshLayoutError{
					line:        maxLine(idLine, idNode.Line),
					path:        path + ".id",
					reason:      fmt.Sprintf("model id must be a non-empty string scalar (got %s)", dshOwnershipNodeKindDescription(followYAMLNodeAlias(idNode))),
					remediation: "write model id as a direct non-empty string scalar and rerun",
				}
			}
			modelID = idText
			if failure := validateDSHModelMetadata(lines, resolved, path, itemLine); failure != nil {
				return failure
			}
		default:
			return &dshLayoutError{
				line:        itemLine,
				path:        path,
				reason:      fmt.Sprintf("model item must be a non-empty string scalar or a mapping with a direct string id (got %s)", dshOwnershipNodeKindDescription(resolved)),
				remediation: "write model entries as strings or mappings with a direct string id and rerun",
			}
		}
		if firstIndex, exists := seen[modelID]; exists {
			return &dshLayoutError{
				line:        itemLine,
				path:        path,
				reason:      fmt.Sprintf("duplicate model id %q at indices %d and %d", modelID, firstIndex, index),
				remediation: "remove or rename one of the duplicate model entries (string models and mapping id share one rule) and rerun",
			}
		}
		seen[modelID] = index
	}
	return nil
}

func validateDSHProviderTypes(lines []string, magpieNode *yaml.Node, magpiePath string) *dshLayoutError {
	if failure := validateDSHProviderModelsType(lines, magpieNode, magpiePath); failure != nil {
		return failure
	}
	if failure := validateDSHProviderValueTypes(lines, magpieNode, magpiePath); failure != nil {
		return failure
	}
	return nil
}

func duplicateModelIDDetails(models any) (string, int, int, bool) {
	list, ok := models.([]any)
	if !ok {
		return "", 0, 0, false
	}
	seen := make(map[string]int)
	for index, raw := range list {
		id := ""
		switch typed := raw.(type) {
		case string:
			id = typed
		case *Map:
			id, _ = typed.GetString("id")
		}
		if id == "" {
			continue
		}
		if first, exists := seen[id]; exists {
			return id, first, index, true
		}
		seen[id] = index
	}
	return "", 0, 0, false
}

func validateDSHDefaultModelEntry(entry *yaml.Node, startLine int, scope dshFileManagedScope) *dshLayoutError {
	if failure := validateDSHMappingKeyReferences(entry, fmt.Sprintf("[%d]", entry.Line)); failure != nil {
		if failure.line < startLine {
			failure.line = startLine
		}
		return failure
	}
	configNode, hasConfig := yamlMappingLookup(entry, "config")
	if !hasConfig {
		return &dshLayoutError{
			line:        startLine,
			path:        "id=agent-default-model.config",
			reason:      "managed default entry is missing direct config mapping required for explicit provider ownership; refusing to infer a provider",
			remediation: "add a direct config mapping with an explicit provider and rerun",
		}
	}
	configLine := maxLine(yamlMappingKeyNodeLine(entry, "config"), startLine)
	if configNode == nil {
		return &dshLayoutError{
			line:        configLine,
			path:        "id=agent-default-model.config",
			reason:      "managed default entry config must be a YAML mapping (got missing)",
			remediation: "write direct config as a mapping with an explicit provider and rerun",
		}
	}
	if configNode.Kind == yaml.AliasNode {
		return &dshLayoutError{
			line:        maxLine(configNode.Line, configLine),
			path:        "id=agent-default-model.config",
			reason:      "cross-boundary YAML alias is not allowed in a managed default config",
			remediation: "remove the alias and write direct config as a mapping with an explicit provider and rerun",
		}
	}
	if configNode.Anchor != "" {
		return &dshLayoutError{
			line:        maxLine(configNode.Line, configLine),
			path:        "id=agent-default-model.config",
			reason:      "YAML anchor is not allowed in a managed default config",
			remediation: "remove the anchor and write direct config as a mapping with an explicit provider and rerun",
		}
	}
	if configNode.Kind != yaml.MappingNode {
		return &dshLayoutError{
			line:        maxLine(configNode.Line, configLine),
			path:        "id=agent-default-model.config",
			reason:      fmt.Sprintf("managed default entry config must be a YAML mapping (got %s)", yamlNodeKindLabel(configNode)),
			remediation: "write direct config as a mapping with an explicit provider and rerun",
		}
	}
	if mergeLine, ok := yamlMappingHasDirectMergeKey(configNode); ok {
		return &dshLayoutError{
			line:        maxLine(mergeLine, configLine),
			path:        "id=agent-default-model.config",
			reason:      "YAML merge key \"<<\" makes direct config ownership ambiguous",
			remediation: "remove merge keys and spell out direct config.provider and config.model explicitly, then rerun",
		}
	}
	if failure := validateDSHMappingKeyReferences(configNode, "id=agent-default-model.config"); failure != nil {
		return failure
	}
	providerNode, hasProvider := yamlMappingLookup(configNode, "provider")
	providerLine := maxLine(yamlMappingKeyNodeLine(configNode, "provider"), configLine)
	if !hasProvider {
		reason := "managed default entry config is missing direct provider; refusing to infer or switch providers"
		if len(configNode.Content) == 0 {
			reason = "managed default entry config is empty; missing direct provider; refusing to infer or switch providers"
		}
		return &dshLayoutError{
			line:        providerLine,
			path:        "id=agent-default-model.config.provider",
			reason:      reason,
			remediation: "set config.provider explicitly to magpie or the intended provider and rerun",
		}
	}
	if providerNode == nil {
		return &dshLayoutError{
			line:        providerLine,
			path:        "id=agent-default-model.config.provider",
			reason:      "default config.provider must be a non-empty string scalar (got missing)",
			remediation: "write config.provider as a direct non-empty string scalar and rerun",
		}
	}
	if providerNode.Kind == yaml.AliasNode {
		return &dshLayoutError{
			line:        maxLine(providerNode.Line, providerLine),
			path:        "id=agent-default-model.config.provider",
			reason:      "cross-boundary YAML alias is not allowed in default config.provider",
			remediation: "remove the alias and write config.provider as a direct non-empty string scalar and rerun",
		}
	}
	if providerNode.Anchor != "" {
		return &dshLayoutError{
			line:        maxLine(providerNode.Line, providerLine),
			path:        "id=agent-default-model.config.provider",
			reason:      "YAML anchor is not allowed in default config.provider",
			remediation: "remove the anchor and write config.provider as a direct non-empty string scalar and rerun",
		}
	}
	provider, validProvider := yamlScalarStringValue(providerNode)
	if !validProvider {
		return &dshLayoutError{
			line:        maxLine(providerNode.Line, providerLine),
			path:        "id=agent-default-model.config.provider",
			reason:      fmt.Sprintf("default config.provider must be a non-empty string scalar (got %s)", dshOwnershipNodeKindDescription(providerNode)),
			remediation: "write config.provider as a direct non-empty string scalar and rerun",
		}
	}
	if provider != "magpie" || !scope.defaultModelManaged {
		return nil
	}
	modelNode, hasModel := yamlMappingLookup(configNode, "model")
	if !hasModel {
		return nil
	}
	modelLine := maxLine(yamlMappingKeyNodeLine(configNode, "model"), configLine)
	if modelNode == nil {
		return &dshLayoutError{
			line:        modelLine,
			path:        "id=agent-default-model.config.model",
			reason:      "default config.model must be a non-empty string scalar or missing (got missing)",
			remediation: "write config.model as a direct non-empty string scalar or remove it and rerun",
		}
	}
	if modelNode.Kind == yaml.AliasNode {
		return &dshLayoutError{
			line:        maxLine(modelNode.Line, modelLine),
			path:        "id=agent-default-model.config.model",
			reason:      "cross-boundary YAML alias is not allowed in default config.model",
			remediation: "remove the alias and write config.model as a direct non-empty string scalar or remove it and rerun",
		}
	}
	if modelNode.Anchor != "" {
		return &dshLayoutError{
			line:        maxLine(modelNode.Line, modelLine),
			path:        "id=agent-default-model.config.model",
			reason:      "YAML anchor is not allowed in default config.model",
			remediation: "remove the anchor and write config.model as a direct non-empty string scalar or remove it and rerun",
		}
	}
	if _, validModel := yamlScalarStringValue(modelNode); !validModel {
		return &dshLayoutError{
			line:        maxLine(modelNode.Line, modelLine),
			path:        "id=agent-default-model.config.model",
			reason:      fmt.Sprintf("default config.model must be a non-empty string scalar or missing (got %s)", dshOwnershipNodeKindDescription(modelNode)),
			remediation: "write config.model as a direct non-empty string scalar or remove it and rerun",
		}
	}
	return nil
}

func validateDSHDefaultModelTypes(lines []string, root *yaml.Node, scope dshFileManagedScope) *dshLayoutError {
	if dshRootIsEmptyDocument(root) || root.Kind != yaml.SequenceNode {
		return nil
	}
	for _, rawTop := range root.Content {
		top := followYAMLNodeAlias(rawTop)
		if top == nil || top.Kind != yaml.MappingNode {
			continue
		}
		idNode, hasID := yamlMappingLookup(top, "id")
		if !hasID {
			continue
		}
		id, ok := yamlScalarStringValue(followYAMLNodeAlias(idNode))
		if !ok || id != "agent-default-model" {
			continue
		}
		startLine := maxLine(rawTop.Line, 1)
		if start := yamlSequenceItemStartLine(lines, rawTop); start >= 0 {
			startLine = maxLine(start+1, 1)
		}
		if failure := validateDSHDefaultModelEntry(top, startLine, scope); failure != nil {
			return failure
		}
	}
	return nil
}

func validateDSHMCPItemTypes(lines []string, item *yaml.Node, basePath string, fallbackLine int) *dshLayoutError {
	if item == nil || item.Kind != yaml.MappingNode {
		return nil
	}
	configNode, hasConfig := yamlMappingLookup(item, "config")
	if !hasConfig {
		return nil
	}
	configLine := maxLine(yamlMappingKeyNodeLine(item, "config"), fallbackLine)
	if configNode == nil || configNode.Kind != yaml.MappingNode {
		line := configLine
		if configNode != nil {
			line = maxLine(line, configNode.Line)
		}
		return &dshLayoutError{
			line:        line,
			path:        basePath + ".config",
			reason:      fmt.Sprintf("managed MCP config must be a YAML mapping (got %s); an explicit non-mapping config is not treated as missing", dshOwnershipNodeKindDescription(configNode)),
			remediation: "write MCP config as a YAML mapping, or remove it when only the managed id matches, and rerun",
		}
	}
	for _, key := range []string{"url", "transport"} {
		valueNode, has := yamlMappingLookup(configNode, key)
		if !has {
			continue
		}
		line := maxLine(dshProviderFieldLine(configNode, key, valueNode), fallbackLine)
		if _, valid := yamlScalarStringValue(valueNode); !valid {
			return &dshLayoutError{
				line:        line,
				path:        basePath + ".config." + key,
				reason:      fmt.Sprintf("MCP config.%s must be a non-empty string scalar (got %s)", key, dshOwnershipNodeKindDescription(valueNode)),
				remediation: fmt.Sprintf("write config.%s as a literal non-empty string scalar and rerun", key),
			}
		}
	}
	if valueNode, has := yamlMappingLookup(configNode, "failOnStartupError"); has {
		line := maxLine(dshProviderFieldLine(configNode, "failOnStartupError", valueNode), fallbackLine)
		if valueNode == nil || valueNode.Kind != yaml.ScalarNode || valueNode.ShortTag() != "!!bool" || !validYAMLBooleanScalarValue(valueNode.Value) {
			return &dshLayoutError{
				line:        line,
				path:        basePath + ".config.failOnStartupError",
				reason:      fmt.Sprintf("MCP config.failOnStartupError must be a YAML boolean (bool) scalar true or false (got %s)", dshOwnershipNodeKindDescription(valueNode)),
				remediation: "write config.failOnStartupError as true or false, or remove it and rerun",
			}
		}
	}
	if valueNode, has := yamlMappingLookup(configNode, "headers"); has {
		line := maxLine(dshProviderFieldLine(configNode, "headers", valueNode), fallbackLine)
		if valueNode == nil || valueNode.Kind != yaml.MappingNode {
			return &dshLayoutError{
				line:        line,
				path:        basePath + ".config.headers",
				reason:      fmt.Sprintf("MCP config.headers must be a YAML mapping (got %s)", dshOwnershipNodeKindDescription(valueNode)),
				remediation: "write config.headers as a YAML mapping or remove it and rerun",
			}
		}
		if failure := validateDSHHeaderMapping(valueNode, basePath+".config.headers", false, line); failure != nil {
			return failure
		}
	}
	if valueNode, has := yamlMappingLookup(configNode, "apiKeyEnv"); has {
		line := maxLine(dshProviderFieldLine(configNode, "apiKeyEnv", valueNode), fallbackLine)
		text, valid := yamlScalarStringValue(valueNode)
		if !valid || !validateDSHEnvVarName(text) {
			return &dshLayoutError{
				line:        line,
				path:        basePath + ".config.apiKeyEnv",
				reason:      fmt.Sprintf("MCP config.apiKeyEnv must be a literal environment variable name string matching [A-Za-z_][A-Za-z0-9_]* (got %s)", dshOwnershipNodeKindDescription(valueNode)),
				remediation: "write config.apiKeyEnv as a literal environment variable name such as MAGPIE_API_KEY and rerun",
			}
		}
	}
	_ = lines
	return nil
}

func validateDSHMCPItemTypesAll(lines []string, root *yaml.Node) *dshLayoutError {
	if dshRootIsEmptyDocument(root) || root.Kind != yaml.SequenceNode {
		return nil
	}
	for _, rawTop := range root.Content {
		top := followYAMLNodeAlias(rawTop)
		if top == nil || top.Kind != yaml.MappingNode {
			continue
		}
		insertNode, hasInsert := yamlMappingLookup(top, "insert")
		if !hasInsert {
			continue
		}
		sequence := followYAMLNodeAlias(insertNode)
		if sequence == nil || sequence.Kind != yaml.SequenceNode {
			continue
		}
		for _, rawItem := range sequence.Content {
			item := followYAMLNodeAlias(rawItem)
			if item == nil || item.Kind != yaml.MappingNode {
				continue
			}
			server := quickDSHMCPOwner(item)
			if server == "" {
				continue
			}
			startLine := maxLine(item.Line, 1)
			if start := yamlSequenceItemStartLine(lines, rawItem); start >= 0 {
				startLine = maxLine(start+1, 1)
			}
			if failure := validateDSHMCPItemTypes(lines, item, "insert[id=mcp-"+server+"]", startLine); failure != nil {
				return failure
			}
		}
	}
	return nil
}

func validateDSHMappingKeyReferences(mapping *yaml.Node, basePath string) *dshLayoutError {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		keyNode := mapping.Content[index]
		if keyNode == nil {
			continue
		}
		keyText := keyNode.Value
		if keyNode.Kind == yaml.AliasNode {
			if target := followYAMLNodeAlias(keyNode); target != nil && target.Value != "" {
				keyText = target.Value
			}
		}
		keyPath := basePath
		if keyText != "" {
			keyPath = dshNodePathChild(basePath, keyText)
		}
		if keyNode.Kind == yaml.AliasNode {
			return &dshLayoutError{
				line:        maxLine(keyNode.Line, 1),
				path:        keyPath,
				reason:      "cross-boundary YAML alias is not allowed as a mapping key in managed DSH configuration",
				remediation: "remove the alias and write the mapping key directly, then rerun",
			}
		}
		if keyNode.Anchor != "" {
			return &dshLayoutError{
				line:        maxLine(keyNode.Line, 1),
				path:        keyPath,
				reason:      "YAML anchor is not allowed on a mapping key in managed DSH configuration",
				remediation: "remove the anchor from the mapping key and rerun",
			}
		}
	}
	return nil
}

func dshNodePathChild(base, key string) string {
	if base == "" {
		return key
	}
	return base + "." + key
}

func findUnknownYAMLTagFailure(node *yaml.Node, path string) *dshLayoutError {
	if node == nil {
		return nil
	}
	if isUnknownYAMLTag(node) {
		line := maxLine(node.Line, 1)
		failurePath := path
		if failurePath == "" {
			failurePath = "$"
		}
		return &dshLayoutError{
			line:        line,
			path:        failurePath,
			reason:      fmt.Sprintf("unknown YAML tag %q is not allowed in DSH configuration; expected a plain YAML value such as a scalar string or scalar !!js expression (got %s with tag %q)", node.Tag, yamlNodeKindLabel(node), node.Tag),
			remediation: "remove the unknown YAML tag and write a plain YAML value or scalar !!js expression, then rerun",
		}
	}
	switch node.Kind {
	case yaml.MappingNode:
		for index := 0; index+1 < len(node.Content); index += 2 {
			keyNode := node.Content[index]
			valueNode := node.Content[index+1]
			keyPath := dshNodePathChild(path, keyNode.Value)
			if failure := findUnknownYAMLTagFailure(keyNode, keyPath); failure != nil {
				return failure
			}
			isMergeKey := yamlKeyIsMerge(keyNode)
			if !isMergeKey && (keyNode == nil || keyNode.Kind != yaml.ScalarNode || keyNode.ShortTag() != "!!str" || !yamlScalarTextNonEmpty(keyNode.Value)) {
				line := maxLine(keyNode.Line, 1)
				return &dshLayoutError{
					line:        line,
					path:        keyPath,
					reason:      fmt.Sprintf("mapping key must be a non-empty string scalar (got %s); non-string YAML mapping keys cannot be preserved losslessly", dshOwnershipNodeKindDescription(keyNode)),
					remediation: "rewrite the mapping key as a non-empty string scalar and rerun",
				}
			}
			if failure := findUnknownYAMLTagFailure(valueNode, keyPath); failure != nil {
				return failure
			}
		}
	case yaml.SequenceNode:
		for index, child := range node.Content {
			childPath := fmt.Sprintf("%s[%d]", path, index)
			if failure := findUnknownYAMLTagFailure(child, childPath); failure != nil {
				return failure
			}
		}
	}
	return nil
}

func validateDSHUnknownTagsAll(lines []string, root *yaml.Node) *dshLayoutError {
	_ = lines
	return findUnknownYAMLTagFailure(root, "")
}

func findNonScalarJSFailure(node *yaml.Node, path string) *dshLayoutError {
	if node == nil {
		return nil
	}
	if node.Kind != yaml.ScalarNode && (isJsTag(node.Tag) || isJsTag(node.ShortTag())) {
		line := maxLine(node.Line, 1)
		failurePath := path
		if failurePath == "" {
			failurePath = "$"
		}
		return &dshLayoutError{
			line:        line,
			path:        failurePath,
			reason:      fmt.Sprintf("non-scalar JS tag %q is not allowed; expected a scalar YAML value or scalar !!js expression (got %s)", node.Tag, yamlNodeKindLabel(node)),
			remediation: "replace the non-scalar !!js value with a scalar YAML value or scalar !!js expression, then rerun",
		}
	}
	switch node.Kind {
	case yaml.MappingNode:
		for index := 0; index+1 < len(node.Content); index += 2 {
			keyNode := node.Content[index]
			valueNode := node.Content[index+1]
			keyPath := dshNodePathChild(path, keyNode.Value)
			if failure := findNonScalarJSFailure(keyNode, keyPath); failure != nil {
				return failure
			}
			if failure := findNonScalarJSFailure(valueNode, keyPath); failure != nil {
				return failure
			}
		}
	case yaml.SequenceNode:
		for index, child := range node.Content {
			childPath := fmt.Sprintf("%s[%d]", path, index)
			if failure := findNonScalarJSFailure(child, childPath); failure != nil {
				return failure
			}
		}
	}
	return nil
}

func dshNonScalarJSFailure(text string) *dshLayoutError {
	root, err := parseYAMLNode(text)
	if err != nil || root == nil {
		return nil
	}
	return findNonScalarJSFailure(root, "")
}
