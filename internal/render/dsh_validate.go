package render

import (
	"fmt"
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
	return "scalar with tag " + node.ShortTag()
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
		if keyNode.Value == "<<" {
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

func analyzeDSHMCPItem(rawItem *yaml.Node, entryIndex, itemIndex int) dshMCPItemCheck {
	item := rawItem
	if item == nil || item.Kind != yaml.MappingNode {
		return dshMCPItemCheck{}
	}
	fallbackPath := fmt.Sprintf("[%d].insert[%d]", entryIndex, itemIndex)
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
	owner := idServer
	if owner == "" {
		owner = nameServer
	}
	pathBase := fallbackPath
	if owner != "" {
		pathBase = "insert[id=mcp-" + owner + "]"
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

	ownershipIndirect := idField.alias || idField.anchor || idField.viaMerge ||
		configAlias || configAnchor || configViaMerge ||
		serverField.alias || serverField.anchor || serverField.viaMerge
	if ownershipIndirect {
		if owner != "" {
			if line, path, reason, ok := findDSHAnchorOrAlias(rawItem, pathBase); ok {
				return dshMCPItemCheck{owner: owner, managedErr: &dshLayoutError{
					line:        maxLine(line, rawItem.Line),
					path:        path,
					reason:      reason,
					remediation: "remove anchors, aliases, and merge keys from the managed MCP item, write it as a direct declaration, and rerun",
				}}
			}
		} else {
			failure := firstIndirectFailure(rawItem, fallbackPath, "remove anchors, aliases, and merge keys from insert items and rerun")
			if failure != nil {
				return dshMCPItemCheck{fallbackErr: failure}
			}
		}
	}

	if owner == "" {
		if failure := firstIndirectFailure(rawItem, fallbackPath, "remove anchors, aliases, and merge keys from insert items and rerun"); failure != nil {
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

func firstIndirectFailure(node *yaml.Node, basePath, remediation string) *dshLayoutError {
	line, path, reason, ok := findDSHAnchorOrAlias(node, basePath)
	if !ok {
		return nil
	}
	fallback := 1
	if node != nil && node.Line > 0 {
		fallback = node.Line
	}
	return &dshLayoutError{
		line:        maxLine(line, fallback),
		path:        path,
		reason:      reason,
		remediation: remediation,
	}
}

func validateDSHManagedOwnership(lines []string, root *yaml.Node) *dshLayoutError {
	if root == nil || root.Kind != yaml.SequenceNode {
		return nil
	}
	seenIDs := make(map[string]int)
	seenMCP := make(map[string]int)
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
		} else if hasMerge {
			recordFallback(&dshLayoutError{
				line:        maxLine(mergeLine, topStartLine),
				path:        fmt.Sprintf("[%d].<<", topIndex),
				reason:      "YAML merge key \"<<\" is not allowed in a top-level patch entry",
				remediation: "remove the merge key and spell out the entry explicitly, then rerun",
			})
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
			check := analyzeDSHMCPItem(rawItem, topIndex, itemIndex)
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
