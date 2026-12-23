package web

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"
)

type magpieGatewayRequest struct {
	Method        string
	Path          string
	RawQuery      string
	Host          string
	Authorization []string
	Accept        string
}

type magpieTestGateway struct {
	t       *testing.T
	target  string
	addr    string
	pool    *x509.CertPool
	certPEM []byte

	mu       sync.Mutex
	requests []magpieGatewayRequest
}

func newMagpieTestGateway(t *testing.T, handler http.HandlerFunc) *magpieTestGateway {
	t.Helper()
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
	pool := x509.NewCertPool()
	pool.AddCert(certObj)
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	g := &magpieTestGateway{
		t: t, target: "https://magpie.test:" + port,
		addr: listener.Addr().String(), pool: pool, certPEM: certPEM,
	}
	record := func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.requests = append(g.requests, magpieGatewayRequest{
			Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery,
			Host: r.Host, Authorization: append([]string(nil), r.Header.Values("Authorization")...),
			Accept: r.Header.Get("Accept"),
		})
		g.mu.Unlock()
		handler(w, r)
	}
	server := &http.Server{
		Handler:           http.HandlerFunc(record),
		ReadHeaderTimeout: 5 * time.Second,
		TLSConfig: &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert},
		},
	}
	go func() {
		_ = server.Serve(tls.NewListener(listener, server.TLSConfig))
	}()
	t.Cleanup(func() { _ = server.Close() })
	return g
}

// magpieHTTPTestGateway records requests for tests of the inherited startup
// renderer, which uses the render package's default HTTP client and therefore
// needs a plain HTTP endpoint rather than the strict page client's pinned
// certificate gateway.
type magpieHTTPTestGateway struct {
	target string

	mu       sync.Mutex
	requests []magpieGatewayRequest
}

func newMagpieHTTPTestGateway(t *testing.T, handler http.HandlerFunc) *magpieHTTPTestGateway {
	t.Helper()
	g := &magpieHTTPTestGateway{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.requests = append(g.requests, magpieGatewayRequest{
			Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery,
			Host: r.Host, Authorization: append([]string(nil), r.Header.Values("Authorization")...),
			Accept: r.Header.Get("Accept"),
		})
		g.mu.Unlock()
		handler(w, r)
	}))
	g.target = server.URL
	t.Cleanup(server.Close)
	return g
}

func (g *magpieHTTPTestGateway) requestSnapshot() []magpieGatewayRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	result := make([]magpieGatewayRequest, len(g.requests))
	copy(result, g.requests)
	return result
}

func generateMagpieTestCertificate(t *testing.T, dnsNames []string, ips []net.IP) ([]byte, []byte, *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: dnsNames[0]},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              dnsNames,
		IPAddresses:           ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certObj, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, certObj
}

func (g *magpieTestGateway) configure(env *testEnv) {
	env.cfg.AllowedTargets = []string{g.target}
	env.cfg.MagpieRootCAs = g.pool
	env.cfg.ResolveHostIP = func(host string) ([]string, error) {
		return []string{"203.0.113.10"}, nil
	}
	env.cfg.DialProxy = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, g.addr)
	}
}

func (g *magpieTestGateway) requestSnapshot() []magpieGatewayRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	result := make([]magpieGatewayRequest, len(g.requests))
	copy(result, g.requests)
	return result
}

func magpieWriteJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}
