package web

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func TestLoadConfigSchemeDefaultsToHTTPSAndNormalizesHTTP(t *testing.T) {
	t.Setenv("MULTICA_WEB_SCHEME", "")
	if got := LoadConfig().Scheme; got != SchemeHTTPS {
		t.Fatalf("default Scheme = %q, want %q", got, SchemeHTTPS)
	}
	t.Setenv("MULTICA_WEB_SCHEME", " HTTP ")
	if got := LoadConfig().Scheme; got != SchemeHTTP {
		t.Fatalf("normalized Scheme = %q, want %q", got, SchemeHTTP)
	}
	t.Setenv("MULTICA_WEB_SCHEME", "https")
	if got := LoadConfig().Scheme; got != SchemeHTTPS {
		t.Fatalf("explicit HTTPS Scheme = %q, want %q", got, SchemeHTTPS)
	}
}

func TestHTTPModeSkipsCertificateAndStillRequiresDigest(t *testing.T) {
	env := newTestEnv(t)
	for _, path := range []string{env.cfg.CertFile, env.cfg.KeyFile} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	env.cfg.Scheme = SchemeHTTP
	if _, err := New(env.cfg); err != nil {
		t.Fatalf("HTTP mode New without certificate/key: %v", err)
	}

	// Malformed certificate material is irrelevant in HTTP mode.
	env2 := newTestEnv(t)
	if err := os.WriteFile(env2.cfg.CertFile, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	env2.cfg.Scheme = SchemeHTTP
	if _, err := New(env2.cfg); err != nil {
		t.Fatalf("HTTP mode New with malformed certificate: %v", err)
	}

	env3 := newTestEnv(t)
	if err := os.Remove(env3.cfg.AdminDigestFile); err != nil {
		t.Fatal(err)
	}
	env3.cfg.Scheme = SchemeHTTP
	if _, err := New(env3.cfg); err == nil {
		t.Fatal("HTTP mode accepted a missing admin digest")
	}

	env4 := newTestEnv(t)
	if err := os.WriteFile(env4.cfg.AdminDigestFile, []byte("broken-digest\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env4.cfg.Scheme = SchemeHTTP
	if _, err := New(env4.cfg); err == nil {
		t.Fatal("HTTP mode accepted a malformed admin digest")
	}

	env5 := newTestEnv(t)
	if err := os.Remove(env5.cfg.CertFile); err != nil {
		t.Fatal(err)
	}
	if _, err := New(env5.cfg); err == nil {
		t.Fatal("HTTPS default accepted a missing certificate")
	}

	env6 := newTestEnv(t)
	env6.cfg.Scheme = "ftp"
	if _, err := New(env6.cfg); err == nil || !strings.Contains(err.Error(), "MULTICA_WEB_SCHEME") {
		t.Fatalf("invalid scheme New error = %v, want unsupported scheme error", err)
	}
}

func TestHTTPModeCookieAttributesOriginAndPages(t *testing.T) {
	env := newTestEnv(t)
	for _, path := range []string{env.cfg.CertFile, env.cfg.KeyFile} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	env.cfg.Scheme = SchemeHTTP
	env.cfg.AllowedHosts = []string{"172.16.2.73", "console.internal"}
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	host := "172.16.2.73:18443"

	preRec := performRequest(srv, http.MethodGet, "/", nil, map[string]string{"Host": host})
	if preRec.Code != http.StatusOK {
		t.Fatalf("GET / pre-session status = %d", preRec.Code)
	}
	pre := cookieByName(preRec, httpPreSessionCookieName)
	if pre == nil {
		t.Fatal("HTTP pre-session cookie missing")
	}
	if cookieByName(preRec, preSessionCookieName) != nil {
		t.Fatal("HTTP mode issued a __Host- pre-session cookie")
	}
	if pre.Name != "multica_pre" || pre.Secure || !pre.HttpOnly || pre.SameSite != http.SameSiteStrictMode || pre.Path != "/" || pre.Domain != "" {
		t.Fatalf("HTTP pre-session cookie attributes = %+v", pre)
	}
	if pre.MaxAge != int(DefaultPreSessionTTL/time.Second) {
		t.Fatalf("HTTP pre-session MaxAge = %d, want %d", pre.MaxAge, int(DefaultPreSessionTTL/time.Second))
	}
	csrf := extractCSRFInput(t, preRec.Body.String())

	login := performRequest(srv, http.MethodPost, "/login", url.Values{
		"csrf_token": {csrf}, "password": {testAdminPassword},
	}, map[string]string{"Host": host, "Origin": "http://" + host}, pre)
	if login.Code != http.StatusSeeOther {
		t.Fatalf("HTTP login status = %d body=%s", login.Code, login.Body.String())
	}
	session := cookieByName(login, httpSessionCookieName)
	if session == nil {
		t.Fatal("HTTP session cookie missing")
	}
	if cookieByName(login, sessionCookieName) != nil {
		t.Fatal("HTTP mode issued a __Host- session cookie")
	}
	if session.Name != "multica_session" || session.Secure || !session.HttpOnly || session.SameSite != http.SameSiteStrictMode || session.Path != "/" || session.Domain != "" {
		t.Fatalf("HTTP session cookie attributes = %+v", session)
	}
	if session.MaxAge != int(DefaultSessionMax/time.Second) {
		t.Fatalf("HTTP session MaxAge = %d, want %d", session.MaxAge, int(DefaultSessionMax/time.Second))
	}
	clearedPre := cookieByName(login, httpPreSessionCookieName)
	if clearedPre == nil || clearedPre.MaxAge >= 0 || clearedPre.Secure {
		t.Fatalf("HTTP login did not clear pre-session cookie with Secure=false: %+v", clearedPre)
	}

	for _, path := range []string{"/", "/api/overview", "/api/overview/cli/multica", "/multica", "/api/multica", "/magpie", "/api/magpie", "/harness/sync", "/api/sync"} {
		rec := performRequest(srv, http.MethodGet, path, nil, map[string]string{"Host": host}, session)
		if rec.Code != http.StatusOK {
			t.Errorf("HTTP GET %s status = %d, want 200 body=%.200s", path, rec.Code, rec.Body.String())
		}
	}

	// Host allowlist still applies in HTTP mode.
	for _, tc := range []struct {
		host string
		want int
	}{
		{"127.0.0.1:18443", http.StatusOK},
		{"console.internal:18443", http.StatusOK},
		{"172.16.2.74:18443", http.StatusMisdirectedRequest},
		{"evil.internal:18443", http.StatusMisdirectedRequest},
	} {
		rec := performRequest(srv, http.MethodGet, "/", nil, map[string]string{"Host": tc.host})
		if rec.Code != tc.want {
			t.Errorf("HTTP GET / Host %q status = %d, want %d", tc.host, rec.Code, tc.want)
		}
	}

	// Origin must match the current HTTP protocol and exact Host.
	originPre, originCSRF := getLoginPreSessionForHost(t, srv, host)
	for _, tc := range []struct {
		name   string
		origin string
	}{
		{"https origin", "https://" + host},
		{"cross origin", "http://evil.internal:18443"},
		{"other allowed host", "http://console.internal:18443"},
		{"wrong port", "http://172.16.2.73:443"},
		{"missing origin", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := map[string]string{"Host": host}
			if tc.origin != "" {
				headers["Origin"] = tc.origin
			}
			rec := performRequest(srv, http.MethodPost, "/login", url.Values{
				"csrf_token": {originCSRF}, "password": {testAdminPassword},
			}, headers, originPre)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("HTTP login with %s status = %d, want 403", tc.name, rec.Code)
			}
		})
	}
	safeWrong := performRequest(srv, http.MethodGet, "/", nil, map[string]string{"Host": host, "Origin": "https://" + host}, session)
	if safeWrong.Code != http.StatusForbidden {
		t.Fatalf("HTTP safe request with HTTPS Origin status = %d, want 403", safeWrong.Code)
	}

	csrfMeta := overviewCSRF(t, srv, session)
	logout := performRequest(srv, http.MethodPost, "/logout", url.Values{"csrf_token": {csrfMeta}},
		map[string]string{"Host": host, "Origin": "http://" + host}, session)
	if logout.Code != http.StatusSeeOther || logout.Header().Get("Location") != "/" {
		t.Fatalf("HTTP logout status=%d location=%q", logout.Code, logout.Header().Get("Location"))
	}
	clearedSession := cookieByName(logout, httpSessionCookieName)
	if clearedSession == nil || clearedSession.MaxAge >= 0 || clearedSession.Secure {
		t.Fatalf("HTTP logout did not clear session cookie with Secure=false: %+v", clearedSession)
	}
	if cookieByName(logout, sessionCookieName) != nil {
		t.Fatal("HTTP logout used a __Host- cookie name")
	}
	if got := performRequest(srv, http.MethodGet, "/api/overview", nil, map[string]string{"Host": host}, session); got.Code != http.StatusUnauthorized {
		t.Fatalf("HTTP logged-out session API status = %d, want 401", got.Code)
	}
}

func TestServeContextUsesPlainHTTP(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
	env := newTestEnv(t)
	for _, path := range []string{env.cfg.CertFile, env.cfg.KeyFile} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	env.cfg.Scheme = SchemeHTTP
	env.cfg.ListenAddr = addr
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.serveContext(ctx, nil) }()

	client := &http.Client{Timeout: 300 * time.Millisecond}
	deadline := time.Now().Add(3 * time.Second)
	var body string
	for {
		resp, getErr := client.Get("http://" + addr + "/")
		if getErr == nil {
			raw, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if readErr == nil && resp.StatusCode == http.StatusOK {
				body = string(raw)
				break
			}
			err = readErr
		} else {
			err = getErr
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("plain HTTP listener did not answer: %v stderr=%s", err, env.stderr.String())
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !strings.Contains(body, "进入管理台") {
		t.Fatalf("plain HTTP GET / did not serve login page: %.200s", body)
	}
	if !strings.Contains(env.stderr.String(), "listening on http://"+addr) {
		t.Fatalf("HTTP listener log = %q, want http://%s", env.stderr.String(), addr)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serveContext returned %v after cancel, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("HTTP serveContext did not stop after context cancel")
	}
}
