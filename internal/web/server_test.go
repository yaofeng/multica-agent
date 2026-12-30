package web

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func assertSecurityHeaders(t *testing.T, rec interface{ Result() *http.Response }, label string) {
	t.Helper()
	assertBaseSecurityHeaders(t, rec, label)
	headers := rec.Result().Header
	checks := map[string]string{
		"Cache-Control": "no-store",
		"Pragma":        "no-cache",
		"Expires":       "0",
	}
	for name, want := range checks {
		got := headers.Get(name)
		if !strings.Contains(got, want) {
			t.Errorf("%s: header %s = %q, want contains %q", label, name, got, want)
		}
	}
}

func assertStaticAssetSecurityHeaders(t *testing.T, rec interface{ Result() *http.Response }, label string) {
	t.Helper()
	assertBaseSecurityHeaders(t, rec, label)
	headers := rec.Result().Header
	if got := headers.Get("Cache-Control"); !strings.Contains(got, "public") || !strings.Contains(got, "immutable") || !strings.Contains(got, "max-age=31536000") {
		t.Errorf("%s: static Cache-Control = %q, want immutable public cache", label, got)
	}
	if got := headers.Get("ETag"); len(got) < 3 || got[0] != '"' || got[len(got)-1] != '"' {
		t.Errorf("%s: static ETag = %q, want strong quoted hash", label, got)
	}
	if got := headers.Get("Pragma"); got != "" {
		t.Errorf("%s: static Pragma = %q, want empty", label, got)
	}
}

func assertBaseSecurityHeaders(t *testing.T, rec interface{ Result() *http.Response }, label string) {
	t.Helper()
	headers := rec.Result().Header
	checks := map[string]string{
		"X-Content-Type-Options":       "nosniff",
		"X-Frame-Options":              "DENY",
		"Content-Security-Policy":      "frame-ancestors 'none'",
		"Cross-Origin-Resource-Policy": "same-origin",
		"Referrer-Policy":              "same-origin",
	}
	for name, want := range checks {
		got := headers.Get(name)
		if !strings.Contains(got, want) {
			t.Errorf("%s: header %s = %q, want contains %q", label, name, got, want)
		}
	}
	if csp := headers.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "form-action 'self'") {
		t.Errorf("%s: CSP missing base directives: %q", label, csp)
	}
	if headers.Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("%s: CORS header must not be set", label)
	}
}

func TestUnauthenticatedPagesAndAPIExposeNoConfig(t *testing.T) {
	srv, _ := newTestServer(t)
	rec := performRequest(srv, http.MethodGet, "/", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "进入管理台") {
		t.Fatal("login page missing heading")
	}
	for _, forbidden := range []string{"runtime-test-host", "/workspace", "dev-test", testAdminPassword, "admin.crt", "web_master", "state.json"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("login page leaked %q", forbidden)
		}
	}
	pre := cookieByName(rec, preSessionCookieName)
	if pre == nil {
		t.Fatal("pre-session cookie missing")
	}
	if pre.Secure != true || pre.HttpOnly != true || pre.SameSite != http.SameSiteStrictMode || pre.Path != "/" || pre.Domain != "" {
		t.Fatalf("pre-session cookie attributes = %+v", pre)
	}
	if pre.MaxAge != int(DefaultPreSessionTTL/time.Second) {
		t.Fatalf("pre-session MaxAge = %d, want %d", pre.MaxAge, int(DefaultPreSessionTTL/time.Second))
	}
	raw, err := base64.RawURLEncoding.DecodeString(pre.Value)
	if err != nil || len(raw) != 32 {
		t.Fatalf("pre-session id not 256-bit: len=%d err=%v", len(raw), err)
	}
	csrf := extractCSRFInput(t, body)
	if len(csrf) < 32 {
		t.Fatal("login CSRF token too short")
	}
	// Reusing the pre-session cookie returns the same CSRF binding.
	recAgain := performRequest(srv, http.MethodGet, "/", nil, nil, pre)
	if extractCSRFInput(t, recAgain.Body.String()) != csrf {
		t.Fatal("pre-session CSRF changed on reload")
	}

	api := performRequest(srv, http.MethodGet, "/api/overview", nil, nil)
	if api.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated API status = %d", api.Code)
	}
	var payload map[string]any
	if err := json.Unmarshal(api.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["error"] != "unauthorized" || len(payload) != 1 {
		t.Fatalf("unexpected unauthenticated payload: %v", payload)
	}
	for _, forbidden := range []string{"runtime-test-host", "/workspace", "dev-test", "ubuntu", "multica-docker"} {
		if strings.Contains(api.Body.String(), forbidden) {
			t.Errorf("pre-auth API leaked %q", forbidden)
		}
	}
	if got := performRequest(srv, http.MethodGet, "/multica", nil, nil); got.Code != http.StatusSeeOther || got.Header().Get("Location") != "/" {
		t.Fatalf("placeholder without session status=%d location=%q", got.Code, got.Header().Get("Location"))
	}
	if got := performRequest(srv, http.MethodGet, "/unknown", nil, nil); got.Code != http.StatusNotFound {
		t.Fatalf("unknown path status = %d", got.Code)
	}
}

