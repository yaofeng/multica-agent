package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"
)

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.max <= 0 {
		b.max = 64 * 1024
	}
	remaining := b.max - b.buf.Len()
	if remaining > 0 {
		if len(p) > remaining {
			b.buf.Write(p[:remaining])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

type cliRunResult struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
	Err      error
	TimedOut bool
}

func multicaCLIPath(cfg Config) (string, error) {
	if raw := strings.TrimSpace(cfg.MulticaCLI); raw != "" {
		if !filepath.IsAbs(raw) {
			return "", errors.New("MULTICA_CLI_PATH 必须是绝对路径")
		}
		info, err := os.Stat(raw)
		if err != nil || !info.Mode().IsRegular() {
			return "", errors.New("MULTICA_CLI_PATH 必须指向普通可执行文件")
		}
		if info.Mode().Perm()&0o111 == 0 {
			return "", errors.New("MULTICA_CLI_PATH 指向的文件不可执行")
		}
		return raw, nil
	}
	path, err := cfg.LookPath("multica")
	if err != nil || strings.TrimSpace(path) == "" {
		return "", errors.New("multica CLI unavailable")
	}
	return path, nil
}

// runMulticaCLI runs one bounded Multica command with an explicit environment.
// Output stays in memory for classification only and is never logged, stored
// or returned to callers of the higher-level operations.
func runMulticaCLI(cfg Config, env []string, timeout time.Duration, args ...string) cliRunResult {
	cfg = cfg.withDefaults()
	path, err := multicaCLIPath(cfg)
	if err != nil {
		return cliRunResult{Err: err}
	}
	if timeout <= 0 {
		timeout = cfg.LoginTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.Command(path, args...)
	cmd.Env = env
	stdout := &limitedBuffer{}
	stderr := &limitedBuffer{}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Kill the entire child process group on timeout so no helper survives.
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	err = cmd.Run()
	result := cliRunResult{Stdout: stdout.buf.Bytes(), Stderr: stderr.buf.Bytes(), Err: err}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		result.TimedOut = true
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			result.ExitCode = exitErr.ExitCode()
		}
	}
	return result
}

func sanitizedLoginEnvironment(cfg Config, home string) []string {
	base := cfg.Environ()
	if base == nil {
		base = os.Environ()
	}
	filtered := filterEnvironment(base, map[string]bool{
		"MULTICA_TOKEN":        true,
		"MULTICA_TOKEN_FILE":   true,
		"MULTICA_DEBUG":        true,
		"MULTICA_WORKSPACE_ID": true,
	})
	filtered = filterEnvironment(filtered, map[string]bool{"HOME": true, "MULTICA_SERVER_URL": true})
	filtered = append(filtered, "HOME="+home, "MULTICA_DEBUG=1")
	return filtered
}

func normalizedTargetRoot(target CredentialTarget) string {
	return target.String()
}

type LoginPreview struct {
	Target            string `json:"target"`
	Profile           string `json:"profile"`
	CredentialSource  string `json:"credential_source"`
	DaemonRunning     bool   `json:"daemon_running"`
	NeedsInterrupt    bool   `json:"needs_interrupt_confirmation"`
	Impact            string `json:"impact"`
	AlreadyConfigured bool   `json:"profile_already_configured"`
}

func (c *RuntimeController) loginPreviewForSnapshot(snapshot State, daemonRunning bool) (LoginPreview, error) {
	if snapshot.Connections.Multica.Mode != ConnectionModeTakeover {
		return LoginPreview{}, errors.New("仅接管模式可从 Web 发起登录；继承模式请在外部配置。")
	}
	saved := snapshot.Connections.Multica.Saved
	if saved == nil {
		return LoginPreview{}, errors.New("请先保存连接。")
	}
	profile := NormalizeRuntimeProfile(c.cfg.Profile)
	profileCfg, _ := readProfileConfig(c.cfg.Home, profile)
	preview := LoginPreview{
		Target:            saved.Target.String(),
		Profile:           profile,
		CredentialSource:  "Web 已保存 PAT（加密保存）",
		DaemonRunning:     daemonRunning,
		AlreadyConfigured: profileCfg.HasLogin(),
		Impact:            "登录成功后更新 profile 登录字段并写入最近登录记录；不修改其他 profile 字段与权限。",
	}
	if preview.DaemonRunning {
		preview.NeedsInterrupt = true
		preview.Impact += " 运行中的 daemon 将被中断；需要单独确认后才能继续。"
	}
	return preview, nil
}

func (c *RuntimeController) loginPreview() (LoginPreview, error) {
	snapshot, err := c.store.Snapshot()
	if err != nil {
		return LoginPreview{}, err
	}
	_, running := c.daemon.Identity()
	return c.loginPreviewForSnapshot(snapshot, running)
}

// loginStep1 performs login + profile readback + atomic merge. It is the only
// path that invokes the Multica login CLI from the Web service.
func (c *RuntimeController) loginStep1(mode string, target CredentialTarget, pat string, guard func() error) *FailureInfo {
	profile := NormalizeRuntimeProfile(c.cfg.Profile)
	gate := c.versionGate()
	if !gate.Verified {
		info := failureForClass(FailureCLI)
		if gate.Reason != "" {
			info.Reason = gate.Reason
		}
		return &info
	}
	return c.loginExec(mode, target, pat, "", profile, guard)
}

func connectionChangedFailure() *FailureInfo {
	return &FailureInfo{
		Class:    FailureUnknown,
		Reason:   "连接已变更，需重新确认。",
		NextStep: "请刷新页面后重新发起登录，未写回 profile 也未启动 daemon。",
	}
}

