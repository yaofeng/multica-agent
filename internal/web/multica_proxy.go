package web

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// loginEgressProxy is a loopback-only egress proxy that exists only for one
// login subprocess. HTTPS targets accept CONNECT tunnels; HTTP targets accept
// ordinary absolute-URI proxy requests. Both require exact target host+port
// equality, re-resolve and validate the target before dialing only resolved
// addresses, and never follow redirects themselves. An HTTP target itself must
// be explicitly allowlisted in takeover mode before this proxy will start, so
// the PAT is only sent in plaintext to an approved destination. A redirect to
// another origin is blocked when the CLI's follow-up request reaches this
// proxy, which rejects the mismatched host or scheme.
type loginEgressProxy struct {
	cfg      Config
	mode     string
	target   CredentialTarget
	listener net.Listener
	ctx      context.Context
	cancel   context.CancelFunc

	mu           sync.Mutex
	tunnel       bool
	rejectClass  string
	rejectReason string
	closed       bool
	conns        map[net.Conn]struct{}
	wg           sync.WaitGroup
}

func startLoginEgressProxy(cfg Config, target CredentialTarget) (*loginEgressProxy, error) {
	return startLoginEgressProxyWithContext(context.Background(), cfg, ConnectionModeTakeover, target)
}

func startLoginEgressProxyWithContext(parent context.Context, cfg Config, mode string, target CredentialTarget) (*loginEgressProxy, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	proxy := &loginEgressProxy{
		cfg: cfg.withDefaults(), mode: mode, target: target, listener: listener,
		ctx: ctx, cancel: cancel,
		conns: make(map[net.Conn]struct{}),
	}
	proxy.wg.Add(1)
	go proxy.acceptLoop()
	return proxy, nil
}

func (p *loginEgressProxy) URL() string {
	return "http://" + p.listener.Addr().String()
}

func (p *loginEgressProxy) acceptLoop() {
	defer p.wg.Done()
	for {
		conn, err := p.listener.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			_ = conn.Close()
			return
		}
		p.conns[conn] = struct{}{}
		p.mu.Unlock()
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			defer func() {
				p.mu.Lock()
				delete(p.conns, conn)
				p.mu.Unlock()
				_ = conn.Close()
			}()
			p.handle(conn)
		}()
	}
}

func (p *loginEgressProxy) recordReject(class string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.rejectClass == "" {
		p.rejectClass = class
		p.rejectReason = class
	}
}

func (p *loginEgressProxy) markTunnel() {
	p.mu.Lock()
	p.tunnel = true
	p.mu.Unlock()
}

func (p *loginEgressProxy) HadTunnel() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.tunnel
}

func (p *loginEgressProxy) RejectClass() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rejectClass
}

func writeProxyReject(conn net.Conn, code int, text string) {
	_, _ = fmt.Fprintf(conn, "HTTP/1.1 %d %s\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", code, text)
}

func parseConnectHostPort(raw string, defaultPort int) (string, int, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", 0, false
	}
	host := raw
	port := defaultPort
	if h, p, err := net.SplitHostPort(raw); err == nil {
		host = h
		value, convErr := strconv.Atoi(p)
		if convErr != nil || value < 1 || value > 65535 {
			return "", 0, false
		}
		port = value
	} else {
		if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
			host = strings.TrimSuffix(strings.TrimPrefix(raw, "["), "]")
		} else if strings.Count(raw, ":") == 1 {
			// A malformed host:port; net.SplitHostPort would have accepted a
			// numeric port, so reject ambiguous values.
			return "", 0, false
		}
	}
	host = strings.ToLower(strings.TrimSpace(host))
	if ip := net.ParseIP(host); ip != nil {
		host = ip.String()
	}
	if host == "" {
		return "", 0, false
	}
	return host, port, true
}

func (p *loginEgressProxy) rejectProxy(client net.Conn, class string, code int, text string) {
	p.recordReject(class)
	writeProxyReject(client, code, text)
}

func (p *loginEgressProxy) handle(client net.Conn) {
	_ = client.SetDeadline(time.Now().Add(10 * time.Second))
	reader := bufio.NewReader(client)
	req, err := http.ReadRequest(reader)
	if err != nil || req == nil {
		p.recordReject(FailureTargetNotApproved)
		writeProxyReject(client, http.StatusBadRequest, "Bad Request")
		return
	}
	if req.Method != http.MethodConnect {
		// HTTPS targets only accept CONNECT tunnels; HTTP targets accept
		// ordinary absolute-URI proxy requests.
		p.handleHTTPForward(client, req)
		return
	}
	p.handleConnect(client, reader, req)
}

