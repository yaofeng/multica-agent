package web

import (
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/yaofeng/multica-agent/internal/render"
)

const (
	syncMCPModeAll    = "all"
	syncMCPModeCustom = "custom"

	syncMCPGroupBuiltin  = "builtin"
	syncMCPGroupExternal = "external"
	syncMCPGroupHub      = "hub"
)

// SyncMCPService is one explicitly selected MCP service persisted in the
// confirmed sync scope. Name is the local config key (for example the
// magpie-image-gen alias for gateway magpie-image); Path is always a safe
// relative gateway path, never a raw upstream URL.
type SyncMCPService struct {
	Name        string `json:"name"`
	GatewayName string `json:"gateway_name,omitempty"`
	Title       string `json:"title,omitempty"`
	Path        string `json:"path"`
	Group       string `json:"group,omitempty"`
}

func legacySyncMCPServices() []SyncMCPService {
	return []SyncMCPService{
		{Name: render.WebSearch, GatewayName: render.WebSearch, Title: "网页搜索", Path: render.WebSearchPath, Group: syncMCPGroupBuiltin},
		{Name: render.ImageGen, GatewayName: "magpie-image", Title: "图片生成", Path: render.ImageGenPath, Group: syncMCPGroupBuiltin},
		{Name: render.Vision, GatewayName: render.Vision, Title: "视觉理解", Path: render.VisionPath, Group: syncMCPGroupBuiltin},
		{Name: render.Hub, GatewayName: render.Hub, Title: "Magpie Hub", Path: render.HubPath, Group: syncMCPGroupHub},
	}
}

func copySyncMCPServices(services []SyncMCPService) []SyncMCPService {
	if services == nil {
		return nil
	}
	out := make([]SyncMCPService, len(services))
	copy(out, services)
	return out
}

func syncMCPServiceToRender(service SyncMCPService) render.MCPServer {
	return render.MCPServer{Name: service.Name, Path: service.Path, Title: service.Title, Group: service.Group}
}

func syncMCPServicesToRender(services []SyncMCPService) []render.MCPServer {
	if services == nil {
		return nil
	}
	out := make([]render.MCPServer, 0, len(services))
	for _, service := range services {
		if strings.TrimSpace(service.Name) == "" || magpieSafeMCPPath(service.Path) == "" {
			continue
		}
		out = append(out, syncMCPServiceToRender(service))
	}
	return out
}

func validSyncMCPName(name string) bool {
	if name == "" || strings.ContainsAny(name, " \t\r\n/\\") || name == "." || name == ".." {
		return false
	}
	return true
}

func validateSyncMCPService(service SyncMCPService) error {
	if !validSyncMCPName(service.Name) {
		return errors.New("sync mcp service name is invalid")
	}
	if magpieSafeMCPPath(service.Path) == "" || magpieSafeMCPPath(service.Path) != service.Path {
		return errors.New("sync mcp service path is invalid")
	}
	switch service.Group {
	case "", syncMCPGroupBuiltin, syncMCPGroupExternal, syncMCPGroupHub:
	default:
		return errors.New("sync mcp service group is invalid")
	}
	return nil
}

