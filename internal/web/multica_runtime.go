package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yaofeng/multica-agent/internal/render"
)

var errServiceShuttingDown = errors.New("管理服务正在停止，暂不接受新的运行写操作。")

const (
	MulticaStateNeedLogin   = "need_login"
	MulticaStateRunning     = "running"
	MulticaStateStopped     = "stopped"
	MulticaStateRestart     = "need_restart"
	MulticaStateDaemonError = "daemon_error"
	MulticaStateDisabled    = "disabled"
	MulticaStateRecovery    = "manual_recovery"
)

type MulticaStatusView struct {
	State           string       `json:"state"`
	Label           string       `json:"label"`
	Reason          string       `json:"reason,omitempty"`
	NextStep        string       `json:"next_step,omitempty"`
	LockHeld        bool         `json:"lock_held"`
	LockMessage     string       `json:"lock_message,omitempty"`
	ManualRecovery  bool         `json:"manual_recovery"`
	RecoveryAction  string       `json:"recovery_action,omitempty"`
	Mode            string       `json:"mode"`
	Blocked         bool         `json:"blocked"`
	BlockedReason   string       `json:"blocked_reason,omitempty"`
	DaemonRunning   bool         `json:"daemon_running"`
	VersionVerified bool         `json:"version_verified"`
	Version         string       `json:"version,omitempty"`
	VersionReason   string       `json:"version_reason,omitempty"`
	VersionNote     string       `json:"version_note,omitempty"`
	Failure         *FailureInfo `json:"failure,omitempty"`
}

type MulticaSavedView struct {
	Configured        bool   `json:"configured"`
	Source            string `json:"source"`
	Target            string `json:"target,omitempty"`
	TargetRaw         string `json:"target_raw,omitempty"`
	Profile           string `json:"profile"`
	Credential        string `json:"credential"` // 已配置 / 未配置 only
	CredentialVersion int64  `json:"credential_version,omitempty"`
}

type MulticaEffectiveView struct {
	Active            bool   `json:"active"`
	Source            string `json:"source"`
	SourceKey         string `json:"source_key"`
	Target            string `json:"target,omitempty"`
	Profile           string `json:"profile"`
	Detail            string `json:"detail,omitempty"`
	CredentialVersion int64  `json:"credential_version,omitempty"`
	CredentialID      string `json:"credential_id,omitempty"`
}

type WorkspaceView struct {
	Current              string            `json:"current"`
	Default              string            `json:"default,omitempty"`
	Source               string            `json:"source,omitempty"`
	Available            bool              `json:"available"`
	Options              []WorkspaceOption `json:"options,omitempty"`
	Specified            string            `json:"specified,omitempty"`
	AutoSelected         string            `json:"auto_selected,omitempty"`
	SpecifiedUnavailable bool              `json:"specified_unavailable"`
	Message              string            `json:"message,omitempty"`
	Queried              bool              `json:"queried"`
}

type MulticaPageView struct {
	NativeMode        bool                 `json:"-"`
	Status            MulticaStatusView    `json:"status"`
	Profile           string               `json:"profile"`
	ProfileFixed      bool                 `json:"profile_fixed"`
	Saved             MulticaSavedView     `json:"saved"`
	Effective         MulticaEffectiveView `json:"effective"`
	ServerRoot        string               `json:"server_root,omitempty"`
	Sources           ExternalSources      `json:"sources"`
	SourcesView       map[string]string    `json:"sources_view"`
	DeviceName        string               `json:"device_name,omitempty"`
	Daemon            DaemonStatusView     `json:"daemon"`
	LastLogin         *ResultSummary       `json:"last_login,omitempty"`
	DefaultWorkspace  string               `json:"default_workspace,omitempty"`
	Workspaces        WorkspaceView        `json:"workspaces"`
	Version           VersionGate          `json:"version"`
	CLI               CLIInfoView          `json:"cli"`
	AllowedTargets    []string             `json:"allowed_targets"`
	AllowedTargetsSet bool                 `json:"allowed_targets_set"`
	StateError        string               `json:"state_error,omitempty"`
	DaemonImpact      string               `json:"daemon_impact,omitempty"`
	InheritedNote     string               `json:"inherited_note,omitempty"`
	ProfileCleanup    *ProfileCleanupView  `json:"profile_cleanup,omitempty"`
}

type ProfileCleanupView struct {
	Pending   bool   `json:"pending"`
	Profile   string `json:"profile,omitempty"`
	Message   string `json:"message,omitempty"`
	Retryable bool   `json:"retryable"`
}

type RuntimeController struct {
	cfg       Config
	store     *Store
	lock      *RuntimeLock
	lockErr   error
	mu        sync.Mutex
	opMu      chan struct{}
	ctx       context.Context
	cancel    context.CancelFunc
	shutting  atomic.Bool
	recovery  error
	stateErr  error
	daemon    *DaemonRunner
	ops       *OperationManager
	version   VersionGate
	versionAt time.Time
	// cliRecoveryErr blocks all runtime writes after a CLI switch rollback
	// failed, until an operator restores the backups and restarts the service.
	cliRecoveryErr error

	workspaceMu  sync.Mutex
	workspaces   workspaceState
	shutdownOnce sync.Once
	shutdownDone chan struct{}

	magpieMu                sync.Mutex
	magpieQueryCache        *magpieQueryCache
	magpieModelsCache       *magpieModelsCache
	magpieMCPDirectoryCache *magpieMCPDirectoryCache
	magpieMCPHubCache       *magpieMCPHubCache
	magpieStartup           *MagpieStartupRenderView
	// magpieRenderMu serializes Web startup auto-rendering with Magpie mode
	// change transactions. Mode write handlers acquire opMu first and then this
	// mutex so one mode transaction holds the single write lock for its whole
	// duration while startup rendering never takes opMu.
	magpieRenderMu sync.Mutex

	// reconcileMu guards restart reconciliation memory/active state. Startup
	// and retry reconciliation follow the same opMu -> magpieRenderMu lock order
	// as page sync writes; reconcileMu is never held while waiting on those.
	reconcileMu     sync.Mutex
	reconcileActive bool
	reconcileMemory *SyncReconcileRecord

	keyBrokerMu            sync.Mutex
	keyBroker              *magpieKeyBroker
	magpieKeyPeerIdentity  func(net.Conn) (magpieKeyPeer, bool)
	magpieKeyProcessParent func(int) (int, bool)
	magpieKeyDaemonPID     func() (int, bool)

	// stopDaemonOverride is a test seam for deterministic Stop failure tests;
	// production always uses DaemonRunner.StopContext.
	stopDaemonOverride func(context.Context, time.Duration) error
	// beforeWriteLock is a test seam invoked after the precheck and before
	// opMu acquisition so tests can deterministically cross a read-only switch.
	beforeWriteLock func()
	// profilePublishHook is a test seam invoked at named phases around real
	// profile publish/rollback so tests can simulate a concurrent editor.
	profilePublishHook func(phase, path string)
	// profileRecoveryWriteHook is a test seam invoked after the login's
	// pre-write recovery record check and before it writes profile.recovery.
	profileRecoveryWriteHook func()
	// magpieRenderHook is a test seam replacing render.RunDetailed so the Web
	// startup path can exercise its outer panic guard; production leaves it nil.
	magpieRenderHook func(render.Config) render.RunResult
	// magpieRestoreHook is a test seam invoked after the Magpie restore handler
	// acquires both locks, so tests can verify panic-safe deferred release.
	magpieRestoreHook func()
	// syncFileRename is a test seam replacing render.Config.FileRename for
	// tool sync apply writes so tests can pause or fail a commit at a known
	// point; production leaves it nil.
	syncFileRename func(oldPath, newPath string) error

	harnessStartMu        sync.Mutex
	harnessStartChecked   bool
	harnessContainerFirst bool
}

func newRuntimeController(cfg Config, store *Store, lock *RuntimeLock, lockErr error) *RuntimeController {
	cfg = cfg.withDefaults()
	ctx, cancel := context.WithCancel(context.Background())
	controller := &RuntimeController{
		cfg:          cfg,
		store:        store,
		lock:         lock,
		lockErr:      lockErr,
		daemon:       NewDaemonRunner(cfg),
		opMu:         make(chan struct{}, 1),
		ctx:          ctx,
		cancel:       cancel,
		shutdownDone: make(chan struct{}),
	}
	controller.daemon.beforeStart = controller.ensureMagpieKeyBroker
	controller.daemon.afterExit = controller.stopMagpieKeyBroker
	controller.ops = NewOperationManager(controller)
	return controller
}

func runtimeBlockedMessage(err error, lockErr error) string {
	if errors.Is(lockErr, ErrRuntimeLockBusy) {
		return "另一个入口持有运行锁"
	}
	if errors.Is(err, ErrRuntimeProfileRecovery) {
		return "profile 需要人工核对"
	}
	if errors.Is(err, ErrRuntimeMarkerCorrupt) {
		return "运行标记损坏"
	}
	if errors.Is(err, ErrRuntimeTransitionPending) {
		return "模式切换尚未完成"
	}
	if errors.Is(err, ErrRuntimeStateMismatch) {
		return "运行标记与状态不一致"
	}
	if errors.Is(err, ErrStateUnavailable) || errors.Is(err, ErrStateKey) || errors.Is(err, ErrStateDecrypt) || errors.Is(err, ErrStateCorrupt) {
		return "状态存储只读"
	}
	return ""
}

func (c *RuntimeController) setRecovery(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.recovery = err
}

func (c *RuntimeController) recoveryErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.recovery
}

