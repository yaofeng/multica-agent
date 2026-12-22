package render

import (
	"path/filepath"
)

func (r *Renderer) renderClaude() (bool, error) {
	settingsPath := filepath.Join(r.cfg.Home, ".claude", "settings.json")
	userConfigPath := filepath.Join(r.cfg.Home, ".claude.json")
	for _, path := range []string{settingsPath, userConfigPath} {
		if _, err := checkSafePath(r.cfg.Home, path, controlledPathFile); err != nil {
			r.warnf("skipping Claude Code configuration %s: %v", path, err)
			return false, nil
		}
	}
	settings, ok := r.loadJSON(settingsPath)
	if !ok {
		return false, nil
	}
	var environment *Map
	if value, exists := settings.Get("env"); exists && value != nil {
		envMap, ok := value.(*Map)
		if !ok {
			r.warnf("%s: env is not an object; leaving it untouched", settingsPath)
			return false, nil
		}
		environment = envMap
	} else {
		environment = NewMap()
		settings.Set("env", environment)
	}
	baseChanged := true
	if value, exists := environment.Get("ANTHROPIC_BASE_URL"); exists {
		if current, ok := value.(string); ok && sameServiceBase(current, r.cfg.BaseURL) {
			baseChanged = false
		}
	}
	hasExistingToken := false
	for _, key := range []string{"ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY"} {
		if value, exists := environment.Get(key); exists && hasNonEmptyStringValue(value) {
			hasExistingToken = true
		}
	}
	if r.cfg.APIKey == "" && baseChanged && hasExistingToken {
		r.warnf("skipping Claude Code ANTHROPIC_BASE_URL update: changing base URL would send the existing credential to the new address")
	} else {
		environment.Set("ANTHROPIC_BASE_URL", r.cfg.BaseURL)
	}
	if r.cfg.APIKey != "" {
		environment.Set("ANTHROPIC_AUTH_TOKEN", r.cfg.APIKey)
	}
	if r.cfg.DefaultModel != "" {
		for _, alias := range ClaudeAliases {
			environment.Set(alias, r.cfg.DefaultModel)
		}
	}

	// Validate both Claude files before writing either one. A corrupt
	// ~/.claude.json must not leave a half-rendered settings.json behind.
	userConfig, ok := r.loadJSON(userConfigPath)
	if !ok {
		return false, nil
	}
	var servers *Map
	if value, exists := userConfig.Get("mcpServers"); exists && value != nil {
		serversMap, ok := value.(*Map)
		if !ok {
			r.warnf("%s: mcpServers is not an object; leaving it untouched", userConfigPath)
			return false, nil
		}
		servers = serversMap
	} else {
		servers = NewMap()
		userConfig.Set("mcpServers", servers)
	}
	for _, server := range MCPServers {
		entry := NewMap()
		if value, exists := servers.Get(server.Name); exists {
			if existing, ok := value.(*Map); ok {
				entry = existing.Clone()
			}
		}
		targetURL := r.cfg.BaseURL + server.Path
		addressChanged := true
		if existing, exists := servers.Get(server.Name); exists {
			if existingEntry, ok := existing.(*Map); ok {
				if currentURL, ok := existingEntry.GetString("url"); ok && currentURL == targetURL {
					addressChanged = false
				}
			}
		}
		entry.Set("type", "http")
		entry.Set("url", targetURL)
		var headers *Map
		if value, exists := entry.Get("headers"); exists {
			if headersMap, ok := value.(*Map); ok {
				headers = headersMap.Clone()
			}
		}
		if r.cfg.APIKey != "" {
			if headers == nil {
				headers = NewMap()
			}
			setAuthorizationHeader(headers, "Bearer "+r.cfg.APIKey)
		} else if headers != nil {
			headers.DeleteFold("Authorization")
		}
		if headers != nil {
			if headers.Len() == 0 {
				entry.Delete("headers")
			} else {
				entry.Set("headers", headers)
			}
		}
		if addressChanged && renderMapHasRetainedCredentialHeaders(headers, r.cfg.APIKey != "") {
			_, existed := servers.Get(server.Name)
			if existed {
				r.warnf("skipping Claude MCP server %s update: changing url would send existing credentials to the new address", server.Name)
				continue
			}
		}
		servers.Set(server.Name, entry)
	}

	for _, path := range []string{settingsPath, userConfigPath} {
		if _, err := checkSafePath(r.cfg.Home, path, controlledPathFile); err != nil {
			r.warnf("refusing to write %s: %v", path, err)
			return false, nil
		}
	}
	settingsText := dumpJSON(settings)
	userText := dumpJSON(userConfig)
	if _, err := parseJSONOrdered([]byte(settingsText)); err != nil {
		r.warnf("refusing to write invalid JSON to %s: %v", settingsPath, err)
		return false, nil
	}
	if _, err := parseJSONOrdered([]byte(userText)); err != nil {
		r.warnf("refusing to write invalid JSON to %s: %v", userConfigPath, err)
		return false, nil
	}
	settingsChanged, settingsErr := r.writeIfChanged(settingsPath, settingsText, 0o600)
	if settingsErr != nil {
		r.warnf("cannot write %s: %v", settingsPath, settingsErr)
	}
	userChanged, userErr := r.writeIfChanged(userConfigPath, userText, 0o600)
	if userErr != nil {
		r.warnf("cannot write %s: %v", userConfigPath, userErr)
	}
	return settingsChanged || userChanged, nil
}
