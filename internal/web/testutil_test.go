package web

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

const testAdminPassword = "synthetic-admin-password-for-tests"

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func newSyncBuffer() *syncBuffer {
	return &syncBuffer{}
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

type testEnv struct {
	dir      string
	cfg      Config
	clock    *testClock
	stderr   *syncBuffer
	stdout   *syncBuffer
	password string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	hostDir := filepath.Join(dir, "host")
	secretsDir := filepath.Join(dir, "secrets")
	tlsDir := filepath.Join(dir, "tls")
	home := filepath.Join(dir, "home")
	for _, path := range []string{
		dataDir, hostDir, secretsDir, tlsDir, home,
		filepath.Join(home, ".multica"),
		filepath.Join(home, ".dsh"),
		filepath.Join(home, ".codex"),
		filepath.Join(home, ".claude"),
	} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 23, 8, 30, 0, 0, time.UTC)
	clock := &testClock{t: now}
	digest, err := GeneratePasswordDigest(testAdminPassword, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFileAtomic(filepath.Join(secretsDir, "web_admin_digest"), []byte(digest+"\n")); err != nil {
		t.Fatal(err)
	}
	key, err := GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFileAtomic(filepath.Join(secretsDir, "web_master"), []byte(encodeMasterKey(key))); err != nil {
		t.Fatal(err)
	}
	certPEM, keyPEM, err := GenerateAdminCertificate(now)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFileAtomic(filepath.Join(tlsDir, "admin.crt"), certPEM); err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFileAtomic(filepath.Join(tlsDir, "admin.key"), keyPEM); err != nil {
		t.Fatal(err)
	}
	stderr := newSyncBuffer()
	stdout := newSyncBuffer()
	cfg := Config{
		ListenAddr:       "127.0.0.1:0",
		DataDir:          dataDir,
		CertFile:         filepath.Join(tlsDir, "admin.crt"),
		KeyFile:          filepath.Join(tlsDir, "admin.key"),
		AdminDigestFile:  filepath.Join(secretsDir, "web_admin_digest"),
		MasterKeyFile:    filepath.Join(secretsDir, "web_master"),
		StateFile:        filepath.Join(dataDir, "state.json"),
		Home:             home,
		Profile:          "main",
		DeviceName:       "dev-test",
		DefaultWorkspace: "",
		WorkspacesRoot:   filepath.Join(home, "workspace", ".multica-runs"),
		SessionIdle:      DefaultSessionIdle,
		SessionMax:       DefaultSessionMax,
		PreSessionTTL:    DefaultPreSessionTTL,
		LoginWindow:      DefaultLoginWindow,
		LoginMaxAttempts: DefaultLoginMaxAttempts,
		CLIProbeTimeout:  2 * time.Second,
		Now:              clock.Now,
		StartedAt:        now,
		Stdout:           stdout,
		Stderr:           stderr,
		LookPath: func(name string) (string, error) {
			return "/usr/local/bin/" + name, nil
		},
		RunCommand: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return []byte(filepath.Base(name) + " 1.0.0-test\n"), nil
		},
		AccessCheck: func(path string) error { return nil },
		Hostname:    func() (string, error) { return "runtime-test-host", nil },
		Getwd:       func() (string, error) { return "/workspace", nil },
		Username:    func() string { return "ubuntu" },
	}
	return &testEnv{dir: dir, cfg: cfg, clock: clock, stderr: stderr, stdout: stdout, password: testAdminPassword}
}

func newTestServer(t *testing.T) (*Server, *testEnv) {
	t.Helper()
	env := newTestEnv(t)
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return srv, env
}

func performRequest(s *Server, method, path string, form url.Values, headers map[string]string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	target := s.scheme() + "://127.0.0.1:18443" + path
	req := httptest.NewRequest(method, target, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for key, value := range headers {
		if strings.EqualFold(key, "Host") {
			req.Host = value
			continue
		}
		req.Header.Set(key, value)
	}
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func cookieByName(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, cookie := range rec.Result().Cookies() {
		if cookie.Name == name {
			return cookie
		}
	}
	return nil
}

var csrfInputRE = regexp.MustCompile(`name="csrf_token" value="([^"]+)"`)
var csrfMetaRE = regexp.MustCompile(`name="csrf-token" content="([^"]+)"`)

func extractCSRFInput(t *testing.T, body string) string {
	t.Helper()
	match := csrfInputRE.FindStringSubmatch(body)
	if len(match) != 2 {
		t.Fatalf("csrf hidden input not found in body: %.500s", body)
	}
	return match[1]
}

func extractCSRFMeta(t *testing.T, body string) string {
	t.Helper()
	match := csrfMetaRE.FindStringSubmatch(body)
	if len(match) != 2 {
		t.Fatalf("csrf meta not found in body: %.500s", body)
	}
	return match[1]
}

func getLoginPreSession(t *testing.T, s *Server) (*http.Cookie, string) {
	t.Helper()
	rec := performRequest(s, http.MethodGet, "/", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d", rec.Code)
	}
	pre := cookieByName(rec, s.preSessionCookieName())
	if pre == nil {
		t.Fatal("pre-session cookie missing")
	}
	return pre, extractCSRFInput(t, rec.Body.String())
}

func loginSession(t *testing.T, s *Server) (*http.Cookie, string) {
	t.Helper()
	pre, csrf := getLoginPreSession(t, s)
	rec := performRequest(s, http.MethodPost, "/login", url.Values{
		"csrf_token": {csrf},
		"password":   {testAdminPassword},
	}, map[string]string{"Origin": s.scheme() + "://127.0.0.1:18443"}, pre)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /login status = %d body=%s", rec.Code, rec.Body.String())
	}
	session := cookieByName(rec, s.sessionCookieName())
	if session == nil {
		t.Fatal("session cookie missing")
	}
	return session, csrf
}

func overviewCSRF(t *testing.T, s *Server, session *http.Cookie) string {
	t.Helper()
	rec := performRequest(s, http.MethodGet, "/", nil, nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("authenticated GET / status = %d", rec.Code)
	}
	return extractCSRFMeta(t, rec.Body.String())
}

func writeTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}