func TestAllowedHostsIgnorePortButRejectRemoteNames(t *testing.T) {
	srv, _ := newTestServer(t)
	allowed := []string{"127.0.0.1", "127.0.0.1:18443", "localhost", "localhost:8443", "[::1]", "[::1]:443", "LOCALHOST:1234"}
	for _, host := range allowed {
		rec := performRequest(srv, http.MethodGet, "/", nil, map[string]string{"Host": host})
		if rec.Code != http.StatusOK {
			t.Errorf("Host %q status = %d, want 200", host, rec.Code)
		}
	}
	rejected := []string{"", "evil.example", "localhost.evil", "127.0.0.1.evil", "127.0.0.2:8443", "127.0.0.1:0", "127.0.0.1:70000", "127.0.0.1:abc", "::1", "[::1]:", "[::2]:8443", "user@localhost", "localhost/path", "localhost:80:80"}
	for _, host := range rejected {
		rec := performRequest(srv, http.MethodGet, "/", nil, map[string]string{"Host": host})
		if rec.Code != http.StatusMisdirectedRequest {
			t.Errorf("Host %q status = %d, want 421", host, rec.Code)
		}
		assertSecurityHeaders(t, rec, "bad host")
	}
	// The published host port may differ from the container listener port.
	pre, csrf := getLoginPreSession(t, srv)
	rec := performRequest(srv, http.MethodPost, "/login", url.Values{"csrf_token": {csrf}, "password": {testAdminPassword}},
		map[string]string{"Host": "localhost:19999", "Origin": "https://localhost:19999"}, pre)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("login through alternate host port status = %d", rec.Code)
	}
}

func TestLoginOriginCSRFAndMethodValidation(t *testing.T) {
	srv, _ := newTestServer(t)
	pre, csrf := getLoginPreSession(t, srv)
	validForm := url.Values{"csrf_token": {csrf}, "password": {testAdminPassword}}
	cases := []struct {
		name    string
		method  string
		path    string
		form    url.Values
		headers map[string]string
		cookies []*http.Cookie
		want    int
	}{
		{"missing origin", http.MethodPost, "/login", validForm, map[string]string{}, []*http.Cookie{pre}, http.StatusForbidden},
		{"cross origin", http.MethodPost, "/login", validForm, map[string]string{"Origin": "https://evil.example"}, []*http.Cookie{pre}, http.StatusForbidden},
		{"http origin", http.MethodPost, "/login", validForm, map[string]string{"Origin": "http://127.0.0.1:18443"}, []*http.Cookie{pre}, http.StatusForbidden},
		{"origin path", http.MethodPost, "/login", validForm, map[string]string{"Origin": "https://127.0.0.1:18443/"}, []*http.Cookie{pre}, http.StatusForbidden},
		{"origin wrong port", http.MethodPost, "/login", validForm, map[string]string{"Origin": "https://127.0.0.1:443"}, []*http.Cookie{pre}, http.StatusForbidden},
		{"origin null", http.MethodPost, "/login", validForm, map[string]string{"Origin": "null"}, []*http.Cookie{pre}, http.StatusForbidden},
		{"missing csrf", http.MethodPost, "/login", url.Values{"password": {testAdminPassword}}, map[string]string{"Origin": "https://127.0.0.1:18443"}, []*http.Cookie{pre}, http.StatusForbidden},
		{"wrong csrf", http.MethodPost, "/login", url.Values{"csrf_token": {"wrong"}, "password": {testAdminPassword}}, map[string]string{"Origin": "https://127.0.0.1:18443"}, []*http.Cookie{pre}, http.StatusForbidden},
		{"missing pre cookie", http.MethodPost, "/login", validForm, map[string]string{"Origin": "https://127.0.0.1:18443"}, nil, http.StatusForbidden},
		{"wrong pre cookie", http.MethodPost, "/login", validForm, map[string]string{"Origin": "https://127.0.0.1:18443"}, []*http.Cookie{{Name: preSessionCookieName, Value: "not-a-session"}}, http.StatusForbidden},
		{"cross site fetch metadata", http.MethodPost, "/login", validForm, map[string]string{"Origin": "https://127.0.0.1:18443", "Sec-Fetch-Site": "cross-site"}, []*http.Cookie{pre}, http.StatusForbidden},
		{"get login not allowed", http.MethodGet, "/login", nil, nil, nil, http.StatusMethodNotAllowed},
		{"post overview not allowed", http.MethodPost, "/api/overview", validForm, map[string]string{"Origin": "https://127.0.0.1:18443"}, nil, http.StatusMethodNotAllowed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := performRequest(srv, tc.method, tc.path, tc.form, tc.headers, tc.cookies...)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d, body=%s", rec.Code, tc.want, rec.Body.String())
			}
			assertSecurityHeaders(t, rec, tc.name)
			if strings.Contains(rec.Body.String(), testAdminPassword) {
				t.Fatal("response reflected password")
			}
		})
	}
	// The same pre-session token must not be accepted with a different pre-session ID.
	pre2, _ := getLoginPreSession(t, srv)
	rec := performRequest(srv, http.MethodPost, "/login", validForm, map[string]string{"Origin": "https://127.0.0.1:18443"}, pre2)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-bound CSRF status = %d, want 403", rec.Code)
	}
}

