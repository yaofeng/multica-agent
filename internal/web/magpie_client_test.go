package web

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func gatewayMagpieConfig(g *magpieTestGateway) Config {
	return Config{
		AllowedTargets: []string{g.target},
		MagpieRootCAs:  g.pool,
		ResolveHostIP: func(host string) ([]string, error) {
			return []string{"203.0.113.10"}, nil
		},
		DialProxy: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, g.addr)
		},
		Env:      func(string) string { return "" },
		Environ:  func() []string { return []string{"HTTPS_PROXY=http://127.0.0.1:1"} },
		Now:      func() time.Time { return time.Date(2026, 12, 23, 8, 30, 0, 0, time.FixedZone("UTC+8", 8*3600)) },
		ReadFile: os.ReadFile,
	}
}

func fetchTestTarget(t *testing.T, raw string) CredentialTarget {
	t.Helper()
	target, _, err := ParseMagpieTarget(raw)
	if err != nil {
		t.Fatal(err)
	}
	return target
}

func failureJSON(f *FailureInfo) string {
	raw, _ := json.Marshal(f)
	return string(raw)
}

func TestFetchMagpieJSONRequestShapeAndAuthorization(t *testing.T) {
	g := newMagpieTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		magpieWriteJSON(w, http.StatusOK, `{"ok":true}`)
	})
	cfg := gatewayMagpieConfig(g)
	key := "sk-synthetic-key-for-request-shape"
	raw, failure := fetchMagpieJSON(cfg, ConnectionModeTakeover, fetchTestTarget(t, g.target), key, magpieMeEndpoint)
	if failure != nil {
		t.Fatalf("fetch failure = %+v", failure)
	}
	if raw["ok"] != true {
		t.Fatalf("raw = %+v", raw)
	}
	requests := g.requestSnapshot()
	if len(requests) != 1 {
		t.Fatalf("request count = %d", len(requests))
	}
	req := requests[0]
	if req.Method != http.MethodGet || req.Path != "/v1/magpie/me" || req.RawQuery != "" {
		t.Fatalf("request = %+v", req)
	}
	if len(req.Authorization) != 1 || req.Authorization[0] != "Bearer "+key {
		t.Fatalf("Authorization = %v", req.Authorization)
	}
	if req.Accept != "application/json" {
		t.Fatalf("Accept = %q", req.Accept)
	}
}