func (p *loginEgressProxy) handleConnect(client net.Conn, reader *bufio.Reader, req *http.Request) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	if p.target.Scheme != SchemeHTTPS {
		p.rejectProxy(client, FailureTargetNotApproved, http.StatusForbidden, "Forbidden")
		return
	}
	rawHost := req.Host
	if rawHost == "" && req.URL != nil {
		rawHost = req.URL.Host
	}
	host, port, ok := parseConnectHostPort(rawHost, 443)
	if !ok || host != p.target.Host || port != p.target.Port {
		p.recordReject(FailureTargetNotApproved)
		writeProxyReject(client, http.StatusForbidden, "Forbidden")
		return
	}
	if isLoopbackTargetHost(p.target.Host) {
		p.recordReject(FailureTargetNotApproved)
		writeProxyReject(client, http.StatusForbidden, "Forbidden")
		return
	}
	addrs, class, resolveErr := resolveMulticaTargetForMode(p.cfg, p.mode, p.target)
	if resolveErr != nil {
		p.recordReject(class)
		code := http.StatusBadGateway
		if class == FailureTargetNotApproved {
			code = http.StatusForbidden
		}
		writeProxyReject(client, code, "Bad Gateway")
		return
	}
	dial := p.cfg.DialProxy
	if dial == nil {
		dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
			d := net.Dialer{Timeout: 5 * time.Second}
			return d.DialContext(ctx, network, addr)
		}
	}
	var upstream net.Conn
	var dialErr error
	for _, addr := range addrs {
		dialAddr := net.JoinHostPort(addr, strconv.Itoa(port))
		ctx, cancel := context.WithTimeout(p.ctx, 5*time.Second)
		upstream, dialErr = dial(ctx, "tcp", dialAddr)
		cancel()
		if dialErr == nil {
			break
		}
	}
	if upstream == nil {
		if dialErr == nil {
			dialErr = errors.New("no resolved address")
		}
		p.recordReject(FailureNetwork)
		writeProxyReject(client, http.StatusBadGateway, "Bad Gateway")
		return
	}
	defer upstream.Close()
	p.markTunnel()
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	_ = client.SetDeadline(time.Time{})
	_ = upstream.SetDeadline(time.Time{})
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(upstream, reader)
		if tcp, ok := upstream.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(client, upstream)
		if tcp, ok := client.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
		done <- struct{}{}
	}()
	<-done
	_ = client.Close()
	_ = upstream.Close()
	<-done
}

// handleHTTPForward forwards one ordinary HTTP proxy request (absolute URI) to
// an approved HTTP target. The target host and port must exactly match the
// configured target, the target is re-resolved and re-validated before dialing
// only resolved addresses, and redirects are returned to the client without
// being followed; any subsequent request to another origin is rejected here.
func (p *loginEgressProxy) handleHTTPForward(client net.Conn, req *http.Request) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	if p.target.Scheme != SchemeHTTP {
		p.rejectProxy(client, FailureTargetNotApproved, http.StatusForbidden, "Forbidden")
		return
	}
	parsed := req.URL
	if parsed == nil || !parsed.IsAbs() || strings.ToLower(parsed.Scheme) != SchemeHTTP ||
		parsed.Opaque != "" || parsed.User != nil || parsed.Host == "" || parsed.Fragment != "" {
		p.rejectProxy(client, FailureTargetNotApproved, http.StatusForbidden, "Forbidden")
		return
	}
	host, port, ok := parseConnectHostPort(parsed.Host, 80)
	if !ok || host != p.target.Host || port != p.target.Port {
		p.rejectProxy(client, FailureTargetNotApproved, http.StatusForbidden, "Forbidden")
		return
	}
	if req.Host != "" {
		headerHost, headerPort, headerOK := parseConnectHostPort(req.Host, 80)
		if !headerOK || headerHost != p.target.Host || headerPort != p.target.Port {
			p.rejectProxy(client, FailureTargetNotApproved, http.StatusForbidden, "Forbidden")
			return
		}
	}
	if isLoopbackTargetHost(p.target.Host) {
		p.rejectProxy(client, FailureTargetNotApproved, http.StatusForbidden, "Forbidden")
		return
	}
	addrs, class, resolveErr := resolveMulticaTargetForMode(p.cfg, p.mode, p.target)
	if resolveErr != nil {
		code := http.StatusBadGateway
		if class == FailureTargetNotApproved {
			code = http.StatusForbidden
		}
		p.rejectProxy(client, class, code, "Bad Gateway")
		return
	}
	dial := p.cfg.DialProxy
	if dial == nil {
		dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
			d := net.Dialer{Timeout: 5 * time.Second}
			return d.DialContext(ctx, network, addr)
		}
	}
	portText := strconv.Itoa(p.target.Port)
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var lastErr error
			for _, addr := range addrs {
				conn, err := dial(ctx, "tcp", net.JoinHostPort(addr, portText))
				if err == nil {
					p.markTunnel()
					return conn, nil
				}
				lastErr = err
			}
			if lastErr == nil {
				lastErr = errors.New("no resolved address")
			}
			return nil, lastErr
		},
		DisableKeepAlives: true,
	}
	defer transport.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(p.ctx, 30*time.Second)
	defer cancel()
	outbound := req.Clone(ctx)
	outbound.RequestURI = ""
	outbound.URL.Scheme = SchemeHTTP
	outbound.Header.Del("Proxy-Authorization")
	outbound.Header.Del("Proxy-Connection")
	outbound.Close = true
	response, err := transport.RoundTrip(outbound)
	if err != nil {
		p.recordReject(FailureNetwork)
		writeProxyReject(client, http.StatusBadGateway, "Bad Gateway")
		return
	}
	defer response.Body.Close()
	response.Close = true
	response.Header.Set("Connection", "close")
	_ = response.Write(client)
}

func (p *loginEgressProxy) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	if p.cancel != nil {
		p.cancel()
	}
	_ = p.listener.Close()
	for conn := range p.conns {
		_ = conn.Close()
	}
	p.mu.Unlock()
	p.wg.Wait()
}

func applyLoginProxyEnvironment(env []string, proxyURL string) []string {
	out := make([]string, 0, len(env)+2)
	for _, entry := range env {
		name := entry
		if idx := strings.IndexByte(entry, '='); idx >= 0 {
			name = entry[:idx]
		}
		upper := strings.ToUpper(name)
		if upper == "NO_PROXY" || strings.HasSuffix(upper, "_PROXY") {
			continue
		}
		out = append(out, entry)
	}
	out = append(out, "HTTP_PROXY="+proxyURL, "HTTPS_PROXY="+proxyURL)
	return out
}
