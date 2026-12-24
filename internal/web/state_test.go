package web

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func newStateTestStore(t *testing.T) (*Store, string, string, *testClock) {
	t.Helper()
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	keyPath := filepath.Join(dir, "web_master")
	key, err := GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFileAtomic(keyPath, []byte(encodeMasterKey(key))); err != nil {
		t.Fatal(err)
	}
	clock := &testClock{t: time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)}
	return NewStore(statePath, keyPath, clock.Now), statePath, keyPath, clock
}

func mustTarget(t *testing.T, raw string) CredentialTarget {
	t.Helper()
	target, err := ParseCredentialTarget(raw)
	if err != nil {
		t.Fatalf("ParseCredentialTarget(%q): %v", raw, err)
	}
	return target
}

func TestCredentialTargetNormalizationAndValidation(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want CredentialTarget
	}{
		{"root", "https://gateway.example", CredentialTarget{Scheme: "https", Host: "gateway.example", Port: 443, PathPrefix: "/"}},
		{"case default port trailing slash", "https://Gateway.Example:443/prefix/", CredentialTarget{Scheme: "https", Host: "gateway.example", Port: 443, PathPrefix: "/prefix"}},
		{"explicit port path", "https://gateway.example:8443/v1", CredentialTarget{Scheme: "https", Host: "gateway.example", Port: 8443, PathPrefix: "/v1"}},
		{"ipv4", "https://127.0.0.1:9443/api/", CredentialTarget{Scheme: "https", Host: "127.0.0.1", Port: 9443, PathPrefix: "/api"}},
		{"ipv6", "https://[::1]:8443/prefix", CredentialTarget{Scheme: "https", Host: "::1", Port: 8443, PathPrefix: "/prefix"}},
		{"http root", "http://gateway.example", CredentialTarget{Scheme: "http", Host: "gateway.example", Port: 80, PathPrefix: "/"}},
		{"http uppercase default port trailing slash", "HTTP://Gateway.Example:80/prefix/", CredentialTarget{Scheme: "http", Host: "gateway.example", Port: 80, PathPrefix: "/prefix"}},
		{"http explicit port", "http://gateway.example:8080/v1", CredentialTarget{Scheme: "http", Host: "gateway.example", Port: 8080, PathPrefix: "/v1"}},
		{"http ipv6", "http://[fd00::1]:8080/api", CredentialTarget{Scheme: "http", Host: "fd00::1", Port: 8080, PathPrefix: "/api"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseCredentialTarget(tc.raw)
			if err != nil {
				t.Fatalf("ParseCredentialTarget: %v", err)
			}
			if got != tc.want {
				t.Fatalf("target = %+v, want %+v", got, tc.want)
			}
			if err := got.Validate(); err != nil {
				t.Fatalf("canonical target rejected: %v", err)
			}
		})
	}
	invalid := []string{
		"", "ftp://gateway.example", "https://user:pass@gateway.example", "http://user@gateway.example",
		"https://gateway.example/path?x=1", "https://gateway.example/path#frag", "https:///path",
		"https://gateway.example:0", "https://gateway.example:70000", "https://gateway.example:",
		"https://gateway.example/a/../b", "https://gateway.example//path",
		"https://gateway.example/%2e%2e/x", "https://gateway.example.",
	}
	for _, raw := range invalid {
		t.Run("reject "+raw, func(t *testing.T) {
			if _, err := ParseCredentialTarget(raw); err == nil {
				t.Fatalf("expected error for %q", raw)
			}
		})
	}
	badTargets := []CredentialTarget{
		{Scheme: "ftp", Host: "gateway.example", Port: 21, PathPrefix: "/"},
		{Scheme: "HTTP", Host: "gateway.example", Port: 80, PathPrefix: "/"},
		{Scheme: "https", Host: "Gateway.example", Port: 443, PathPrefix: "/"},
		{Scheme: "https", Host: "gateway.example", Port: 0, PathPrefix: "/"},
		{Scheme: "https", Host: "gateway.example", Port: 443, PathPrefix: "relative"},
		{Scheme: "https", Host: "gateway.example", Port: 443, PathPrefix: "/prefix/"},
	}
	for _, target := range badTargets {
		if err := target.Validate(); err == nil {
			t.Fatalf("expected invalid target error for %+v", target)
		}
	}
}

