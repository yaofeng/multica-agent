package web

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/yaofeng/multica-agent/internal/render"
)

const (
	StateVersion        = 1
	maximumStateBytes   = 1 << 20
	maximumLoginHistory = 20
	sealedAlgorithm     = "AES-256-GCM"
	keyCheckPlaintext   = "multica-web-state-key-check:v1"
	keyCheckAADPrefix   = "multica-web:state:v1:key_check"
	credentialAADFormat = "multica-web:credential:v1"

	ServiceMultica = "multica"
	ServiceMagpie  = "magpie"

	ConnectionModeInherited = "inherited"
	ConnectionModeTakeover  = "takeover"
	ConnectionModeDisabled  = "disabled"
)

var (
	ErrStateKey            = errors.New("state master key unavailable")
	ErrStateDecrypt        = errors.New("state decryption failed")
	ErrStateCorrupt        = errors.New("state data invalid")
	ErrStateUnavailable    = errors.New("state unavailable")
	ErrStateVersion        = errors.New("state version unsupported")
	ErrCredentialBinding   = errors.New("credential binding mismatch")
	ErrCredentialImmutable = errors.New("credential version is immutable")
	ErrCredentialMissing   = errors.New("credential unavailable")
	ErrRevisionChanged     = errors.New("state revision changed; reconfirm required")
	credentialFieldRE      = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
)

type SealedValue struct {
	Alg        string `json:"alg"`
	Nonce      string `json:"nonce"`
	Ciphertext string `json:"ciphertext"`
}

// CredentialTarget is the approved canonical target a saved credential is
// bound to. Scheme is http or https, the host is lowercase and canonical, the
// port is explicit (default 80 for http, 443 for https) and PathPrefix is a
// clean absolute prefix without a trailing slash (except "/").
type CredentialTarget struct {
	Scheme     string `json:"scheme"`
	Host       string `json:"host"`
	Port       int    `json:"port"`
	PathPrefix string `json:"path_prefix"`
}

func validTargetScheme(scheme string) bool {
	return scheme == "http" || scheme == "https"
}

// defaultTargetPort returns the canonical default port for an accepted target
// scheme. Callers validate the scheme before relying on the fallback value.
func defaultTargetPort(scheme string) int {
	if scheme == "http" {
		return 80
	}
	return 443
}

func canonicalTargetPath(raw string) (string, error) {
	if raw == "" {
		return "/", nil
	}
	if !strings.HasPrefix(raw, "/") {
		return "", errors.New("target path prefix must be absolute")
	}
	if strings.Contains(raw, "//") {
		return "", errors.New("target path prefix contains an empty segment")
	}
	for _, segment := range strings.Split(strings.TrimPrefix(raw, "/"), "/") {
		if segment == "." || segment == ".." {
			return "", errors.New("target path prefix contains a dot segment")
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "." {
		cleaned = "/"
	}
	if cleaned != "/" {
		cleaned = strings.TrimSuffix(cleaned, "/")
	}
	return cleaned, nil
}

func validTargetHost(host string) bool {
	if host == "" || len(host) > 253 || host != strings.ToLower(host) || strings.HasSuffix(host, ".") {
		return false
	}
	if strings.ContainsAny(host, " \t\r\n/@\\[]") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.String() == host
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
				return false
			}
		}
	}
	return true
}

func (t CredentialTarget) Validate() error {
	if !validTargetScheme(t.Scheme) {
		return errors.New("target scheme must be http or https")
	}
	if !validTargetHost(t.Host) {
		return errors.New("target host is not canonical")
	}
	if t.Port < 1 || t.Port > 65535 {
		return errors.New("target port is invalid")
	}
	canonicalPath, err := canonicalTargetPath(t.PathPrefix)
	if err != nil {
		return err
	}
	if canonicalPath != t.PathPrefix {
		return errors.New("target path prefix is not canonical")
	}
	return nil
}

func (t CredentialTarget) String() string {
	host := t.Host
	if ip := net.ParseIP(host); ip != nil && strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return fmt.Sprintf("%s://%s:%d%s", t.Scheme, host, t.Port, t.PathPrefix)
}

// ParseCredentialTarget normalizes a raw service root URL into the canonical
// target used for credential binding. Only absolute HTTP or HTTPS URLs are
// accepted; userinfo, query strings, fragments, dot segments and empty
// segments are rejected rather than silently normalized.
func ParseCredentialTarget(raw string) (CredentialTarget, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return CredentialTarget{}, errors.New("target is empty")
	}
	parsed, err := url.Parse(text)
	if err != nil {
		return CredentialTarget{}, errors.New("target URL is invalid")
	}
	if parsed.Opaque != "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return CredentialTarget{}, errors.New("target URL has unsupported components")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if !validTargetScheme(scheme) {
		return CredentialTarget{}, errors.New("target scheme must be http or https")
	}
	if parsed.RawPath != "" {
		return CredentialTarget{}, errors.New("target path must not be percent-encoded")
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return CredentialTarget{}, errors.New("target host is missing")
	}
	if strings.HasSuffix(parsed.Host, ":") {
		return CredentialTarget{}, errors.New("target port is invalid")
	}
	port := defaultTargetPort(scheme)
	if portText := parsed.Port(); portText != "" {
		value, convErr := strconv.Atoi(portText)
		if convErr != nil || value < 1 || value > 65535 {
			return CredentialTarget{}, errors.New("target port is invalid")
		}
		port = value
	}
	if ip := net.ParseIP(host); ip != nil {
		host = ip.String()
	}
	prefix, err := canonicalTargetPath(parsed.Path)
	if err != nil {
		return CredentialTarget{}, err
	}
	target := CredentialTarget{Scheme: scheme, Host: host, Port: port, PathPrefix: prefix}
	if err := target.Validate(); err != nil {
		return CredentialTarget{}, err
	}
	return target, nil
}