func TestFetchMagpieJSONHTTPUsesPlainClientRequiresAllowlistAndSkipsCA(t *testing.T) {
	var mu sync.Mutex
	var hits int32
	var gotAuth, gotPath, gotHost string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		gotHost = r.Host
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()
	serverURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, portText, err := net.SplitHostPort(serverURL.Host)
	if err != nil {
		t.Fatal(err)
	}
	target := fetchTestTarget(t, "http://magpie.test:"+portText)
	var caReads int32
	var dialMu sync.Mutex
	var dials []string
	dialProxy := func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialMu.Lock()
		dials = append(dials, addr)
		dialMu.Unlock()
		var d net.Dialer
		return d.DialContext(ctx, network, serverURL.Host)
	}
	cfg := Config{
		AllowedTargets: []string{target.String()},
		ResolveHostIP:  func(string) ([]string, error) { return []string{"203.0.113.10"}, nil },
		DialProxy:      dialProxy,
		MagpieCAFile:   "/synthetic/http-ca-must-not-be-read.pem",
		ReadFile: func(string) ([]byte, error) {
			atomic.AddInt32(&caReads, 1)
			return nil, errors.New("http must not load a CA file")
		},
		Env:     func(string) string { return "" },
		Environ: func() []string { return []string{"HTTPS_PROXY=http://127.0.0.1:1"} },
	}
	raw, failure := fetchMagpieJSON(cfg, ConnectionModeTakeover, target, "synthetic-http-key", magpieMeEndpoint)
	if failure != nil || raw["ok"] != true {
		t.Fatalf("HTTP fetch failure=%+v raw=%+v", failure, raw)
	}
	mu.Lock()
	if gotAuth != "Bearer synthetic-http-key" || gotPath != "/v1/magpie/me" || gotHost != "magpie.test:"+portText {
		t.Fatalf("HTTP upstream saw auth=%q path=%q host=%q", gotAuth, gotPath, gotHost)
	}
	mu.Unlock()
	if atomic.LoadInt32(&hits) != 1 {
		t.Fatalf("HTTP hits = %d, want 1", atomic.LoadInt32(&hits))
	}
	if atomic.LoadInt32(&caReads) != 0 {
		t.Fatalf("HTTP fetch read MagpieCAFile %d times, want 0", atomic.LoadInt32(&caReads))
	}
	dialMu.Lock()
	if len(dials) != 1 || dials[0] != net.JoinHostPort("203.0.113.10", portText) {
		t.Fatalf("HTTP dials = %v, want pinned resolved address", dials)
	}
	dialMu.Unlock()

	// In takeover mode an HTTP target is rejected before resolution or dialing
	// unless listed verbatim in MULTICA_WEB_ALLOWED_TARGETS, even when public.
	var resolveCalls int32
	unlisted := cfg
	unlisted.AllowedTargets = nil
	unlisted.ResolveHostIP = func(string) ([]string, error) {
		atomic.AddInt32(&resolveCalls, 1)
		return []string{"203.0.113.10"}, nil
	}
	_, failure = fetchMagpieJSON(unlisted, ConnectionModeTakeover, target, "synthetic-http-key", magpieMeEndpoint)
	if failure == nil || failure.Class != FailureTargetNotApproved || failure.Reason != httpTargetAllowlistRequiredMessage || !strings.Contains(failure.NextStep, "MULTICA_WEB_ALLOWED_TARGETS") {
		t.Fatalf("unallowlisted HTTP takeover failure = %+v", failure)
	}
	if atomic.LoadInt32(&hits) != 1 || atomic.LoadInt32(&resolveCalls) != 0 || atomic.LoadInt32(&caReads) != 0 {
		t.Fatalf("unallowlisted HTTP reached resolution/upstream: hits=%d resolves=%d caReads=%d", atomic.LoadInt32(&hits), atomic.LoadInt32(&resolveCalls), atomic.LoadInt32(&caReads))
	}
	dialMu.Lock()
	if len(dials) != 1 {
		t.Fatalf("unallowlisted HTTP dialed: %v", dials)
	}
	dialMu.Unlock()

	// Inherited deployer-configured HTTP targets are pre-approved (non-loopback)
	// and use the same plain HTTP client without loading a private CA.
	inherited := cfg
	inherited.AllowedTargets = nil
	inherited.ResolveHostIP = func(string) ([]string, error) { return []string{"10.0.0.5"}, nil }
	raw, failure = fetchMagpieJSON(inherited, ConnectionModeInherited, target, "synthetic-http-key", magpieMeEndpoint)
	if failure != nil || raw["ok"] != true {
		t.Fatalf("inherited HTTP fetch failure=%+v raw=%+v", failure, raw)
	}
	if atomic.LoadInt32(&hits) != 2 || atomic.LoadInt32(&caReads) != 0 {
		t.Fatalf("inherited HTTP hits=%d caReads=%d", atomic.LoadInt32(&hits), atomic.LoadInt32(&caReads))
	}
	dialMu.Lock()
	if len(dials) != 2 || dials[1] != net.JoinHostPort("10.0.0.5", portText) {
		t.Fatalf("inherited HTTP dials = %v", dials)
	}
	dialMu.Unlock()

	// Loopback HTTP targets stay rejected even when allowlisted.
	loopTarget := fetchTestTarget(t, "http://127.0.0.1:"+portText)
	loopCfg := cfg
	loopCfg.AllowedTargets = []string{loopTarget.String()}
	_, failure = fetchMagpieJSON(loopCfg, ConnectionModeTakeover, loopTarget, "synthetic-http-key", magpieMeEndpoint)
	if failure == nil || failure.Class != FailureTargetNotApproved {
		t.Fatalf("loopback HTTP failure = %+v", failure)
	}
	if atomic.LoadInt32(&hits) != 2 {
		t.Fatalf("loopback HTTP reached upstream: hits=%d", atomic.LoadInt32(&hits))
	}
}

