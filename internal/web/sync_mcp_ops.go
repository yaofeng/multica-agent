package web

import (
	"github.com/yaofeng/multica-agent/internal/render"
)

// syncValidateSelectedCleanup ensures every requested cleanup item is an
// existing, owned candidate produced by the server-side plan.
func syncValidateSelectedCleanup(plan *render.SyncPlan, selected []string) string {
	if plan == nil || len(selected) == 0 {
		return ""
	}
	candidates := plan.CleanupCandidates()
	byID := make(map[string]render.CleanupCandidate, len(candidates))
	for _, candidate := range candidates {
		byID[candidate.ID] = candidate
	}
	for _, id := range selected {
		candidate, ok := byID[id]
		if !ok || !candidate.Selected {
			return "清理项无效，请重新预览。"
		}
		if !candidate.Deletable {
			return "所选清理项无法确认由同步写入，已保留本地配置。"
		}
	}
	return ""
}

func syncAttachCleanupResults(items *[]SyncItemResult, plan *render.SyncPlan) {
	if items == nil || plan == nil {
		return
	}
	candidates := plan.CleanupCandidates()
	if len(candidates) == 0 {
		return
	}
	byTool := make(map[string][]render.CleanupCandidate)
	for _, candidate := range candidates {
		byTool[candidate.Tool] = append(byTool[candidate.Tool], candidate)
	}
	for index := range *items {
		item := &(*items)[index]
		list := byTool[item.Tool]
		if len(list) == 0 {
			continue
		}
		copied := make([]render.CleanupCandidate, len(list))
		copy(copied, list)
		success := item.Result == SyncResultWritten || item.Result == SyncResultUnchanged
		for i := range copied {
			copied[i].Deleted = success && copied[i].Deletable && copied[i].Selected
		}
		item.Cleanup = copied
	}
}

// syncSelectionVerifyMCPServers returns the nil-preserving legacy contract for
// verification. nil means the fixed historical four services; an explicit
// list (including an empty non-nil slice) is the confirmed dynamic scope.
func syncSelectionVerifyMCPServers(selection syncSelection) []render.MCPServer {
	if selection.MCPLegacy {
		return nil
	}
	if !syncSelectionHas(selection.Contents, "mcp") {
		if syncSelectionHasNewMCPFields(selection) {
			return []render.MCPServer{}
		}
		return nil
	}
	servers := syncMCPServicesToRender(selection.MCPServices)
	if servers == nil {
		servers = []render.MCPServer{}
	}
	return servers
}

func syncSelectionVerifyMCPServersFromState(snapshot State) []render.MCPServer {
	if !syncScopeConfirmedState(snapshot.Sync) {
		return nil
	}
	if !syncSelectionHas(snapshot.Sync.Contents, "mcp") {
		// A stopped dynamic MCP scope still owns manifest-tracked entries that
		// are intentionally retained, so verification must not fall back to the
		// legacy fixed four-server expectation.
		if len(snapshot.Sync.MCPManifest) > 0 {
			return []render.MCPServer{}
		}
		return nil
	}
	if snapshot.Sync.MCPMode == "" {
		return nil
	}
	servers := syncMCPServicesToRender(snapshot.Sync.MCPServices)
	if servers == nil {
		servers = []render.MCPServer{}
	}
	return servers
}

func syncSelectionDoesMCPWork(selection syncSelection) bool {
	if selection.MCPLegacy {
		return false
	}
	return syncSelectionHas(selection.Contents, "mcp") || syncSelectionHasNewMCPFields(selection)
}

func syncStateHasConfirmedMCP(sync SyncState) bool {
	return syncScopeConfirmedState(sync) && syncSelectionHas(sync.Contents, "mcp")
}

func mergeSyncMCPManifest(old []render.MCPOwnedEntry, plan *render.SyncPlan, items []SyncItemResult, selection syncSelection) []render.MCPOwnedEntry {
	if !syncSelectionDoesMCPWork(selection) || plan == nil {
		return old
	}
	success := make(map[string]bool)
	for _, item := range items {
		if item.Result == SyncResultWritten || item.Result == SyncResultUnchanged {
			success[item.Tool] = true
		}
	}
	planEntries := plan.OwnedMCPEntries()
	out := make([]render.MCPOwnedEntry, 0, len(old)+len(planEntries))
	for _, entry := range old {
		if success[entry.Tool] {
			continue
		}
		out = append(out, entry)
	}
	for _, tool := range selection.Targets {
		if !success[tool] {
			continue
		}
		for _, entry := range planEntries {
			if entry.Tool == tool {
				out = append(out, entry)
			}
		}
	}
	return out
}

func mergeSyncMCPManifestForTool(old []render.MCPOwnedEntry, plan *render.SyncPlan, items []SyncItemResult, selection syncSelection, tool string) []render.MCPOwnedEntry {
	if !syncSelectionHas(selection.Contents, "mcp") || plan == nil {
		return old
	}
	success := false
	for _, item := range items {
		if item.Tool == tool && (item.Result == SyncResultWritten || item.Result == SyncResultUnchanged) {
			success = true
			break
		}
	}
	if !success {
		return old
	}
	out := make([]render.MCPOwnedEntry, 0, len(old))
	for _, entry := range old {
		if entry.Tool == tool {
			continue
		}
		out = append(out, entry)
	}
	for _, entry := range plan.OwnedMCPEntries() {
		if entry.Tool == tool {
			out = append(out, entry)
		}
	}
	return out
}

func syncReconcileMCPInput(snapshot State) (servers []render.MCPServer, previous []render.MCPServer, manifest []render.MCPOwnedEntry, legacy bool, dynamic bool) {
	if !syncSelectionHas(snapshot.Sync.Contents, "mcp") {
		return nil, nil, nil, true, false
	}
	if snapshot.Sync.MCPMode == "" {
		return nil, nil, nil, true, false
	}
	servers = syncMCPServicesToRender(snapshot.Sync.MCPServices)
	if servers == nil {
		servers = []render.MCPServer{}
	}
	previous = syncMCPServicesToRender(copySyncMCPServices(snapshot.Sync.MCPServices))
	if previous == nil {
		previous = []render.MCPServer{}
	}
	manifest = append([]render.MCPOwnedEntry(nil), snapshot.Sync.MCPManifest...)
	return servers, previous, manifest, false, true
}