func (c *RuntimeController) loginExec(mode string, target CredentialTarget, pat string, tempHome, profile string, guard func() error) *FailureInfo {
	gate := c.versionGate()
	if !gate.Verified {
		info := failureForClass(FailureCLI)
		if gate.Reason != "" {
			info.Reason = gate.Reason
		}
		return &info
	}
	if c.shutting.Load() {
		return c.shutdownFailure()
	}
	if targetFailure := checkTargetBeforeLogin(c.cfg, mode, target); targetFailure != nil {
		return targetFailure
	}
	if tempHome == "" {
		var mkErr error
		tempHome, mkErr = os.MkdirTemp(c.cfg.TempRoot, "multica-web-login-")
		if mkErr != nil {
			info := failureForClass(FailureUnknown)
			info.Reason = "无法创建隔离的登录目录。"
			return &info
		}
		_ = os.Chmod(tempHome, 0o700)
		defer os.RemoveAll(tempHome)
	}
	path, err := multicaCLIPath(c.cfg)
	if err != nil {
		info := failureForClass(FailureCLI)
		return &info
	}
	proxy, proxyErr := startLoginEgressProxyWithContext(c.rootContext(), c.cfg, mode, target)
	if proxyErr != nil {
		info := failureForClass(FailureUnknown)
		info.Reason = "无法启动登录出口代理，未执行登录。"
		return &info
	}
	defer proxy.Close()
	env := sanitizedLoginEnvironment(c.cfg, tempHome)
	env = append(env, "MULTICA_SERVER_URL="+normalizedTargetRoot(target))
	env = applyLoginProxyEnvironment(env, proxy.URL())
	ctx, cancel := context.WithTimeout(c.rootContext(), c.cfg.LoginTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--profile", profile, "login", "--token")
	cmd.Env = env
	cmd.Stdin = strings.NewReader(pat + "\n")
	stdout := &limitedBuffer{}
	stderr := &limitedBuffer{}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	err = cmd.Run()
	var ctxErr error
	if ctx.Err() != nil {
		ctxErr = ctx.Err()
	}
	if errors.Is(ctxErr, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		info := classifyCLIError(err, stderr.buf.Bytes(), context.DeadlineExceeded, false)
		return &info
	}
	if rejectClass := proxy.RejectClass(); rejectClass != "" {
		info := failureForClass(rejectClass)
		if rejectClass == FailureTargetNotApproved {
			info.Reason = "登录子进程尝试连接未经核准的目标或其他端口，已被出口代理拒绝。"
		}
		return &info
	}
	if err != nil || ctxErr != nil {
		info := classifyCLIError(err, stderr.buf.Bytes(), ctxErr, false)
		return &info
	}
	if !proxy.HadTunnel() {
		info := failureForClass(FailureCLI)
		info.Reason = "CLI 未通过核准的出口代理访问目标，版本未通过验证，未提交登录。"
		info.NextStep = "请确认容器内 Multica CLI 版本遵守代理环境变量后重试。"
		return &info
	}
	isolatedCfg, readErr := readProfileConfig(tempHome, profile)
	if readErr != nil || !isolatedCfg.HasLogin() || !tokenMatches(isolatedCfg.Token, pat) {
		info := failureForClass(FailureWriteVerification)
		info.Reason = "登录命令未写入可校验的 profile。"
		return &info
	}
	if verifyErr := verifyReadbackFields(isolatedCfg, target); verifyErr != nil {
		info := failureForClass(FailureWriteVerification)
		info.Reason = verifyErr.Error()
		return &info
	}
	if c.shutting.Load() || ctx.Err() != nil {
		return c.shutdownFailure()
	}
	if guard != nil {
		if gerr := guard(); gerr != nil {
			return connectionChangedFailure()
		}
	}
	stateBefore, stateErr := c.store.Snapshot()
	if stateErr != nil {
		info := FailureInfo{Class: FailureUnknown, Reason: "状态存储不可用，未写入 profile。", NextStep: "请检查状态存储后重试。"}
		return &info
	}
	profilePath, pathErr := profileConfigPath(c.cfg.Home, profile)
	if pathErr != nil {
		info := failureForClass(FailureWriteVerification)
		info.Reason = "profile 名称无效，未写入 profile。"
		return &info
	}
	originalProfile, snapErr := snapshotProfileFile(profilePath)
	if snapErr != nil {
		info := failureForClass(FailureWriteVerification)
		info.Reason = "无法读取真实 profile 配置，未写入 profile。"
		return &info
	}
	// Build the merge candidate from the exact bytes read at the start so a
	// concurrent change by another process is detected before rename instead of
	// being silently overwritten.
	candidate, buildErr := mergedLoginProfileCandidate(originalProfile, isolatedCfg)
	if buildErr != nil {
		info := failureForClass(FailureWriteVerification)
		info.Reason = "无法安全更新真实 profile 配置，未写入 profile。"
		return &info
	}
	// Persist the plaintext-free recovery record before publishing the real
	// profile. If it cannot be written, do not publish anything; if the process
	// stops between publish and commit/rollback, restart enters manual recovery.
	recoveryPath := RuntimeContractForHome(c.cfg.Home).Recovery
	if err := c.blockOnOnlineProfileRecoveryLocked(); err != nil {
		info := failureForClass(FailureWriteVerification)
		info.Reason = "profile.recovery 恢复记录已存在或损坏，未覆盖记录，未写入 profile，已进入人工恢复，请核对 profile。"
		info.NextStep = profileRecoveryManualHint
		info.manualRecovery = true
		return &info
	}
	if c.profileRecoveryWriteHook != nil {
		c.profileRecoveryWriteHook()
	}
	recoveryRaw, recoveryErr := c.createProfileRecoveryRecord(profile, RuntimeProfileRecoveryProfilePublish)
	if recoveryErr != nil {
		occupied := errors.Is(recoveryErr, os.ErrExist)
		if _, statErr := os.Lstat(recoveryPath); statErr == nil {
			occupied = true
		}
		if occupied {
			c.setRecovery(ErrRuntimeProfileRecovery)
			info := failureForClass(FailureWriteVerification)
			info.Reason = "profile.recovery 恢复记录已存在或损坏，未覆盖记录，未写入 profile，已进入人工恢复，请核对 profile。"
			info.NextStep = profileRecoveryManualHint
			info.manualRecovery = true
			return &info
		}
		info := failureForClass(FailureWriteVerification)
		info.Reason = "无法写入 profile 恢复记录，未写入 profile。"
		info.NextStep = "请检查 ~/.multica/web-runtime 目录权限与磁盘状态后重试。"
		return &info
	}
	removeRecovery := func(origin, class string) *FailureInfo {
		if err := RemoveRuntimeProfileRecoveryOwned(recoveryPath, recoveryRaw); err != nil {
			return c.profileRecoveryCleanupFailure(origin, class, err)
		}
		return nil
	}
	if err := c.publishMergedLoginProfile(profilePath, originalProfile, candidate); err != nil {
		if errors.Is(err, errProfileModifiedDuringOperation) {
			if cleanupFailure := removeRecovery("profile 在操作期间被其他进程修改，未写入 profile，未提交", FailureWriteVerification); cleanupFailure != nil {
				return cleanupFailure
			}
			return profileModifiedFailure()
		}
		if cleanupFailure := removeRecovery("无法安全更新真实 profile 配置，未写入 profile", FailureWriteVerification); cleanupFailure != nil {
			return cleanupFailure
		}
		info := failureForClass(FailureWriteVerification)
		info.Reason = "无法安全更新真实 profile 配置，未写入 profile。"
		return &info
	}
	published := profileFileSnapshot{exists: true, raw: candidate, mode: originalProfile.mode, modTime: originalProfile.modTime}
	if published.mode == 0 {
		published.mode = 0o600
	}
	c.callProfileHook("merge_after_publish", profilePath)
	realCfg, realErr := readProfileConfig(c.cfg.Home, profile)
	if readbackErr := verifyPublishedLoginProfile(realCfg, realErr, candidate, target, pat); readbackErr != nil {
		rollbackErr := c.rollbackPublishedProfile(profilePath, originalProfile, published)
		if rollbackErr != nil {
			return c.rollbackFailedFailure(profile, "已写入 profile 但回读校验失败", FailureWriteVerification, rollbackErr, recoveryRaw)
		}
		if cleanupFailure := removeRecovery("已写入 profile 但回读校验失败，已恢复原 profile，未提交", FailureWriteVerification); cleanupFailure != nil {
			return cleanupFailure
		}
		info := failureForClass(FailureWriteVerification)
		info.Reason = "已写入 profile 但回读校验失败，已恢复原 profile，未提交。"
		return &info
	}
	if c.shutting.Load() || ctx.Err() != nil {
		rollbackErr := c.rollbackPublishedProfile(profilePath, originalProfile, published)
		if rollbackErr != nil {
			return c.rollbackFailedFailure(profile, "管理服务正在停止", FailureUnknown, rollbackErr, recoveryRaw)
		}
		if cleanupFailure := removeRecovery("管理服务正在停止，已恢复原 profile，未提交登录", FailureUnknown); cleanupFailure != nil {
			return cleanupFailure
		}
		info := c.shutdownFailure()
		info.Reason = "管理服务正在停止，已恢复原 profile，未提交登录。"
		return info
	}
	now := c.cfg.Now().UTC().Format(time.RFC3339Nano)
	var updateErr error
	if mode == ConnectionModeTakeover {
		savedBefore := copyConnectionRecord(stateBefore.Connections.Multica.Saved)
		updateErr = c.store.UpdateWithKeyIfRevision(stateBefore.Revision, func(_ []byte, state *State) error {
			saved := state.Connections.Multica.Saved
			if saved == nil || savedBefore == nil || saved.Target != savedBefore.Target ||
				saved.CredentialField != savedBefore.CredentialField ||
				saved.CredentialVersion != savedBefore.CredentialVersion {
				return ErrConnectionChanged
			}
			effective := copyConnectionRecord(saved)
			effective.RecordedAt = now
			state.Connections.Multica.Effective = effective
			appendLoginSummary(state, &ResultSummary{
				At: now, Status: "成功", Detail: fmt.Sprintf("登录成功 · profile %s 已更新", profile),
				CredentialVersion: saved.CredentialVersion,
			})
			return nil
		})
	} else {
		updateErr = c.store.UpdateWithKeyIfRevision(stateBefore.Revision, func(_ []byte, state *State) error {
			appendLoginSummary(state, &ResultSummary{At: now, Status: "成功", Detail: fmt.Sprintf("登录成功 · profile %s 已更新", profile)})
			return nil
		})
	}
	if updateErr != nil {
		rollbackErr := c.rollbackPublishedProfile(profilePath, originalProfile, published)
		if errors.Is(updateErr, ErrRevisionChanged) || errors.Is(updateErr, ErrConnectionChanged) {
			info := connectionChangedFailure()
			if rollbackErr != nil {
				return c.rollbackFailedFailure(profile, info.Reason, FailureUnknown, rollbackErr, recoveryRaw)
			}
			if cleanupFailure := removeRecovery("连接已变更，需重新确认，已恢复原 profile，未提交", FailureUnknown); cleanupFailure != nil {
				return cleanupFailure
			}
			info.NextStep = "已恢复原 profile，未提交；" + info.NextStep
			return info
		}
		if rollbackErr != nil {
			return c.rollbackFailedFailure(profile, "profile 已写入但状态未提交", FailureUnknown, rollbackErr, recoveryRaw)
		}
		if cleanupFailure := removeRecovery("profile 已写入但状态未提交，已恢复原 profile，未提交", FailureUnknown); cleanupFailure != nil {
			return cleanupFailure
		}
		info := FailureInfo{Class: FailureUnknown, Reason: "profile 已写入但状态未提交，已恢复原 profile，未提交。", NextStep: "请检查状态存储后重试。"}
		return &info
	}
	if cleanupFailure := removeRecovery("登录已提交，profile 已更新", FailureUnknown); cleanupFailure != nil {
		return cleanupFailure
	}
	return nil
}

type profileFileSnapshot struct {
	exists  bool
	raw     []byte
	mode    os.FileMode
	modTime time.Time
}

// snapshotProfileFile records the exact real-profile bytes and permissions so
// a later state-commit failure can restore the file rather than leaving a
// partial login write behind.
func snapshotProfileFile(path string) (profileFileSnapshot, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return profileFileSnapshot{}, nil
		}
		return profileFileSnapshot{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return profileFileSnapshot{}, errors.New("profile config is not a regular file")
	}
	raw, err := readLimitedFile(path, maximumStateBytes)
	if err != nil {
		return profileFileSnapshot{}, err
	}
	return profileFileSnapshot{exists: true, raw: raw, mode: info.Mode().Perm(), modTime: info.ModTime()}, nil
}

