package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Runtime takeover and run-lock contract shared by serve and the legacy
// entrypoints in later milestone-2 segments.
//
// Both files live inside ~/.multica, which is the baseline Compose mount
// ./data/multica:/home/ubuntu/.multica. That makes them visible to entrypoints
// that do not load docker-compose.web.yml; they never use the host-shared
// ~/.claude or /workspace mounts. The Multica CLI enumerates
// ~/.multica/profiles/* for profiles and does not enumerate arbitrary sibling
// directories, so web-runtime is intentionally kept outside profiles/.
//
// takeover.json is a version 2 per-service ownership marker. Each service
// ("multica" and "magpie") independently records one of:
//
//   - inherited: the service keeps its normal startup path;
//   - takeover:  the service is owned by Web and legacy startup must not start it;
//   - disabled:  the service is explicitly disabled.
//
// A missing marker means both services are inherited. A mode persists across
// restarts and is not reverted when the live lock is released; takeover or
// disabled on one service never constrains the other service. Only the active
// runtime.lock kernel flock is a global mutex: a held lock blocks legacy
// startup for every service and every profile regardless of marker mode.
//
// The marker keeps a single profile object. Its profile semantics are:
//
//  1. When Multica is inherited, the legacy entry keeps its own
//     MULTICA_PROFILE (empty means "main") on the original startup path and
//     never uses the marker's profile for credential selection. A different
//     marker profile is not a conflict here, and a Magpie takeover does not
//     close this Multica path while the lock is idle.
//  2. When Multica is takeover or disabled, switching profiles or releasing
//     the lock never restores legacy login or the daemon. Only in these two
//     modes does a marker profile that differs from the requested legacy
//     profile count as a conflict; the decision includes the recorded value,
//     requested value and a concrete manual recovery action so Web can show
//     "需人工恢复".
//  3. Magpie's mode constrains rendering on the shared tool mount independently
//     of profile; a profile mismatch is never a Magpie conflict. No profile can
//     hold the runtime concurrently while runtime.lock is active.
//
// Malformed or unsupported markers fail closed and require manual recovery
// (repair or restore takeover.json); they are never treated as a fresh first
// run. Segment B/C implement marker writing, lock acquisition and the actual
// entry-point control using these helpers and paths; this package only fixes
// the format, semantics and validation.
const (
	RuntimeContractDirName       = "web-runtime"
	RuntimeTakeoverMarkerName    = "takeover.json"
	RuntimeLockFileName          = "runtime.lock"
	RuntimeModePendingName       = "mode.pending"
	RuntimeProfileCleanupName    = "profile.cleanup"
	RuntimeProfileRecoveryName   = "profile.recovery"
	RuntimeContractOwner         = "multica-web"
	RuntimeTakeoverMarkerVersion = 2

	RuntimeModeInherited = "inherited"
	RuntimeModeTakeover  = "takeover"
	RuntimeModeDisabled  = "disabled"

	// The optional business PAT injection point. The Web Compose overlay
	// mounts ./secrets/web as the whole /run/secrets directory read-only, so a
	// host file ./secrets/web/multica_pat appears as /run/secrets/multica_pat
	// and existing sibling secrets keep working. web-init and first-start
	// initialization still never require, create or rewrite this file, and a
	// Web deployment without a business PAT still starts and serves. In
	// inherited mode the Web service reads the optional file only to report
	// 已配置/未配置 and to perform the same inherited startup login; the value
	// is used in memory and never copied into state.json. Existing bind-mount
	// semantics (mounting over an image directory shadows files in the image)
	// are documented by Docker:
	// https://docs.docker.com/engine/storage/bind-mounts/#bind-mounting-over-existing-data
	RuntimePATSecretName = "multica_pat"
	RuntimePATSecretPath = "/run/secrets/multica_pat"

	maximumRuntimeMarkerLen = 64 * 1024
)

// ErrRuntimeMarkerCorrupt identifies an unreadable, malformed or unsupported
// takeover.json. Callers must stop and ask for manual recovery instead of
// guessing ownership or treating the deployment as a first run.
var ErrRuntimeMarkerCorrupt = errors.New("runtime takeover marker is corrupt; repair or restore takeover.json manually")

// ErrRuntimeProfileRecovery identifies a plaintext-free profile recovery record
// (or a corrupt record file). Login writes profile.recovery before publishing
// the real profile and removes it after commit or a successful rollback; a
// crash in between, a failed rollback or a failed removal enters manual
// recovery, and startup or the old entry seeing the record also enters manual
// recovery for any reason code. A person verifies the profile and deletes the
// record before restarting, so a restart never auto-treats Saved as effective.
var ErrRuntimeProfileRecovery = errors.New("runtime profile requires manual verification")