// CredentialEnvelope is the v1 credential record. Service, field, canonical
// target and immutable credential version are all authenticated as AES-GCM
// additional data; snapshot revision is deliberately not part of the binding.
type CredentialEnvelope struct {
	Service    string           `json:"service"`
	Field      string           `json:"field"`
	Target     CredentialTarget `json:"target"`
	Version    int64            `json:"version"`
	Alg        string           `json:"alg"`
	Nonce      string           `json:"nonce"`
	Ciphertext string           `json:"ciphertext"`
}

func (e CredentialEnvelope) sealed() SealedValue {
	return SealedValue{Alg: e.Alg, Nonce: e.Nonce, Ciphertext: e.Ciphertext}
}

func CredentialID(field string, version int64) string {
	return fmt.Sprintf("%s@%d", field, version)
}

func validCredentialService(service string) bool {
	return service == ServiceMultica || service == ServiceMagpie
}

func validConnectionMode(mode string) bool {
	return mode == ConnectionModeInherited || mode == ConnectionModeTakeover || mode == ConnectionModeDisabled
}

// ConnectionRecord is one independently readable saved or effective connection
// snapshot. Saved and effective records may reference different credential
// versions and targets; the store never rewrites one when the other changes.
type ConnectionRecord struct {
	Target            CredentialTarget `json:"target"`
	Profile           string           `json:"profile,omitempty"`
	DefaultModel      string           `json:"default_model,omitempty"`
	CredentialField   string           `json:"credential_field,omitempty"`
	CredentialVersion int64            `json:"credential_version,omitempty"`
	RecordedAt        string           `json:"recorded_at,omitempty"`
}

func copyConnectionRecord(record *ConnectionRecord) *ConnectionRecord {
	if record == nil {
		return nil
	}
	copied := *record
	return &copied
}

type ServiceConnectionState struct {
	Mode      string            `json:"mode"`
	Saved     *ConnectionRecord `json:"saved,omitempty"`
	Effective *ConnectionRecord `json:"effective,omitempty"`
}

type ConnectionsState struct {
	Multica ServiceConnectionState `json:"multica"`
	Magpie  ServiceConnectionState `json:"magpie"`
}

func copyServiceConnection(state ServiceConnectionState) ServiceConnectionState {
	return ServiceConnectionState{
		Mode:      state.Mode,
		Saved:     copyConnectionRecord(state.Saved),
		Effective: copyConnectionRecord(state.Effective),
	}
}

// SyncConnectionBinding records the Magpie connection a confirmed sync scope
// was bound to. It intentionally stores no key or key hash: a takeover target/
// credential-version change or a mode change makes the scope stale; inherited
// environment key changes are out of scope.
type SyncConnectionBinding struct {
	Mode              string           `json:"mode"`
	Target            CredentialTarget `json:"target"`
	CredentialVersion int64            `json:"credential_version,omitempty"`
}

// ToolBinding records the last verified address binding for one task tool.
// It stores no key or key hash: the current key is always resolved from the
// active Magpie connection when a wrapper process starts. Same-target key
// rotation only advances CredentialVersion; a target/mode change or a failed
// sync invalidates Verified until a new sync readback succeeds.
type ToolBinding struct {
	Tool              string           `json:"tool"`
	Mode              string           `json:"mode"`
	Target            CredentialTarget `json:"target,omitempty"`
	CredentialVersion int64            `json:"credential_version,omitempty"`
	Verified          bool             `json:"verified,omitempty"`
	VerifiedAt        string           `json:"verified_at,omitempty"`
	Reason            string           `json:"reason,omitempty"`
}

type SyncState struct {
	Targets          []string               `json:"targets,omitempty"`
	Contents         []string               `json:"contents,omitempty"`
	ChangeDefault    bool                   `json:"change_default_model,omitempty"`
	DefaultModel     string                 `json:"default_model,omitempty"`
	MCPMode          string                 `json:"mcp_mode,omitempty"`
	MCPServices      []SyncMCPService       `json:"mcp_services,omitempty"`
	MCPManifest      []render.MCPOwnedEntry `json:"mcp_manifest,omitempty"`
	ManagedFields    []string               `json:"managed_fields,omitempty"`
	Connection       *SyncConnectionBinding `json:"connection,omitempty"`
	ConfirmedAt      string                 `json:"confirmed_at,omitempty"`
	ModelsSnapshot   []render.Model         `json:"models_snapshot"`
	LastReconcile    *SyncReconcileRecord   `json:"last_reconcile,omitempty"`
	ClaudeMCPSynced  bool                   `json:"claude_mcp_synced,omitempty"`
	ClaudeMCPBaseURL string                 `json:"claude_mcp_base_url,omitempty"`
	ToolBindings     map[string]ToolBinding `json:"tool_bindings,omitempty"`
}

// SyncReconcileRecord is the persisted outcome of one offline restart
// reconciliation pass. It never contains file contents or credentials.
type SyncReconcileRecord struct {
	At       string           `json:"at,omitempty"`
	Trigger  string           `json:"trigger,omitempty"`
	Status   string           `json:"status,omitempty"`
	Reason   string           `json:"reason,omitempty"`
	NextStep string           `json:"next_step,omitempty"`
	Action   string           `json:"action,omitempty"`
	Items    []SyncItemResult `json:"items,omitempty"`
	Warnings []string         `json:"warnings,omitempty"`
}

// SyncItemResult is the persisted per-tool outcome of one sync write. It never
// contains file contents or credentials.
type SyncItemResult struct {
	Tool               string                    `json:"tool"`
	Result             string                    `json:"result"`
	Class              string                    `json:"class,omitempty"`
	Reason             string                    `json:"reason,omitempty"`
	Files              []string                  `json:"files,omitempty"`
	Restored           bool                      `json:"restored,omitempty"`
	RestoreFailedFiles []string                  `json:"restore_failed_files,omitempty"`
	KeyStatus          string                    `json:"key_status,omitempty"`
	KeyDetail          string                    `json:"key_detail,omitempty"`
	Description        string                    `json:"description,omitempty"`
	NextStep           string                    `json:"next_step,omitempty"`
	Cleanup            []render.CleanupCandidate `json:"cleanup,omitempty"`
}