var errProfileModifiedDuringOperation = errors.New("profile 在操作期间被其他进程修改")

func profileModifiedFailure() *FailureInfo {
	info := failureForClass(FailureWriteVerification)
	info.Reason = "profile 在操作期间被其他进程修改，未写入 profile，未提交。"
	info.NextStep = "请确认其他进程对 profile 的修改后重试。"
	return &info
}

func profileMatchesSnapshot(path string, expected profileFileSnapshot) error {
	current, err := snapshotProfileFile(path)
	if err != nil {
		return fmt.Errorf("%w: %v", errProfileModifiedDuringOperation, err)
	}
	if current.exists != expected.exists || (expected.exists && !bytes.Equal(current.raw, expected.raw)) {
		return errProfileModifiedDuringOperation
	}
	return nil
}

func (c *RuntimeController) callProfileHook(phase, path string) {
	if c.profilePublishHook != nil {
		c.profilePublishHook(phase, path)
	}
}

func (c *RuntimeController) newProfileRecoveryRecord(profile, reasonCode string) RuntimeProfileRecovery {
	return RuntimeProfileRecovery{
		Version: 1, Service: ServiceMultica, Profile: NormalizeRuntimeProfile(profile),
		ReasonCode: reasonCode, RecordedAt: c.cfg.Now().UTC().Format(time.RFC3339Nano),
	}
}

