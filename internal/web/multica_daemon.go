package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
)

// DaemonStatusView contains only child liveness and sanitized summary fields.
// Raw CLI output and raw errors are never stored or displayed.
type DaemonStatusView struct {
	Running       bool         `json:"running"`
	Owned         bool         `json:"owned"`
	State         string       `json:"state"`
	Label         string       `json:"label"`
	Detail        string       `json:"detail,omitempty"`
	LastExit      string       `json:"last_exit,omitempty"`
	Version       string       `json:"version,omitempty"`
	Device        string       `json:"device,omitempty"`
	DeviceID      string       `json:"device_id,omitempty"`
	StatusSummary string       `json:"status_summary,omitempty"`
	Workspaces    int          `json:"workspaces,omitempty"`
	StartedAt     string       `json:"started_at,omitempty"`
	QueriedAt     string       `json:"queried_at,omitempty"`
	Failure       *FailureInfo `json:"failure,omitempty"`
}

var (
	// ErrDaemonStopTimeout means the daemon main process did not exit before
	// the stop deadline; the stop is unconfirmed.
	ErrDaemonStopTimeout = errors.New("daemon 主进程未在截止时间内退出")
	// ErrDaemonGroupUnconfirmed means the daemon main process exited but its
	// process group cleanup was not confirmed before the deadline.
	ErrDaemonGroupUnconfirmed = errors.New("daemon 主进程已退出，但进程组清理未确认")
)

// DaemonRunner owns at most one daemon child started by this Go process.
type DaemonRunner struct {
	cfg             Config
	mu              sync.Mutex
	cmd             *exec.Cmd
	pid             int
	done            chan struct{}
	exited          chan struct{}
	startedAt       time.Time
	intentionalStop bool
	lastExit        string
	lastStarted     string
	startedFor      string
	lastFailure     *FailureInfo
	pendingErr      error
	cleanupErr      error
	stopDeadline    time.Time
	contextMode     string
	contextTarget   CredentialTarget
	instance        uint64
	// deviceName is the effective Web-managed device name; startedDeviceName
	// records what the current daemon generation was launched with so status
	// output remains readable until a restart applies a pending change.
	deviceName        atomic.Value
	startedDeviceName atomic.Value
	// cleanupGroupOverride is a test seam for injecting process-group cleanup
	// failures. It is nil in production.
	cleanupGroupOverride func(pid int, deadline time.Time) error
	groupMarker          string
	groupOps             processGroupOps
	groupLifecycle       *processGroupLifecycle
	beforeStart          func()
	afterExit            func()
}

func NewDaemonRunner(cfg Config) *DaemonRunner {
	defaults := cfg.withDefaults()
	runner := &DaemonRunner{cfg: defaults}
	runner.deviceName.Store(defaults.DeviceName)
	return runner
}

// SetDeviceName updates the device name passed to subsequent daemon starts
// and accepted from daemon status output.
func (d *DaemonRunner) SetDeviceName(name string) {
	if trimmed := strings.TrimSpace(name); trimmed != "" {
		d.deviceName.Store(trimmed)
	}
}

func (d *DaemonRunner) currentDeviceName() string {
	if value, ok := d.deviceName.Load().(string); ok && value != "" {
		return value
	}
	return d.cfg.DeviceName
}

func (d *DaemonRunner) markStartedDeviceName(name string) {
	if name != "" {
		d.startedDeviceName.Store(name)
	}
}

func (d *DaemonRunner) deviceNameMatches(candidate string) bool {
	if candidate == "" {
		return false
	}
	if candidate == d.currentDeviceName() {
		return true
	}
	started, _ := d.startedDeviceName.Load().(string)
	return started != "" && candidate == started
}

// groupCleanupFunc returns the cleanup function bound to the current retained
// generation identity. Callers hold d.mu.
func (d *DaemonRunner) groupCleanupFunc() func(int, time.Time) error {
	if d.cleanupGroupOverride != nil {
		return d.cleanupGroupOverride
	}
	ops := d.groupOps.withDefaults()
	marker := d.groupMarker
	return func(pid int, deadline time.Time) error {
		return cleanupProcessGroup(processGroupIdentity{pid: pid, marker: marker}, deadline, ops)
	}
}