type ResultSummary struct {
	At                string           `json:"at"`
	Status            string           `json:"status"`
	Detail            string           `json:"detail,omitempty"`
	CredentialVersion int64            `json:"credential_version,omitempty"`
	Pending           bool             `json:"pending,omitempty"`
	Targets           []string         `json:"targets,omitempty"`
	Contents          []string         `json:"contents,omitempty"`
	Items             []SyncItemResult `json:"items,omitempty"`
}

// WorkspaceSelection is a Web-confirmed default workspace bound to the
// connection context it was confirmed for. Any target, profile, mode or
// credential-version change makes the recorded value stale and unusable.
type WorkspaceSelection struct {
	Value             string           `json:"value"`
	Mode              string           `json:"mode"`
	Target            CredentialTarget `json:"target"`
	Profile           string           `json:"profile"`
	CredentialVersion int64            `json:"credential_version,omitempty"`
	ConfirmedAt       string           `json:"confirmed_at,omitempty"`
}

type RuntimeState struct {
	LastStartedAt string `json:"last_started_at,omitempty"`
	// DefaultWorkspace is the legacy unbound field written by earlier builds.
	// It is parsed for compatibility only, ignored, and cleared on read/write
	// so an old auto-selected value can never be treated as a confirmed choice.
	DefaultWorkspace string              `json:"default_workspace,omitempty"`
	Workspace        *WorkspaceSelection `json:"workspace,omitempty"`
	// DeviceName is the Web-managed override for the daemon --device-name.
	// Empty means the startup configuration default (MULTICA_DAEMON_DEVICE_NAME
	// or the host-derived default) remains in effect.
	DeviceName string `json:"device_name,omitempty"`
}

type State struct {
	Version     int                           `json:"version"`
	Revision    int64                         `json:"revision"`
	UpdatedAt   string                        `json:"updated_at"`
	KeyCheck    SealedValue                   `json:"key_check"`
	Runtime     RuntimeState                  `json:"runtime"`
	Connections ConnectionsState              `json:"connections"`
	Credentials map[string]CredentialEnvelope `json:"credentials"`
	Sync        SyncState                     `json:"sync"`
	// CredentialVersionCounter is the persistent monotonic upper bound used
	// when allocating a new Multica PAT version. Credential deletion (clear or
	// restore to inherited) never resets it.
	CredentialVersionCounter int64           `json:"credential_version_counter,omitempty"`
	LastLogin                *ResultSummary  `json:"last_login,omitempty"`
	LastSync                 *ResultSummary  `json:"last_sync,omitempty"`
	LoginHistory             []ResultSummary `json:"login_history,omitempty"`
}

// Store owns one versioned state.json snapshot. Every read and write verifies
// the master key, key check and all sealed credentials under an OS file lock
// before any replacement, so a missing/wrong key or damaged snapshot can never
// be overwritten silently.
type Store struct {
	path    string
	keyFile string
	now     func() time.Time
	mu      sync.Mutex
	// beforeWriteState is an optional test seam invoked immediately before a
	// snapshot write; returning an error aborts without touching state.json.
	beforeWriteState func(*State) error
}

func NewStore(path, keyFile string, now func() time.Time) *Store {
	if now == nil {
		now = time.Now
	}
	return &Store{path: path, keyFile: keyFile, now: now}
}

func newState(now time.Time, key []byte) (*State, error) {
	check, err := sealValue(key, []byte(keyCheckPlaintext), keyCheckAADPrefix)
	if err != nil {
		return nil, err
	}
	state := &State{
		Version:   StateVersion,
		Revision:  1,
		UpdatedAt: now.UTC().Format(time.RFC3339Nano),
		KeyCheck:  check,
		Runtime:   RuntimeState{LastStartedAt: now.UTC().Format(time.RFC3339Nano)},
		Connections: ConnectionsState{
			Multica: ServiceConnectionState{Mode: ConnectionModeInherited},
			Magpie:  ServiceConnectionState{Mode: ConnectionModeInherited},
		},
		Credentials: map[string]CredentialEnvelope{},
	}
	return state, nil
}

func sealValue(key, plaintext []byte, aad string) (SealedValue, error) {
	if len(key) != masterKeyBytes {
		return SealedValue{}, ErrStateKey
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return SealedValue{}, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return SealedValue{}, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return SealedValue{}, err
	}
	ciphertext := gcm.Seal(nil, nonce, plaintext, []byte(aad))
	return SealedValue{
		Alg:        sealedAlgorithm,
		Nonce:      base64.StdEncoding.EncodeToString(nonce),
		Ciphertext: base64.StdEncoding.EncodeToString(ciphertext),
	}, nil
}

func openValue(key []byte, sealed SealedValue, aad string) ([]byte, error) {
	if sealed.Alg != sealedAlgorithm {
		return nil, ErrStateDecrypt
	}
	nonce, err := base64.StdEncoding.DecodeString(sealed.Nonce)
	if err != nil || len(nonce) == 0 {
		return nil, ErrStateDecrypt
	}
	ciphertext, err := base64.StdEncoding.DecodeString(sealed.Ciphertext)
	if err != nil || len(ciphertext) == 0 {
		return nil, ErrStateDecrypt
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, ErrStateKey
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, ErrStateDecrypt
	}
	if len(nonce) != gcm.NonceSize() {
		return nil, ErrStateDecrypt
	}
	plaintext, err := gcm.Open(nil, nonce, ciphertext, []byte(aad))
	if err != nil {
		return nil, ErrStateDecrypt
	}
	return plaintext, nil
}

type credentialAADPayload struct {
	Format  string           `json:"format"`
	Service string           `json:"service"`
	Field   string           `json:"field"`
	Target  CredentialTarget `json:"target"`
	Version int64            `json:"version"`
}