func (c *RuntimeController) createProfileRecoveryRecord(profile, reasonCode string) ([]byte, error) {
	record := c.newProfileRecoveryRecord(profile, reasonCode)
	raw, err := runtimeProfileRecoveryBytes(record)
	if err != nil {
		return nil, err
	}
	if err := WriteRuntimeProfileRecovery(RuntimeContractForHome(c.cfg.Home).Recovery, record); err != nil {
		return nil, err
	}
	return raw, nil
}

func (c *RuntimeController) recordProfileRecovery(profile, reasonCode string, expectedRaw []byte) error {
	record := c.newProfileRecoveryRecord(profile, reasonCode)
	if err := UpdateRuntimeProfileRecovery(RuntimeContractForHome(c.cfg.Home).Recovery, expectedRaw, record); err != nil {
		c.setRecovery(fmt.Errorf("%w: recovery record unavailable", ErrRuntimeProfileRecovery))
		return err
	}
	c.setRecovery(ErrRuntimeProfileRecovery)
	return nil
}

const profileRecoveryConditionalHint = "核对 profile；若恢复记录仍在，核对后删除，再重启"

const profileRecoveryManualHint = "请先停止 Web 服务并确认 ~/.multica/web-runtime/runtime.lock 已释放，再核对 profile；若恢复记录仍在，核对后删除 ~/.multica/web-runtime/profile.recovery，最后重启服务。"

func (c *RuntimeController) profileRecoveryCleanupFailure(origin, class string, cause error) *FailureInfo {
	if class == "" {
		class = FailureUnknown
	}
	c.setRecovery(ErrRuntimeProfileRecovery)
	detail := "但 profile.recovery 恢复记录无法删除，已进入人工恢复，请核对 profile。"
	if errors.Is(cause, errRuntimeProfileRecoveryChanged) {
		detail = "但 profile.recovery 已被其他写者替换或移除，未删除该路径，已进入人工恢复，请核对 profile。"
	}
	return &FailureInfo{
		Class:          class,
		Reason:         origin + "，" + detail,
		NextStep:       profileRecoveryConditionalHint + "。恢复记录路径：~/.multica/web-runtime/profile.recovery。",
		manualRecovery: true,
	}
}

func profileRecoveryUpdateFailureNote(err error) string {
	if errors.Is(err, errRuntimeProfileRecoveryChanged) {
		return " 本轮创建的 profile.recovery 记录被换过（已被其他写者替换或移除），未覆盖该路径。"
	}
	return " 更新本轮创建的 profile.recovery 记录时读写失败，未覆盖该路径。"
}

func (c *RuntimeController) rollbackFailedFailure(profile, origin, class string, rollbackErr error, recoveryRaw []byte) *FailureInfo {
	info := &FailureInfo{Class: class}
	if info.Class == "" {
		info.Class = FailureWriteVerification
	}
	reasonCode := RuntimeProfileRecoveryRollbackFailed
	if errors.Is(rollbackErr, errProfileModifiedDuringOperation) {
		reasonCode = RuntimeProfileRecoveryProfileModified
		info.Class = FailureWriteVerification
		info.Reason = origin + "，且 profile 在操作期间被其他进程修改，未回滚 profile，已进入人工恢复，请核对 profile。"
	} else {
		info.Reason = origin + "，且无法恢复原 profile，已进入人工恢复，请核对 profile。"
	}
	info.NextStep = profileRecoveryConditionalHint + "。恢复记录路径：~/.multica/web-runtime/profile.recovery。"
	info.rollbackFailed = true
	if err := c.recordProfileRecovery(profile, reasonCode, recoveryRaw); err != nil {
		info.Reason += profileRecoveryUpdateFailureNote(err)
	}
	return info
}

// publishMergedLoginProfile compares the real profile bytes read at the start
// immediately before rename. A mismatch means another process changed the
// profile during the operation, so nothing is written and that change is
// preserved. POSIX has no atomic compare-and-swap rename; the residual window
// between this check and os.Rename is documented in
// writePrivateFileAtomicModeChecked.
func (c *RuntimeController) publishMergedLoginProfile(path string, original profileFileSnapshot, candidate []byte) error {
	c.callProfileHook("merge_before_publish", path)
	mode := os.FileMode(0o600)
	if original.exists {
		mode = original.mode
	}
	return writePrivateFileAtomicModeChecked(path, candidate, mode, func() error {
		return profileMatchesSnapshot(path, original)
	})
}