// SyncMCPOptionView is one selectable service row in the scope drawer.
type SyncMCPOptionView struct {
	Key         string `json:"key"`
	Name        string `json:"name"`
	GatewayName string `json:"gateway_name,omitempty"`
	Title       string `json:"title,omitempty"`
	Path        string `json:"path,omitempty"`
	Group       string `json:"group"`
	Checked     bool   `json:"checked"`
	Disabled    bool   `json:"disabled"`
	IsNew       bool   `json:"is_new,omitempty"`
	Stale       bool   `json:"stale,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

type SyncMCPGroupView struct {
	Key     string              `json:"key"`
	Label   string              `json:"label"`
	Options []SyncMCPOptionView `json:"options"`
}

type SyncMCPScopeView struct {
	Status        string             `json:"status"`
	Message       string             `json:"message,omitempty"`
	Failure       *FailureInfo       `json:"failure,omitempty"`
	HubFailure    *FailureInfo       `json:"hub_failure,omitempty"`
	At            string             `json:"at,omitempty"`
	Mode          string             `json:"mode"`
	Legacy        bool               `json:"legacy,omitempty"`
	Groups        []SyncMCPGroupView `json:"groups,omitempty"`
	SelectedCount int                `json:"selected_count"`
	TotalCount    int                `json:"total_count"`
	HubReported   bool               `json:"hub_reported"`
}

func syncMCPGroupLabel(key string) string {
	switch key {
	case syncMCPGroupBuiltin:
		return "内置服务"
	case syncMCPGroupExternal:
		return "已登录的外部服务"
	case syncMCPGroupHub:
		return "Hub"
	default:
		return "服务"
	}
}

func syncMCPLocalName(group, gatewayName, rawPath string) string {
	name := strings.TrimSpace(gatewayName)
	path := magpieSafeMCPPath(rawPath)
	if group == syncMCPGroupHub {
		return render.Hub
	}
	if group == syncMCPGroupBuiltin && (name == "magpie-image" || path == render.ImageGenPath) {
		return render.ImageGen
	}
	if group == syncMCPGroupExternal {
		segment := ""
		if path != "" {
			parts := strings.Split(strings.Trim(path, "/"), "/")
			if len(parts) > 0 {
				segment = parts[len(parts)-1]
			}
		}
		if segment == "" {
			segment = name
		}
		segment = sanitizeMCPName(segment)
		if segment != "" {
			return segment
		}
		return ""
	}
	if validSyncMCPName(name) {
		return name
	}
	if path != "" {
		parts := strings.Split(strings.Trim(path, "/"), "/")
		if len(parts) > 0 {
			if sanitized := sanitizeMCPName(parts[len(parts)-1]); sanitized != "" {
				return sanitized
			}
		}
	}
	return ""
}

func sanitizeMCPName(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range raw {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-.")
	if out == "" || out == "." || out == ".." {
		return ""
	}
	return out
}

func syncMCPStatePrevious(snapshot State) (services []SyncMCPService, mode string, legacy bool, confirmed bool) {
	if !syncScopeConfirmedState(snapshot.Sync) || !syncSelectionHas(snapshot.Sync.Contents, "mcp") {
		return nil, "", false, false
	}
	if snapshot.Sync.MCPMode == "" {
		return legacySyncMCPServices(), syncMCPModeCustom, true, true
	}
	return copySyncMCPServices(snapshot.Sync.MCPServices), snapshot.Sync.MCPMode, false, true
}

func syncMCPTargetIsLocal(resolved magpieResolvedBinding) bool {
	host := strings.TrimSpace(resolved.Target.Host)
	if host == "" {
		return false
	}
	return isLoopbackTargetHost(host)
}

type syncMCPOptionDraft struct {
	service      SyncMCPService
	key          string
	disabled     bool
	reason       string
	stale        bool
	forceCheck   bool
	forceUncheck bool
}

type syncMCPOptionBuilder struct {
	hasConfirmed bool
	mode         string
	legacy       bool
	previous     []SyncMCPService
	prevByName   map[string]SyncMCPService
	seen         map[string]bool
	options      []syncMCPOptionDraft
	hubReported  bool
}

func newSyncMCPOptionBuilder(hasConfirmed bool, mode string, legacy bool, previous []SyncMCPService) *syncMCPOptionBuilder {
	if mode != syncMCPModeAll && mode != syncMCPModeCustom {
		if hasConfirmed {
			mode = syncMCPModeCustom
		} else {
			mode = syncMCPModeAll
		}
	}
	b := &syncMCPOptionBuilder{
		hasConfirmed: hasConfirmed,
		mode:         mode,
		legacy:       legacy,
		previous:     previous,
		prevByName:   make(map[string]SyncMCPService),
		seen:         make(map[string]bool),
	}
	for _, service := range previous {
		b.prevByName[service.Name] = service
	}
	return b
}

func (b *syncMCPOptionBuilder) add(service SyncMCPService, disabled bool, reason string, stale bool) {
	key := service.Name
	if key == "" {
		key = "invalid-" + strings.TrimSpace(service.Title) + "-" + strings.TrimSpace(service.Path)
	}
	if key == "" {
		key = "invalid"
	}
	if b.seen[key] {
		disabled = true
		if reason == "" {
			reason = "本地名称与其它服务冲突"
		}
	} else if validSyncMCPName(key) {
		b.seen[key] = true
	}
	_, prev := b.prevByName[service.Name]
	checked := false
	if !disabled {
		if stale {
			checked = true
		} else if b.mode == syncMCPModeAll {
			checked = true
		} else {
			checked = prev
		}
	}
	if disabled {
		checked = false
	}
	b.options = append(b.options, syncMCPOptionDraft{
		service:    service,
		key:        key,
		disabled:   disabled,
		reason:     reason,
		stale:      stale,
		forceCheck: checked,
	})
}

func (b *syncMCPOptionBuilder) buildView(status, message string, failure, hubFailure *FailureInfo, at string) SyncMCPScopeView {
	groupOrder := []string{syncMCPGroupBuiltin, syncMCPGroupExternal, syncMCPGroupHub}
	grouped := make(map[string][]SyncMCPOptionView)
	for _, draft := range b.options {
		service := draft.service
		group := service.Group
		if group != syncMCPGroupBuiltin && group != syncMCPGroupExternal && group != syncMCPGroupHub {
			group = syncMCPGroupBuiltin
		}
		option := SyncMCPOptionView{
			Key:         draft.key,
			Name:        service.Name,
			GatewayName: service.GatewayName,
			Title:       service.Title,
			Path:        service.Path,
			Group:       group,
			Checked:     draft.forceCheck,
			Disabled:    draft.disabled,
			Reason:      draft.reason,
			Stale:       draft.stale,
		}
		if b.hasConfirmed && !draft.stale {
			if _, existed := b.prevByName[service.Name]; !existed {
				option.IsNew = true
			}
		}
		if option.Title == "" {
			option.Title = option.Name
		}
		grouped[group] = append(grouped[group], option)
	}
	view := SyncMCPScopeView{
		Status:      status,
		Message:     message,
		Failure:     failure,
		HubFailure:  hubFailure,
		At:          at,
		Mode:        b.mode,
		Legacy:      b.legacy,
		HubReported: b.hubReported,
	}
	for _, group := range groupOrder {
		options := grouped[group]
		if len(options) == 0 {
			continue
		}
		view.Groups = append(view.Groups, SyncMCPGroupView{Key: group, Label: syncMCPGroupLabel(group), Options: options})
		for _, option := range options {
			if option.Disabled {
				continue
			}
			view.TotalCount++
			if option.Checked {
				view.SelectedCount++
			}
		}
	}
	return view
}

func (b *syncMCPOptionBuilder) addPreviousFallback(localTarget bool, reason string) {
	for _, service := range b.previous {
		serviceCopy := service
		if serviceCopy.Title == "" {
			serviceCopy.Title = serviceCopy.Name
		}
		if serviceCopy.Group == "" {
			if serviceCopy.Name == render.Hub {
				serviceCopy.Group = syncMCPGroupHub
			} else {
				serviceCopy.Group = syncMCPGroupBuiltin
			}
		}
		disabled := magpieSafeMCPPath(serviceCopy.Path) == "" || !validSyncMCPName(serviceCopy.Name)
		reasonText := reason
		if disabled {
			reasonText = "保存的服务信息不完整，无法确认可用性"
		}
		b.add(serviceCopy, disabled, reasonText, !disabled)
	}
}

func (c *RuntimeController) syncBuildMCPScopeView(snapshot State, resolved magpieResolvedBinding) SyncMCPScopeView {
	previous, mode, legacy, hasConfirmed := syncMCPStatePrevious(snapshot)
	builder := newSyncMCPOptionBuilder(hasConfirmed, mode, legacy, previous)
	directory, dirFailure := c.magpieCachedMCPDirectory(resolved.Binding)
	hub, hubFailure := c.magpieCachedMCPHub(resolved.Binding)
	localTarget := syncMCPTargetIsLocal(resolved)
	if directory == nil {
		status := "unqueried"
		message := "尚未查询 MCP 服务目录。"
		if dirFailure != nil {
			status = "failed"
			message = dirFailure.Reason
			if message == "" {
				message = "MCP 服务目录查询失败，请重试。"
			}
		} else if hasConfirmed {
			status = "stale"
			message = "尚未刷新服务目录，保留上次选择。"
		}
		if hasConfirmed {
			builder.addPreviousFallback(localTarget, message)
		}
		return builder.buildView(status, message, dirFailure, hubFailure, "")
	}
	at := directory.At
	// Add built-in services reported by the directory.
	for _, server := range directory.Servers {
		gatewayName := strings.TrimSpace(server.Name)
		rawPath := server.Path
		localName := syncMCPLocalName(syncMCPGroupBuiltin, gatewayName, rawPath)
		prev, hasPrev := builder.prevByName[localName]
		title := strings.TrimSpace(server.Title)
		path := rawPath
		reason := ""
		disabled := false
		stale := false
		if title == "" {
			title = gatewayName
		}
		if gatewayName == "" || localName == "" {
			disabled = true
			reason = "服务缺少名称"
			if title == "" {
				title = "未命名服务"
			}
		} else if path == "" || magpieSafeMCPPath(path) == "" {
			if hasPrev && validSyncMCPName(prev.Name) && magpieSafeMCPPath(prev.Path) != "" {
				path = prev.Path
				stale = true
				reason = "服务信息暂不完整，保留上次选择"
				if title == "" {
					title = prev.Title
				}
			} else {
				disabled = true
				reason = "服务路径不可用"
			}
		} else if gatewayName == "magpie-settings" && !localTarget {
			disabled = true
			reason = "远程连接时仅限本机使用"
		}
		if disabled && hasPrev && legacy {
			// A migrated legacy selection keeps its historical four services.
			path = prev.Path
			title = prev.Title
			stale = true
			disabled = false
			reason = "保留旧版已确认范围"
		}
		service := SyncMCPService{
			Name:        localName,
			GatewayName: gatewayName,
			Title:       title,
			Path:        path,
			Group:       syncMCPGroupBuiltin,
		}
		builder.add(service, disabled, reason, stale)
	}
	if directory.SignedInPresent {
		for _, external := range directory.SignedIn {
			rawName := strings.TrimSpace(external.Name)
			path := external.Path
			localName := syncMCPLocalName(syncMCPGroupExternal, rawName, path)
			prev, hasPrev := builder.prevByName[localName]
			title := rawName
			reason := ""
			disabled := false
			stale := false
			if localName == "" {
				disabled = true
				reason = "服务缺少名称或路径不可用"
				if title == "" {
					title = "未命名服务"
				}
			}
			if path == "" || magpieSafeMCPPath(path) == "" {
				if hasPrev && magpieSafeMCPPath(prev.Path) != "" {
					path = prev.Path
					stale = true
					reason = "服务信息暂不完整，保留上次选择"
				} else {
					disabled = true
					reason = "服务路径不可用"
				}
			}
			if title == "" {
				title = localName
			}
			service := SyncMCPService{Name: localName, GatewayName: rawName, Title: title, Path: path, Group: syncMCPGroupExternal}
			builder.add(service, disabled, reason, stale)
		}
	} else {
		// Missing signedIn is a missing field, not proof that services are
		// invalid: preserve previously confirmed external selections.
		for _, prev := range previous {
			if prev.Group != syncMCPGroupExternal {
				continue
			}
			if !builder.seen[prev.Name] {
				builder.add(prev, false, "已登录服务列表未提供，保留上次选择", true)
			}
		}
	}
	// Hub is only offered when the gateway explicitly reports mcp_hub:true.
	hubRepresented := false
	if hub != nil {
		if hub.Reported {
			builder.hubReported = true
			entry := hub.Entry
			if magpieSafeMCPPath(entry) == "" {
				entry = render.HubPath
			}
			prev, hasPrev := builder.prevByName[render.Hub]
			disabled := false
			reason := ""
			stale := false
			if hasPrev && magpieSafeMCPPath(prev.Path) != "" && prev.Path == entry {
				// Same entry, not stale.
			}
			title := "Magpie Hub"
			if hasPrev && prev.Title != "" {
				title = prev.Title
			}
			service := SyncMCPService{Name: render.Hub, GatewayName: render.Hub, Title: title, Path: entry, Group: syncMCPGroupHub}
			builder.add(service, disabled, reason, stale)
			hubRepresented = true
		} else if legacy {
			prev, hasPrev := builder.prevByName[render.Hub]
			if hasPrev {
				builder.hubReported = true
				builder.add(prev, false, "保留旧版已确认范围", true)
				hubRepresented = true
			}
		}
	} else if hubFailure != nil {
		prev, hasPrev := builder.prevByName[render.Hub]
		if hasPrev {
			builder.add(prev, false, "Hub 状态查询失败，保留上次选择", true)
			hubRepresented = true
		}
	} else {
		prev, hasPrev := builder.prevByName[render.Hub]
		if hasPrev {
			reason := "尚未确认 Hub 状态，保留上次选择"
			if legacy {
				reason = "保留旧版已确认范围"
			}
			builder.add(prev, false, reason, true)
			hubRepresented = true
		}
	}
	// Previous services absent from a successful directory are shown disabled
	// so a removed/renamed service is never silently checked or expanded.
	for _, prev := range previous {
		if builder.seen[prev.Name] {
			continue
		}
		if prev.Name == render.Hub && (hubRepresented || (hub != nil && !hub.Reported && !legacy)) {
			continue
		}
		if prev.Group == syncMCPGroupExternal && !directory.SignedInPresent {
			continue
		}
		reason := "当前服务目录未提供该服务"
		service := prev
		if service.Title == "" {
			service.Title = service.Name
		}
		if service.Group == "" {
			if service.Name == render.Hub {
				service.Group = syncMCPGroupHub
			} else if strings.HasPrefix(service.Path, "/mcp/proxy/") {
				service.Group = syncMCPGroupExternal
			} else {
				service.Group = syncMCPGroupBuiltin
			}
		}
		builder.add(service, true, reason, false)
	}
	return builder.buildView("ready", "", nil, hubFailure, at)
}

type syncMCPSelectionRequest struct {
	MCPMode     string          `json:"mcp_mode"`
	MCPServices json.RawMessage `json:"mcp_services"`
	MCPCleanup  []string        `json:"mcp_cleanup"`
}

func (r syncMCPSelectionRequest) hasNewRequest() bool {
	return strings.TrimSpace(r.MCPMode) != "" || len(r.MCPServices) > 0 || len(r.MCPCleanup) > 0
}

func parseSyncMCPRequestedServices(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var stringsList []string
	if err := json.Unmarshal(raw, &stringsList); err == nil {
		out := make([]string, 0, len(stringsList))
		for _, item := range stringsList {
			item = strings.TrimSpace(item)
			if item == "" {
				return nil, errors.New("所选 MCP 服务无效，请刷新范围后重试。")
			}
			out = append(out, item)
		}
		return out, nil
	}
	var objects []struct {
		Key  string `json:"key"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &objects); err != nil {
		return nil, errors.New("所选 MCP 服务格式无效，请刷新范围后重试。")
	}
	out := make([]string, 0, len(objects))
	for _, object := range objects {
		key := strings.TrimSpace(object.Key)
		if key == "" {
			key = strings.TrimSpace(object.Name)
		}
		if key == "" {
			return nil, errors.New("所选 MCP 服务无效，请刷新范围后重试。")
		}
		out = append(out, key)
	}
	return out, nil
}