// preflightBeforeStart reads pending, marker and cleanup state before
// Store.Start records the new startup timestamp and bumps the state revision.
// A pending transaction with a state snapshot is reconciled (forward-filled)
// first for its own service; a pending transaction without a snapshot enters
// manual recovery without advancing the shared revision. Marker profile
// ownership only applies while Multica is takeover or disabled.
func (c *RuntimeController) preflightBeforeStart() error {
	paths := RuntimeContractForHome(c.cfg.Home)
	if _, exists, err := LoadRuntimeProfileRecovery(paths.Recovery); err != nil {
		return err
	} else if exists {
		return ErrRuntimeProfileRecovery
	}
	pending, exists, err := LoadRuntimeModePending(paths.Pending)
	if err != nil {
		return err
	}
	if exists {
		stateExists := false
		if _, statErr := os.Stat(c.cfg.StateFile); statErr == nil {
			stateExists = true
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}
		if !stateExists {
			return fmt.Errorf("%w: pending exists without state snapshot", ErrRuntimeTransitionPending)
		}
		if err := c.reconcilePendingLocked(pending); err != nil {
			return err
		}
	}
	marker, markerExists, err := LoadTakeoverMarker(paths.Marker)
	if err != nil {
		return err
	}
	markerMode := ConnectionModeInherited
	if markerExists {
		markerMode, err = RuntimeServiceMode(marker, markerExists, ServiceMultica)
		if err != nil {
			return err
		}
		if markerMode != ConnectionModeInherited && marker.Profile != NormalizeRuntimeProfile(c.cfg.Profile) {
			return fmt.Errorf("%w: marker profile does not match requested profile", ErrRuntimeStateMismatch)
		}
	}
	if _, statErr := os.Stat(c.cfg.StateFile); errors.Is(statErr, os.ErrNotExist) {
		if markerMode != ConnectionModeInherited {
			return fmt.Errorf("%w: marker mode %s without state snapshot", ErrRuntimeStateMismatch, markerMode)
		}
	} else if statErr != nil {
		return statErr
	} else if snapshot, snapErr := c.store.preflightSnapshot(); snapErr == nil {
		stateMode := snapshot.Connections.Multica.Mode
		if stateMode == "" {
			stateMode = ConnectionModeInherited
		}
		if markerMode != stateMode {
			return fmt.Errorf("%w: marker mode %s state mode %s", ErrRuntimeStateMismatch, markerMode, stateMode)
		}
	}
	if _, _, err := LoadRuntimeProfileCleanup(paths.Cleanup); err != nil {
		return err
	}
	return nil
}

// initializeRuntime reconciles pending transactions and checks marker/state
// agreement. It runs only after the runtime lock is held (or lock acquisition
// failed, in which case the controller stays read-only and reads no marker).
func (c *RuntimeController) initializeRuntime(stateErr error) {
	c.stateErr = stateErr
	if stateErr != nil {
		c.setRecovery(stateErr)
		return
	}
	if c.lockErr != nil {
		if !errors.Is(c.lockErr, ErrRuntimeLockBusy) {
			c.setRecovery(c.lockErr)
		}
		return
	}
	if c.recoveryErr() != nil {
		return
	}
	paths := RuntimeContractForHome(c.cfg.Home)
	if _, exists, err := LoadRuntimeProfileRecovery(paths.Recovery); err != nil {
		c.setRecovery(err)
		return
	} else if exists {
		c.setRecovery(ErrRuntimeProfileRecovery)
		return
	}
	pending, exists, err := LoadRuntimeModePending(paths.Pending)
	if err != nil {
		c.setRecovery(err)
		return
	}
	if exists {
		if err := c.reconcilePendingLocked(pending); err != nil {
			c.setRecovery(err)
			return
		}
	}
	marker, markerExists, err := LoadTakeoverMarker(paths.Marker)
	if err != nil {
		c.setRecovery(err)
		return
	}
	markerMode, err := RuntimeServiceMode(marker, markerExists, ServiceMultica)
	if err != nil {
		c.setRecovery(err)
		return
	}
	// Multica inherited uses the requested profile regardless of the marker's
	// profile (which may have been established for Magpie). Only ownership by
	// Multica takeover/disabled rejects a different requested profile.
	if markerExists && markerMode != ConnectionModeInherited && marker.Profile != NormalizeRuntimeProfile(c.cfg.Profile) {
		c.setRecovery(fmt.Errorf("%w: marker profile does not match fixed profile", ErrRuntimeStateMismatch))
		return
	}
	snapshot, err := c.store.Snapshot()
	if err != nil {
		c.setRecovery(err)
		return
	}
	c.daemon.SetDeviceName(c.deviceNameForSnapshot(snapshot))
	stateMode := snapshot.Connections.Multica.Mode
	if stateMode == "" {
		stateMode = ConnectionModeInherited
	}
	if markerMode != stateMode {
		c.setRecovery(fmt.Errorf("%w: marker mode %s state mode %s", ErrRuntimeStateMismatch, markerMode, stateMode))
		return
	}
	// A committed clear may have left a repeatable profile cleanup record.
	if cleanup, ok, loadErr := LoadRuntimeProfileCleanup(paths.Cleanup); loadErr != nil {
		c.setRecovery(loadErr)
		return
	} else if ok {
		_ = c.runProfileCleanup(cleanup)
	}
}

func serviceConnectionEqual(a, b ServiceConnectionState) bool {
	return a.Mode == b.Mode && connectionRecordEqual(a.Saved, b.Saved) && connectionRecordEqual(a.Effective, b.Effective)
}

func connectionRecordEqual(a, b *ConnectionRecord) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// serviceConnectionBindingEqual compares the fields that bind a confirmed
// workspace selection: mode, target, profile, credential field and credential
// version. RecordedAt is ignored so saving the same target with an empty PAT
// (which only refreshes Saved.RecordedAt) keeps the confirmed workspace.
func serviceConnectionBindingEqual(a, b ServiceConnectionState) bool {
	return a.Mode == b.Mode && connectionRecordBindingEqual(a.Saved, b.Saved) &&
		connectionRecordBindingEqual(a.Effective, b.Effective)
}

func connectionRecordBindingEqual(a, b *ConnectionRecord) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Target == b.Target && a.Profile == b.Profile &&
		a.CredentialField == b.CredentialField && a.CredentialVersion == b.CredentialVersion
}

func stateConnectionForService(state *State, service string) ServiceConnectionState {
	if service == ServiceMultica {
		return state.Connections.Multica
	}
	return state.Connections.Magpie
}

func (c *RuntimeController) applyPendingState(pending RuntimeModePending, expectedRevision int64) error {
	return c.store.UpdateWithKeyIfRevision(expectedRevision, func(_ []byte, state *State) error {
		target := copyServiceConnection(pending.Snapshot)
		if pending.Service == ServiceMultica {
			if !serviceConnectionBindingEqual(state.Connections.Multica, target) || pending.DeleteCredentials {
				state.Runtime.Workspace = nil
				state.Runtime.DefaultWorkspace = ""
			}
			state.Connections.Multica = target
			if pending.DeleteCredentials {
				deleteMulticaPATCredentials(state)
			}
		} else {
			previousMagpie := copyServiceConnection(state.Connections.Magpie)
			state.Connections.Magpie = target
			if pending.DeleteCredentials {
				deleteMagpieKeyCredentials(state)
			}
			reconcileToolBindingsOnConnectionChange(state, previousMagpie, target)
		}
		return nil
	})
}

func pendingCleanupRecord(cleanup *RuntimePendingCleanup) RuntimeProfileCleanup {
	return RuntimeProfileCleanup{
		Version: 1, Service: ServiceMultica, Profile: cleanup.Profile,
		TokenDigest: cleanup.TokenDigest, RequestedAt: cleanup.RequestedAt,
	}
}

func (c *RuntimeController) finishCommittedPending(pending RuntimeModePending) error {
	paths := RuntimeContractForHome(c.cfg.Home)
	if pending.Cleanup != nil {
		record := pendingCleanupRecord(pending.Cleanup)
		if err := WriteRuntimeProfileCleanup(paths.Cleanup, record); err != nil {
			return err
		}
	} else if pending.Service == ServiceMultica {
		// Only a Multica transaction may clear a residual profile cleanup
		// record. Magpie transactions never touch Multica's profile cleanup
		// record; it belongs to an independent service.
		if err := RemoveRuntimeProfileCleanup(paths.Cleanup); err != nil {
			return err
		}
	}
	if err := RemoveRuntimeModePending(paths.Pending); err != nil {
		return err
	}
	if pending.Cleanup != nil {
		// The state commit is already durable. A failed cleanup stays in
		// profile.cleanup and can be retried from the page.
		_ = c.runProfileCleanup(pendingCleanupRecord(pending.Cleanup))
	}
	return nil
}

// pendingRecoveryPlan is the verified decision for one pending transaction.
// It is computed without writing anything; only applyPendingRecoveryPlan may
// touch the marker, state or cleanup files.
type pendingRecoveryPlan struct {
	pending      RuntimeModePending
	snapshot     State
	forward      bool
	marker       TakeoverMarker
	markerExists bool
	writeMarker  bool
}

// validatePendingShapeAndProfile validates the candidate/journal shape and
// profile ownership fields without reading persisted runtime state.
func validatePendingShapeAndProfile(pending RuntimeModePending, profile string) error {
	if err := pending.Validate(); err != nil {
		return err
	}
	if pending.Cleanup != nil && pending.Cleanup.Profile != profile {
		return fmt.Errorf("%w: pending cleanup profile does not match runtime profile", ErrRuntimeMarkerCorrupt)
	}
	for _, record := range []*ConnectionRecord{pending.Snapshot.Saved, pending.Snapshot.Effective} {
		if record != nil && record.Profile != "" && record.Profile != profile {
			return fmt.Errorf("%w: pending snapshot profile does not match runtime profile", ErrRuntimeMarkerCorrupt)
		}
	}
	return nil
}

func pendingBaselineMode(snapshot State, service string) string {
	mode := stateConnectionForService(&snapshot, service).Mode
	if mode == "" {
		return ConnectionModeInherited
	}
	return mode
}

func markerModeMatchesBaselineOrTarget(markerMode, baselineMode, targetMode string) bool {
	return markerMode == baselineMode || markerMode == targetMode
}

