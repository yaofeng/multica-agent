package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	RuntimeModePendingVersion = 2
	maximumRuntimePendingLen  = 64 * 1024
	// RuntimeGateLockFD is the child file descriptor that carries the runtime
	// lock handle across the gate re-entry. The entry script verifies this fd
	// points at runtime.lock and closes it before running anything else.
	RuntimeGateLockFD    = 3
	RuntimeGateLockFDEnv = "MULTICA_RUNTIME_GATED_FD"
	RuntimeGateLegacyEnv = "MULTICA_RUNTIME_GATED"
)

var (
	// ErrRuntimeLockBusy means another live process owns runtime.lock.
	ErrRuntimeLockBusy = errors.New("runtime lock is held by another entry")
	// ErrRuntimeTransitionPending means a mode change journal is still present.
	ErrRuntimeTransitionPending = errors.New("runtime mode transition is pending")
	// ErrRuntimeStateMismatch means takeover.json and state.json disagree
	// without a pending journal. Manual recovery is required.
	ErrRuntimeStateMismatch = errors.New("runtime marker and state disagree; manual recovery is required")
)

// RuntimePendingCleanup is the post-commit, repeatable profile cleanup record.
// It stores only a digest of the Web-applied token, never the token itself.
type RuntimePendingCleanup struct {
	Profile     string `json:"profile"`
	TokenDigest string `json:"token_digest"`
	RequestedAt string `json:"requested_at,omitempty"`
}

func (c RuntimePendingCleanup) Validate() error {
	if !validRuntimeProfile(c.Profile) {
		return fmt.Errorf("%w: cleanup profile", ErrRuntimeMarkerCorrupt)
	}
	if len(c.TokenDigest) != 64 || strings.Trim(c.TokenDigest, "0123456789abcdef") != "" {
		return fmt.Errorf("%w: cleanup token digest", ErrRuntimeMarkerCorrupt)
	}
	if c.RequestedAt != "" {
		if _, err := time.Parse(time.RFC3339Nano, c.RequestedAt); err != nil {
			return fmt.Errorf("%w: cleanup timestamp", ErrRuntimeMarkerCorrupt)
		}
	}
	return nil
}

func validatePendingConnectionRecord(service string, record *ConnectionRecord) error {
	if record == nil {
		return nil
	}
	if err := record.Target.Validate(); err != nil {
		return fmt.Errorf("%w: pending target", ErrRuntimeMarkerCorrupt)
	}
	if record.Profile != "" && !validRuntimeProfile(record.Profile) {
		return fmt.Errorf("%w: pending record profile", ErrRuntimeMarkerCorrupt)
	}
	if record.RecordedAt != "" {
		if _, err := time.Parse(time.RFC3339Nano, record.RecordedAt); err != nil {
			return fmt.Errorf("%w: pending record timestamp", ErrRuntimeMarkerCorrupt)
		}
	}
	if record.CredentialField == "" {
		if record.CredentialVersion != 0 {
			return fmt.Errorf("%w: pending credential version without field", ErrRuntimeMarkerCorrupt)
		}
		return nil
	}
	if !credentialFieldRE.MatchString(record.CredentialField) || record.CredentialVersion <= 0 {
		return fmt.Errorf("%w: pending credential reference", ErrRuntimeMarkerCorrupt)
	}
	if service != ServiceMultica && service != ServiceMagpie {
		return fmt.Errorf("%w: pending service", ErrRuntimeMarkerCorrupt)
	}
	return nil
}

func validatePendingSnapshot(pending RuntimeModePending) error {
	if pending.Service != ServiceMultica && pending.Service != ServiceMagpie {
		return fmt.Errorf("%w: pending service", ErrRuntimeMarkerCorrupt)
	}
	if pending.Snapshot.Mode != pending.Mode || !validRuntimeMode(pending.Mode) {
		return fmt.Errorf("%w: pending snapshot mode", ErrRuntimeMarkerCorrupt)
	}
	if err := validatePendingConnectionRecord(pending.Service, pending.Snapshot.Saved); err != nil {
		return err
	}
	if err := validatePendingConnectionRecord(pending.Service, pending.Snapshot.Effective); err != nil {
		return err
	}
	return nil
}

// RuntimeModePending is the version 2 fail-closed transaction intent journal.
// It records the owning service, the baseline and target state revisions and
// the complete target connection snapshot (sealed credentials are stored
// before the journal is written and referenced only by field/version).
type RuntimeModePending struct {
	Version           int                    `json:"version"`
	Service           string                 `json:"service"`
	BaselineRevision  int64                  `json:"baseline_revision"`
	TargetRevision    int64                  `json:"target_revision"`
	Mode              string                 `json:"mode"`
	Snapshot          ServiceConnectionState `json:"snapshot"`
	DeleteCredentials bool                   `json:"delete_credentials,omitempty"`
	Cleanup           *RuntimePendingCleanup `json:"cleanup,omitempty"`
}

func runtimePendingCorrupt(format string, args ...any) error {
	return fmt.Errorf("%w: pending %s", ErrRuntimeMarkerCorrupt, fmt.Sprintf(format, args...))
}

var pendingSnapshotRecordSchema = markerJSONSchema{
	"target": markerJSONSchema{
		"scheme": nil, "host": nil, "port": nil, "path_prefix": nil,
	},
	"profile":            nil,
	"default_model":      nil,
	"credential_field":   nil,
	"credential_version": nil,
	"recorded_at":        nil,
}

