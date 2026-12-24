package web

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestLoadConfigParsesAllowedHosts(t *testing.T) {
	t.Setenv("MULTICA_WEB_ALLOWED_HOSTS", "")
	if hosts := LoadConfig().AllowedHosts; len(hosts) != 0 {
		t.Fatalf("default AllowedHosts = %v, want empty", hosts)
	}
	t.Setenv("MULTICA_WEB_ALLOWED_HOSTS", " 172.16.2.73, console.internal ,, [fd00::1]:18443 ")
	got := LoadConfig().AllowedHosts
	want := []string{"172.16.2.73", "console.internal", "[fd00::1]:18443"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("AllowedHosts = %#v, want %#v", got, want)
	}
}

func parseTestCertificate(t *testing.T, certPEM []byte) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(certPEM)
	if block == nil {
		t.Fatal("certificate PEM missing")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	return cert
}

func certDNSNames(cert *x509.Certificate) map[string]int {
	counts := map[string]int{}
	for _, name := range cert.DNSNames {
		counts[strings.ToLower(name)]++
	}
	return counts
}

func certIPNames(cert *x509.Certificate) map[string]int {
	counts := map[string]int{}
	for _, ip := range cert.IPAddresses {
		counts[ip.String()]++
	}
	return counts
}

func TestGenerateAdminCertificateIncludesExplicitAllowedHostSANs(t *testing.T) {
	now := time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC)
	certPEM, keyPEM, err := GenerateAdminCertificate(now, "172.16.2.73", "Admin.Internal", "172.16.2.73", "localhost", "[fd00::1]:18443")
	if err != nil {
		t.Fatalf("GenerateAdminCertificate: %v", err)
	}
	if err := ValidateAdminCertificate(certPEM, now); err != nil {
		t.Fatalf("certificate invalid: %v", err)
	}
	if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
		t.Fatalf("cert/key pair invalid: %v", err)
	}
	cert := parseTestCertificate(t, certPEM)
	dns := certDNSNames(cert)
	if dns["localhost"] != 1 || dns["admin.internal"] != 1 {
		t.Fatalf("DNS SANs = %v, want localhost and admin.internal exactly once", dns)
	}
	ips := certIPNames(cert)
	for _, want := range []string{"127.0.0.1", "::1", "172.16.2.73", "fd00::1"} {
		if ips[want] != 1 {
			t.Errorf("IP SAN %s count = %d, want 1 (all=%v)", want, ips[want], ips)
		}
	}
	for _, host := range []string{"172.16.2.73", "admin.internal", "localhost", "fd00::1"} {
		if err := cert.VerifyHostname(host); err != nil {
			t.Errorf("certificate does not cover %q: %v", host, err)
		}
	}
	if _, _, err := GenerateAdminCertificate(now, "https://172.16.2.73"); err == nil {
		t.Fatal("certificate accepted a scheme in allowed hosts")
	}
	if _, _, err := GenerateAdminCertificate(now, "*.internal"); err == nil {
		t.Fatal("certificate accepted a wildcard allowed host")
	}
}

func TestInitializeSecretsGeneratesCertificateWithAllowedHostSANs(t *testing.T) {
	env := newTestEnv(t)
	layout := testInitLayout(t.TempDir())
	cfg := env.cfg
	cfg.Now = func() time.Time { return env.clock.Now() }
	cfg.AllowedHosts = []string{"172.16.2.73", "console.internal"}
	if err := InitializeSecrets(cfg, layout); err != nil {
		t.Fatalf("InitializeSecrets: %v", err)
	}
	cert := parseTestCertificate(t, mustRead(t, filepath.Join(layout.TLSDir, "admin.crt")))
	if err := cert.VerifyHostname("172.16.2.73"); err != nil {
		t.Fatalf("generated certificate missing intranet IP SAN: %v", err)
	}
	if err := cert.VerifyHostname("console.internal"); err != nil {
		t.Fatalf("generated certificate missing intranet DNS SAN: %v", err)
	}
	for _, host := range []string{"localhost", "127.0.0.1", "::1"} {
		if err := cert.VerifyHostname(host); err != nil {
			t.Fatalf("generated certificate lost loopback SAN %q: %v", host, err)
		}
	}
}