func syncMCPOptionsByName(scope SyncMCPScopeView) map[string]SyncMCPOptionView {
	out := make(map[string]SyncMCPOptionView)
	for _, group := range scope.Groups {
		for _, option := range group.Options {
			if option.Key != "" {
				out[option.Key] = option
			}
			if option.Name != "" {
				out[option.Name] = option
			}
		}
	}
	return out
}

func syncMCPServiceFromOption(option SyncMCPOptionView) SyncMCPService {
	title := option.Title
	if title == "" {
		title = option.Name
	}
	return SyncMCPService{
		Name:        option.Name,
		GatewayName: option.GatewayName,
		Title:       title,
		Path:        option.Path,
		Group:       option.Group,
	}
}

type syncMCPResolveError struct {
	failure FailureInfo
}

func (e *syncMCPResolveError) Error() string {
	if e.failure.Reason != "" {
		return e.failure.Reason
	}
	if e.failure.Class != "" {
		return e.failure.Class
	}
	return "MCP 服务目录查询失败，请重试。"
}

// resolveSyncMCPSelection turns a mode plus requested local names into the
// explicit persisted service list. In all mode the server derives the current
// selectable catalog; in custom mode only requested valid services are kept.
func resolveSyncMCPSelection(scope SyncMCPScopeView, mode string, requested []string) ([]SyncMCPService, error) {
	mode = strings.TrimSpace(mode)
	if mode == "" {
		mode = syncMCPModeCustom
	}
	if mode != syncMCPModeAll && mode != syncMCPModeCustom {
		return nil, errors.New("MCP 同步方式无效。")
	}
	if scope.Status == "failed" && len(scope.Groups) == 0 {
		message := scope.Message
		if message == "" {
			message = "MCP 服务目录查询失败，请重试。"
		}
		failure := magpieFailure("MCP 查询失败", message, "请稍后重试。")
		if scope.Failure != nil {
			failure = *scope.Failure
		}
		return nil, &syncMCPResolveError{failure: failure}
	}
	byName := syncMCPOptionsByName(scope)
	selected := make([]SyncMCPService, 0)
	seen := make(map[string]bool)
	addOption := func(option SyncMCPOptionView) error {
		if option.Disabled {
			reason := option.Reason
			if reason == "" {
				reason = "当前不可选择"
			}
			return errors.New("MCP 服务「" + option.Title + "」不可选择：" + reason)
		}
		if option.Name == "" || magpieSafeMCPPath(option.Path) == "" {
			return errors.New("MCP 服务信息不完整，请刷新范围后重试。")
		}
		if seen[option.Name] {
			return nil
		}
		seen[option.Name] = true
		selected = append(selected, syncMCPServiceFromOption(option))
		return nil
	}
	if mode == syncMCPModeAll {
		for _, group := range scope.Groups {
			for _, option := range group.Options {
				if option.Disabled {
					continue
				}
				if err := addOption(option); err != nil {
					return nil, err
				}
			}
		}
		return selected, nil
	}
	for _, key := range requested {
		option, ok := byName[key]
		if !ok {
			return nil, errors.New("所选 MCP 服务无效，请刷新范围后重试。")
		}
		if err := addOption(option); err != nil {
			return nil, err
		}
	}
	return selected, nil
}