func TestStoreCreatesVersionedStateAndEncryptsCredentials(t *testing.T) {
	store, statePath, _, clock := newStateTestStore(t)
	if err := store.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	info, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("state file mode = %o, want 0600", info.Mode().Perm())
	}
	raw := mustRead(t, statePath)
	var state State
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	if state.Version != 1 || state.Revision != 1 || state.KeyCheck.Alg != "AES-256-GCM" {
		t.Fatalf("unexpected initial state: version=%d rev=%d keycheck=%+v", state.Version, state.Revision, state.KeyCheck)
	}
	if state.Runtime.LastStartedAt == "" || state.UpdatedAt == "" {
		t.Fatal("initial state missing timestamps")
	}
	if len(state.Credentials) != 0 {
		t.Fatalf("initial credentials should be empty, got %d", len(state.Credentials))
	}
	if state.Connections.Multica.Mode != ConnectionModeInherited || state.Connections.Magpie.Mode != ConnectionModeInherited {
		t.Fatalf("initial connection modes = %+v", state.Connections)
	}

	target := mustTarget(t, "https://magpie.example/prefix")
	plaintext := []byte("synthetic-secret-value-1234567890")
	if err := store.PutCredential(ServiceMagpie, "magpie_api_key", target, 1, plaintext); err != nil {
		t.Fatalf("PutCredential: %v", err)
	}
	rawAfter := mustRead(t, statePath)
	if bytes.Contains(rawAfter, plaintext) {
		t.Fatal("state.json contains plaintext credential")
	}
	if strings.Contains(string(rawAfter), base64.StdEncoding.EncodeToString(plaintext)) {
		t.Fatal("state.json contains trivially base64 encoded plaintext")
	}
	var sealedState State
	if err := json.Unmarshal(rawAfter, &sealedState); err != nil {
		t.Fatal(err)
	}
	envelope, ok := sealedState.Credentials[CredentialID("magpie_api_key", 1)]
	if !ok {
		t.Fatalf("credential envelope missing: %+v", sealedState.Credentials)
	}
	if envelope.Service != ServiceMagpie || envelope.Field != "magpie_api_key" ||
		envelope.Target != target || envelope.Version != 1 || envelope.Alg != "AES-256-GCM" {
		t.Fatalf("credential envelope binding = %+v", envelope)
	}
	nonce, err := base64.StdEncoding.DecodeString(envelope.Nonce)
	if err != nil || len(nonce) != 12 {
		t.Fatalf("nonce should be 12-byte base64, got %d err=%v", len(nonce), err)
	}
	ciphertext, err := base64.StdEncoding.DecodeString(envelope.Ciphertext)
	if err != nil || len(ciphertext) <= len(plaintext) {
		t.Fatalf("ciphertext should be base64 and include GCM tag, len=%d err=%v", len(ciphertext), err)
	}
	got, err := store.GetCredential("magpie_api_key", ServiceMagpie, target, 1)
	if err != nil || !bytes.Equal(got, plaintext) {
		t.Fatalf("GetCredential = %q, %v", got, err)
	}

	// Snapshot revision and startup timestamps are unrelated to the credential
	// binding: advancing them must not invalidate existing ciphertext.
	clock.Advance(time.Minute)
	if err := store.Start(); err != nil {
		t.Fatal(err)
	}
	var restarted State
	if err := json.Unmarshal(mustRead(t, statePath), &restarted); err != nil {
		t.Fatal(err)
	}
	if restarted.Revision != 3 || restarted.Runtime.LastStartedAt != clock.Now().UTC().Format(time.RFC3339Nano) {
		t.Fatalf("restart did not record startup: rev=%d last=%s", restarted.Revision, restarted.Runtime.LastStartedAt)
	}
	got, err = store.GetCredential("magpie_api_key", ServiceMagpie, target, 1)
	if err != nil || !bytes.Equal(got, plaintext) {
		t.Fatalf("GetCredential after unrelated snapshot update = %q, %v", got, err)
	}
}