// rollbackPublishedProfile restores the previously snapshotted bytes only when
// the real profile still equals the exact candidate this process published.
// When another process changed it, rollback is skipped and the scene is
// preserved. For a newly created profile the compare is immediately before
// remove; POSIX has no compare-and-remove, so the residual window is kept as
// small as possible and callers enter manual recovery on failure.
func (c *RuntimeController) rollbackPublishedProfile(path string, original, published profileFileSnapshot) error {
	c.callProfileHook("rollback_before_publish", path)
	if err := profileMatchesSnapshot(path, published); err != nil {
		return err
	}
	if !original.exists {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := writePrivateFileAtomicModeChecked(path, original.raw, original.mode, func() error {
		return profileMatchesSnapshot(path, published)
	}); err != nil {
		return err
	}
	if !original.modTime.IsZero() {
		if err := os.Chtimes(path, original.modTime, original.modTime); err != nil {
			return err
		}
	}
	return nil
}

// Closed merge rules: every top-level field written by the CLI in the
// isolated HOME must appear in exactly one of these lists. Unknown fields are
// rejected without touching the real profile.
var loginFieldMergeAllowlist = map[string]bool{
	"token": true, "server_url": true,
}

// The verified 0.17.1 profile has exactly server_url, workspace_id and token.
// workspace_id is observed but intentionally never merged: it may be an
// auto-selected workspace from the isolated login and must not survive across
// logins; default workspace selection happens only in step 2.
var loginFieldKnownNotMerged = map[string]bool{
	"workspace_id": true,
}

func verifyReadbackFields(isolated ProfileConfig, target CredentialTarget) error {
	for field := range isolated.Raw {
		if !loginFieldMergeAllowlist[field] && !loginFieldKnownNotMerged[field] {
			return errors.New("profile 含有合并清单与已知不合并清单之外的字段，未提交。")
		}
	}
	raw, ok := isolated.Raw["server_url"]
	if !ok {
		return errors.New("profile 缺少可核对的 server_url 字段，未提交。")
	}
	var serverURL string
	if err := json.Unmarshal(raw, &serverURL); err != nil {
		return errors.New("profile 服务地址字段无法核对，未提交。")
	}
	parsed, err := ParseCredentialTarget(serverURL)
	if err != nil || parsed != target {
		return errors.New("profile 记录的服务地址与规范目标不一致，未提交。")
	}
	return nil
}

func mergedLoginProfileCandidate(original profileFileSnapshot, isolated ProfileConfig) ([]byte, error) {
	fields := map[string]json.RawMessage{}
	if original.exists {
		parsed, parseErr := parseJSONObject(original.raw)
		if parseErr != nil {
			return nil, errors.New("profile config invalid")
		}
		fields = parsed
	}
	// Old workspace_id must not survive a new login: the CLI auto-selects a
	// workspace in the isolated HOME when multiple are available, and that
	// value is never merged. Step 2 may later write the chosen workspace back.
	delete(fields, "workspace_id")
	// Only allowlisted login fields are copied from the isolated readback.
	for field, raw := range isolated.Raw {
		if loginFieldMergeAllowlist[field] {
			fields[field] = raw
		}
	}
	if _, ok := fields["token"]; !ok {
		return nil, errors.New("login readback missing token")
	}
	return marshalJSONObject(fields)
}

func verifyPublishedLoginProfile(realCfg ProfileConfig, readErr error, candidate []byte, target CredentialTarget, pat string) error {
	if readErr != nil || !realCfg.HasLogin() || !tokenMatches(realCfg.Token, pat) {
		return errors.New("profile 回读登录字段与本次写入不一致")
	}
	if !bytes.Equal(realCfg.RawBytes, candidate) {
		return errors.New("profile 回读内容与本次写入候选不一致")
	}
	raw, ok := realCfg.Raw["server_url"]
	if !ok {
		return errors.New("profile 回读缺少 server_url")
	}
	var serverURL string
	if err := json.Unmarshal(raw, &serverURL); err != nil {
		return errors.New("profile 回读服务地址无法解析")
	}
	parsed, err := ParseCredentialTarget(serverURL)
	if err != nil || parsed != target {
		return errors.New("profile 回读服务地址与规范目标不一致")
	}
	return nil
}

type WorkspaceOption struct {
	ID    string `json:"id,omitempty"`
	Slug  string `json:"slug,omitempty"`
	Name  string `json:"name,omitempty"`
	Value string `json:"value"`
}

type workspaceState struct {
	Options              []WorkspaceOption `json:"options"`
	Specified            string            `json:"specified,omitempty"`
	AutoSelected         string            `json:"auto_selected,omitempty"`
	SpecifiedUnavailable bool              `json:"specified_unavailable"`
	Message              string            `json:"message,omitempty"`
	Queried              bool              `json:"queried"`
}

func (c *RuntimeController) workspaceView() workspaceState {
	c.workspaceMu.Lock()
	defer c.workspaceMu.Unlock()
	out := c.workspaces
	out.Options = append([]WorkspaceOption(nil), c.workspaces.Options...)
	return out
}

func (c *RuntimeController) setWorkspaceState(state workspaceState) {
	c.workspaceMu.Lock()
	defer c.workspaceMu.Unlock()
	c.workspaces = state
}

var ErrWorkspaceDisabled = errors.New("Multica 已停用，不能查询或切换工作区。")

// confirmedWorkspaceSelection returns the persisted Web-confirmed workspace
// only when its binding exactly matches the current mode, canonical target,
// profile and credential version. A change to any of those invalidates it.
func confirmedWorkspaceSelection(snapshot State, mode string, target CredentialTarget, profile string, credentialVersion int64) string {
	selection := snapshot.Runtime.Workspace
	if selection == nil || selection.Value == "" {
		return ""
	}
	if selection.Mode != mode || selection.Target != target || selection.Profile != profile ||
		selection.CredentialVersion != credentialVersion {
		return ""
	}
	return selection.Value
}

func workspaceCLIEnv(cfg Config, mode string, target CredentialTarget) []string {
	base := cfg.Environ()
	if base == nil {
		base = os.Environ()
	}
	// Workspace commands always carry CLI debug markers for classification,
	// replacing any inherited value.
	filtered := filterEnvironment(base, map[string]bool{"MULTICA_DEBUG": true})
	if mode == ConnectionModeTakeover {
		filtered = filterEnvironment(filtered, map[string]bool{
			"MULTICA_TOKEN": true, "MULTICA_TOKEN_FILE": true, "MULTICA_SERVER_URL": true,
			"MULTICA_WORKSPACE_ID": true,
		})
		if validTargetScheme(target.Scheme) {
			filtered = append(filtered, "MULTICA_SERVER_URL="+target.String())
		}
	}
	filtered = append(filtered, "MULTICA_DEBUG=1")
	return filtered
}

// parseWorkspaceList accepts exactly the measured 0.17.1 top-level JSON array
// shape or an object directly wrapping one array (the existing fixture shape).
// Every element must be an object with a non-empty string id or slug; null,
// numbers, objects without arrays and non-workspace elements are invalid.
// Only id/slug/name fields are kept and duplicate values are collapsed.
func parseWorkspaceList(data []byte) ([]WorkspaceOption, error) {
	var root any
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, errors.New("workspace list JSON invalid")
	}
	var items []any
	switch typed := root.(type) {
	case []any:
		items = typed
	case map[string]any:
		if len(typed) != 1 {
			return nil, errors.New("workspace list object must wrap one array")
		}
		for _, value := range typed {
			array, ok := value.([]any)
			if !ok {
				return nil, errors.New("workspace list object must wrap one array")
			}
			items = array
		}
	default:
		return nil, errors.New("workspace list must be an array or wrapped array")
	}
	seen := map[string]bool{}
	var options []WorkspaceOption
	for _, item := range items {
		typed, ok := item.(map[string]any)
		if !ok {
			return nil, errors.New("workspace entry is not an object")
		}
		opt := WorkspaceOption{}
		if v, ok := typed["id"].(string); ok {
			opt.ID = sanitizeStatusText(v)
		}
		if v, ok := typed["slug"].(string); ok {
			opt.Slug = sanitizeStatusText(v)
		}
		if v, ok := typed["name"].(string); ok {
			opt.Name = sanitizeStatusText(v)
		}
		if opt.ID == "" && opt.Slug == "" {
			return nil, errors.New("workspace entry lacks non-empty string id or slug")
		}
		if opt.Slug != "" {
			opt.Value = opt.Slug
		} else {
			opt.Value = opt.ID
		}
		if !seen[opt.Value] {
			seen[opt.Value] = true
			options = append(options, opt)
		}
	}
	return options, nil
}