func (d *DaemonRunner) commandPath() (string, error) {
	return multicaCLIPath(d.cfg)
}

func (d *DaemonRunner) daemonArgs(deviceName string) []string {
	return []string{
		"--profile", NormalizeRuntimeProfile(d.cfg.Profile),
		"daemon", "start", "--foreground", "--no-auto-update",
		"--workspaces-root", d.cfg.WorkspacesRoot,
		"--device-name", deviceName,
	}
}

// daemonEnvironment keeps the inherited container environment for inherited
// mode. In takeover mode it removes inherited Multica credential variables and
// explicitly forces MULTICA_SERVER_URL to the effective target. A Web-applied
// PAT is never present in any environment.
func daemonEnvironment(cfg Config, mode string, target CredentialTarget) []string {
	env := cfg.Environ()
	if env == nil {
		env = os.Environ()
	}
	// The long-running daemon child must never receive CLI debug output;
	// short-lived daemon status queries add MULTICA_DEBUG=1 explicitly. Raw
	// Magpie key/address variables are also stripped: task tools receive the
	// current key only through the image wrappers and the restricted broker,
	// so disabled/decryption-failure/takeover modes cannot fall back to the
	// Compose environment or leak it to direct subprocesses.
	env = filterEnvironment(env, map[string]bool{
		"MULTICA_DEBUG":       true,
		"MAGPIE_API_KEY":      true,
		"MAGPIE_BASE_URL":     true,
		"MULTICA_CODEX_PATH":  true,
		"MULTICA_DSH_PATH":    true,
		"MULTICA_CLAUDE_PATH": true,
		"MULTICA_WARM_POOL":   true,
		MagpieKeySocketEnv:    true,
	})
	if mode == ConnectionModeTakeover || mode == ConnectionModeDisabled {
		env = filterEnvironment(env, map[string]bool{
			"MULTICA_TOKEN":        true,
			"MULTICA_TOKEN_FILE":   true,
			"MULTICA_SERVER_URL":   true,
			"MULTICA_WORKSPACE_ID": true,
		})
	}
	if mode == ConnectionModeTakeover && validTargetScheme(target.Scheme) {
		env = append(env, "MULTICA_SERVER_URL="+target.String())
	}
	env = append(env,
		"MULTICA_WARM_POOL=0",
		"MULTICA_CODEX_PATH="+codexWrapperPath(cfg),
		"MULTICA_DSH_PATH="+dshWrapperPath(cfg),
		MagpieKeySocketEnv+"="+magpieKeySocketPath(cfg),
	)
	// Every daemon started by Web, systemd or the child runner gets the same
	// managed Harness PATH and, when available, the managed Claude launcher.
	return withHarnessEnvironment(cfg, env)
}

func (d *DaemonRunner) SetContext(mode string, target CredentialTarget) {
	d.mu.Lock()
	d.contextMode = mode
	d.contextTarget = target
	d.mu.Unlock()
}

