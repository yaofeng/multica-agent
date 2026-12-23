package web

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/yaofeng/multica-agent/internal/render"
)

const (
	magpieStartupStatusPending = "pending"
	magpieStartupStatusRunning = "running"
	magpieStartupStatusSuccess = "success"
	magpieStartupStatusFailed  = "failed"

	magpieStartupPendingDetail = "等待启动时的自动配置。"
	magpieStartupRunningDetail = "正在按环境变量自动配置工具…"
	magpieStartupSuccessDetail = "已按环境变量自动配置工具，Claude 的密钥未写入。"
	magpieStartupFailureDetail = "启动自动配置失败。"
)

func copyMagpieStartupView(view *MagpieStartupRenderView) *MagpieStartupRenderView {
	if view == nil {
		return nil
	}
	copied := *view
	if view.Failure != nil {
		failure := *view.Failure
		copied.Failure = &failure
	}
	return &copied
}

func (c *RuntimeController) setMagpieStartupRender(view *MagpieStartupRenderView) {
	c.magpieMu.Lock()
	defer c.magpieMu.Unlock()
	c.magpieStartup = copyMagpieStartupView(view)
}

func (c *RuntimeController) magpieStartupRenderForPage(mode, raw string) *MagpieStartupRenderView {
	if mode != ConnectionModeInherited || strings.TrimSpace(raw) == "" {
		return nil
	}
	c.magpieMu.Lock()
	stored := copyMagpieStartupView(c.magpieStartup)
	c.magpieMu.Unlock()
	if stored != nil {
		return stored
	}
	return &MagpieStartupRenderView{Status: magpieStartupStatusPending, Detail: magpieStartupPendingDetail}
}

type magpieStartupPlan struct {
	Mode       string
	Raw        string
	SkipReason string
	Blocker    *FailureInfo
}

// magpieStartupPlan decides whether the Web startup path may render tools.
// It mirrors the legacy gate preconditions: lock held, no pending journal,
// valid marker/state, and inherited mode with an environment address. It
// never writes and never contacts the gateway.
func (c *RuntimeController) magpieStartupPlan() magpieStartupPlan {
	cfg := c.cfg.withDefaults()
	plan := magpieStartupPlan{}
	blocked := func(class, reason, next string) magpieStartupPlan {
		failure := magpieFailure(class, reason, next)
		plan.Blocker = &failure
		return plan
	}
	if c.lockErr != nil {
		if errors.Is(c.lockErr, ErrRuntimeLockBusy) {
			return blocked("运行锁占用", "另一个入口持有运行锁，跳过启动自动渲染。", "请等待另一个入口结束或停止后重试。")
		}
		return blocked("需人工恢复", "运行锁不可用，跳过启动自动渲染。", "请检查运行目录与权限后重启服务。")
	}
	if err := c.recoveryErr(); err != nil {
		return blocked("需人工恢复", "运行状态需要人工恢复，跳过启动自动渲染。", "请按 Magpie 页面提示修复后重启服务。")
	}
	if c.stateErr != nil {
		return blocked("状态存储只读", "状态存储只读，跳过启动自动渲染。", "请从备份恢复状态后重启服务。")
	}
	paths := RuntimeContractForHome(cfg.Home)
	marker, markerExists, err := LoadTakeoverMarker(paths.Marker)
	if err != nil {
		return blocked("需人工恢复", "运行标记损坏，跳过启动自动渲染。", "请按 Magpie 页面提示修复后重启服务。")
	}
	mode, err := RuntimeServiceMode(marker, markerExists, ServiceMagpie)
	if err != nil {
		return blocked("需人工恢复", "运行标记损坏，跳过启动自动渲染。", "请按 Magpie 页面提示修复后重启服务。")
	}
	if _, pendingExists, pendingErr := LoadRuntimeModePending(paths.Pending); pendingErr != nil || pendingExists {
		return blocked("需人工恢复", "Magpie 模式切换尚未完成，跳过启动自动渲染。", "请回 Web 管理台刷新恢复后重试。")
	}
	snapshot, snapErr := c.store.Snapshot()
	if snapErr != nil {
		return blocked("状态存储只读", "状态存储只读，跳过启动自动渲染。", "请从备份恢复状态后重启服务。")
	}
	if mode != magpieModeOf(snapshot) {
		return blocked("需人工恢复", "运行标记与状态不一致，跳过启动自动渲染。", "请按 Magpie 页面提示修复后重启服务。")
	}
	plan.Mode = mode
	switch mode {
	case ConnectionModeTakeover:
		plan.SkipReason = "Magpie 已由 Web 接管，跳过启动自动渲染。"
		return plan
	case ConnectionModeDisabled:
		plan.SkipReason = "Magpie 已在 Web 管理台停用，跳过启动自动渲染。"
		return plan
	case ConnectionModeInherited:
	default:
		return blocked("需人工恢复", "Magpie 模式无效，跳过启动自动渲染。", "请修复状态快照后重启服务。")
	}
	raw := strings.TrimSpace(cfg.Env("MAGPIE_BASE_URL"))
	plan.Raw = raw
	if raw == "" {
		plan.SkipReason = "未配置 MAGPIE_BASE_URL，跳过启动自动渲染。"
		return plan
	}
	// Address validation, normalization and HTTP/TLS client behavior stay in
	// the render package, matching the legacy entry point. In particular an
	// invalid environment address is reported by the renderer's own warning
	// rather than pre-rejected here.
	return plan
}

