package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

func (d *DaemonRunner) backendName() string {
	return d.cfg.daemonBackend()
}

func (d *DaemonRunner) systemd() bool {
	return d.backendName() == DaemonBackendSystemd
}

func (d *DaemonRunner) systemdUnit() string {
	if strings.TrimSpace(d.cfg.DaemonUnit) != "" {
		return strings.TrimSpace(d.cfg.DaemonUnit)
	}
	return defaultDaemonUnit(d.cfg.Profile)
}

func (d *DaemonRunner) systemctlPath() (string, error) {
	name := strings.TrimSpace(d.cfg.Systemctl)
	if name == "" {
		name = DefaultSystemctl
	}
	if strings.ContainsRune(name, os.PathSeparator) {
		return name, nil
	}
	lookup := d.cfg.LookPath
	if lookup == nil {
		lookup = exec.LookPath
	}
	path, err := lookup(name)
	if err != nil || strings.TrimSpace(path) == "" {
		return "", errors.New("systemctl unavailable")
	}
	return path, nil
}

type systemdUnitState struct {
	ActiveState string
	SubState    string
	MainPID     int
}

func (s systemdUnitState) active() bool {
	if s.MainPID > 0 {
		return true
	}
	switch s.ActiveState {
	case "active", "activating", "reloading":
		return true
	default:
		return false
	}
}

func (d *DaemonRunner) systemctlEnv() []string {
	if d.cfg.Environ != nil {
		if env := d.cfg.Environ(); env != nil {
			return env
		}
	}
	return os.Environ()
}

func (d *DaemonRunner) systemdShow(ctx context.Context, timeout time.Duration) (systemdUnitState, error) {
	path, err := d.systemctlPath()
	if err != nil {
		return systemdUnitState{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(callCtx, path, "--user", "show", d.systemdUnit(),
		"--property=MainPID,ActiveState,SubState", "--no-pager")
	cmd.Env = d.systemctlEnv()
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = nil
	if err := cmd.Run(); err != nil {
		return systemdUnitState{}, err
	}
	state := systemdUnitState{}
	for _, line := range strings.Split(stdout.String(), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch key {
		case "MainPID":
			if pid, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && pid > 0 {
				state.MainPID = pid
			}
		case "ActiveState":
			state.ActiveState = strings.TrimSpace(value)
		case "SubState":
			state.SubState = strings.TrimSpace(value)
		}
	}
	return state, nil
}

func (d *DaemonRunner) systemdAction(ctx context.Context, action string) error {
	path, err := d.systemctlPath()
	if err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, path, "--user", action, d.systemdUnit())
	cmd.Env = d.systemctlEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		text := sanitizeStatusText(stderr.String())
		if text == "" {
			text = sanitizeStatusText(err.Error())
		}
		return fmt.Errorf("systemctl %s 失败：%s", action, text)
	}
	return nil
}

func (d *DaemonRunner) systemdExternalRunningFor(mode string, target CredentialTarget) bool {
	if mode == "" {
		mode = ConnectionModeInherited
	}
	summary, ok := d.queryStatus(mode, target)
	return ok && summary.Status == "running"
}

func (d *DaemonRunner) systemdExternalRunning() bool {
	d.mu.Lock()
	mode := d.contextMode
	target := d.contextTarget
	d.mu.Unlock()
	return d.systemdExternalRunningFor(mode, target)
}

// systemdRefreshLocked queries the unit and updates generation identity. The
// instance number advances whenever a new unit MainPID appears, so callers can
// bind confirmations and Key Broker peer checks to one daemon generation.
func (d *DaemonRunner) systemdRefreshLocked(ctx context.Context) (systemdUnitState, bool, error) {
	state, err := d.systemdShow(ctx, d.cfg.StatusTimeout)
	if err != nil {
		return systemdUnitState{}, false, err
	}
	if state.active() && state.MainPID > 0 {
		if d.pid != state.MainPID {
			d.pid = state.MainPID
			d.instance++
		}
		return state, true, nil
	}
	d.pid = 0
	return state, false, nil
}