// validatePendingCandidateLocked validates a new pending candidate against the
// current state snapshot before any write. Candidate shape, profile, credential
// reference and revision problems are returned as operation errors without
// switching the controller to manual recovery.
func (c *RuntimeController) validatePendingCandidateLocked(pending RuntimeModePending, snapshot State) error {
	profile := NormalizeRuntimeProfile(c.cfg.Profile)
	if err := validatePendingShapeAndProfile(pending, profile); err != nil {
		return err
	}
	for _, record := range []*ConnectionRecord{pending.Snapshot.Saved, pending.Snapshot.Effective} {
		if err := validateConnectionRecord(pending.Service, record, snapshot.Credentials); err != nil {
			return fmt.Errorf("%w: pending snapshot credential unavailable: %v", ErrRuntimeMarkerCorrupt, err)
		}
	}
	if snapshot.Revision != pending.BaselineRevision {
		return fmt.Errorf("%w: pending baseline revision %d does not match state revision %d", ErrRuntimeStateMismatch, pending.BaselineRevision, snapshot.Revision)
	}
	return nil
}

// verifyPendingWriteStateLocked validates persisted runtime state before a new
// pending transaction is written or a credential is sealed. Persisted-state
// failures (corrupt marker or invalid mode, marker profile owned by another
// profile, existing pending, or a marker mode matching neither baseline nor
// target) switch the controller to manual recovery and must be zero-write.
func (c *RuntimeController) verifyPendingWriteStateLocked(snapshot State, service, targetMode string) error {
	paths := RuntimeContractForHome(c.cfg.Home)
	if err := c.blockOnOnlineProfileRecoveryLocked(); err != nil {
		return err
	}
	if err := c.blockOnOnlinePendingLocked(); err != nil {
		return err
	}
	marker, markerExists, err := LoadTakeoverMarker(paths.Marker)
	if err != nil {
		c.setRecovery(err)
		return err
	}
	markerMode, err := RuntimeServiceMode(marker, markerExists, service)
	if err != nil {
		c.setRecovery(err)
		return err
	}
	profile := NormalizeRuntimeProfile(c.cfg.Profile)
	if service == ServiceMultica && markerExists && markerMode != ConnectionModeInherited && marker.Profile != profile {
		err := fmt.Errorf("%w: marker profile does not match requested profile", ErrRuntimeStateMismatch)
		c.setRecovery(err)
		return err
	}
	baselineMode := pendingBaselineMode(snapshot, service)
	if !markerModeMatchesBaselineOrTarget(markerMode, baselineMode, targetMode) {
		err := fmt.Errorf("%w: marker mode %s matches neither baseline %s nor target %s", ErrRuntimeStateMismatch, markerMode, baselineMode, targetMode)
		c.setRecovery(err)
		return err
	}
	return nil
}

// verifyPendingLocked validates a pending transaction against the current
// state and marker before any write. Both startup recovery and online
// forward-fill use this decision function so they cannot diverge. The
// baseline forward rule requires the marker mode to equal either the baseline
// state mode (then rewrite it to the target mode) or the target mode (do not
// rewrite); a third mode requires manual recovery.
func (c *RuntimeController) verifyPendingLocked(pending RuntimeModePending) (pendingRecoveryPlan, error) {
	profile := NormalizeRuntimeProfile(c.cfg.Profile)
	if err := validatePendingShapeAndProfile(pending, profile); err != nil {
		return pendingRecoveryPlan{}, err
	}
	paths := RuntimeContractForHome(c.cfg.Home)
	marker, markerExists, err := LoadTakeoverMarker(paths.Marker)
	if err != nil {
		return pendingRecoveryPlan{}, err
	}
	markerMode, err := RuntimeServiceMode(marker, markerExists, pending.Service)
	if err != nil {
		return pendingRecoveryPlan{}, err
	}
	if pending.Service == ServiceMultica && markerExists && markerMode != ConnectionModeInherited &&
		marker.Profile != profile {
		return pendingRecoveryPlan{}, fmt.Errorf("%w: marker profile does not match requested profile", ErrRuntimeStateMismatch)
	}
	snapshot, err := c.store.Snapshot()
	if err != nil {
		return pendingRecoveryPlan{}, err
	}
	for _, record := range []*ConnectionRecord{pending.Snapshot.Saved, pending.Snapshot.Effective} {
		if err := validateConnectionRecord(pending.Service, record, snapshot.Credentials); err != nil {
			return pendingRecoveryPlan{}, fmt.Errorf("%w: pending snapshot credential unavailable: %v", ErrRuntimeMarkerCorrupt, err)
		}
	}
	switch snapshot.Revision {
	case pending.BaselineRevision:
		baselineMode := pendingBaselineMode(snapshot, pending.Service)
		if !markerModeMatchesBaselineOrTarget(markerMode, baselineMode, pending.Mode) {
			return pendingRecoveryPlan{}, fmt.Errorf("%w: marker mode %s matches neither baseline %s nor target %s", ErrRuntimeStateMismatch, markerMode, baselineMode, pending.Mode)
		}
		return pendingRecoveryPlan{
			pending: pending, snapshot: snapshot, forward: true,
			marker: marker, markerExists: markerExists,
			writeMarker: markerMode != pending.Mode,
		}, nil
	case pending.TargetRevision:
		if markerMode != pending.Mode {
			return pendingRecoveryPlan{}, fmt.Errorf("%w: committed pending marker mode %s does not match target %s", ErrRuntimeStateMismatch, markerMode, pending.Mode)
		}
		current := stateConnectionForService(&snapshot, pending.Service)
		if !serviceConnectionEqual(current, pending.Snapshot) {
			return pendingRecoveryPlan{}, fmt.Errorf("%w: committed pending snapshot does not match state", ErrRuntimeStateMismatch)
		}
		return pendingRecoveryPlan{
			pending: pending, snapshot: snapshot, forward: false,
			marker: marker, markerExists: markerExists,
		}, nil
	default:
		return pendingRecoveryPlan{}, fmt.Errorf("%w: pending revision %d matches neither baseline %d nor target %d", ErrRuntimeStateMismatch, snapshot.Revision, pending.BaselineRevision, pending.TargetRevision)
	}
}

func (c *RuntimeController) applyPendingRecoveryPlan(plan pendingRecoveryPlan) error {
	paths := RuntimeContractForHome(c.cfg.Home)
	if plan.forward {
		if plan.writeMarker {
			if _, err := WriteTakeoverMarkerForService(paths.Marker, plan.marker, plan.markerExists, c.cfg.Profile, plan.pending.Service, plan.pending.Mode); err != nil {
				return err
			}
		}
		if err := c.applyPendingState(plan.pending, plan.pending.BaselineRevision); err != nil {
			return err
		}
	}
	return c.finishCommittedPending(plan.pending)
}

// reconcilePendingLocked applies the version 2 pending transaction after the
// runtime lock is held. It never rolls back: state revision equal to baseline
// is forward-filled to the target snapshot; revision equal to target is
// already committed and only marker/cleanup remainder is finished. The marker
// is only written for a baseline forward-fill whose current marker mode differs
// from the target mode; a committed target only validates the marker.
func (c *RuntimeController) reconcilePendingLocked(pending RuntimeModePending) error {
	plan, err := c.verifyPendingLocked(pending)
	if err != nil {
		c.setRecovery(err)
		return err
	}
	return c.applyPendingRecoveryPlan(plan)
}

// forwardCommitPendingLocked advances an already-written pending transaction
// idempotently through the same verified decision used by startup recovery.
func (c *RuntimeController) forwardCommitPendingLocked(pending RuntimeModePending) error {
	plan, err := c.verifyPendingLocked(pending)
	if err != nil {
		c.setRecovery(err)
		return err
	}
	return c.applyPendingRecoveryPlan(plan)
}

// commitPendingLocked writes pending, verifies it before touching the marker or
// state, commits the target snapshot with an absolute revision guard, and
// removes pending only after the state commit succeeds. Candidate problems and
// state read errors fail zero-write without making the instance read-only;
// persisted-state validation failures enter manual recovery. If an apply step
// fails after pending is durable, it is retried once while the write lock is
// held; a second failure leaves the journal in place and switches this process
// to read-only recovery so no later write can overwrite the pending transaction.
func (c *RuntimeController) commitPendingLocked(pending RuntimeModePending) error {
	snapshot, err := c.store.Snapshot()
	if err != nil {
		return err
	}
	if err := c.validatePendingCandidateLocked(pending, snapshot); err != nil {
		return err
	}
	if err := c.verifyPendingWriteStateLocked(snapshot, pending.Service, pending.Mode); err != nil {
		return err
	}
	paths := RuntimeContractForHome(c.cfg.Home)
	if err := WriteRuntimeModePending(paths.Pending, pending); err != nil {
		return err
	}
	if err := c.forwardCommitPendingLocked(pending); err != nil {
		if c.recoveryErr() != nil {
			return err
		}
		if retryErr := c.forwardCommitPendingLocked(pending); retryErr != nil {
			if c.recoveryErr() != nil {
				return retryErr
			}
			wrapped := fmt.Errorf("%w: %v", ErrRuntimeTransitionPending, retryErr)
			c.setRecovery(wrapped)
			return wrapped
		}
	}
	return nil
}

func (c *RuntimeController) mode() string {
	snapshot, err := c.store.Snapshot()
	if err != nil {
		return ConnectionModeInherited
	}
	if snapshot.Connections.Multica.Mode == "" {
		return ConnectionModeInherited
	}
	return snapshot.Connections.Multica.Mode
}

func (c *RuntimeController) canOperate() error {
	if c.lockErr != nil {
		return c.lockErr
	}
	if err := c.recoveryErr(); err != nil {
		return err
	}
	return nil
}

// SaveConnectionInput is the validated save form.
type SaveConnectionInput struct {
	Target string
	PAT    string
}

type SavePreview struct {
	NormalizedBefore string `json:"normalized_before"`
	NormalizedAfter  string `json:"normalized_after"`
	AddressChanged   bool   `json:"address_changed"`
	RequiresPAT      bool   `json:"requires_pat"`
	TargetValid      bool   `json:"target_valid"`
	Error            string `json:"error,omitempty"`
}

