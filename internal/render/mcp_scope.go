package render

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
)

// MCPOwnedEntry records a managed MCP entry that this system wrote in one
// tool file. The fingerprint binds cleanup to the exact content last written:
// a user edit changes the fingerprint and makes the entry non-deletable.
type MCPOwnedEntry struct {
	Tool        string `json:"tool"`
	File        string `json:"file"`
	Service     string `json:"service"`
	Fingerprint string `json:"fingerprint"`
}

// CleanupCandidate is one previously synced MCP entry found on disk that is
// no longer selected. Non-deletable candidates are always retained.
type CleanupCandidate struct {
	ID        string `json:"id"`
	Tool      string `json:"tool"`
	File      string `json:"file"`
	Service   string `json:"service"`
	Path      string `json:"path,omitempty"`
	Title     string `json:"title,omitempty"`
	Deletable bool   `json:"deletable"`
	Selected  bool   `json:"selected"`
	Deleted   bool   `json:"deleted,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

func legacyMCPServer(name string) (MCPServer, bool) {
	for _, server := range MCPServers {
		if server.Name == name {
			return server, true
		}
	}
	return MCPServer{}, false
}

func validMCPServerName(name string) bool {
	if name == "" || strings.ContainsAny(name, " \t\r\n/\\") || name == "." || name == ".." {
		return false
	}
	return true
}

// activeMCPServers returns the selected servers for this renderer. A nil
// dynamic list preserves the historical fixed four-server behavior.
func (r *Renderer) activeMCPServers() []MCPServer {
	if !r.mcpDynamic {
		return MCPServers
	}
	return r.mcpServers
}

func (r *Renderer) mcpServer(name string) (MCPServer, bool) {
	for _, server := range r.activeMCPServers() {
		if server.Name == name {
			return server, true
		}
	}
	for _, server := range r.mcpPreviousServers {
		if server.Name == name {
			return server, true
		}
	}
	return legacyMCPServer(name)
}

func (r *Renderer) mcpServerPath(name string) string {
	if server, ok := r.mcpServer(name); ok && server.Path != "" {
		return server.Path
	}
	return mcpPathLegacy(name)
}

func mcpPathLegacy(server string) string {
	for _, entry := range MCPServers {
		if entry.Name == server {
			return entry.Path
		}
	}
	return ""
}

// mcpCleanupServices returns previous/manifest services that are not selected
// and should be scanned for single-item cleanup candidates.
func (r *Renderer) mcpCleanupServices() []MCPServer {
	selected := make(map[string]bool)
	for _, server := range r.activeMCPServers() {
		selected[server.Name] = true
	}
	byName := make(map[string]MCPServer)
	add := func(server MCPServer) {
		if server.Name == "" || selected[server.Name] || !validMCPServerName(server.Name) {
			return
		}
		if _, exists := byName[server.Name]; !exists {
			byName[server.Name] = server
		}
	}
	for _, server := range r.mcpPreviousServers {
		if server.Path == "" {
			if known, ok := legacyMCPServer(server.Name); ok {
				server.Path = known.Path
			}
		}
		add(server)
	}
	for _, entry := range r.mcpManifest {
		if entry.Tool != r.tool || entry.Service == "" {
			continue
		}
		server := MCPServer{Name: entry.Service}
		if known, ok := r.mcpServer(entry.Service); ok {
			server = known
		}
		add(server)
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]MCPServer, 0, len(names))
	for _, name := range names {
		out = append(out, byName[name])
	}
	return out
}

func manifestKey(tool, file, service string) string {
	return tool + "\x00" + filepath.Clean(file) + "\x00" + service
}

func (r *Renderer) manifestEntry(tool, file, service string) (MCPOwnedEntry, bool) {
	if r.mcpManifest == nil {
		return MCPOwnedEntry{}, false
	}
	entry, ok := r.mcpManifest[manifestKey(tool, file, service)]
	return entry, ok
}

func (r *Renderer) recordOwned(tool, file, service string, value any) {
	if r.mcpOwnedOut == nil {
		return
	}
	file = filepath.Clean(file)
	entry := MCPOwnedEntry{
		Tool:        tool,
		File:        file,
		Service:     service,
		Fingerprint: canonicalFingerprint(value),
	}
	r.mcpOwnedOut[manifestKey(tool, file, service)] = entry
}

func (r *Renderer) ownedOutput() []MCPOwnedEntry {
	if r.mcpOwnedOut == nil {
		return nil
	}
	keys := make([]string, 0, len(r.mcpOwnedOut))
	for key := range r.mcpOwnedOut {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]MCPOwnedEntry, 0, len(keys))
	for _, key := range keys {
		out = append(out, r.mcpOwnedOut[key])
	}
	return out
}

// cleanupOwnership decides whether an existing entry may be deleted or
// overwritten by the dynamic MCP scope flow.
// legacyProof says the entry has the exact legacy managed shape for a fixed
// server, which is how pre-manifest confirmed scopes are recognized.
func (r *Renderer) cleanupOwnership(tool, file, service, fingerprint string, legacyProof bool) (owned bool, reason string) {
	if entry, ok := r.manifestEntry(tool, file, service); ok {
		if entry.Fingerprint == fingerprint {
			return true, ""
		}
		return false, "上次同步后已被修改，保留本地配置"
	}
	if legacyProof {
		return true, ""
	}
	return false, "无法确认由同步写入，保留本地配置"
}

// selectedOwnership reports whether an existing entry with the same name may
// be updated. A manifest match or legacy fixed-service proof is required in
// dynamic mode; an unrecognized same-name entry is user-owned and preserved.
func (r *Renderer) selectedOwnership(tool, file, service, fingerprint string, legacyProof bool) (owned bool, reason string) {
	if !r.mcpDynamic {
		return true, ""
	}
	if entry, ok := r.manifestEntry(tool, file, service); ok {
		if entry.Fingerprint == fingerprint {
			return true, ""
		}
		return false, "同名配置已被修改，无法覆盖"
	}
	if legacyProof {
		return true, ""
	}
	return false, "同名配置由用户创建，无法覆盖"
}

func (r *Renderer) addCleanupCandidate(tool, file, service, title string, legacyProof bool, fingerprint string) CleanupCandidate {
	file = filepath.Clean(file)
	id := tool + "|" + file + "|" + service
	owned, reason := r.cleanupOwnership(tool, file, service, fingerprint, legacyProof)
	candidate := CleanupCandidate{
		ID:        id,
		Tool:      tool,
		File:      file,
		Service:   service,
		Title:     title,
		Path:      r.mcpServerPath(service),
		Deletable: owned,
		Selected:  owned && r.mcpCleanup[id],
		Reason:    reason,
	}
	if owned {
		candidate.Reason = ""
	}
	found := false
	for index := range r.mcpCandidates {
		if r.mcpCandidates[index].ID == id {
			found = true
			break
		}
	}
	if !found {
		r.mcpCandidates = append(r.mcpCandidates, candidate)
	}
	return candidate
}

func (r *Renderer) cleanupSelected(id string) bool {
	return r.mcpCleanup[id]
}

// canonicalFingerprint hashes a normalized JSON representation so ordered
// maps and ordinary maps hash identically regardless of key insertion order.
func canonicalFingerprint(value any) string {
	normalized := canonicalValue(value)
	raw, err := json.Marshal(normalized)
	if err != nil {
		raw = []byte(fmt.Sprintf("%v", value))
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func canonicalValue(value any) any {
	switch typed := value.(type) {
	case *Map:
		if typed == nil {
			return map[string]any{}
		}
		out := make(map[string]any, typed.Len())
		for _, key := range typed.Keys() {
			item, _ := typed.Get(key)
			out[key] = canonicalValue(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			out[key] = canonicalValue(item)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for index, item := range typed {
			out[index] = canonicalValue(item)
		}
		return out
	case []string:
		out := make([]any, len(typed))
		for index, item := range typed {
			out[index] = item
		}
		return out
	case JsExpr:
		return string(typed)
	default:
		return value
	}
}

// dshLegacyMCPProof reports whether a parsed DSH MCP item has the historical
// managed shape for one of the fixed four servers.
func (r *Renderer) dshLegacyMCPProof(item *Map, server string) bool {
	legacy, ok := legacyMCPServer(server)
	if !ok || item == nil {
		return false
	}
	id, _ := item.GetString("id")
	if id != "mcp-"+legacy.Name {
		return false
	}
	if name, ok := item.GetString("name"); !ok || name != "@deepseek-ai/dsh-mcp-client" {
		return false
	}
	configValue, _ := item.Get("config")
	config, ok := configValue.(*Map)
	if !ok {
		return false
	}
	if serverName, ok := config.GetString("serverName"); !ok || serverName != legacy.Name {
		return false
	}
	urlValue, ok := config.GetString("url")
	if !ok || !sameServiceBase(urlValue, r.cfg.BaseURL+legacy.Path) {
		return false
	}
	if r.cfg.APIKey != "" {
		headersValue, _ := config.Get("headers")
		headers, _ := headersValue.(*Map)
		auth, ok := headers.Get("Authorization")
		if !ok || !dshHeaderReferencesKey(auth) {
			return false
		}
	}
	return true
}

func codexMCPServerMap(config map[string]any, service string) (map[string]any, bool) {
	servers, ok := config["mcp_servers"].(map[string]any)
	if !ok {
		return nil, false
	}
	raw, ok := servers[service]
	if !ok {
		return nil, false
	}
	entry, ok := raw.(map[string]any)
	if !ok {
		return nil, true
	}
	return entry, true
}

func (r *Renderer) codexLegacyMCPProof(entry map[string]any, server string) bool {
	legacy, ok := legacyMCPServer(server)
	if !ok || entry == nil {
		return false
	}
	url, _ := entry["url"].(string)
	if !sameServiceBase(url, r.cfg.BaseURL+legacy.Path) {
		return false
	}
	if r.cfg.APIKey != "" {
		env, _ := entry["bearer_token_env_var"].(string)
		if env != APIKeyEnv {
			return false
		}
	}
	return true
}

func (r *Renderer) claudeLegacyMCPProof(entry *Map, server string) bool {
	legacy, ok := legacyMCPServer(server)
	if !ok || entry == nil {
		return false
	}
	kind, _ := entry.GetString("type")
	url, _ := entry.GetString("url")
	if kind != "http" || !sameServiceBase(url, r.cfg.BaseURL+legacy.Path) {
		return false
	}
	headersValue, _ := entry.Get("headers")
	headers, _ := headersValue.(*Map)
	if r.cfg.APIKey != "" {
		auth, ok := headers.GetString("Authorization")
		if !ok || auth != "Bearer "+r.cfg.APIKey {
			return false
		}
	} else if _, ok := headers.Get("Authorization"); ok {
		return false
	}
	return true
}