func TestFetchMagpieJSONHTTPRejectsRedirectsWithoutFollowing(t *testing.T) {
	var otherHits int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&otherHits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer other.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", other.URL+"/v1/magpie/me")
		w.WriteHeader(http.StatusFound)
	}))
	defer redirector.Close()
	parsed, err := url.Parse(redirector.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, portText, err := net.SplitHostPort(parsed.Host)
	if err != nil {
		t.Fatal(err)
	}
	target := fetchTestTarget(t, "http://magpie.test:"+portText)
	cfg := Config{
		AllowedTargets: []string{target.String()},
		ResolveHostIP:  func(string) ([]string, error) { return []string{"203.0.113.10"}, nil },
		DialProxy: func(ctx context.Context, network, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, parsed.Host)
		},
		Env: func(string) string { return "" },
	}
	_, failure := fetchMagpieJSON(cfg, ConnectionModeTakeover, target, "synthetic-http-key", magpieMeEndpoint)
	if failure == nil || failure.Class != FailureInvalidResponse || !strings.Contains(failure.Reason, "重定向") {
		t.Fatalf("HTTP redirect failure = %+v", failure)
	}
	if atomic.LoadInt32(&otherHits) != 0 {
		t.Fatalf("HTTP client followed redirect to other origin: hits=%d", atomic.LoadInt32(&otherHits))
	}
}

func TestFetchMagpieJSONNormalizesEquivalentRootPaths(t *testing.T) {
	g := newMagpieTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/magpie/me" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		magpieWriteJSON(w, http.StatusOK, `{"ok":true}`)
	})
	base := g.target
	for _, suffix := range []string{"", "/", "/v1", "/v1/"} {
		cfg := gatewayMagpieConfig(g)
		cfg.AllowedTargets = []string{base}
		raw, failure := fetchMagpieJSON(cfg, ConnectionModeTakeover, fetchTestTarget(t, base+suffix), "synthetic-key", magpieMeEndpoint)
		if failure != nil {
			t.Errorf("suffix %q failure = %+v", suffix, failure)
			continue
		}
		if raw["ok"] != true {
			t.Errorf("suffix %q raw = %+v", suffix, raw)
		}
	}
	for _, req := range g.requestSnapshot() {
		if req.Path != "/v1/magpie/me" {
			t.Errorf("requested path = %q", req.Path)
		}
	}
}

