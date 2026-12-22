package web

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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
		layout.HostDir:    {".web-init.lock", "admin-password.txt"},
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
		knownPassword := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0xab}, 32))
		if err := writePrivateFileAtomic(passwordPath, []byte(" "+knownPassword+" \n")); err != nil {
			t.Fatal(err)
		}
		beforePassword := snapshotFileState(t, passwordPath)
		if err := InitializeSecrets(cfg, layout); err != nil {
			t.Fatalf("InitializeSecrets: %v", err)
		}
		assertFileUnchanged(t, passwordPath, beforePassword)
		digest, err := ParsePasswordDigest(string(mustRead(t, filepath.Join(layout.SecretsDir, "web_admin_digest"))))
		if err != nil || !digest.Verify(knownPassword) {
			t.Fatalf("derived digest does not verify existing password: %v", err)
		}
		if _, err := LoadMasterKey(filepath.Join(layout.SecretsDir, "web_master")); err != nil {
			t.Fatalf("master key not generated: %v", err)
		}
		if _, err := os.Stat(filepath.Join(layout.TLSDir, "admin.crt")); err != nil {
			t.Fatalf("certificate not generated: %v", err)
		}
	})

	t.Run("corrupt password without digest preserves file and refuses digest", func(t *testing.T) {
		cfg, _ := newCfg(t)
		root := t.TempDir()
		layout := testInitLayout(root)
		if err := os.MkdirAll(layout.HostDir, 0o700); err != nil {
			t.Fatal(err)
		}
		passwordPath := filepath.Join(layout.HostDir, "admin-password.txt")
		corrupt := "not-a-generated-32-byte-base64url-password\n"
		if err := writePrivateFileAtomic(passwordPath, []byte(corrupt)); err != nil {
			t.Fatal(err)
		}
		beforePassword := snapshotFileState(t, passwordPath)
		err := InitializeSecrets(cfg, layout)
		if err == nil {
			t.Fatal("InitializeSecrets accepted a corrupt password-only file")
		}
		for _, needle := range []string{"password", "restore", "--rotate-admin-password"} {
			if !strings.Contains(err.Error(), needle) {
				t.Fatalf("corrupt password-only error = %v, want %q", err, needle)
			}
		}
		assertFileUnchanged(t, passwordPath, beforePassword)
		for _, path := range []string{
			filepath.Join(layout.SecretsDir, "web_admin_digest"),
			filepath.Join(layout.SecretsDir, "web_master"),
			filepath.Join(layout.TLSDir, "admin.crt"),
			filepath.Join(layout.TLSDir, "admin.key"),
		} {
			if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
				t.Fatalf("corrupt password-only refusal created %s (err=%v)", path, statErr)
			}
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
		err = InitializeSecrets(cfg, layout)
		if err == nil || !strings.Contains(err.Error(), "initialized deployment") ||
			!strings.Contains(err.Error(), "restore") || !strings.Contains(err.Error(), "--rotate-admin-password") {
			t.Fatalf("InitializeSecrets error = %v, want initialized-deployment restore/rotate guidance", err)
		}
		assertFileUnchanged(t, statePath, beforeState)
		assertFileUnchanged(t, masterPath, beforeMaster)
		for _, path := range []string{
			filepath.Join(layout.HostDir, "admin-password.txt"),
			filepath.Join(layout.SecretsDir, "web_admin_digest"),
			filepath.Join(layout.TLSDir, "admin.crt"),
		} {
			if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
				t.Fatalf("failed initialized-deployment init created %s (err=%v)", path, statErr)
			}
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

func TestInitializeSecretsDigestOnlyAndMismatchPreserveFilesAndGuideRecovery(t *testing.T) {
	newCfg := func(t *testing.T) Config {
		t.Helper()
		env := newTestEnv(t)
		cfg := env.cfg
		cfg.Now = func() time.Time { return env.clock.Now() }
		return cfg
	}

	t.Run("digest only preserves digest and asks to restore or rotate", func(t *testing.T) {
		cfg := newCfg(t)
		layout := testInitLayout(t.TempDir())
		if err := os.MkdirAll(layout.SecretsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		digestPath := filepath.Join(layout.SecretsDir, "web_admin_digest")
		digestText, err := GeneratePasswordDigest("synthetic-remembered-password", 1000)
		if err != nil {
			t.Fatal(err)
		}
		if err := writePrivateFileAtomic(digestPath, []byte(digestText+"\n")); err != nil {
			t.Fatal(err)
		}
		beforeDigest := snapshotFileState(t, digestPath)
		err = InitializeSecrets(cfg, layout)
		if err == nil {
			t.Fatal("InitializeSecrets succeeded with a digest but no original password")
		}
		for _, needle := range []string{"restore the original admin password from backup", "--rotate-admin-password"} {
			if !strings.Contains(err.Error(), needle) {
				t.Fatalf("digest-only error = %v, want %q", err, needle)
			}
		}
		assertFileUnchanged(t, digestPath, beforeDigest)
		digest, parseErr := ParsePasswordDigest(string(mustRead(t, digestPath)))
		if parseErr != nil || !digest.Verify("synthetic-remembered-password") {
			t.Fatalf("preserved digest no longer verifies the remembered password: %v", parseErr)
		}
		for _, path := range []string{
			filepath.Join(layout.HostDir, "admin-password.txt"),
			filepath.Join(layout.SecretsDir, "web_master"),
			filepath.Join(layout.TLSDir, "admin.crt"),
		} {
			if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
				t.Fatalf("digest-only refusal created %s (err=%v)", path, statErr)
			}
		}
	})

	t.Run("password and digest mismatch preserves both and asks to restore or rotate", func(t *testing.T) {
		cfg := newCfg(t)
		layout := testInitLayout(t.TempDir())
		for _, dir := range []string{layout.HostDir, layout.SecretsDir} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		passwordPath := filepath.Join(layout.HostDir, "admin-password.txt")
		digestPath := filepath.Join(layout.SecretsDir, "web_admin_digest")
		if err := writePrivateFileAtomic(passwordPath, []byte("synthetic-original-password\n")); err != nil {
			t.Fatal(err)
		}
		digestText, err := GeneratePasswordDigest("synthetic-other-password", 1000)
		if err != nil {
			t.Fatal(err)
		}
		if err := writePrivateFileAtomic(digestPath, []byte(digestText+"\n")); err != nil {
			t.Fatal(err)
		}
		beforePassword := snapshotFileState(t, passwordPath)
		beforeDigest := snapshotFileState(t, digestPath)
		err = InitializeSecrets(cfg, layout)
		if err == nil {
			t.Fatal("InitializeSecrets succeeded on mismatched password and digest")
		}
		for _, needle := range []string{"do not match", "restore", "--rotate-admin-password"} {
			if !strings.Contains(err.Error(), needle) {
				t.Fatalf("mismatch error = %v, want %q", err, needle)
			}
		}
		assertFileUnchanged(t, passwordPath, beforePassword)
		assertFileUnchanged(t, digestPath, beforeDigest)
		for _, path := range []string{
			filepath.Join(layout.SecretsDir, "web_master"),
			filepath.Join(layout.TLSDir, "admin.crt"),
		} {
			if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
				t.Fatalf("mismatch refusal created %s (err=%v)", path, statErr)
			}
		}
	})

	t.Run("corrupt digest preserves password and asks to restore or rotate", func(t *testing.T) {
		cfg := newCfg(t)
		layout := testInitLayout(t.TempDir())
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
		beforePassword := snapshotFileState(t, passwordPath)
		beforeDigest := snapshotFileState(t, digestPath)
		err := InitializeSecrets(cfg, layout)
		if err == nil {
			t.Fatal("InitializeSecrets succeeded on corrupt digest")
		}
		for _, needle := range []string{"invalid", "restore", "--rotate-admin-password"} {
			if !strings.Contains(err.Error(), needle) {
				t.Fatalf("corrupt digest error = %v, want %q", err, needle)
			}
		}
		assertFileUnchanged(t, passwordPath, beforePassword)
		assertFileUnchanged(t, digestPath, beforeDigest)
	})
}

func TestInitializeSecretsRequiresTrueFirstInitForBothMissing(t *testing.T) {
	newCfg := func(t *testing.T) Config {
		t.Helper()
		env := newTestEnv(t)
		cfg := env.cfg
		cfg.Now = func() time.Time { return env.clock.Now() }
		return cfg
	}
	wantGuidance := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("InitializeSecrets succeeded on a known deployment missing password and digest")
		}
		for _, needle := range []string{"initialized deployment", "restore", "--rotate-admin-password"} {
			if !strings.Contains(err.Error(), needle) {
				t.Fatalf("error = %v, want %q", err, needle)
			}
		}
	}
	assertMissing := func(t *testing.T, paths ...string) {
		t.Helper()
		for _, path := range paths {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("refused init created %s (err=%v)", path, err)
			}
		}
	}
	credentialPaths := func(layout InitLayout) []string {
		return []string{
			filepath.Join(layout.HostDir, "admin-password.txt"),
			filepath.Join(layout.SecretsDir, "web_admin_digest"),
		}
	}

	t.Run("certificate pair only is a known deployment", func(t *testing.T) {
		cfg := newCfg(t)
		layout := testInitLayout(t.TempDir())
		if err := os.MkdirAll(layout.TLSDir, 0o700); err != nil {
			t.Fatal(err)
		}
		certPEM, keyPEM, err := GenerateAdminCertificate(cfg.Now())
		if err != nil {
			t.Fatal(err)
		}
		certPath := filepath.Join(layout.TLSDir, "admin.crt")
		keyPath := filepath.Join(layout.TLSDir, "admin.key")
		if err := writePrivateFileAtomic(certPath, certPEM); err != nil {
			t.Fatal(err)
		}
		if err := writePrivateFileAtomic(keyPath, keyPEM); err != nil {
			t.Fatal(err)
		}
		beforeCert := snapshotFileState(t, certPath)
		beforeKey := snapshotFileState(t, keyPath)
		wantGuidance(t, InitializeSecrets(cfg, layout))
		assertFileUnchanged(t, certPath, beforeCert)
		assertFileUnchanged(t, keyPath, beforeKey)
		assertMissing(t, append(credentialPaths(layout),
			filepath.Join(layout.SecretsDir, "web_master"))...)
	})

	t.Run("master key only is a known deployment", func(t *testing.T) {
		cfg := newCfg(t)
		layout := testInitLayout(t.TempDir())
		if err := os.MkdirAll(layout.SecretsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		masterPath := filepath.Join(layout.SecretsDir, "web_master")
		key, err := GenerateMasterKey()
		if err != nil {
			t.Fatal(err)
		}
		if err := writePrivateFileAtomic(masterPath, []byte(encodeMasterKey(key))); err != nil {
			t.Fatal(err)
		}
		beforeMaster := snapshotFileState(t, masterPath)
		wantGuidance(t, InitializeSecrets(cfg, layout))
		assertFileUnchanged(t, masterPath, beforeMaster)
		assertMissing(t, append(credentialPaths(layout),
			filepath.Join(layout.TLSDir, "admin.crt"),
			filepath.Join(layout.TLSDir, "admin.key"))...)
	})

	t.Run("state lock only proves an initialized deployment even without snapshot and master", func(t *testing.T) {
		cfg := newCfg(t)
		layout := testInitLayout(t.TempDir())
		if err := os.MkdirAll(layout.StateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		lockPath := filepath.Join(layout.StateDir, "state.json.lock")
		if err := writePrivateFileAtomic(lockPath, []byte("synthetic-lock\n")); err != nil {
			t.Fatal(err)
		}
		beforeLock := snapshotFileState(t, lockPath)
		wantGuidance(t, InitializeSecrets(cfg, layout))
		assertFileUnchanged(t, lockPath, beforeLock)
		assertMissing(t, append(credentialPaths(layout),
			filepath.Join(layout.SecretsDir, "web_master"),
			filepath.Join(layout.TLSDir, "admin.crt"),
			filepath.Join(layout.TLSDir, "admin.key"))...)
	})

	t.Run("multica_pat directory is existing content and is preserved", func(t *testing.T) {
		cfg := newCfg(t)
		layout := testInitLayout(t.TempDir())
		if err := os.MkdirAll(layout.SecretsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		patDir := filepath.Join(layout.SecretsDir, "multica_pat")
		if err := os.Mkdir(patDir, 0o700); err != nil {
			t.Fatal(err)
		}
		inner := filepath.Join(patDir, "synthetic-entry")
		if err := writePrivateFileAtomic(inner, []byte("synthetic-pat-dir-content\n")); err != nil {
			t.Fatal(err)
		}
		beforeInner := snapshotFileState(t, inner)
		err := InitializeSecrets(cfg, layout)
		if err == nil {
			t.Fatal("InitializeSecrets treated a multica_pat directory as an optional file")
		}
		if !strings.Contains(err.Error(), "multica_pat") || !strings.Contains(err.Error(), "regular file") {
			t.Fatalf("multica_pat directory error = %v, want exact entry and regular-file guidance", err)
		}
		if info, statErr := os.Lstat(patDir); statErr != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("multica_pat directory changed: info=%v err=%v", info, statErr)
		}
		assertFileUnchanged(t, inner, beforeInner)
		for _, path := range []string{
			filepath.Join(layout.HostDir, "admin-password.txt"),
			filepath.Join(layout.SecretsDir, "web_admin_digest"),
			filepath.Join(layout.SecretsDir, "web_master"),
			filepath.Join(layout.TLSDir, "admin.crt"),
			filepath.Join(layout.TLSDir, "admin.key"),
		} {
			if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
				t.Fatalf("multica_pat directory refusal created %s (err=%v)", path, statErr)
			}
		}
	})

	t.Run("multica_pat symlink is existing content and is preserved", func(t *testing.T) {
		cfg := newCfg(t)
		layout := testInitLayout(t.TempDir())
		if err := os.MkdirAll(layout.SecretsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "outside-pat")
		if err := writePrivateFileAtomic(outside, []byte("synthetic-outside-pat\n")); err != nil {
			t.Fatal(err)
		}
		beforeOutside := snapshotFileState(t, outside)
		patLink := filepath.Join(layout.SecretsDir, "multica_pat")
		if err := os.Symlink(outside, patLink); err != nil {
			t.Fatal(err)
		}
		err := InitializeSecrets(cfg, layout)
		if err == nil {
			t.Fatal("InitializeSecrets treated a multica_pat symlink as an optional file")
		}
		if !strings.Contains(err.Error(), "multica_pat") || !strings.Contains(err.Error(), "regular file") {
			t.Fatalf("multica_pat symlink error = %v, want exact entry and regular-file guidance", err)
		}
		if info, statErr := os.Lstat(patLink); statErr != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("multica_pat symlink changed: info=%v err=%v", info, statErr)
		}
		if target, readErr := os.Readlink(patLink); readErr != nil || target != outside {
			t.Fatalf("multica_pat symlink target = %q err=%v, want %q", target, readErr, outside)
		}
		assertFileUnchanged(t, outside, beforeOutside)
		for _, path := range []string{
			filepath.Join(layout.HostDir, "admin-password.txt"),
			filepath.Join(layout.SecretsDir, "web_admin_digest"),
			filepath.Join(layout.SecretsDir, "web_master"),
			filepath.Join(layout.TLSDir, "admin.crt"),
			filepath.Join(layout.TLSDir, "admin.key"),
		} {
			if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
				t.Fatalf("multica_pat symlink refusal created %s (err=%v)", path, statErr)
			}
		}
	})

	t.Run("optional multica_pat regular file alone still counts as true first initialization", func(t *testing.T) {
		cfg := newCfg(t)
		layout := testInitLayout(t.TempDir())
		if err := os.MkdirAll(layout.SecretsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		patPath := filepath.Join(layout.SecretsDir, "multica_pat")
		if err := writePrivateFileAtomic(patPath, []byte("synthetic-pat-value\n")); err != nil {
			t.Fatal(err)
		}
		beforePAT := snapshotFileState(t, patPath)
		if err := InitializeSecrets(cfg, layout); err != nil {
			t.Fatalf("InitializeSecrets with only optional multica_pat present: %v", err)
		}
		assertFileUnchanged(t, patPath, beforePAT)
		passwordPath := filepath.Join(layout.HostDir, "admin-password.txt")
		password := strings.TrimSpace(string(mustRead(t, passwordPath)))
		digest, err := ParsePasswordDigest(string(mustRead(t, filepath.Join(layout.SecretsDir, "web_admin_digest"))))
		if err != nil || !digest.Verify(password) {
			t.Fatalf("generated pair invalid: %v", err)
		}
		beforePassword := snapshotFileState(t, passwordPath)
		beforeDigest := snapshotFileState(t, filepath.Join(layout.SecretsDir, "web_admin_digest"))
		if err := InitializeSecrets(cfg, layout); err != nil {
			t.Fatalf("second InitializeSecrets: %v", err)
		}
		assertFileUnchanged(t, passwordPath, beforePassword)
		assertFileUnchanged(t, filepath.Join(layout.SecretsDir, "web_admin_digest"), beforeDigest)
		assertFileUnchanged(t, patPath, beforePAT)
	})
}