func TestWrongPasswordAndRateLimit(t *testing.T) {
	srv, env := newTestServer(t)
	pre, csrf := getLoginPreSession(t, srv)
	headers := map[string]string{"Origin": "https://127.0.0.1:18443"}
	wrong := "definitely-wrong-password"
	for attempt := 1; attempt <= 5; attempt++ {
		rec := performRequest(srv, http.MethodPost, "/login", url.Values{"csrf_token": {csrf}, "password": {wrong}}, headers, pre)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("wrong attempt %d status = %d, want 401", attempt, rec.Code)
		}
		if cookieByName(rec, sessionCookieName) != nil {
			t.Fatal("failed login set a session cookie")
		}
		body := rec.Body.String()
		if !strings.Contains(body, "管理凭据不正确") || strings.Contains(body, wrong) {
			t.Fatalf("unexpected wrong-password body")
		}
		if extractCSRFInput(t, body) != csrf {
			t.Fatal("failure did not keep the pre-session CSRF binding")
		}
	}
	blocked := performRequest(srv, http.MethodPost, "/login", url.Values{"csrf_token": {csrf}, "password": {testAdminPassword}}, headers, pre)
	if blocked.Code != http.StatusTooManyRequests {
		t.Fatalf("rate-limited correct login status = %d, want 429", blocked.Code)
	}
	if blocked.Header().Get("Retry-After") == "" {
		t.Fatal("429 missing Retry-After")
	}
	if !strings.Contains(blocked.Body.String(), "尝试次数过多，请") || !strings.Contains(blocked.Body.String(), "秒后重试") {
		t.Fatalf("429 body is not actionable: %s", blocked.Body.String())
	}
	if cookieByName(blocked, sessionCookieName) != nil {
		t.Fatal("rate-limited login set a session cookie")
	}
	env.clock.Advance(60 * time.Second)
	ok := performRequest(srv, http.MethodPost, "/login", url.Values{"csrf_token": {csrf}, "password": {testAdminPassword}}, headers, pre)
	if ok.Code != http.StatusSeeOther {
		t.Fatalf("login after rate-limit window status = %d", ok.Code)
	}
}

func TestLoginRateLimitUsesPeerAddressOnly(t *testing.T) {
	srv, _ := newTestServer(t)
	pre, csrf := getLoginPreSession(t, srv)
	wrong := "wrong-password-for-proxy-header-test"
	for attempt := 1; attempt <= 5; attempt++ {
		// Spoofed forwarding headers must not create a new rate-limit bucket.
		headers := map[string]string{
			"Origin":          "https://127.0.0.1:18443",
			"X-Forwarded-For": fmt.Sprintf("198.51.100.%d", attempt),
			"X-Real-IP":       fmt.Sprintf("203.0.113.%d", attempt),
			"Forwarded":       fmt.Sprintf("for=192.0.2.%d", attempt),
		}
		rec := performRequest(srv, http.MethodPost, "/login", url.Values{"csrf_token": {csrf}, "password": {wrong}}, headers, pre)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("wrong attempt %d status = %d, want 401", attempt, rec.Code)
		}
	}
	spoofed := map[string]string{
		"Origin":          "https://127.0.0.1:18443",
		"X-Forwarded-For": "203.0.113.250",
		"X-Real-IP":       "203.0.113.251",
		"Forwarded":       "for=203.0.113.252",
	}
	rec := performRequest(srv, http.MethodPost, "/login", url.Values{"csrf_token": {csrf}, "password": {testAdminPassword}}, spoofed, pre)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("spoofed forwarding header bypassed rate limit: status = %d, want 429", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("429 response missing Retry-After")
	}
}

func TestServerStartupDegradesWhenStateLockHeld(t *testing.T) {
	env := newTestEnv(t)
	seed := NewStore(env.cfg.StateFile, env.cfg.MasterKeyFile, env.clock.Now)
	if err := seed.Start(); err != nil {
		t.Fatal(err)
	}
	before := mustRead(t, env.cfg.StateFile)
	beforeInfo, err := os.Stat(env.cfg.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	lockFile, err := os.OpenFile(env.cfg.StateFile+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
		_ = lockFile.Close()
	}()
	type startupResult struct {
		srv *Server
		err error
	}
	done := make(chan startupResult, 1)
	go func() {
		srv, err := New(env.cfg)
		done <- startupResult{srv: srv, err: err}
	}()
	var result startupResult
	select {
	case result = <-done:
	case <-time.After(time.Second):
		t.Fatal("New blocked on the state lock instead of starting read-only")
	}
	if result.err != nil {
		t.Fatalf("New: %v", result.err)
	}
	if !errors.Is(result.srv.stateErr, ErrStateUnavailable) {
		t.Fatalf("state error = %v, want ErrStateUnavailable", result.srv.stateErr)
	}
	pre, csrf := getLoginPreSession(t, result.srv)
	login := performRequest(result.srv, http.MethodPost, "/login", url.Values{"csrf_token": {csrf}, "password": {testAdminPassword}},
		map[string]string{"Origin": "https://127.0.0.1:18443"}, pre)
	if login.Code != http.StatusSeeOther {
		t.Fatalf("login while state lock held status = %d body=%s", login.Code, login.Body.String())
	}
	session := cookieByName(login, sessionCookieName)
	if session == nil {
		t.Fatal("login while state lock held did not issue a session")
	}
	page := performRequest(result.srv, http.MethodGet, "/", nil, nil, session)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), `data-state-status="read_only"`) {
		t.Fatalf("overview page while state lock held status=%d body=%.400s", page.Code, page.Body.String())
	}
	api := performRequest(result.srv, http.MethodGet, "/api/overview", nil, nil, session)
	if api.Code != http.StatusOK {
		t.Fatalf("overview API while state lock held status = %d", api.Code)
	}
	var payload struct {
		State StateOverview `json:"state"`
	}
	if err := json.Unmarshal(api.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.State.Status != "read_only" || payload.State.Reason != "unavailable" {
		t.Fatalf("overview state while lock held = %+v", payload.State)
	}
	after := mustRead(t, env.cfg.StateFile)
	afterInfo, err := os.Stat(env.cfg.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) || !beforeInfo.ModTime().Equal(afterInfo.ModTime()) {
		t.Fatal("state.json changed while startup lock was held")
	}
}