func (c *RuntimeController) previewSave(rawTarget string, state *State) SavePreview {
	after, err := ValidateMulticaTarget(c.cfg, rawTarget)
	preview := SavePreview{}
	if err != nil {
		preview.Error = err.Error()
		return preview
	}
	preview.TargetValid = true
	preview.NormalizedAfter = after.String()
	preview.NormalizedBefore = preview.NormalizedAfter
	preview.AddressChanged = false
	preview.RequiresPAT = true
	if state != nil && state.Connections.Multica.Saved != nil {
		before := state.Connections.Multica.Saved.Target
		preview.NormalizedBefore = before.String()
		preview.AddressChanged = before != after
		preview.RequiresPAT = preview.AddressChanged || state.Connections.Multica.Saved.CredentialField == ""
	}
	return preview
}

// saveConnection validates and atomically stores the connection as takeover.
// It never invokes Multica CLI and never writes the host .env. Credentials are
// sealed into state before the pending transaction is written; the pending
// snapshot references them by immutable field/version.
func (c *RuntimeController) saveConnection(input SaveConnectionInput) error {
	release, err := c.beginWrite()
	if err != nil {
		return err
	}
	defer release()
	return c.saveConnectionLocked(input)
}

func (c *RuntimeController) saveConnectionLocked(input SaveConnectionInput) error {
	if err := c.writeBlockedError(); err != nil {
		return err
	}
	target, err := ValidateMulticaTarget(c.cfg, input.Target)
	if err != nil {
		return err
	}
	patInput := strings.TrimRight(input.PAT, "\r\n")
	snapshot, err := c.store.Snapshot()
	if err != nil {
		return err
	}
	saved := snapshot.Connections.Multica.Saved
	addressChanged := saved != nil && saved.Target != target
	haveSavedCredential := saved != nil && saved.CredentialField != "" && saved.CredentialVersion > 0
	if addressChanged && patInput == "" {
		return errors.New("地址已变化，请重新输入 PAT；旧 PAT 不会发送到新目标。")
	}
	if patInput == "" && !haveSavedCredential {
		return errors.New("请填写 PAT。")
	}
	var newPAT []byte
	if patInput != "" {
		normalized, normErr := normalizePAT(patInput)
		if normErr != nil {
			return normErr
		}
		newPAT = []byte(normalized)
	}
	if err := c.verifyPendingWriteStateLocked(snapshot, ServiceMultica, ConnectionModeTakeover); err != nil {
		return err
	}
	clearResults := saved == nil || saved.Target != target || patInput != ""
	now := c.cfg.Now().UTC().Format(time.RFC3339Nano)
	profile := NormalizeRuntimeProfile(c.cfg.Profile)
	var savedRecord *ConnectionRecord
	if patInput != "" {
		version := nextMulticaPATVersion(&snapshot)
		if err := c.store.PutCredential(ServiceMultica, "pat", target, version, newPAT); err != nil {
			return err
		}
		savedRecord = &ConnectionRecord{
			Target: target, Profile: profile,
			CredentialField: "pat", CredentialVersion: version, RecordedAt: now,
		}
		snapshot, err = c.store.Snapshot()
		if err != nil {
			return err
		}
	} else {
		savedRecord = copyConnectionRecord(saved)
		if savedRecord == nil {
			return errors.New("请填写 PAT。")
		}
		savedRecord.RecordedAt = now
		savedRecord.Profile = profile
	}
	targetConn := copyServiceConnection(snapshot.Connections.Multica)
	targetConn.Mode = ConnectionModeTakeover
	targetConn.Saved = savedRecord
	// Effective is intentionally preserved: the page must keep showing the
	// current effective login (and its credential version) until a new login
	// completes, even when it differs from the newly saved target/PAT.
	baseline := snapshot.Revision
	pending := RuntimeModePending{
		Version: RuntimeModePendingVersion, Service: ServiceMultica,
		BaselineRevision: baseline, TargetRevision: baseline + 1,
		Mode: ConnectionModeTakeover, Snapshot: targetConn,
	}
	if err := c.commitPendingLocked(pending); err != nil {
		return err
	}
	if clearResults {
		if c.ops != nil {
			c.ops.ClearResults()
		}
		c.setWorkspaceState(workspaceState{})
	}
	return nil
}

func nextMulticaPATVersion(state *State) int64 {
	maxVersion := state.CredentialVersionCounter
	if storedMax := maxStoredCredentialVersion(state); storedMax > maxVersion {
		maxVersion = storedMax
	}
	return maxVersion + 1
}

// restoreExternal returns Multica to inherited mode and removes Web-owned
// connection records; the existing profile and external secrets are untouched.
func (c *RuntimeController) restoreExternal() error {
	release, err := c.beginWrite()
	if err != nil {
		return err
	}
	defer release()
	return c.restoreExternalLocked()
}

func (c *RuntimeController) restoreExternalLocked() error {
	snapshot, err := c.store.Snapshot()
	if err != nil {
		return err
	}
	if err := c.verifyPendingWriteStateLocked(snapshot, ServiceMultica, ConnectionModeInherited); err != nil {
		return err
	}
	baseline := snapshot.Revision
	pending := RuntimeModePending{
		Version: RuntimeModePendingVersion, Service: ServiceMultica,
		BaselineRevision: baseline, TargetRevision: baseline + 1,
		Mode:              ConnectionModeInherited,
		Snapshot:          ServiceConnectionState{Mode: ConnectionModeInherited},
		DeleteCredentials: true,
	}
	if err := c.commitPendingLocked(pending); err != nil {
		return err
	}
	c.setWorkspaceState(workspaceState{})
	if c.ops != nil {
		c.ops.ClearResults()
	}
	return nil
}

func deleteMulticaPATCredentials(state *State) {
	for id, envelope := range state.Credentials {
		if envelope.Service == ServiceMultica && envelope.Field == "pat" {
			delete(state.Credentials, id)
		}
	}
}

func deleteMagpieKeyCredentials(state *State) {
	for id, envelope := range state.Credentials {
		if envelope.Service == ServiceMagpie {
			delete(state.Credentials, id)
		}
	}
}

// ClearPreview describes the second confirmation dialog: affected profiles,
// daemon state, whether profile login removal is allowed.
type ClearPreview struct {
	Profiles          []string `json:"profiles"`
	ProfileLogin      bool     `json:"profile_login"`
	ProfileMatchesWeb bool     `json:"profile_matches_web"`
	DaemonRunning     bool     `json:"daemon_running"`
	DaemonImpact      string   `json:"daemon_impact"`
	ExternalCopies    string   `json:"external_copies"`
}

func (c *RuntimeController) clearPreviewForSnapshot(snapshot State, daemonRunning bool) (ClearPreview, error) {
	profileCfg, _ := readProfileConfig(c.cfg.Home, NormalizeRuntimeProfile(c.cfg.Profile))
	preview := ClearPreview{
		Profiles:          []string{NormalizeRuntimeProfile(c.cfg.Profile)},
		ProfileLogin:      profileCfg.HasLogin(),
		ProfileMatchesWeb: c.profileMatchingRecord(snapshot, profileCfg) != nil,
		DaemonRunning:     daemonRunning,
		ExternalCopies:    "其他位置（环境变量、其他文件或主机副本）的凭据不会被本机清除；本地清除不会吊销远端 token。",
	}
	if preview.DaemonRunning {
		preview.DaemonImpact = "daemon 当前正在运行；清除凭据不会自动停止它。"
	} else {
		preview.DaemonImpact = "daemon 当前未运行。"
	}
	return preview, nil
}

func (c *RuntimeController) clearPreview() (ClearPreview, error) {
	snapshot, err := c.store.Snapshot()
	if err != nil {
		return ClearPreview{}, err
	}
	_, running := c.daemon.Identity()
	return c.clearPreviewForSnapshot(snapshot, running)
}

func (c *RuntimeController) connectionRecordMatchesProfile(record *ConnectionRecord, profileCfg ProfileConfig) bool {
	if record == nil || record.CredentialField == "" || record.CredentialVersion <= 0 || !profileCfg.HasLogin() {
		return false
	}
	profileTarget, err := ParseCredentialTarget(profileCfg.ServerURL)
	if err != nil || profileTarget != record.Target {
		return false
	}
	pat, err := c.store.GetCredential(record.CredentialField, ServiceMultica, record.Target, record.CredentialVersion)
	if err != nil {
		return false
	}
	return tokenMatches(profileCfg.Token, string(pat))
}

func (c *RuntimeController) profileRecoveryRecorded() bool {
	_, exists, err := LoadRuntimeProfileRecovery(RuntimeContractForHome(c.cfg.Home).Recovery)
	return exists || err != nil
}

// blockOnOnlineProfileRecoveryLocked rejects writes when a profile.recovery
// record appeared after startup. The caller must hold the runtime write mutex
// so the resulting recovery state is observed consistently by other writers.
func (c *RuntimeController) blockOnOnlineProfileRecoveryLocked() error {
	_, exists, err := LoadRuntimeProfileRecovery(RuntimeContractForHome(c.cfg.Home).Recovery)
	if err != nil {
		c.setRecovery(err)
		return err
	}
	if exists {
		c.setRecovery(ErrRuntimeProfileRecovery)
		return ErrRuntimeProfileRecovery
	}
	return nil
}

// blockOnOnlinePendingLocked rejects writes when a mode.pending journal
// appeared after startup. A valid or corrupt journal switches this process to
// manual recovery without attempting an online forward-fill; the operator must
// inspect and remove it or restart. The caller must hold the write mutex.
func (c *RuntimeController) blockOnOnlinePendingLocked() error {
	_, exists, err := LoadRuntimeModePending(RuntimeContractForHome(c.cfg.Home).Pending)
	if err != nil {
		wrapped := fmt.Errorf("%w: %v", ErrRuntimeTransitionPending, err)
		c.setRecovery(wrapped)
		return wrapped
	}
	if exists {
		c.setRecovery(ErrRuntimeTransitionPending)
		return ErrRuntimeTransitionPending
	}
	return nil
}