func TestCredentialBindingRejectsWrongServiceTargetVersionAndIsImmutable(t *testing.T) {
	store, statePath, _, _ := newStateTestStore(t)
	if err := store.Start(); err != nil {
		t.Fatal(err)
	}
	targetA := mustTarget(t, "https://one.example/api")
	targetB := mustTarget(t, "https://two.example/api")
	if err := store.PutCredential(ServiceMultica, "multica_pat", targetA, 1, []byte("synthetic-pat-v1")); err != nil {
		t.Fatalf("PutCredential v1: %v", err)
	}
	before := mustRead(t, statePath)

	if _, err := store.GetCredential("multica_pat", ServiceMagpie, targetA, 1); !errors.Is(err, ErrCredentialBinding) {
		t.Fatalf("wrong service error = %v, want ErrCredentialBinding", err)
	}
	if _, err := store.GetCredential("multica_pat", ServiceMultica, targetB, 1); !errors.Is(err, ErrCredentialBinding) {
		t.Fatalf("wrong target error = %v, want ErrCredentialBinding", err)
	}
	if _, err := store.GetCredential("multica_pat", ServiceMultica, targetA, 2); !errors.Is(err, ErrCredentialBinding) {
		t.Fatalf("wrong version error = %v, want ErrCredentialBinding", err)
	}
	if err := store.PutCredential(ServiceMultica, "multica_pat", targetA, 1, []byte("synthetic-overwrite")); !errors.Is(err, ErrCredentialImmutable) {
		t.Fatalf("overwrite same version error = %v, want ErrCredentialImmutable", err)
	}
	if err := store.PutCredential(ServiceMultica, "multica_pat", targetB, 1, []byte("synthetic-other-target")); !errors.Is(err, ErrCredentialImmutable) {
		t.Fatalf("overwrite same version new target error = %v, want ErrCredentialImmutable", err)
	}
	if err := store.PutCredential(ServiceMultica, "multica_pat", targetA, 0, []byte("synthetic-zero")); err == nil {
		t.Fatal("credential version zero was accepted")
	}
	if err := store.PutCredential(ServiceMagpie, "multica_pat", targetA, 2, []byte("synthetic-wrong-service")); !errors.Is(err, ErrCredentialBinding) {
		t.Fatalf("field bound to another service error = %v, want ErrCredentialBinding", err)
	}
	if after := mustRead(t, statePath); !bytes.Equal(before, after) {
		t.Fatal("rejected credential operations changed state.json")
	}

	// A target change requires a new immutable credential version; the old
	// version stays readable only under its original service/target binding.
	if err := store.PutCredential(ServiceMultica, "multica_pat", targetB, 2, []byte("synthetic-pat-v2")); err != nil {
		t.Fatalf("PutCredential v2: %v", err)
	}
	if got, err := store.GetCredential("multica_pat", ServiceMultica, targetA, 1); err != nil || string(got) != "synthetic-pat-v1" {
		t.Fatalf("old binding = %q, %v", got, err)
	}
	if got, err := store.GetCredential("multica_pat", ServiceMultica, targetB, 2); err != nil || string(got) != "synthetic-pat-v2" {
		t.Fatalf("new binding = %q, %v", got, err)
	}
	if _, err := store.GetCredential("multica_pat", ServiceMultica, targetB, 1); !errors.Is(err, ErrCredentialBinding) {
		t.Fatalf("v1 with new target error = %v, want ErrCredentialBinding", err)
	}
	if _, err := store.GetCredential("multica_pat", ServiceMultica, targetA, 2); !errors.Is(err, ErrCredentialBinding) {
		t.Fatalf("v2 with old target error = %v, want ErrCredentialBinding", err)
	}
	if err := store.PutCredential(ServiceMultica, "multica_pat", targetA, 1, []byte("synthetic-rollback")); !errors.Is(err, ErrCredentialImmutable) {
		t.Fatalf("rollback to old version error = %v, want ErrCredentialImmutable", err)
	}
	snapshot, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Credentials) != 2 {
		t.Fatalf("credential version count = %d, want 2", len(snapshot.Credentials))
	}
}

func TestConnectionSavedAndEffectiveRecordsAreIndependent(t *testing.T) {
	store, _, _, _ := newStateTestStore(t)
	if err := store.Start(); err != nil {
		t.Fatal(err)
	}
	targetA := mustTarget(t, "https://old.example")
	targetB := mustTarget(t, "https://new.example/v1")
	if err := store.PutCredential(ServiceMultica, "multica_pat", targetA, 1, []byte("synthetic-old-pat")); err != nil {
		t.Fatal(err)
	}
	if err := store.PutCredential(ServiceMultica, "multica_pat", targetB, 2, []byte("synthetic-new-pat")); err != nil {
		t.Fatal(err)
	}
	saved := &ConnectionRecord{
		Target: targetB, Profile: "main", DefaultModel: "demo/model",
		CredentialField: "multica_pat", CredentialVersion: 2, RecordedAt: "2026-12-23T09:01:00Z",
	}
	effective := &ConnectionRecord{
		Target: targetA, Profile: "main",
		CredentialField: "multica_pat", CredentialVersion: 1, RecordedAt: "2026-12-23T09:00:00Z",
	}
	if err := store.PutConnectionState(ServiceMultica, ServiceConnectionState{
		Mode: ConnectionModeTakeover, Saved: saved, Effective: effective,
	}); err != nil {
		t.Fatalf("PutConnectionState: %v", err)
	}
	state, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	multica := state.Connections.Multica
	if multica.Mode != ConnectionModeTakeover || multica.Saved == nil || multica.Effective == nil {
		t.Fatalf("multica connection = %+v", multica)
	}
	if multica.Saved.Target != targetB || multica.Saved.CredentialVersion != 2 {
		t.Fatalf("saved record = %+v", multica.Saved)
	}
	if multica.Effective.Target != targetA || multica.Effective.CredentialVersion != 1 {
		t.Fatalf("effective record = %+v", multica.Effective)
	}
	if state.Connections.Magpie.Mode != ConnectionModeInherited || state.Connections.Magpie.Saved != nil {
		t.Fatalf("magpie connection changed independently: %+v", state.Connections.Magpie)
	}
	// Mutating a snapshot copy must not mutate the stored structure.
	state.Connections.Multica.Saved.Target = targetA
	if next, _ := store.Snapshot(); next.Connections.Multica.Saved.Target != targetB {
		t.Fatal("snapshot returned aliased connection record")
	}

	// Invalid references or modes are rejected without changing state.
	before := mustRead(t, filepath.Join(filepath.Dir(mustStatePath(t, store)), "state.json"))
	bad := ServiceConnectionState{
		Mode: ConnectionModeTakeover,
		Saved: &ConnectionRecord{
			Target: targetA, CredentialField: "multica_pat", CredentialVersion: 2,
		},
	}
	if err := store.PutConnectionState(ServiceMultica, bad); !errors.Is(err, ErrCredentialBinding) {
		t.Fatalf("mismatched saved credential error = %v, want ErrCredentialBinding", err)
	}
	if err := store.PutConnectionState(ServiceMagpie, ServiceConnectionState{Mode: "unknown"}); !errors.Is(err, ErrStateCorrupt) {
		t.Fatalf("invalid mode error = %v, want ErrStateCorrupt", err)
	}
	after := mustRead(t, filepath.Join(filepath.Dir(mustStatePath(t, store)), "state.json"))
	if !bytes.Equal(before, after) {
		t.Fatal("rejected connection update changed state.json")
	}

	if err := store.PutConnectionState(ServiceMagpie, ServiceConnectionState{Mode: ConnectionModeDisabled}); err != nil {
		t.Fatal(err)
	}
	state, err = store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if state.Connections.Multica.Mode != ConnectionModeTakeover || state.Connections.Magpie.Mode != ConnectionModeDisabled {
		t.Fatalf("per-service modes = %+v", state.Connections)
	}
}