func TestLoginRateLimitConcurrentAdmissionBeforeVerifier(t *testing.T) {
	srv, _ := newTestServer(t)
	pre, csrf := getLoginPreSession(t, srv)
	digest := srv.digest
	var calls atomic.Int32
	entered := make(chan struct{}, 8)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	srv.verifyPassword = func(password string) bool {
		calls.Add(1)
		entered <- struct{}{}
		<-release
		return digest.Verify(password)
	}
	headers := map[string]string{"Origin": "https://127.0.0.1:18443"}
	wrong := "concurrent-wrong-password"
	const admitted = 5
	first := make(chan *httptest.ResponseRecorder, admitted)
	start := make(chan struct{})
	for i := 0; i < admitted; i++ {
		go func() {
			<-start
			first <- performRequest(srv, http.MethodPost, "/login", url.Values{"csrf_token": {csrf}, "password": {wrong}}, headers, pre)
		}()
	}
	close(start)
	for i := 0; i < admitted; i++ {
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatalf("only %d of %d admitted requests reached the verifier", i, admitted)
		}
	}
	extra := make(chan *httptest.ResponseRecorder, 3)
	for i := 0; i < 3; i++ {
		go func() {
			extra <- performRequest(srv, http.MethodPost, "/login", url.Values{"csrf_token": {csrf}, "password": {wrong}}, headers, pre)
		}()
	}
	for i := 0; i < 3; i++ {
		select {
		case rec := <-extra:
			if rec.Code != http.StatusTooManyRequests {
				t.Fatalf("request beyond concurrent quota status = %d, want 429", rec.Code)
			}
			if rec.Header().Get("Retry-After") == "" {
				t.Fatal("concurrent 429 missing Retry-After")
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("request beyond concurrent quota did not return 429 while %d attempts were in flight", admitted)
		}
	}
	if got := calls.Load(); got != admitted {
		t.Fatalf("verifier entered %d times, want exactly %d", got, admitted)
	}
	unblock()
	for i := 0; i < admitted; i++ {
		select {
		case rec := <-first:
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("in-flight wrong attempt status = %d, want 401", rec.Code)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("in-flight login attempt did not settle")
		}
	}
	if got := calls.Load(); got != admitted {
		t.Fatalf("verifier entered %d times after settlement, want %d", got, admitted)
	}
}

func TestLoginPreSessionSuccessExchangedOnceConcurrently(t *testing.T) {
	srv, _ := newTestServer(t)
	pre, csrf := getLoginPreSession(t, srv)
	digest := srv.digest
	entered := make(chan struct{}, 5)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	srv.verifyPassword = func(password string) bool {
		entered <- struct{}{}
		<-release
		return digest.Verify(password)
	}
	headers := map[string]string{"Origin": "https://127.0.0.1:18443"}
	const attempts = 5
	results := make(chan *httptest.ResponseRecorder, attempts)
	start := make(chan struct{})
	for i := 0; i < attempts; i++ {
		go func() {
			<-start
			results <- performRequest(srv, http.MethodPost, "/login", url.Values{"csrf_token": {csrf}, "password": {testAdminPassword}}, headers, pre)
		}()
	}
	close(start)
	for i := 0; i < attempts; i++ {
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatalf("only %d of %d requests reached the verifier", i, attempts)
		}
	}
	unblock()
	successes := 0
	cookies := map[string]bool{}
	for i := 0; i < attempts; i++ {
		select {
		case rec := <-results:
			switch rec.Code {
			case http.StatusSeeOther:
				successes++
				cookie := cookieByName(rec, sessionCookieName)
				if cookie == nil {
					t.Fatal("successful exchange missing session cookie")
				}
				cookies[cookie.Value] = true
			case http.StatusForbidden:
				if cookieByName(rec, sessionCookieName) != nil {
					t.Fatal("rejected pre-session exchange set a session cookie")
				}
			default:
				t.Fatalf("unexpected concurrent login status = %d", rec.Code)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("concurrent pre-session login did not settle")
		}
	}
	if successes != 1 {
		t.Fatalf("pre-session successful exchanges = %d, want 1", successes)
	}
	if len(cookies) != 1 {
		t.Fatalf("distinct session cookies issued = %d, want 1", len(cookies))
	}
	if got := srv.sessions.sessionCount(); got != 1 {
		t.Fatalf("session count after concurrent exchange = %d, want 1", got)
	}
	loginSession(t, srv)
}