// profileMatchingRecord returns the actual Web credential version represented
// by the current profile content: the current Effective record is preferred.
// The Saved fallback covers a crash where the profile was written before
// Effective, but it is only used after a person has verified the profile and
// deleted any profile.recovery record; while a record exists (including an
// in-flight publish or crash), Saved is not treated as matching.
func (c *RuntimeController) profileMatchingRecord(snapshot State, profileCfg ProfileConfig) *ConnectionRecord {
	if c.connectionRecordMatchesProfile(snapshot.Connections.Multica.Effective, profileCfg) {
		return copyConnectionRecord(snapshot.Connections.Multica.Effective)
	}
	if c.profileRecoveryRecorded() {
		return nil
	}
	if c.connectionRecordMatchesProfile(snapshot.Connections.Multica.Saved, profileCfg) {
		return copyConnectionRecord(snapshot.Connections.Multica.Saved)
	}
	return nil
}

// effectiveRecord derives the effective login from the actual profile content,
// checked in memory against stored immutable credential versions and targets.
// The explicit Effective record is preferred; if a crash wrote the profile but
// not Effective, a profile matching Saved is recognized as already effective
// after a person has verified the profile and deleted profile.recovery.
func (c *RuntimeController) effectiveRecord(snapshot State, profileCfg ProfileConfig) *ConnectionRecord {
	if snapshot.Connections.Multica.Mode != ConnectionModeTakeover {
		return nil
	}
	if c.connectionRecordMatchesProfile(snapshot.Connections.Multica.Effective, profileCfg) {
		return copyConnectionRecord(snapshot.Connections.Multica.Effective)
	}
	// Any profile.recovery record (pre-publish, rollback failure or an
	// undeleted residue) blocks the Saved fallback until a person verifies the
	// profile and deletes the record.
	if c.profileRecoveryRecorded() {
		return nil
	}
	if c.connectionRecordMatchesProfile(snapshot.Connections.Multica.Saved, profileCfg) {
		return copyConnectionRecord(snapshot.Connections.Multica.Saved)
	}
	return nil
}

func (c *RuntimeController) profileLoginMatchesEffective(snapshot State, profileCfg ProfileConfig) bool {
	return c.effectiveRecord(snapshot, profileCfg) != nil
}

// clearCredentials disables Multica. Optionally removes the profile login only
// when it still matches the Web-applied saved PAT and target. It never stops a
// running daemon and never revokes remote tokens. The profile cleanup happens
// after the durable state commit and is repeatable via profile.cleanup.
func (c *RuntimeController) clearCredentials(removeProfileLogin bool) error {
	release, err := c.beginWrite()
	if err != nil {
		return err
	}
	defer release()
	return c.clearCredentialsLocked(removeProfileLogin)
}

func profileCleanupDigest(token string, target CredentialTarget) string {
	sum := sha256.Sum256([]byte(token + "|" + target.String()))
	return hex.EncodeToString(sum[:])
}

func (c *RuntimeController) clearCredentialsLocked(removeProfileLogin bool) error {
	snapshot, err := c.store.Snapshot()
	if err != nil {
		return err
	}
	profile := NormalizeRuntimeProfile(c.cfg.Profile)
	profileCfg, _ := readProfileConfig(c.cfg.Home, profile)
	var cleanup *RuntimePendingCleanup
	if removeProfileLogin {
		record := c.profileMatchingRecord(snapshot, profileCfg)
		if record == nil {
			return errors.New("profile 登录与 Web 下发或当前生效版本不一致，未删除 profile 登录。")
		}
		pat, credErr := c.store.GetCredential(record.CredentialField, ServiceMultica, record.Target, record.CredentialVersion)
		if credErr != nil {
			return errors.New("无法核对 Web 下发或当前生效版本，未执行清除。")
		}
		cleanup = &RuntimePendingCleanup{
			Profile: profile, TokenDigest: profileCleanupDigest(string(pat), record.Target),
			RequestedAt: c.cfg.Now().UTC().Format(time.RFC3339Nano),
		}
	}
	mode := snapshot.Connections.Multica.Mode
	if mode == "" {
		mode = ConnectionModeInherited
	}
	baseline := snapshot.Revision
	pending := RuntimeModePending{
		Version: RuntimeModePendingVersion, Service: ServiceMultica,
		BaselineRevision: baseline, TargetRevision: baseline + 1,
		Mode:              ConnectionModeDisabled,
		Snapshot:          ServiceConnectionState{Mode: ConnectionModeDisabled},
		DeleteCredentials: true, Cleanup: cleanup,
	}
	if err := c.commitPendingLocked(pending); err != nil {
		return err
	}
	c.setWorkspaceState(workspaceState{})
	if c.ops != nil {
		c.ops.ClearResults()
	}
	return nil
}

func (c *RuntimeController) runProfileCleanup(record RuntimeProfileCleanup) error {
	if _, err := profileConfigPath(c.cfg.Home, record.Profile); err != nil {
		return err
	}
	profileCfg, err := readProfileConfig(c.cfg.Home, record.Profile)
	if err != nil {
		return err
	}
	if !profileCfg.Exists || !profileCfg.HasLogin() {
		return RemoveRuntimeProfileCleanup(RuntimeContractForHome(c.cfg.Home).Cleanup)
	}
	target, parseErr := ParseCredentialTarget(profileCfg.ServerURL)
	if parseErr != nil || profileCleanupDigest(profileCfg.Token, target) != record.TokenDigest {
		return errors.New("profile 登录已变化，与 Web 下发版本不一致，未删除 profile 登录；可人工核对后重试。")
	}
	// Derive the cleaned bytes and publish them from the exact raw bytes that
	// were just verified against the digest, so a concurrent edit cannot be
	// overwritten after verification. Compare the real profile against those
	// digest-verified bytes immediately before rename.
	updated, err := removeProfileLoginFieldsRaw(profileCfg.RawBytes)
	if err != nil {
		return err
	}
	if c.profilePublishHook != nil {
		c.profilePublishHook("cleanup_before_publish", profileCfg.Path)
	}
	verified := profileFileSnapshot{exists: true, raw: profileCfg.RawBytes, mode: profileCfg.Mode}
	if err := writePrivateFileAtomicModeChecked(profileCfg.Path, updated, profileCfg.Mode, func() error {
		return profileMatchesSnapshot(profileCfg.Path, verified)
	}); err != nil {
		if errors.Is(err, errProfileModifiedDuringOperation) {
			return fmt.Errorf("%s：%w，未删除 profile 登录。", FailureWriteVerification, errProfileModifiedDuringOperation)
		}
		return err
	}
	after, afterErr := readProfileConfig(c.cfg.Home, record.Profile)
	if afterErr != nil || !after.Exists || after.HasLogin() || !bytes.Equal(after.RawBytes, updated) {
		return fmt.Errorf("%s：profile 登录清理回读核对未完成，请重试。", FailureWriteVerification)
	}
	return RemoveRuntimeProfileCleanup(RuntimeContractForHome(c.cfg.Home).Cleanup)
}

func (c *RuntimeController) retryProfileCleanup() error {
	release, err := c.beginWrite()
	if err != nil {
		return err
	}
	defer release()
	paths := RuntimeContractForHome(c.cfg.Home)
	record, ok, err := LoadRuntimeProfileCleanup(paths.Cleanup)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	return c.runProfileCleanup(record)
}

// removeProfileLoginFieldsRaw removes only the two CLI login fields, keeping
// user-owned fields such as name/email/theme and the file permissions intact.
func removeProfileLoginFieldsRaw(raw []byte) ([]byte, error) {
	fields, err := parseJSONObject(raw)
	if err != nil {
		return nil, errors.New("profile config is invalid")
	}
	delete(fields, "token")
	delete(fields, "server_url")
	return marshalJSONObject(fields)
}

// pageView computes the five-state status and all card data. No CLI is run and
// no secret or PAT value is ever placed in the result.
func (c *RuntimeController) pageView() MulticaPageView { return c.buildPageView(true) }

func (c *RuntimeController) buildPageView(probeVersion bool) MulticaPageView {
	return c.buildPageViewWithOptions(probeVersion, true)
}

