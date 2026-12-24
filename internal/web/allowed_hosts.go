package web

import (
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net"
	"strings"
)

// allowedHostEntry is one explicitly configured admin Host value, normalized
// for Host-header matching and certificate SAN generation. ip is non-nil for
// IP literals and nil for DNS names.
type allowedHostEntry struct {
	name string
	ip   net.IP
}

// allowedHostSet is the parsed, deduplicated form of MULTICA_WEB_ALLOWED_HOSTS.
type allowedHostSet struct {
	entries []allowedHostEntry
	names   map[string]struct{}
}

func parseAllowedHosts(raw []string) (allowedHostSet, error) {
	set := allowedHostSet{names: make(map[string]struct{})}
	for _, value := range raw {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		entry, err := parseAllowedHostEntry(trimmed)
		if err != nil {
			return allowedHostSet{}, err
		}
		if _, exists := set.names[entry.name]; exists {
			continue
		}
		set.names[entry.name] = struct{}{}
		set.entries = append(set.entries, entry)
	}
	return set, nil
}

func parseAllowedHostEntry(raw string) (allowedHostEntry, error) {
	if strings.Contains(raw, "://") || strings.ContainsAny(raw, "/\\?#@") {
		return allowedHostEntry{}, fmt.Errorf("MULTICA_WEB_ALLOWED_HOSTS entry %q must be an IP address or hostname without scheme or path", raw)
	}
	host := raw
	switch {
	case strings.HasPrefix(raw, "["):
		end := strings.Index(raw, "]")
		if end < 0 {
			return allowedHostEntry{}, fmt.Errorf("MULTICA_WEB_ALLOWED_HOSTS entry %q is not a valid bracketed IPv6 address", raw)
		}
		host = raw[1:end]
		if rest := raw[end+1:]; rest != "" {
			if !strings.HasPrefix(rest, ":") || !validPort(rest[1:]) {
				return allowedHostEntry{}, fmt.Errorf("MULTICA_WEB_ALLOWED_HOSTS entry %q has an invalid port", raw)
			}
		}
		if ip := net.ParseIP(host); ip == nil || ip.To4() != nil {
			return allowedHostEntry{}, fmt.Errorf("MULTICA_WEB_ALLOWED_HOSTS entry %q must be an IP address or hostname", raw)
		}
	case net.ParseIP(raw) != nil:
		// A bare IP literal (IPv4 or IPv6) has no trailing port.
	case strings.Count(raw, ":") == 1:
		var port string
		host, port, _ = strings.Cut(raw, ":")
		if !validPort(port) {
			return allowedHostEntry{}, fmt.Errorf("MULTICA_WEB_ALLOWED_HOSTS entry %q has an invalid port", raw)
		}
	case strings.Contains(raw, ":"):
		return allowedHostEntry{}, fmt.Errorf("MULTICA_WEB_ALLOWED_HOSTS entry %q must be an IP address or hostname", raw)
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return allowedHostEntry{}, fmt.Errorf("MULTICA_WEB_ALLOWED_HOSTS entry %q is empty", raw)
	}
	host = strings.TrimSuffix(host, ".")
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsUnspecified() {
			return allowedHostEntry{}, fmt.Errorf("MULTICA_WEB_ALLOWED_HOSTS entry %q must not be an unspecified address", raw)
		}
		if v4 := ip.To4(); v4 != nil {
			ip = append(net.IP(nil), v4...)
		}
		return allowedHostEntry{name: ip.String(), ip: ip}, nil
	}
	host = strings.ToLower(host)
	if !validAllowedHostname(host) {
		return allowedHostEntry{}, fmt.Errorf("MULTICA_WEB_ALLOWED_HOSTS entry %q must be an IP address or valid hostname", raw)
	}
	return allowedHostEntry{name: host}, nil
}