func mustStatePath(t *testing.T, store *Store) string {
	t.Helper()
	return store.path
}

func TestStoreMissingKeyRefusesCreateAndOverwrite(t *testing.T) {
	store, statePath, keyPath, clock := newStateTestStore(t)
	if err := store.Start(); err != nil {
		t.Fatal(err)
	}
	target := mustTarget(t, "https://magpie.example")
	if err := store.PutCredential(ServiceMultica, "multica_pat", target, 1, []byte("synthetic-pat")); err != nil {
		t.Fatal(err)
	}
	before := mustRead(t, statePath)
	beforeInfo, _ := os.Stat(statePath)
	if err := os.Remove(keyPath); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Minute)
	if err := store.Start(); !errors.Is(err, ErrStateKey) {
		t.Fatalf("Start with missing key error = %v, want ErrStateKey", err)
	}
	if err := store.PutCredential(ServiceMultica, "multica_pat", target, 2, []byte("new-pat")); !errors.Is(err, ErrStateKey) {
		t.Fatalf("PutCredential with missing key error = %v, want ErrStateKey", err)
	}
	if _, err := store.GetCredential("multica_pat", ServiceMultica, target, 1); !errors.Is(err, ErrStateKey) {
		t.Fatalf("GetCredential with missing key error = %v, want ErrStateKey", err)
	}
	after := mustRead(t, statePath)
	afterInfo, _ := os.Stat(statePath)
	if !bytes.Equal(before, after) || !beforeInfo.ModTime().Equal(afterInfo.ModTime()) {
		t.Fatal("state.json changed while master key was missing")
	}

	missingState := filepath.Join(t.TempDir(), "fresh-state.json")
	fresh := NewStore(missingState, filepath.Join(t.TempDir(), "missing-key"), clock.Now)
	if err := fresh.Start(); !errors.Is(err, ErrStateKey) {
		t.Fatalf("fresh Start with missing key error = %v", err)
	}
	if _, err := os.Stat(missingState); !os.IsNotExist(err) {
		t.Fatalf("state.json must not be created without master key: %v", err)
	}
}

func TestStoreWrongKeyRefusesOverwriteEvenWithoutCredentials(t *testing.T) {
	store, statePath, keyPath, clock := newStateTestStore(t)
	if err := store.Start(); err != nil {
		t.Fatal(err)
	}
	before := mustRead(t, statePath)
	beforeInfo, _ := os.Stat(statePath)

	wrongKey, err := GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFileAtomic(keyPath, []byte(encodeMasterKey(wrongKey))); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Minute)
	if err := store.Start(); !errors.Is(err, ErrStateDecrypt) {
		t.Fatalf("Start with wrong key error = %v, want ErrStateDecrypt", err)
	}
	target := mustTarget(t, "https://magpie.example")
	if err := store.PutCredential(ServiceMagpie, "magpie_api_key", target, 1, []byte("synthetic")); !errors.Is(err, ErrStateDecrypt) {
		t.Fatalf("PutCredential with wrong key error = %v, want ErrStateDecrypt", err)
	}
	if _, err := store.Snapshot(); !errors.Is(err, ErrStateDecrypt) {
		t.Fatalf("Snapshot with wrong key error = %v, want ErrStateDecrypt", err)
	}
	after := mustRead(t, statePath)
	afterInfo, _ := os.Stat(statePath)
	if !bytes.Equal(before, after) || !beforeInfo.ModTime().Equal(afterInfo.ModTime()) {
		t.Fatal("state.json changed while master key was wrong")
	}
}