func (d *DaemonRunner) systemdWriteEnvFile(mode string, target CredentialTarget) error {
	path := strings.TrimSpace(d.cfg.DaemonEnvFile)
	if path == "" {
		return errors.New("未配置 daemon 环境文件路径")
	}
	env := daemonEnvironment(d.cfg, mode, target)
	env = filterEnvironment(env, map[string]bool{"MULTICA_TOKEN": true})
	lines := make([]string, 0, len(env))
	for _, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || strings.TrimSpace(key) == "" || strings.ContainsAny(key, " \t\r\n") {
			continue
		}
		if strings.ContainsAny(value, "\n\r") {
			continue
		}
		lines = append(lines, key+"="+value)
	}
	sort.Strings(lines)
	dir := filepath.Dir(path)
	if err := ensurePrivateDir(dir); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".daemon-env-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return os.Chmod(path, 0o600)
}

func (d *DaemonRunner) systemdStart(mode string, target CredentialTarget, startedFor string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.intentionalStop = false
	if mode == ConnectionModeDisabled {
		return errors.New("Multica 已停用，不能启动 daemon。")
	}
	if d.beforeStart != nil {
		d.beforeStart()
	}
	ctx := context.Background()
	_, active, err := d.systemdRefreshLocked(ctx)
	if err != nil {
		failure := failureForClass(FailureUnknown)
		failure.Reason = "无法查询 daemon systemd 单元状态。"
		failure.NextStep = "请确认 systemd user 会话与单元配置后重试。"
		d.lastExit = failure.Reason
		d.lastFailure = &failure
		return errors.New(failure.Reason)
	}
	if active {
		return errors.New("daemon 已在运行。")
	}
	if d.systemdExternalRunningFor(d.contextMode, d.contextTarget) {
		return errors.New("检测到外部启动的 daemon 正在运行；管理台不会停止或接管外部 daemon。")
	}
	if err := d.systemdWriteEnvFile(mode, target); err != nil {
		failure := failureForClass(FailureCLI)
		failure.Reason = "写入 daemon 环境文件失败。"
		failure.NextStep = "请检查配置目录权限后重试。"
		d.lastExit = failure.Reason
		d.lastFailure = &failure
		return errors.New(failure.Reason)
	}
	d.contextMode = mode
	d.contextTarget = target
	d.startedFor = startedFor
	if err := d.systemdAction(ctx, "start"); err != nil {
		failure := failureForClass(FailureCLI)
		failure.Reason = sanitizeStatusText(err.Error())
		if failure.Reason == "" {
			failure.Reason = "daemon 启动失败。"
		}
		failure.NextStep = "请检查 systemd 单元日志后重试启动 daemon。"
		d.lastExit = failure.Reason
		d.lastFailure = &failure
		d.pendingErr = errors.New("daemon 启动失败，请重试。")
		return d.pendingErr
	}
	now := d.cfg.Now()
	d.startedAt = now
	d.lastStarted = now.UTC().Format(time.RFC3339Nano)
	d.lastExit = ""
	d.lastFailure = nil
	d.pendingErr = nil
	_, active, err = d.systemdRefreshLocked(ctx)
	if err != nil || !active {
		failure := failureForClass(FailureUnknown)
		failure.Reason = "daemon 启动后未处于运行状态。"
		failure.NextStep = "请检查 systemd 单元日志后重试启动 daemon。"
		d.lastExit = failure.Reason
		d.lastFailure = &failure
		return errors.New(failure.Reason)
	}
	return nil
}