func credentialAAD(service, field string, target CredentialTarget, version int64) (string, error) {
	raw, err := json.Marshal(credentialAADPayload{
		Format:  credentialAADFormat,
		Service: service,
		Field:   field,
		Target:  target,
		Version: version,
	})
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func validateWorkspaceSelection(selection *WorkspaceSelection) error {
	if selection == nil {
		return nil
	}
	if strings.TrimSpace(selection.Value) == "" || strings.TrimSpace(selection.Value) != selection.Value {
		return fmt.Errorf("%w: workspace selection value", ErrStateCorrupt)
	}
	if !validConnectionMode(selection.Mode) || selection.Mode == ConnectionModeDisabled {
		return fmt.Errorf("%w: workspace selection mode", ErrStateCorrupt)
	}
	if err := selection.Target.Validate(); err != nil {
		return fmt.Errorf("%w: workspace selection target", ErrStateCorrupt)
	}
	if !validRuntimeProfile(selection.Profile) {
		return fmt.Errorf("%w: workspace selection profile", ErrStateCorrupt)
	}
	switch selection.Mode {
	case ConnectionModeTakeover:
		if selection.CredentialVersion <= 0 {
			return fmt.Errorf("%w: workspace selection credential version", ErrStateCorrupt)
		}
	case ConnectionModeInherited:
		if selection.CredentialVersion != 0 {
			return fmt.Errorf("%w: workspace selection credential version", ErrStateCorrupt)
		}
	}
	if selection.ConfirmedAt != "" {
		if _, err := time.Parse(time.RFC3339Nano, selection.ConfirmedAt); err != nil {
			return fmt.Errorf("%w: workspace selection timestamp", ErrStateCorrupt)
		}
	}
	return nil
}

func validateConnectionRecord(service string, record *ConnectionRecord, credentials map[string]CredentialEnvelope) error {
	if record == nil {
		return nil
	}
	if err := record.Target.Validate(); err != nil {
		return fmt.Errorf("%w: connection target: %v", ErrStateCorrupt, err)
	}
	if record.RecordedAt != "" {
		if _, err := time.Parse(time.RFC3339Nano, record.RecordedAt); err != nil {
			return fmt.Errorf("%w: connection timestamp", ErrStateCorrupt)
		}
	}
	if record.CredentialField == "" {
		if record.CredentialVersion != 0 {
			return fmt.Errorf("%w: credential version without field", ErrStateCorrupt)
		}
		return nil
	}
	if !credentialFieldRE.MatchString(record.CredentialField) || record.CredentialVersion <= 0 {
		return fmt.Errorf("%w: invalid connection credential reference", ErrStateCorrupt)
	}
	id := CredentialID(record.CredentialField, record.CredentialVersion)
	envelope, ok := credentials[id]
	if !ok {
		return fmt.Errorf("%w: connection references missing credential %s", ErrCredentialBinding, id)
	}
	if envelope.Service != service || envelope.Field != record.CredentialField ||
		envelope.Version != record.CredentialVersion || envelope.Target != record.Target {
		return fmt.Errorf("%w: connection credential %s does not match service, target or version", ErrCredentialBinding, id)
	}
	return nil
}

func validateServiceConnection(service string, connection ServiceConnectionState, credentials map[string]CredentialEnvelope) error {
	if !validConnectionMode(connection.Mode) {
		return fmt.Errorf("%w: invalid connection mode", ErrStateCorrupt)
	}
	if err := validateConnectionRecord(service, connection.Saved, credentials); err != nil {
		return err
	}
	if err := validateConnectionRecord(service, connection.Effective, credentials); err != nil {
		return err
	}
	return nil
}

func parseState(raw []byte, key []byte) (*State, error) {
	// Classify the version from the complete JSON document before applying the
	// strict v1 schema. A future version may legitimately add or reshape fields;
	// it must be reported as unsupported rather than as corrupt data.
	var header struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(raw, &header); err != nil {
		return nil, ErrStateCorrupt
	}
	if header.Version > StateVersion {
		return nil, fmt.Errorf("%w: %w: unsupported version %d", ErrStateCorrupt, ErrStateVersion, header.Version)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var state State
	if err := decoder.Decode(&state); err != nil {
		return nil, ErrStateCorrupt
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, ErrStateCorrupt
	}
	if state.Version != StateVersion || state.Revision < 1 || state.UpdatedAt == "" || state.Credentials == nil {
		return nil, ErrStateCorrupt
	}
	check, err := openValue(key, state.KeyCheck, keyCheckAADPrefix)
	if err != nil || string(check) != keyCheckPlaintext {
		return nil, ErrStateDecrypt
	}
	for mapKey, envelope := range state.Credentials {
		if !validCredentialService(envelope.Service) || !credentialFieldRE.MatchString(envelope.Field) ||
			envelope.Version <= 0 || mapKey != CredentialID(envelope.Field, envelope.Version) {
			return nil, ErrStateCorrupt
		}
		if err := envelope.Target.Validate(); err != nil {
			return nil, ErrStateCorrupt
		}
		aad, err := credentialAAD(envelope.Service, envelope.Field, envelope.Target, envelope.Version)
		if err != nil {
			return nil, ErrStateCorrupt
		}
		if _, err := openValue(key, envelope.sealed(), aad); err != nil {
			return nil, ErrStateDecrypt
		}
	}
	if err := validateServiceConnection(ServiceMultica, state.Connections.Multica, state.Credentials); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStateCorrupt, err)
	}
	if err := validateServiceConnection(ServiceMagpie, state.Connections.Magpie, state.Credentials); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStateCorrupt, err)
	}
	if err := validateWorkspaceSelection(state.Runtime.Workspace); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStateCorrupt, err)
	}
	if err := validateRuntimeDeviceName(state.Runtime.DeviceName); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStateCorrupt, err)
	}
	if err := validateSyncState(state.Sync); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStateCorrupt, err)
	}
	if state.CredentialVersionCounter < 0 {
		return nil, fmt.Errorf("%w: credential version counter", ErrStateCorrupt)
	}
	for _, summary := range state.LoginHistory {
		if summary.CredentialVersion < 0 {
			return nil, fmt.Errorf("%w: login history credential version", ErrStateCorrupt)
		}
	}
	// A legacy snapshot without the persistent counter initializes it from the
	// highest version visible in credentials, connection records, workspace
	// selection and login summaries so clearing credentials never reuses one.
	if storedMax := maxStoredCredentialVersion(&state); state.CredentialVersionCounter < storedMax {
		state.CredentialVersionCounter = storedMax
	}
	// Drop the legacy unbound field from the in-memory snapshot so later
	// writes remove it and no caller can accidentally reuse it.
	state.Runtime.DefaultWorkspace = ""
	return &state, nil
}