func TestStoreCorruptAndHigherVersionStateRefusesOverwrite(t *testing.T) {
	baseStore, statePath, keyPath, clock := newStateTestStore(t)
	if err := baseStore.Start(); err != nil {
		t.Fatal(err)
	}
	target := mustTarget(t, "https://magpie.example")
	if err := baseStore.PutCredential(ServiceMultica, "multica_pat", target, 1, []byte("synthetic-pat")); err != nil {
		t.Fatal(err)
	}
	valid := mustRead(t, statePath)
	var parsed State
	if err := json.Unmarshal(valid, &parsed); err != nil {
		t.Fatal(err)
	}
	tamperedCredential := parsed
	tamperedCredential.Credentials = map[string]CredentialEnvelope{}
	for key, envelope := range parsed.Credentials {
		envelope.Ciphertext = base64.StdEncoding.EncodeToString([]byte("bad-ciphertext"))
		tamperedCredential.Credentials[key] = envelope
	}
	tamperedTarget := parsed
	tamperedTarget.Credentials = map[string]CredentialEnvelope{}
	for key, envelope := range parsed.Credentials {
		envelope.Target.Host = "other.example"
		tamperedTarget.Credentials[key] = envelope
	}
	tamperedCheck := parsed
	tamperedCheck.KeyCheck.Ciphertext = base64.StdEncoding.EncodeToString([]byte("bad-check"))
	unknownVersion := parsed
	unknownVersion.Version = 2
	var futureMap map[string]any
	if err := json.Unmarshal(valid, &futureMap); err != nil {
		t.Fatal(err)
	}
	futureMap["version"] = float64(2)
	futureMap["future_connection_state"] = map[string]any{"added_in_v2": []any{"synthetic", float64(2)}}
	higherVersionWithExtraFields, err := json.Marshal(futureMap)
	if err != nil {
		t.Fatal(err)
	}
	badConnection := parsed
	badConnection.Connections.Multica = ServiceConnectionState{
		Mode: ConnectionModeTakeover,
		Effective: &ConnectionRecord{
			Target: target, CredentialField: "multica_pat", CredentialVersion: 2,
		},
	}
	missingModes := parsed
	missingModes.Connections = ConnectionsState{}
	unknownField := append([]byte(nil), valid...)
	unknownField = bytes.Replace(unknownField, []byte(`"version": 1`), []byte(`"version": 1, "unknown_field": true`), 1)
	mustMarshal := func(value any) []byte {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	emptyState := State{
		Version: StateVersion, Revision: 1, UpdatedAt: "x",
		Connections: ConnectionsState{
			Multica: ServiceConnectionState{Mode: ConnectionModeInherited},
			Magpie:  ServiceConnectionState{Mode: ConnectionModeInherited},
		},
		Credentials: map[string]CredentialEnvelope{},
	}
	cases := []struct {
		name string
		data []byte
		want error
		also error
	}{
		{"invalid json", []byte("{not json"), ErrStateCorrupt, nil},
		{"trailing data", append(append([]byte(nil), valid...), []byte("{}")...), ErrStateCorrupt, nil},
		{"higher version", mustMarshal(unknownVersion), ErrStateVersion, ErrStateCorrupt},
		{"higher version with extra fields", higherVersionWithExtraFields, ErrStateVersion, ErrStateCorrupt},
		{"unknown field", unknownField, ErrStateCorrupt, nil},
		{"missing key check", mustMarshal(emptyState), ErrStateDecrypt, nil},
		{"tampered key check", mustMarshal(tamperedCheck), ErrStateDecrypt, nil},
		{"tampered credential ciphertext", mustMarshal(tamperedCredential), ErrStateDecrypt, nil},
		{"tampered credential target", mustMarshal(tamperedTarget), ErrStateDecrypt, nil},
		{"connection credential mismatch", mustMarshal(badConnection), ErrStateCorrupt, ErrCredentialBinding},
		{"missing connection modes", mustMarshal(missingModes), ErrStateCorrupt, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "state.json")
			if err := os.WriteFile(path, tc.data, 0o600); err != nil {
				t.Fatal(err)
			}
			info, _ := os.Stat(path)
			store := NewStore(path, keyPath, clock.Now)
			if err := store.Start(); !errors.Is(err, tc.want) {
				t.Fatalf("Start error = %v, want %v", err, tc.want)
			} else if tc.also != nil && !errors.Is(err, tc.also) {
				t.Fatalf("Start error = %v, also want %v", err, tc.also)
			}
			if err := store.PutCredential(ServiceMagpie, "magpie_api_key", target, 1, []byte("new")); !errors.Is(err, tc.want) {
				t.Fatalf("PutCredential error = %v, want %v", err, tc.want)
			}
			after := mustRead(t, path)
			afterInfo, _ := os.Stat(path)
			if !bytes.Equal(after, tc.data) || !info.ModTime().Equal(afterInfo.ModTime()) {
				t.Fatal("corrupt state.json was overwritten")
			}
		})
	}
}