func TestFetchMagpieJSONStatusFailuresNeverLeakBodyOrKeyTail(t *testing.T) {
	tail := "SYNTHETICKEYTAIL9f8e7d6c"
	key := "sk-synthetic-prefix-" + tail
	cases := []struct {
		status     int
		class      string
		wantReason string
	}{
		{http.StatusUnauthorized, FailureCredentialRejected, "网关拒绝了这组密钥"},
		{http.StatusForbidden, FailureForbidden, "共享访问"},
		{http.StatusTooManyRequests, FailureRateLimited, "过于频繁"},
		{http.StatusNotFound, FailureInvalidResponse, "查询路径"},
		{http.StatusInternalServerError, FailureServerError, "服务端错误"},
		{http.StatusBadGateway, FailureServerError, "服务端错误"},
		{http.StatusTeapot, FailureInvalidResponse, "拒绝了请求"},
		{http.StatusCreated, FailureInvalidResponse, "无法识别的状态"},
	}
	for _, tc := range cases {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			g := newMagpieTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"error":"gateway rejected key ` + tail + ` raw body marker"}`))
			})
			cfg := gatewayMagpieConfig(g)
			_, failure := fetchMagpieJSON(cfg, ConnectionModeTakeover, fetchTestTarget(t, g.target), key, magpieMeEndpoint)
			if failure == nil {
				t.Fatal("expected failure")
			}
			if failure.Class != tc.class || !strings.Contains(failure.Reason, tc.wantReason) {
				t.Fatalf("failure = %+v, want class %q reason containing %q", failure, tc.class, tc.wantReason)
			}
			text := failure.Class + failure.Reason + failure.NextStep + failureJSON(failure)
			if strings.Contains(text, tail) || strings.Contains(text, "raw body marker") {
				t.Fatalf("failure leaked gateway body or key tail: %+v", failure)
			}
			if failure.NextStep == "" {
				t.Fatalf("failure missing next step: %+v", failure)
			}
		})
	}
}

func TestFetchMagpieJSONRejectsRedirectsWithoutFollowing(t *testing.T) {
	var otherHits int32
	other := newMagpieTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&otherHits, 1)
		magpieWriteJSON(w, http.StatusOK, `{"ok":true}`)
	})
	g := newMagpieTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", other.target+"/v1/magpie/me")
		w.WriteHeader(http.StatusFound)
	})
	cfg := gatewayMagpieConfig(g)
	_, failure := fetchMagpieJSON(cfg, ConnectionModeTakeover, fetchTestTarget(t, g.target), "synthetic-key", magpieMeEndpoint)
	if failure == nil || failure.Class != FailureInvalidResponse || !strings.Contains(failure.Reason, "重定向") {
		t.Fatalf("failure = %+v", failure)
	}
	if atomic.LoadInt32(&otherHits) != 0 {
		t.Fatal("client followed redirect")
	}
	if len(g.requestSnapshot()) != 1 {
		t.Fatalf("redirect request count = %d", len(g.requestSnapshot()))
	}
}

func TestFetchMagpieJSONRejectsHTMLAndMalformedResponses(t *testing.T) {
	cases := []struct {
		name        string
		contentType string
		body        string
		wantClass   string
	}{
		{"html content type", "text/html; charset=utf-8", `{}`, FailureInvalidResponse},
		{"html looking body", "application/json", `<html><body>login</body></html>`, FailureInvalidResponse},
		{"malformed json", "application/json", `{"name":`, FailureInvalidResponse},
		{"trailing json", "application/json", `{"name":"a"} {"name":"b"}`, FailureInvalidResponse},
		{"array root", "application/json", `[{"name":"a"}]`, FailureInvalidResponse},
		{"string root", "application/json", `"text"`, FailureInvalidResponse},
		{"empty body", "application/json", ``, FailureInvalidResponse},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newMagpieTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.contentType != "" {
					w.Header().Set("Content-Type", tc.contentType)
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(tc.body))
			})
			cfg := gatewayMagpieConfig(g)
			_, failure := fetchMagpieJSON(cfg, ConnectionModeTakeover, fetchTestTarget(t, g.target), "synthetic-key", magpieMeEndpoint)
			if failure == nil || failure.Class != tc.wantClass {
				t.Fatalf("failure = %+v, want class %q", failure, tc.wantClass)
			}
			if strings.Contains(failure.Reason, "login") || strings.Contains(failure.Reason, "name") {
				t.Fatalf("failure leaked body details: %+v", failure)
			}
		})
	}
}

func TestFetchMagpieJSONEnforcesResponseSizeCap(t *testing.T) {
	g := newMagpieTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":"`))
		chunk := make([]byte, 64*1024)
		for i := range chunk {
			chunk[i] = 'a'
		}
		remaining := magpieMaxResponseSize
		for remaining > 0 {
			n := len(chunk)
			if n > remaining {
				n = remaining
			}
			_, _ = w.Write(chunk[:n])
			remaining -= n
		}
		_, _ = w.Write([]byte(`"}`))
	})
	cfg := gatewayMagpieConfig(g)
	_, failure := fetchMagpieJSON(cfg, ConnectionModeTakeover, fetchTestTarget(t, g.target), "synthetic-key", magpieMeEndpoint)
	if failure == nil || failure.Class != FailureResponseTooLarge {
		t.Fatalf("failure = %+v, want %q", failure, FailureResponseTooLarge)
	}
	if !strings.Contains(failure.Reason, "8 MiB") {
		t.Fatalf("reason = %q", failure.Reason)
	}
}

func TestFetchMagpieJSONTimeout(t *testing.T) {
	g := newMagpieTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
		}
	})
	cfg := gatewayMagpieConfig(g)
	cfg.MagpieTimeout = 80 * time.Millisecond
	start := time.Now()
	_, failure := fetchMagpieJSON(cfg, ConnectionModeTakeover, fetchTestTarget(t, g.target), "synthetic-key", magpieMeEndpoint)
	if failure == nil || failure.Class != FailureTimeout {
		t.Fatalf("failure = %+v, want timeout", failure)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("timeout took too long: %v", elapsed)
	}
}

