package web

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGeneratePasswordAndDigest(t *testing.T) {
	first, err := GeneratePassword()
	if err != nil {
		t.Fatal(err)
	}
	second, err := GeneratePassword()
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("two generated passwords must differ")
	}
	raw, err := base64.RawURLEncoding.DecodeString(first)
	if err != nil || len(raw) != 32 {
		t.Fatalf("password should encode 32 random bytes, got %d bytes, err=%v", len(raw), err)
	}
	digestText, err := GeneratePasswordDigest(first, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(digestText, first) {
		t.Fatal("digest text must not contain the plaintext password")
	}
	digest, err := ParsePasswordDigest(digestText)
	if err != nil {
		t.Fatalf("ParsePasswordDigest: %v", err)
	}
	if !digest.Verify(first) {
		t.Fatal("correct password did not verify")
	}
	if digest.Verify("wrong-password") {
		t.Fatal("wrong password verified")
	}
	if digest.Verify("") {
		t.Fatal("empty password verified")
	}
}

func TestParsePasswordDigestRejectsInvalid(t *testing.T) {
	validSalt := base64.StdEncoding.EncodeToString(make([]byte, 16))
	validHash := base64.StdEncoding.EncodeToString(make([]byte, 32))
	cases := []struct {
		name string
		text string
	}{
		{"empty", ""},
		{"algorithm", "md5$1000$" + validSalt + "$" + validHash},
		{"missing parts", "pbkdf2-sha256$1000$" + validSalt},
		{"iterations zero", "pbkdf2-sha256$0$" + validSalt + "$" + validHash},
		{"iterations negative", "pbkdf2-sha256$-1$" + validSalt + "$" + validHash},
		{"iterations too high", "pbkdf2-sha256$10000001$" + validSalt + "$" + validHash},
		{"iterations not number", "pbkdf2-sha256$many$" + validSalt + "$" + validHash},
		{"salt short", "pbkdf2-sha256$1000$" + base64.StdEncoding.EncodeToString(make([]byte, 8)) + "$" + validHash},
		{"salt invalid base64", "pbkdf2-sha256$1000$!!!!$" + validHash},
		{"hash short", "pbkdf2-sha256$1000$" + validSalt + "$" + base64.StdEncoding.EncodeToString(make([]byte, 16))},
		{"hash invalid base64", "pbkdf2-sha256$1000$" + validSalt + "$!!!!"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParsePasswordDigest(tc.text); err == nil {
				t.Fatalf("expected error for %q", tc.text)
			}
		})
	}
}