type RuntimeServiceMarker struct {
	Mode string `json:"mode"`
}

type RuntimeServicesMarker struct {
	Multica RuntimeServiceMarker `json:"multica"`
	Magpie  RuntimeServiceMarker `json:"magpie"`
}

// TakeoverMarker is the fixed version 2 takeover.json payload. Profile scopes
// the marker to one runtime profile.
type TakeoverMarker struct {
	Version  int                   `json:"version"`
	Owner    string                `json:"owner"`
	Profile  string                `json:"profile"`
	Services RuntimeServicesMarker `json:"services"`
}

type RuntimeContractPaths struct {
	Dir      string
	Marker   string
	Lock     string
	Pending  string
	Cleanup  string
	Recovery string
}

// RuntimeContractForHome returns the contract paths underneath the runtime
// profile root (~/.multica) for a given HOME directory.
func RuntimeContractForHome(home string) RuntimeContractPaths {
	dir := filepath.Join(home, ".multica", RuntimeContractDirName)
	return RuntimeContractPaths{
		Dir:      dir,
		Marker:   filepath.Join(dir, RuntimeTakeoverMarkerName),
		Lock:     filepath.Join(dir, RuntimeLockFileName),
		Pending:  filepath.Join(dir, RuntimeModePendingName),
		Cleanup:  filepath.Join(dir, RuntimeProfileCleanupName),
		Recovery: filepath.Join(dir, RuntimeProfileRecoveryName),
	}
}

// RuntimePATHostPath returns the host path that is exposed as
// /run/secrets/multica_pat when secretsDir (usually ./secrets/web) is mounted
// read-only at /run/secrets. The file is optional for Web.
func RuntimePATHostPath(secretsDir string) string {
	return filepath.Join(secretsDir, RuntimePATSecretName)
}

// NewTakeoverMarker returns a valid version 2 marker whose services both use
// the inherited startup path.
func NewTakeoverMarker(profile string) TakeoverMarker {
	return TakeoverMarker{
		Version: RuntimeTakeoverMarkerVersion,
		Owner:   RuntimeContractOwner,
		Profile: profile,
		Services: RuntimeServicesMarker{
			Multica: RuntimeServiceMarker{Mode: RuntimeModeInherited},
			Magpie:  RuntimeServiceMarker{Mode: RuntimeModeInherited},
		},
	}
}

func runtimeMarkerCorrupt(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrRuntimeMarkerCorrupt, fmt.Sprintf(format, args...))
}

func validRuntimeProfile(profile string) bool {
	if profile == "" || profile == "." || profile == ".." || len(profile) > 255 {
		return false
	}
	return !strings.ContainsAny(profile, "/\\\x00")
}

func validRuntimeMode(mode string) bool {
	switch mode {
	case RuntimeModeInherited, RuntimeModeTakeover, RuntimeModeDisabled:
		return true
	default:
		return false
	}
}

func validateRuntimeService(service string) error {
	if service != ServiceMultica && service != ServiceMagpie {
		return fmt.Errorf("unknown runtime service %q", service)
	}
	return nil
}

// Validate checks the fixed version 2 marker structure and mode values.
func (m TakeoverMarker) Validate() error {
	if m.Version != RuntimeTakeoverMarkerVersion {
		return runtimeMarkerCorrupt("unsupported version %d (want %d)", m.Version, RuntimeTakeoverMarkerVersion)
	}
	if m.Owner != RuntimeContractOwner {
		return runtimeMarkerCorrupt("unexpected owner %q (want %q)", m.Owner, RuntimeContractOwner)
	}
	if !validRuntimeProfile(m.Profile) {
		return runtimeMarkerCorrupt("invalid profile name %q", m.Profile)
	}
	if !validRuntimeMode(m.Services.Multica.Mode) {
		return runtimeMarkerCorrupt("service %s mode %q must be %s, %s or %s", ServiceMultica,
			m.Services.Multica.Mode, RuntimeModeInherited, RuntimeModeTakeover, RuntimeModeDisabled)
	}
	if !validRuntimeMode(m.Services.Magpie.Mode) {
		return runtimeMarkerCorrupt("service %s mode %q must be %s, %s or %s", ServiceMagpie,
			m.Services.Magpie.Mode, RuntimeModeInherited, RuntimeModeTakeover, RuntimeModeDisabled)
	}
	return nil
}