func (s *Store) lock(nonBlocking bool) (*os.File, error) {
	lockPath := s.path + ".lock"
	if info, err := os.Lstat(lockPath); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, ErrStateUnavailable
	}
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, ErrStateUnavailable
	}
	flags := syscall.LOCK_EX
	if nonBlocking {
		flags |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(file.Fd()), flags); err != nil {
		_ = file.Close()
		return nil, ErrStateUnavailable
	}
	return file, nil
}

func unlock(file *os.File) {
	if file == nil {
		return
	}
	_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	_ = file.Close()
}

func (s *Store) withLockedMode(fn func(key []byte) error, nonBlocking bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ensurePrivateDir(filepath.Dir(s.path)); err != nil {
		return fmt.Errorf("%w: state directory", ErrStateUnavailable)
	}
	lockFile, err := s.lock(nonBlocking)
	if err != nil {
		return err
	}
	defer unlock(lockFile)
	key, err := LoadMasterKey(s.keyFile)
	if err != nil {
		return fmt.Errorf("%w: master key", ErrStateKey)
	}
	return fn(key)
}

func (s *Store) withLocked(fn func(key []byte) error) error {
	return s.withLockedMode(fn, false)
}

func (s *Store) readStateLocked(key []byte) (*State, error) {
	raw, err := readLimitedFile(s.path, maximumStateBytes)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, os.ErrNotExist
		}
		return nil, fmt.Errorf("%w: %v", ErrStateUnavailable, err)
	}
	return parseState(raw, key)
}

func (s *Store) writeStateLocked(state *State) error {
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return ErrStateCorrupt
	}
	if s.beforeWriteState != nil {
		if err := s.beforeWriteState(state); err != nil {
			return err
		}
	}
	raw = append(raw, '\n')
	if err := writePrivateFileAtomic(s.path, raw); err != nil {
		return fmt.Errorf("%w: write", ErrStateUnavailable)
	}
	return nil
}

// Start creates state.json on first start, or verifies the existing snapshot
// and records this startup. The startup lock is non-blocking so contention
// degrades the admin entry to read-only instead of delaying the listener. On
// any key/decryption/corruption/version/lock failure it returns an error
// without modifying the file.
func (s *Store) Start() error {
	return s.withLockedMode(func(key []byte) error {
		now := s.now()
		state, err := s.readStateLocked(key)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			state, err = newState(now, key)
			if err != nil {
				return ErrStateDecrypt
			}
			return s.writeStateLocked(state)
		}
		state.Runtime.LastStartedAt = now.UTC().Format(time.RFC3339Nano)
		state.Revision++
		state.UpdatedAt = now.UTC().Format(time.RFC3339Nano)
		return s.writeStateLocked(state)
	}, true)
}

// StartUnregistered verifies an existing snapshot (master key, decryption,
// integrity and version) without recording this startup, changing the
// revision/timestamps or rewriting the file. A missing snapshot is still
// created as on a normal first start. The returned bool reports creation.
func (s *Store) StartUnregistered() (bool, error) {
	created := false
	err := s.withLockedMode(func(key []byte) error {
		state, err := s.readStateLocked(key)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			state, err = newState(s.now(), key)
			if err != nil {
				return ErrStateDecrypt
			}
			if err := s.writeStateLocked(state); err != nil {
				return err
			}
			created = true
			return nil
		}
		if state == nil {
			return ErrStateCorrupt
		}
		return nil
	}, true)
	return created, err
}

func copyState(state *State) State {
	copied := *state
	copied.Connections = ConnectionsState{
		Multica: copyServiceConnection(state.Connections.Multica),
		Magpie:  copyServiceConnection(state.Connections.Magpie),
	}
	copied.Credentials = make(map[string]CredentialEnvelope, len(state.Credentials))
	for key, envelope := range state.Credentials {
		copied.Credentials[key] = envelope
	}
	if state.Runtime.Workspace != nil {
		workspace := *state.Runtime.Workspace
		copied.Runtime.Workspace = &workspace
	} else {
		copied.Runtime.Workspace = nil
	}
	copied.Sync = copySyncState(state.Sync)
	if state.LastLogin != nil {
		lastLogin := copyResultSummary(*state.LastLogin)
		copied.LastLogin = &lastLogin
	}
	if state.LastSync != nil {
		lastSync := copyResultSummary(*state.LastSync)
		copied.LastSync = &lastSync
	}
	copied.LoginHistory = make([]ResultSummary, len(state.LoginHistory))
	for index, summary := range state.LoginHistory {
		copied.LoginHistory[index] = copyResultSummary(summary)
	}
	return copied
}

func copySyncState(sync SyncState) SyncState {
	copied := SyncState{
		Targets:          append([]string(nil), sync.Targets...),
		Contents:         append([]string(nil), sync.Contents...),
		ChangeDefault:    sync.ChangeDefault,
		DefaultModel:     sync.DefaultModel,
		MCPMode:          sync.MCPMode,
		MCPServices:      copySyncMCPServices(sync.MCPServices),
		MCPManifest:      append([]render.MCPOwnedEntry(nil), sync.MCPManifest...),
		ManagedFields:    append([]string(nil), sync.ManagedFields...),
		ConfirmedAt:      sync.ConfirmedAt,
		ModelsSnapshot:   copyRenderModels(sync.ModelsSnapshot),
		ClaudeMCPSynced:  sync.ClaudeMCPSynced,
		ClaudeMCPBaseURL: sync.ClaudeMCPBaseURL,
	}
	if sync.Connection != nil {
		connection := *sync.Connection
		copied.Connection = &connection
	}
	copied.LastReconcile = copySyncReconcileRecord(sync.LastReconcile)
	if len(sync.ToolBindings) > 0 {
		copied.ToolBindings = make(map[string]ToolBinding, len(sync.ToolBindings))
		for tool, binding := range sync.ToolBindings {
			copied.ToolBindings[tool] = binding
		}
	}
	return copied
}