func TestStoreStartReturnsWithoutWaitingWhenLockHeld(t *testing.T) {
	store, statePath, keyPath, clock := newStateTestStore(t)
	if err := store.Start(); err != nil {
		t.Fatal(err)
	}
	before := mustRead(t, statePath)
	beforeInfo, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	lockFile, err := os.OpenFile(statePath+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	lockHeld := true
	defer func() {
		if lockHeld {
			_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
			_ = lockFile.Close()
		}
	}()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatalf("hold independent state lock: %v", err)
	}
	started := make(chan error, 1)
	go func() {
		started <- NewStore(statePath, keyPath, clock.Now).Start()
	}()
	select {
	case err := <-started:
		if !errors.Is(err, ErrStateUnavailable) {
			t.Fatalf("Start with held lock error = %v, want ErrStateUnavailable", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Start blocked waiting for a held state lock instead of degrading")
	}
	after := mustRead(t, statePath)
	afterInfo, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) || !beforeInfo.ModTime().Equal(afterInfo.ModTime()) {
		t.Fatal("state.json changed while startup lock was held by another holder")
	}
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := lockFile.Close(); err != nil {
		t.Fatal(err)
	}
	lockHeld = false
	if err := NewStore(statePath, keyPath, clock.Now).Start(); err != nil {
		t.Fatalf("Start after lock release: %v", err)
	}
}

func TestStoreConcurrentCredentialWritesDoNotLoseUpdates(t *testing.T) {
	store, statePath, _, _ := newStateTestStore(t)
	if err := store.Start(); err != nil {
		t.Fatal(err)
	}
	target := mustTarget(t, "https://gateway.example")
	fields := []string{"multica_pat", "magpie_api_key", "one", "two", "three", "four"}
	var wait sync.WaitGroup
	errs := make(chan error, len(fields))
	for _, field := range fields {
		wait.Add(1)
		go func(field string) {
			defer wait.Done()
			service := ServiceMagpie
			if field == "multica_pat" {
				service = ServiceMultica
			}
			errs <- store.PutCredential(service, field, target, 1, []byte("synthetic-"+field))
		}(field)
	}
	wait.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent PutCredential: %v", err)
		}
	}
	var state State
	if err := json.Unmarshal(mustRead(t, statePath), &state); err != nil {
		t.Fatal(err)
	}
	if len(state.Credentials) != len(fields) {
		t.Fatalf("credentials count = %d, want %d", len(state.Credentials), len(fields))
	}
	for _, field := range fields {
		service := ServiceMagpie
		if field == "multica_pat" {
			service = ServiceMultica
		}
		got, err := store.GetCredential(field, service, target, 1)
		if err != nil || string(got) != "synthetic-"+field {
			t.Fatalf("credential %s = %q, err=%v", field, got, err)
		}
	}
	if state.Revision != int64(1+len(fields)) {
		t.Fatalf("revision = %d, want %d", state.Revision, 1+len(fields))
	}
}

func TestStoreLockIsKernelFlockAndFilePersists(t *testing.T) {
	store, statePath, _, _ := newStateTestStore(t)
	if err := store.Start(); err != nil {
		t.Fatal(err)
	}
	lockPath := statePath + ".lock"
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("lock file missing after operations: %v", err)
	}
	fd, err := os.OpenFile(lockPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()
	if err := syscall.Flock(int(fd.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("kernel flock was not released: %v", err)
	}
	_ = syscall.Flock(int(fd.Fd()), syscall.LOCK_UN)
	// Unrelated cleanup must not delete the lock file.
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatal("lock file was removed")
	}
}

func TestLegacyStateInitializesCredentialVersionCounterFromStoredRecords(t *testing.T) {
	store, statePath, keyPath, clock := newStateTestStore(t)
	if err := store.Start(); err != nil {
		t.Fatal(err)
	}
	target := mustTarget(t, "https://legacy.example")
	if err := store.PutCredential(ServiceMultica, "multica_pat", target, 4, []byte("synthetic-legacy-pat")); err != nil {
		t.Fatal(err)
	}
	if err := store.PutLastLogin(&ResultSummary{
		At: "2026-12-23T08:30:00Z", Status: "失败", Detail: FailureCredentialRejected, CredentialVersion: 7,
	}); err != nil {
		t.Fatal(err)
	}
	raw := mustRead(t, statePath)
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["credential_version_counter"] == nil {
		t.Fatal("fixture did not persist credential_version_counter")
	}
	delete(doc, "credential_version_counter")
	delete(doc, "login_history")
	legacy, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	reloaded := NewStore(statePath, keyPath, clock.Now)
	snapshot, err := reloaded.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot legacy state: %v", err)
	}
	if snapshot.CredentialVersionCounter != 7 {
		t.Fatalf("legacy counter = %d, want 7 from LastLogin/stored max", snapshot.CredentialVersionCounter)
	}
	if next := nextMulticaPATVersion(&snapshot); next != 8 {
		t.Fatalf("next legacy PAT version = %d, want 8", next)
	}
	// Directly verify stored-record coverage beyond credentials and LastLogin.
	rec := snapshot
	rec.CredentialVersionCounter = 0
	rec.Runtime.Workspace = &WorkspaceSelection{
		Value: "ws-legacy", Mode: ConnectionModeTakeover, Target: target, Profile: "main",
		CredentialVersion: 9, ConfirmedAt: "2026-12-23T08:31:00Z",
	}
	if max := maxStoredCredentialVersion(&rec); max != 9 {
		t.Fatalf("maxStoredCredentialVersion workspace = %d, want 9", max)
	}
}