var pendingJSONSchema = markerJSONSchema{
	"version":           nil,
	"service":           nil,
	"baseline_revision": nil,
	"target_revision":   nil,
	"mode":              nil,
	"snapshot": markerJSONSchema{
		"mode":      nil,
		"saved":     pendingSnapshotRecordSchema,
		"effective": pendingSnapshotRecordSchema,
	},
	"delete_credentials": nil,
	"cleanup": markerJSONSchema{
		"profile":      nil,
		"token_digest": nil,
		"requested_at": nil,
	},
}

func (p RuntimeModePending) Validate() error {
	if p.Version != RuntimeModePendingVersion {
		return fmt.Errorf("%w: pending version %d unsupported", ErrRuntimeMarkerCorrupt, p.Version)
	}
	if err := validateRuntimeService(p.Service); err != nil {
		return fmt.Errorf("%w: pending service", ErrRuntimeMarkerCorrupt)
	}
	if p.BaselineRevision < 1 || p.TargetRevision != p.BaselineRevision+1 {
		return fmt.Errorf("%w: pending revisions", ErrRuntimeMarkerCorrupt)
	}
	if !validRuntimeMode(p.Mode) {
		return fmt.Errorf("%w: pending mode", ErrRuntimeMarkerCorrupt)
	}
	if err := validatePendingSnapshot(p); err != nil {
		return err
	}
	if p.Service == ServiceMagpie {
		if p.Cleanup != nil {
			return fmt.Errorf("%w: pending magpie cannot clean profiles", ErrRuntimeMarkerCorrupt)
		}
	}
	if p.Mode == ConnectionModeTakeover && p.DeleteCredentials {
		return fmt.Errorf("%w: takeover pending cannot delete credentials", ErrRuntimeMarkerCorrupt)
	}
	if p.DeleteCredentials && p.Mode == ConnectionModeTakeover {
		return fmt.Errorf("%w: delete credentials is only valid for disabling or restoring inherited", ErrRuntimeMarkerCorrupt)
	}
	if p.Service == ServiceMultica {
		if p.Mode == ConnectionModeTakeover {
			if p.Snapshot.Saved == nil {
				return fmt.Errorf("%w: pending multica takeover requires a saved record", ErrRuntimeMarkerCorrupt)
			}
		} else if p.Snapshot.Saved != nil || p.Snapshot.Effective != nil {
			return fmt.Errorf("%w: pending multica %s cannot contain connection records", ErrRuntimeMarkerCorrupt, p.Mode)
		}
	} else {
		if p.Mode == ConnectionModeTakeover {
			if p.Snapshot.Saved == nil || p.Snapshot.Effective == nil {
				return fmt.Errorf("%w: pending magpie takeover requires saved and effective records", ErrRuntimeMarkerCorrupt)
			}
			if !connectionRecordEqual(p.Snapshot.Saved, p.Snapshot.Effective) {
				return fmt.Errorf("%w: pending magpie saved and effective must match", ErrRuntimeMarkerCorrupt)
			}
		} else if p.Snapshot.Saved != nil || p.Snapshot.Effective != nil {
			return fmt.Errorf("%w: pending magpie %s cannot contain connection records", ErrRuntimeMarkerCorrupt, p.Mode)
		}
	}
	if p.Cleanup != nil {
		if err := p.Cleanup.Validate(); err != nil {
			return err
		}
		if p.Service != ServiceMultica || p.Mode != ConnectionModeDisabled || !p.DeleteCredentials {
			return fmt.Errorf("%w: cleanup requires disabling multica with credential deletion", ErrRuntimeMarkerCorrupt)
		}
		for _, record := range []*ConnectionRecord{p.Snapshot.Saved, p.Snapshot.Effective} {
			if record != nil && record.Profile != "" && record.Profile != p.Cleanup.Profile {
				return fmt.Errorf("%w: cleanup profile %q does not match snapshot profile %q", ErrRuntimeMarkerCorrupt, p.Cleanup.Profile, record.Profile)
			}
		}
	}
	return nil
}