// ModeFor returns the persisted mode for one service. The marker must be
// valid; an invalid marker returns an ErrRuntimeMarkerCorrupt error.
func (m TakeoverMarker) ModeFor(service string) (string, error) {
	if err := validateRuntimeService(service); err != nil {
		return "", err
	}
	if err := m.Validate(); err != nil {
		return "", err
	}
	switch service {
	case ServiceMultica:
		return m.Services.Multica.Mode, nil
	case ServiceMagpie:
		return m.Services.Magpie.Mode, nil
	default:
		return "", fmt.Errorf("unknown runtime service %q", service)
	}
}

type markerJSONSchema map[string]markerJSONSchema

var takeoverMarkerSchema = markerJSONSchema{
	"version": nil,
	"owner":   nil,
	"profile": nil,
	"services": markerJSONSchema{
		"multica": markerJSONSchema{"mode": nil},
		"magpie":  markerJSONSchema{"mode": nil},
	},
}

// validateJSONObjectShape walks the token stream before decoding into a
// struct. encoding/json otherwise accepts duplicate keys (last one wins) and
// case-folded field aliases; runtime contract files require fixed spelling and
// unique keys at every level.
func validateJSONObjectShape(decoder *json.Decoder, schema markerJSONSchema, path string, corrupt func(string, ...any) error) error {
	token, err := decoder.Token()
	if err != nil {
		return corrupt("parse: %v", err)
	}
	if schema == nil {
		if _, isDelim := token.(json.Delim); isDelim {
			return corrupt("parse: %s must be a scalar value", path)
		}
		return nil
	}
	delim, ok := token.(json.Delim)
	if !ok || delim != '{' {
		return corrupt("parse: %s must be a JSON object", path)
	}
	seen := map[string]bool{}
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return corrupt("parse: %v", err)
		}
		key, ok := keyToken.(string)
		if !ok {
			return corrupt("parse: %s object key is not a string", path)
		}
		if seen[key] {
			return corrupt("duplicate field %s.%s", path, key)
		}
		seen[key] = true
		fieldSchema, known := schema[key]
		if !known {
			return corrupt("unknown field %s.%s (fixed spelling required)", path, key)
		}
		if err := validateJSONObjectShape(decoder, fieldSchema, path+"."+key, corrupt); err != nil {
			return err
		}
	}
	endToken, err := decoder.Token()
	if err != nil {
		return corrupt("parse: %v", err)
	}
	if endDelim, ok := endToken.(json.Delim); !ok || endDelim != '}' {
		return corrupt("parse: %s object is not closed", path)
	}
	return nil
}

func validateMarkerJSONShape(decoder *json.Decoder, schema markerJSONSchema, path string) error {
	return validateJSONObjectShape(decoder, schema, path, runtimeMarkerCorrupt)
}

// ParseTakeoverMarker strictly parses and validates takeover.json bytes.
// Unknown fields, case-folded aliases, duplicate keys, missing services and
// unsupported versions are corrupt.
func ParseTakeoverMarker(data []byte) (TakeoverMarker, error) {
	shapeDecoder := json.NewDecoder(bytes.NewReader(data))
	if err := validateMarkerJSONShape(shapeDecoder, takeoverMarkerSchema, "marker"); err != nil {
		return TakeoverMarker{}, err
	}
	if _, err := shapeDecoder.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			return TakeoverMarker{}, runtimeMarkerCorrupt("unexpected trailing JSON value")
		}
		return TakeoverMarker{}, runtimeMarkerCorrupt("parse trailing data: %v", err)
	}
	var marker TakeoverMarker
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&marker); err != nil {
		return TakeoverMarker{}, runtimeMarkerCorrupt("parse: %v", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return TakeoverMarker{}, runtimeMarkerCorrupt("unexpected trailing JSON value")
		}
		return TakeoverMarker{}, runtimeMarkerCorrupt("parse trailing data: %v", err)
	}
	if err := marker.Validate(); err != nil {
		return TakeoverMarker{}, err
	}
	return marker, nil
}