func (c *RuntimeController) ensureSyncMCPCatalog(resolved magpieResolvedBinding) {
	directory, directoryFailure := c.magpieCachedMCPDirectory(resolved.Binding)
	hub, hubFailure := c.magpieCachedMCPHub(resolved.Binding)
	if (directory != nil || directoryFailure != nil) && (hub != nil || hubFailure != nil) {
		return
	}
	if directory == nil && directoryFailure == nil {
		_, _ = c.magpieMCPDirectory()
	}
	if hub == nil && hubFailure == nil {
		_, _ = c.magpieMCPHub()
	}
}

func (c *RuntimeController) refreshSyncMCPCatalog() (SyncMCPScopeView, *FailureInfo) {
	directory, directoryFailure := c.magpieMCPDirectory()
	hub, hubFailure := c.magpieMCPHub()
	snapshot, err := c.store.Snapshot()
	if err != nil {
		f := magpieFailure("状态存储只读", "状态存储只读，无法读取同步所需状态。", "请从备份恢复状态后重启服务。")
		return SyncMCPScopeView{}, &f
	}
	resolved, resolveFailure := c.magpieResolveBinding(snapshot)
	if resolveFailure != nil {
		return SyncMCPScopeView{}, resolveFailure
	}
	scope := c.syncBuildMCPScopeView(snapshot, resolved)
	_ = directory
	_ = hub
	var failure *FailureInfo
	if directoryFailure != nil {
		failure = directoryFailure
	} else if hubFailure != nil && hubFailure.Class != FailureMCPUnsupported {
		failure = hubFailure
	}
	return scope, failure
}

