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
	Mode         string
	Raw          string
	Target       CredentialTarget
	Key          string
	DefaultModel string
	SkipReason   string
	Blocker      *FailureInfo
	ParseFailure *FailureInfo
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
	target, _, parseErr := ParseMagpieTarget(raw)
	if parseErr != nil {
		failure := magpieFailure("配置无效", "MAGPIE_BASE_URL 不是有效的 HTTPS 服务根地址。", "请部署者修正环境变量，或在页面保存连接接管配置。")
		plan.ParseFailure = &failure
		return plan
	}
	plan.Target = target
	plan.Key = strings.TrimSpace(cfg.Env("MAGPIE_API_KEY"))
	plan.DefaultModel = strings.TrimSpace(cfg.Env("MAGPIE_DEFAULT_MODEL"))
	return plan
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
	if plan.ParseFailure != nil {
		return c.storeMagpieStartupFailure(*plan.ParseFailure)
	}
	if plan.SkipReason != "" {
		if manualRetry {
			return MagpieStartupRenderView{}, nil, "当前不是继承配置模式或没有环境变量 Magpie 地址，无法重试启动自动渲染。"
		}
		c.logMagpieStartupSkip(plan.SkipReason)
		return MagpieStartupRenderView{}, nil, ""
	}

	cfg := c.cfg.withDefaults()
	addrs, resolveFailure := resolveMagpieTargetForMode(cfg, ConnectionModeInherited, plan.Target)
	if resolveFailure != nil {
		return c.storeMagpieStartupFailure(*resolveFailure)
	}
	rootCAs, caFailure := magpieRootCAs(cfg)
	if caFailure != nil {
		return c.storeMagpieStartupFailure(*caFailure)
	}
	timeout := cfg.MagpieTimeout
	if timeout <= 0 {
		timeout = DefaultMagpieTimeout
	}
	client := newMagpieStrictHTTPClient(cfg, plan.Target, addrs, timeout, rootCAs)
	running := MagpieStartupRenderView{
		Status: magpieStartupStatusRunning,
		Detail: magpieStartupRunningDetail,
		At:     formatMagpieShortTime(cfg.Now()),
	}
	c.setMagpieStartupRender(&running)

	home := cfg.Home
	dshHome := strings.TrimSpace(cfg.Env("DSH_HOME"))
	if dshHome == "" {
		dshHome = filepath.Join(home, ".dsh")
	}
	codexHome := strings.TrimSpace(cfg.Env("CODEX_HOME"))
	if codexHome == "" {
		codexHome = filepath.Join(home, ".codex")
	}
	codexPath, _ := cfg.LookPath("codex")
	renderCfg := render.Config{
		BaseURL:                DisplayMagpieTarget(plan.Target),
		APIKey:                 plan.Key,
		DefaultModel:           plan.DefaultModel,
		Home:                   home,
		DshHome:                dshHome,
		CodexHome:              codexHome,
		Stdout:                 cfg.Stdout,
		Stderr:                 cfg.Stderr,
		HTTPClient:             client,
		CodexPath:              codexPath,
		Env:                    cfg.Environ(),
		MaxModelsResponseBytes: render.WebModelsResponseBytes,
		SkipClaude:             true,
		Context:                c.rootContext(),
	}
	result := render.RunDetailed(renderCfg)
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
