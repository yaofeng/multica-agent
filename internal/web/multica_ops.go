package web

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

const confirmTokenTTL = 5 * time.Minute

// expiredConfirmTokenRetention keeps expired token tombstones long enough
// that a dialog left open for a long time still reports "expired" on cancel
// rather than a generic cancellation failure.
const expiredConfirmTokenRetention = 24 * time.Hour

var (
	ErrOperationConflict = errors.New("另一个运行写操作正在进行；请稍后重试。")
	ErrConnectionChanged = errors.New("连接已变更，需重新确认。")
)

// ConfirmBinding binds a one-time confirmation token to the session, action,
// payload, server-resolved current mode, state revision and (for daemon
// operations) current daemon instance, retained state and retained generation.
type ConfirmBinding struct {
	SessionID              string
	Action                 string
	Payload                string
	Mode                   string
	Revision               int64
	DaemonInstance         uint64
	DaemonRetained         bool
	DaemonRetainedInstance uint64
}

type ConfirmConsumeResult int

const (
	ConfirmOK ConfirmConsumeResult = iota
	ConfirmInvalid
	ConfirmStale
)

type confirmToken struct {
	binding   ConfirmBinding
	expiresAt time.Time
}

type expiredConfirmToken struct {
	sessionID string
	action    string
	expiresAt time.Time
}

// ConfirmCancelResult classifies a cancellation request so the page can tell
// an already-expired token (a no-op, not an error) from a failed cancellation.
type ConfirmCancelResult int

const (
	// ConfirmCancelFailed means the token is unknown, belongs to another
	// session, or could not be cancelled.
	ConfirmCancelFailed ConfirmCancelResult = iota
	// ConfirmCancelExpired means the token expired before it was used/cancelled.
	ConfirmCancelExpired
	// ConfirmCancelOK means an active token was removed.
	ConfirmCancelOK
)

type ConfirmManager struct {
	mu      sync.Mutex
	now     func() time.Time
	tokens  map[string]confirmToken
	expired map[string]expiredConfirmToken
}

func NewConfirmManager(now func() time.Time) *ConfirmManager {
	if now == nil {
		now = time.Now
	}
	return &ConfirmManager{now: now, tokens: make(map[string]confirmToken), expired: make(map[string]expiredConfirmToken)}
}

func (m *ConfirmManager) Issue(binding ConfirmBinding) (string, error) {
	if binding.SessionID == "" || binding.Action == "" {
		return "", errors.New("session and action required")
	}
	token, err := randomToken()
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.pruneLocked(now)
	m.tokens[token] = confirmToken{binding: binding, expiresAt: now.Add(confirmTokenTTL)}
	return token, nil
}

func (m *ConfirmManager) pruneLocked(now time.Time) {
	for token, record := range m.tokens {
		if !now.Before(record.expiresAt) {
			delete(m.tokens, token)
			m.expired[token] = expiredConfirmToken{sessionID: record.binding.SessionID, action: record.binding.Action, expiresAt: record.expiresAt}
		}
	}
	// Keep expired tombstones so a late cancel can still be classified as
	// expired instead of as a cancel failure. Memory stays bounded because
	// every tombstone is dropped on the next prune after the retention window.
	for token, record := range m.expired {
		if !now.Before(record.expiresAt.Add(expiredConfirmTokenRetention)) {
			delete(m.expired, token)
		}
	}
}

