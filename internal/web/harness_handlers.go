package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type harnessPageData struct {
	View  HarnessPageView
	Shell ShellView
	CSRF  string
	Now   time.Time
}

type harnessRegistryCache struct {
	FetchedAt string                       `json:"fetched_at,omitempty"`
	Tools     map[string]harnessCachedTool `json:"tools,omitempty"`
}

type harnessCachedTool struct {
	Latest   string   `json:"latest,omitempty"`
	Versions []string `json:"versions,omitempty"`
	Error    string   `json:"error,omitempty"`
}

func harnessRegistryCachePath(cfg Config) string {
	return filepath.Join(harnessRoot(cfg), "registry-cache.json")
}

func readHarnessRegistryCache(cfg Config) harnessRegistryCache {
	cache := harnessRegistryCache{Tools: map[string]harnessCachedTool{}}
	raw, err := os.ReadFile(harnessRegistryCachePath(cfg))
	if err != nil {
		return cache
	}
	if json.Unmarshal(raw, &cache) != nil {
		return harnessRegistryCache{Tools: map[string]harnessCachedTool{}}
	}
	if cache.Tools == nil {
		cache.Tools = map[string]harnessCachedTool{}
	}
	return cache
}

func writeHarnessRegistryCache(cfg Config, cache harnessRegistryCache) {
	raw, err := json.MarshalIndent(cache, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(harnessRoot(cfg), 0o755); err != nil {
		return
	}
	_ = writeFileAtomic(harnessRegistryCachePath(cfg), append(raw, '\n'), 0o644)
}

func refreshHarnessRegistry(ctx context.Context, cfg Config) harnessRegistryCache {
	cfg = cfg.withDefaults()
	cache := harnessRegistryCache{
		FetchedAt: cfg.Now().UTC().Format(time.RFC3339Nano),
		Tools:     map[string]harnessCachedTool{},
	}
	var mu sync.Mutex
	var wait sync.WaitGroup
	for _, tool := range HarnessTools {
		tool := tool
		wait.Add(1)
		go func() {
			defer wait.Done()
			entry := harnessCachedTool{}
			meta, err := fetchHarnessNPMMetadata(ctx, cfg, tool.Package)
			if err != nil {
				entry.Error = redactHarnessError(err.Error())
			} else {
				if latest := normalizeHarnessVersion(meta.DistTags["latest"]); latest != "" {
					entry.Latest = latest
				}
				names := make([]string, 0, len(meta.Versions))
				for name := range meta.Versions {
					names = append(names, name)
				}
				entry.Versions = sortHarnessVersionsDesc(names)
				if entry.Latest == "" {
					for _, name := range entry.Versions {
						if !isPrereleaseVersion(name) {
							entry.Latest = name
							break
						}
					}
				}
			}
			mu.Lock()
			cache.Tools[tool.ID] = entry
			mu.Unlock()
		}()
	}
	wait.Wait()
	writeHarnessRegistryCache(cfg, cache)
	return cache
}

const (
	harnessDependencyProbeTTL   = 30 * time.Second
	harnessDaemonStatusTTL      = 15 * time.Second
	harnessDaemonRuntimeTTL     = 15 * time.Second
	harnessImageVersionProbeTTL = 5 * time.Minute
)

type harnessDaemonStatusProbe struct {
	running bool
	checked bool
	status  sanitizedDaemonStatus
	env     []string
}

// invalidateHarnessProbeCache drops every cached subprocess probe result. It
// is called after explicit refreshes and state-changing operations (dependency
// repair, version switch, daemon start/stop/restart, DSH bundle upload) so the
// next request probes fresh data instead of serving an old TTL entry.
func (s *Server) invalidateHarnessProbeCache() {
	if s == nil || s.harnessProbes == nil {
		return
	}
	s.harnessProbes.invalidate()
}

func (s *Server) cachedHarnessDependencies(cfg Config) []HarnessDependencyView {
	views, err := harnessProbeCached(s.harnessProbes, "deps", harnessDependencyProbeTTL, func() ([]HarnessDependencyView, error) {
		return harnessDependencyViews(cfg, nil), nil
	})
	if err != nil {
		return pendingHarnessDependencyViews()
	}
	return views
}

func (s *Server) cachedHarnessDaemonStatus(cfg Config) harnessDaemonStatusProbe {
	probe, err := harnessProbeCached(s.harnessProbes, "daemon-status", harnessDaemonStatusTTL, func() (harnessDaemonStatusProbe, error) {
		return s.probeHarnessDaemonStatus(cfg), nil
	})
	if err != nil {
		return harnessDaemonStatusProbe{}
	}
	return probe
}

func (s *Server) probeHarnessDaemonStatus(cfg Config) harnessDaemonStatusProbe {
	var out harnessDaemonStatusProbe
	if s.runtime == nil || s.runtime.daemon == nil {
		return out
	}
	out.running = s.runtime.daemon.LivenessView().Running
	if !out.running {
		return out
	}
	mode, target := s.runtime.harnessDaemonDiscoveryContext()
	out.env = daemonEnvironment(cfg, mode, target)
	if status, ok := s.runtime.daemon.queryStatus(mode, target); ok {
		out.status = status
		out.checked = true
		if processEnv, ok := readDaemonProcessDiscoveryEnv(status.PID); ok {
			out.env = processEnv
		}
	}
	return out
}

func pendingHarnessImageVersionTools(cfg Config, selection harnessSelection) []string {
	var out []string
	for _, tool := range HarnessTools {
		if selection.Initial[tool.ID] != "" {
			continue
		}
		if harnessImageVersionNeedsProbe(cfg, tool.ID) {
			out = append(out, tool.ID)
		}
	}
	return out
}

func (s *Server) cachedHarnessImageVersions(cfg Config, tools []string) map[string]string {
	if len(tools) == 0 {
		return nil
	}
	key := "image-versions:" + strings.Join(tools, ",")
	versions, err := harnessProbeCached(s.harnessProbes, key, harnessImageVersionProbeTTL, func() (map[string]string, error) {
		out := make(map[string]string, len(tools))
		var mu sync.Mutex
		var wait sync.WaitGroup
		for _, toolID := range tools {
			toolID := toolID
			wait.Add(1)
			go func() {
				defer wait.Done()
				if version := harnessImageVersion(cfg, toolID); version != "" {
					mu.Lock()
					out[toolID] = version
					mu.Unlock()
				}
			}()
		}
		wait.Wait()
		return out, nil
	})
	if err != nil {
		return nil
	}
	return versions
}

func (s *Server) cachedHarnessDaemonRuntime(cfg Config, selection harnessSelection, tool HarnessTool, toolView HarnessToolView, status harnessDaemonStatusProbe) HarnessDaemonRuntimeView {
	key := "daemon-runtime:" + tool.ID + ":" + toolView.CurrentVersion + ":" + toolView.CLIPath
	if status.running {
		key += ":running"
	}
	if status.checked {
		key += ":checked"
	}
	runtimeView, err := harnessProbeCached(s.harnessProbes, key, harnessDaemonRuntimeTTL, func() (HarnessDaemonRuntimeView, error) {
		return buildHarnessDaemonRuntime(cfg, tool, toolView, selection, status.status, status.checked, status.running, status.env), nil
	})
	if err != nil {
		return pendingHarnessDaemonRuntimeView(toolView)
	}
	return runtimeView
}

func (s *Server) harnessPageView(sessionID string) HarnessPageView {
	return s.harnessPageViewWithProbes(sessionID, true)
}

// harnessPageViewLocal is the first-paint view: it reads only local state and
// never executes subprocess probes. Probe-dependent areas carry Pending
// placeholders that the browser fills from GET /api/harness.
func (s *Server) harnessPageViewLocal(sessionID string) HarnessPageView {
	return s.harnessPageViewWithProbes(sessionID, false)
}

func (s *Server) harnessPageViewWithProbes(sessionID string, probes bool) HarnessPageView {
	cfg := s.cfg.withDefaults()
	view := HarnessPageView{
		NativeMode:  cfg.NativeMode,
		User:        cfg.Username(),
		GeneratedAt: cfg.Now().UTC().Format(time.RFC3339Nano),
		Container:   "容器 · " + cfg.Username() + " 可管理",
	}
	if cfg.NativeMode {
		view.Container = "主机 · " + cfg.Username() + " 可管理"
	}
	selection, err := ensureHarnessInitializedLocal(cfg)
	if err != nil {
		// Keep the selection that was already read. Link refresh failures should
		// not discard known versions and blank the page; only fill missing maps.
		selection = ensureHarnessSelectionMaps(selection)
	}
	if s.runtime != nil {
		view.ReadOnly = s.runtime.harnessPageReadOnly()
	}

	var dependencies []HarnessDependencyView
	var daemonStatus harnessDaemonStatusProbe
	var depsDone, daemonDone chan struct{}
	if probes {
		depsDone = make(chan struct{})
		go func() {
			defer close(depsDone)
			dependencies = s.cachedHarnessDependencies(cfg)
		}()
		daemonDone = make(chan struct{})
		go func() {
			defer close(daemonDone)
			daemonStatus = s.cachedHarnessDaemonStatus(cfg)
		}()
		if needed := pendingHarnessImageVersionTools(cfg, selection); len(needed) > 0 {
			detected := s.cachedHarnessImageVersions(cfg, needed)
			refreshed, refreshErr := ensureHarnessInitializedWith(cfg, func(c Config, toolID string) string {
				if version := detected[toolID]; version != "" {
					return version
				}
				return harnessImageVersionLocal(c, toolID)
			})
			if refreshErr != nil {
				refreshed = ensureHarnessSelectionMaps(refreshed)
			}
			selection = refreshed
		}
	}
	cache := readHarnessRegistryCache(cfg)
	pendingDeps := pendingHarnessDependencyViews()
	views := make([]HarnessToolView, 0, len(HarnessTools))
	for _, tool := range HarnessTools {
		toolView := buildHarnessToolView(cfg, selection, tool)
		if !probes {
			toolView.VersionPending = selection.Initial[tool.ID] == "" && selection.Current[tool.ID] == "" && harnessImageVersionNeedsProbe(cfg, tool.ID)
		}
		applyHarnessRegistryCacheView(selection, cache, &toolView)
		if !probes {
			toolView.Dependencies = pendingDeps
			toolView.DaemonRuntime = pendingHarnessDaemonRuntimeView(toolView)
		}
		views = append(views, toolView)
	}
	if probes {
		<-depsDone
		<-daemonDone
		runtimes := make([]HarnessDaemonRuntimeView, len(views))
		var wait sync.WaitGroup
		for index := range views {
			index := index
			wait.Add(1)
			go func() {
				defer wait.Done()
				tool, _ := harnessToolByID(views[index].ID)
				runtimes[index] = s.cachedHarnessDaemonRuntime(cfg, selection, tool, views[index], daemonStatus)
			}()
		}
		wait.Wait()
		for index := range views {
			views[index].Dependencies = dependencies
			views[index].DaemonRuntime = runtimes[index]
		}
		view.Dependencies = dependencies
	} else {
		view.Dependencies = pendingDeps
	}
	view.Tools = views
	if s.runtime != nil {
		magpieView := s.runtime.magpiePageView()
		view.MagpieState = magpieView.Status.State
		view.MagpieLabel = magpieView.Status.Label
		view.MagpieTarget = magpieView.Target
		record := s.runtime.currentHarnessStartupRecord(cfg)
		view.applyStartupRecord(record)
		syncView := s.runtime.syncPageView(sessionID)
		view.LastSync = syncView.LastSync
	}
	return view
}

func applyHarnessRegistryCacheView(selection harnessSelection, cache harnessRegistryCache, toolView *HarnessToolView) {
	cached, ok := cache.Tools[toolView.ID]
	if ok {
		toolView.LatestVersion = cached.Latest
		toolView.RegistryError = cached.Error
		if cached.Latest != "" {
			toolView.LatestKnown = true
		}
		var known []string
		for _, version := range cached.Versions {
			if isPrereleaseVersion(version) {
				continue
			}
			known = append(known, version)
		}
		// Include locally known versions even if absent from the cache.
		for _, local := range []string{toolView.CurrentVersion, toolView.PreviousVersion, toolView.InitialVersion} {
			if local != "" {
				found := false
				for _, existing := range known {
					if existing == local {
						found = true
						break
					}
				}
				if !found {
					known = append(known, local)
				}
			}
		}
		known = sortHarnessVersionsDesc(known)
		toolView.Versions = harnessVersionOptions(selection, toolView.ID, known, toolView.Compatibility)
		if toolView.LatestVersion == "" {
			for _, version := range known {
				if !isPrereleaseVersion(version) {
					toolView.LatestVersion = version
					toolView.LatestKnown = true
					break
				}
			}
		}
	} else if toolView.CurrentVersion != "" {
		// Local-only known versions before the first registry refresh.
		toolView.Versions = harnessVersionOptions(selection, toolView.ID, sortHarnessVersionsDesc(compactStrings(
			toolView.InitialVersion, toolView.PreviousVersion, toolView.CurrentVersion,
		)), toolView.Compatibility)
	}
}

func compactStrings(values ...string) []string {
	out := make([]string, 0, len(values))
	seen := map[string]bool{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}

// ---- Startup record --------------------------------------------------------

func startupStatusTone(status string) string {
	switch status {
	case "ok", "unchanged", "success":
		return "ok"
	case "skipped", "partial", "running", "pending":
		return "warn"
	case "failed":
		return "err"
	default:
		return ""
	}
}

func harnessStartupClaudeItem() HarnessStartupItem {
	return HarnessStartupItem{
		Tool: "claude", Label: "Claude Code", Status: "skipped",
		Detail: "Claude Code 的明文凭据和 MCP 只会在同步配置页确认后写入，启动时不会自动修改。",
		Tone:   "",
	}
}

func (c *RuntimeController) buildHarnessStartupRecord(trigger string) HarnessStartupRecord {
	cfg := c.cfg.withDefaults()
	record := HarnessStartupRecord{
		At:          cfg.Now().UTC().Format(time.RFC3339Nano),
		Trigger:     trigger,
		TriggerText: harnessTriggerText(trigger),
		Items:       []HarnessStartupItem{},
	}
	var snapshot State
	if c.stateErr == nil && c.store != nil {
		if snap, err := c.store.Snapshot(); err == nil {
			snapshot = snap
		}
	}
	mode := magpieModeOf(snapshot)
	record.Mode = mode
	switch mode {
	case ConnectionModeTakeover:
		record.Mode = ConnectionModeTakeover
		var reconcile *SyncReconcileRecord
		if c.reconcileMemory != nil || snapshot.Sync.LastReconcile != nil {
			reconcile = c.currentReconcileRecord(snapshot)
		}
		if reconcile == nil {
			record.Status = SyncReconcileStatusSkipped
			record.Label = "未执行启动恢复"
			record.Summary = "尚未有自动核对记录。"
			record.Tone = "warn"
		} else {
			record.Status = reconcile.Status
			record.Label = syncReconcileRecordSummary(*reconcile)
			record.Summary = record.Label
			if reconcile.Reason != "" && reconcile.Status != SyncReconcileStatusOK {
				record.Summary = reconcile.Reason
				if reconcile.NextStep != "" {
					record.Summary += " " + reconcile.NextStep
				}
			} else if record.Status == SyncReconcileStatusUnchanged {
				record.Summary = "已核对已确认范围内的配置，没有需要写入的变更。"
			} else if record.Status == SyncReconcileStatusOK {
				record.Summary = "已按确认范围自动补齐启动恢复所需的配置。"
			}
			if reconcile.At != "" {
				record.At = reconcile.At
			}
			record.Tone = startupStatusTone(reconcile.Status)
			byTool := map[string]SyncItemResult{}
			for _, item := range reconcile.Items {
				byTool[item.Tool] = item
			}
			for _, toolID := range []string{"dsh", "codex"} {
				label := "DSH"
				if toolID == "codex" {
					label = "Codex"
				}
				item := HarnessStartupItem{Tool: toolID, Label: label}
				if entry, ok := byTool[toolID]; ok {
					switch entry.Result {
					case SyncResultWritten:
						item.Status = "restored"
						item.Detail = "已按确认范围离线恢复配置。"
						item.Tone = "ok"
					case SyncResultUnchanged:
						item.Status = "unchanged"
						item.Detail = "配置已是最新，未重复写入。"
						item.Tone = "ok"
					case SyncResultSkipped:
						item.Status = "skipped"
						item.Detail = firstNonEmpty(entry.Description, syncReasonDisplay(entry), "已跳过")
						item.Tone = "warn"
					default:
						item.Status = mapSyncResultToStartupStatus(entry.Result)
						item.Detail = firstNonEmpty(syncReasonDisplay(entry), entry.Reason, syncResultLabel(entry.Result))
						item.Tone = startupStatusTone(reconcile.Status)
					}
				} else if reconcile.Status == SyncReconcileStatusSkipped {
					item.Status = "skipped"
					item.Detail = firstNonEmpty(reconcile.Reason, "未执行自动恢复")
					item.Tone = "warn"
				} else {
					item.Status = "skipped"
					item.Detail = "不在已确认的同步范围内。"
					item.Tone = ""
				}
				record.Items = append(record.Items, item)
			}
		}
		record.Items = append(record.Items, harnessStartupClaudeItem())
	case ConnectionModeInherited:
		record.Mode = ConnectionModeInherited
		startup := c.storedMagpieStartupRender()
		if startup == nil {
			record.Status = "pending"
			record.Label = "等待启动自动配置"
			record.Summary = "当前为继承环境模式，将按环境变量自动渲染 DSH 和 Codex。"
			record.Tone = "warn"
		} else {
			record.Status = startup.Status
			record.Tone = startupStatusTone(startup.Status)
			switch startup.Status {
			case magpieStartupStatusSuccess:
				record.Label = "已按环境变量恢复"
				record.Summary = startup.Detail
			case magpieStartupStatusPartial:
				record.Label = "部分完成"
				record.Summary = startup.Detail
				if startup.Failure != nil {
					record.Summary = startup.Failure.Reason
				}
			case magpieStartupStatusFailed:
				record.Label = "恢复失败"
				record.Summary = startup.Detail
				if startup.Failure != nil {
					record.Summary = startup.Failure.Reason
				}
			case magpieStartupStatusRunning:
				record.Label = "正在恢复"
				record.Summary = startup.Detail
			default:
				record.Label = "等待启动自动配置"
				record.Summary = startup.Detail
			}
			if startup.At != "" {
				record.At = startup.At
			}
		}
		status := "skipped"
		tone := ""
		detail := record.Summary
		if record.Status == magpieStartupStatusSuccess {
			status = "restored"
			tone = "ok"
			detail = "已按环境变量渲染配置。"
		} else if record.Status == magpieStartupStatusPartial {
			status = "partial"
			tone = "warn"
		} else if record.Status == magpieStartupStatusFailed {
			status = "failed"
			tone = "err"
		} else if record.Status == magpieStartupStatusRunning {
			status = "running"
			tone = "warn"
		}
		record.Items = append(record.Items,
			HarnessStartupItem{Tool: "dsh", Label: "DSH", Status: status, Detail: detail, Tone: tone},
			HarnessStartupItem{Tool: "codex", Label: "Codex", Status: status, Detail: detail, Tone: tone},
			harnessStartupClaudeItem(),
		)
	default:
		record.Mode = mode
		record.Status = SyncReconcileStatusSkipped
		record.Label = "已停用自动配置"
		record.Summary = "当前不会在启动时自动写入工具配置。"
		record.Tone = "warn"
		record.Items = append(record.Items,
			HarnessStartupItem{Tool: "dsh", Label: "DSH", Status: "skipped", Detail: record.Summary},
			HarnessStartupItem{Tool: "codex", Label: "Codex", Status: "skipped", Detail: record.Summary},
			harnessStartupClaudeItem(),
		)
	}
	_ = snapshot
	return record
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func mapSyncResultToStartupStatus(result string) string {
	switch result {
	case SyncResultWritten:
		return "restored"
	case SyncResultUnchanged:
		return "unchanged"
	case SyncResultSkipped:
		return "skipped"
	case SyncResultPending:
		return "pending"
	default:
		return "failed"
	}
}

func (c *RuntimeController) currentHarnessStartupRecord(cfg Config) *HarnessStartupRecord {
	if record := readHarnessStartupRecord(cfg); record != nil {
		return record
	}
	record := c.buildHarnessStartupRecord(c.harnessStartupTrigger())
	return &record
}

func (c *RuntimeController) recordHarnessStartup(trigger string) {
	cfg := c.cfg.withDefaults()
	record := c.buildHarnessStartupRecord(trigger)
	writeHarnessStartupRecord(cfg, record)
}

// ---- HTTP handlers ---------------------------------------------------------

func (s *Server) handleHarnessPage(w http.ResponseWriter, r *http.Request) {
	session, ok := s.sessionFromRequest(r)
	if !ok {
		if s.hasSessionCookie(r) {
			s.clearCookie(w, sessionCookieName)
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	view := s.harnessPageViewLocal(session.id)
	if r.URL.Query().Get("refresh") == "1" {
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		refreshHarnessRegistry(ctx, s.cfg)
		cancel()
		s.invalidateHarnessProbeCache()
		view = s.harnessPageViewLocal(session.id)
	}
	s.renderTemplate(w, http.StatusOK, s.harnessTmpl, harnessPageData{
		View:  view,
		Shell: s.shellForHarness(),
		CSRF:  session.csrfToken,
		Now:   s.cfg.Now(),
	})
}

func (s *Server) handleHarnessAPI(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if r.URL.Query().Get("refresh") == "1" {
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		refreshHarnessRegistry(ctx, s.cfg)
		cancel()
		s.invalidateHarnessProbeCache()
	}
	writeJSON(w, http.StatusOK, s.harnessPageView(session.id))
}

func (s *Server) handleHarnessRefresh(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	cache := refreshHarnessRegistry(ctx, s.cfg)
	s.invalidateHarnessProbeCache()
	view := s.harnessPageView(session.id)
	writeJSON(w, http.StatusOK, map[string]any{"view": view, "registry": cache})
}

func (s *Server) handleHarnessVersions(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	_ = session
	toolID := strings.TrimSpace(r.URL.Query().Get("tool"))
	tool, valid := harnessToolByID(toolID)
	if !valid {
		writeJSONError(w, http.StatusBadRequest, "未知工具")
		return
	}
	includePre := r.URL.Query().Get("include_prerelease") == "1" || r.URL.Query().Get("include_prerelease") == "true"
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	result, err := listHarnessVersions(ctx, s.cfg.withDefaults(), tool, includePre, query)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error":    redactHarnessError(err.Error()),
			"versions": result,
		})
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleHarnessVersionApply(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	var req struct {
		Tool    string `json:"tool"`
		Version string `json:"version"`
		Action  string `json:"action"`
	}
	if !decodeRequestJSON(w, r, &req) {
		return
	}
	tool, valid := harnessToolByID(strings.TrimSpace(req.Tool))
	if !valid {
		writeJSONError(w, http.StatusBadRequest, "未知工具")
		return
	}
	action := strings.TrimSpace(req.Action)
	if action == "" {
		if strings.TrimSpace(req.Version) != "" {
			action = harnessActionInstall
		} else {
			action = harnessActionUpgrade
		}
	}
	switch action {
	case harnessActionInstall, harnessActionUpgrade, harnessActionSwitch, harnessActionRollback, harnessActionRestoreInitial:
	default:
		writeJSONError(w, http.StatusBadRequest, "不支持的版本操作")
		return
	}
	if s.runtime == nil {
		writeJSONError(w, http.StatusConflict, "运行状态不可用")
		return
	}
	if blocked := s.runtime.magpieOperationBlocked(); blocked != nil {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok": false, "error": blocked.Reason, "steps": newHarnessSteps(),
		})
		return
	}
	release, err := s.runtime.beginWrite()
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok": false, "error": "另一个操作正在进行，请稍后重试。", "steps": newHarnessSteps(),
		})
		return
	}
	defer release()
	s.runtime.magpieRenderMu.Lock()
	defer s.runtime.magpieRenderMu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	result := applyHarnessVersion(ctx, s.cfg.withDefaults(), tool, action, req.Version)
	s.invalidateHarnessProbeCache()
	status := http.StatusOK
	if !result.OK && result.Error != "" && (action == harnessActionInstall || action == harnessActionSwitch) {
		if !harnessVersionPattern.MatchString(normalizeHarnessVersion(req.Version)) || strings.TrimSpace(req.Version) == "" {
			status = http.StatusBadRequest
		}
	}
	writeJSON(w, status, result)
}