// ParseRuntimeModePending strictly parses mode.pending. Duplicate keys,
// case-folded aliases, unknown fields and impossible transaction combinations
// are corrupt so a block-level recovery never applies an ambiguous journal.
func ParseRuntimeModePending(data []byte) (RuntimeModePending, error) {
	shapeDecoder := json.NewDecoder(bytes.NewReader(data))
	if err := validateJSONObjectShape(shapeDecoder, pendingJSONSchema, "pending", runtimePendingCorrupt); err != nil {
		return RuntimeModePending{}, err
	}
	if _, err := shapeDecoder.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			return RuntimeModePending{}, runtimePendingCorrupt("unexpected trailing JSON value")
		}
		return RuntimeModePending{}, runtimePendingCorrupt("parse trailing data: %v", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var pending RuntimeModePending
	if err := decoder.Decode(&pending); err != nil {
		return RuntimeModePending{}, runtimePendingCorrupt("parse: %v", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return RuntimeModePending{}, runtimePendingCorrupt("trailing data")
	}
	if err := pending.Validate(); err != nil {
		return RuntimeModePending{}, err
	}
	return pending, nil
}

func RuntimePendingPath(home string) string {
	return RuntimeContractForHome(home).Pending
}

func LoadRuntimeModePending(path string) (pending RuntimeModePending, exists bool, err error) {
	info, lstatErr := os.Lstat(path)
	if lstatErr != nil {
		if errors.Is(lstatErr, os.ErrNotExist) {
			return RuntimeModePending{}, false, nil
		}
		return RuntimeModePending{}, false, fmt.Errorf("%w: pending: %v", ErrRuntimeMarkerCorrupt, lstatErr)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return RuntimeModePending{}, true, fmt.Errorf("%w: pending is not a regular file", ErrRuntimeMarkerCorrupt)
	}
	raw, readErr := readLimitedFile(path, maximumRuntimePendingLen)
	if readErr != nil {
		return RuntimeModePending{}, true, fmt.Errorf("%w: pending: %v", ErrRuntimeMarkerCorrupt, readErr)
	}
	parsed, parseErr := ParseRuntimeModePending(raw)
	if parseErr != nil {
		return RuntimeModePending{}, true, parseErr
	}
	return parsed, true, nil
}

func WriteRuntimeModePending(path string, pending RuntimeModePending) error {
	if err := pending.Validate(); err != nil {
		return err
	}
	raw, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return writePrivateFileAtomic(path, raw)
}

func RemoveRuntimeModePending(path string) error {
	return removePrivateRegular(path, ErrRuntimeMarkerCorrupt, "pending")
}

func removePrivateRegular(path string, corrupt error, label string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s is not a regular file", corrupt, label)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// RuntimeProfileCleanup is the persisted, repeatable post-commit cleanup
// record for removing Web-applied login fields from the real profile.
type RuntimeProfileCleanup struct {
	Version     int    `json:"version"`
	Service     string `json:"service"`
	Profile     string `json:"profile"`
	TokenDigest string `json:"token_digest"`
	RequestedAt string `json:"requested_at,omitempty"`
}

func (c RuntimeProfileCleanup) Validate() error {
	if c.Version != 1 {
		return fmt.Errorf("%w: cleanup version", ErrRuntimeMarkerCorrupt)
	}
	if c.Service != ServiceMultica {
		return fmt.Errorf("%w: cleanup service", ErrRuntimeMarkerCorrupt)
	}
	return RuntimePendingCleanup{Profile: c.Profile, TokenDigest: c.TokenDigest, RequestedAt: c.RequestedAt}.Validate()
}

func LoadRuntimeProfileCleanup(path string) (RuntimeProfileCleanup, bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return RuntimeProfileCleanup{}, false, nil
		}
		return RuntimeProfileCleanup{}, false, fmt.Errorf("%w: cleanup: %v", ErrRuntimeMarkerCorrupt, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return RuntimeProfileCleanup{}, true, fmt.Errorf("%w: cleanup is not a regular file", ErrRuntimeMarkerCorrupt)
	}
	raw, err := readLimitedFile(path, maximumRuntimePendingLen)
	if err != nil {
		return RuntimeProfileCleanup{}, true, fmt.Errorf("%w: cleanup: %v", ErrRuntimeMarkerCorrupt, err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var cleanup RuntimeProfileCleanup
	if err := decoder.Decode(&cleanup); err != nil {
		return RuntimeProfileCleanup{}, true, fmt.Errorf("%w: cleanup parse: %v", ErrRuntimeMarkerCorrupt, err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return RuntimeProfileCleanup{}, true, fmt.Errorf("%w: cleanup trailing data", ErrRuntimeMarkerCorrupt)
	}
	if err := cleanup.Validate(); err != nil {
		return RuntimeProfileCleanup{}, true, err
	}
	return cleanup, true, nil
}

func WriteRuntimeProfileCleanup(path string, cleanup RuntimeProfileCleanup) error {
	if err := cleanup.Validate(); err != nil {
		return err
	}
	raw, err := json.Marshal(cleanup)
	if err != nil {
		return err
	}
	return writePrivateFileAtomic(path, append(raw, '\n'))
}

func RemoveRuntimeProfileCleanup(path string) error {
	return removePrivateRegular(path, ErrRuntimeMarkerCorrupt, "cleanup")
}

const (
	RuntimeProfileRecoveryProfilePublish  = "profile_publish"
	RuntimeProfileRecoveryRollbackFailed  = "rollback_failed"
	RuntimeProfileRecoveryProfileModified = "profile_modified"
)

// errRuntimeProfileRecoveryChanged means the path no longer holds the exact
// regular file this login round created (missing, replaced, or modified).
var errRuntimeProfileRecoveryChanged = errors.New("runtime profile recovery record changed")

// RuntimeProfileRecovery is a plaintext-free record written before login
// publishes the real profile. It is removed after the state commit or a
// successful rollback; a crash between publish and commit/rollback, a failed
// rollback or a failed removal leaves it in place for manual recovery. It
// records only the profile name, a fixed reason code and a timestamp; it never
// contains tokens, PATs, URLs or other profile content. Humans verify the
// profile and delete the file to leave manual recovery.
type RuntimeProfileRecovery struct {
	Version    int    `json:"version"`
	Service    string `json:"service"`
	Profile    string `json:"profile"`
	ReasonCode string `json:"reason_code"`
	RecordedAt string `json:"recorded_at"`
}

func (r RuntimeProfileRecovery) Validate() error {
	if r.Version != 1 {
		return fmt.Errorf("%w: recovery version", ErrRuntimeProfileRecovery)
	}
	if r.Service != ServiceMultica {
		return fmt.Errorf("%w: recovery service", ErrRuntimeProfileRecovery)
	}
	if !validRuntimeProfile(r.Profile) {
		return fmt.Errorf("%w: recovery profile", ErrRuntimeProfileRecovery)
	}
	switch r.ReasonCode {
	case RuntimeProfileRecoveryProfilePublish, RuntimeProfileRecoveryRollbackFailed, RuntimeProfileRecoveryProfileModified:
	default:
		return fmt.Errorf("%w: recovery reason code", ErrRuntimeProfileRecovery)
	}
	if _, err := time.Parse(time.RFC3339Nano, r.RecordedAt); err != nil {
		return fmt.Errorf("%w: recovery timestamp", ErrRuntimeProfileRecovery)
	}
	return nil
}

func LoadRuntimeProfileRecovery(path string) (RuntimeProfileRecovery, bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return RuntimeProfileRecovery{}, false, nil
		}
		return RuntimeProfileRecovery{}, false, fmt.Errorf("%w: recovery: %v", ErrRuntimeProfileRecovery, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return RuntimeProfileRecovery{}, true, fmt.Errorf("%w: recovery record is not a regular file", ErrRuntimeProfileRecovery)
	}
	raw, err := readLimitedFile(path, maximumRuntimePendingLen)
	if err != nil {
		return RuntimeProfileRecovery{}, true, fmt.Errorf("%w: recovery: %v", ErrRuntimeProfileRecovery, err)
	}
	corrupt := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", ErrRuntimeProfileRecovery, fmt.Sprintf(format, args...))
	}
	shapeDecoder := json.NewDecoder(bytes.NewReader(raw))
	if err := validateJSONObjectShape(shapeDecoder, markerJSONSchema{
		"version": nil, "service": nil, "profile": nil, "reason_code": nil, "recorded_at": nil,
	}, "recovery", corrupt); err != nil {
		return RuntimeProfileRecovery{}, true, err
	}
	if _, err := shapeDecoder.Token(); !errors.Is(err, io.EOF) {
		return RuntimeProfileRecovery{}, true, corrupt("recovery trailing data")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var record RuntimeProfileRecovery
	if err := decoder.Decode(&record); err != nil {
		return RuntimeProfileRecovery{}, true, fmt.Errorf("%w: recovery parse", ErrRuntimeProfileRecovery)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return RuntimeProfileRecovery{}, true, fmt.Errorf("%w: recovery trailing data", ErrRuntimeProfileRecovery)
	}
	if err := record.Validate(); err != nil {
		return RuntimeProfileRecovery{}, true, err
	}
	return record, true, nil
}

func runtimeProfileRecoveryBytes(record RuntimeProfileRecovery) ([]byte, error) {
	if err := record.Validate(); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// WriteRuntimeProfileRecovery atomically creates a new profile.recovery file.
// It never replaces an existing path object (a valid or corrupt record,
// directory, symlink or other entry); callers seeing an existing object must
// enter manual recovery without publishing the profile. This is the first
// write of a login round.
func WriteRuntimeProfileRecovery(path string, record RuntimeProfileRecovery) error {
	raw, err := runtimeProfileRecoveryBytes(record)
	if err != nil {
		return err
	}
	if err := writePrivateFileCreate(path, raw); err != nil {
		if errors.Is(err, os.ErrExist) {
			return err
		}
		if _, statErr := os.Lstat(path); statErr == nil {
			return fmt.Errorf("%w: %v", os.ErrExist, err)
		}
		return err
	}
	return nil
}

// checkOwnedRuntimeProfileRecovery verifies the path still holds the exact
// regular, non-symlink bytes created by this login round. Missing paths,
// replaced objects and changed bytes are reported as changed; read or stat
// I/O failures keep their own error class.
func checkOwnedRuntimeProfileRecovery(path string, expectedRaw []byte) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %w: recovery record missing", ErrRuntimeProfileRecovery, errRuntimeProfileRecoveryChanged)
		}
		return fmt.Errorf("%w: recovery: %v", ErrRuntimeProfileRecovery, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %w: recovery record is not a regular file", ErrRuntimeProfileRecovery, errRuntimeProfileRecoveryChanged)
	}
	current, readErr := readLimitedFile(path, maximumRuntimePendingLen)
	if readErr != nil {
		return fmt.Errorf("%w: recovery: %v", ErrRuntimeProfileRecovery, readErr)
	}
	if !bytes.Equal(current, expectedRaw) {
		return fmt.Errorf("%w: %w: recovery record changed", ErrRuntimeProfileRecovery, errRuntimeProfileRecoveryChanged)
	}
	return nil
}

// UpdateRuntimeProfileRecovery rewrites only the exact recovery record created
// by the current login round (expectedRaw). If the path was removed, replaced,
// or changed into a non-regular object/symlink, it returns an error and leaves
// the path untouched so no external object is overwritten.
func UpdateRuntimeProfileRecovery(path string, expectedRaw []byte, record RuntimeProfileRecovery) error {
	raw, err := runtimeProfileRecoveryBytes(record)
	if err != nil {
		return err
	}
	check := func() error {
		return checkOwnedRuntimeProfileRecovery(path, expectedRaw)
	}
	if err := check(); err != nil {
		return err
	}
	return writePrivateFileAtomicModeChecked(path, raw, 0o600, check)
}

// RemoveRuntimeProfileRecoveryOwned deletes the recovery record only when the
// path still holds the exact regular, non-symlink bytes created by this login
// round. Any mismatch, replacement or read failure leaves the path untouched.
func RemoveRuntimeProfileRecoveryOwned(path string, expectedRaw []byte) error {
	if err := checkOwnedRuntimeProfileRecovery(path, expectedRaw); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("%w: recovery remove: %v", ErrRuntimeProfileRecovery, err)
	}
	return nil
}

// WriteTakeoverMarkerForService atomically writes takeover.json for one
// service while preserving the other service's existing mode. In inherited
// Multica mode the requested profile wins and taking over establishes that
// profile in the marker while keeping Magpie's mode; a marker whose Multica
// side is already takeover or disabled rejects a different requested profile
// for manual recovery.
func WriteTakeoverMarkerForService(path string, existing TakeoverMarker, exists bool, profile, service, mode string) (TakeoverMarker, error) {
	if err := validateRuntimeService(service); err != nil {
		return TakeoverMarker{}, err
	}
	if !validRuntimeMode(mode) {
		return TakeoverMarker{}, fmt.Errorf("invalid runtime mode %q", mode)
	}
	requested := NormalizeRuntimeProfile(profile)
	var marker TakeoverMarker
	if exists {
		if err := existing.Validate(); err != nil {
			return TakeoverMarker{}, err
		}
		existingMode, modeErr := existing.ModeFor(service)
		if modeErr != nil {
			return TakeoverMarker{}, modeErr
		}
		// Only a Multica marker that is already takeover or disabled claims
		// ownership by profile. While Multica is inherited the legacy entry
		// keeps the requested profile; Magpie mode updates preserve the
		// marker's existing profile.
		if service == ServiceMultica && existingMode != RuntimeModeInherited && existing.Profile != requested {
			return TakeoverMarker{}, fmt.Errorf("%w: marker profile %q does not match requested profile %q", ErrRuntimeStateMismatch, existing.Profile, requested)
		}
		marker = existing
		if service == ServiceMultica && existingMode == RuntimeModeInherited && mode != RuntimeModeInherited && marker.Profile != requested {
			marker.Profile = requested
		}
	} else {
		marker = NewTakeoverMarker(requested)
	}
	if service == ServiceMultica {
		marker.Services.Multica.Mode = mode
	} else if service == ServiceMagpie {
		marker.Services.Magpie.Mode = mode
	}
	if err := marker.Validate(); err != nil {
		return TakeoverMarker{}, err
	}
	raw, err := json.Marshal(marker)
	if err != nil {
		return TakeoverMarker{}, err
	}
	raw = append(raw, '\n')
	if err := writePrivateFileAtomic(path, raw); err != nil {
		return TakeoverMarker{}, err
	}
	return marker, nil
}

// RuntimeLock owns the cross-process kernel flock on runtime.lock. The file
// descriptor stays open for the lifetime of the owner.
type RuntimeLock struct {
	file *os.File
	path string
}

func AcquireRuntimeLock(home string) (*RuntimeLock, error) {
	paths := RuntimeContractForHome(home)
	if err := ensurePrivateDir(paths.Dir); err != nil {
		return nil, fmt.Errorf("runtime lock directory unavailable: %w", err)
	}
	if info, err := os.Lstat(paths.Lock); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("runtime lock path is not a regular file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	file, err := os.OpenFile(paths.Lock, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if info, statErr := file.Stat(); statErr != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, fmt.Errorf("runtime lock path is not a regular file")
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrRuntimeLockBusy
		}
		return nil, err
	}
	return &RuntimeLock{file: file, path: paths.Lock}, nil
}