// Consume atomically validates and deletes a one-time confirmation token.
// A stale binding (same session/action/payload but changed mode, revision or
// daemon instance) returns ConfirmStale and deletes the token so the caller
// must reconfirm. Any session/action/payload mismatch is ConfirmInvalid.
func (m *ConfirmManager) Consume(token string, binding ConfirmBinding) ConfirmConsumeResult {
	if token == "" || binding.SessionID == "" {
		return ConfirmInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked(m.now())
	record, ok := m.tokens[token]
	if !ok {
		return ConfirmInvalid
	}
	if record.binding.SessionID != binding.SessionID ||
		record.binding.Action != binding.Action ||
		record.binding.Payload != binding.Payload {
		return ConfirmInvalid
	}
	delete(m.tokens, token)
	if record.binding.Mode != binding.Mode ||
		record.binding.Revision != binding.Revision ||
		record.binding.DaemonInstance != binding.DaemonInstance ||
		record.binding.DaemonRetained != binding.DaemonRetained ||
		record.binding.DaemonRetainedInstance != binding.DaemonRetainedInstance {
		return ConfirmStale
	}
	return ConfirmOK
}

// Peek validates and returns the binding for an active token without
// consuming it. Expired tokens report ConfirmStale; unknown tokens and
// session/action mismatches report ConfirmInvalid.
func (m *ConfirmManager) Peek(token, sessionID, action string) (ConfirmBinding, ConfirmConsumeResult) {
	return m.inspect(token, sessionID, action, false)
}

// Take atomically validates and removes an active token, returning its
// binding so the caller can re-check the bound payload against current state.
func (m *ConfirmManager) Take(token, sessionID, action string) (ConfirmBinding, ConfirmConsumeResult) {
	return m.inspect(token, sessionID, action, true)
}

func (m *ConfirmManager) inspect(token, sessionID, action string, consume bool) (ConfirmBinding, ConfirmConsumeResult) {
	if token == "" || sessionID == "" || action == "" {
		return ConfirmBinding{}, ConfirmInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked(m.now())
	if record, ok := m.tokens[token]; ok {
		if record.binding.SessionID != sessionID || record.binding.Action != action {
			return ConfirmBinding{}, ConfirmInvalid
		}
		if consume {
			delete(m.tokens, token)
		}
		return record.binding, ConfirmOK
	}
	if expired, ok := m.expired[token]; ok {
		if expired.sessionID == sessionID && (expired.action == "" || expired.action == action) {
			return ConfirmBinding{}, ConfirmStale
		}
	}
	return ConfirmBinding{}, ConfirmInvalid
}

func (m *ConfirmManager) Cancel(sessionID, token string) ConfirmCancelResult {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	record, ok := m.tokens[token]
	if !ok {
		m.pruneLocked(now)
		if expired, found := m.expired[token]; found && expired.sessionID == sessionID {
			return ConfirmCancelExpired
		}
		return ConfirmCancelFailed
	}
	if record.binding.SessionID != sessionID {
		return ConfirmCancelFailed
	}
	delete(m.tokens, token)
	if !now.Before(record.expiresAt) {
		m.expired[token] = expiredConfirmToken{sessionID: record.binding.SessionID, action: record.binding.Action, expiresAt: record.expiresAt}
		return ConfirmCancelExpired
	}
	return ConfirmCancelOK
}

func (m *ConfirmManager) DeleteSession(sessionID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for token, record := range m.tokens {
		if record.binding.SessionID == sessionID {
			delete(m.tokens, token)
		}
	}
}

type OperationStep struct {
	Step    int          `json:"step"`
	Tool    string       `json:"tool,omitempty"`
	Name    string       `json:"name"`
	Status  string       `json:"status"`
	Detail  string       `json:"detail,omitempty"`
	Failure *FailureInfo `json:"failure,omitempty"`
	At      string       `json:"at,omitempty"`
}

type Operation struct {
	ID        string               `json:"id"`
	Kind      string               `json:"kind"`
	Status    string               `json:"status"`
	Steps     []OperationStep      `json:"steps"`
	Result    *SyncOperationResult `json:"result,omitempty"`
	CLI       *CLIOperationResult  `json:"cli,omitempty"`
	Message   string               `json:"message,omitempty"`
	CreatedAt string               `json:"created_at"`
	UpdatedAt string               `json:"updated_at"`
	SessionID string               `json:"-"`
}

type OperationManager struct {
	mu           sync.Mutex
	now          func() time.Time
	controller   *RuntimeController
	operations   map[string]*Operation
	loginRunning bool
	cliRunning   bool
	latestLogin  string
	latestSync   map[string]string
	latestCLI    map[string]string
}

func NewOperationManager(controller *RuntimeController) *OperationManager {
	return &OperationManager{
		now:        controller.cfg.Now,
		controller: controller,
		operations: make(map[string]*Operation),
		latestSync: make(map[string]string),
		latestCLI:  make(map[string]string),
	}
}

func cloneOperationSteps(steps []OperationStep) []OperationStep {
	if len(steps) == 0 {
		return []OperationStep{}
	}
	copied := make([]OperationStep, len(steps))
	copy(copied, steps)
	return copied
}

func (m *OperationManager) snapshotOperation(id, sessionID string) (Operation, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	op, ok := m.operations[id]
	if !ok || op.SessionID == "" || op.SessionID != sessionID {
		return Operation{}, false
	}
	copied := *op
	copied.Steps = cloneOperationSteps(op.Steps)
	if op.Result != nil {
		copied.Result = cloneSyncOperationResult(op.Result)
	}
	if op.CLI != nil {
		cliCopy := *op.CLI
		copied.CLI = &cliCopy
	}
	return copied, true
}

// LatestSyncForSession returns the most recent sync operation started by the
// given session so a reloaded page can resume polling or inspect the result.
func (m *OperationManager) LatestSyncForSession(sessionID string) *Operation {
	m.mu.Lock()
	defer m.mu.Unlock()
	if sessionID == "" {
		return nil
	}
	id := m.latestSync[sessionID]
	if id == "" {
		return nil
	}
	op, ok := m.operations[id]
	if !ok {
		return nil
	}
	copied := *op
	copied.Steps = cloneOperationSteps(op.Steps)
	if op.Result != nil {
		copied.Result = cloneSyncOperationResult(op.Result)
	}
	return &copied
}

func (m *OperationManager) updateOperation(id string, fn func(*Operation)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if op, ok := m.operations[id]; ok {
		fn(op)
		op.UpdatedAt = m.now().UTC().Format(time.RFC3339Nano)
	}
}

func (m *OperationManager) LatestLogin() *Operation {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.latestLogin == "" {
		return nil
	}
	op, ok := m.operations[m.latestLogin]
	if !ok {
		return nil
	}
	copied := *op
	copied.Steps = cloneOperationSteps(op.Steps)
	return &copied
}

func (m *OperationManager) ClearResults() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.latestLogin = ""
}

func (m *OperationManager) newOperationLocked(kind, sessionID string) (*Operation, error) {
	id, err := randomToken()
	if err != nil {
		return nil, err
	}
	now := m.now().UTC().Format(time.RFC3339Nano)
	op := &Operation{ID: id, Kind: kind, Status: "running", CreatedAt: now, UpdatedAt: now, SessionID: sessionID}
	m.operations[id] = op
	return op, nil
}

// writeBlockedError reports why this controller cannot start a write: a held
// or failed runtime lock, manual recovery, or shutdown. It never writes or
// mutates state. Persisted pending/recovery records are checked after the
// write mutex is held so online occurrences can switch to manual recovery.
func (c *RuntimeController) writeBlockedError() error {
	if err := c.canOperate(); err != nil {
		return err
	}
	if err := c.cliRecovery(); err != nil {
		return err
	}
	if c.shutting.Load() {
		return errServiceShuttingDown
	}
	return nil
}

func (c *RuntimeController) beginWrite() (func(), error) {
	if err := c.writeBlockedError(); err != nil {
		return nil, err
	}
	if hook := c.beforeWriteLock; hook != nil {
		hook()
	}
	select {
	case c.opMu <- struct{}{}:
	default:
		return nil, ErrOperationConflict
	}
	// Recheck after acquiring the write mutex: a concurrent switch to
	// read-only/recovery or a new pending journal must not slip past the
	// precheck. On failure release the mutex and return the same error.
	if err := c.writeBlockedError(); err != nil {
		<-c.opMu
		return nil, err
	}
	if err := c.blockOnOnlineProfileRecoveryLocked(); err != nil {
		<-c.opMu
		return nil, err
	}
	if err := c.blockOnOnlinePendingLocked(); err != nil {
		<-c.opMu
		return nil, err
	}
	return func() { <-c.opMu }, nil
}

// StartLoginOwned starts the asynchronous three-step login while the caller
// already holds opMu through a successful ConfirmManager.Consume. On success
// the released callback is invoked by the login goroutine after the operation
// becomes terminal; on error the caller still owns the lock.
func (m *OperationManager) StartLoginOwned(sessionID string, interruptDaemon, onlyStep1 bool, release func()) (*Operation, error) {
	c := m.controller
	snapshot, err := c.store.Snapshot()
	if err != nil {
		return nil, errors.New("状态存储只读，无法登录。")
	}
	mode := snapshot.Connections.Multica.Mode
	if mode == "" {
		mode = ConnectionModeInherited
	}
	if mode != ConnectionModeTakeover {
		return nil, errors.New("仅接管模式可从 Web 发起登录。")
	}
	saved := snapshot.Connections.Multica.Saved
	if saved == nil {
		return nil, errors.New("请先保存连接。")
	}
	pat, err := c.store.GetCredential(saved.CredentialField, ServiceMultica, saved.Target, saved.CredentialVersion)
	if err != nil {
		return nil, errors.New("已保存的 PAT 不可用，请重新保存连接。")
	}
	m.mu.Lock()
	if m.loginRunning {
		m.mu.Unlock()
		return nil, errors.New("已有登录操作正在进行，请稍后重试。")
	}
	m.loginRunning = true
	m.mu.Unlock()
	op, err := func() (*Operation, error) {
		m.mu.Lock()
		defer m.mu.Unlock()
		op, err := m.newOperationLocked("login", sessionID)
		if err != nil {
			return nil, err
		}
		if onlyStep1 {
			op.Steps = []OperationStep{{Step: 1, Name: "登录并写入 profile", Status: "pending"}}
		} else {
			op.Steps = []OperationStep{
				{Step: 1, Name: "登录并写入 profile", Status: "pending"},
				{Step: 2, Name: "查询工作区", Status: "pending"},
				{Step: 3, Name: "启动 daemon", Status: "pending"},
			}
		}
		m.latestLogin = op.ID
		return op, nil
	}()
	if err != nil {
		m.mu.Lock()
		m.loginRunning = false
		m.mu.Unlock()
		return nil, err
	}
	copied := *op
	copied.Steps = cloneOperationSteps(op.Steps)
	go m.runLogin(op.ID, saved.Target, string(pat), interruptDaemon, onlyStep1, snapshot.Revision, mode, release)
	return &copied, nil
}

func (m *OperationManager) setStep(opID string, step int, status, detail string, failure *FailureInfo) {
	m.updateOperation(opID, func(op *Operation) {
		for i := range op.Steps {
			if op.Steps[i].Step == step {
				op.Steps[i].Status = status
				op.Steps[i].Detail = detail
				op.Steps[i].Failure = failure
				op.Steps[i].At = m.now().UTC().Format(time.RFC3339Nano)
			}
		}
	})
}

func (m *OperationManager) finishLogin(opID string, status, message string) {
	m.updateOperation(opID, func(op *Operation) {
		op.Status = status
		op.Message = message
	})
	m.mu.Lock()
	m.loginRunning = false
	m.mu.Unlock()
}

func (m *OperationManager) recordLoginFailure(failure *FailureInfo) {
	if failure == nil {
		return
	}
	now := m.now().UTC().Format(time.RFC3339Nano)
	version := int64(0)
	if snapshot, err := m.controller.store.Snapshot(); err == nil {
		if saved := snapshot.Connections.Multica.Saved; saved != nil {
			version = saved.CredentialVersion
		}
	}
	_ = m.controller.store.PutLastLogin(&ResultSummary{At: now, Status: "失败", Detail: failure.Class, CredentialVersion: version})
}

func isConnectionChanged(info *FailureInfo) bool {
	return info != nil && info.Reason == "连接已变更，需重新确认。"
}

func (m *OperationManager) failConflict(opID string, stepCount int) {
	if stepCount < 1 {
		stepCount = 1
	}
	info := connectionChangedFailure()
	for step := 1; step <= stepCount; step++ {
		m.setStep(opID, step, "failed", info.Reason, info)
	}
	m.finishLogin(opID, "conflict", info.Reason)
}

func (m *OperationManager) runLogin(opID string, target CredentialTarget, pat string, interruptDaemon, onlyStep1 bool, expectedRevision int64, expectedMode string, release func()) {
	defer release()
	c := m.controller
	guard := func() error {
		snapshot, err := c.store.Snapshot()
		if err != nil {
			return err
		}
		mode := snapshot.Connections.Multica.Mode
		if mode == "" {
			mode = ConnectionModeInherited
		}
		if snapshot.Revision != expectedRevision || mode != expectedMode {
			return ErrConnectionChanged
		}
		return nil
	}
	refreshRevision := func() {
		if snapshot, err := c.store.Snapshot(); err == nil {
			expectedRevision = snapshot.Revision
		}
	}
	if interruptDaemon && c.daemon.NeedsStop() {
		if err := guard(); err != nil {
			m.failConflict(opID, 3)
			return
		}
		if err := c.stopDaemon(c.rootContext(), c.cfg.DaemonStopGrace); err != nil {
			info := FailureInfo{
				Class:    FailureUnknown,
				Reason:   "中断 daemon 失败，未执行登录，profile 未修改。",
				NextStep: "请确认 daemon 状态后重试。",
			}
			m.setStep(opID, 1, "failed", info.Reason, &info)
			if !onlyStep1 {
				m.setStep(opID, 2, "skipped", "等待步骤 1 成功", nil)
				m.setStep(opID, 3, "skipped", "等待步骤 1 成功", nil)
			}
			m.finishLogin(opID, "failed", info.Reason)
			return
		}
	}
	// Step 1: explicit login always invokes the CLI even when the profile
	// already contains a token.
	m.setStep(opID, 1, "running", "", nil)
	if failure := c.loginStep1(ConnectionModeTakeover, target, pat, guard); failure != nil {
		if !failure.rollbackFailed && !failure.manualRecovery {
			if isConnectionChanged(failure) || errors.Is(guard(), ErrConnectionChanged) {
				m.failConflict(opID, 3)
				return
			}
			m.recordLoginFailure(failure)
		}
		m.setStep(opID, 1, "failed", failure.Reason, failure)
		if !onlyStep1 {
			m.setStep(opID, 2, "skipped", "等待步骤 1 成功", nil)
			m.setStep(opID, 3, "skipped", "等待步骤 1 成功", nil)
		}
		message := "登录未完成；已保留原有 profile 配置。"
		if failure.rollbackFailed {
			message = "登录未完成；profile 未能恢复，已进入人工恢复，请核对 profile。"
		} else if failure.manualRecovery {
			message = "登录未完成并进入人工恢复，请核对 profile 与 profile.recovery 恢复记录。"
		}
		m.finishLogin(opID, "failed", message)
		return
	}
	m.setStep(opID, 1, "success", "登录成功，profile 已更新", nil)
	refreshRevision()
	if onlyStep1 {
		m.finishLogin(opID, "success", "登录步骤已完成。")
		return
	}
	if err := guard(); err != nil {
		m.failConflict(opID, 3)
		return
	}
	// Step 2: workspace query is independently retryable.
	m.setStep(opID, 2, "running", "", nil)
	ws := c.queryAndSelectWorkspacesLocked(true, guard)
	if ws.Failure != nil {
		if isConnectionChanged(ws.Failure) {
			m.failConflict(opID, 3)
			return
		}
		m.setStep(opID, 2, "failed", ws.Failure.Reason, ws.Failure)
	} else if ws.NeedsReselect {
		m.setStep(opID, 2, "needs_reselect", ws.Message, nil)
	} else {
		m.setStep(opID, 2, "success", ws.Message, nil)
	}
	refreshRevision()
	if err := guard(); err != nil {
		m.failConflict(opID, 3)
		return
	}
	// Step 3: start daemon. Step 2 failure does not undo step 1.
	m.setStep(opID, 3, "running", "", nil)
	if c.daemon.Running() {
		// Login was applied without interrupting the old daemon process. The
		// page enters 待重启; restart requires its own confirmation token.
		m.setStep(opID, 3, "needs_restart", "daemon 仍在使用旧登录运行；请确认后重启 daemon。", nil)
		m.finishLogin(opID, "success", "登录已成功；daemon 仍在运行旧登录，进入待重启。")
		return
	}
	if err := guard(); err != nil {
		m.failConflict(opID, 3)
		return
	}
	if err := c.startDaemonOwnedLocked(); err != nil {
		if errors.Is(err, ErrConnectionChanged) || errors.Is(err, ErrRevisionChanged) {
			m.failConflict(opID, 3)
			return
		}
		info := FailureInfo{Class: FailureUnknown, Reason: sanitizeStepText(err.Error()), NextStep: "请检查 daemon 状态后单独重试启动。"}
		if last := c.daemon.StatusView().Failure; last != nil {
			info = *last
		}
		m.setStep(opID, 3, "failed", info.Reason, &info)
		m.finishLogin(opID, "failed", "登录已成功并保留；daemon 启动失败，可单独重试。")
		return
	}
	m.setStep(opID, 3, "success", "daemon 已启动", nil)
	if ws.Failure != nil {
		m.finishLogin(opID, "failed", "登录步骤已成功并保留；工作区查询失败，可单独重试。")
		return
	}
	m.finishLogin(opID, "success", "登录、工作区查询与 daemon 启动已完成。")
}

// startDaemonOwned enforces mode/profile eligibility before starting the
// owned child process.
func (c *RuntimeController) startDaemonOwned() error {
	release, err := c.beginWrite()
	if err != nil {
		return err
	}
	defer release()
	return c.startDaemonOwnedLocked()
}

func (c *RuntimeController) startDaemonOwnedLocked() error {
	if c.shutting.Load() {
		return errServiceShuttingDown
	}
	if err := c.canOperate(); err != nil {
		return errors.New("当前不能启动 daemon：" + runtimeBlockedMessage(err, c.lockErr))
	}
	snapshot, err := c.store.Snapshot()
	if err != nil {
		return errors.New("状态存储只读，无法启动 daemon。")
	}
	mode := snapshot.Connections.Multica.Mode
	if mode == "" {
		mode = ConnectionModeInherited
	}
	if mode == ConnectionModeDisabled {
		return errors.New("Multica 已停用，不能启动 daemon。")
	}
	if c.cfg.NativeMode {
		gate := c.versionGate()
		if !gate.Verified {
			reason := gate.Reason
			if reason == "" {
				reason = "Multica CLI 版本未通过验证。"
			}
			return errors.New("当前 Multica CLI 未通过版本门禁，不能启动 daemon：" + reason)
		}
	}
	profile := NormalizeRuntimeProfile(c.cfg.Profile)
	profileCfg, _ := readProfileConfig(c.cfg.Home, profile)
	var target CredentialTarget
	if mode == ConnectionModeTakeover {
		effective := c.effectiveRecord(snapshot, profileCfg)
		if effective == nil {
			return errors.New("profile 登录与已保存版本不一致，请先完成登录。")
		}
		target = effective.Target
	} else if !profileCfg.HasLogin() {
		return errors.New("profile 尚无可用登录，请先完成启动时登录。")
	}
	c.daemon.SetDeviceName(c.deviceNameForSnapshot(snapshot))
	if err := c.daemon.Start(mode, target, c.loginFingerprint(snapshot, profileCfg, mode)); err != nil {
		return err
	}
	// Shutdown may begin while Start is inside its start-grace window. Once
	// shutdown owns the runtime, this write must not report success; the
	// shutdown path stops the daemon it just started within its reserved
	// budget.
	if c.shutting.Load() {
		return errServiceShuttingDown
	}
	return nil
}

func (c *RuntimeController) restartDaemonOwned() error {
	release, err := c.beginWrite()
	if err != nil {
		return err
	}
	defer release()
	return c.restartDaemonOwnedLocked()
}

func (c *RuntimeController) restartDaemonOwnedLocked() error {
	if err := c.stopDaemonOwnedLocked(); err != nil {
		return err
	}
	return c.startDaemonOwnedLocked()
}

func (c *RuntimeController) stopDaemonOwned() error {
	release, err := c.beginWrite()
	if err != nil {
		return err
	}
	defer release()
	return c.stopDaemonOwnedLocked()
}

func (c *RuntimeController) stopDaemonOwnedLocked() error {
	if c.daemon == nil || !c.daemon.NeedsStop() {
		return nil
	}
	return c.stopDaemon(c.rootContext(), c.cfg.DaemonStopGrace)
}

func (c *RuntimeController) refreshStartupError() string {
	if c.lockErr != nil {
		return runtimeBlockedMessage(nil, c.lockErr)
	}
	if err := c.recoveryErr(); err != nil {
		return runtimeBlockedMessage(err, nil)
	}
	return ""
}

var _ = fmt.Sprintf
var _ = strings.TrimSpace