// buildPageViewWithOptions lets page shells and the overview skip the daemon
// status CLI probe while keeping the exact same state classification.
func (c *RuntimeController) buildPageViewWithOptions(probeVersion, probeDaemon bool) MulticaPageView {
	cfg := c.cfg
	profile := NormalizeRuntimeProfile(cfg.Profile)
	view := MulticaPageView{NativeMode: cfg.NativeMode, Profile: profile, ProfileFixed: true}
	view.AllowedTargets = append([]string(nil), cfg.AllowedTargets...)
	view.AllowedTargetsSet = len(cfg.AllowedTargets) > 0
	if probeVersion {
		view.Version = c.versionGate()
	} else {
		c.mu.Lock()
		view.Version = c.version
		c.mu.Unlock()
		if view.Version.Note == "" {
			view.Version.Note = VerifiedMulticaCLIVersionsNote
		}
		if view.Version.Version == "" && view.Version.Reason == "" {
			view.Version.Reason = "登录入口版本核对未在概览页执行。"
		}
	}
	view.Status.VersionVerified = view.Version.Verified
	view.Status.Version = view.Version.Version
	view.Status.VersionReason = view.Version.Reason
	view.Status.VersionNote = view.Version.Note
	profileCfg, _ := readProfileConfig(cfg.Home, profile)
	view.Sources = collectExternalSources(cfg, profileCfg)
	view.SourcesView = map[string]string{
		"profile_login":     maskStatus(view.Sources.ProfileLogin),
		"env_token":         maskStatus(view.Sources.EnvToken),
		"secret_file":       maskStatus(view.Sources.SecretFile),
		"secret_file_label": sourceLabelFor(cfg, "secret_file"),
	}
	view.Saved = MulticaSavedView{
		Profile: profile, Source: "无", Credential: "未配置",
	}
	view.Effective = MulticaEffectiveView{Profile: profile, Source: "无", SourceKey: "none"}
	if err := c.lockErr; err != nil {
		if errors.Is(err, ErrRuntimeLockBusy) {
			view.Status.LockHeld = true
			view.Status.LockMessage = "另一个入口持有运行锁；当前页面只读，不会登录、不会启动 daemon。请等待另一个入口结束后重启服务。"
			view.Status.Blocked = true
			view.Status.BlockedReason = "另一个入口持有运行锁"
		} else {
			view.Status.Blocked = true
			view.Status.BlockedReason = "运行锁不可用"
			view.Status.ManualRecovery = true
			view.Status.RecoveryAction = "请检查 ~/.multica/web-runtime/runtime.lock 的权限与类型后重启服务。"
		}
	}
	if err := c.recoveryErr(); err != nil {
		message := runtimeBlockedMessage(err, nil)
		if message == "" {
			message = "运行状态需要人工恢复"
		}
		view.Status.Blocked = true
		view.Status.BlockedReason = message
		view.Status.ManualRecovery = true
		action := "请修复运行标记/状态存储，或恢复备份后重启服务。"
		if errors.Is(err, ErrRuntimeProfileRecovery) {
			action = fmt.Sprintf("%s。请同时核对 ~/.multica/profiles/%s/config.json 的内容与权限；恢复记录路径：~/.multica/web-runtime/profile.recovery。", profileRecoveryConditionalHint, profile)
		}
		view.Status.RecoveryAction = action
	}
	var snapshot State
	var snapErr error
	if c.stateErr != nil {
		snapErr = c.stateErr
	} else {
		snapshot, snapErr = c.store.Snapshot()
	}
	if snapErr != nil {
		deviceName := strings.TrimSpace(cfg.DeviceName)
		if deviceName == "" {
			deviceName = defaultDeviceNameFor(cfg.NativeMode)
		}
		view.DeviceName = deviceName
		c.daemon.SetContext(ConnectionModeInherited, CredentialTarget{})
		view.Daemon = c.daemon.LivenessView()
		if probeDaemon {
			view.Daemon = c.daemon.StatusView()
		}
		view.Status.DaemonRunning = view.Daemon.Running
		view.StateError = "状态存储只读"
		view.Status.Blocked = true
		if view.Status.BlockedReason == "" {
			view.Status.BlockedReason = "状态存储只读"
		}
		view.Status.ManualRecovery = true
		view.Status.RecoveryAction = "请从备份恢复状态主密钥或状态快照后重启服务。"
	} else {
		view.DeviceName = c.deviceNameForSnapshot(snapshot)
		saved := snapshot.Connections.Multica.Saved
		if saved != nil {
			view.Saved = MulticaSavedView{
				Configured: true, Source: webManagedSourceLabel(cfg.NativeMode), Target: saved.Target.String(),
				TargetRaw: saved.Target.String(), Profile: profile, Credential: "已配置",
				CredentialVersion: saved.CredentialVersion,
			}
			view.ServerRoot = saved.Target.String()
		}
		view.LastLogin = snapshot.LastLogin
		mode := snapshot.Connections.Multica.Mode
		if mode == "" {
			mode = ConnectionModeInherited
		}
		view.Status.Mode = mode
		var effective *ConnectionRecord
		var daemonTarget CredentialTarget
		if mode == ConnectionModeTakeover {
			effective = c.effectiveRecord(snapshot, profileCfg)
			if effective != nil {
				daemonTarget = effective.Target
				view.ServerRoot = effective.Target.String()
				view.Effective = MulticaEffectiveView{
					Active: true, Source: webManagedSourceLabel(cfg.NativeMode), SourceKey: "web",
					Target: effective.Target.String(), Profile: profile,
					CredentialVersion: effective.CredentialVersion,
					CredentialID:      CredentialID(effective.CredentialField, effective.CredentialVersion),
				}
			}
		} else if mode == ConnectionModeInherited {
			if inheritedTarget, targetErr := ValidateInheritedServerURL(cfg.ServerURL); targetErr == nil {
				view.ServerRoot = inheritedTarget.String()
			}
			if token, source, ok := inheritedToken(cfg, profileCfg); ok && token != "" {
				view.Effective = MulticaEffectiveView{
					Active: true, Source: sourceLabelFor(cfg, source), SourceKey: source,
					Target: view.ServerRoot, Profile: profile, Detail: "继承外部配置，未复制到 state.json",
				}
			}
			view.InheritedNote = "已恢复/处于继承外部配置模式：旧入口需等 Web 管理服务停止并释放运行锁后才会自动恢复使用。"
		}
		switch mode {
		case ConnectionModeTakeover:
			if effective != nil {
				view.DefaultWorkspace = confirmedWorkspaceSelection(snapshot, mode, effective.Target, profile, effective.CredentialVersion)
			}
		case ConnectionModeInherited:
			if inheritedTarget, targetErr := ValidateInheritedServerURL(cfg.ServerURL); targetErr == nil {
				view.DefaultWorkspace = confirmedWorkspaceSelection(snapshot, mode, inheritedTarget, profile, 0)
			}
			if view.DefaultWorkspace == "" {
				view.DefaultWorkspace = strings.TrimSpace(cfg.DefaultWorkspace)
			}
		}
		c.daemon.SetContext(mode, daemonTarget)
		view.Daemon = c.daemon.LivenessView()
		if probeDaemon {
			view.Daemon = c.daemon.StatusView()
		}
		view.Status.DaemonRunning = view.Daemon.Running
		if mode == ConnectionModeInherited && view.Daemon.Running && !view.Effective.Active {
			view.InheritedNote += "现有 daemon 未切换到继承配置。"
		}
		ws := c.workspaceView()
		currentWorkspace := view.DefaultWorkspace
		workspaceSource := "默认工作区"
		if currentWorkspace == "" && ws.AutoSelected != "" {
			currentWorkspace = ws.AutoSelected
			workspaceSource = "自动选择"
		}
		view.Workspaces = WorkspaceView{
			Current: currentWorkspace, Default: view.DefaultWorkspace, Source: workspaceSource,
			Available: view.DefaultWorkspace != "", Options: ws.Options, Specified: view.DefaultWorkspace,
			AutoSelected:         ws.AutoSelected,
			SpecifiedUnavailable: ws.SpecifiedUnavailable, Message: ws.Message, Queried: ws.Queried,
		}
		if cleanup, ok, loadErr := LoadRuntimeProfileCleanup(RuntimeContractForHome(cfg.Home).Cleanup); loadErr == nil && ok {
			view.ProfileCleanup = &ProfileCleanupView{
				Pending: true, Profile: cleanup.Profile,
				Message: "profile 登录清理尚未完成；可重试清理（不会影响已停用状态）。", Retryable: true,
			}
		}
		c.fillStatus(&view, snapshot, profileCfg, mode)
		if view.Status.State == MulticaStateDaemonError {
			if view.Daemon.Failure != nil {
				copied := *view.Daemon.Failure
				view.Status.Failure = &copied
			} else {
				info := failureForClass(FailureUnknown)
				info.Reason = "daemon 未在运行。"
				info.NextStep = "请查看 daemon 状态后单独重试启动。"
				view.Status.Failure = &info
			}
		}
		_ = effective
	}
	if view.Status.State == "" {
		c.fillRecoveryOrDisabled(&view)
	}
	if view.Daemon.Running && view.Status.Mode != ConnectionModeDisabled {
		if c.daemon != nil && c.daemon.backendName() == DaemonBackendSystemd {
			view.DaemonImpact = "停止与重启只作用于受管的 systemd user unit，不会影响外部运行的 daemon。"
		} else {
			view.DaemonImpact = "停止操作只会结束 Web 自己启动的 daemon 子进程。"
		}
	}
	view.CLI = c.buildCLIInfoView(view.Version, view.Daemon, "", false)
	return view
}

// SavedEffectiveMismatch reports whether Web-saved credentials differ from the
// login that is currently effective (or no login is effective at all).
func (v MulticaPageView) SavedEffectiveMismatch() bool {
	if v.Status.Mode != ConnectionModeTakeover || !v.Saved.Configured {
		return false
	}
	if !v.Effective.Active {
		return true
	}
	return v.Saved.Target != v.Effective.Target || v.Saved.CredentialVersion != v.Effective.CredentialVersion
}

// ShowMismatchHint reports whether the single mismatch line is shown.
func (v MulticaPageView) ShowMismatchHint() bool {
	return v.SavedEffectiveMismatch() || v.Status.State == MulticaStateRestart
}

// MismatchLabel returns the compact mismatch wording. "仍使用旧登录" is only
// shown when an old effective login actually still exists and is running (or
// the daemon is waiting for a restart); a first-time pending login without
// any effective login stays simply "待登录".
func (v MulticaPageView) MismatchLabel() string {
	if v.Status.State == MulticaStateRestart {
		return "仍使用旧登录"
	}
	if v.SavedEffectiveMismatch() {
		if !v.Effective.Active || !v.Daemon.Running {
			return "待登录"
		}
		return "待登录 · 仍使用旧登录"
	}
	return ""
}

// ShowRestartEffective reports whether the inline restart entry is offered.
func (v MulticaPageView) ShowRestartEffective() bool {
	return v.Status.State == MulticaStateRestart
}

// ShowStartService reports whether the primary action is "启动服务".
func (v MulticaPageView) ShowStartService() bool {
	switch v.Status.State {
	case MulticaStateStopped, MulticaStateDaemonError:
		return true
	case MulticaStateNeedLogin:
		return v.Effective.Active && !v.SavedEffectiveMismatch()
	default:
		return false
	}
}

// LoginReady reports whether the web login action is available and a saved
// connection exists to log in with. Inherited, disabled, unverified-CLI,
// read-only, or not-yet-configured states are not ready.
func (v MulticaPageView) LoginReady() bool {
	return !v.LoginDisabled() && v.Saved.Configured
}

// ShowLoginPrimary reports whether the primary action is the enabled login
// button. Disabled login states keep "修改连接" as the primary action instead.
func (v MulticaPageView) ShowLoginPrimary() bool {
	return v.Status.State == MulticaStateNeedLogin && !v.ShowStartService() && v.LoginReady()
}

// ShowEditPrimary reports whether "修改连接" is the primary header action.
func (v MulticaPageView) ShowEditPrimary() bool {
	return !v.ShowStartService() && !v.ShowLoginPrimary()
}

// PageReadOnly reports lock or blocked states where mutating controls are read-only.
func (v MulticaPageView) PageReadOnly() bool {
	return v.Status.LockHeld || v.Status.Blocked || v.Status.ManualRecovery
}