func copyRenderModels(models []render.Model) []render.Model {
	if models == nil {
		return nil
	}
	copied := make([]render.Model, len(models))
	for index, model := range models {
		var input []string
		if model.Input != nil {
			input = append([]string{}, model.Input...)
		}
		copied[index] = render.Model{ID: model.ID, Input: input}
		if model.DisplayName != nil {
			value := *model.DisplayName
			copied[index].DisplayName = &value
		}
		if model.ContextWindow != nil {
			value := *model.ContextWindow
			copied[index].ContextWindow = &value
		}
		if model.MaxTokens != nil {
			value := *model.MaxTokens
			copied[index].MaxTokens = &value
		}
	}
	return copied
}

func copySyncReconcileRecord(record *SyncReconcileRecord) *SyncReconcileRecord {
	if record == nil {
		return nil
	}
	copied := *record
	copied.Items = cloneSyncItemResults(record.Items)
	copied.Warnings = append([]string(nil), record.Warnings...)
	return &copied
}

func copySyncItemResult(item SyncItemResult) SyncItemResult {
	copied := item
	copied.Files = append([]string(nil), item.Files...)
	copied.RestoreFailedFiles = append([]string(nil), item.RestoreFailedFiles...)
	copied.Cleanup = append([]render.CleanupCandidate(nil), item.Cleanup...)
	return copied
}

func copyResultSummary(summary ResultSummary) ResultSummary {
	copied := summary
	copied.Targets = append([]string(nil), summary.Targets...)
	copied.Contents = append([]string(nil), summary.Contents...)
	if len(summary.Items) > 0 {
		copied.Items = make([]SyncItemResult, len(summary.Items))
		for index, item := range summary.Items {
			copied.Items[index] = copySyncItemResult(item)
		}
	}
	return copied
}

// maxStoredCredentialVersion returns the highest credential version found in
// persisted credentials and every stored record/summary that references one.
func maxStoredCredentialVersion(state *State) int64 {
	maxVersion := int64(0)
	bump := func(version int64) {
		if version > maxVersion {
			maxVersion = version
		}
	}
	for _, envelope := range state.Credentials {
		bump(envelope.Version)
	}
	for _, connection := range []ServiceConnectionState{state.Connections.Multica, state.Connections.Magpie} {
		if connection.Saved != nil {
			bump(connection.Saved.CredentialVersion)
		}
		if connection.Effective != nil {
			bump(connection.Effective.CredentialVersion)
		}
	}
	if state.Runtime.Workspace != nil {
		bump(state.Runtime.Workspace.CredentialVersion)
	}
	if state.LastLogin != nil {
		bump(state.LastLogin.CredentialVersion)
	}
	if state.LastSync != nil {
		bump(state.LastSync.CredentialVersion)
	}
	if state.Sync.Connection != nil {
		bump(state.Sync.Connection.CredentialVersion)
	}
	for _, binding := range state.Sync.ToolBindings {
		bump(binding.CredentialVersion)
	}
	for _, summary := range state.LoginHistory {
		bump(summary.CredentialVersion)
	}
	return maxVersion
}

func appendLoginSummary(state *State, summary *ResultSummary) {
	if summary == nil {
		state.LastLogin = nil
		return
	}
	copied := *summary
	state.LastLogin = &copied
	state.LoginHistory = append(state.LoginHistory, copied)
	if len(state.LoginHistory) > maximumLoginHistory {
		state.LoginHistory = append([]ResultSummary(nil), state.LoginHistory[len(state.LoginHistory)-maximumLoginHistory:]...)
	}
	if copied.CredentialVersion > state.CredentialVersionCounter {
		state.CredentialVersionCounter = copied.CredentialVersion
	}
}

func (s *Store) Snapshot() (State, error) {
	return s.snapshotWithMode(false)
}

// preflightSnapshot reads a verifiable snapshot without blocking on the state
// lock. Startup uses it only to compare marker and state modes before Start
// records a new startup revision; lock contention is left to Start's normal
// read-only degradation path.
func (s *Store) preflightSnapshot() (State, error) {
	return s.snapshotWithMode(true)
}

func (s *Store) snapshotWithMode(nonBlocking bool) (State, error) {
	var snapshot State
	err := s.withLockedMode(func(key []byte) error {
		state, err := s.readStateLocked(key)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("%w: state file missing", ErrStateUnavailable)
			}
			return err
		}
		snapshot = copyState(state)
		return nil
	}, nonBlocking)
	if err != nil {
		return State{}, err
	}
	return snapshot, nil
}

// UpdateWithKey runs fn under the snapshot lock after verifying the master key
// and snapshot integrity, then atomically writes the resulting snapshot. fn
// receives the decrypted master key so callers can seal credentials in the same
// snapshot update. On any error nothing is written.
func (s *Store) UpdateWithKey(fn func(key []byte, state *State) error) error {
	return s.updateWithKeyIfRevision(0, fn)
}

// UpdateWithKeyIfRevision commits only when the stored snapshot is still at
// expectedRevision; otherwise it returns ErrRevisionChanged without writing.
func (s *Store) UpdateWithKeyIfRevision(expectedRevision int64, fn func(key []byte, state *State) error) error {
	if expectedRevision <= 0 {
		return errors.New("expected revision must be positive")
	}
	return s.updateWithKeyIfRevision(expectedRevision, fn)
}