func TestFetchMagpieJSONTLSCertificateAndHostnameFailures(t *testing.T) {
	g := newMagpieTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		magpieWriteJSON(w, http.StatusOK, `{"ok":true}`)
	})
	t.Run("untrusted CA", func(t *testing.T) {
		cfg := gatewayMagpieConfig(g)
		cfg.MagpieRootCAs = nil
		_, failure := fetchMagpieJSON(cfg, ConnectionModeTakeover, fetchTestTarget(t, g.target), "synthetic-key", magpieMeEndpoint)
		if failure == nil || failure.Class != FailureNetwork {
			t.Fatalf("failure = %+v", failure)
		}
		if failure.Reason != "无法建立安全连接：证书或 TLS 版本不符合要求。" {
			t.Fatalf("failure reason = %q", failure.Reason)
		}
		if strings.Contains(failure.Reason, "证书校验失败") {
			t.Fatalf("legacy certificate wording used: %q", failure.Reason)
		}
		if !strings.Contains(failure.NextStep, "MULTICA_WEB_MAGPIE_CA_FILE") {
			t.Fatalf("next step = %q", failure.NextStep)
		}
	})
	t.Run("hostname mismatch", func(t *testing.T) {
		host := "other.test"
		wrong := newMagpieTestGatewayWithDNS(t, []string{host}, nil)
		cfg := gatewayMagpieConfig(wrong)
		cfg.AllowedTargets = []string{g.target}
		cfg.ResolveHostIP = func(string) ([]string, error) { return []string{"203.0.113.10"}, nil }
		cfg.DialProxy = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, wrong.addr)
		}
		_, failure := fetchMagpieJSON(cfg, ConnectionModeTakeover, fetchTestTarget(t, g.target), "synthetic-key", magpieMeEndpoint)
		if failure == nil || failure.Class != FailureNetwork || failure.Reason != "无法建立安全连接：证书或 TLS 版本不符合要求。" {
			t.Fatalf("failure = %+v", failure)
		}
	})
}

func newMagpieTestGatewayWithDNS(t *testing.T, dnsNames []string, ips []net.IP) *magpieTestGateway {
	t.Helper()
	// The helper mirrors newMagpieTestGateway but lets the certificate carry a
	// deliberately mismatched name.
	return newMagpieTestGatewayWithCertificate(t, dnsNames, ips, func(w http.ResponseWriter, r *http.Request) {
		magpieWriteJSON(w, http.StatusOK, `{"ok":true}`)
	})
}

func newMagpieTestGatewayWithCertificate(t *testing.T, dnsNames []string, ips []net.IP, handler http.HandlerFunc) *magpieTestGateway {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	certPEM, keyPEM, certObj := generateMagpieTestCertificate(t, dnsNames, ips)
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		listener.Close()
		t.Fatal(err)
	}
	pool := func() *x509.CertPool { p := x509.NewCertPool(); p.AddCert(certObj); return p }()
	port := listener.Addr().(*net.TCPAddr).Port
	g := &magpieTestGateway{
		t: t, target: "https://magpie.test:" + strconv.Itoa(port),
		addr: listener.Addr().String(), pool: pool, certPEM: certPEM,
	}
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		TLSConfig: &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert},
		},
	}
	go func() { _ = server.Serve(tls.NewListener(listener, server.TLSConfig)) }()
	t.Cleanup(func() { _ = server.Close() })
	return g
}