func (l *RuntimeLock) File() *os.File {
	if l == nil {
		return nil
	}
	return l.file
}

func runtimeGateChildEnv(lockFD int) []string {
	env := make([]string, 0, len(os.Environ())+1)
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, RuntimeGateLegacyEnv+"=") || strings.HasPrefix(entry, RuntimeGateLockFDEnv+"=") {
			continue
		}
		env = append(env, entry)
	}
	return append(env, fmt.Sprintf("%s=%d", RuntimeGateLockFDEnv, lockFD))
}

const maxTerminalIOCTLAttempts = 3

// terminalIOCTLCall is a test seam for forcing bounded EINTR handling.
var terminalIOCTLCall = func(fd int, request uintptr, value *int32) syscall.Errno {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), request, uintptr(unsafe.Pointer(value)))
	return errno
}

func terminalForegroundPgrp(fd int) (int32, bool) {
	var pgrp int32
	for attempt := 0; attempt < maxTerminalIOCTLAttempts; attempt++ {
		errno := terminalIOCTLCall(fd, uintptr(syscall.TIOCGPGRP), &pgrp)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return 0, false
		}
		return pgrp, true
	}
	return 0, false
}

func setTerminalForegroundPgrp(fd int, pgrp int32) error {
	value := pgrp
	var lastErr syscall.Errno
	for attempt := 0; attempt < maxTerminalIOCTLAttempts; attempt++ {
		errno := terminalIOCTLCall(fd, uintptr(syscall.TIOCSPGRP), &value)
		if errno == 0 {
			return nil
		}
		if errno == syscall.EINTR {
			lastErr = errno
			continue
		}
		return errno
	}
	if lastErr == 0 {
		lastErr = syscall.EINTR
	}
	return fmt.Errorf("TIOCSPGRP failed after %d attempts: %w", maxTerminalIOCTLAttempts, lastErr)
}