func (s *Store) updateWithKeyIfRevision(expectedRevision int64, fn func(key []byte, state *State) error) error {
	return s.withLocked(func(key []byte) error {
		state, err := s.readStateLocked(key)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("%w: state file missing", ErrStateUnavailable)
			}
			return err
		}
		if expectedRevision > 0 && state.Revision != expectedRevision {
			return ErrRevisionChanged
		}
		if err := fn(key, state); err != nil {
			return err
		}
		if err := validateServiceConnection(ServiceMultica, state.Connections.Multica, state.Credentials); err != nil {
			return fmt.Errorf("%w: %w", ErrStateCorrupt, err)
		}
		if err := validateServiceConnection(ServiceMagpie, state.Connections.Magpie, state.Credentials); err != nil {
			return fmt.Errorf("%w: %w", ErrStateCorrupt, err)
		}
		state.Revision++
		state.UpdatedAt = s.now().UTC().Format(time.RFC3339Nano)
		return s.writeStateLocked(state)
	})
}

// Update runs a snapshot mutation without needing the master key directly.
func (s *Store) Update(fn func(state *State) error) error {
	return s.UpdateWithKey(func(_ []byte, state *State) error { return fn(state) })
}

// PutLastLogin persists a sanitized login result summary. A nil summary clears
// the record.
func (s *Store) PutLastLogin(summary *ResultSummary) error {
	return s.Update(func(state *State) error {
		if summary == nil {
			state.LastLogin = nil
			return nil
		}
		appendLoginSummary(state, summary)
		return nil
	})
}

// PutWorkspaceSelection persists a Web-confirmed workspace choice bound to
// its target, profile, mode and credential version. A nil selection clears it.
func (s *Store) PutWorkspaceSelection(selection *WorkspaceSelection) error {
	return s.Update(func(state *State) error {
		if selection == nil {
			state.Runtime.Workspace = nil
			return nil
		}
		copied := *selection
		state.Runtime.Workspace = &copied
		return nil
	})
}

func validateSyncState(sync SyncState) error {
	if sync.Connection != nil {
		switch sync.Connection.Mode {
		case ConnectionModeInherited, ConnectionModeTakeover:
			if err := sync.Connection.Target.Validate(); err != nil {
				return err
			}
		default:
			return errors.New("sync connection mode is invalid")
		}
		switch sync.Connection.Mode {
		case ConnectionModeTakeover:
			if sync.Connection.CredentialVersion <= 0 {
				return errors.New("sync connection credential version")
			}
		case ConnectionModeInherited:
			if sync.Connection.CredentialVersion != 0 {
				return errors.New("sync connection credential version")
			}
		}
	}
	if sync.ConfirmedAt != "" {
		if _, err := time.Parse(time.RFC3339Nano, sync.ConfirmedAt); err != nil {
			return errors.New("sync confirmed timestamp")
		}
	}
	for _, tool := range []string{"dsh", "codex"} {
		binding, ok := sync.ToolBindings[tool]
		if !ok {
			continue
		}
		if err := validateToolBinding(tool, binding); err != nil {
			return err
		}
	}
	for tool := range sync.ToolBindings {
		if tool != "dsh" && tool != "codex" {
			return errors.New("sync tool binding tool is invalid")
		}
	}
	if sync.ClaudeMCPBaseURL != "" {
		if err := validateClaudeMCPBaseURL(sync.ClaudeMCPBaseURL); err != nil {
			return err
		}
	}
	if sync.ClaudeMCPSynced && sync.ClaudeMCPBaseURL == "" {
		return errors.New("claude mcp sync marker missing base url")
	}
	if sync.MCPMode != "" {
		switch sync.MCPMode {
		case "all", "custom":
		default:
			return errors.New("sync mcp mode is invalid")
		}
		seenMCP := make(map[string]bool, len(sync.MCPServices))
		for _, service := range sync.MCPServices {
			if err := validateSyncMCPService(service); err != nil {
				return err
			}
			if seenMCP[service.Name] {
				return errors.New("sync mcp service is duplicated")
			}
			seenMCP[service.Name] = true
		}
	}
	for _, entry := range sync.MCPManifest {
		if entry.Tool != "dsh" && entry.Tool != "codex" && entry.Tool != "claude" {
			return errors.New("sync mcp manifest tool is invalid")
		}
		if strings.TrimSpace(entry.File) == "" || strings.TrimSpace(entry.Service) == "" || strings.TrimSpace(entry.Fingerprint) == "" {
			return errors.New("sync mcp manifest entry is invalid")
		}
	}
	if sync.LastReconcile != nil {
		rec := sync.LastReconcile
		if rec.At != "" {
			if _, err := time.Parse(time.RFC3339Nano, rec.At); err != nil {
				return errors.New("sync reconcile timestamp")
			}
		}
		switch rec.Trigger {
		case "", "startup", "manual_retry":
		default:
			return errors.New("sync reconcile trigger")
		}
		switch rec.Status {
		case "", "running", "ok", "unchanged", "partial", "failed", "skipped":
		default:
			return errors.New("sync reconcile status")
		}
		switch rec.Action {
		case "", "retry", "preview":
		default:
			return errors.New("sync reconcile action")
		}
	}
	return nil
}

func validateToolBinding(tool string, binding ToolBinding) error {
	if binding.Tool != tool {
		return errors.New("sync tool binding tool mismatch")
	}
	switch binding.Mode {
	case ConnectionModeInherited, ConnectionModeTakeover:
		if err := binding.Target.Validate(); err != nil {
			return err
		}
	default:
		return errors.New("sync tool binding mode is invalid")
	}
	if binding.Mode == ConnectionModeTakeover && binding.CredentialVersion <= 0 {
		return errors.New("sync tool binding credential version")
	}
	if binding.Mode == ConnectionModeInherited && binding.CredentialVersion != 0 {
		return errors.New("sync tool binding credential version")
	}
	if binding.VerifiedAt != "" {
		if _, err := time.Parse(time.RFC3339Nano, binding.VerifiedAt); err != nil {
			return errors.New("sync tool binding timestamp")
		}
	}
	if len(binding.Reason) > 512 {
		return errors.New("sync tool binding reason too long")
	}
	return nil
}