// LoginDisabled reports whether web login is disabled and why (version/inherited/read-only).
func (v MulticaPageView) LoginDisabled() bool {
	return !v.Status.VersionVerified || v.PageReadOnly() || v.Status.Mode != ConnectionModeTakeover || v.Status.State == MulticaStateDisabled
}

// LoginDisabledReason returns the inline reason shown when login is disabled.
func (v MulticaPageView) LoginDisabledReason() string {
	if !v.Status.VersionVerified {
		reason := v.Version.Reason
		if reason == "" {
			reason = "Multica CLI 版本未通过验证。"
		}
		if v.Version.Note != "" {
			return reason + "（" + v.Version.Note + "）；网页登录已禁用，旧入口不受影响。"
		}
		return reason + "；网页登录已禁用，旧入口不受影响。"
	}
	if v.PageReadOnly() {
		return "当前状态只读，网页登录已禁用；请按上方提示恢复后刷新页面。"
	}
	if v.Status.Mode != ConnectionModeTakeover {
		return "当前为继承外部配置；请恢复外部配置或在「修改连接」保存后由 Web 接管，再使用网页登录。"
	}
	if v.Status.State == MulticaStateDisabled {
		return "Multica 已停用；请先恢复外部配置或在「修改连接」保存连接。"
	}
	return ""
}

// SummaryTarget returns the address shown in the single connection summary.
// A saved Web connection wins so a pending login still summarizes what was
// configured; the mismatch hint below explains the still-effective old login.
func (v MulticaPageView) SummaryTarget() string {
	if v.Saved.Configured && v.Saved.Target != "" {
		return v.Saved.Target
	}
	if v.Effective.Active && v.Effective.Target != "" {
		return v.Effective.Target
	}
	if v.Saved.Target != "" {
		return v.Saved.Target
	}
	return "未配置"
}

// SummarySource returns the compact connection source shown in the summary.
func (v MulticaPageView) SummarySource() string {
	if v.Saved.Configured {
		return "Web 管理"
	}
	if v.Effective.Active {
		if v.Effective.SourceKey == "web" || strings.HasPrefix(v.Effective.Source, "Web 管理") {
			return "Web 管理"
		}
		if v.Effective.Source != "" && v.Effective.Source != "无" {
			return v.Effective.Source
		}
	}
	return "未配置"
}

// OverviewProfile returns the profile shown in the connection overview. The
// effective profile wins over the fixed display profile when present.
func (v MulticaPageView) OverviewProfile() string {
	for _, candidate := range []string{v.Effective.Profile, v.Profile, v.Saved.Profile} {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			return trimmed
		}
	}
	return "—"
}

// OverviewSource returns the concise effective source label shown in the
// overview blocks (Web 管理 / 继承外部配置 / 已停用 / 未配置).
func (v MulticaPageView) OverviewSource() string {
	switch v.Status.Mode {
	case ConnectionModeDisabled:
		return "已停用"
	case ConnectionModeInherited:
		return "继承外部配置"
	}
	if v.Effective.Active {
		if v.Effective.SourceKey == "web" || strings.HasPrefix(v.Effective.Source, "Web 管理") {
			return "Web 管理"
		}
		if source := strings.TrimSpace(v.Effective.Source); source != "" && source != "无" {
			return source
		}
	}
	if v.Saved.Configured {
		return "Web 管理"
	}
	if v.Status.Mode == "" && v.PageReadOnly() {
		return "—"
	}
	return "未配置"
}

// OverviewSourceDetail returns a short secondary line for inherited mode,
// naming the external source when available.
func (v MulticaPageView) OverviewSourceDetail() string {
	if v.Status.Mode != ConnectionModeInherited {
		return ""
	}
	if v.Effective.Active {
		if source := strings.TrimSpace(v.Effective.Source); source != "" && source != "无" {
			return source
		}
		return ""
	}
	return "未检测到可用凭据"
}

// OverviewServerRoot returns the server root address shown in the connection
// overview without repeating the saved/effective detail rows.
func (v MulticaPageView) OverviewServerRoot() string {
	if trimmed := strings.TrimSpace(v.ServerRoot); trimmed != "" {
		return trimmed
	}
	if v.Effective.Active && strings.TrimSpace(v.Effective.Target) != "" {
		return strings.TrimSpace(v.Effective.Target)
	}
	if trimmed := strings.TrimSpace(v.Saved.Target); trimmed != "" {
		return trimmed
	}
	if trimmed := strings.TrimSpace(v.Effective.Target); trimmed != "" {
		return trimmed
	}
	if v.PageReadOnly() {
		return "—"
	}
	return "未配置"
}

// OverviewPATStatus returns 已配置/未配置 for the effective/saved credential
// without surfacing any secret value.
func (v MulticaPageView) OverviewPATStatus() string {
	if v.Saved.Credential == "已配置" || v.Saved.Configured {
		return "已配置"
	}
	if v.Effective.Active {
		return "已配置"
	}
	return "未配置"
}

// OverviewCredentialSummary returns the credential version summary (or the
// inherited external source label when no version number applies).
func (v MulticaPageView) OverviewCredentialSummary() string {
	if v.Saved.CredentialVersion > 0 {
		return fmt.Sprintf("凭据版本 v%d", v.Saved.CredentialVersion)
	}
	if v.Effective.CredentialVersion > 0 {
		return fmt.Sprintf("凭据版本 v%d", v.Effective.CredentialVersion)
	}
	if v.Saved.Configured {
		return "无版本记录"
	}
	if v.Effective.Active {
		if source := strings.TrimSpace(v.Effective.Source); source != "" && source != "无" {
			return source
		}
		if v.Status.Mode == ConnectionModeInherited {
			return "继承外部配置"
		}
		return "来源未记录"
	}
	return ""
}

// WorkspaceCurrentName resolves the display name for the current CLI
// workspace selection when it appears in the available options.
func (v MulticaPageView) WorkspaceCurrentName() string {
	if v.Workspaces.Current == "" {
		return ""
	}
	for _, option := range v.Workspaces.Options {
		if option.Value == v.Workspaces.Current {
			return option.Name
		}
	}
	return ""
}

// WorkspaceEmptyLabel returns the workspace overview placeholder when no
// workspace options are available.
func (v MulticaPageView) WorkspaceEmptyLabel() string {
	if len(v.Workspaces.Options) > 0 {
		return ""
	}
	if v.WorkspaceQueryFailed() {
		return "工作区查询失败，可点击「重新查询」重试。"
	}
	if !v.Workspaces.Queried {
		return "尚未查询到工作区。"
	}
	return "暂无可访问的工作区。"
}

// ModeLabel returns the hosting mode wording used in technical details.
func (v MulticaPageView) ModeLabel() string {
	switch v.Status.Mode {
	case ConnectionModeTakeover:
		return "Web 接管"
	case ConnectionModeDisabled:
		return "已停用"
	case ConnectionModeInherited:
		return "继承外部配置"
	default:
		return "未配置"
	}
}

// InheritedMode reports whether the page is in inherited external-config mode.
func (v MulticaPageView) InheritedMode() bool {
	return v.Status.Mode == ConnectionModeInherited
}

// WorkspaceQueryFailed reports whether the last workspace query/selection failed.
func (v MulticaPageView) WorkspaceQueryFailed() bool {
	return strings.Contains(v.Workspaces.Message, "失败")
}

// WorkspaceOptionSelected preserves the single-select semantics: unique
// workspace auto-selected; multiple workspaces preselect only a saved default
// and otherwise leave the placeholder visible.
func (v MulticaPageView) WorkspaceOptionSelected(value string) bool {
	if v.Workspaces.Default != "" {
		return value == v.Workspaces.Default
	}
	if len(v.Workspaces.Options) == 1 {
		return value == v.Workspaces.Options[0].Value
	}
	return false
}

// RecoveryBannerBody returns the description used below the manual-recovery
// banner, ensuring the reason and recovery action are separated by exactly one
// sentence-ending period.
func (v MulticaPageView) RecoveryBannerBody() string {
	return recoveryBannerBody(v.Status.BlockedReason, v.Status.RecoveryAction)
}

// LockBannerBody returns the description used below the single action-needed
// "另一个入口持有运行锁" banner. The lock-held state keeps the established copy;
// other lock messages drop a duplicated leading title if present.
func (v MulticaPageView) LockBannerBody() string {
	if v.Status.LockHeld {
		return "当前不会登录、不会启动 daemon、不会修改凭据。请等待另一个入口结束后重启服务。"
	}
	message := strings.TrimSpace(v.Status.LockMessage)
	if trimmed := strings.TrimSpace(strings.TrimPrefix(message, "另一个入口持有运行锁；")); trimmed != "" {
		return trimmed
	}
	return message
}

func (c *RuntimeController) fillRecoveryOrDisabled(view *MulticaPageView) {
	if view.Status.ManualRecovery {
		view.Status.State = MulticaStateRecovery
		view.Status.Label = "需人工恢复"
		view.Status.Reason = view.Status.BlockedReason
		view.Status.NextStep = view.Status.RecoveryAction
		return
	}
	if view.Status.Mode == ConnectionModeDisabled {
		view.Status.State = MulticaStateDisabled
		view.Status.Label = "已停用"
		view.Status.NextStep = "如需恢复旧入口，执行「恢复外部配置」。"
		return
	}
	view.Status.State = MulticaStateNeedLogin
	view.Status.Label = "待登录"
	view.Status.NextStep = "请保存连接并执行登录。"
}

func tokenFingerprint(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:8])
}

// loginFingerprint identifies the login a daemon child was started with so a
// later login update can be shown as "待重启" while the old child still runs.
func (c *RuntimeController) loginFingerprint(snapshot State, profileCfg ProfileConfig, mode string) string {
	if mode == ConnectionModeTakeover {
		effective := c.effectiveRecord(snapshot, profileCfg)
		if effective == nil {
			return ""
		}
		return fmt.Sprintf("takeover:%s:%d:%s", effective.CredentialField, effective.CredentialVersion, effective.Target.String())
	}
	if mode == ConnectionModeInherited {
		if profileCfg.HasLogin() {
			return "inherited:profile:" + tokenFingerprint(profileCfg.Token)
		}
		if token, source, ok := inheritedToken(c.cfg, profileCfg); ok {
			return "inherited:" + source + ":" + tokenFingerprint(token)
		}
	}
	return ""
}