func restoreGateTerminal(fd int, pgrp int32, stderr io.Writer) {
	if err := restoreTerminalForeground(fd, pgrp); err != nil {
		fmt.Fprintln(stderr, "multica-runtime: 无法归还终端前台进程组；继续退出并释放运行锁。")
	}
}

func (l *RuntimeLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	file := l.file
	l.file = nil
	err := syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	closeErr := file.Close()
	if err != nil {
		return err
	}
	return closeErr
}

// RuntimeGateOptions parameterize the legacy entry-point gate for one service.
type RuntimeGateOptions struct {
	Home               string
	Service            string
	Profile            string
	Argv               []string
	Stdin              io.Reader
	Stdout             io.Writer
	Stderr             io.Writer
	BlockedExitCode    int
	BlockedExitCodeSet bool
	RenderCommand      string
	RenderOnly         bool
	// afterLock runs after runtime.lock is acquired and before pending journals
	// or the marker are read. It is nil in production.
	afterLock func()
}

func gateBlockedMessage(options RuntimeGateOptions, reason error, decision RuntimeStartupDecision) (string, string) {
	next := "fix the deployment issue and retry."
	switch {
	case errors.Is(reason, ErrRuntimeLockBusy):
		return "另一个入口持有运行锁，已阻止登录和 daemon 启动；请停止另一个入口后重试。", "stop the other entry, then retry."
	case errors.Is(reason, ErrRuntimeTransitionPending):
		return "模式切换尚未完成，已阻止登录和 daemon 启动；请回 Web 管理台刷新恢复。", "open the Web admin console and refresh to finish recovery."
	case errors.Is(reason, ErrRuntimeProfileRecovery):
		return "profile 恢复记录存在或损坏，已阻止登录和 daemon 启动；请人工核对 profile 后删除 ~/.multica/web-runtime/profile.recovery 并重启服务。", "verify the profile, delete ~/.multica/web-runtime/profile.recovery, then retry."
	case errors.Is(reason, ErrRuntimeMarkerCorrupt):
		return "运行标记损坏，已阻止登录和 daemon 启动；请修复或恢复 takeover.json。", "repair or restore takeover.json, then retry."
	}
	if decision.ProfileConflict {
		return fmt.Sprintf("运行 profile 与接管标记不一致，已阻止登录和 daemon 启动；%s", decision.Recovery), "restart with the profile recorded in takeover.json or recover in Web."
	}
	if decision.Mode == RuntimeModeTakeover {
		return "Multica 已由 Web 接管，旧入口不登录也不启动 daemon；请在 Web 管理台操作或恢复外部配置。", "use the Web admin console, or restore external configuration there."
	}
	if decision.Mode == RuntimeModeDisabled {
		return "Multica 已在 Web 管理台停用，旧入口不登录也不启动 daemon；请在 Web 管理台操作或恢复外部配置。", "use the Web admin console to restore external configuration."
	}
	return "旧入口被运行控制策略阻止；请检查运行标记与运行锁。", next
}