func validateClaudeMCPBaseURL(raw string) error {
	if strings.TrimSpace(raw) != raw || strings.HasSuffix(raw, "/") {
		return errors.New("claude mcp base url is not normalized")
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Opaque != "" || parsed.User != nil || parsed.Host == "" || parsed.Hostname() == "" {
		return errors.New("claude mcp base url is invalid")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return errors.New("claude mcp base url is invalid")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return errors.New("claude mcp base url is invalid")
	}
	return nil
}

// PutLastSync persists a sanitized sync result summary. A nil summary clears
// the record. Pending summaries are stored before the first tool file write
// and replaced with the real result when the operation finishes.
func (s *Store) PutLastSync(summary *ResultSummary) error {
	return s.Update(func(state *State) error {
		if summary == nil {
			state.LastSync = nil
			return nil
		}
		copied := copyResultSummary(*summary)
		state.LastSync = &copied
		return nil
	})
}

// PutCredential seals a synthetic or user-supplied credential under its
// service, canonical target and immutable credential version. An existing
// credential version is never overwritten; a newer version is required.
func (s *Store) PutCredential(service, field string, target CredentialTarget, version int64, plaintext []byte) error {
	if !validCredentialService(service) {
		return fmt.Errorf("%w: unknown service", ErrCredentialBinding)
	}
	if !credentialFieldRE.MatchString(field) || version <= 0 {
		return ErrStateCorrupt
	}
	if err := target.Validate(); err != nil {
		return fmt.Errorf("%w: target: %v", ErrCredentialBinding, err)
	}
	return s.withLocked(func(key []byte) error {
		state, err := s.readStateLocked(key)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("%w: state file missing", ErrStateUnavailable)
			}
			return err
		}
		maxVersion := int64(0)
		for _, envelope := range state.Credentials {
			if envelope.Field != field {
				continue
			}
			if envelope.Service != service {
				return fmt.Errorf("%w: field %s is bound to another service", ErrCredentialBinding, field)
			}
			if envelope.Version > maxVersion {
				maxVersion = envelope.Version
			}
		}
		id := CredentialID(field, version)
		if _, exists := state.Credentials[id]; exists {
			return fmt.Errorf("%w: credential %s version %d already exists", ErrCredentialImmutable, field, version)
		}
		if version <= maxVersion {
			return fmt.Errorf("%w: credential %s version %d must be newer than %d", ErrCredentialImmutable, field, version, maxVersion)
		}
		aad, err := credentialAAD(service, field, target, version)
		if err != nil {
			return ErrStateCorrupt
		}
		sealed, err := sealValue(key, plaintext, aad)
		if err != nil {
			return ErrStateDecrypt
		}
		state.Credentials[id] = CredentialEnvelope{
			Service:    service,
			Field:      field,
			Target:     target,
			Version:    version,
			Alg:        sealed.Alg,
			Nonce:      sealed.Nonce,
			Ciphertext: sealed.Ciphertext,
		}
		if version > state.CredentialVersionCounter {
			state.CredentialVersionCounter = version
		}
		state.Revision++
		state.UpdatedAt = s.now().UTC().Format(time.RFC3339Nano)
		return s.writeStateLocked(state)
	})
}

// GetCredential decrypts a credential only when the expected service, target
// and immutable credential version match the stored envelope.
func (s *Store) GetCredential(field, service string, target CredentialTarget, version int64) ([]byte, error) {
	if !validCredentialService(service) || !credentialFieldRE.MatchString(field) || version <= 0 {
		return nil, fmt.Errorf("%w: invalid credential binding", ErrCredentialBinding)
	}
	if err := target.Validate(); err != nil {
		return nil, fmt.Errorf("%w: target", ErrCredentialBinding)
	}
	var plaintext []byte
	err := s.withLocked(func(key []byte) error {
		state, err := s.readStateLocked(key)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("%w: state file missing", ErrStateUnavailable)
			}
			return err
		}
		id := CredentialID(field, version)
		envelope, ok := state.Credentials[id]
		if !ok {
			for _, candidate := range state.Credentials {
				if candidate.Field == field {
					return fmt.Errorf("%w: credential %s version %d does not match stored versions", ErrCredentialBinding, field, version)
				}
			}
			return fmt.Errorf("%w: credential %s version %d not found", ErrCredentialMissing, field, version)
		}
		if envelope.Service != service || envelope.Field != field ||
			envelope.Version != version || envelope.Target != target {
			return fmt.Errorf("%w: credential does not match service, target or version", ErrCredentialBinding)
		}
		aad, err := credentialAAD(envelope.Service, envelope.Field, envelope.Target, envelope.Version)
		if err != nil {
			return ErrStateCorrupt
		}
		plaintext, err = openValue(key, envelope.sealed(), aad)
		return err
	})
	if err != nil {
		return nil, err
	}
	return plaintext, nil
}

// PutConnectionState stores one service's independent saved/effective records
// and mode under the state lock. Stored credential references must already
// exist with the same service, target and credential version.
func (s *Store) PutConnectionState(service string, connection ServiceConnectionState) error {
	if service != ServiceMultica && service != ServiceMagpie {
		return fmt.Errorf("%w: unknown service", ErrStateCorrupt)
	}
	return s.withLocked(func(key []byte) error {
		state, err := s.readStateLocked(key)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("%w: state file missing", ErrStateUnavailable)
			}
			return err
		}
		if err := validateServiceConnection(service, connection, state.Credentials); err != nil {
			return err
		}
		copied := copyServiceConnection(connection)
		if service == ServiceMultica {
			state.Connections.Multica = copied
		} else {
			state.Connections.Magpie = copied
		}
		state.Revision++
		state.UpdatedAt = s.now().UTC().Format(time.RFC3339Nano)
		return s.writeStateLocked(state)
	})
}