func TestRotateAdminPasswordRecoversCredentialStatesAndPreservesOtherArtifacts(t *testing.T) {
	type fixture struct {
		cfg          Config
		layout       InitLayout
		oldPassword  string
		oldDigest    string
		passwordPath string
		digestPath   string
		statePath    string
		lockPath     string
		patPath      string
	}
	newFixture := func(t *testing.T) fixture {
		t.Helper()
		env := newTestEnv(t)
		cfg := env.cfg
		cfg.Now = func() time.Time { return env.clock.Now() }
		layout := testInitLayout(t.TempDir())
		if err := InitializeSecrets(cfg, layout); err != nil {
			t.Fatalf("initial InitializeSecrets: %v", err)
		}
		passwordPath := filepath.Join(layout.HostDir, "admin-password.txt")
		digestPath := filepath.Join(layout.SecretsDir, "web_admin_digest")
		statePath := filepath.Join(layout.StateDir, "state.json")
		lockPath := filepath.Join(layout.StateDir, "state.json.lock")
		patPath := filepath.Join(layout.SecretsDir, "multica_pat")
		if err := writePrivateFileAtomic(statePath, []byte("{\"synthetic\":\"state\"}\n")); err != nil {
			t.Fatal(err)
		}
		if err := writePrivateFileAtomic(lockPath, []byte("synthetic-lock\n")); err != nil {
			t.Fatal(err)
		}
		if err := writePrivateFileAtomic(patPath, []byte("synthetic-pat-value\n")); err != nil {
			t.Fatal(err)
		}
		return fixture{
			cfg:          cfg,
			layout:       layout,
			oldPassword:  strings.TrimSpace(string(mustRead(t, passwordPath))),
			oldDigest:    strings.TrimSpace(string(mustRead(t, digestPath))),
			passwordPath: passwordPath,
			digestPath:   digestPath,
			statePath:    statePath,
			lockPath:     lockPath,
			patPath:      patPath,
		}
	}

	cases := []struct {
		name   string
		mutate func(t *testing.T, f fixture)
	}{
		{
			name: "valid pair",
			mutate: func(t *testing.T, f fixture) {
			},
		},
		{
			name: "digest only",
			mutate: func(t *testing.T, f fixture) {
				if err := os.Remove(f.passwordPath); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "password and digest mismatch",
			mutate: func(t *testing.T, f fixture) {
				other, err := GeneratePasswordDigest("synthetic-other-password", 1000)
				if err != nil {
					t.Fatal(err)
				}
				if err := writePrivateFileAtomic(f.digestPath, []byte(other+"\n")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "corrupt digest",
			mutate: func(t *testing.T, f fixture) {
				if err := writePrivateFileAtomic(f.digestPath, []byte("broken\n")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "both credential files missing on initialized deployment",
			mutate: func(t *testing.T, f fixture) {
				if err := os.Remove(f.passwordPath); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(f.digestPath); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tc.mutate(t, f)
			preserved := []string{
				filepath.Join(f.layout.TLSDir, "admin.crt"),
				filepath.Join(f.layout.TLSDir, "admin.key"),
				filepath.Join(f.layout.SecretsDir, "web_master"),
				f.statePath,
				f.lockPath,
				f.patPath,
			}
			before := map[string]fileSnapshot{}
			for _, path := range preserved {
				before[path] = snapshotFileState(t, path)
			}
			// Rotation must not prepare or tighten the TLS/state directories.
			for _, dir := range []string{f.layout.TLSDir, f.layout.StateDir} {
				if err := os.Chmod(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			tlsBefore, err := os.Lstat(f.layout.TLSDir)
			if err != nil {
				t.Fatal(err)
			}
			stateBefore, err := os.Lstat(f.layout.StateDir)
			if err != nil {
				t.Fatal(err)
			}
			if err := RotateAdminPassword(f.cfg, f.layout); err != nil {
				t.Fatalf("RotateAdminPassword: %v", err)
			}
			for _, path := range preserved {
				assertFileUnchanged(t, path, before[path])
			}
			for _, dir := range []string{f.layout.HostDir, f.layout.SecretsDir} {
				assertPerm(t, dir, 0o700)
			}
			tlsAfter, err := os.Lstat(f.layout.TLSDir)
			if err != nil {
				t.Fatal(err)
			}
			stateAfter, err := os.Lstat(f.layout.StateDir)
			if err != nil {
				t.Fatal(err)
			}
			if tlsAfter.Mode() != tlsBefore.Mode() || !tlsAfter.ModTime().Equal(tlsBefore.ModTime()) {
				t.Fatalf("rotation changed TLS directory metadata: before=%v after=%v", tlsBefore, tlsAfter)
			}
			if stateAfter.Mode() != stateBefore.Mode() || !stateAfter.ModTime().Equal(stateBefore.ModTime()) {
				t.Fatalf("rotation changed state directory metadata: before=%v after=%v", stateBefore, stateAfter)
			}
			assertPerm(t, f.passwordPath, 0o600)
			assertPerm(t, f.digestPath, 0o600)
			newPassword := strings.TrimSpace(string(mustRead(t, f.passwordPath)))
			if newPassword == "" || newPassword == f.oldPassword {
				t.Fatalf("rotated password is empty or unchanged")
			}
			newDigestText := strings.TrimSpace(string(mustRead(t, f.digestPath)))
			if newDigestText == f.oldDigest || strings.Contains(newDigestText, newPassword) {
				t.Fatalf("rotated digest is unchanged or contains the new password")
			}
			newDigest, err := ParsePasswordDigest(newDigestText)
			if err != nil {
				t.Fatalf("rotated digest invalid: %v", err)
			}
			if !newDigest.Verify(newPassword) {
				t.Fatal("rotated digest does not verify the new password")
			}
			if newDigest.Verify(f.oldPassword) || newDigest.Verify("synthetic-other-password") {
				t.Fatal("rotated digest still verifies an old password")
			}
		})
	}
}

func TestRotateAdminPasswordOnlyPreparesPasswordAndDigestDirs(t *testing.T) {
	env := newTestEnv(t)
	cfg := env.cfg
	cfg.Now = func() time.Time { return env.clock.Now() }
	layout := testInitLayout(t.TempDir())
	for _, dir := range []string{layout.HostDir, layout.SecretsDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := RotateAdminPassword(cfg, layout); err != nil {
		t.Fatalf("RotateAdminPassword: %v", err)
	}
	for _, dir := range []string{layout.HostDir, layout.SecretsDir} {
		assertPerm(t, dir, 0o700)
	}
	for _, dir := range []string{layout.TLSDir, layout.StateDir} {
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Fatalf("rotation prepared %s (err=%v), want only password/digest directories", dir, err)
		}
	}
	password := strings.TrimSpace(string(mustRead(t, filepath.Join(layout.HostDir, "admin-password.txt"))))
	digest, err := ParsePasswordDigest(string(mustRead(t, filepath.Join(layout.SecretsDir, "web_admin_digest"))))
	if err != nil || !digest.Verify(password) {
		t.Fatalf("rotation without TLS/state directories produced invalid pair: %v", err)
	}
	if _, err := os.Stat(filepath.Join(layout.HostDir, webInitLockFileName)); err != nil {
		t.Fatalf("rotation did not keep deployment lock file: %v", err)
	}
}

func TestRotateAdminPasswordRefusesSymlinkWithoutWriting(t *testing.T) {
	env := newTestEnv(t)
	cfg := env.cfg
	cfg.Now = func() time.Time { return env.clock.Now() }
	layout := testInitLayout(t.TempDir())
	if err := InitializeSecrets(cfg, layout); err != nil {
		t.Fatal(err)
	}
	passwordPath := filepath.Join(layout.HostDir, "admin-password.txt")
	digestPath := filepath.Join(layout.SecretsDir, "web_admin_digest")
	if err := os.Remove(passwordPath); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside-password")
	if err := os.WriteFile(outside, []byte("synthetic-outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, passwordPath); err != nil {
		t.Fatal(err)
	}
	beforeDigest := snapshotFileState(t, digestPath)
	err := RotateAdminPassword(cfg, layout)
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("RotateAdminPassword error = %v, want symlink refusal", err)
	}
	if raw := string(mustRead(t, outside)); raw != "synthetic-outside\n" {
		t.Fatalf("symlink target modified: %q", raw)
	}
	assertFileUnchanged(t, digestPath, beforeDigest)
}

func TestRunInitRotationCLIOutputsOnlyPathsAndRestartGuidance(t *testing.T) {
	env := newTestEnv(t)
	cfg := env.cfg
	cfg.Now = func() time.Time { return env.clock.Now() }
	root := t.TempDir()
	layout := testInitLayout(root)
	args := []string{
		"--host-dir", layout.HostDir,
		"--secrets-dir", layout.SecretsDir,
		"--tls-dir", layout.TLSDir,
		"--state-dir", layout.StateDir,
	}
	if code := RunInit(cfg, args); code != 0 {
		t.Fatalf("first web-init exit code = %d stderr=%s", code, env.stderr.String())
	}
	passwordPath := filepath.Join(layout.HostDir, "admin-password.txt")
	oldPassword := strings.TrimSpace(string(mustRead(t, passwordPath)))
	env.stdout.Reset()
	env.stderr.Reset()
	if code := RunInit(cfg, append(append([]string{}, args...), "--rotate-admin-password")); code != 0 {
		t.Fatalf("rotate web-init exit code = %d stderr=%s", code, env.stderr.String())
	}
	output := env.stdout.String()
	for _, needle := range []string{
		"rotated",
		"still verifies the old password",
		"existing sessions remain valid",
		"new password is not active yet",
		"until the service restarts",
		"restart the admin service",
		"docker compose -f docker-compose.yml -f docker-compose.web.yml up -d --force-recreate runtime",
		"interrupted between the password and digest writes",
		"run web-init --rotate-admin-password again",
		filepath.Join(layout.HostDir, "admin-password.txt"),
	} {
		if !strings.Contains(output, needle) {
			t.Fatalf("rotate output missing %q: %s", needle, output)
		}
	}
	newPassword := strings.TrimSpace(string(mustRead(t, passwordPath)))
	if newPassword == oldPassword || newPassword == "" {
		t.Fatal("rotate CLI did not replace the password")
	}
	if strings.Contains(output, newPassword) || strings.Contains(output, oldPassword) {
		t.Fatal("rotate CLI output contains a password")
	}
	digest, err := ParsePasswordDigest(string(mustRead(t, filepath.Join(layout.SecretsDir, "web_admin_digest"))))
	if err != nil || !digest.Verify(newPassword) {
		t.Fatalf("rotate CLI digest invalid: %v", err)
	}
	env.stdout.Reset()
	if code := RunInit(cfg, []string{"--help"}); code != 0 || !strings.Contains(env.stdout.String(), "--rotate-admin-password") {
		t.Fatalf("web-init --help missing rotation flag: code=%d output=%s", code, env.stdout.String())
	}
	if code := RunInit(cfg, []string{"--rotate-admin-password", "--unknown"}); code != 2 {
		t.Fatalf("web-init unknown argument exit code = %d, want 2", code)
	}
}

func assertWebInitLockReleased(t *testing.T, path string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("opening lock file %s for release check: %v", path, err)
	}
	defer file.Close()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("deployment lock %s was not released: %v", path, err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatalf("releasing test lock check %s: %v", path, err)
	}
}

func holdWebInitLockFile(t *testing.T, path string) *os.File {
	t.Helper()
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("opening lock file %s: %v", path, err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		t.Fatalf("holding lock file %s: %v", path, err)
	}
	return file
}

func releaseWebInitLockFile(t *testing.T, file *os.File) {
	t.Helper()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_UN); err != nil {
		_ = file.Close()
		t.Fatalf("unlocking lock file: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("closing lock file: %v", err)
	}
}

func TestRotateAdminPasswordReportsDigestGenerationHalfFailure(t *testing.T) {
	env := newTestEnv(t)
	cfg := env.cfg
	cfg.Now = func() time.Time { return env.clock.Now() }
	layout := testInitLayout(t.TempDir())
	if err := InitializeSecrets(cfg, layout); err != nil {
		t.Fatalf("initial InitializeSecrets: %v", err)
	}
	passwordPath := filepath.Join(layout.HostDir, "admin-password.txt")
	digestPath := filepath.Join(layout.SecretsDir, "web_admin_digest")
	oldPassword := strings.TrimSpace(string(mustRead(t, passwordPath)))
	beforeDigest := snapshotFileState(t, digestPath)

	originalGenerate := rotateGenerateDigest
	rotateGenerateDigest = func(string, int) (string, error) {
		return "", errors.New("synthetic digest generation failure")
	}
	defer func() { rotateGenerateDigest = originalGenerate }()

	err := RotateAdminPassword(cfg, layout)
	if err == nil {
		t.Fatal("rotation succeeded despite synthetic digest generation failure")
	}
	for _, needle := range []string{
		"password file was already replaced",
		"digest file was not updated",
		"now mismatch",
		"new password cannot log in",
		"rerun web-init --rotate-admin-password",
		"synthetic digest generation failure",
	} {
		if !strings.Contains(err.Error(), needle) {
			t.Fatalf("digest-generation half-failure error = %v, missing %q", err, needle)
		}
	}
	partialPassword := strings.TrimSpace(string(mustRead(t, passwordPath)))
	if partialPassword == oldPassword || partialPassword == "" {
		t.Fatal("password was not replaced before digest generation failed")
	}
	if strings.Contains(err.Error(), partialPassword) {
		t.Fatal("digest-generation half-failure error contains the new password")
	}
	assertFileUnchanged(t, digestPath, beforeDigest)
	assertWebInitLockReleased(t, filepath.Join(layout.HostDir, webInitLockFileName))
}

func TestRotateAdminPasswordReportsTrailingPermissionFailureSeparately(t *testing.T) {
	for _, base := range []string{"admin-password.txt", "web_admin_digest"} {
		t.Run(base, func(t *testing.T) {
			env := newTestEnv(t)
			cfg := env.cfg
			cfg.Now = func() time.Time { return env.clock.Now() }
			layout := testInitLayout(t.TempDir())
			if err := InitializeSecrets(cfg, layout); err != nil {
				t.Fatalf("initial InitializeSecrets: %v", err)
			}
			passwordPath := filepath.Join(layout.HostDir, "admin-password.txt")
			digestPath := filepath.Join(layout.SecretsDir, "web_admin_digest")
			oldPassword := strings.TrimSpace(string(mustRead(t, passwordPath)))
			oldDigest := strings.TrimSpace(string(mustRead(t, digestPath)))

			originalCheck := rotateEnsurePrivateFileMode
			rotateEnsurePrivateFileMode = func(path string) error {
				if filepath.Base(path) == base {
					return errors.New("synthetic permission check failure")
				}
				return originalCheck(path)
			}
			defer func() { rotateEnsurePrivateFileMode = originalCheck }()

			err := RotateAdminPassword(cfg, layout)
			if err == nil {
				t.Fatal("rotation succeeded despite synthetic trailing permission failure")
			}
			for _, needle := range []string{
				"were both replaced and now match",
				"final permission check failed",
				base + " file",
				"synthetic permission check failure",
				"0600",
			} {
				if !strings.Contains(err.Error(), needle) {
					t.Fatalf("trailing permission error = %v, missing %q", err, needle)
				}
			}
			newPassword := strings.TrimSpace(string(mustRead(t, passwordPath)))
			newDigestText := strings.TrimSpace(string(mustRead(t, digestPath)))
			if newPassword == "" || newPassword == oldPassword {
				t.Fatal("rotation did not replace the password before the permission check")
			}
			if newDigestText == oldDigest {
				t.Fatal("rotation did not replace the digest before the permission check")
			}
			if strings.Contains(err.Error(), newPassword) || strings.Contains(err.Error(), newDigestText) {
				t.Fatal("trailing permission error contains credential material")
			}
			digest, parseErr := ParsePasswordDigest(newDigestText)
			if parseErr != nil || !digest.Verify(newPassword) {
				t.Fatalf("credentials were not a matching pair before the permission check: %v", parseErr)
			}
			assertWebInitLockReleased(t, filepath.Join(layout.HostDir, webInitLockFileName))
		})
	}
}

func TestWebInitAndRotationShareDeploymentLock(t *testing.T) {
	env := newTestEnv(t)
	cfg := env.cfg
	cfg.Now = func() time.Time { return env.clock.Now() }
	layout := testInitLayout(t.TempDir())
	if err := InitializeSecrets(cfg, layout); err != nil {
		t.Fatalf("initial InitializeSecrets: %v", err)
	}
	lockPath := filepath.Join(layout.HostDir, webInitLockFileName)
	passwordPath := filepath.Join(layout.HostDir, "admin-password.txt")
	digestPath := filepath.Join(layout.SecretsDir, "web_admin_digest")
	oldPassword := strings.TrimSpace(string(mustRead(t, passwordPath)))

	holder := holdWebInitLockFile(t, lockPath)
	initDone := make(chan error, 1)
	rotateDone := make(chan error, 1)
	go func() { initDone <- InitializeSecrets(cfg, layout) }()
	go func() { rotateDone <- RotateAdminPassword(cfg, layout) }()

	// While the deployment lock is held by another process, neither ordinary
	// web-init nor rotation may read the decision and write files.
	select {
	case err := <-initDone:
		t.Fatalf("InitializeSecrets completed while the deployment lock was held: %v", err)
	case err := <-rotateDone:
		t.Fatalf("RotateAdminPassword completed while the deployment lock was held: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if got := strings.TrimSpace(string(mustRead(t, passwordPath))); got != oldPassword {
		releaseWebInitLockFile(t, holder)
		t.Fatal("rotation wrote a password while the deployment lock was held")
	}
	releaseWebInitLockFile(t, holder)

	for _, result := range []struct {
		name string
		done chan error
	}{{"InitializeSecrets", initDone}, {"RotateAdminPassword", rotateDone}} {
		select {
		case err := <-result.done:
			if err != nil {
				t.Fatalf("%s after lock release: %v", result.name, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s did not finish after lock release", result.name)
		}
	}

	finalPassword := strings.TrimSpace(string(mustRead(t, passwordPath)))
	digest, err := ParsePasswordDigest(string(mustRead(t, digestPath)))
	if err != nil || !digest.Verify(finalPassword) {
		t.Fatalf("final credential pair after concurrent operations is inconsistent: %v", err)
	}
	if finalPassword == oldPassword {
		t.Fatal("rotation did not replace the password")
	}
	info, err := os.Lstat(lockPath)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("deployment lock file after operations: info=%v err=%v", info, err)
	}
	check, err := os.OpenFile(lockPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("opening lock file for release check: %v", err)
	}
	defer check.Close()
	if err := syscall.Flock(int(check.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("deployment lock was still held after operations completed: %v", err)
	}
	_ = syscall.Flock(int(check.Fd()), syscall.LOCK_UN)
}

func TestWebInitLockWaitIsBoundedAndExplicit(t *testing.T) {
	env := newTestEnv(t)
	cfg := env.cfg
	cfg.Now = func() time.Time { return env.clock.Now() }
	layout := testInitLayout(t.TempDir())
	if err := InitializeSecrets(cfg, layout); err != nil {
		t.Fatalf("initial InitializeSecrets: %v", err)
	}
	lockPath := filepath.Join(layout.HostDir, webInitLockFileName)
	passwordPath := filepath.Join(layout.HostDir, "admin-password.txt")
	digestPath := filepath.Join(layout.SecretsDir, "web_admin_digest")
	beforePassword := snapshotFileState(t, passwordPath)
	beforeDigest := snapshotFileState(t, digestPath)

	oldWait := webInitLockWait
	webInitLockWait = 120 * time.Millisecond
	defer func() { webInitLockWait = oldWait }()
	holder := holdWebInitLockFile(t, lockPath)
	defer releaseWebInitLockFile(t, holder)

	for _, op := range []struct {
		name string
		run  func() error
	}{
		{"InitializeSecrets", func() error { return InitializeSecrets(cfg, layout) }},
		{"RotateAdminPassword", func() error { return RotateAdminPassword(cfg, layout) }},
	} {
		start := time.Now()
		err := op.run()
		elapsed := time.Since(start)
		if err == nil {
			t.Fatalf("%s succeeded while deployment lock was held", op.name)
		}
		if !strings.Contains(err.Error(), "another web-init or password rotation is in progress") || !strings.Contains(err.Error(), "retry") {
			t.Fatalf("%s lock contention error = %v, want explicit retry guidance", op.name, err)
		}
		if elapsed < 80*time.Millisecond || elapsed > time.Second {
			t.Fatalf("%s lock wait elapsed = %v, want bounded wait", op.name, elapsed)
		}
	}
	assertFileUnchanged(t, passwordPath, beforePassword)
	assertFileUnchanged(t, digestPath, beforeDigest)
}

func TestRotateAdminPasswordReleasesLockAfterSecondWriteFailure(t *testing.T) {
	env := newTestEnv(t)
	cfg := env.cfg
	cfg.Now = func() time.Time { return env.clock.Now() }
	layout := testInitLayout(t.TempDir())
	if err := InitializeSecrets(cfg, layout); err != nil {
		t.Fatalf("initial InitializeSecrets: %v", err)
	}
	passwordPath := filepath.Join(layout.HostDir, "admin-password.txt")
	digestPath := filepath.Join(layout.SecretsDir, "web_admin_digest")
	oldPassword := strings.TrimSpace(string(mustRead(t, passwordPath)))
	beforeDigest := snapshotFileState(t, digestPath)

	originalWrite := rotateAtomicWrite
	failDigest := true
	var writes []string
	rotateAtomicWrite = func(path string, data []byte) error {
		writes = append(writes, filepath.Base(path))
		if failDigest && filepath.Base(path) == "web_admin_digest" {
			return errors.New("synthetic digest write failure")
		}
		return originalWrite(path, data)
	}
	defer func() { rotateAtomicWrite = originalWrite }()

	err := RotateAdminPassword(cfg, layout)
	if err == nil {
		t.Fatal("rotation succeeded despite the synthetic digest write failure")
	}
	for _, needle := range []string{
		"password file was already replaced",
		"digest file was not updated",
		"now mismatch",
		"new password cannot log in",
		"rerun web-init --rotate-admin-password",
		"synthetic digest write failure",
	} {
		if !strings.Contains(err.Error(), needle) {
			t.Fatalf("second-write failure error = %v, missing %q", err, needle)
		}
	}
	if len(writes) != 2 || writes[0] != "admin-password.txt" || writes[1] != "web_admin_digest" {
		t.Fatalf("rotation write order = %v, want password then digest", writes)
	}
	partialPassword := strings.TrimSpace(string(mustRead(t, passwordPath)))
	if partialPassword == oldPassword || partialPassword == "" {
		t.Fatal("password was not written before the failed digest write")
	}
	if strings.Contains(err.Error(), partialPassword) {
		t.Fatal("half-failure error contains the new password")
	}
	assertFileUnchanged(t, digestPath, beforeDigest)
	assertWebInitLockReleased(t, filepath.Join(layout.HostDir, webInitLockFileName))

	// The lock must have been released even though the second write failed, so
	// an explicit retry can complete a fresh consistent pair.
	failDigest = false
	if err := RotateAdminPassword(cfg, layout); err != nil {
		t.Fatalf("rotation retry after second-write failure: %v", err)
	}
	finalPassword := strings.TrimSpace(string(mustRead(t, passwordPath)))
	digest, err := ParsePasswordDigest(string(mustRead(t, digestPath)))
	if err != nil || !digest.Verify(finalPassword) {
		t.Fatalf("final pair after retry is inconsistent: %v", err)
	}
	if finalPassword == partialPassword {
		t.Fatal("retry did not generate a new password")
	}
	lockPath := filepath.Join(layout.HostDir, webInitLockFileName)
	info, err := os.Lstat(lockPath)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("lock file after failed second write + retry: info=%v err=%v", info, err)
	}
}