func matchWorkspace(options []WorkspaceOption, specified string) (WorkspaceOption, bool) {
	for _, option := range options {
		if option.ID == specified || option.Slug == specified || option.Name == specified || option.Value == specified {
			return option, true
		}
	}
	return WorkspaceOption{}, false
}

type workspaceQueryResult struct {
	Failure       *FailureInfo
	Message       string
	NeedsReselect bool
	Disabled      bool
}

// queryAndSelectWorkspaces is step 2: query workspaces, apply specified value
// if available, auto-select exactly one, leave multiple unset, and display the
// zero-workspace message. Failures are independent from step 1.
func (c *RuntimeController) queryAndSelectWorkspaces(doSwitch bool) workspaceQueryResult {
	release, err := c.beginWrite()
	if err != nil {
		info := FailureInfo{Class: FailureUnknown, Reason: runtimeBlockedMessage(err, c.lockErr), NextStep: "请稍后重试。"}
		if errors.Is(err, ErrOperationConflict) {
			info.Reason = err.Error()
		}
		return workspaceQueryResult{Failure: &info, Message: info.Reason}
	}
	defer release()
	return c.queryAndSelectWorkspacesLocked(doSwitch, nil)
}

func (c *RuntimeController) queryAndSelectWorkspacesLocked(doSwitch bool, guard func() error) workspaceQueryResult {
	snapshot, err := c.store.Snapshot()
	if err != nil {
		info := FailureInfo{Class: FailureUnknown, Reason: "无法读取状态存储。", NextStep: "请检查状态存储后重试。"}
		return workspaceQueryResult{Failure: &info}
	}
	mode := snapshot.Connections.Multica.Mode
	if mode == "" {
		mode = ConnectionModeInherited
	}
	if mode == ConnectionModeDisabled {
		info := FailureInfo{
			Class: FailureUnknown, Reason: ErrWorkspaceDisabled.Error(),
			NextStep: "如需使用工作区，请先恢复外部配置或保存连接。",
		}
		return workspaceQueryResult{Failure: &info, Message: info.Reason, Disabled: true}
	}
	profile := NormalizeRuntimeProfile(c.cfg.Profile)
	profileCfg, _ := readProfileConfig(c.cfg.Home, profile)
	var target CredentialTarget
	var credentialVersion int64
	if mode == ConnectionModeTakeover {
		effective := c.effectiveRecord(snapshot, profileCfg)
		if effective == nil {
			info := failureForClass(FailureCredentialRejected)
			info.Reason = "接管态尚无已生效的登录，请先完成登录。"
			info.NextStep = "请先执行登录后查询工作区。"
			c.setWorkspaceState(workspaceState{})
			return workspaceQueryResult{Failure: &info, Message: "待登录，无法查询工作区"}
		}
		target = effective.Target
		credentialVersion = effective.CredentialVersion
	} else {
		inheritedTarget, parseErr := ValidateInheritedServerURL(c.cfg.ServerURL)
		if parseErr != nil {
			info := FailureInfo{Class: FailureNetwork, Reason: parseErr.Error(), NextStep: "请检查部署者的 MULTICA_SERVER_URL。"}
			return workspaceQueryResult{Failure: &info, Message: parseErr.Error()}
		}
		target = inheritedTarget
	}
	specified := confirmedWorkspaceSelection(snapshot, mode, target, profile, credentialVersion)
	if specified == "" && mode == ConnectionModeInherited {
		specified = strings.TrimSpace(c.cfg.DefaultWorkspace)
	}
	if c.shutting.Load() {
		info := c.shutdownFailure()
		return workspaceQueryResult{Failure: info, Message: info.Reason}
	}
	path, err := multicaCLIPath(c.cfg)
	if err != nil {
		info := failureForClass(FailureCLI)
		return workspaceQueryResult{Failure: &info}
	}
	ctx, cancel := context.WithTimeout(c.rootContext(), c.cfg.WorkspaceTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--profile", profile, "workspace", "list", "--output", "json")
	cmd.Env = workspaceCLIEnv(c.cfg, mode, target)
	stdout := &limitedBuffer{}
	stderr := &limitedBuffer{}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	runErr := cmd.Run()
	var ctxErr error
	if ctx.Err() != nil {
		ctxErr = ctx.Err()
	}
	if runErr != nil || ctxErr != nil {
		info := classifyCLIQueryError(runErr, stderr.buf.Bytes(), ctxErr, false)
		c.setWorkspaceState(workspaceState{Specified: specified, Message: "工作区查询失败，请重试。"})
		return workspaceQueryResult{Failure: &info, Message: "工作区查询失败"}
	}
	options, parseErr := parseWorkspaceList(stdout.buf.Bytes())
	if parseErr != nil {
		info := FailureInfo{Class: FailureServerError, Reason: "服务端返回了无效的工作区列表。", NextStep: "请稍后重试。"}
		c.setWorkspaceState(workspaceState{Specified: specified, Message: info.Reason})
		return workspaceQueryResult{Failure: &info, Message: info.Reason}
	}
	state := workspaceState{Options: options, Specified: specified, Queried: true}
	var result workspaceQueryResult
	conflictResult := func() workspaceQueryResult {
		info := connectionChangedFailure()
		c.setWorkspaceState(workspaceState{Options: options, Specified: specified, Queried: true, Message: info.Reason})
		return workspaceQueryResult{Failure: info, Message: info.Reason}
	}
	// switchSelected only invokes the CLI. Confirmed selections are persisted
	// exclusively by the manual change endpoint; an auto-selected unique
	// workspace is never recorded as specified or bound to the connection.
	switchSelected := func(option WorkspaceOption) (workspaceQueryResult, bool) {
		if guard != nil {
			if gerr := guard(); gerr != nil {
				r := conflictResult()
				return r, false
			}
		}
		if failure := c.switchWorkspaceCLI(mode, target, option.Value); failure != nil {
			c.setWorkspaceState(workspaceState{Options: options, Specified: specified, Queried: true, Message: failure.Reason})
			return workspaceQueryResult{Failure: failure, Message: failure.Reason}, false
		}
		if guard != nil {
			if gerr := guard(); gerr != nil {
				r := conflictResult()
				return r, false
			}
		}
		return workspaceQueryResult{}, true
	}
	switch {
	case len(options) == 0:
		result.Message = "已登录，暂无可访问工作区"
		state.Message = result.Message
	case specified != "":
		option, ok := matchWorkspace(options, specified)
		if !ok {
			state.SpecifiedUnavailable = true
			state.Message = fmt.Sprintf("指定的工作区不可用：%s；请重新选择。", specified)
			result.Message = state.Message
			result.NeedsReselect = true
		} else if doSwitch {
			if conflict, ok := switchSelected(option); !ok {
				return conflict
			}
			state.Specified = option.Value
			state.Message = "已选择工作区：" + option.Value
			result.Message = state.Message
		}
	case len(options) == 1:
		option := options[0]
		if doSwitch {
			if conflict, ok := switchSelected(option); !ok {
				return conflict
			}
			state.AutoSelected = option.Value
			state.Message = "已自动选择唯一工作区：" + option.Value
			result.Message = state.Message
		}
	default:
		state.Message = "存在多个工作区，默认工作区可以留空；请按需选择。"
		result.Message = state.Message
	}
	c.setWorkspaceState(state)
	return result
}

func (c *RuntimeController) switchWorkspaceCLI(mode string, target CredentialTarget, value string) *FailureInfo {
	if c.shutting.Load() {
		return c.shutdownFailure()
	}
	path, err := multicaCLIPath(c.cfg)
	if err != nil {
		info := failureForClass(FailureCLI)
		return &info
	}
	ctx, cancel := context.WithTimeout(c.rootContext(), c.cfg.WorkspaceTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--profile", NormalizeRuntimeProfile(c.cfg.Profile), "workspace", "switch", value)
	cmd.Env = workspaceCLIEnv(c.cfg, mode, target)
	out := &limitedBuffer{}
	errOut := &limitedBuffer{}
	cmd.Stdout = out
	cmd.Stderr = errOut
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	runErr := cmd.Run()
	var ctxErr error
	if ctx.Err() != nil {
		ctxErr = ctx.Err()
	}
	if runErr != nil || ctxErr != nil {
		info := classifyCLIQueryError(runErr, errOut.buf.Bytes(), ctxErr, false)
		return &info
	}
	return nil
}

// WorkspaceChangePreview shows old/new before a manual workspace change takes
// effect after confirmation.
type WorkspaceChangePreview struct {
	Old     string `json:"old"`
	New     string `json:"new"`
	Changed bool   `json:"changed"`
}

func (c *RuntimeController) previewWorkspaceChange(newValue string) (WorkspaceChangePreview, error) {
	snapshot, err := c.store.Snapshot()
	if err != nil {
		return WorkspaceChangePreview{}, err
	}
	return c.previewWorkspaceChangeForSnapshot(snapshot, newValue)
}

func (c *RuntimeController) previewWorkspaceChangeForSnapshot(snapshot State, newValue string) (WorkspaceChangePreview, error) {
	newValue = strings.TrimSpace(newValue)
	mode := snapshot.Connections.Multica.Mode
	if mode == "" {
		mode = ConnectionModeInherited
	}
	if mode == ConnectionModeDisabled {
		return WorkspaceChangePreview{}, ErrWorkspaceDisabled
	}
	if newValue == "" {
		return WorkspaceChangePreview{}, errors.New("请选择工作区。")
	}
	profile := NormalizeRuntimeProfile(c.cfg.Profile)
	profileCfg, _ := readProfileConfig(c.cfg.Home, profile)
	var target CredentialTarget
	var credentialVersion int64
	if mode == ConnectionModeTakeover {
		effective := c.effectiveRecord(snapshot, profileCfg)
		if effective == nil {
			return WorkspaceChangePreview{}, errors.New("接管态尚无已生效登录，不能切换工作区。")
		}
		target = effective.Target
		credentialVersion = effective.CredentialVersion
	} else {
		inheritedTarget, parseErr := ValidateInheritedServerURL(c.cfg.ServerURL)
		if parseErr != nil {
			return WorkspaceChangePreview{}, parseErr
		}
		target = inheritedTarget
	}
	old := confirmedWorkspaceSelection(snapshot, mode, target, profile, credentialVersion)
	if old == "" && mode == ConnectionModeInherited {
		old = strings.TrimSpace(c.cfg.DefaultWorkspace)
	}
	state := c.workspaceView()
	if state.Queried && len(state.Options) > 0 {
		if _, ok := matchWorkspace(state.Options, newValue); !ok {
			return WorkspaceChangePreview{}, errors.New("该工作区不在当前可访问列表中。")
		}
	}
	return WorkspaceChangePreview{Old: old, New: newValue, Changed: old != newValue}, nil
}

// changeWorkspace executes the confirmed manual change and persists it only
// after success, keeping the old value on failure. The persisted value is
// bound to the current mode, target, profile and credential version.
func (c *RuntimeController) changeWorkspace(newValue string) error {
	release, err := c.beginWrite()
	if err != nil {
		return err
	}
	defer release()
	snapshot, err := c.store.Snapshot()
	if err != nil {
		return err
	}
	return c.changeWorkspaceWithSnapshot(snapshot, newValue)
}

func (c *RuntimeController) changeWorkspaceWithSnapshot(snapshot State, newValue string) error {
	preview, err := c.previewWorkspaceChangeForSnapshot(snapshot, newValue)
	if err != nil {
		return err
	}
	newValue = strings.TrimSpace(newValue)
	mode := snapshot.Connections.Multica.Mode
	if mode == "" {
		mode = ConnectionModeInherited
	}
	profile := NormalizeRuntimeProfile(c.cfg.Profile)
	profileCfg, _ := readProfileConfig(c.cfg.Home, profile)
	var target CredentialTarget
	var credentialVersion int64
	if mode == ConnectionModeTakeover {
		effective := c.effectiveRecord(snapshot, profileCfg)
		if effective == nil {
			return errors.New("接管态尚无已生效登录，不能切换工作区。")
		}
		target = effective.Target
		credentialVersion = effective.CredentialVersion
	} else {
		inheritedTarget, parseErr := ValidateInheritedServerURL(c.cfg.ServerURL)
		if parseErr != nil {
			return parseErr
		}
		target = inheritedTarget
	}
	if failure := c.switchWorkspaceCLI(mode, target, newValue); failure != nil {
		return fmt.Errorf("%s：%s", failure.Class, failure.Reason)
	}
	selection := &WorkspaceSelection{
		Value: newValue, Mode: mode, Target: target, Profile: profile,
		CredentialVersion: credentialVersion,
		ConfirmedAt:       c.cfg.Now().UTC().Format(time.RFC3339Nano),
	}
	if err := c.store.UpdateWithKeyIfRevision(snapshot.Revision, func(_ []byte, st *State) error {
		copied := *selection
		st.Runtime.Workspace = &copied
		st.Runtime.DefaultWorkspace = ""
		return nil
	}); err != nil {
		if errors.Is(err, ErrRevisionChanged) {
			return errors.New("连接已变更，需重新确认。")
		}
		return err
	}
	c.workspaceMu.Lock()
	c.workspaces.Specified = newValue
	c.workspaces.AutoSelected = ""
	c.workspaces.SpecifiedUnavailable = false
	if strings.TrimSpace(preview.Old) == "" {
		c.workspaces.Message = "默认工作区已更新为 " + preview.New
	} else {
		c.workspaces.Message = "默认工作区已更新：" + preview.Old + " → " + preview.New
	}
	c.workspaceMu.Unlock()
	return nil
}

// startupAuto implements the Web startup mode behavior. It holds the single
// runtime write mutex, and runs from the runtime supervisor independently of
// whether the admin listener came up.
func (c *RuntimeController) startupAuto() {
	release, err := c.beginWrite()
	if err != nil {
		return
	}
	defer release()
	snapshot, err := c.store.Snapshot()
	if err != nil {
		return
	}
	mode := snapshot.Connections.Multica.Mode
	if mode == "" {
		mode = ConnectionModeInherited
	}
	c.daemon.SetDeviceName(c.deviceNameForSnapshot(snapshot))
	switch mode {
	case ConnectionModeDisabled:
		return
	case ConnectionModeInherited:
		profile := NormalizeRuntimeProfile(c.cfg.Profile)
		profileCfg, _ := readProfileConfig(c.cfg.Home, profile)
		token, _, ok := inheritedToken(c.cfg, profileCfg)
		if !ok {
			return
		}
		target, err := ValidateInheritedServerURL(c.cfg.ServerURL)
		if err != nil {
			return
		}
		if !profileCfg.HasLogin() {
			if info := c.loginExec(ConnectionModeInherited, target, token, "", profile, nil); info != nil {
				if !info.rollbackFailed && !info.manualRecovery {
					now := c.cfg.Now().UTC().Format(time.RFC3339Nano)
					_ = c.store.PutLastLogin(&ResultSummary{At: now, Status: "失败", Detail: info.Class})
				}
				return
			}
		}
		if c.shutting.Load() {
			return
		}
		c.queryAndSelectWorkspacesLocked(true, nil)
		if c.shutting.Load() {
			return
		}
		after, snapErr := c.store.Snapshot()
		if snapErr != nil {
			return
		}
		updatedProfile, _ := readProfileConfig(c.cfg.Home, profile)
		// Inherited daemon keeps the old entry environment; target is unused
		// by daemonEnvironment in inherited mode.
		if err := c.daemon.Start(ConnectionModeInherited, CredentialTarget{}, c.loginFingerprint(after, updatedProfile, ConnectionModeInherited)); err != nil {
			return
		}
	case ConnectionModeTakeover:
		profile := NormalizeRuntimeProfile(c.cfg.Profile)
		profileCfg, _ := readProfileConfig(c.cfg.Home, profile)
		if c.shutting.Load() {
			return
		}
		effective := c.effectiveRecord(snapshot, profileCfg)
		if effective == nil {
			return
		}
		_ = c.daemon.Start(ConnectionModeTakeover, effective.Target, c.loginFingerprint(snapshot, profileCfg, ConnectionModeTakeover))
	}
}

func sanitizeStepText(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if runes := []rune(out); len(runes) > 200 {
		return string(runes[:200])
	}
	return out
}