func validAllowedHostname(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for index := 0; index < len(label); index++ {
			c := label[index]
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

// parseHostHeader removes an optional port and returns the canonical host name
// plus its parsed IP (nil for DNS names). Bracketed IPv6 is accepted; bare
// IPv6 and bracket-wrapped IPv4 are rejected, matching HTTP Host syntax.
func parseHostHeader(hostHeader string) (string, net.IP, bool) {
	if hostHeader == "" || strings.ContainsAny(hostHeader, " \t\r\n/@\\") {
		return "", nil, false
	}
	if strings.HasPrefix(hostHeader, "[") {
		end := strings.Index(hostHeader, "]")
		if end < 0 {
			return "", nil, false
		}
		text := hostHeader[1:end]
		if rest := hostHeader[end+1:]; rest != "" {
			if !strings.HasPrefix(rest, ":") || !validPort(rest[1:]) {
				return "", nil, false
			}
		}
		ip := net.ParseIP(text)
		if ip == nil || ip.To4() != nil {
			return "", nil, false
		}
		return ip.String(), ip, true
	}
	host := hostHeader
	if strings.Count(host, ":") > 1 {
		return "", nil, false
	}
	if index := strings.Index(host, ":"); index >= 0 {
		if !validPort(host[index+1:]) {
			return "", nil, false
		}
		host = host[:index]
	}
	if host == "" || strings.ContainsAny(host, "[]") {
		return "", nil, false
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.To4() == nil {
			return "", nil, false
		}
		return ip.To4().String(), ip.To4(), true
	}
	lower := strings.ToLower(host)
	if !validAllowedHostname(lower) {
		return "", nil, false
	}
	return lower, nil, true
}

func isLoopbackHost(host string, ip net.IP) bool {
	if host == "localhost" {
		return true
	}
	return ip != nil && (ip.Equal(net.ParseIP("127.0.0.1")) || ip.Equal(net.ParseIP("::1")))
}

// allowedHost reports whether hostHeader is one of the fixed loopback names.
// It is retained for callers/tests that only need the default policy.
func allowedHost(hostHeader string) bool {
	host, ip, ok := parseHostHeader(hostHeader)
	if !ok {
		return false
	}
	return isLoopbackHost(host, ip)
}

func (s *Server) allowedHost(hostHeader string) bool {
	host, ip, ok := parseHostHeader(hostHeader)
	if !ok {
		return false
	}
	if isLoopbackHost(host, ip) {
		return true
	}
	_, allowed := s.allowedHosts.names[host]
	return allowed
}

// certificateSANs builds the DNS and IP SAN lists for the admin certificate:
// the fixed loopback names plus explicitly allowed hosts, deduplicated.
func certificateSANs(extraHosts []string) (dnsNames []string, ipAddresses []net.IP, err error) {
	set, err := parseAllowedHosts(extraHosts)
	if err != nil {
		return nil, nil, err
	}
	dnsNames = []string{"localhost"}
	ipAddresses = []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	for _, entry := range set.entries {
		if entry.ip != nil {
			duplicate := false
			for _, existing := range ipAddresses {
				if existing.Equal(entry.ip) {
					duplicate = true
					break
				}
			}
			if !duplicate {
				ipAddresses = append(ipAddresses, append(net.IP(nil), entry.ip...))
			}
			continue
		}
		duplicate := false
		for _, existing := range dnsNames {
			if strings.EqualFold(existing, entry.name) {
				duplicate = true
				break
			}
		}
		if !duplicate {
			dnsNames = append(dnsNames, entry.name)
		}
	}
	return dnsNames, ipAddresses, nil
}

func missingCertificateAllowedHosts(certPEM []byte, allowedHosts []string) ([]string, error) {
	if len(allowedHosts) == 0 {
		return nil, nil
	}
	set, err := parseAllowedHosts(allowedHosts)
	if err != nil {
		return nil, err
	}
	if len(set.entries) == 0 {
		return nil, nil
	}
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("admin certificate is not valid PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("admin certificate cannot be parsed")
	}
	var missing []string
	for _, entry := range set.entries {
		if err := cert.VerifyHostname(entry.name); err != nil {
			missing = append(missing, entry.name)
		}
	}
	return missing, nil
}

func warnUncoveredAllowedHosts(cfg Config, certPEM []byte) {
	if len(cfg.AllowedHosts) == 0 {
		return
	}
	missing, err := missingCertificateAllowedHosts(certPEM, cfg.AllowedHosts)
	if err != nil || len(missing) == 0 {
		return
	}
	fmt.Fprintf(cfg.Stderr, "[web] warning: admin certificate does not cover MULTICA_WEB_ALLOWED_HOSTS entries %s; certificate was not modified; run web-init --rotate-certificate to reissue it, then restart the admin service\n", strings.Join(missing, ", "))
}