func TestInitializeSecretsPreservesCertificateWhenAllowedHostsChange(t *testing.T) {
	env := newTestEnv(t)
	layout := testInitLayout(t.TempDir())
	cfg := env.cfg
	cfg.Now = func() time.Time { return env.clock.Now() }
	if err := InitializeSecrets(cfg, layout); err != nil {
		t.Fatalf("InitializeSecrets: %v", err)
	}
	certPath := filepath.Join(layout.TLSDir, "admin.crt")
	keyPath := filepath.Join(layout.TLSDir, "admin.key")
	beforeCert := snapshotFileState(t, certPath)
	beforeKey := snapshotFileState(t, keyPath)
	cfg.AllowedHosts = []string{"172.16.2.73", "console.internal"}
	env.stderr.Reset()
	if err := InitializeSecrets(cfg, layout); err != nil {
		t.Fatalf("InitializeSecrets with changed allowed hosts: %v", err)
	}
	assertFileUnchanged(t, certPath, beforeCert)
	assertFileUnchanged(t, keyPath, beforeKey)
	warning := env.stderr.String()
	for _, needle := range []string{"172.16.2.73", "console.internal", "--rotate-certificate", "not modified"} {
		if !strings.Contains(warning, needle) {
			t.Fatalf("existing certificate warning missing %q: %s", needle, warning)
		}
	}
}

func TestRotateAdminCertificateReissuesForAllowedHostsAndPreservesOtherFiles(t *testing.T) {
	env := newTestEnv(t)
	layout := testInitLayout(t.TempDir())
	cfg := env.cfg
	cfg.Now = func() time.Time { return env.clock.Now() }
	if err := InitializeSecrets(cfg, layout); err != nil {
		t.Fatalf("InitializeSecrets: %v", err)
	}
	certPath := filepath.Join(layout.TLSDir, "admin.crt")
	keyPath := filepath.Join(layout.TLSDir, "admin.key")
	passwordPath := filepath.Join(layout.HostDir, "admin-password.txt")
	digestPath := filepath.Join(layout.SecretsDir, "web_admin_digest")
	masterPath := filepath.Join(layout.SecretsDir, "web_master")
	oldCert := snapshotFileState(t, certPath)
	oldKey := snapshotFileState(t, keyPath)
	before := map[string]fileSnapshot{
		passwordPath: snapshotFileState(t, passwordPath),
		digestPath:   snapshotFileState(t, digestPath),
		masterPath:   snapshotFileState(t, masterPath),
	}
	cfg.AllowedHosts = []string{"172.16.2.73", "console.internal"}
	if err := RotateAdminCertificate(cfg, layout); err != nil {
		t.Fatalf("RotateAdminCertificate: %v", err)
	}
	newCertRaw := mustRead(t, certPath)
	newKeyRaw := mustRead(t, keyPath)
	if bytes.Equal(newCertRaw, oldCert.raw) || bytes.Equal(newKeyRaw, oldKey.raw) {
		t.Fatal("certificate rotation did not replace the certificate and key")
	}
	if _, err := tls.X509KeyPair(newCertRaw, newKeyRaw); err != nil {
		t.Fatalf("rotated cert/key pair invalid: %v", err)
	}
	cert := parseTestCertificate(t, newCertRaw)
	for _, host := range []string{"172.16.2.73", "console.internal", "localhost", "127.0.0.1", "::1"} {
		if err := cert.VerifyHostname(host); err != nil {
			t.Errorf("rotated certificate does not cover %q: %v", host, err)
		}
	}
	for path, snap := range before {
		assertFileUnchanged(t, path, snap)
	}
	for _, path := range []string{certPath, keyPath} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %o, want 600", path, info.Mode().Perm())
		}
	}
}