func TestMasterKeyLoadingAndFormats(t *testing.T) {
	dir := t.TempDir()
	key, err := GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	writeKey := func(name string, data []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	standard := writeKey("std", []byte(encodeMasterKey(key)))
	raw := writeKey("raw", key)
	url := writeKey("url", []byte(base64.RawURLEncoding.EncodeToString(key)))
	for name, path := range map[string]string{"standard": standard, "raw": raw, "url": url} {
		t.Run(name, func(t *testing.T) {
			loaded, err := LoadMasterKey(path)
			if err != nil {
				t.Fatalf("LoadMasterKey: %v", err)
			}
			if !bytes.Equal(loaded, key) {
				t.Fatal("loaded key mismatch")
			}
		})
	}
	invalid := []struct {
		name string
		data []byte
	}{
		{"empty", []byte("")},
		{"short raw", make([]byte, 31)},
		{"long raw", make([]byte, 33)},
		{"short base64", []byte(base64.StdEncoding.EncodeToString(make([]byte, 16)))},
		{"garbage", []byte("not-a-key")},
	}
	for _, tc := range invalid {
		t.Run("invalid "+tc.name, func(t *testing.T) {
			path := writeKey(strings.ReplaceAll(tc.name, " ", "-"), tc.data)
			if _, err := LoadMasterKey(path); err == nil {
				t.Fatal("expected invalid master key error")
			}
		})
	}
	symlink := filepath.Join(dir, "link")
	if err := os.Symlink(raw, symlink); err == nil {
		if _, err := LoadMasterKey(symlink); err == nil {
			t.Fatal("symlinked master key must be rejected")
		}
	}
	if _, err := LoadMasterKey(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing master key must fail")
	}
}

func TestAdminCertificateContainsLoopbackSANs(t *testing.T) {
	now := time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC)
	certPEM, keyPEM, err := GenerateAdminCertificate(now)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateAdminCertificate(certPEM, now); err != nil {
		t.Fatalf("fresh certificate invalid: %v", err)
	}
	block, _ := pem.Decode(certPEM)
	if block == nil {
		t.Fatal("certificate PEM missing")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	foundLocalhost, foundV4, foundV6 := false, false, false
	for _, name := range cert.DNSNames {
		if name == "localhost" {
			foundLocalhost = true
		}
	}
	for _, ip := range cert.IPAddresses {
		if ip.String() == "127.0.0.1" {
			foundV4 = true
		}
		if ip.String() == "::1" {
			foundV6 = true
		}
	}
	if !foundLocalhost || !foundV4 || !foundV6 {
		t.Fatalf("missing loopback SANs: localhost=%v v4=%v v6=%v", foundLocalhost, foundV4, foundV6)
	}
	if len(keyPEM) == 0 || !bytes.Contains(keyPEM, []byte("PRIVATE KEY")) {
		t.Fatal("key PEM missing")
	}
	if _, err := tlsX509KeyPair(certPEM, keyPEM); err != nil {
		t.Fatalf("generated cert/key do not pair: %v", err)
	}
	if err := ValidateAdminCertificate(certPEM, cert.NotAfter.Add(time.Hour)); err == nil {
		t.Fatal("expired certificate validated")
	}
	if err := ValidateAdminCertificate([]byte("not pem"), now); err == nil {
		t.Fatal("garbage certificate validated")
	}
}

func tlsX509KeyPair(certPEM, keyPEM []byte) (tls.Certificate, error) {
	return tls.X509KeyPair(certPEM, keyPEM)
}

func testInitLayout(root string) InitLayout {
	return InitLayout{
		HostDir:    filepath.Join(root, "host"),
		SecretsDir: filepath.Join(root, "secrets"),
		TLSDir:     filepath.Join(root, "tls"),
		StateDir:   filepath.Join(root, "state"),
	}
}

func assertPerm(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if info.Mode().Perm() != want {
		t.Fatalf("%s mode = %o, want %o", path, info.Mode().Perm(), want)
	}
}

type fileSnapshot struct {
	raw   []byte
	mtime time.Time
}

func snapshotFileState(t *testing.T, path string) fileSnapshot {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return fileSnapshot{raw: raw, mtime: info.ModTime()}
}

func assertFileUnchanged(t *testing.T, path string, before fileSnapshot) {
	t.Helper()
	after := snapshotFileState(t, path)
	if !bytes.Equal(after.raw, before.raw) || !after.mtime.Equal(before.mtime) {
		t.Fatalf("%s changed (bytes equal=%v, mtime equal=%v)", path, bytes.Equal(after.raw, before.raw), after.mtime.Equal(before.mtime))
	}
}

func TestInitializeSecretsCreatesPrivateIdempotentFiles(t *testing.T) {
	env := newTestEnv(t)
	root := t.TempDir()
	layout := testInitLayout(root)
	cfg := env.cfg
	cfg.Now = func() time.Time { return env.clock.Now() }
	if err := InitializeSecrets(cfg, layout); err != nil {
		t.Fatalf("InitializeSecrets: %v", err)
	}
	for _, dir := range []string{layout.HostDir, layout.SecretsDir, layout.TLSDir, layout.StateDir} {
		assertPerm(t, dir, 0o700)
	}
	expectedFiles := map[string][]string{
		layout.HostDir:    {"admin-password.txt"},
		layout.SecretsDir: {"web_admin_digest", "web_master"},
		layout.TLSDir:     {"admin.crt", "admin.key"},
		layout.StateDir:   {},
	}
	for dir, want := range expectedFiles {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]string, 0, len(entries))
		for _, entry := range entries {
			got = append(got, entry.Name())
		}
		if len(got) != len(want) {
			t.Fatalf("%s entries = %v, want %v", dir, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s entries = %v, want %v", dir, got, want)
			}
		}
	}
	passwordPath := filepath.Join(layout.HostDir, "admin-password.txt")
	digestPath := filepath.Join(layout.SecretsDir, "web_admin_digest")
	masterPath := filepath.Join(layout.SecretsDir, "web_master")
	certPath := filepath.Join(layout.TLSDir, "admin.crt")
	keyPath := filepath.Join(layout.TLSDir, "admin.key")
	for _, path := range []string{passwordPath, digestPath, masterPath, certPath, keyPath} {
		assertPerm(t, path, 0o600)
	}
	password := strings.TrimSpace(string(mustRead(t, passwordPath)))
	decoded, err := base64.RawURLEncoding.DecodeString(password)
	if err != nil || len(decoded) != 32 {
		t.Fatalf("host password not 32 random bytes: len=%d err=%v", len(decoded), err)
	}
	digest, err := ParsePasswordDigest(string(mustRead(t, digestPath)))
	if err != nil || !digest.Verify(password) {
		t.Fatalf("digest does not match host password: %v", err)
	}
	master, err := LoadMasterKey(masterPath)
	if err != nil || len(master) != 32 {
		t.Fatalf("master key invalid: len=%d err=%v", len(master), err)
	}
	certRaw := mustRead(t, certPath)
	if err := ValidateAdminCertificate(certRaw, env.clock.Now()); err != nil {
		t.Fatalf("certificate invalid: %v", err)
	}
	if _, err := tls.LoadX509KeyPair(certPath, keyPath); err != nil {
		t.Fatalf("cert/key pair invalid: %v", err)
	}

	paths := []string{passwordPath, digestPath, masterPath, certPath, keyPath}
	before := map[string]fileSnapshot{}
	for _, path := range paths {
		before[path] = snapshotFileState(t, path)
	}
	env.clock.Advance(time.Second)
	if err := InitializeSecrets(cfg, layout); err != nil {
		t.Fatalf("second InitializeSecrets: %v", err)
	}
	for _, path := range paths {
		assertFileUnchanged(t, path, before[path])
	}
	// Existing permissions are tightened without changing bytes or mtime.
	for _, path := range paths {
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(layout.SecretsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := InitializeSecrets(cfg, layout); err != nil {
		t.Fatalf("init after permission drift: %v", err)
	}
	for _, path := range paths {
		snapshot := snapshotFileState(t, path)
		if !bytes.Equal(snapshot.raw, before[path].raw) || !snapshot.mtime.Equal(before[path].mtime) {
			t.Fatalf("permission repair changed bytes or mtime for %s", path)
		}
		assertPerm(t, path, 0o600)
	}
	assertPerm(t, layout.SecretsDir, 0o700)
}

func TestInitializeSecretsFillsOnlyMissingParts(t *testing.T) {
	newCfg := func(t *testing.T) (Config, *testClock) {
		t.Helper()
		env := newTestEnv(t)
		cfg := env.cfg
		cfg.Now = func() time.Time { return env.clock.Now() }
		return cfg, env.clock
	}

	t.Run("password present digest missing", func(t *testing.T) {
		cfg, _ := newCfg(t)
		root := t.TempDir()
		layout := testInitLayout(root)
		if err := os.MkdirAll(layout.HostDir, 0o700); err != nil {
			t.Fatal(err)
		}
		passwordPath := filepath.Join(layout.HostDir, "admin-password.txt")
		if err := writePrivateFileAtomic(passwordPath, []byte(" synthetic-known-password \n")); err != nil {
			t.Fatal(err)
		}
		beforePassword := snapshotFileState(t, passwordPath)
		if err := InitializeSecrets(cfg, layout); err != nil {
			t.Fatalf("InitializeSecrets: %v", err)
		}
		assertFileUnchanged(t, passwordPath, beforePassword)
		digest, err := ParsePasswordDigest(string(mustRead(t, filepath.Join(layout.SecretsDir, "web_admin_digest"))))
		if err != nil || !digest.Verify("synthetic-known-password") {
			t.Fatalf("derived digest does not verify existing password: %v", err)
		}
		if _, err := LoadMasterKey(filepath.Join(layout.SecretsDir, "web_master")); err != nil {
			t.Fatalf("master key not generated: %v", err)
		}
		if _, err := os.Stat(filepath.Join(layout.TLSDir, "admin.crt")); err != nil {
			t.Fatalf("certificate not generated: %v", err)
		}
	})

	t.Run("snapshot without master requires restore", func(t *testing.T) {
		cfg, _ := newCfg(t)
		root := t.TempDir()
		layout := testInitLayout(root)
		statePath := filepath.Join(layout.StateDir, "state.json")
		if err := os.MkdirAll(layout.StateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := writePrivateFileAtomic(statePath, []byte("{\"synthetic\":\"snapshot\"}")); err != nil {
			t.Fatal(err)
		}
		beforeState := snapshotFileState(t, statePath)
		err := InitializeSecrets(cfg, layout)
		if err == nil || !strings.Contains(err.Error(), "restore the master key from backup") {
			t.Fatalf("InitializeSecrets error = %v, want restore guidance", err)
		}
		if _, statErr := os.Stat(filepath.Join(layout.SecretsDir, "web_master")); !os.IsNotExist(statErr) {
			t.Fatalf("master key was generated despite existing snapshot: %v", statErr)
		}
		assertFileUnchanged(t, statePath, beforeState)
		if _, statErr := os.Stat(filepath.Join(layout.HostDir, "admin-password.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("failed init generated password: %v", statErr)
		}
		if _, statErr := os.Stat(filepath.Join(layout.SecretsDir, "web_admin_digest")); !os.IsNotExist(statErr) {
			t.Fatalf("failed init generated digest: %v", statErr)
		}
		if _, statErr := os.Stat(filepath.Join(layout.TLSDir, "admin.crt")); !os.IsNotExist(statErr) {
			t.Fatalf("failed init generated certificate: %v", statErr)
		}
	})

	t.Run("snapshot and master preserved", func(t *testing.T) {
		cfg, _ := newCfg(t)
		root := t.TempDir()
		layout := testInitLayout(root)
		statePath := filepath.Join(layout.StateDir, "state.json")
		masterPath := filepath.Join(layout.SecretsDir, "web_master")
		if err := os.MkdirAll(layout.StateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(layout.SecretsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := writePrivateFileAtomic(statePath, []byte("{\"synthetic\":\"snapshot\"}")); err != nil {
			t.Fatal(err)
		}
		key, err := GenerateMasterKey()
		if err != nil {
			t.Fatal(err)
		}
		if err := writePrivateFileAtomic(masterPath, []byte(encodeMasterKey(key))); err != nil {
			t.Fatal(err)
		}
		beforeState := snapshotFileState(t, statePath)
		beforeMaster := snapshotFileState(t, masterPath)
		if err := InitializeSecrets(cfg, layout); err != nil {
			t.Fatalf("InitializeSecrets: %v", err)
		}
		assertFileUnchanged(t, statePath, beforeState)
		assertFileUnchanged(t, masterPath, beforeMaster)
		if _, err := os.Stat(filepath.Join(layout.HostDir, "admin-password.txt")); err != nil {
			t.Fatalf("missing password not generated: %v", err)
		}
	})
}

func TestInitializeSecretsRefusesInvalidExistingFilesWithoutOverwrite(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, layout InitLayout, cfg Config) []string
	}{
		{
			name: "digest without password",
			setup: func(t *testing.T, layout InitLayout, cfg Config) []string {
				if err := os.MkdirAll(layout.SecretsDir, 0o700); err != nil {
					t.Fatal(err)
				}
				digest, err := GeneratePasswordDigest("synthetic-password", 1000)
				if err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(layout.SecretsDir, "web_admin_digest")
				if err := writePrivateFileAtomic(path, []byte(digest+"\n")); err != nil {
					t.Fatal(err)
				}
				return []string{path}
			},
		},
		{
			name: "password and digest mismatch",
			setup: func(t *testing.T, layout InitLayout, cfg Config) []string {
				for _, dir := range []string{layout.HostDir, layout.SecretsDir} {
					if err := os.MkdirAll(dir, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				passwordPath := filepath.Join(layout.HostDir, "admin-password.txt")
				digestPath := filepath.Join(layout.SecretsDir, "web_admin_digest")
				digest, err := GeneratePasswordDigest("other-password", 1000)
				if err != nil {
					t.Fatal(err)
				}
				if err := writePrivateFileAtomic(passwordPath, []byte("synthetic-password\n")); err != nil {
					t.Fatal(err)
				}
				if err := writePrivateFileAtomic(digestPath, []byte(digest+"\n")); err != nil {
					t.Fatal(err)
				}
				return []string{passwordPath, digestPath}
			},
		},
		{
			name: "empty password file",
			setup: func(t *testing.T, layout InitLayout, cfg Config) []string {
				if err := os.MkdirAll(layout.HostDir, 0o700); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(layout.HostDir, "admin-password.txt")
				if err := writePrivateFileAtomic(path, []byte(" \n")); err != nil {
					t.Fatal(err)
				}
				return []string{path}
			},
		},
		{
			name: "corrupt digest",
			setup: func(t *testing.T, layout InitLayout, cfg Config) []string {
				for _, dir := range []string{layout.HostDir, layout.SecretsDir} {
					if err := os.MkdirAll(dir, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				passwordPath := filepath.Join(layout.HostDir, "admin-password.txt")
				digestPath := filepath.Join(layout.SecretsDir, "web_admin_digest")
				if err := writePrivateFileAtomic(passwordPath, []byte("synthetic-password\n")); err != nil {
					t.Fatal(err)
				}
				if err := writePrivateFileAtomic(digestPath, []byte("broken\n")); err != nil {
					t.Fatal(err)
				}
				return []string{passwordPath, digestPath}
			},
		},
		{
			name: "certificate without key",
			setup: func(t *testing.T, layout InitLayout, cfg Config) []string {
				if err := os.MkdirAll(layout.TLSDir, 0o700); err != nil {
					t.Fatal(err)
				}
				certPEM, _, err := GenerateAdminCertificate(cfg.Now())
				if err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(layout.TLSDir, "admin.crt")
				if err := writePrivateFileAtomic(path, certPEM); err != nil {
					t.Fatal(err)
				}
				return []string{path}
			},
		},
		{
			name: "key without certificate",
			setup: func(t *testing.T, layout InitLayout, cfg Config) []string {
				if err := os.MkdirAll(layout.TLSDir, 0o700); err != nil {
					t.Fatal(err)
				}
				_, keyPEM, err := GenerateAdminCertificate(cfg.Now())
				if err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(layout.TLSDir, "admin.key")
				if err := writePrivateFileAtomic(path, keyPEM); err != nil {
					t.Fatal(err)
				}
				return []string{path}
			},
		},
		{
			name: "invalid certificate",
			setup: func(t *testing.T, layout InitLayout, cfg Config) []string {
				if err := os.MkdirAll(layout.TLSDir, 0o700); err != nil {
					t.Fatal(err)
				}
				_, keyPEM, err := GenerateAdminCertificate(cfg.Now())
				if err != nil {
					t.Fatal(err)
				}
				certPath := filepath.Join(layout.TLSDir, "admin.crt")
				keyPath := filepath.Join(layout.TLSDir, "admin.key")
				if err := writePrivateFileAtomic(certPath, []byte("not a certificate")); err != nil {
					t.Fatal(err)
				}
				if err := writePrivateFileAtomic(keyPath, keyPEM); err != nil {
					t.Fatal(err)
				}
				return []string{certPath, keyPath}
			},
		},
		{
			name: "mismatched certificate and key",
			setup: func(t *testing.T, layout InitLayout, cfg Config) []string {
				if err := os.MkdirAll(layout.TLSDir, 0o700); err != nil {
					t.Fatal(err)
				}
				certPEM, _, err := GenerateAdminCertificate(cfg.Now())
				if err != nil {
					t.Fatal(err)
				}
				_, otherKeyPEM, err := GenerateAdminCertificate(cfg.Now())
				if err != nil {
					t.Fatal(err)
				}
				certPath := filepath.Join(layout.TLSDir, "admin.crt")
				keyPath := filepath.Join(layout.TLSDir, "admin.key")
				if err := writePrivateFileAtomic(certPath, certPEM); err != nil {
					t.Fatal(err)
				}
				if err := writePrivateFileAtomic(keyPath, otherKeyPEM); err != nil {
					t.Fatal(err)
				}
				return []string{certPath, keyPath}
			},
		},
		{
			name: "invalid master key",
			setup: func(t *testing.T, layout InitLayout, cfg Config) []string {
				if err := os.MkdirAll(layout.SecretsDir, 0o700); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(layout.SecretsDir, "web_master")
				if err := writePrivateFileAtomic(path, []byte("not-a-master-key")); err != nil {
					t.Fatal(err)
				}
				return []string{path}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			cfg := env.cfg
			cfg.Now = func() time.Time { return env.clock.Now() }
			root := t.TempDir()
			layout := testInitLayout(root)
			paths := tc.setup(t, layout, cfg)
			before := map[string]fileSnapshot{}
			for _, path := range paths {
				before[path] = snapshotFileState(t, path)
			}
			if err := InitializeSecrets(cfg, layout); err == nil {
				t.Fatal("InitializeSecrets succeeded on conflicting existing files")
			}
			for _, path := range paths {
				assertFileUnchanged(t, path, before[path])
			}
			for _, notWant := range []string{
				filepath.Join(layout.HostDir, "admin-password.txt"),
				filepath.Join(layout.SecretsDir, "web_admin_digest"),
				filepath.Join(layout.SecretsDir, "web_master"),
				filepath.Join(layout.TLSDir, "admin.crt"),
				filepath.Join(layout.TLSDir, "admin.key"),
			} {
				for _, existing := range paths {
					if existing == notWant {
						goto nextCheck
					}
				}
				if _, err := os.Stat(notWant); !os.IsNotExist(err) {
					t.Fatalf("failed init created %s (stat err=%v)", notWant, err)
				}
			nextCheck:
			}
		})
	}
}

func TestInitializeSecretsRejectsSymlinksAndSharedDirectories(t *testing.T) {
	env := newTestEnv(t)
	cfg := env.cfg
	cfg.Now = func() time.Time { return env.clock.Now() }
	root := t.TempDir()
	layout := testInitLayout(root)
	if err := os.MkdirAll(layout.HostDir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "outside-password")
	if err := os.WriteFile(target, []byte("synthetic-outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(layout.HostDir, "admin-password.txt")); err != nil {
		t.Fatal(err)
	}
	if err := InitializeSecrets(cfg, layout); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlink init error = %v, want symlink refusal", err)
	}
	if raw := string(mustRead(t, target)); raw != "synthetic-outside\n" {
		t.Fatalf("symlink target modified: %q", raw)
	}

	sharedRoot := t.TempDir()
	shared := InitLayout{
		HostDir:    filepath.Join(sharedRoot, "same"),
		SecretsDir: filepath.Join(sharedRoot, "same"),
		TLSDir:     filepath.Join(sharedRoot, "tls"),
		StateDir:   filepath.Join(sharedRoot, "state"),
	}
	if err := InitializeSecrets(cfg, shared); err == nil {
		t.Fatal("InitializeSecrets accepted shared directories")
	}
	if _, err := os.Stat(shared.HostDir); !os.IsNotExist(err) {
		t.Fatalf("invalid layout created directories: %v", err)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