func TestLoginRotationLogoutAndSessionDestroyedOnRestart(t *testing.T) {
	srv, env := newTestServer(t)
	session, preCSRF := loginSession(t, srv)
	if session.Name != sessionCookieName || !session.Secure || !session.HttpOnly || session.SameSite != http.SameSiteStrictMode || session.Path != "/" || session.Domain != "" {
		t.Fatalf("session cookie attributes = %+v", session)
	}
	if session.MaxAge != int(DefaultSessionMax/time.Second) {
		t.Fatalf("session MaxAge = %d, want %d", session.MaxAge, int(DefaultSessionMax/time.Second))
	}
	rawID, err := base64.RawURLEncoding.DecodeString(session.Value)
	if err != nil || len(rawID) != 32 {
		t.Fatalf("session id not 256-bit: len=%d err=%v", len(rawID), err)
	}
	rec := performRequest(srv, http.MethodGet, "/", nil, nil, session)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "运行概览") {
		t.Fatalf("authenticated overview status=%d body=%.300s", rec.Code, rec.Body.String())
	}
	sessionCSRF := extractCSRFMeta(t, rec.Body.String())
	if sessionCSRF == preCSRF {
		t.Fatal("login did not rotate CSRF token")
	}
	// Pre-session token is cleared at login.
	if cleared := cookieByName(rec, preSessionCookieName); cleared != nil {
		t.Fatalf("pre-session cookie unexpectedly present: %+v", cleared)
	}

	// A second login while carrying the old session rotates to a fresh ID and
	// invalidates the previous session.
	pre2, csrf2 := getLoginPreSession(t, srv)
	second := performRequest(srv, http.MethodPost, "/login", url.Values{"csrf_token": {csrf2}, "password": {testAdminPassword}},
		map[string]string{"Origin": "https://127.0.0.1:18443"}, pre2, session)
	if second.Code != http.StatusSeeOther {
		t.Fatalf("second login status = %d", second.Code)
	}
	session2 := cookieByName(second, sessionCookieName)
	if session2 == nil || session2.Value == session.Value {
		t.Fatal("login did not issue a fresh session ID")
	}
	if cleared := cookieByName(second, preSessionCookieName); cleared == nil || cleared.MaxAge >= 0 {
		t.Fatal("login did not clear pre-session cookie")
	}
	if got := performRequest(srv, http.MethodGet, "/api/overview", nil, nil, session); got.Code != http.StatusUnauthorized {
		t.Fatalf("old session status after rotation = %d", got.Code)
	}
	if got := performRequest(srv, http.MethodGet, "/api/overview", nil, nil, session2); got.Code != http.StatusOK {
		t.Fatalf("new session status = %d", got.Code)
	}

	// Logout requires the session CSRF token and destroys the session.
	csrf2Session := overviewCSRF(t, srv, session2)
	headers := map[string]string{"Origin": "https://127.0.0.1:18443"}
	if got := performRequest(srv, http.MethodPost, "/logout", url.Values{"csrf_token": {"wrong"}}, headers, session2); got.Code != http.StatusForbidden {
		t.Fatalf("logout wrong csrf status = %d", got.Code)
	}
	if got := performRequest(srv, http.MethodPost, "/logout", url.Values{"csrf_token": {csrf2Session}}, map[string]string{"Origin": "https://evil.example"}, session2); got.Code != http.StatusForbidden {
		t.Fatalf("logout cross origin status = %d", got.Code)
	}
	logout := performRequest(srv, http.MethodPost, "/logout", url.Values{"csrf_token": {csrf2Session}}, headers, session2)
	if logout.Code != http.StatusSeeOther || logout.Header().Get("Location") != "/" {
		t.Fatalf("logout status=%d location=%q", logout.Code, logout.Header().Get("Location"))
	}
	cleared := cookieByName(logout, sessionCookieName)
	if cleared == nil || cleared.MaxAge >= 0 {
		t.Fatalf("logout did not clear session cookie: %+v", cleared)
	}
	if got := performRequest(srv, http.MethodPost, "/logout", url.Values{"csrf_token": {csrf2Session}}, headers); got.Code != http.StatusSeeOther || got.Header().Get("Location") != "/" {
		t.Fatalf("logout without session status=%d location=%q", got.Code, got.Header().Get("Location"))
	}
	if got := performRequest(srv, http.MethodGet, "/api/overview", nil, nil, session2); got.Code != http.StatusUnauthorized {
		t.Fatalf("logged-out session status = %d", got.Code)
	}
	if got := performRequest(srv, http.MethodGet, "/", nil, nil, session2); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "进入管理台") {
		t.Fatalf("logged-out GET / did not return login: status=%d", got.Code)
	}

	// A service restart destroys all in-memory sessions even with valid files.
	restartSession, _ := loginSession(t, srv)
	restarted, err := New(env.cfg)
	if err != nil {
		t.Fatalf("restart New: %v", err)
	}
	if got := performRequest(restarted, http.MethodGet, "/api/overview", nil, nil, restartSession); got.Code != http.StatusUnauthorized {
		t.Fatalf("session survived restart: %d", got.Code)
	}
	if got := performRequest(restarted, http.MethodGet, "/", nil, nil, restartSession); !strings.Contains(got.Body.String(), "进入管理台") {
		t.Fatal("restarted server did not return login page for old cookie")
	}
}

func TestSessionIdleAndAbsoluteExpiry(t *testing.T) {
	srv, env := newTestServer(t)
	session, _ := loginSession(t, srv)
	env.clock.Advance(29 * time.Minute)
	if got := performRequest(srv, http.MethodGet, "/api/overview", nil, nil, session); got.Code != http.StatusOK {
		t.Fatalf("session expired before idle limit: %d", got.Code)
	}
	env.clock.Advance(29 * time.Minute)
	if got := performRequest(srv, http.MethodGet, "/api/overview", nil, nil, session); got.Code != http.StatusOK {
		t.Fatalf("idle activity did not extend session: %d", got.Code)
	}
	env.clock.Advance(30 * time.Minute)
	if got := performRequest(srv, http.MethodGet, "/api/overview", nil, nil, session); got.Code != http.StatusUnauthorized {
		t.Fatalf("idle expiry failed: %d", got.Code)
	}

	maxSession, _ := loginSession(t, srv)
	created := env.clock.Now()
	for env.clock.Now().Sub(created)+29*time.Minute < 8*time.Hour {
		env.clock.Advance(29 * time.Minute)
		if got := performRequest(srv, http.MethodGet, "/api/overview", nil, nil, maxSession); got.Code != http.StatusOK {
			t.Fatalf("max session expired early at %v", env.clock.Now().Sub(created))
		}
	}
	env.clock.Advance(8*time.Hour - env.clock.Now().Sub(created))
	if got := performRequest(srv, http.MethodGet, "/api/overview", nil, nil, maxSession); got.Code != http.StatusUnauthorized {
		t.Fatalf("session survived absolute 8h limit: %d", got.Code)
	}
}