// LoadTakeoverMarker reads takeover.json without following symlinks. A missing
// marker returns exists=false and no error (both services inherited). Any
// malformed, unreadable or unsupported marker returns an
// ErrRuntimeMarkerCorrupt error so callers can require manual recovery.
func LoadTakeoverMarker(path string) (marker TakeoverMarker, exists bool, err error) {
	info, lstatErr := os.Lstat(path)
	if lstatErr != nil {
		if errors.Is(lstatErr, os.ErrNotExist) {
			return TakeoverMarker{}, false, nil
		}
		return TakeoverMarker{}, false, runtimeMarkerCorrupt("%s: %v", path, lstatErr)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return TakeoverMarker{}, true, runtimeMarkerCorrupt("%s is a symlink", path)
	}
	if !info.Mode().IsRegular() {
		return TakeoverMarker{}, true, runtimeMarkerCorrupt("%s is not a regular file", path)
	}
	data, readErr := readLimitedFile(path, maximumRuntimeMarkerLen)
	if readErr != nil {
		return TakeoverMarker{}, true, runtimeMarkerCorrupt("%s: %v", path, readErr)
	}
	parsed, parseErr := ParseTakeoverMarker(data)
	if parseErr != nil {
		return TakeoverMarker{}, true, fmt.Errorf("%s: %w", path, parseErr)
	}
	return parsed, true, nil
}

// RuntimeServiceMode returns the effective persisted mode for one service.
// When no marker exists both services are inherited, regardless of the zero
// marker value passed in.
func RuntimeServiceMode(marker TakeoverMarker, exists bool, service string) (string, error) {
	if err := validateRuntimeService(service); err != nil {
		return "", err
	}
	if !exists {
		return RuntimeModeInherited, nil
	}
	return marker.ModeFor(service)
}

// RuntimeStartupDecision is the semantic result for a legacy entry-point
// startup attempt. RecordedProfile is the marker profile (empty when absent),
// RequestedProfile is the normalized legacy MULTICA_PROFILE, and Recovery is
// populated when a profile conflict requires manual recovery.
type RuntimeStartupDecision struct {
	Allowed          bool
	Service          string
	Mode             string
	MarkerExists     bool
	LockActive       bool
	ProfileConflict  bool
	RecordedProfile  string
	RequestedProfile string
	Recovery         string
}

// NormalizeRuntimeProfile applies the legacy entry-point default: an empty
// MULTICA_PROFILE means "main".
func NormalizeRuntimeProfile(profile string) string {
	if profile == "" {
		return "main"
	}
	return profile
}

func runtimeProfileConflictRecovery(recordedProfile, requestedProfile string) string {
	return fmt.Sprintf("manual recovery required: restart the legacy entry with MULTICA_PROFILE=%q to match takeover.json profile %q, or re-verify in Web and explicitly switch to profile %q; editing the marker by hand is not a recovery; switching MULTICA_PROFILE does not restore legacy login/daemon while multica is takeover or disabled",
		recordedProfile, recordedProfile, requestedProfile)
}

// RuntimeLegacyStartupDecision evaluates one legacy entry-point startup
// attempt. lockActive means another live owner holds the global runtime.lock
// flock and blocks every service and profile. For multica, a profile mismatch
// is reported (with recorded value, requested value and recovery action) only
// when multica is takeover or disabled; multica inherited ignores the marker
// profile. Magpie is profile-independent and never reports a profile conflict.
func RuntimeLegacyStartupDecision(marker TakeoverMarker, exists bool, service, requestedProfile string, lockActive bool) (RuntimeStartupDecision, error) {
	if err := validateRuntimeService(service); err != nil {
		return RuntimeStartupDecision{}, err
	}
	mode, err := RuntimeServiceMode(marker, exists, service)
	if err != nil {
		return RuntimeStartupDecision{}, err
	}
	requested := NormalizeRuntimeProfile(requestedProfile)
	decision := RuntimeStartupDecision{
		Service:          service,
		Mode:             mode,
		MarkerExists:     exists,
		LockActive:       lockActive,
		RequestedProfile: requested,
	}
	if exists {
		decision.RecordedProfile = marker.Profile
	}
	if service == ServiceMultica && exists &&
		(mode == RuntimeModeTakeover || mode == RuntimeModeDisabled) &&
		marker.Profile != requested {
		decision.ProfileConflict = true
		decision.Recovery = runtimeProfileConflictRecovery(marker.Profile, requested)
	}
	if lockActive {
		decision.Allowed = false
		return decision, nil
	}
	decision.Allowed = mode == RuntimeModeInherited
	return decision, nil
}

// RuntimeLegacyStartupAllowed is the boolean convenience form of
// RuntimeLegacyStartupDecision for callers that use the default profile.
func RuntimeLegacyStartupAllowed(marker TakeoverMarker, exists bool, service string, lockActive bool) (bool, error) {
	decision, err := RuntimeLegacyStartupDecision(marker, exists, service, "", lockActive)
	if err != nil {
		return false, err
	}
	return decision.Allowed, nil
}