func runGateRender(options RuntimeGateOptions, marker TakeoverMarker, markerExists bool, pending RuntimeModePending, pendingExists bool, stderr io.Writer) {
	if options.RenderCommand == "" {
		return
	}
	if pendingExists && pending.Service == ServiceMagpie {
		fmt.Fprintln(stderr, "multica-runtime: Magpie 模式切换尚未完成，跳过 Magpie 渲染。")
		return
	}
	mode, err := RuntimeServiceMode(marker, markerExists, ServiceMagpie)
	if err != nil {
		fmt.Fprintln(stderr, "multica-runtime: 无法判定 Magpie 运行模式，跳过渲染。")
		return
	}
	if mode != RuntimeModeInherited {
		switch mode {
		case RuntimeModeTakeover:
			fmt.Fprintln(stderr, "multica-runtime: Magpie 已由 Web 接管，跳过 Magpie 渲染。")
		case RuntimeModeDisabled:
			fmt.Fprintln(stderr, "multica-runtime: Magpie 已在 Web 管理台停用，跳过 Magpie 渲染。")
		default:
			fmt.Fprintln(stderr, "multica-runtime: Magpie 模式不是继承配置，跳过 Magpie 渲染。")
		}
		return
	}
	if options.Stdout != nil {
		fmt.Fprintln(options.Stdout, "[multica-runtime] Rendering Magpie model and MCP configuration")
	}
	render := exec.Command(options.RenderCommand, "render-config")
	render.Stdout = options.Stdout
	render.Stderr = options.Stderr
	render.Stdin = nil
	if err := render.Run(); err != nil {
		fmt.Fprintln(stderr, "[multica-runtime] Magpie configuration rendering failed; continuing with the existing configuration.")
	}
}