func TestLoginHistoryKeepsRecentBoundedEntries(t *testing.T) {
	store, _, _, clock := newStateTestStore(t)
	if err := store.Start(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 25; i++ {
		if err := store.PutLastLogin(&ResultSummary{
			At:     clock.Now().Add(time.Duration(i) * time.Second).UTC().Format(time.RFC3339Nano),
			Status: "失败", Detail: fmt.Sprintf("login-%d", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.LoginHistory) != maximumLoginHistory {
		t.Fatalf("history len = %d, want %d", len(snapshot.LoginHistory), maximumLoginHistory)
	}
	if snapshot.LoginHistory[0].Detail != "login-5" || snapshot.LoginHistory[len(snapshot.LoginHistory)-1].Detail != "login-24" {
		t.Fatalf("history window = first %q last %q", snapshot.LoginHistory[0].Detail, snapshot.LoginHistory[len(snapshot.LoginHistory)-1].Detail)
	}
	if snapshot.LastLogin == nil || snapshot.LastLogin.Detail != "login-24" {
		t.Fatalf("last login = %+v", snapshot.LastLogin)
	}
	reloaded := NewStore(store.path, store.keyFile, clock.Now)
	reopened, err := reloaded.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(reopened.LoginHistory) != maximumLoginHistory || reopened.LoginHistory[0].Detail != "login-5" {
		t.Fatalf("reopened history = %+v", reopened.LoginHistory)
	}
}

func TestSyncStateRoundTripAndLegacyLoad(t *testing.T) {
	store, statePath, keyPath, clock := newStateTestStore(t)
	if err := store.Start(); err != nil {
		t.Fatal(err)
	}
	target := mustTarget(t, "https://sync.example")
	connection := SyncConnectionBinding{Mode: ConnectionModeTakeover, Target: target, CredentialVersion: 12}
	if err := store.Update(func(state *State) error {
		state.Sync = SyncState{
			Targets:       []string{"dsh", "claude"},
			Contents:      []string{"models"},
			ChangeDefault: true,
			DefaultModel:  "demo/base",
			Connection:    &connection,
			ConfirmedAt:   "2026-12-23T09:01:00Z",
		}
		state.LastSync = &ResultSummary{
			At:                "2026-12-23T09:02:00Z",
			Status:            "partial",
			Detail:            "DSH 已写入；Claude Code 恢复失败",
			CredentialVersion: 12,
			Targets:           []string{"dsh", "claude"},
			Contents:          []string{"models"},
			Items: []SyncItemResult{
				{Tool: "dsh", Result: "written", Files: []string{"/home/.dsh/cordis.patch.yml"}, KeyStatus: "available"},
				{Tool: "claude", Result: "restore_failed", Class: "unwritable", Reason: "写入后校验失败", RestoreFailedFiles: []string{"/home/.claude/settings.json"}, KeyStatus: "mismatch"},
			},
		}
		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	snapshot, err := store.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snapshot.Sync.Connection == nil || snapshot.Sync.Connection.Mode != ConnectionModeTakeover ||
		snapshot.Sync.Connection.Target != target || snapshot.Sync.Connection.CredentialVersion != 12 ||
		snapshot.Sync.DefaultModel != "demo/base" || snapshot.Sync.ConfirmedAt != "2026-12-23T09:01:00Z" {
		t.Fatalf("sync snapshot = %+v", snapshot.Sync)
	}
	if snapshot.LastSync == nil || len(snapshot.LastSync.Items) != 2 ||
		snapshot.LastSync.Items[1].RestoreFailedFiles[0] != "/home/.claude/settings.json" ||
		snapshot.LastSync.Items[1].Restored {
		t.Fatalf("last sync snapshot = %+v", snapshot.LastSync)
	}
	// Snapshot copies must not alias store state.
	snapshot.Sync.Targets[0] = "mutated"
	snapshot.Sync.Connection.Target.Host = "mutated.example"
	snapshot.LastSync.Items[0].Files[0] = "mutated"
	snapshot.LastSync.Items[1].RestoreFailedFiles[0] = "mutated"
	again, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if again.Sync.Targets[0] != "dsh" || again.Sync.Connection.Target.Host != "sync.example" ||
		again.LastSync.Items[0].Files[0] != "/home/.dsh/cordis.patch.yml" ||
		again.LastSync.Items[1].RestoreFailedFiles[0] != "/home/.claude/settings.json" {
		t.Fatalf("store state aliased snapshot mutation: %+v %+v", again.Sync, again.LastSync)
	}
	reopened := NewStore(statePath, keyPath, clock.Now)
	reloaded, err := reopened.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot reopened: %v", err)
	}
	if reloaded.Sync.Connection == nil || reloaded.Sync.Connection.CredentialVersion != 12 ||
		reloaded.Sync.DefaultModel != "demo/base" || len(reloaded.LastSync.Items) != 2 ||
		reloaded.LastSync.Status != "partial" || reloaded.LastSync.Items[1].Result != "restore_failed" ||
		reloaded.LastSync.Items[1].KeyStatus != "mismatch" {
		t.Fatalf("reloaded state = sync %+v last %+v", reloaded.Sync, reloaded.LastSync)
	}
	if err := reopened.PutLastSync(nil); err != nil {
		t.Fatal(err)
	}
	cleared, err := reopened.Snapshot()
	if err != nil || cleared.LastSync != nil {
		t.Fatalf("cleared last sync = %+v err=%v", cleared.LastSync, err)
	}

	// Legacy snapshots with only the original sync fields still load.
	legacyStore, legacyPath, legacyKeyPath, legacyClock := newStateTestStore(t)
	if err := legacyStore.Start(); err != nil {
		t.Fatal(err)
	}
	if err := legacyStore.Update(func(state *State) error {
		state.Sync = SyncState{Targets: []string{"dsh"}, Contents: []string{"mcp"}, ChangeDefault: true, ManagedFields: []string{"models"}}
		state.LastSync = &ResultSummary{At: "2026-12-23T09:03:00Z", Status: "成功", Detail: "旧版同步结果"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	raw := mustRead(t, legacyPath)
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	syncDoc, _ := doc["sync"].(map[string]any)
	lastDoc, _ := doc["last_sync"].(map[string]any)
	for _, key := range []string{"connection", "default_model", "confirmed_at"} {
		delete(syncDoc, key)
	}
	for _, key := range []string{"pending", "targets", "contents", "items"} {
		delete(lastDoc, key)
	}
	legacy, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	reloadedLegacy, err := NewStore(legacyPath, legacyKeyPath, legacyClock.Now).Snapshot()
	if err != nil {
		t.Fatalf("legacy snapshot: %v", err)
	}
	if reloadedLegacy.Sync.Connection != nil || reloadedLegacy.Sync.DefaultModel != "" || reloadedLegacy.Sync.ConfirmedAt != "" ||
		len(reloadedLegacy.Sync.Targets) != 1 || reloadedLegacy.Sync.Targets[0] != "dsh" {
		t.Fatalf("legacy sync = %+v", reloadedLegacy.Sync)
	}
	if reloadedLegacy.LastSync == nil || reloadedLegacy.LastSync.Status != "成功" ||
		reloadedLegacy.LastSync.Pending || len(reloadedLegacy.LastSync.Items) != 0 {
		t.Fatalf("legacy last sync = %+v", reloadedLegacy.LastSync)
	}
	if view := syncLastSyncView(reloadedLegacy.LastSync); view == nil || view.Pending || view.Label != "成功" {
		t.Fatalf("legacy last sync view = %+v", view)
	}
}

func TestSyncStateConnectionValidation(t *testing.T) {
	validTarget := CredentialTarget{Scheme: "https", Host: "sync.example", Port: 443, PathPrefix: "/"}
	cases := []struct {
		name        string
		connection  *SyncConnectionBinding
		confirmedAt string
	}{
		{name: "invalid mode", connection: &SyncConnectionBinding{Mode: "other", Target: validTarget, CredentialVersion: 1}, confirmedAt: "2026-12-23T09:00:00Z"},
		{name: "invalid target", connection: &SyncConnectionBinding{Mode: ConnectionModeTakeover, Target: CredentialTarget{Scheme: "https", Host: "Bad", Port: 443, PathPrefix: "/"}, CredentialVersion: 1}, confirmedAt: "2026-12-23T09:00:00Z"},
		{name: "invalid confirmed timestamp", connection: &SyncConnectionBinding{Mode: ConnectionModeTakeover, Target: validTarget, CredentialVersion: 1}, confirmedAt: "not-a-time"},
		{name: "takeover without version", connection: &SyncConnectionBinding{Mode: ConnectionModeTakeover, Target: validTarget}, confirmedAt: "2026-12-23T09:00:00Z"},
		{name: "inherited with version", connection: &SyncConnectionBinding{Mode: ConnectionModeInherited, Target: validTarget, CredentialVersion: 2}, confirmedAt: "2026-12-23T09:00:00Z"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, statePath, keyPath, clock := newStateTestStore(t)
			if err := store.Start(); err != nil {
				t.Fatal(err)
			}
			if err := store.Update(func(state *State) error {
				state.Sync.Targets = []string{"dsh"}
				state.Sync.Contents = []string{"mcp"}
				state.Sync.Connection = tc.connection
				state.Sync.ConfirmedAt = tc.confirmedAt
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := NewStore(statePath, keyPath, clock.Now).Snapshot(); !errors.Is(err, ErrStateCorrupt) {
				t.Fatalf("snapshot error = %v, want ErrStateCorrupt", err)
			}
		})
	}
}