func TestRunInitRotateCertificateCLI(t *testing.T) {
	env := newTestEnv(t)
	layout := testInitLayout(t.TempDir())
	cfg := env.cfg
	cfg.Now = func() time.Time { return env.clock.Now() }
	args := []string{
		"--host-dir", layout.HostDir,
		"--secrets-dir", layout.SecretsDir,
		"--tls-dir", layout.TLSDir,
		"--state-dir", layout.StateDir,
	}
	if code := RunInit(cfg, args); code != 0 {
		t.Fatalf("first web-init exit code = %d stderr=%s", code, env.stderr.String())
	}
	certPath := filepath.Join(layout.TLSDir, "admin.crt")
	beforeCert := snapshotFileState(t, certPath)
	env.stdout.Reset()
	env.stderr.Reset()
	helpCode := RunInit(cfg, []string{"--help"})
	if helpCode != 0 || !strings.Contains(env.stdout.String(), "--rotate-certificate") {
		t.Fatalf("web-init --help missing --rotate-certificate: code=%d output=%s", helpCode, env.stdout.String())
	}
	cfg.AllowedHosts = []string{"172.16.2.73"}
	env.stdout.Reset()
	if code := RunInit(cfg, append(append([]string{}, args...), "--rotate-certificate")); code != 0 {
		t.Fatalf("rotate-certificate exit code = %d stderr=%s", code, env.stderr.String())
	}
	output := env.stdout.String()
	for _, needle := range []string{"certificate", "rotated", "--force-recreate runtime", certPath} {
		if !strings.Contains(output, needle) {
			t.Fatalf("rotate-certificate output missing %q: %s", needle, output)
		}
	}
	keyRaw := mustRead(t, filepath.Join(layout.TLSDir, "admin.key"))
	if bytes.Contains([]byte(output), keyRaw) || strings.Contains(output, "PRIVATE KEY") {
		t.Fatal("rotate-certificate output leaked private key material")
	}
	afterCert := snapshotFileState(t, certPath)
	if bytes.Equal(afterCert.raw, beforeCert.raw) {
		t.Fatal("rotate-certificate did not replace the certificate")
	}
	cert := parseTestCertificate(t, afterCert.raw)
	if err := cert.VerifyHostname("172.16.2.73"); err != nil {
		t.Fatalf("rotated certificate missing intranet SAN: %v", err)
	}
	if code := RunInit(cfg, []string{"--rotate-certificate", "--unknown"}); code != 2 {
		t.Fatalf("unknown argument exit code = %d, want 2", code)
	}
}