// RunRuntimeGate is the legacy entry-point helper: it acquires runtime.lock
// non-blocking before reading any pending journal or marker, and holds the
// lock for the entire child lifetime. Magpie rendering runs inside that lock
// for the Magpie mode only, before the Multica decision. Custom commands use
// RenderOnly, where lock contention skips rendering with a warning and still
// lets the caller execute the command.
func RunRuntimeGate(options RuntimeGateOptions) int {
	if len(options.Argv) == 0 && !options.RenderOnly {
		fmt.Fprintln(options.Stderr, "runtime-gate: command is required")
		return 2
	}
	if err := validateRuntimeService(options.Service); err != nil {
		fmt.Fprintln(options.Stderr, "runtime-gate: unknown service")
		return 2
	}
	profile := NormalizeRuntimeProfile(options.Profile)
	paths := RuntimeContractForHome(options.Home)
	blockedCode := 1
	if options.BlockedExitCodeSet {
		blockedCode = options.BlockedExitCode
	}
	lock, err := AcquireRuntimeLock(options.Home)
	if err != nil {
		busy := errors.Is(err, ErrRuntimeLockBusy)
		lockProblem := "另一个入口持有运行锁"
		if !busy {
			lockProblem = fmt.Sprintf("运行锁不可用（%v）", err)
		}
		if options.RenderOnly {
			fmt.Fprintf(options.Stderr, "multica-runtime: %s，跳过 Magpie 渲染；自定义命令继续执行。\n", lockProblem)
			return 0
		}
		if options.RenderCommand != "" {
			fmt.Fprintf(options.Stderr, "multica-runtime: %s，跳过 Magpie 渲染。\n", lockProblem)
		}
		if !busy {
			fmt.Fprintf(options.Stderr, "multica-runtime: %s，已阻止登录和 daemon 启动；请检查运行目录与权限后重试。\n", lockProblem)
			return blockedCode
		}
		decision := RuntimeStartupDecision{Service: options.Service, RequestedProfile: profile}
		message, _ := gateBlockedMessage(options, err, decision)
		fmt.Fprintln(options.Stderr, "multica-runtime: "+message)
		return blockedCode
	}
	defer lock.Release()
	if options.afterLock != nil {
		options.afterLock()
	}

	pending, pendingExists, pendingErr := LoadRuntimeModePending(paths.Pending)
	if pendingErr != nil {
		if options.RenderOnly {
			fmt.Fprintln(options.Stderr, "multica-runtime: 模式切换记录损坏，跳过 Magpie 渲染；自定义命令继续执行。")
			return 0
		}
		if options.RenderCommand != "" {
			fmt.Fprintln(options.Stderr, "multica-runtime: 模式切换记录损坏，跳过 Magpie 渲染。")
		}
		message, _ := gateBlockedMessage(options, ErrRuntimeMarkerCorrupt, RuntimeStartupDecision{Service: options.Service, RequestedProfile: profile})
		fmt.Fprintln(options.Stderr, "multica-runtime: "+message)
		return blockedCode
	}
	marker, markerExists, markerErr := LoadTakeoverMarker(paths.Marker)
	if markerErr != nil {
		if options.RenderOnly {
			fmt.Fprintln(options.Stderr, "multica-runtime: 运行标记损坏，跳过 Magpie 渲染；自定义命令继续执行。")
			return 0
		}
		if options.RenderCommand != "" {
			fmt.Fprintln(options.Stderr, "multica-runtime: 运行标记损坏，跳过 Magpie 渲染。")
		}
		message, _ := gateBlockedMessage(options, ErrRuntimeMarkerCorrupt, RuntimeStartupDecision{Service: options.Service, RequestedProfile: profile})
		fmt.Fprintln(options.Stderr, "multica-runtime: "+message)
		return blockedCode
	}
	runGateRender(options, marker, markerExists, pending, pendingExists, options.Stderr)
	if options.RenderOnly {
		return 0
	}
	if options.Service == ServiceMultica {
		if _, recoveryExists, recoveryErr := LoadRuntimeProfileRecovery(paths.Recovery); recoveryErr != nil || recoveryExists {
			message, _ := gateBlockedMessage(options, ErrRuntimeProfileRecovery, RuntimeStartupDecision{Service: options.Service, RequestedProfile: profile})
			fmt.Fprintln(options.Stderr, "multica-runtime: "+message)
			return blockedCode
		}
	}
	if pendingExists && pending.Service == options.Service {
		message, _ := gateBlockedMessage(options, ErrRuntimeTransitionPending, RuntimeStartupDecision{Service: options.Service, RequestedProfile: profile})
		fmt.Fprintln(options.Stderr, "multica-runtime: "+message)
		return blockedCode
	}
	decision, decisionErr := RuntimeLegacyStartupDecision(marker, markerExists, options.Service, profile, false)
	if decisionErr != nil {
		message, _ := gateBlockedMessage(options, decisionErr, decision)
		fmt.Fprintln(options.Stderr, "multica-runtime: "+message)
		return blockedCode
	}
	if !decision.Allowed {
		message, _ := gateBlockedMessage(options, nil, decision)
		fmt.Fprintln(options.Stderr, "multica-runtime: "+message)
		return blockedCode
	}
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)
	command := exec.Command(options.Argv[0], options.Argv[1:]...)
	command.Stdin = options.Stdin
	command.Stdout = options.Stdout
	command.Stderr = options.Stderr
	command.Env = runtimeGateChildEnv(RuntimeGateLockFD)
	if lock.File() != nil {
		command.ExtraFiles = []*os.File{lock.File()}
	}
	foregroundFD := -1
	oldForegroundPgrp := int32(0)
	if stdin, ok := options.Stdin.(*os.File); ok {
		if pgrp, terminal := terminalForegroundPgrp(int(stdin.Fd())); terminal {
			foregroundFD = int(stdin.Fd())
			oldForegroundPgrp = pgrp
			command.SysProcAttr = &syscall.SysProcAttr{Foreground: true, Ctty: foregroundFD}
		}
	}
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	if err := command.Start(); err != nil {
		if foregroundFD >= 0 {
			restoreGateTerminal(foregroundFD, oldForegroundPgrp, options.Stderr)
		}
		fmt.Fprintln(options.Stderr, "multica-runtime: 无法启动旧入口命令；请检查命令是否存在。")
		return 1
	}

	doneForward := make(chan struct{})
	var forwardWG sync.WaitGroup
	forwardWG.Add(1)
	go func() {
		defer forwardWG.Done()
		for {
			select {
			case sig := <-signals:
				if command.Process != nil {
					if killErr := syscall.Kill(-command.Process.Pid, sig.(syscall.Signal)); killErr != nil {
						_ = command.Process.Signal(sig)
					}
				}
			case <-doneForward:
				return
			}
		}
	}()
	waitErr := command.Wait()
	close(doneForward)
	forwardWG.Wait()
	if foregroundFD >= 0 {
		restoreGateTerminal(foregroundFD, oldForegroundPgrp, options.Stderr)
	}
	if waitErr == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		if code := exitErr.ExitCode(); code > 0 {
			return code
		}
		return 1
	}
	return 1
}