func TestFetchMagpieJSONPrivateCAFileAndBadCAFiles(t *testing.T) {
	g := newMagpieTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		magpieWriteJSON(w, http.StatusOK, `{"ok":true}`)
	})
	dir := t.TempDir()
	caPath := filepath.Join(dir, "magpie-ca.pem")
	if err := os.WriteFile(caPath, g.certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := gatewayMagpieConfig(g)
	cfg.MagpieRootCAs = nil
	cfg.MagpieCAFile = caPath
	raw, failure := fetchMagpieJSON(cfg, ConnectionModeTakeover, fetchTestTarget(t, g.target), "synthetic-key", magpieMeEndpoint)
	if failure != nil || raw["ok"] != true {
		t.Fatalf("private CA fetch failure=%+v raw=%+v", failure, raw)
	}
	cfg.MagpieCAFile = filepath.Join(dir, "missing.pem")
	if _, failure := fetchMagpieJSON(cfg, ConnectionModeTakeover, fetchTestTarget(t, g.target), "synthetic-key", magpieMeEndpoint); failure == nil || failure.Class != FailureNetwork {
		t.Fatalf("missing CA failure = %+v", failure)
	}
	badPath := filepath.Join(dir, "bad.pem")
	if err := os.WriteFile(badPath, []byte("not a pem"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.MagpieCAFile = badPath
	if _, failure := fetchMagpieJSON(cfg, ConnectionModeTakeover, fetchTestTarget(t, g.target), "synthetic-key", magpieMeEndpoint); failure == nil || !strings.Contains(failure.Reason, "PEM") {
		t.Fatalf("bad CA failure = %+v", failure)
	}
}

func TestMagpieCAFileKeepsExistingRootsAndAppendsPrivateCA(t *testing.T) {
	systemGateway := newMagpieTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		magpieWriteJSON(w, http.StatusOK, `{"ok":true}`)
	})
	fileGateway := newMagpieTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		magpieWriteJSON(w, http.StatusOK, `{"ok":true}`)
	})
	caPath := filepath.Join(t.TempDir(), "private-ca.pem")
	if err := os.WriteFile(caPath, fileGateway.certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		// Inject the system-root source so the production system-root branch
		// runs while Go's process-wide host pool stays untouched.
		MagpieSystemRootCAs: func() (*x509.CertPool, error) { return systemGateway.pool, nil },
		MagpieCAFile:        caPath,
		AllowedTargets:      []string{systemGateway.target, fileGateway.target},
		ResolveHostIP: func(string) ([]string, error) {
			return []string{"203.0.113.10"}, nil
		},
		Env:      func(string) string { return "" },
		Environ:  func() []string { return []string{"HTTPS_PROXY=http://127.0.0.1:1"} },
		ReadFile: os.ReadFile,
	}
	for _, g := range []*magpieTestGateway{systemGateway, fileGateway} {
		gateway := g
		cfg.DialProxy = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, gateway.addr)
		}
		if _, failure := fetchMagpieJSON(cfg, ConnectionModeTakeover, fetchTestTarget(t, gateway.target), "synthetic-key", magpieMeEndpoint); failure != nil {
			t.Fatalf("gateway %s rejected with CA file: %+v", gateway.target, failure)
		}
	}
}

func TestFetchMagpieJSONIgnoresHTTPSProxy(t *testing.T) {
	var proxyHits int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&proxyHits, 1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("https_proxy", proxy.URL)
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("http_proxy", proxy.URL)
	g := newMagpieTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		magpieWriteJSON(w, http.StatusOK, `{"ok":true}`)
	})
	cfg := gatewayMagpieConfig(g)
	if _, failure := fetchMagpieJSON(cfg, ConnectionModeTakeover, fetchTestTarget(t, g.target), "synthetic-key", magpieMeEndpoint); failure != nil {
		t.Fatalf("fetch failure = %+v", failure)
	}
	if hits := atomic.LoadInt32(&proxyHits); hits != 0 {
		t.Fatalf("HTTPS_PROXY recording server received %d request(s), want 0", hits)
	}
	if got := len(g.requestSnapshot()); got != 1 {
		t.Fatalf("gateway requests = %d, want 1", got)
	}
}