func (c *RuntimeController) fillStatus(view *MulticaPageView, snapshot State, profileCfg ProfileConfig, mode string) {
	if view.Status.ManualRecovery {
		view.Status.State = MulticaStateRecovery
		view.Status.Label = "需人工恢复"
		view.Status.Reason = view.Status.BlockedReason
		view.Status.NextStep = view.Status.RecoveryAction
		return
	}
	if mode == ConnectionModeDisabled {
		view.Status.State = MulticaStateDisabled
		view.Status.Label = "已停用"
		view.Status.NextStep = "不会登录或启动 daemon；可在确认后恢复外部配置。"
		return
	}
	if mode == ConnectionModeTakeover {
		saved := snapshot.Connections.Multica.Saved
		effective := c.effectiveRecord(snapshot, profileCfg)
		// A newly saved connection is not effective until a new login
		// completes. Report 待登录 even while an old login and its daemon are
		// still active, instead of claiming 运行中 or daemon 异常.
		if saved == nil || effective == nil ||
			saved.CredentialVersion != effective.CredentialVersion || saved.Target != effective.Target {
			view.Status.State = MulticaStateNeedLogin
			view.Status.Label = "待登录"
			switch {
			case effective != nil && view.Daemon.Running:
				view.Status.Reason = "已保存的连接与当前生效的旧登录不一致；旧登录仍然生效，daemon 仍在使用旧登录运行。请完成登录使已保存连接生效。"
			case effective != nil:
				view.Status.Reason = "已保存的连接与当前生效的旧登录不一致；旧登录仍然生效，daemon 未在运行。请完成登录使已保存连接生效。"
			case saved == nil:
				view.Status.Reason = "尚未保存连接。请保存连接并执行登录。"
			case view.Daemon.Running:
				view.Status.Reason = "已保存的连接尚无生效登录；daemon 仍在使用旧登录运行。请完成登录使已保存连接生效。"
			default:
				view.Status.Reason = "已保存的连接尚无生效登录。请完成登录使已保存连接生效。"
			}
			view.Status.NextStep = "请执行登录，使已保存连接生效。"
			return
		}
	}
	current := c.loginFingerprint(snapshot, profileCfg, mode)
	if c.daemon.Running() {
		if !view.Daemon.Owned && c.daemon.backendName() == DaemonBackendSystemd {
			view.Status.State = MulticaStateRunning
			view.Status.Label = "外部 daemon 运行中"
			view.Status.Reason = "检测到外部 daemon 正在运行，它不是本页托管的 systemd user unit。"
			view.Status.NextStep = "请先在原终端停止外部 daemon，再从本页启动受管 daemon。"
			return
		}
		if c.daemon.StartedForMismatch(current) {
			view.Status.State = MulticaStateRestart
			view.Status.Label = "待重启"
			view.Status.Reason = "登录已更新，daemon 仍在使用旧登录运行。"
			view.Status.NextStep = "请确认后重启 daemon，使新登录生效。"
			return
		}
		view.Status.State = MulticaStateRunning
		view.Status.Label = "运行中"
		return
	}
	if c.daemon.IntentionalStop() && view.Daemon.Failure == nil {
		view.Status.State = MulticaStateStopped
		view.Status.Label = "已停止"
		view.Status.Reason = "daemon 已由管理员手动停止。"
		view.Status.NextStep = "需要时重新启动 daemon。"
		return
	}
	if mode == ConnectionModeTakeover {
		if c.effectiveRecord(snapshot, profileCfg) == nil {
			view.Status.State = MulticaStateNeedLogin
			view.Status.Label = "待登录"
			view.Status.NextStep = "请执行登录。"
			return
		}
		// Profile matches the effective/stored version but daemon is not
		// running: startup failure/abnormal exit is its own state.
		view.Status.State = MulticaStateDaemonError
		view.Status.Label = "daemon 异常"
		view.Status.Reason = "登录已生效，但 daemon 未在运行。"
		view.Status.NextStep = "请查看失败分类并单独重试启动 daemon。"
		return
	}
	// Inherited mode.
	if profileCfg.HasLogin() {
		view.Status.State = MulticaStateDaemonError
		view.Status.Label = "daemon 异常"
		view.Status.Reason = "外部登录已可用，但 daemon 未在运行。"
		view.Status.NextStep = "请查看失败分类并单独重试启动 daemon。"
		return
	}
	view.Status.State = MulticaStateNeedLogin
	view.Status.Label = "待登录"
	if view.Effective.Active {
		view.Status.NextStep = "继承凭据已配置；启动时自动登录与 daemon 尚未完成，可重试启动。"
	} else if c.cfg.NativeMode {
		view.Status.NextStep = "请在宿主终端执行 multica --profile " + NormalizeRuntimeProfile(c.cfg.Profile) + " login 后刷新，或在 Web 保存连接。"
	} else {
		view.Status.NextStep = "请配置 profile 登录、MULTICA_TOKEN 或 /run/secrets/multica_pat，或在 Web 保存连接。"
	}
}

func (c *RuntimeController) versionGate() VersionGate {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.versionAt.IsZero() || c.cfg.Now().Sub(c.versionAt) > time.Minute {
		c.version = probeMulticaVersion(c.cfg)
		c.versionAt = c.cfg.Now()
	}
	return c.version
}

// refreshVersionGate forces a version probe (used at startup / retry).
func (c *RuntimeController) refreshVersionGate() VersionGate {
	c.mu.Lock()
	c.versionAt = time.Time{}
	c.mu.Unlock()
	return c.versionGate()
}

func (c *RuntimeController) setCLIRecovery(err error) {
	c.mu.Lock()
	c.cliRecoveryErr = err
	c.mu.Unlock()
}

func (c *RuntimeController) cliRecovery() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cliRecoveryErr
}

func (c *RuntimeController) rootContext() context.Context {
	if c.ctx != nil {
		return c.ctx
	}
	return context.Background()
}

func (c *RuntimeController) stopDaemon(ctx context.Context, grace time.Duration) error {
	if c.stopDaemonOverride != nil {
		return c.stopDaemonOverride(ctx, grace)
	}
	return c.daemon.StopContext(ctx, grace)
}

func (c *RuntimeController) shutdownFailure() *FailureInfo {
	return &FailureInfo{
		Class:    FailureUnknown,
		Reason:   "管理服务正在停止，未提交登录。",
		NextStep: "请重启管理服务后重试。",
	}
}

func (c *RuntimeController) close() {
	grace := c.cfg.DaemonStopGrace
	// Leave margin inside Docker's default 10s stop timeout: Admin HTTP
	// shutdown runs concurrently with this total shutdown budget.
	if grace <= 0 || grace > 7*time.Second {
		grace = 7 * time.Second
	}
	c.shutdown(grace)
}

func shutdownDaemonReserve(grace time.Duration) time.Duration {
	reserve := grace / 3
	if reserve > 2*time.Second {
		reserve = 2 * time.Second
	}
	if reserve < 0 {
		reserve = 0
	}
	return reserve
}

func shutdownIncompleteMessage(writesDone, stopConfirmed bool) string {
	switch {
	case !writesDone && !stopConfirmed:
		return "[web] shutdown incomplete: in-flight write and daemon stop unconfirmed; runtime lock retained until process exit"
	case !writesDone:
		return "[web] shutdown incomplete: in-flight write still running; runtime lock retained until process exit"
	default:
		return "[web] shutdown incomplete: daemon stop unconfirmed; runtime lock retained until process exit"
	}
}

func (c *RuntimeController) shutdown(grace time.Duration) {
	c.shutdownOnce.Do(func() {
		if grace <= 0 || grace > 7*time.Second {
			grace = 7 * time.Second
		}
		deadline := time.Now().Add(grace)
		writeDeadline := deadline.Add(-shutdownDaemonReserve(grace))
		// 1. Stop accepting new runtime writes, then cancel in-flight CLI and
		// proxy work so the current operation can unwind quickly.
		c.shutting.Store(true)
		if c.cancel != nil {
			c.cancel()
		}
		// 2. Wait for the in-flight operation (if any) to release opMu, but
		// leave the reserved daemon finalization budget untouched.
		writesDone := c.waitInFlightWrites(writeDeadline)
		// 3. Stop the owned daemon inside the reserved budget.
		// In systemd backend mode the daemon is an independent user service:
		// restarting or stopping the Web service must not stop it.
		stopConfirmed := true
		if c.daemon != nil && !c.daemon.systemd() {
			if err := c.daemon.StopUntil(deadline); err != nil {
				stopConfirmed = false
			}
		}
		c.stopMagpieKeyBroker()
		// 4. Release the shared runtime lock only when writes finished and the
		// daemon stop was confirmed. Otherwise keep the lock until the process
		// exits so no other entry can overlap unconfirmed work.
		if !writesDone || !stopConfirmed {
			fmt.Fprintln(c.cfg.Stderr, shutdownIncompleteMessage(writesDone, stopConfirmed))
		} else if c.lock != nil {
			_ = c.lock.Release()
			c.lock = nil
		}
		close(c.shutdownDone)
	})
	<-c.shutdownDone
}

func (c *RuntimeController) waitInFlightWrites(deadline time.Time) bool {
	if c.opMu == nil {
		return true
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		select {
		case c.opMu <- struct{}{}:
			<-c.opMu
			return true
		default:
			return false
		}
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case c.opMu <- struct{}{}:
		<-c.opMu
		return true
	case <-timer.C:
		return false
	}
}

func parseJSONObject(raw []byte) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, errors.New("not an object")
	}
	return fields, nil
}

func marshalJSONObject(fields map[string]json.RawMessage) ([]byte, error) {
	raw, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

func filepathCleanJoin(base string, parts ...string) string {
	return filepath.Join(append([]string{base}, parts...)...)
}
