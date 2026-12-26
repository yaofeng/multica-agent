package render

import (
	"path/filepath"
	"strings"
)

const claudeModelPickerDescription = "via Magpie"

// claudeModelPicker builds the user-level Claude Code modelPicker from the
// Magpie /v1/models list. Every ID is kept verbatim (including provider
// prefixes) and the gateway order is preserved.
func claudeModelPicker(models []Model) *Map {
	options := make([]any, 0, len(models))
	for _, model := range models {
		if strings.TrimSpace(model.ID) == "" {
			continue
		}
		option := NewMap()
		option.Set("model", model.ID)
		label := model.ID
		if model.DisplayName != nil {
			if trimmed := strings.TrimSpace(*model.DisplayName); trimmed != "" {
				label = trimmed
			}
		}
		option.Set("label", label)
		option.Set("description", claudeModelPickerDescription)
		options = append(options, option)
	}
	if len(options) == 0 {
		return nil
	}
	picker := NewMap()
	picker.Set("options", options)
	picker.Set("replaceBuiltInOptions", true)
	return picker
}

func (r *Renderer) renderClaude() (bool, error) {
	settingsPath := filepath.Join(r.cfg.Home, ".claude", "settings.json")
	userConfigPath := filepath.Join(r.cfg.Home, ".claude.json")

	var settings *Map
	if r.selection.Models {
		if _, err := checkSafePath(r.cfg.Home, settingsPath, controlledPathFile); err != nil {
			r.warnRefusal(classifySafePathError(err), settingsPath, "skipping Claude Code configuration %s: %v", settingsPath, err)
			return false, nil
		}
		var ok bool
		settings, ok = r.loadJSON(settingsPath)
		if !ok {
			return false, nil
		}
		var environment *Map
		if value, exists := settings.Get("env"); exists && value != nil {
			envMap, ok := value.(*Map)
			if !ok {
				r.warnRefusal(RefusalUnsafeEdit, settingsPath, "%s: env is not an object; leaving it untouched", settingsPath)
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
		settingsConflict := false
		if baseChanged {
			if keys := claudeSettingsRetainedCredentialKeys(environment, r.cfg.APIKey != ""); len(keys) > 0 {
				r.warnCredentialConflictAt(settingsPath, "Claude Code ANTHROPIC_BASE_URL", "base URL", keys)
				settingsConflict = true
			}
		}
		if !settingsConflict {
			environment.Set("ANTHROPIC_BASE_URL", r.cfg.BaseURL)
			if r.cfg.APIKey != "" {
				environment.Set("ANTHROPIC_AUTH_TOKEN", r.cfg.APIKey)
			}
		}
		if r.cfg.DefaultModel != "" {
			for _, alias := range ClaudeAliases {
				environment.Set(alias, r.cfg.DefaultModel)
			}
		}
		if picker := claudeModelPicker(r.fetched); picker != nil {
			settings.Set("modelPicker", picker)
		} else {
			r.warnf("model list is empty; leaving existing Claude Code modelPicker in %s unchanged", settingsPath)
		}
	}

	var userConfig *Map
	if r.selection.MCP {
		if _, err := checkSafePath(r.cfg.Home, userConfigPath, controlledPathFile); err != nil {
			r.warnRefusal(classifySafePathError(err), userConfigPath, "skipping Claude Code configuration %s: %v", userConfigPath, err)
			return false, nil
		}
		var ok bool
		userConfig, ok = r.loadJSON(userConfigPath)
		if !ok {
			return false, nil
		}
		var servers *Map
		if value, exists := userConfig.Get("mcpServers"); exists && value != nil {
			serversMap, ok := value.(*Map)
			if !ok {
				r.warnRefusal(RefusalUnsafeEdit, userConfigPath, "%s: mcpServers is not an object; leaving it untouched", userConfigPath)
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
			if addressChanged {
				if keys := credentialHeaderKeysMap(headers, r.cfg.APIKey != "", false); len(keys) > 0 {
					_, existed := servers.Get(server.Name)
					if existed {
						r.warnCredentialConflictAt(userConfigPath, "Claude MCP server "+server.Name, "url", prefixCredentialKeys("headers", keys))
						continue
					}
				}
			}
			servers.Set(server.Name, entry)
		}
	}

	// Validate every selected file before writing any of them. A corrupt
	// ~/.claude.json must not leave a half-rendered settings.json behind.
	writes := make([]fileTransactionEntry, 0, 2)
	if r.selection.Models {
		if _, err := checkSafePath(r.cfg.Home, settingsPath, controlledPathFile); err != nil {
			r.warnRefusal(classifySafePathError(err), settingsPath, "refusing to write %s: %v", settingsPath, err)
			return false, nil
		}
		settingsText := dumpJSON(settings)
		if _, err := parseJSONOrdered([]byte(settingsText)); err != nil {
			r.warnRefusal(RefusalUnsafeEdit, settingsPath, "refusing to write invalid JSON to %s: %v", settingsPath, err)
			return false, nil
		}
		writes = append(writes, fileTransactionEntry{path: settingsPath, text: settingsText, newMode: 0o600})
	}
	if r.selection.MCP {
		if _, err := checkSafePath(r.cfg.Home, userConfigPath, controlledPathFile); err != nil {
			r.warnRefusal(classifySafePathError(err), userConfigPath, "refusing to write %s: %v", userConfigPath, err)
			return false, nil
		}
		userText := dumpJSON(userConfig)
		if _, err := parseJSONOrdered([]byte(userText)); err != nil {
			r.warnRefusal(RefusalUnsafeEdit, userConfigPath, "refusing to write invalid JSON to %s: %v", userConfigPath, err)
			return false, nil
		}
		writes = append(writes, fileTransactionEntry{path: userConfigPath, text: userText, newMode: 0o600})
	}
	if len(writes) == 0 {
		return false, nil
	}
	changed, err := r.writeFileGroup(writes)
	if err != nil {
		r.warnf("%v", err)
		return false, nil
	}
	r.stepApplied = true
	return changed, nil
}
