package render

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ToolAddressCheck reports whether one tool's managed Magpie configuration
// still points at the requested gateway. It is used before a task receives the
// current Magpie key: a stale model address, a stale MCP address left behind by
// a partial sync, or a missing env-key reference blocks key injection for that
// tool until the user syncs again. No key value is read or compared here.
type ToolAddressCheck struct {
	Tool   string `json:"tool"`
	OK     bool   `json:"ok"`
	Reason string `json:"reason,omitempty"`
}

func toolConfigHome(cfg Config) (home, dshHome, codexHome string) {
	home = cfg.Home
	if strings.TrimSpace(home) == "" {
		if resolved, err := os.UserHomeDir(); err == nil {
			home = resolved
		}
	}
	dshHome = cfg.DshHome
	if strings.TrimSpace(dshHome) == "" {
		dshHome = filepath.Join(home, ".dsh")
	}
	codexHome = cfg.CodexHome
	if strings.TrimSpace(codexHome) == "" {
		codexHome = filepath.Join(home, ".codex")
	}
	return home, dshHome, codexHome
}

func normalizedGatewayBase(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

// VerifyToolAddresses checks DSH or Codex configuration on disk against the
// configured gateway base URL. It reads regular, controlled files only and
// returns nil only when every managed model/MCP address matches and the
// generated env-key references are still present.
func VerifyToolAddresses(cfg Config, tool string) error {
	return VerifyToolAddressesWithMCP(cfg, tool, nil)
}

// VerifyToolAddressesWithMCP verifies model addresses plus only the selected
// MCP servers (nil preserves the legacy fixed four-server verification).
func VerifyToolAddressesWithMCP(cfg Config, tool string, servers []MCPServer) error {
	base := normalizedGatewayBase(cfg.BaseURL)
	if base == "" {
		return fmt.Errorf("网关地址未配置")
	}
	switch tool {
	case "codex":
		return verifyCodexAddresses(cfg, base, servers)
	case "dsh":
		return verifyDSHAddresses(cfg, base, servers)
	default:
		return fmt.Errorf("不支持的工具")
	}
}

func verifyCodexAddresses(cfg Config, base string, selected []MCPServer) error {
	_, _, codexHome := toolConfigHome(cfg)
	if strings.TrimSpace(codexHome) == "" {
		return fmt.Errorf("Codex 配置不可用")
	}
	path := filepath.Join(codexHome, "config.toml")
	exists, err := checkSafePath(codexHome, path, controlledPathFile)
	if err != nil || !exists {
		return fmt.Errorf("Codex 配置不可用")
	}
	raw, err := readFileString(path)
	if err != nil {
		return fmt.Errorf("Codex 配置不可用")
	}
	config, err := parseTOMLDocument(raw)
	if err != nil {
		return fmt.Errorf("Codex 配置不可用")
	}
	providerBase, ok := getPath(config, "model_providers."+Provider+".base_url")
	if !ok || !sameServiceBase(configString(providerBase), base+"/v1") {
		return fmt.Errorf("Codex 模型地址与当前网关不一致")
	}
	if envKey, ok := getPath(config, "model_providers."+Provider+".env_key"); !ok || configString(envKey) != APIKeyEnv {
		return fmt.Errorf("Codex 模型配置未引用任务密钥")
	}
	if token, ok := getPath(config, "model_providers."+Provider+".experimental_bearer_token"); ok && hasNonEmptyStringValue(token) {
		return fmt.Errorf("Codex 模型配置包含明文凭据")
	}
	servers := MCPServers
	dynamic := selected != nil
	if dynamic {
		servers = selected
	}
	for _, server := range servers {
		serverPrefix := "mcp_servers." + server.Name
		mcpServers, serversOK := config["mcp_servers"].(map[string]any)
		if !serversOK {
			if dynamic {
				return fmt.Errorf("Codex MCP 配置缺失")
			}
			continue
		}
		if _, present := mcpServers[server.Name]; !present {
			if dynamic {
				return fmt.Errorf("Codex MCP 配置缺失")
			}
			continue
		}
		urlValue, ok := getPath(config, serverPrefix+".url")
		if !ok || !sameServiceBase(configString(urlValue), base+server.Path) {
			return fmt.Errorf("Codex MCP 地址与当前网关不一致")
		}
		if envValue, ok := getPath(config, serverPrefix+".bearer_token_env_var"); !ok || configString(envValue) != APIKeyEnv {
			return fmt.Errorf("Codex MCP 配置未引用任务密钥")
		}
	}
	return nil
}

func dshProfilePatchNames(dshHome string) ([]string, error) {
	profilesRoot := filepath.Join(dshHome, "profiles")
	exists, err := checkSafePath(dshHome, profilesRoot, controlledPathDir)
	if err != nil {
		return nil, fmt.Errorf("DSH 配置不可用")
	}
	if !exists {
		return []string{}, nil
	}
	entries, err := os.ReadDir(profilesRoot)
	if err != nil {
		return nil, fmt.Errorf("DSH 配置不可用")
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		path := filepath.Join(profilesRoot, entry.Name())
		info, err := os.Lstat(path)
		if err != nil {
			return nil, fmt.Errorf("DSH 配置不可用")
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			// The renderer refuses to write through symlinked profiles and
			// cannot guarantee their addresses, so key injection fails closed.
			if info.Mode()&os.ModeSymlink != 0 || entry.Name() == "multica" {
				return nil, fmt.Errorf("DSH 配置不可用")
			}
			continue
		}
		exists, err := checkSafePath(dshHome, path, controlledPathDir)
		if err != nil {
			return nil, fmt.Errorf("DSH 配置不可用")
		}
		if exists {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

func verifyDSHAddresses(cfg Config, base string, selected []MCPServer) error {
	_, dshHome, _ := toolConfigHome(cfg)
	if strings.TrimSpace(dshHome) == "" {
		return fmt.Errorf("DSH 配置不可用")
	}
	names, err := dshProfilePatchNames(dshHome)
	if err != nil {
		return err
	}
	files := make([]string, 0, len(names)+2)
	multicaPath := filepath.Join(dshHome, "profiles", "multica", "cordis.patch.yml")
	files = append(files, multicaPath)
	for _, name := range names {
		path := filepath.Join(dshHome, "profiles", name, "cordis.patch.yml")
		if filepath.Clean(path) != filepath.Clean(multicaPath) {
			files = append(files, path)
		}
	}
	globalPath := filepath.Join(dshHome, "cordis.patch.yml")
	files = append(files, globalPath)

	multicaProviderFound := false
	mcpFound := map[string]bool{}
	for _, path := range files {
		exists, pathErr := checkSafePath(dshHome, path, controlledPathFile)
		if pathErr != nil {
			return fmt.Errorf("DSH 配置不可用")
		}
		if !exists {
			continue
		}
		raw, readErr := readFileString(path)
		if readErr != nil {
			return fmt.Errorf("DSH 配置不可用")
		}
		items, parseErr := ensurePatchList(raw)
		if parseErr != nil {
			return fmt.Errorf("DSH 配置不可用")
		}
		for _, rawItem := range items {
			item, ok := rawItem.(*Map)
			if !ok {
				continue
			}
			if err := verifyDSHProviderItem(item, base); err != nil {
				return err
			}
			if filepath.Clean(path) == filepath.Clean(multicaPath) && dshProviderPresent(item) {
				multicaProviderFound = true
			}
			if err := verifyDSHMCPItem(item, base, selected, mcpFound); err != nil {
				return err
			}
		}
	}
	if !multicaProviderFound {
		return fmt.Errorf("DSH 模型配置缺失")
	}
	if selected != nil {
		for _, server := range selected {
			if !mcpFound[server.Name] {
				return fmt.Errorf("DSH MCP 配置缺失")
			}
		}
	}
	return nil
}

func dshProviderPresent(item *Map) bool {
	if item == nil {
		return false
	}
	value, ok := item.Get("config")
	if !ok {
		return false
	}
	configMap, ok := value.(*Map)
	if !ok {
		return false
	}
	providersValue, ok := configMap.Get("providers")
	if !ok {
		return false
	}
	providers, ok := providersValue.(*Map)
	if !ok {
		return false
	}
	_, ok = providers.Get(Provider)
	return ok
}

func verifyDSHProviderItem(item *Map, base string) error {
	if !dshProviderPresent(item) {
		return nil
	}
	configValue, _ := item.Get("config")
	configMap, _ := configValue.(*Map)
	providersValue, _ := configMap.Get("providers")
	providers, _ := providersValue.(*Map)
	providerValue, _ := providers.Get(Provider)
	provider, ok := providerValue.(*Map)
	if !ok {
		return fmt.Errorf("DSH 模型配置不可用")
	}
	baseValue, ok := provider.GetString("baseURL")
	if !ok || !sameServiceBase(baseValue, base) {
		return fmt.Errorf("DSH 模型地址与当前网关不一致")
	}
	if apiKeyEnv, ok := provider.GetString("apiKeyEnv"); !ok || apiKeyEnv != APIKeyEnv {
		return fmt.Errorf("DSH 模型配置未引用任务密钥")
	}
	return nil
}

func verifyDSHMCPItem(item *Map, base string, selected []MCPServer, found map[string]bool) error {
	if item == nil {
		return nil
	}
	insertValue, ok := item.Get("insert")
	if !ok {
		return nil
	}
	items, ok := insertValue.([]any)
	if !ok {
		return fmt.Errorf("DSH 配置不可用")
	}
	for _, raw := range items {
		mcpItem, ok := raw.(*Map)
		if !ok {
			continue
		}
		id, _ := mcpItem.GetString("id")
		configValue, _ := mcpItem.Get("config")
		configMap, _ := configValue.(*Map)
		serverName := ""
		if configMap != nil {
			serverName, _ = configMap.GetString("serverName")
		}
		candidates := MCPServers
		if selected != nil {
			candidates = selected
		}
		var matched *MCPServer
		for index := range candidates {
			server := &candidates[index]
			if id == "mcp-"+server.Name || serverName == server.Name {
				matched = server
				break
			}
		}
		if matched == nil {
			continue
		}
		found[matched.Name] = true
		if configMap == nil {
			return fmt.Errorf("DSH MCP 配置不可用")
		}
		urlValue, ok := configMap.GetString("url")
		if !ok || !sameServiceBase(urlValue, base+matched.Path) {
			return fmt.Errorf("DSH MCP 地址与当前网关不一致")
		}
		headersValue, _ := configMap.Get("headers")
		headers, _ := headersValue.(*Map)
		auth, ok := headers.Get("Authorization")
		if !ok || !dshHeaderReferencesKey(auth) {
			return fmt.Errorf("DSH MCP 配置未引用任务密钥")
		}
	}
	return nil
}

func dshHeaderReferencesKey(value any) bool {
	expr, ok := value.(JsExpr)
	if !ok {
		return false
	}
	return strings.Contains(string(expr), APIKeyEnv)
}