func (d *DaemonRunner) Identity() (uint64, bool) {
	if d.systemd() {
		return d.systemdIdentity()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cmd == nil {
		return 0, false
	}
	select {
	case <-d.done:
		return 0, false
	default:
		return d.instance, true
	}
}

func (d *DaemonRunner) Instance() uint64 {
	instance, _ := d.Identity()
	return instance
}

// PID reports the live managed daemon main-process PID. The key broker uses
// it to prove the wrapper caller is a descendant of the daemon it owns.
func (d *DaemonRunner) PID() (int, bool) {
	if d.systemd() {
		return d.systemdPID()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cmd == nil || d.pid <= 0 || d.done == nil {
		return 0, false
	}
	select {
	case <-d.done:
		return 0, false
	default:
		return d.pid, true
	}
}

type daemonConfirmSnapshot struct {
	Instance         uint64
	Running          bool
	Retained         bool
	RetainedInstance uint64
}

// confirmSnapshot reports running/retained state and the retained generation
// number under one lock, so a preview context cannot mix two generations.
func (d *DaemonRunner) confirmSnapshot() daemonConfirmSnapshot {
	if d.systemd() {
		return d.systemdConfirmSnapshot()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cmd == nil || d.done == nil {
		return daemonConfirmSnapshot{}
	}
	select {
	case <-d.done:
		if d.cleanupErr != nil {
			return daemonConfirmSnapshot{Retained: true, RetainedInstance: d.instance}
		}
		return daemonConfirmSnapshot{}
	default:
		return daemonConfirmSnapshot{Instance: d.instance, Running: true}
	}
}

func (d *DaemonRunner) Start(mode string, target CredentialTarget, startedFor string) error {
	if d.systemd() {
		return d.systemdStart(mode, target, startedFor)
	}
	d.mu.Lock()
	d.intentionalStop = false
	if d.cmd != nil {
		select {
		case <-d.done:
			if d.cleanupErr != nil {
				cleanupFn := d.groupCleanupFunc()
				retryErr := cleanupFn(d.pid, time.Now().Add(500*time.Millisecond))
				if retryErr != nil {
					if !errors.Is(retryErr, ErrDaemonGroupUnconfirmed) {
						retryErr = fmt.Errorf("%w: %v", ErrDaemonGroupUnconfirmed, retryErr)
					}
					d.cleanupErr = retryErr
					d.lastExit = "上一代 daemon 进程组清理未完成，不能启动新的 daemon。"
					failure := failureForClass(FailureUnknown)
					failure.Reason = d.lastExit
					failure.NextStep = "请检查残留 daemon 进程，等待进程组清理完成后重试。"
					d.lastFailure = &failure
					d.mu.Unlock()
					return fmt.Errorf("上一代 daemon 进程组尚未完成清理，拒绝启动新的 daemon: %w", ErrDaemonGroupUnconfirmed)
				}
			}
			oldLifecycle := d.groupLifecycle
			d.groupLifecycle = nil
			oldLifecycle.releaseIdentity()
			removeDaemonGroupIdentity(d.groupMarker)
			d.cmd = nil
			d.pid = 0
			d.done = nil
			d.exited = nil
			d.cleanupErr = nil
			d.startedFor = ""
			d.groupMarker = ""
			d.stopDeadline = time.Time{}
		default:
			d.mu.Unlock()
			return errors.New("daemon 已在运行。")
		}
	}
	if mode == ConnectionModeDisabled {
		d.mu.Unlock()
		return errors.New("Multica 已停用，不能启动 daemon。")
	}
	if d.beforeStart != nil {
		d.beforeStart()
	}
	path, err := d.commandPath()
	if err != nil {
		failure := failureForClass(FailureCLI)
		failure.Reason = "Multica CLI 缺失，无法启动 daemon。"
		failure.NextStep = "请检查容器内的 Multica CLI 后重试。"
		d.lastExit = failure.Reason
		d.lastFailure = &failure
		d.pendingErr = errors.New(failure.Reason)
		err := d.pendingErr
		d.mu.Unlock()
		return err
	}
	d.contextMode = mode
	d.contextTarget = target
	deviceName := d.currentDeviceName()
	cmd := exec.Command(path, d.daemonArgs(deviceName)...)
	cmd.Env = daemonEnvironment(d.cfg, mode, target)
	groupMarker, identityFile := createDaemonGroupIdentity()
	if identityFile != nil {
		cmd.ExtraFiles = []*os.File{identityFile}
	}
	// Direct, unbuffered passthrough to the container streams; output is never
	// parsed, persisted or included in errors.
	cmd.Stdout = d.cfg.Stdout
	cmd.Stderr = d.cfg.Stderr
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// If the daemon main process exits while a grandchild still holds the
	// inherited output pipes, Wait must not block on pipe EOF: cleanup of the
	// whole process group has to happen before exit is recorded or a restart
	// is allowed.
	cmd.WaitDelay = 150 * time.Millisecond
	err = cmd.Start()
	if identityFile != nil {
		_ = identityFile.Close()
	}
	if err != nil {
		removeDaemonGroupIdentity(groupMarker)
		d.lastExit = "daemon 启动失败；请检查 CLI 后重试。"
		failure := failureForClass(FailureCLI)
		failure.Reason = "daemon 启动失败，CLI 可能缺失或不可执行。"
		failure.NextStep = "请检查 CLI 后单独重试启动 daemon。"
		d.lastFailure = &failure
		d.pendingErr = errors.New("daemon 启动失败，请重试。")
		err := d.pendingErr
		d.mu.Unlock()
		return err
	}
	done := make(chan struct{})
	exited := make(chan struct{})
	pid := cmd.Process.Pid
	ops := d.groupOps.withDefaults()
	mainIdentity, identityErr := ops.openIdentity(pid)
	identityHeld := identityErr == nil && mainIdentity.pid == pid && mainIdentity.handle >= 0
	lifecycle := newProcessGroupLifecycle(ops, mainIdentity, identityHeld, exited, d.groupOps.closeIdentity != nil)
	d.groupMarker = groupMarker
	d.cmd = cmd
	d.pid = pid
	d.done = done
	d.exited = exited
	d.groupLifecycle = lifecycle
	d.startedAt = d.cfg.Now()
	d.lastStarted = d.startedAt.UTC().Format(time.RFC3339Nano)
	d.intentionalStop = false
	d.pendingErr = nil
	d.lastExit = ""
	d.lastFailure = nil
	d.startedFor = startedFor
	d.markStartedDeviceName(deviceName)
	d.cleanupErr = nil
	d.stopDeadline = time.Time{}
	d.instance++
	cleanupFn := d.groupCleanupFunc()
	grace := d.cfg.DaemonStartGrace
	go func(cmd *exec.Cmd, done chan struct{}, exited chan struct{}, pid int, cleanupFn func(int, time.Time) error, lifecycle *processGroupLifecycle) {
		// On platforms with a native fixed identity, awaitNativeExit closes
		// this generation's numeric group-signal window under the lifecycle
		// lock before Wait is called: it records the observed main-process
		// exit, or disables numeric group signals when that wait is
		// unavailable or fails. Wait marks the main process reaped only after
		// it returns. Other platforms have no numeric group-signal path.
		lifecycle.awaitNativeExit()
		err := cmd.Wait()
		lifecycle.markReaped()
		// Signal the start grace window first, then clear the entire process
		// group before recording exit or closing done, so a restart can never
		// overlap a lingering grandchild from the previous daemon generation.
		close(exited)
		d.mu.Lock()
		cleanupDeadline := d.stopDeadline
		d.mu.Unlock()
		cleanupErr := cleanupFn(pid, cleanupDeadline)
		if cleanupErr != nil && !errors.Is(cleanupErr, ErrDaemonGroupUnconfirmed) {
			cleanupErr = fmt.Errorf("%w: %v", ErrDaemonGroupUnconfirmed, cleanupErr)
		}
		d.mu.Lock()
		if d.cmd == cmd {
			d.cleanupErr = cleanupErr
			if cleanupErr != nil {
				// Retain this generation's process group and error. It is not
				// handled: Start must retry cleanup before allowing a new child.
				d.lastExit = "daemon 进程组清理未完成；残留进程组仍需处理。"
				failure := failureForClass(FailureUnknown)
				failure.Reason = d.lastExit
				failure.NextStep = "请检查残留 daemon 进程；清理完成前不会启动新的 daemon。"
				d.lastFailure = &failure
			} else {
				lifecycle.releaseIdentity()
				removeDaemonGroupIdentity(d.groupMarker)
				if !d.intentionalStop {
					if err != nil {
						d.lastExit = "daemon 异常退出；可在管理台单独重试启动。"
					} else {
						d.lastExit = "daemon 已退出；可在管理台单独重试启动。"
					}
					failure := failureForClass(FailureUnknown)
					failure.Reason = d.lastExit
					failure.NextStep = "请在管理台单独重试启动 daemon。"
					d.lastFailure = &failure
				}
				d.cmd = nil
				d.pid = 0
				d.startedFor = ""
				d.groupMarker = ""
				d.exited = nil
				d.groupLifecycle = nil
			}
		} else {
			lifecycle.releaseIdentity()
		}
		d.mu.Unlock()
		if d.afterExit != nil {
			d.afterExit()
		}
		close(done)
	}(cmd, done, exited, pid, cleanupFn, lifecycle)
	d.mu.Unlock()
	if grace > 0 {
		select {
		case <-exited:
			// The child exited within the start grace window. Wait for the
			// cleanup/bookkeeping goroutine so status and process-group state
			// are final before Start returns an error.
			select {
			case <-done:
			case <-time.After(2 * time.Second):
			}
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.pendingErr != nil {
				return d.pendingErr
			}
			if d.lastExit == "" {
				d.lastExit = "daemon 启动后立即退出；请重试。"
			}
			if d.lastFailure == nil {
				failure := failureForClass(FailureUnknown)
				failure.Reason = d.lastExit
				failure.NextStep = "请查看 daemon 状态后单独重试启动。"
				d.lastFailure = &failure
			}
			return errors.New("daemon 启动后立即退出，请重试。")
		case <-time.After(grace):
		}
	}
	return nil
}

func (d *DaemonRunner) Running() bool {
	if d.systemd() {
		return d.systemdRunning()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cmd == nil {
		return false
	}
	select {
	case <-d.done:
		return false
	default:
		return true
	}
}

// RetainedCleanup reports a daemon generation whose main process exited but
// whose process-group cleanup was not confirmed. The PID and cleanup error are
// kept until a bounded recheck succeeds or a new generation is rejected.
func (d *DaemonRunner) RetainedCleanup() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cmd == nil || d.done == nil {
		return false
	}
	select {
	case <-d.done:
		return d.cleanupErr != nil
	default:
		return false
	}
}

// NeedsStop is true for a running daemon or a retained generation awaiting
// process-group cleanup confirmation.
func (d *DaemonRunner) NeedsStop() bool {
	if d.systemd() {
		return d.systemdNeedsStop()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cmd == nil {
		return false
	}
	if d.done == nil {
		return true
	}
	select {
	case <-d.done:
		return d.cleanupErr != nil
	default:
		return true
	}
}

// Stop terminates only the child process started by this runner. It waits for
// the configured grace period and then kills that exact process group.
func (d *DaemonRunner) Stop(grace time.Duration) error {
	if grace <= 0 {
		grace = DefaultDaemonStopGrace
	}
	return d.StopContext(context.Background(), grace)
}

// StopContext is Stop with cancellation support for callers whose own
// request context may be cancelled by service shutdown. A cancelled wait
// returns without claiming the child was cleaned up; the layer performing
// shutdown still owns a bounded StopUntil call.
func (d *DaemonRunner) StopContext(ctx context.Context, grace time.Duration) error {
	if grace <= 0 {
		grace = DefaultDaemonStopGrace
	}
	return d.stopUntil(ctx, time.Now().Add(grace))
}

// StopUntil stops the child within an absolute deadline shared with the rest
// of service shutdown. It reserves time for SIGKILL and process-group cleanup
// inside that same deadline.
func (d *DaemonRunner) StopUntil(deadline time.Time) error {
	return d.stopUntil(context.Background(), deadline)
}

func (d *DaemonRunner) stopUntil(ctx context.Context, deadline time.Time) error {
	if d.systemd() {
		return d.systemdStopUntil(ctx, deadline)
	}
	d.mu.Lock()
	cmd := d.cmd
	done := d.done
	exited := d.exited
	if cmd == nil || cmd.Process == nil {
		d.mu.Unlock()
		return nil
	}
	d.intentionalStop = true
	select {
	case <-done:
		if d.cleanupErr == nil {
			d.mu.Unlock()
			return nil
		}
		pid := d.pid
		if pid <= 0 && cmd.Process != nil {
			pid = cmd.Process.Pid
		}
		retryDeadline := time.Now().Add(500 * time.Millisecond)
		if !deadline.IsZero() && deadline.Before(retryDeadline) {
			retryDeadline = deadline
		}
		cleanupFn := d.groupCleanupFunc()
		retryErr := cleanupFn(pid, retryDeadline)
		if retryErr == nil {
			oldLifecycle := d.groupLifecycle
			d.groupLifecycle = nil
			oldLifecycle.releaseIdentity()
			removeDaemonGroupIdentity(d.groupMarker)
			d.cleanupErr = nil
			d.cmd = nil
			d.pid = 0
			d.done = nil
			d.exited = nil
			d.startedFor = ""
			d.groupMarker = ""
			d.stopDeadline = time.Time{}
			d.lastExit = ""
			d.lastFailure = nil
			d.mu.Unlock()
			return nil
		}
		if !errors.Is(retryErr, ErrDaemonGroupUnconfirmed) {
			retryErr = fmt.Errorf("%w: %v", ErrDaemonGroupUnconfirmed, retryErr)
		}
		d.cleanupErr = retryErr
		d.lastExit = "daemon 进程组清理未完成；残留进程组仍需处理。"
		failure := failureForClass(FailureUnknown)
		failure.Reason = d.lastExit
		failure.NextStep = "请检查残留 daemon 进程；清理完成前不会启动新的 daemon。"
		d.lastFailure = &failure
		d.mu.Unlock()
		return retryErr
	default:
	}
	d.stopDeadline = deadline
	pid := cmd.Process.Pid
	marker := d.groupMarker
	groupOps := d.groupOps.withDefaults()
	lifecycle := d.groupLifecycle
	d.mu.Unlock()
	cleanupErr := func() error {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.cleanupErr
	}
	mainExited := func() bool {
		if exited == nil {
			return false
		}
		select {
		case <-exited:
			return true
		default:
			return false
		}
	}
	mainGone := func() bool {
		return mainExited() || lifecycle.exitedOrReaped()
	}
	waitCleanup := func() error {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			select {
			case <-done:
				return cleanupErr()
			default:
				return ErrDaemonGroupUnconfirmed
			}
		}
		timer := time.NewTimer(remaining)
		defer timer.Stop()
		select {
		case <-done:
			return cleanupErr()
		case <-ctx.Done():
			return errors.New("daemon 停止被取消。")
		case <-timer.C:
			select {
			case <-done:
				return cleanupErr()
			default:
				return ErrDaemonGroupUnconfirmed
			}
		}
	}
	unconfirmed := func() error {
		if mainGone() {
			return ErrDaemonGroupUnconfirmed
		}
		return ErrDaemonStopTimeout
	}
	identity := processGroupIdentity{pid: pid, marker: marker}
	signalGroup := func(sig syscall.Signal) bool {
		if mainGone() {
			return false
		}
		return signalOwnedProcessGroup(identity, sig, groupOps, lifecycle)
	}
	killGroup := func() {
		if mainGone() {
			return
		}
		if !signalGroup(syscall.SIGKILL) && !mainGone() {
			_ = cmd.Process.Signal(syscall.SIGKILL)
		}
	}
	if mainGone() {
		return waitCleanup()
	}
	if !time.Now().Before(deadline) {
		killGroup()
		if mainGone() {
			return ErrDaemonGroupUnconfirmed
		}
		return ErrDaemonStopTimeout
	}
	// The child was started in its own process group (Setpgid). Signal the
	// whole group only while its fixed identity is held and proven, and the
	// main process has not been reaped yet. Without a fixed identity only the
	// main process itself is signalled; members are left to post-reap cleanup.
	if !signalGroup(syscall.SIGTERM) && !mainGone() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
	}
	// Reserve part of the shared deadline for SIGKILL and process-group
	// cleanup; never wait the whole grace window and then overrun it.
	termDeadline := deadline.Add(-500 * time.Millisecond)
	if termDeadline.Before(time.Now()) {
		termDeadline = time.Now()
	}
	termTimer := time.NewTimer(time.Until(termDeadline))
	defer termTimer.Stop()
	select {
	case <-done:
		return cleanupErr()
	case <-ctx.Done():
		return errors.New("daemon 停止被取消。")
	case <-exited:
		return waitCleanup()
	case <-termTimer.C:
	}
	if mainGone() {
		return waitCleanup()
	}
	killGroup()
	if mainGone() {
		return waitCleanup()
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return unconfirmed()
	}
	killTimer := time.NewTimer(remaining)
	defer killTimer.Stop()
	select {
	case <-done:
		return cleanupErr()
	case <-ctx.Done():
		return errors.New("daemon 停止被取消。")
	case <-exited:
		return waitCleanup()
	case <-killTimer.C:
		select {
		case <-done:
			return cleanupErr()
		default:
		}
		return unconfirmed()
	}
}

func sanitizeStatusText(raw string) string {
	raw = strings.TrimSpace(raw)
	var builder strings.Builder
	for _, r := range raw {
		if r == '\n' || r == '\r' || r == '\t' {
			r = ' '
		}
		if unicode.IsControl(r) {
			continue
		}
		builder.WriteRune(r)
	}
	out := strings.TrimSpace(builder.String())
	runes := []rune(out)
	if len(runes) > 80 {
		return string(runes[:80])
	}
	return out
}

// IntentionalStop reports whether the current daemon child was stopped by an
// explicit administrator action rather than exiting unexpectedly.
func (d *DaemonRunner) IntentionalStop() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.intentionalStop
}

// StartedForMismatch compares the credential-derived fingerprint recorded
// when the current daemon child started with the latest one. The fingerprint
// stays in memory on the server and is never serialized to a page or log.
func (d *DaemonRunner) StartedForMismatch(current string) bool {
	d.mu.Lock()
	startedFor := d.startedFor
	d.mu.Unlock()
	return startedFor != "" && current != "" && startedFor != current
}

// LivenessView returns only in-process daemon liveness and sanitized details.
// It never invokes the daemon CLI, so page shells and navigation indicators
// can render cheaply without adding side effects.
func (d *DaemonRunner) LivenessView() DaemonStatusView {
	if d.systemd() {
		return d.systemdLivenessView()
	}
	d.mu.Lock()
	cmd := d.cmd
	done := d.done
	running := cmd != nil
	lastExit := d.lastExit
	intentionalStop := d.intentionalStop
	lastStarted := d.lastStarted
	var lastFailure *FailureInfo
	if d.lastFailure != nil {
		copied := *d.lastFailure
		lastFailure = &copied
	}
	d.mu.Unlock()
	if running && done != nil {
		select {
		case <-done:
			running = false
		default:
		}
	}
	view := DaemonStatusView{
		Running:   running,
		Owned:     running,
		LastExit:  lastExit,
		StartedAt: lastStarted,
		QueriedAt: d.cfg.Now().UTC().Format(time.RFC3339Nano),
		Failure:   lastFailure,
	}
	if running {
		view.State = "running"
		view.Label = "运行中"
		view.Detail = "由当前管理服务启动并持有"
	} else {
		view.State = "stopped"
		view.Label = "未运行"
		if intentionalStop && lastFailure == nil {
			view.Detail = "daemon 已由管理员手动停止。"
		} else if lastExit != "" {
			view.Detail = lastExit
		} else {
			view.Detail = "尚未由当前管理服务启动"
		}
	}
	return view
}

// StatusView returns liveness plus a sanitized `daemon status --output json`
// summary. Only an explicit allowlist of scalar fields is extracted.
func (d *DaemonRunner) StatusView() DaemonStatusView {
	view := d.LivenessView()
	if !view.Running {
		return view
	}
	d.mu.Lock()
	contextMode := d.contextMode
	contextTarget := d.contextTarget
	d.mu.Unlock()
	if contextMode == "" {
		contextMode = ConnectionModeInherited
	}
	summary, ok := d.queryStatus(contextMode, contextTarget)
	if !ok {
		view.StatusSummary = "daemon 状态查询暂不可用"
		return view
	}
	view.Version = summary.Version
	view.Device = summary.Device
	view.DeviceID = summary.DeviceID
	view.Workspaces = summary.Workspaces
	view.StatusSummary = summary.Status
	if view.StatusSummary == "" {
		view.StatusSummary = "daemon 状态已返回"
	}
	return view
}

// normalizeDaemonStatus maps only verified daemon status tokens to a fixed
// output vocabulary. Unknown free text (including leaked markers or bodies)
// is never echoed to the page or logs.
func normalizeDaemonStatus(raw string) string {
	switch strings.TrimSpace(raw) {
	case "running":
		return "running"
	case "stopped", "not_running":
		return "stopped"
	case "unknown_profile":
		return "unknown_profile"
	default:
		return ""
	}
}

type sanitizedDaemonStatus struct {
	Status     string
	Version    string
	Device     string
	DeviceID   string
	Workspaces int
	PID        int
	Agents     []string
}

// parseDaemonAgents accepts the string-array form used by daemon status and
// also object entries that carry a name/provider/id key. Only short,
// identifier-shaped provider names are retained.
func parseDaemonAgents(raw json.RawMessage) []string {
	var entries []json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		return nil
	}
	seen := make(map[string]bool)
	out := make([]string, 0, len(entries))
	add := func(value string) {
		value = strings.ToLower(strings.TrimSpace(value))
		if value == "" || len(value) > 64 || seen[value] {
			return
		}
		for _, r := range value {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
				continue
			}
			return
		}
		seen[value] = true
		out = append(out, value)
	}
	for _, entry := range entries {
		var name string
		if json.Unmarshal(entry, &name) == nil {
			add(name)
			continue
		}
		var object map[string]json.RawMessage
		if json.Unmarshal(entry, &object) != nil {
			continue
		}
		for _, key := range []string{"name", "provider", "agent", "id", "type"} {
			if rawValue, ok := object[key]; ok && json.Unmarshal(rawValue, &name) == nil && strings.TrimSpace(name) != "" {
				add(name)
				break
			}
		}
	}
	return out
}

