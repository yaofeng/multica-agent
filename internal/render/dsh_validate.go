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

func yamlMappingDirectScalarText(mapping *yaml.Node, key string) (string, bool, int) {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return "", false, 0
	}
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		keyNode := mapping.Content[index]
		if keyNode.Value != key {
			continue
		}
		value := followYAMLNodeAlias(mapping.Content[index+1])
		if value == nil || value.Kind != yaml.ScalarNode {
			return "", true, keyNode.Line
		}
		return value.Value, true, keyNode.Line
	}
	return "", false, 0
}

type dshMCPOwnership struct {
	mapping    *yaml.Node
	config     *yaml.Node
	id         string
	hasID      bool
	idLine     int
	serverName string
	hasServer  bool
	serverLine int
	idServer   string
	nameServer string
}

func dshMCPOwnershipFromNode(node *yaml.Node) dshMCPOwnership {
	info := dshMCPOwnership{mapping: followYAMLNodeAlias(node)}
	if info.mapping == nil || info.mapping.Kind != yaml.MappingNode {
		return info
	}
	info.id, info.hasID, info.idLine = yamlMappingDirectScalarText(info.mapping, "id")
	info.idServer = managedServerFromID(info.id)
	if configNode, ok := yamlMappingLookup(info.mapping, "config"); ok {
		info.config = followYAMLNodeAlias(configNode)
		if info.config != nil && info.config.Kind == yaml.MappingNode {
			info.serverName, info.hasServer, info.serverLine = yamlMappingDirectScalarText(info.config, "serverName")
			info.nameServer = managedServerFromServerName(info.serverName)
		}
	}
	return info
}

func (info dshMCPOwnership) managedServer() string {
	if info.idServer != "" {
		return info.idServer
	}
	return info.nameServer
}

func validateDSHManagedOwnership(_ []string, root *yaml.Node) *dshLayoutError {
	if root == nil || root.Kind != yaml.SequenceNode {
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
		insertResolved := followYAMLNodeAlias(insertNode)
		if insertResolved == nil || insertResolved.Kind != yaml.SequenceNode {
			continue
		}
		for _, rawItem := range insertResolved.Content {
			if rawItem.Kind == yaml.AliasNode {
				info := dshMCPOwnershipFromNode(rawItem)
				server := info.managedServer()
				if server == "" {
					continue
				}
				return &dshLayoutError{
					line:        rawItem.Line,
					path:        "insert[id=mcp-" + server + "]",
					reason:      fmt.Sprintf("cross-boundary YAML alias in insert item points to managed MCP server %q", server),
					remediation: "remove the alias and write the managed MCP item as a direct declaration, then rerun",
				}
			}
			if rawItem.Kind != yaml.MappingNode {
				continue
			}
			info := dshMCPOwnershipFromNode(rawItem)
			if info.hasID && info.hasServer && (info.idServer != "" || info.nameServer != "") {
				if info.idServer == "" || info.nameServer == "" || info.idServer != info.nameServer {
					pathID := info.id
					if pathID == "" {
						pathID = info.idServer
					}
					if pathID == "" {
						pathID = info.nameServer
					}
					return &dshLayoutError{
						line: maxLine(info.serverLine, rawItem.Line),
						path: "insert[id=" + pathID + "].config.serverName",
						reason: fmt.Sprintf("conflicting MCP ownership: id %q and config.serverName %q refer to different services; refusing to choose by traversal order",
							info.id, info.serverName),
						remediation: "make id and config.serverName refer to the same managed server and rerun",
					}
				}
			}
		}
	}
	return nil
}

func yamlScalarTextNonEmpty(value string) bool {
	return value != "" && strings.TrimSpace(value) == value
}