func (d *DaemonRunner) systemdStopUntil(ctx context.Context, deadline time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, active, err := d.systemdRefreshLocked(ctx)
	if err != nil {
		// Without a readable unit state we cannot prove the unit is ours;
		// never issue stop against an unknown state.
		return nil
	}
	if !active {
		// Inactive unit means either no daemon or an external daemon that this
		// runner does not own. Never stop an external daemon.
		return nil
	}
	d.intentionalStop = true
	actionCtx := ctx
	if actionCtx == nil {
		actionCtx = context.Background()
	}
	if !deadline.IsZero() {
		var cancel context.CancelFunc
		actionCtx, cancel = context.WithDeadline(actionCtx, deadline)
		defer cancel()
	}
	if err := d.systemdAction(actionCtx, "stop"); err != nil {
		if ctx != nil && ctx.Err() != nil {
			return errors.New("daemon 停止被取消。")
		}
		return ErrDaemonStopTimeout
	}
	for {
		state, showErr := d.systemdShow(ctx, d.cfg.StatusTimeout)
		if showErr == nil && !state.active() {
			d.pid = 0
			return nil
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			return ErrDaemonStopTimeout
		}
		if ctx != nil {
			select {
			case <-ctx.Done():
				return errors.New("daemon 停止被取消。")
			case <-time.After(50 * time.Millisecond):
			}
		} else {
			time.Sleep(50 * time.Millisecond)
		}
	}
}

func (d *DaemonRunner) systemdRunning() bool {
	state, err := d.systemdShow(context.Background(), d.cfg.StatusTimeout)
	if err == nil && state.active() {
		return true
	}
	return d.systemdExternalRunning()
}

func (d *DaemonRunner) systemdNeedsStop() bool {
	state, err := d.systemdShow(context.Background(), d.cfg.StatusTimeout)
	return err == nil && state.active()
}

func (d *DaemonRunner) systemdIdentity() (uint64, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, active, err := d.systemdRefreshLocked(context.Background())
	if err == nil && active {
		return d.instance, true
	}
	if d.systemdExternalRunningFor(d.contextMode, d.contextTarget) {
		return 0, true
	}
	return 0, false
}

func (d *DaemonRunner) systemdPID() (int, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	state, err := d.systemdShow(context.Background(), d.cfg.StatusTimeout)
	if err != nil || !state.active() || state.MainPID <= 0 {
		return 0, false
	}
	if d.pid != state.MainPID {
		d.pid = state.MainPID
		d.instance++
	}
	return state.MainPID, true
}

func (d *DaemonRunner) systemdConfirmSnapshot() daemonConfirmSnapshot {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, active, err := d.systemdRefreshLocked(context.Background())
	if err == nil && active {
		return daemonConfirmSnapshot{Instance: d.instance, Running: true}
	}
	if d.systemdExternalRunningFor(d.contextMode, d.contextTarget) {
		return daemonConfirmSnapshot{Running: true}
	}
	return daemonConfirmSnapshot{}
}

func (d *DaemonRunner) systemdLivenessView() DaemonStatusView {
	d.mu.Lock()
	state, active, err := d.systemdRefreshLocked(context.Background())
	intentionalStop := d.intentionalStop
	lastExit := d.lastExit
	lastStarted := d.lastStarted
	var lastFailure *FailureInfo
	if d.lastFailure != nil {
		copied := *d.lastFailure
		lastFailure = &copied
	}
	d.mu.Unlock()
	view := DaemonStatusView{
		LastExit:  lastExit,
		StartedAt: lastStarted,
		QueriedAt: d.cfg.Now().UTC().Format(time.RFC3339Nano),
		Failure:   lastFailure,
	}
	if err == nil && active {
		view.Running = true
		view.Owned = true
		view.State = "running"
		view.Label = "运行中"
		view.Detail = fmt.Sprintf("由 systemd 单元 %s 托管（MainPID %d）", d.systemdUnit(), state.MainPID)
		return view
	}
	if d.systemdExternalRunning() {
		view.Running = true
		view.Owned = false
		view.State = "external"
		view.Label = "外部 daemon 运行中"
		view.Detail = "检测到外部 daemon 正在运行；请先在原终端停止后，再由本页托管启动；管理台不会停止或接管它。"
		return view
	}
	view.State = "stopped"
	view.Label = "未运行"
	if err != nil {
		view.Detail = "systemd 单元状态暂不可用。"
	} else if intentionalStop && lastFailure == nil {
		view.Detail = "daemon 已由管理员手动停止。"
	} else if lastExit != "" {
		view.Detail = lastExit
	} else {
		view.Detail = "systemd 单元未运行"
	}
	return view
}