// sanitizeDeviceID keeps only compact identifier characters from a reported
// device id. Anything else (prose, whitespace, control markers, overlong
// values) is dropped rather than echoed into status views.
func sanitizeDeviceID(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 80 {
		return ""
	}
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '-' || r == '_' || r == '.' || r == ':' || r == '@' {
			continue
		}
		return ""
	}
	return raw
}

func (d *DaemonRunner) queryStatus(mode string, target CredentialTarget) (sanitizedDaemonStatus, bool) {
	path, err := d.commandPath()
	if err != nil {
		return sanitizedDaemonStatus{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), d.cfg.StatusTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--profile", NormalizeRuntimeProfile(d.cfg.Profile), "daemon", "status", "--output", "json")
	cmd.Env = append(daemonEnvironment(d.cfg, mode, target), "MULTICA_DEBUG=1")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = nil
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return sanitizedDaemonStatus{}, false
	}
	exitCode := 0
	if runErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) {
			return sanitizedDaemonStatus{}, false
		}
		exitCode = exitErr.ExitCode()
		if exitCode != 1 {
			return sanitizedDaemonStatus{}, false
		}
	}
	// Exit code 1 is accepted only when the response is the known
	// unknown_profile outcome; every other result must be exit 0. Unknown
	// fields are ignored and never echoed.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(stdout.Bytes(), &fields); err != nil {
		return sanitizedDaemonStatus{}, false
	}
	if fields == nil {
		return sanitizedDaemonStatus{}, false
	}
	result := sanitizedDaemonStatus{}
	if raw, ok := fields["status"]; ok {
		var statusText string
		if json.Unmarshal(raw, &statusText) == nil {
			result.Status = normalizeDaemonStatus(statusText)
		}
	}
	if result.Status == "" {
		if raw, ok := fields["state"]; ok {
			var stateText string
			if json.Unmarshal(raw, &stateText) == nil {
				result.Status = normalizeDaemonStatus(stateText)
			}
		}
	}
	if raw, ok := fields["version"]; ok {
		var versionText string
		if json.Unmarshal(raw, &versionText) == nil {
			result.Version = parseVersion("multica", versionText)
		}
	}
	for _, key := range []string{"device_name", "device"} {
		if raw, ok := fields[key]; ok && result.Device == "" {
			var deviceText string
			if json.Unmarshal(raw, &deviceText) == nil && d.deviceNameMatches(deviceText) {
				result.Device = deviceText
			}
		}
	}
	if raw, ok := fields["device_id"]; ok {
		var deviceID string
		if json.Unmarshal(raw, &deviceID) == nil {
			result.DeviceID = sanitizeDeviceID(deviceID)
		}
	}
	for _, key := range []string{"workspaces"} {
		if raw, ok := fields[key]; ok {
			var list []json.RawMessage
			if err := json.Unmarshal(raw, &list); err == nil {
				result.Workspaces = len(list)
			}
		}
	}
	if raw, ok := fields["workspace_count"]; ok && result.Workspaces == 0 {
		_ = json.Unmarshal(raw, &result.Workspaces)
	}
	if result.Workspaces < 0 || result.Workspaces > 100000 {
		result.Workspaces = 0
	}
	if raw, ok := fields["pid"]; ok {
		var pid int
		if json.Unmarshal(raw, &pid) == nil && pid > 0 && pid <= 1<<30 {
			result.PID = pid
		}
	}
	if raw, ok := fields["agents"]; ok {
		result.Agents = parseDaemonAgents(raw)
	}
	if exitCode == 1 {
		if result.Status != "unknown_profile" {
			return sanitizedDaemonStatus{}, false
		}
	} else if result.Status == "" {
		return sanitizedDaemonStatus{}, false
	}
	return result, true
}