func TestAllowedHostsAllowExplicitIntranetHostsAndOrigin(t *testing.T) {
	env := newTestEnv(t)
	env.cfg.AllowedHosts = []string{"172.16.2.73", "console.internal", "[fd00::1]"}
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, host := range []string{"172.16.2.73", "172.16.2.73:18443", "172.16.2.73:19443", "console.internal:18443", "CONSOLE.INTERNAL", "[fd00::1]:18443", "127.0.0.1:18443", "localhost:18443"} {
		rec := performRequest(srv, http.MethodGet, "/", nil, map[string]string{"Host": host})
		if rec.Code != http.StatusOK {
			t.Errorf("allowed Host %q status = %d, want 200", host, rec.Code)
		}
	}
	for _, host := range []string{"172.16.2.74:18443", "evil.internal:18443", "console.internal.evil:18443", "127.0.0.2:18443", "localhost.evil:18443"} {
		rec := performRequest(srv, http.MethodGet, "/", nil, map[string]string{"Host": host})
		if rec.Code != http.StatusMisdirectedRequest {
			t.Errorf("unlisted Host %q status = %d, want 421", host, rec.Code)
		}
		assertSecurityHeaders(t, rec, "unlisted host")
	}

	host := "172.16.2.73:18443"
	preRec := performRequest(srv, http.MethodGet, "/", nil, map[string]string{"Host": host})
	pre := cookieByName(preRec, preSessionCookieName)
	if pre == nil {
		t.Fatal("pre-session cookie missing through allowed host")
	}
	csrf := extractCSRFInput(t, preRec.Body.String())
	loginRec := performRequest(srv, http.MethodPost, "/login", url.Values{
		"csrf_token": {csrf}, "password": {testAdminPassword},
	}, map[string]string{"Host": host, "Origin": "https://" + host}, pre)
	if loginRec.Code != http.StatusSeeOther {
		t.Fatalf("login through allowed host status = %d body=%s", loginRec.Code, loginRec.Body.String())
	}
	session := cookieByName(loginRec, sessionCookieName)
	if session == nil {
		t.Fatal("session cookie missing through allowed host")
	}
	overview := performRequest(srv, http.MethodGet, "/", nil, map[string]string{"Host": host}, session)
	if overview.Code != http.StatusOK || !strings.Contains(overview.Body.String(), "运行概览") {
		t.Fatalf("overview through allowed host status=%d body=%.300s", overview.Code, overview.Body.String())
	}
	api := performRequest(srv, http.MethodGet, "/api/overview", nil, map[string]string{"Host": host}, session)
	if api.Code != http.StatusOK {
		t.Fatalf("overview API through allowed host status = %d", api.Code)
	}

	// Origin must still exactly match the request Host and be HTTPS.
	pre2, csrf2 := getLoginPreSessionForHost(t, srv, host)
	for _, tc := range []struct {
		name   string
		host   string
		origin string
	}{
		{"matching IPv4 origin", host, "https://" + host},
		{"matching DNS origin", "console.internal:18443", "https://console.internal:18443"},
		{"matching IPv6 origin", "[fd00::1]:18443", "https://[fd00::1]:18443"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pre, csrf := pre2, csrf2
			if tc.host != host {
				pre, csrf = getLoginPreSessionForHost(t, srv, tc.host)
			}
			rec := performRequest(srv, http.MethodPost, "/login", url.Values{
				"csrf_token": {csrf}, "password": {testAdminPassword},
			}, map[string]string{"Host": tc.host, "Origin": tc.origin}, pre)
			if rec.Code != http.StatusSeeOther {
				t.Fatalf("POST /login with %s status = %d body=%s", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
	for _, tc := range []struct {
		name   string
		host   string
		origin string
	}{
		{"http origin", host, "http://" + host},
		{"cross origin", host, "https://evil.internal"},
		{"other allowed host", host, "https://console.internal:18443"},
		{"wrong port", host, "https://172.16.2.73:443"},
		{"missing origin", host, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := map[string]string{"Host": tc.host}
			if tc.origin != "" {
				headers["Origin"] = tc.origin
			}
			rec := performRequest(srv, http.MethodPost, "/login", url.Values{
				"csrf_token": {csrf2}, "password": {testAdminPassword},
			}, headers, pre2)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("POST /login with %s status = %d, want 403", tc.name, rec.Code)
			}
		})
	}
}

func getLoginPreSessionForHost(t *testing.T, srv *Server, host string) (*http.Cookie, string) {
	t.Helper()
	rec := performRequest(srv, http.MethodGet, "/", nil, map[string]string{"Host": host})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / with Host %q status = %d", host, rec.Code)
	}
	pre := cookieByName(rec, srv.preSessionCookieName())
	if pre == nil {
		t.Fatalf("pre-session cookie missing for Host %q", host)
	}
	return pre, extractCSRFInput(t, rec.Body.String())
}

func TestNewRejectsInvalidAllowedHosts(t *testing.T) {
	for _, raw := range []string{"https://172.16.2.73", "172.16.2.73/path", "*.internal", "bad host", "0.0.0.0", "fd00::1:notaport"} {
		t.Run(raw, func(t *testing.T) {
			env := newTestEnv(t)
			env.cfg.AllowedHosts = []string{raw}
			if _, err := New(env.cfg); err == nil {
				t.Fatalf("New accepted invalid MULTICA_WEB_ALLOWED_HOSTS entry %q", raw)
			}
		})
	}
}