func TestFetchMagpieJSONDialPinsValidatedAddressesAndResolvesEveryRequest(t *testing.T) {
	g := newMagpieTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		magpieWriteJSON(w, http.StatusOK, `{"ok":true}`)
	})
	var mu sync.Mutex
	var dials []string
	var resolves int32
	cfg := gatewayMagpieConfig(g)
	cfg.ResolveHostIP = func(host string) ([]string, error) {
		atomic.AddInt32(&resolves, 1)
		return []string{"203.0.113.10", " 203.0.113.10 ", "203.0.113.11", "not-an-ip"}, nil
	}
	cfg.DialProxy = func(ctx context.Context, network, addr string) (net.Conn, error) {
		mu.Lock()
		dials = append(dials, addr)
		mu.Unlock()
		if strings.HasPrefix(addr, "203.0.113.10:") {
			return nil, &net.OpError{Op: "dial", Net: network, Err: context.DeadlineExceeded}
		}
		return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, g.addr)
	}
	target := fetchTestTarget(t, g.target)
	for i := 0; i < 2; i++ {
		// Reset only the attempt counter behavior by allowing the second dial
		// of each request to connect.
		if _, failure := fetchMagpieJSON(cfg, ConnectionModeTakeover, target, "synthetic-key", magpieMeEndpoint); failure != nil {
			t.Fatalf("fetch %d failure = %+v", i, failure)
		}
	}
	if got := atomic.LoadInt32(&resolves); got != 2 {
		t.Fatalf("resolver calls = %d, want 2 (one per request)", got)
	}
	mu.Lock()
	defer mu.Unlock()
	port := strings.TrimPrefix(g.target, "https://magpie.test:")
	want := []string{
		"203.0.113.10:" + port, "203.0.113.11:" + port,
		"203.0.113.10:" + port, "203.0.113.11:" + port,
	}
	if len(dials) != len(want) {
		t.Fatalf("dials = %v, want %v", dials, want)
	}
	for i, addr := range dials {
		if addr != want[i] {
			t.Errorf("dial[%d] = %q, want %q", i, addr, want[i])
		}
		if strings.Contains(addr, "magpie.test") {
			t.Errorf("dial[%d] used hostname: %q", i, addr)
		}
	}
}

func TestFetchMagpieJSONRejectsLoopbackBeforeDial(t *testing.T) {
	var dialed int32
	cfg := Config{
		AllowedTargets: []string{"https://127.0.0.1:8443"},
		DialProxy: func(ctx context.Context, network, addr string) (net.Conn, error) {
			atomic.AddInt32(&dialed, 1)
			return nil, &net.OpError{Op: "dial", Net: network, Err: context.DeadlineExceeded}
		},
	}
	target := fetchTestTarget(t, "https://127.0.0.1:8443")
	_, failure := fetchMagpieJSON(cfg, ConnectionModeTakeover, target, "synthetic-key", magpieMeEndpoint)
	if failure == nil || failure.Class != FailureTargetNotApproved {
		t.Fatalf("failure = %+v", failure)
	}
	if atomic.LoadInt32(&dialed) != 0 {
		t.Fatal("loopback target reached dialer")
	}
}

func TestFetchMagpieJSONTLSMinVersionRejectsLegacyServer(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	certPEM, keyPEM, certObj := generateMagpieTestCertificate(t, []string{"magpie.test"}, nil)
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		listener.Close()
		t.Fatal(err)
	}
	pool := func() *x509.CertPool { p := x509.NewCertPool(); p.AddCert(certObj); return p }()
	port := listener.Addr().(*net.TCPAddr).Port
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			magpieWriteJSON(w, http.StatusOK, `{"ok":true}`)
		}),
		TLSConfig: &tls.Config{
			MinVersion:   tls.VersionTLS10,
			MaxVersion:   tls.VersionTLS11,
			Certificates: []tls.Certificate{cert},
		},
	}
	go func() { _ = server.Serve(tls.NewListener(listener, server.TLSConfig)) }()
	defer server.Close()
	cfg := Config{
		AllowedTargets: []string{"https://magpie.test:" + strconv.Itoa(port)},
		MagpieRootCAs:  pool,
		ResolveHostIP: func(string) ([]string, error) {
			return []string{"203.0.113.10"}, nil
		},
		DialProxy: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, listener.Addr().String())
		},
	}
	target := fetchTestTarget(t, cfg.AllowedTargets[0])
	_, failure := fetchMagpieJSON(cfg, ConnectionModeTakeover, target, "synthetic-key", magpieMeEndpoint)
	if failure == nil {
		t.Fatal("TLS 1.1 server unexpectedly accepted despite min TLS 1.2")
	}
	if failure.Class != FailureNetwork && failure.Class != FailureTimeout {
		t.Fatalf("unexpected TLS failure class: %+v", failure)
	}
	if failure.Class == FailureNetwork && failure.Reason != "无法建立安全连接：证书或 TLS 版本不符合要求。" {
		t.Fatalf("legacy TLS failure reason = %q", failure.Reason)
	}
}

