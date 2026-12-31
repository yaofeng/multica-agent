package render

import (
	"path/filepath"
	"strings"
)

const claudeModelPickerDescription = "via Magpie"

func claudeOptionModel(option *Map) string {
	if option == nil {
		return ""
	}
	model, _ := option.GetString("model")
	return strings.TrimSpace(model)
}

func claudeOptionLabel(option *Map) string {
	if option == nil {
		return ""
	}
	if label, _ := option.GetString("label"); strings.TrimSpace(label) != "" {
		return strings.TrimSpace(label)
	}
	if model, _ := option.GetString("model"); strings.TrimSpace(model) != "" {
		return strings.TrimSpace(model)
	}
	return ""
}

func claudeOptionManaged(option *Map, previous map[string]bool) bool {
	if option == nil {
		return false
	}
	if description, _ := option.GetString("description"); description == claudeModelPickerDescription {
		return true
	}
	model := claudeOptionModel(option)
	return model != "" && previous[model]
}

func claudeModelOptions(models []Model) ([]any, map[string]bool) {
	options := make([]any, 0, len(models))
	ids := make(map[string]bool, len(models))
	for _, model := range models {
		id := strings.TrimSpace(model.ID)
		if id == "" || ids[id] {
			continue
		}
		ids[id] = true
		option := NewMap()
		option.Set("model", id)
		label := id
		if model.DisplayName != nil {
			if trimmed := strings.TrimSpace(*model.DisplayName); trimmed != "" {
				label = trimmed
			}
		}
		option.Set("label", label)
		option.Set("description", claudeModelPickerDescription)
		options = append(options, option)
	}
	return options, ids
}

// claudeModelPicker builds the user-level Claude Code modelPicker from the
// Magpie /v1/models list. Every ID is kept verbatim (including provider
// prefixes) and the gateway order is preserved.
func claudeModelPicker(models []Model) *Map {
	options, _ := claudeModelOptions(models)
	if len(options) == 0 {
		return nil
	}
	picker := NewMap()
	picker.Set("options", options)
	picker.Set("replaceBuiltInOptions", true)
	return picker
}

