package web

import (
	"errors"
	"fmt"
	"path/filepath"
	"runtime/debug"
	"strings"

	"github.com/yaofeng/multica-agent/internal/render"
)

const (
	magpieStartupStatusPending = "pending"
	magpieStartupStatusRunning = "running"
	magpieStartupStatusSuccess = "success"
	magpieStartupStatusPartial = "partial"
	magpieStartupStatusFailed  = "failed"

	magpieStartupPendingDetail = "等待启动时的自动配置。"
	magpieStartupRunningDetail = "配置中：正在按环境变量自动配置工具…"
	magpieStartupSuccessDetail = "已按环境变量自动配置工具，Claude 的密钥未写入。"
	magpieStartupFailureDetail = "启动自动配置失败。"

	magpieStartupClassInvalidAddress = "地址无效"
	magpieStartupClassModelList      = "模型列表没有取到"
	magpieStartupClassToolWrite      = "某个工具写入失败"
	magpieStartupClassToolIncomplete = "某个工具配置不完整"
	magpieStartupClassInternal       = "内部错误"

	magpieStartupPartialNextStep        = "工具已可使用。请检查 Magpie 网关的地址、密钥与模型列表接口后重试，重试不会重复写入。"
	magpieStartupToolIncompleteNextStep = "已写入的工具可以使用。请按「详情」检查没有完成的工具的配置目录；模型列表也没有取到时，再检查 Magpie 网关的地址、密钥与模型列表接口。处理后重试，重试不会重复写入。"
	magpieStartupFailedNextStep         = "请检查工具配置目录与 Magpie 网关，确认环境变量后重试。"
	magpieStartupRetryBusyMessage       = "另一个操作正在进行，请稍后重试。"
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

func (c *RuntimeController) storedMagpieStartupRender() *MagpieStartupRenderView {
	c.magpieMu.Lock()
	defer c.magpieMu.Unlock()
	return copyMagpieStartupView(c.magpieStartup)
}

func (c *RuntimeController) magpieStartupRenderForPage(mode, raw string) *MagpieStartupRenderView {
	if mode != ConnectionModeInherited || strings.TrimSpace(raw) == "" {
		return nil
	}
	if stored := c.storedMagpieStartupRender(); stored != nil {
		return stored
	}
	return &MagpieStartupRenderView{Status: magpieStartupStatusPending, Detail: magpieStartupPendingDetail}
}

func (c *RuntimeController) attachStartupFailure(view *MagpiePageView) {
	if view == nil || view.StartupRender != nil {
		return
	}
	if stored := c.storedMagpieStartupRender(); stored != nil && stored.Status == magpieStartupStatusFailed {
		view.StartupRender = stored
	}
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
			return blocked("运行锁占用", "另一个入口持有运行锁，跳过启动自动渲染。", "请等待另一个入口结束后重启服务。")
		}
		return blocked("需人工恢复", fmt.Sprintf("运行锁不可用（%v），跳过启动自动渲染。", c.lockErr), "请检查运行目录与权限后重启服务。")
	}
	if c.stateErr != nil {
		return blocked("状态存储只读", "状态存储只读，跳过启动自动渲染。", "请从备份恢复状态后重启服务。")
	}
	if err := c.recoveryErr(); err != nil {
		class := "需人工恢复"
		reason := "运行状态需要人工恢复，跳过启动自动渲染。"
		switch runtimeBlockedMessage(err, nil) {
		case "状态存储只读":
			class = "状态存储只读"
			reason = "状态存储只读，跳过启动自动渲染。"
		case "运行标记与状态不一致":
			reason = "运行标记与状态不一致，跳过启动自动渲染。"
		}
		return blocked(class, reason, "请按 Magpie 页面提示修复后重启服务。")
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

func magpieToolDisplayName(name string) string {
	switch name {
	case "dsh":
		return "DSH"
	case "Codex":
		return "Codex"
	case "Claude Code":
		return "Claude Code"
	default:
		return name
	}
}

func magpieStartupReasonWithDetails(summary string, warnings []string) string {
	detail := sanitizeStepText(strings.Join(warnings, "；"))
	if detail == "" {
		return summary
	}
	return summary + "\n详情：" + detail
}

// magpieRenderOutcome maps a renderer RunResult to the Web startup view. Each
// tool step has three outcomes: configured (Success), written but incomplete
// (warnings on a completed pass), and not configured. All tools configured and
// the model list fetched is success; at least one usable tool (configured or
// written-incomplete) with an incomplete item is partial; anything that
// configured no usable tool is failed.
func magpieStartupFatalWarnings(warnings []string) []string {
	filtered := make([]string, 0, len(warnings))
	for _, warning := range warnings {
		if render.IsDefaultModelMissingWarning(warning) {
			continue
		}
		filtered = append(filtered, warning)
	}
	return filtered
}

func magpieRenderOutcome(result render.RunResult) (status string, failure FailureInfo, detail string) {
	warnings := magpieStartupFatalWarnings(result.Warnings)
	if !result.Ran {
		summary := "MAGPIE 地址无效，未修改工具配置。"
		return magpieStartupStatusFailed, magpieFailure(
			magpieStartupClassInvalidAddress,
			magpieStartupReasonWithDetails(summary, warnings),
			"请检查 MAGPIE_BASE_URL 是否为有效的 http 或 https 服务根地址后重试。",
		), magpieStartupFailureDetail
	}
	var configured, writtenIncomplete, failed []string
	for _, step := range result.Steps {
		name := magpieToolDisplayName(step.Name)
		switch {
		case step.Success:
			configured = append(configured, name)
		case step.Written:
			writtenIncomplete = append(writtenIncomplete, name)
		default:
			failed = append(failed, name)
		}
	}
	incomplete := make([]string, 0, 3)
	if len(writtenIncomplete) > 0 {
		incomplete = append(incomplete, strings.Join(writtenIncomplete, "、")+" 已写入配置，但有内容没有完成")
	}
	if len(failed) > 0 {
		incomplete = append(incomplete, strings.Join(failed, "、")+" 没有配置完成")
	}
	if !result.ModelsFetched {
		incomplete = append(incomplete, "模型列表没有取到，可用模型清单没有更新")
	}
	usable := len(configured) + len(writtenIncomplete)
	if usable > 0 && len(incomplete) > 0 {
		summaryParts := make([]string, 0, 1+len(incomplete))
		if len(configured) > 0 {
			summaryParts = append(summaryParts, strings.Join(configured, "、")+" 已配置")
		}
		summaryParts = append(summaryParts, incomplete...)
		summary := strings.Join(summaryParts, "；") + "。"
		class := magpieStartupClassModelList
		next := magpieStartupPartialNextStep
		if len(failed) > 0 {
			class = magpieStartupClassToolWrite
			next = magpieStartupToolIncompleteNextStep
		} else if len(writtenIncomplete) > 0 {
			class = magpieStartupClassToolIncomplete
			next = magpieStartupToolIncompleteNextStep
		}
		return magpieStartupStatusPartial, magpieFailure(
			class,
			magpieStartupReasonWithDetails(summary, warnings),
			next,
		), summary
	}
	if len(incomplete) > 0 {
		summary := strings.Join(incomplete, "；") + "。"
		class := magpieStartupClassToolWrite
		next := magpieStartupFailedNextStep
		if len(failed) == 0 {
			class = magpieStartupClassModelList
			next = "请检查 Magpie 网关的地址、密钥与模型列表接口后重试。"
		}
		return magpieStartupStatusFailed, magpieFailure(
			class,
			magpieStartupReasonWithDetails(summary, warnings),
			next,
		), magpieStartupFailureDetail
	}
	if len(warnings) > 0 {
		summary := "启动自动配置未完成。"
		return magpieStartupStatusFailed, magpieFailure(
			magpieStartupClassInternal,
			magpieStartupReasonWithDetails(summary, warnings),
			magpieStartupFailedNextStep,
		), magpieStartupFailureDetail
	}
	return magpieStartupStatusSuccess, FailureInfo{}, magpieStartupSuccessDetail
}

func (c *RuntimeController) storeMagpieStartupFailure(failure FailureInfo) (MagpieStartupRenderView, *FailureInfo, string) {
	return c.storeMagpieStartupOutcome(magpieStartupStatusFailed, magpieStartupFailureDetail, &failure)
}

func (c *RuntimeController) storeMagpieStartupOutcome(status, detail string, failure *FailureInfo) (MagpieStartupRenderView, *FailureInfo, string) {
	view := MagpieStartupRenderView{
		Status: status,
		Detail: detail,
		At:     formatMagpieShortTime(c.cfg.Now()),
	}
	if failure != nil {
		copied := *failure
		view.Failure = &copied
	}
	c.setMagpieStartupRender(&view)
	if status != magpieStartupStatusSuccess && failure != nil && c.cfg.Stderr != nil {
		fmt.Fprintf(c.cfg.Stderr, "[web] Magpie startup auto-render %s: %s: %s\n", status, failure.Class, failure.Reason)
	}
	stored := copyMagpieStartupView(&view)
	var returnedFailure *FailureInfo
	if stored.Failure != nil {
		copied := *stored.Failure
		returnedFailure = &copied
	}
	return *stored, returnedFailure, ""
}

// invokeMagpieStartupRender is the single outer panic guard around the
// renderer call. A panic is converted into an internal-error failure; the
// stack is written only to stderr and never returned to the HTTP caller.
func (c *RuntimeController) invokeMagpieStartupRender(cfg render.Config) (result render.RunResult, panicked bool) {
	defer func() {
		if recovered := recover(); recovered != nil {
			panicked = true
			if c.cfg.Stderr != nil {
				fmt.Fprintf(c.cfg.Stderr, "[web] Magpie startup auto-render panic: %v\n%s\n", recovered, debug.Stack())
			}
		}
	}()
	if c.magpieRenderHook != nil {
		return c.magpieRenderHook(cfg), false
	}
	return render.RunDetailed(cfg), false
}

func (c *RuntimeController) writeOperationInProgress() bool {
	if c.opMu == nil {
		return false
	}
	select {
	case c.opMu <- struct{}{}:
		<-c.opMu
		return false
	default:
		return true
	}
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
		_, _, _ = c.storeMagpieStartupFailure(*plan.Blocker)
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

	result, panicked := c.invokeMagpieStartupRender(magpieStartupRenderConfig(c))
	if panicked {
		failure := magpieFailure(
			magpieStartupClassInternal,
			"启动自动配置时发生内部错误。",
			"请查看服务日志后重试。",
		)
		return c.storeMagpieStartupFailure(failure)
	}
	status, failure, detail := magpieRenderOutcome(result)
	if status == magpieStartupStatusSuccess {
		success := MagpieStartupRenderView{
			Status: magpieStartupStatusSuccess,
			Detail: detail,
			At:     formatMagpieShortTime(cfg.Now()),
		}
		c.setMagpieStartupRender(&success)
		stored := copyMagpieStartupView(&success)
		return *stored, nil, ""
	}
	return c.storeMagpieStartupOutcome(status, detail, &failure)
}

// startupMagpieRender runs once after the admin listener is ready. It never
// blocks the listener, login or daemon startup and performs no writes unless
// the current mode is inherited with an environment Magpie address.
func (c *RuntimeController) startupMagpieRender() {
	c.magpieRenderMu.Lock()
	defer c.magpieRenderMu.Unlock()
	_, _, _ = c.runMagpieStartupRenderLocked(false)
}

// startRestoreMagpieStartupRender schedules the same startup auto-configuration
// after a restore transaction has committed and its locks are released. It
// marks the running state before returning so the restore response and polling
// pages observe it, then performs the render asynchronously.
func (c *RuntimeController) startRestoreMagpieStartupRender() {
	if c.shutting.Load() {
		return
	}
	cfg := c.cfg.withDefaults()
	if strings.TrimSpace(cfg.Env("MAGPIE_BASE_URL")) == "" {
		return
	}
	running := MagpieStartupRenderView{
		Status: magpieStartupStatusRunning,
		Detail: magpieStartupRunningDetail,
		At:     formatMagpieShortTime(cfg.Now()),
	}
	c.setMagpieStartupRender(&running)
	go c.startupMagpieRender()
}

// retryMagpieStartupRender retries startup auto-rendering only while the
// current Magpie mode is inherited with an environment address. The returned
// string is a conflict message for HTTP 409; failure results otherwise live
// in the returned view and FailureInfo.
func (c *RuntimeController) retryMagpieStartupRender() (MagpieStartupRenderView, *FailureInfo, string) {
	if c.writeOperationInProgress() {
		return MagpieStartupRenderView{}, nil, magpieStartupRetryBusyMessage
	}
	c.magpieRenderMu.Lock()
	defer c.magpieRenderMu.Unlock()
	if c.writeOperationInProgress() {
		return MagpieStartupRenderView{}, nil, magpieStartupRetryBusyMessage
	}
	return c.runMagpieStartupRenderLocked(true)
}