// magpieStartupRenderConfig mirrors render.LoadConfig for the inherited
// startup path: environment values are passed unchanged, BaseURL keeps the
// render package's trailing-slash and /v1 normalization, and HTTPClient stays
// nil so render.NewRenderer uses its default client (including environment
// proxy support and TLS >= 1.2). Only SkipClaude and Context differ from the
// legacy entry: Claude's plaintext files are skipped and requests can be
// canceled when the management service exits.
func magpieStartupRenderConfig(c *RuntimeController) render.Config {
	cfg := c.cfg.withDefaults()
	envValue := func(name string) string { return strings.TrimSpace(cfg.Env(name)) }
	base := strings.TrimRight(envValue("MAGPIE_BASE_URL"), "/")
	base = strings.TrimSuffix(base, "/v1")
	home := envValue("HOME")
	if home == "" {
		home = cfg.Home
	}
	dshHome := envValue("DSH_HOME")
	if dshHome == "" {
		dshHome = filepath.Join(home, ".dsh")
	}
	codexHome := envValue("CODEX_HOME")
	if codexHome == "" {
		codexHome = filepath.Join(home, ".codex")
	}
	codexPath, _ := cfg.LookPath("codex")
	return render.Config{
		BaseURL:      base,
		APIKey:       envValue("MAGPIE_API_KEY"),
		DefaultModel: envValue("MAGPIE_DEFAULT_MODEL"),
		Home:         home,
		DshHome:      dshHome,
		CodexHome:    codexHome,
		Stdout:       cfg.Stdout,
		Stderr:       cfg.Stderr,
		CodexPath:    codexPath,
		Env:          cfg.Environ(),
		SkipClaude:   true,
		Context:      c.rootContext(),
	}
}

func (c *RuntimeController) logMagpieStartupSkip(reason string) {
	if reason == "" || c.cfg.Stderr == nil {
		return
	}
	fmt.Fprintf(c.cfg.Stderr, "[web] %s\n", reason)
}

func magpieRenderFailure(warnings []string) FailureInfo {
	reason := magpieStartupFailureDetail
	if len(warnings) > 0 {
		detail := sanitizeStepText(strings.Join(warnings, "；"))
		if detail != "" {
			reason = "启动自动配置失败：" + detail
		}
	}
	return magpieFailure("渲染失败", reason, "请检查工具配置目录与 Magpie 网关，确认环境变量后重试。")
}

func (c *RuntimeController) storeMagpieStartupFailure(failure FailureInfo) (MagpieStartupRenderView, *FailureInfo, string) {
	view := MagpieStartupRenderView{
		Status:  magpieStartupStatusFailed,
		Detail:  magpieStartupFailureDetail,
		Failure: &failure,
		At:      formatMagpieShortTime(c.cfg.Now()),
	}
	c.setMagpieStartupRender(&view)
	if c.cfg.Stderr != nil {
		fmt.Fprintf(c.cfg.Stderr, "[web] Magpie startup auto-render failed: %s: %s\n", failure.Class, failure.Reason)
	}
	stored := copyMagpieStartupView(&view)
	return *stored, stored.Failure, ""
}

func (c *RuntimeController) runMagpieStartupRenderLocked(manualRetry bool) (MagpieStartupRenderView, *FailureInfo, string) {
	if c.shutting.Load() {
		if manualRetry {
			return MagpieStartupRenderView{}, nil, "管理服务正在停止，无法重试启动自动渲染。"
		}
		return MagpieStartupRenderView{}, nil, ""
	}
	plan := c.magpieStartupPlan()
	if plan.Blocker != nil {
		if manualRetry {
			return MagpieStartupRenderView{}, plan.Blocker, plan.Blocker.Class + "：" + plan.Blocker.Reason
		}
		c.logMagpieStartupSkip(plan.Blocker.Reason)
		return MagpieStartupRenderView{}, nil, ""
	}
	if plan.SkipReason != "" {
		if manualRetry {
			return MagpieStartupRenderView{}, nil, "当前不是继承配置模式或没有环境变量 Magpie 地址，无法重试启动自动渲染。"
		}
		c.logMagpieStartupSkip(plan.SkipReason)
		return MagpieStartupRenderView{}, nil, ""
	}

	cfg := c.cfg.withDefaults()
	running := MagpieStartupRenderView{
		Status: magpieStartupStatusRunning,
		Detail: magpieStartupRunningDetail,
		At:     formatMagpieShortTime(cfg.Now()),
	}
	c.setMagpieStartupRender(&running)

	result := render.RunDetailed(magpieStartupRenderConfig(c))
	if result.Failed() {
		return c.storeMagpieStartupFailure(magpieRenderFailure(result.Warnings))
	}
	success := MagpieStartupRenderView{
		Status: magpieStartupStatusSuccess,
		Detail: magpieStartupSuccessDetail,
		At:     formatMagpieShortTime(cfg.Now()),
	}
	c.setMagpieStartupRender(&success)
	stored := copyMagpieStartupView(&success)
	return *stored, nil, ""
}

// startupMagpieRender runs once after the admin listener is ready. It never
// blocks the listener, login or daemon startup and performs no writes unless
// the current mode is inherited with a valid environment Magpie address.
func (c *RuntimeController) startupMagpieRender() {
	c.magpieRenderMu.Lock()
	defer c.magpieRenderMu.Unlock()
	_, _, _ = c.runMagpieStartupRenderLocked(false)
}

// retryMagpieStartupRender retries startup auto-rendering only while the
// current Magpie mode is inherited with an environment address. The returned
// string is a conflict message for HTTP 409; failure results otherwise live
// in the returned view and FailureInfo.
func (c *RuntimeController) retryMagpieStartupRender() (MagpieStartupRenderView, *FailureInfo, string) {
	c.magpieRenderMu.Lock()
	defer c.magpieRenderMu.Unlock()
	return c.runMagpieStartupRenderLocked(true)
}