// syncResolvePreviewMCP applies a new-style MCP selection request to a parsed
// selection. The caller supplies the state snapshot and resolved binding.
func (c *RuntimeController) syncResolvePreviewMCP(snapshot State, resolved magpieResolvedBinding, selection *syncSelection, req syncMCPSelectionRequest) error {
	if !syncSelectionHas(selection.Contents, "mcp") {
		if !req.hasNewRequest() {
			return nil
		}
		// Stopping MCP sync/restore is a scope change: no services are
		// selected, while previously managed local entries may still be
		// offered for explicit single-item cleanup.
		selection.MCPLegacy = false
		mode := strings.TrimSpace(req.MCPMode)
		if mode == "" {
			mode = syncMCPModeCustom
		}
		if mode != syncMCPModeAll && mode != syncMCPModeCustom {
			return errors.New("MCP 同步方式无效。")
		}
		selection.MCPMode = syncMCPModeCustom
		selection.MCPServices = []SyncMCPService{}
		selection.MCPCleanup = append([]string(nil), req.MCPCleanup...)
		sort.Strings(selection.MCPCleanup)
		return nil
	}
	if !req.hasNewRequest() {
		selection.MCPLegacy = true
		return nil
	}
	requestedOmitted := len(req.MCPServices) == 0 || string(req.MCPServices) == "null"
	requested, err := parseSyncMCPRequestedServices(req.MCPServices)
	if err != nil {
		return err
	}
	mode := strings.TrimSpace(req.MCPMode)
	if mode == "" {
		mode = syncMCPModeCustom
	}
	scope := c.syncBuildMCPScopeView(snapshot, resolved)
	if mode == syncMCPModeCustom && requestedOmitted {
		// A custom-mode request without an explicit list keeps the valid
		// previous selection; newly discovered services stay unchecked.
		requested = nil
		for _, group := range scope.Groups {
			for _, option := range group.Options {
				if !option.Disabled && option.Checked && option.Name != "" {
					requested = append(requested, option.Name)
				}
			}
		}
	}
	services, err := resolveSyncMCPSelection(scope, mode, requested)
	if err != nil {
		return err
	}
	selection.MCPLegacy = false
	selection.MCPMode = mode
	selection.MCPServices = services
	selection.MCPCleanup = append([]string(nil), req.MCPCleanup...)
	sort.Strings(selection.MCPCleanup)
	return nil
}

func syncStateManifestForPrevious(snapshot State) []render.MCPOwnedEntry {
	return append([]render.MCPOwnedEntry(nil), snapshot.Sync.MCPManifest...)
}