func TestStaticCSSKeepsHiddenElementsHidden(t *testing.T) {
	srv, _ := newTestServer(t)
	rec := performRequest(srv, http.MethodGet, "/static/app.css", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /static/app.css status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "[hidden]{display:none!important}") {
		t.Fatal("app.css must keep [hidden] elements hidden despite button/nav display rules")
	}
}

func TestSecurityHeadersAndStaticAssets(t *testing.T) {
	srv, _ := newTestServer(t)
	reqs := []struct {
		name    string
		method  string
		path    string
		headers map[string]string
	}{
		{"login page", http.MethodGet, "/", nil},
		{"api unauthorized", http.MethodGet, "/api/overview", nil},
		{"bad host", http.MethodGet, "/", map[string]string{"Host": "evil.example"}},
		{"not found", http.MethodGet, "/missing", nil},
		{"bad origin", http.MethodPost, "/login", map[string]string{"Origin": "https://evil.example"}},
		{"static css", http.MethodGet, "/static/app.css", nil},
		{"static js", http.MethodGet, "/static/app.js", nil},
	}
	for _, tc := range reqs {
		t.Run(tc.name, func(t *testing.T) {
			rec := performRequest(srv, tc.method, tc.path, nil, tc.headers)
			if tc.name == "static css" || tc.name == "static js" {
				assertStaticAssetSecurityHeaders(t, rec, tc.name)
				if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
					t.Fatalf("static asset status=%d len=%d", rec.Code, rec.Body.Len())
				}
				if strings.Contains(rec.Body.String(), "http://") || strings.Contains(rec.Body.String(), "https://") {
					t.Fatal("embedded static asset references an external URL")
				}
				return
			}
			assertSecurityHeaders(t, rec, tc.name)
		})
	}
}