// mergeClaudeModelPicker merges the authoritative gateway list into the
// existing picker while preserving options that are not identified as Magpie
// owned. It returns the picker to store and whether anything should be written.
func (r *Renderer) mergeClaudeModelPicker(existing any) (*Map, bool) {
	if !r.modelsFetched {
		return nil, false
	}
	fresh, freshIDs := claudeModelOptions(r.fetched)
	previous := r.previousModelIDs()

	var picker *Map
	existingPicker := false
	if typed, ok := existing.(*Map); ok && typed != nil {
		picker = typed.Clone()
		existingPicker = true
	} else {
		picker = NewMap()
	}
	if !existingPicker {
		if len(fresh) == 0 {
			return nil, false
		}
		picker.Set("options", fresh)
		picker.Set("replaceBuiltInOptions", true)
		return picker, true
	}

	var oldOptions []any
	if raw, ok := picker.Get("options"); ok {
		oldOptions, _ = raw.([]any)
	}

	conflicts := make(map[string]bool)
	hadManaged := false
	kept := make([]any, 0, len(oldOptions))
	type oldOptionEntry struct {
		index   int
		managed bool
		value   any
	}
	entries := make([]oldOptionEntry, 0, len(oldOptions))
	for index, raw := range oldOptions {
		option, ok := raw.(*Map)
		if ok {
			if claudeOptionManaged(option, previous) {
				hadManaged = true
				entries = append(entries, oldOptionEntry{index: index, managed: true, value: option})
				continue
			}
			if model := claudeOptionModel(option); model != "" {
				r.recordUnmanagedModel(model)
			} else if label := claudeOptionLabel(option); label != "" {
				r.recordUnmanagedModel(label)
			} else {
				r.recordUnmanagedModel("")
			}
			if model := claudeOptionModel(option); model != "" && freshIDs[model] {
				if !r.overwriteUnmanaged {
					conflicts[model] = true
					r.recordUnmanagedConflict(model)
				}
			}
			entries = append(entries, oldOptionEntry{index: index, managed: false, value: option})
			continue
		}
		if text, ok := raw.(string); ok && strings.TrimSpace(text) != "" {
			r.recordUnmanagedModel(strings.TrimSpace(text))
		} else {
			r.recordUnmanagedModel("")
		}
		entries = append(entries, oldOptionEntry{index: index, managed: false, value: raw})
	}

	if !hadManaged && len(fresh) == 0 && !r.overwriteUnmanaged {
		// Only unmanaged options and an empty authoritative list: leave the
		// existing picker (including replaceBuiltInOptions) exactly as is.
		return picker, false
	}

	if r.overwriteUnmanaged {
		picker.Set("options", fresh)
		picker.Set("replaceBuiltInOptions", true)
		return picker, true
	}

	availableFresh := make([]any, 0, len(fresh))
	for _, raw := range fresh {
		option, _ := raw.(*Map)
		if model := claudeOptionModel(option); model != "" && conflicts[model] {
			continue
		}
		availableFresh = append(availableFresh, raw)
	}
	inserted := false
	for _, entry := range entries {
		if entry.managed {
			if !inserted {
				kept = append(kept, availableFresh...)
				inserted = true
			}
			continue
		}
		kept = append(kept, deepCopyValue(entry.value))
	}
	if !inserted {
		kept = append(kept, availableFresh...)
	}
	picker.Set("options", kept)
	picker.Set("replaceBuiltInOptions", true)
	return picker, true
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
		if r.modelsFetched {
			existingPicker, _ := settings.Get("modelPicker")
			if picker, changed := r.mergeClaudeModelPicker(existingPicker); changed && picker != nil {
				settings.Set("modelPicker", picker)
			}
		} else {
			r.warnf("model list is unavailable; leaving existing Claude Code modelPicker in %s unchanged", settingsPath)
		}
	}

	var userConfig *Map
	userConfigWrite := false
	if r.selection.MCP {
		selectedMCP := r.activeMCPServers()
		cleanupServers := r.mcpCleanupServices()
		// A dynamic scope with no selected services and no previously managed
		// entries has nothing to inspect or write. In particular, Claude Code
		// must not get an empty ~/.claude.json created for it.
		if len(selectedMCP) > 0 || len(cleanupServers) > 0 {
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
			serversPresent := false
			if value, exists := userConfig.Get("mcpServers"); exists && value != nil {
				serversMap, ok := value.(*Map)
				if !ok {
					r.warnRefusal(RefusalUnsafeEdit, userConfigPath, "%s: mcpServers is not an object; leaving it untouched", userConfigPath)
					return false, nil
				}
				servers = serversMap
				serversPresent = true
			} else {
				servers = NewMap()
			}
			skippedMCP := make(map[string]bool)
			retainedOwned := make(map[string]bool)
			mcpTouched := false
			for _, server := range cleanupServers {
				value, exists := servers.Get(server.Name)
				if !exists {
					continue
				}
				entryMap, mapOK := value.(*Map)
				fpValue := value
				if mapOK {
					fpValue = entryMap
				}
				legacyProof := mapOK && r.claudeLegacyMCPProof(entryMap, server.Name)
				candidate := r.addCleanupCandidate("claude", userConfigPath, server.Name, server.Title, legacyProof, canonicalFingerprint(fpValue))
				if candidate.Selected {
					servers.Delete(server.Name)
					mcpTouched = true
					continue
				}
				if candidate.Deletable {
					retainedOwned[server.Name] = true
				}
			}
			for _, server := range selectedMCP {
				existingValue, existed := servers.Get(server.Name)
				existingEntry, existingOK := existingValue.(*Map)
				if existed {
					legacyProof := existingOK && r.claudeLegacyMCPProof(existingEntry, server.Name)
					owned, reason := r.selectedOwnership("claude", userConfigPath, server.Name, canonicalFingerprint(existingValue), legacyProof)
					if !owned {
						r.warnRefusal(RefusalUnsafeEdit, userConfigPath, "refusing to overwrite Claude MCP server %s in %s: %s", server.Name, userConfigPath, reason)
						skippedMCP[server.Name] = true
						continue
					}
				}
				entry := NewMap()
				if existingOK {
					entry = existingEntry.Clone()
				}
				targetURL := r.cfg.BaseURL + server.Path
				addressChanged := true
				if existingOK {
					if currentURL, ok := existingEntry.GetString("url"); ok && currentURL == targetURL {
						addressChanged = false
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
						if existed {
							r.warnCredentialConflictAt(userConfigPath, "Claude MCP server "+server.Name, "url", prefixCredentialKeys("headers", keys))
							skippedMCP[server.Name] = true
							continue
						}
					}
				}
				if !serversPresent {
					servers = NewMap()
					userConfig.Set("mcpServers", servers)
					serversPresent = true
				}
				servers.Set(server.Name, entry)
			}
			for _, server := range selectedMCP {
				if skippedMCP[server.Name] {
					continue
				}
				if value, exists := servers.Get(server.Name); exists {
					if entry, ok := value.(*Map); ok {
						r.recordOwned("claude", userConfigPath, server.Name, entry)
					}
				}
			}
			for name := range retainedOwned {
				if value, exists := servers.Get(name); exists {
					if entry, ok := value.(*Map); ok {
						r.recordOwned("claude", userConfigPath, name, entry)
					}
				}
			}
			userConfigWrite = mcpTouched || (serversPresent && len(selectedMCP) > 0)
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
	if userConfigWrite && userConfig != nil {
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