func validGateService(service string) bool {
	return service == ServiceMultica || service == ServiceMagpie
}

func parseGateArgs(args []string) (RuntimeGateOptions, error) {
	options := RuntimeGateOptions{Service: ServiceMultica, BlockedExitCode: 1}
	for index := 0; index < len(args); index++ {
		arg := args[index]
		switch arg {
		case "--blocked-exit-code":
			if index+1 >= len(args) {
				return RuntimeGateOptions{}, errors.New("--blocked-exit-code requires a value")
			}
			index++
			var value int
			if _, scanErr := fmt.Sscanf(args[index], "%d", &value); scanErr != nil || value < 0 || value > 255 {
				return RuntimeGateOptions{}, errors.New("invalid --blocked-exit-code")
			}
			options.BlockedExitCode = value
			options.BlockedExitCodeSet = true
		case "--service":
			if index+1 >= len(args) {
				return RuntimeGateOptions{}, errors.New("--service requires a value")
			}
			index++
			options.Service = args[index]
		case "--profile":
			if index+1 >= len(args) {
				return RuntimeGateOptions{}, errors.New("--profile requires a value")
			}
			index++
			options.Profile = args[index]
		case "--render-command":
			if index+1 >= len(args) {
				return RuntimeGateOptions{}, errors.New("--render-command requires a value")
			}
			index++
			options.RenderCommand = args[index]
		case "--render-only":
			options.RenderOnly = true
		case "--":
			options.Argv = append([]string(nil), args[index+1:]...)
			return options, nil
		case "-h", "--help":
			return RuntimeGateOptions{}, errors.New("help")
		default:
			return RuntimeGateOptions{}, fmt.Errorf("unknown argument %q", arg)
		}
	}
	// --render-only exists for custom commands that only need lock-aware
	// Magpie rendering; no child command is required in that mode.
	if options.RenderOnly {
		return options, nil
	}
	return RuntimeGateOptions{}, errors.New("missing -- command")
}

// RunGate CLI entry point for runtime-manager runtime-gate.
func RunGate(cfg Config, args []string) int {
	options, err := parseGateArgs(args)
	if err != nil {
		if err.Error() == "help" {
			fmt.Fprintln(cfg.Stdout, "usage: runtime-manager runtime-gate [--blocked-exit-code N] [--render-command PATH] --service multica|magpie --profile PROFILE [-- COMMAND [ARG...]]")
			fmt.Fprintln(cfg.Stdout, "       --render-only runs only the lock-aware Magpie rendering path and does not require COMMAND")
			return 0
		}
		fmt.Fprintf(cfg.Stderr, "runtime-gate: %v\n", err)
		return 2
	}
	if !validGateService(options.Service) {
		fmt.Fprintln(cfg.Stderr, "runtime-gate: unknown service")
		return 2
	}
	options.Home = cfg.Home
	if options.Stdin == nil {
		options.Stdin = os.Stdin
	}
	if options.Stdout == nil {
		options.Stdout = cfg.Stdout
	}
	if options.Stderr == nil {
		options.Stderr = cfg.Stderr
	}
	return RunRuntimeGate(options)
}

func runtimePendingExists(home string) bool {
	info, err := os.Lstat(RuntimePendingPath(home))
	return err == nil && info.Mode().IsRegular()
}

func runtimeModeSummary(home string) (TakeoverMarker, bool, error) {
	paths := RuntimeContractForHome(home)
	marker, exists, err := LoadTakeoverMarker(paths.Marker)
	if err != nil {
		return TakeoverMarker{}, true, err
	}
	return marker, exists, nil
}

func runtimeHomeJoin(home string, parts ...string) string {
	all := append([]string{home}, parts...)
	return filepath.Join(all...)
}

func runtimeTrimEnvToken(raw string) string {
	return strings.TrimRight(raw, "\r\n")
}