func TestParseMagpieBarNumber(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
		ok   bool
	}{
		{name: "plain", raw: "1234", want: "1234", ok: true},
		{name: "thousands separators", raw: "1,234,567.5", want: "2469135/2", ok: true},
		{name: "US dollar prefix", raw: "US$12.50", want: "25/2", ok: true},
		{name: "dollar prefix", raw: "$12.50", want: "25/2", ok: true},
		{name: "yuan prefix", raw: "¥12.50", want: "25/2", ok: true},
		{name: "empty", raw: "", ok: false},
		{name: "whitespace", raw: "   ", ok: false},
		{name: "unknown", raw: "未知", ok: false},
		{name: "negative", raw: "-5", ok: false},
		{name: "prefix only", raw: "US$", ok: false},
		{name: "exponent", raw: "1.5e3", want: "1500", ok: true},
		{name: "negative exponent", raw: "1e-3", want: "1/1000", ok: true},
		{name: "negative max exponent accepted", raw: "1e-1000", ok: true},
		{name: "positive p exponent", raw: "1p2", want: "4", ok: true},
		{name: "hex positive p exponent", raw: "0x1.8p2", want: "6", ok: true},
		{name: "huge exponent rejected safely", raw: "1e999999999", ok: false},
		{name: "long exponent rejected safely", raw: "1e" + strings.Repeat("9", 30), ok: false},
		{name: "hex huge exponent rejected safely", raw: "0x1p999999999", ok: false},
		{name: "max exponent accepted", raw: "1e1000", ok: true},
		{name: "exponent too large", raw: "1e1001", ok: false},
		{name: "exponent too small", raw: "1e-1001", ok: false},
		{name: "exact max length", raw: strings.Repeat("9", 40), ok: true},
		{name: "over max length", raw: strings.Repeat("9", 41), ok: false},
		{name: "over max length with spaces", raw: "  " + strings.Repeat("9", 41) + "  ", ok: false},
		{name: "garbage", raw: "12abc", ok: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseMagpieBarNumber(tc.raw)
			if ok != tc.ok {
				t.Fatalf("parseMagpieBarNumber(%q) ok = %v, want %v", tc.raw, ok, tc.ok)
			}
			if !tc.ok {
				return
			}
			if tc.want == "" {
				return
			}
			want, ok := new(big.Rat).SetString(tc.want)
			if !ok {
				t.Fatalf("invalid expected rational %q", tc.want)
			}
			if got == nil || got.Cmp(want) != 0 {
				t.Fatalf("parseMagpieBarNumber(%q) = %v, want %v", tc.raw, got, want)
			}
		})
	}
}

func TestMagpieBarPercent(t *testing.T) {
	rat := func(value string) *big.Rat {
		v, ok := new(big.Rat).SetString(value)
		if !ok {
			t.Fatalf("invalid test rational %q", value)
		}
		return v
	}
	tests := []struct {
		name  string
		used  *big.Rat
		limit *big.Rat
		want  int
	}{
		{name: "half", used: rat("50"), limit: rat("100"), want: 50},
		{name: "rounding", used: rat("2"), limit: rat("3"), want: 67},
		{name: "thousands and prefix parsed", used: rat("1234.5"), limit: rat("10000"), want: 12},
		{name: "nil used", used: nil, limit: rat("100"), want: 0},
		{name: "nil limit", used: rat("50"), limit: nil, want: 0},
		{name: "zero limit", used: rat("50"), limit: rat("0"), want: 0},
		{name: "negative limit", used: rat("50"), limit: rat("-10"), want: 0},
		{name: "negative used", used: rat("-5"), limit: rat("100"), want: 0},
		{name: "over limit clamps", used: rat("150"), limit: rat("100"), want: 100},
		{name: "over 100 percent clamps", used: rat("3"), limit: rat("2"), want: 100},
		{name: "huge value clamps", used: rat("1e1000"), limit: rat("1"), want: 100},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := magpieBarPercent(tc.used, tc.limit); got != tc.want {
				t.Fatalf("magpieBarPercent(%v, %v) = %d, want %d", tc.used, tc.limit, got, tc.want)
			}
		})
	}
}