func TestStaticAssetVersionedURLsAndETag(t *testing.T) {
	srv, _ := newTestServer(t)
	rec := performRequest(srv, http.MethodGet, "/", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, name := range []string{"app.css", "app.js"} {
		version := staticAssetVersion(name)
		if len(version) != 12 {
			t.Fatalf("staticAssetVersion(%q) = %q, want 12 hex chars", name, version)
		}
		url := assetURL(name)
		if url != "/static/"+name+"?v="+version {
			t.Fatalf("assetURL(%q) = %q", name, url)
		}
		if !strings.Contains(body, url) {
			t.Errorf("login page missing versioned asset URL %q", url)
		}
		versioned := performRequest(srv, http.MethodGet, url, nil, nil)
		if versioned.Code != http.StatusOK || versioned.Body.Len() == 0 {
			t.Fatalf("GET %s status=%d len=%d", url, versioned.Code, versioned.Body.Len())
		}
		plain := performRequest(srv, http.MethodGet, "/static/"+name, nil, nil)
		if plain.Code != http.StatusOK {
			t.Fatalf("GET /static/%s status=%d", name, plain.Code)
		}
		if versioned.Body.String() != plain.Body.String() {
			t.Errorf("versioned asset body differs for %s", name)
		}
		wantETag := `"` + version + `"`
		if got := versioned.Header().Get("ETag"); got != wantETag {
			t.Errorf("%s ETag = %q, want %q", url, got, wantETag)
		}
		if got := versioned.Header().Get("Cache-Control"); !strings.Contains(got, "immutable") || !strings.Contains(got, "max-age=31536000") {
			t.Errorf("%s Cache-Control = %q", url, got)
		}
	}
}

func TestSecretsNeverAppearInResponsesOrLogs(t *testing.T) {
	srv, env := newTestServer(t)
	pre, csrf := getLoginPreSession(t, srv)
	loginRec := performRequest(srv, http.MethodPost, "/login", url.Values{"csrf_token": {csrf}, "password": {testAdminPassword}},
		map[string]string{"Origin": "https://127.0.0.1:18443"}, pre)
	session := cookieByName(loginRec, sessionCookieName)
	overview := performRequest(srv, http.MethodGet, "/", nil, nil, session)
	api := performRequest(srv, http.MethodGet, "/api/overview", nil, nil, session)
	digestText := string(mustRead(t, env.cfg.AdminDigestFile))
	digest, _ := ParsePasswordDigest(digestText)
	master := strings.TrimSpace(string(mustRead(t, env.cfg.MasterKeyFile)))
	stateRaw := string(mustRead(t, env.cfg.StateFile))
	combined := loginRec.Body.String() + overview.Body.String() + api.Body.String() + env.stderr.String() + env.stdout.String()
	for _, secret := range []string{testAdminPassword, master, base64.StdEncoding.EncodeToString(digest.Hash), digestText} {
		if strings.Contains(combined, secret) {
			t.Fatalf("secret value leaked in response or logs")
		}
	}
	if strings.Contains(stateRaw, testAdminPassword) || strings.Contains(combined, stateRaw) {
		t.Fatal("state contents leaked")
	}
}

func TestMissingOrInvalidAdminMaterialDisablesListener(t *testing.T) {
	env := newTestEnv(t)
	if err := os.Remove(env.cfg.CertFile); err != nil {
		t.Fatal(err)
	}
	if _, err := New(env.cfg); err == nil {
		t.Fatal("server accepted missing certificate")
	}
	waitCtx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- serveWithContext(waitCtx, env.cfg) }()
	select {
	case <-done:
		t.Fatal("serve returned instead of staying alive with missing certificate")
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("serve with missing certificate code = %d", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serve did not stop after context cancel")
	}
	if !strings.Contains(env.stderr.String(), "admin listener disabled") {
		t.Fatalf("missing certificate log = %q", env.stderr.String())
	}

	env2 := newTestEnv(t)
	if err := os.Remove(env2.cfg.AdminDigestFile); err != nil {
		t.Fatal(err)
	}
	if _, err := New(env2.cfg); err == nil {
		t.Fatal("server accepted missing digest")
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan int, 1)
	go func() { done2 <- serveWithContext(ctx2, env2.cfg) }()
	select {
	case <-done2:
		t.Fatal("serve returned instead of staying alive with missing digest")
	case <-time.After(100 * time.Millisecond):
	}
	cancel2()
	if code := <-done2; code != 0 {
		t.Fatalf("serve with missing digest code = %d", code)
	}
	if !strings.Contains(env2.stderr.String(), "admin listener disabled") {
		t.Fatalf("missing digest log = %q", env2.stderr.String())
	}

	env3 := newTestEnv(t)
	if err := os.WriteFile(env3.cfg.AdminDigestFile, []byte("broken-digest\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(env3.cfg); err == nil {
		t.Fatal("server accepted malformed digest")
	}
	env4 := newTestEnv(t)
	if err := os.WriteFile(env4.cfg.CertFile, []byte("not a cert"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(env4.cfg); err == nil {
		t.Fatal("server accepted malformed certificate")
	}
}

func TestNewKeepsAdminAvailableWhenStateIsReadOnly(t *testing.T) {
	env := newTestEnv(t)
	if err := NewStore(env.cfg.StateFile, env.cfg.MasterKeyFile, env.clock.Now).Start(); err != nil {
		t.Fatal(err)
	}
	before := mustRead(t, env.cfg.StateFile)
	if err := os.Remove(env.cfg.MasterKeyFile); err != nil {
		t.Fatal(err)
	}
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatalf("New should still open admin entry: %v", err)
	}
	if !strings.Contains(env.stderr.String(), "state store read-only") {
		t.Fatalf("state warning missing: %q", env.stderr.String())
	}
	session, _ := loginSession(t, srv)
	if got := performRequest(srv, http.MethodGet, "/api/overview", nil, nil, session); got.Code != http.StatusOK {
		t.Fatalf("overview unavailable with state read-only: %d", got.Code)
	}
	after := mustRead(t, env.cfg.StateFile)
	if string(before) != string(after) {
		t.Fatal("state.json changed when master key was missing")
	}
	if _, err := os.Stat(env.cfg.StateFile); err != nil {
		t.Fatal(err)
	}
}

func TestResponseDoesNotCachePlaceholderPages(t *testing.T) {
	srv, _ := newTestServer(t)
	session, _ := loginSession(t, srv)
	// /multica, /magpie and /sync are all real pages; no placeholder template
	// remains in the embedded set.
	for _, path := range []string{"/magpie", "/harness/sync"} {
		rec := performRequest(srv, http.MethodGet, path, nil, nil, session)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d", path, rec.Code)
		}
		assertSecurityHeaders(t, rec, path)
		if strings.Contains(rec.Body.String(), "尚未开放") {
			t.Fatalf("%s rendered placeholder copy", path)
		}
		if path == "/harness/sync" && !strings.Contains(rec.Body.String(), "配置同步") {
			t.Fatalf("%s real sync page content missing", path)
		}
	}
	if _, err := webAssets.ReadFile("templates/placeholder.html"); err == nil {
		t.Fatal("templates/placeholder.html is still embedded")
	}
	matches, err := fs.Glob(webAssets, "templates/*.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range matches {
		raw, readErr := webAssets.ReadFile(name)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if strings.Contains(string(raw), "尚未开放") {
			t.Fatalf("%s still contains placeholder copy", name)
		}
	}
	magpie := performRequest(srv, http.MethodGet, "/magpie", nil, nil, session)
	if magpie.Code != http.StatusOK {
		t.Fatalf("/magpie status = %d", magpie.Code)
	}
	assertSecurityHeaders(t, magpie, "/magpie")
	if !strings.Contains(magpie.Body.String(), "密钥查询") || strings.Contains(magpie.Body.String(), "尚未开放") {
		t.Fatal("/magpie did not render the real Magpie page")
	}
	multica := performRequest(srv, http.MethodGet, "/multica", nil, nil, session)
	if multica.Code != http.StatusOK {
		t.Fatalf("/multica status = %d", multica.Code)
	}
	assertSecurityHeaders(t, multica, "/multica")
	if !strings.Contains(multica.Body.String(), "Multica 连接") || strings.Contains(multica.Body.String(), "尚未开放") {
		t.Fatal("/multica did not render the real connection page")
	}
	// Cross-origin scripted GET is rejected as well.
	cross := performRequest(srv, http.MethodGet, "/api/overview", nil, map[string]string{"Origin": "https://evil.example"}, session)
	if cross.Code != http.StatusForbidden {
		t.Fatalf("cross-origin API GET status = %d", cross.Code)
	}
}

func TestMulticaAppScriptUsesSingleTopLevelIIFE(t *testing.T) {
	srv, _ := newTestServer(t)
	rec := performRequest(srv, http.MethodGet, "/static/app.js", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET app.js status = %d", rec.Code)
	}
	script := rec.Body.String()
	if count := countTopLevelIIFEs(script); count != 1 {
		t.Fatalf("app.js has %d top-level IIFEs, want 1", count)
	}
	trimmed := strings.TrimSpace(script)
	if !strings.HasPrefix(trimmed, "(function () {") || !strings.HasSuffix(trimmed, "})();") {
		t.Fatal("app.js is not wrapped in one top-level IIFE")
	}
	for _, call := range []string{"initLogin();", "initOverview();", "initOverviewMagpie();", "initMultica();", "initSync();", "initMagpie();"} {
		if count := strings.Count(script, call); count != 1 {
			t.Fatalf("app.js calls %s %d times, want exactly 1", call, count)
		}
	}
}

// countTopLevelIIFEs counts top-level parenthesized function expressions while
// skipping strings and comments. Nested function expressions are inside the
// enclosing IIFE's braces, so they are not counted.
func countTopLevelIIFEs(script string) int {
	depth := 0
	count := 0
	for i := 0; i < len(script); i++ {
		switch script[i] {
		case '"', '\'', '`':
			quote := script[i]
			for i++; i < len(script); i++ {
				if script[i] == '\\' {
					i++
					continue
				}
				if script[i] == quote {
					break
				}
			}
		case '/':
			if i+1 < len(script) && script[i+1] == '/' {
				for i < len(script) && script[i] != '\n' {
					i++
				}
			} else if i+1 < len(script) && script[i+1] == '*' {
				i++
				for i+1 < len(script) && !(script[i] == '*' && script[i+1] == '/') {
					i++
				}
				i++
			}
		case '(', '[', '{':
			if script[i] == '(' && depth == 0 {
				rest := strings.TrimLeft(script[i+1:], " \t\r\n")
				if strings.HasPrefix(rest, "function") {
					count++
				}
			}
			depth++
		case ')', ']', '}':
			depth--
		}
	}
	return count
}

func TestMulticaConnectionFormHasNoNamedControls(t *testing.T) {
	srv, _ := newTestServer(t)
	session, _ := loginSession(t, srv)
	rec := performRequest(srv, http.MethodGet, "/multica", nil, nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /multica status = %d", rec.Code)
	}
	body := rec.Body.String()
	start := strings.Index(body, `<form id="connection-form"`)
	if start < 0 {
		t.Fatal("/multica missing connection form")
	}
	end := strings.Index(body[start:], "</form>")
	if end < 0 {
		t.Fatal("/multica connection form is not closed")
	}
	form := body[start : start+end]
	for _, want := range []string{`id="multica-target"`, `id="multica-pat"`, `id="connection-save"`} {
		if !strings.Contains(form, want) {
			t.Fatalf("connection form missing expected control %q", want)
		}
	}
	tagRE := regexp.MustCompile(`(?is)<(?:input|select|textarea|button)\b[^>]*>`)
	nameRE := regexp.MustCompile(`(?i)\sname\s*=`)
	tags := tagRE.FindAllString(form, -1)
	if len(tags) < 3 {
		t.Fatalf("connection form has %d controls, want at least 3", len(tags))
	}
	for _, tag := range tags {
		if nameRE.MatchString(tag) {
			t.Errorf("connection form control must not have a name attribute (native GET fallback would leak PAT): %s", tag)
		}
	}
}

func TestLoginPageAndScriptImplementVerificationStates(t *testing.T) {
	srv, _ := newTestServer(t)
	rec := performRequest(srv, http.MethodGet, "/", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`autocomplete="off"`,
		`id="admin-password"`,
		`id="login-error"`,
		`role="alert"`,
		`id="login-status"`,
		`role="status"`,
		`aria-live="polite"`,
		`id="login-submit"`,
		`disabled`,
		`无需提供 Multica PAT 或 Magpie Key`,
		`/static/app.js`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("login page missing %q", want)
		}
	}
	if strings.Contains(body, "<script>") || strings.Contains(body, " style=") {
		t.Fatal("login page uses inline script or style")
	}
	if strings.Contains(body, `value="`+testAdminPassword) {
		t.Fatal("login page rendered a password value")
	}

	pre, csrf := getLoginPreSession(t, srv)
	wrong := "synthetic-wrong-password-marker"
	failed := performRequest(srv, http.MethodPost, "/login", url.Values{"csrf_token": {csrf}, "password": {wrong}},
		map[string]string{"Origin": "https://127.0.0.1:18443"}, pre)
	if failed.Code != http.StatusUnauthorized || strings.Contains(failed.Body.String(), wrong) {
		t.Fatalf("rejected login echoed input or wrong status: %d", failed.Code)
	}
	if strings.Contains(failed.Body.String(), `id="login-error" class="error" role="alert" hidden`) {
		t.Fatal("server-rendered login error is hidden")
	}

	js := performRequest(srv, http.MethodGet, "/static/app.js", nil, nil)
	if js.Code != http.StatusOK {
		t.Fatalf("GET app.js status = %d", js.Code)
	}
	script := js.Body.String()
	for _, want := range []string{
		"input.value.length === 0",
		"if (pending)",
		"pending = true",
		"submit.disabled = pending ||",
		`input.value = ""`,
		"response.status === 401",
		"response.status === 429",
		"Retry-After",
		"无法连接管理服务",
		"window.location.assign(\"/\")",
		"验证中…",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("app.js missing verification-state behavior %q", want)
		}
	}
	for _, forbidden := range []string{"localStorage", "sessionStorage", "document.cookie"} {
		if strings.Contains(script, forbidden) {
			t.Errorf("app.js must not persist sensitive input via %s", forbidden)
		}
	}
}

func TestNativeFormLogoutAcceptsExactOriginWithoutReferer(t *testing.T) {
	srv, _ := newTestServer(t)
	session, _ := loginSession(t, srv)
	csrf := overviewCSRF(t, srv, session)
	// Browser-style native form POST: session cookie, session-bound CSRF,
	// exact same-origin Origin and no Referer header.
	rec := performRequest(srv, http.MethodPost, "/logout", url.Values{"csrf_token": {csrf}},
		map[string]string{"Origin": "https://127.0.0.1:18443"}, session)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("native form logout status=%d location=%q body=%.200s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	if rec.Result().Header.Get("Referrer-Policy") != "same-origin" {
		t.Fatalf("Referrer-Policy = %q, want same-origin", rec.Result().Header.Get("Referrer-Policy"))
	}
}