// handleHarnessDepsRepair runs the same automatic npm/pnpm repair used before
// DSH/package installation. It never installs Node and never escalates
// privileges; when no repair path is available it returns a report describing
// the remaining failure and manual fallback instead of changing host state.
func (s *Server) handleHarnessDepsRepair(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	var req struct {
		Tools []string `json:"tools"`
	}
	if !decodeRequestJSON(w, r, &req) {
		return
	}
	tools := make([]string, 0, len(req.Tools))
	seen := map[string]bool{}
	for _, raw := range req.Tools {
		name := strings.ToLower(strings.TrimSpace(raw))
		if name == "" {
			continue
		}
		if !harnessDependencyNameValid(name) {
			writeJSONError(w, http.StatusBadRequest, "仅支持自动修复 npm、pnpm")
			return
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		tools = append(tools, name)
	}
	if s.runtime == nil {
		writeJSONError(w, http.StatusConflict, "运行状态不可用")
		return
	}
	if blocked := s.runtime.magpieOperationBlocked(); blocked != nil {
		writeJSONError(w, http.StatusConflict, blocked.Reason)
		return
	}
	release, err := s.runtime.beginWrite()
	if err != nil {
		writeJSONError(w, http.StatusConflict, "另一个操作正在进行，请稍后重试。")
		return
	}
	defer release()
	s.runtime.magpieRenderMu.Lock()
	defer s.runtime.magpieRenderMu.Unlock()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(harnessDependencyRepairResponseWait))
	ctx, cancel := context.WithTimeout(r.Context(), harnessDependencyRepairTotalWait)
	defer cancel()
	report := repairHarnessDependencies(ctx, s.cfg.withDefaults(), nil, tools)
	s.invalidateHarnessProbeCache()
	writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleHarnessStartupAPI(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	_ = session
	record := s.runtime.currentHarnessStartupRecord(s.cfg.withDefaults())
	if record == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	writeJSON(w, http.StatusOK, record)
}

// RunHarnessInit prepares the writable user-level Harness directory from the
// image's preinstalled packages and leaves selection state intact across
// container rebuilds. It is safe to call on every container start.
func RunHarnessInit(cfg Config) int {
	cfg = cfg.withDefaults()
	if _, err := ensureHarnessInitialized(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "[harness-init] %v\n", err)
		return 1
	}
	return 0
}
