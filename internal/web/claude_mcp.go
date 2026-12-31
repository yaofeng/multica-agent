package web

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/yaofeng/multica-agent/internal/render"
)

const (
	claudeMCPLostMessage       = "容器重建后，Claude Code 的容器内 MCP 配置已丢失，需要重新同步。"
	nativeClaudeMCPLostMessage = "Claude Code 的 MCP 配置已丢失，需要重新同步。"
	claudeMCPLostNextStep      = "勾选 Claude Code 的 MCP 并重新预览确认。"
	claudeMCPLostAction        = SyncReconcileActionPreview
)

// syncRuntimeHome resolves HOME the same way syncRenderConfig hands it to the
// renderer: the configured environment HOME first, then Config.Home.
func syncRuntimeHome(cfg Config) string {
	cfg = cfg.withDefaults()
	if home := strings.TrimSpace(cfg.Env("HOME")); home != "" {
		return home
	}
	return cfg.Home
}

func normalizeClaudeMCPBaseURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

// claudeMCPConfigPath returns the Claude Code user config path for the same
// HOME the renderer uses. It is only read, never written, by the loss check.
func claudeMCPConfigPath(home string) string {
	return filepath.Clean(filepath.Join(home, ".claude.json"))
}

type claudeMCPEntry struct {
	URL string `json:"url"`
}

type claudeMCPConfigFile struct {
	MCPServers map[string]claudeMCPEntry `json:"mcpServers"`
}

// claudeMCPConfigIntact reports whether ~/.claude.json still contains all
// Magpie MCP entries with the expected URLs. It inspects only entry names and
// URLs; env/header credential values are decoded away and never compared.
func claudeMCPConfigIntact(home, baseURL string) bool {
	return claudeMCPConfigIntactWithServers(home, baseURL, nil)
}

func claudeMCPConfigIntactWithServers(home, baseURL string, servers []render.MCPServer) bool {
	raw, err := os.ReadFile(claudeMCPConfigPath(home))
	if err != nil {
		return false
	}
	var parsed claudeMCPConfigFile
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.MCPServers == nil {
		return false
	}
	baseURL = normalizeClaudeMCPBaseURL(baseURL)
	if baseURL == "" {
		return false
	}
	if servers == nil {
		servers = render.MCPServers
	}
	for _, server := range servers {
		entry, ok := parsed.MCPServers[server.Name]
		if !ok || entry.URL != baseURL+server.Path {
			return false
		}
	}
	return true
}

// syncClaudeMCPView computes the read-only container MCP loss hint for one
// state snapshot. The persisted marker is never cleared here, so restoring the
// file or resyncing makes the hint disappear on the next computation.
func (c *RuntimeController) syncClaudeMCPView(snapshot State) *SyncClaudeMCPView {
	view := &SyncClaudeMCPView{Synced: snapshot.Sync.ClaudeMCPSynced}
	if !snapshot.Sync.ClaudeMCPSynced {
		return view
	}
	baseURL := normalizeClaudeMCPBaseURL(snapshot.Sync.ClaudeMCPBaseURL)
	servers := syncSelectionVerifyMCPServersFromState(snapshot)
	if baseURL == "" || validateClaudeMCPBaseURL(baseURL) != nil || !claudeMCPConfigIntactWithServers(syncRuntimeHome(c.cfg), baseURL, servers) {
		view.Lost = true
		view.Message = claudeMCPLostMessage
		if c.cfg.NativeMode {
			view.Message = nativeClaudeMCPLostMessage
		}
		view.NextStep = claudeMCPLostNextStep
		view.Action = claudeMCPLostAction
	}
	return view
}

// claudeMCPMarkerAfterApply reports whether this confirmed page write actually
// wrote Claude's ~/.claude.json file. Claude settings-only, unchanged or
// skipped writes leave the previous marker fields untouched.
func claudeMCPMarkerAfterApply(selection syncSelection, plan *render.SyncPlan, result render.ApplyResult, home string) bool {
	if !syncSelectionHas(selection.Targets, "claude") || !syncSelectionHas(selection.Contents, "mcp") {
		return false
	}
	targetPath := claudeMCPConfigPath(home)
	plannedChange := false
	if plan != nil {
		for _, target := range plan.Targets {
			if target.Tool != "claude" || target.Blocked {
				continue
			}
			for _, file := range target.Files {
				if filepath.Clean(file.Path) == targetPath && file.Changed && !file.Blocked {
					plannedChange = true
					break
				}
			}
		}
	}
	if !plannedChange {
		return false
	}
	for _, target := range result.Targets {
		if target.Tool != "claude" || target.Status != SyncResultWritten {
			continue
		}
		for _, file := range target.Files {
			if filepath.Clean(file) == targetPath {
				return true
			}
		}
	}
	return false
}
