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

// loginEgressProxy is a loopback-only CONNECT proxy that exists only for one
// login subprocess. It accepts CONNECT only for the canonical approved target,
// resolves the target itself, verifies its address policy, and tunnels to the
// resolved address. The child cannot send the PAT to any other host or plain
// HTTP destination through it.
//
// Known residual: the Multica CLI follows redirects with the Authorization
// token on the same host, so this proxy enforces exact host+port equality and
// rejects plaintext HTTP (the CLI's same-host redirects can therefore not be
// followed through the proxy). A redirect to loopback may bypass the proxy
// entirely, but the CLI does not attach the token to loopback targets, and
// loopback targets are rejected before any login starts.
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

func (p *loginEgressProxy) handle(client net.Conn) {
	_ = client.SetDeadline(time.Now().Add(10 * time.Second))
	reader := bufio.NewReader(client)
	req, err := http.ReadRequest(reader)
	if err != nil || req == nil {
		p.recordReject(FailureTargetNotApproved)
		writeProxyReject(client, http.StatusBadRequest, "Bad Request")
		return
	}
	if req.Body != nil {
		_ = req.Body.Close()
	}
	if req.Method != http.MethodConnect {
		// Plain HTTP requests are rejected; only CONNECT tunnels are accepted.
		p.recordReject(FailureTargetNotApproved)
		writeProxyReject(client, http.StatusForbidden, "Forbidden")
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
