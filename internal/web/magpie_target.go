package web

import (
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
)

const (
	magpieKeyField        = "magpie_api_key"
	magpieMeEndpoint      = "/v1/magpie/me"
	magpieModelsEndpoint  = "/v1/models"
	magpieMaxResponseSize = 8 << 20
)

// MagpieTargetError carries a local message and, for pasted /me page links,
// the normalized root address the user should enter instead.
type MagpieTargetError struct {
	Message    string
	Suggestion string
}

func (e *MagpieTargetError) Error() string { return e.Message }

func magpieTargetErr(message string) error {
	return &MagpieTargetError{Message: message}
}

func normalizeMagpiePath(raw string) (string, error) {
	if raw == "" {
		return "/", nil
	}
	if !strings.HasPrefix(raw, "/") {
		return "", errors.New("path must be absolute")
	}
	if strings.ContainsAny(raw, "\\\x00\r\n") || strings.Contains(raw, "%") {
		return "", errors.New("path is ambiguous")
	}
	trimmed := strings.TrimRight(raw, "/")
	if trimmed == "" {
		return "/", nil
	}
	if strings.Contains(trimmed, "//") {
		return "", errors.New("path contains an empty segment")
	}
	for _, segment := range strings.Split(strings.TrimPrefix(trimmed, "/"), "/") {
		if segment == "." || segment == ".." {
			return "", errors.New("path contains a dot segment")
		}
	}
	// The gateway root accepts both the bare root and a trailing /v1. Strip
	// exactly one trailing /v1 while keeping any proxy path prefix.
	if strings.HasSuffix(trimmed, "/v1") {
		trimmed = strings.TrimSuffix(trimmed, "/v1")
		if trimmed == "" {
			trimmed = "/"
		}
	}
	if trimmed == "" {
		trimmed = "/"
	}
	return trimmed, nil
}

func magpieSuggestionFromMePath(rawPath string) (string, bool) {
	trimmed := strings.TrimRight(rawPath, "/")
	if trimmed == "" {
		return "", false
	}
	base := ""
	switch {
	case trimmed == "/me":
		base = ""
	case strings.HasSuffix(trimmed, "/v1/magpie/me"):
		base = strings.TrimSuffix(trimmed, "/v1/magpie/me")
		if base == "" {
			base = "/"
		}
	case strings.HasSuffix(trimmed, "/me"):
		base = strings.TrimSuffix(trimmed, "/me")
		if base == "" {
			base = "/"
		}
	default:
		return "", false
	}
	normalized, err := normalizeMagpiePath(base)
	if err != nil {
		return "", false
	}
	return normalized, true
}

// ParseMagpieTarget normalizes a Magpie service root. It accepts the root,
// trailing slash, one trailing /v1 and /v1/ as the same target while keeping a
// proxy path prefix. Full /me page links are rejected with a suggested root.
func ParseMagpieTarget(raw string) (CredentialTarget, string, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return CredentialTarget{}, "", magpieTargetErr("请填写服务根地址。")
	}
	parsed, err := url.Parse(text)
	if err != nil || parsed.Opaque != "" {
		return CredentialTarget{}, "", magpieTargetErr("服务根地址无效。")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" ||
		strings.ContainsAny(text, "#?") {
		return CredentialTarget{}, "", magpieTargetErr("地址不能包含用户信息、查询参数或片段。")
	}
	if strings.ToLower(parsed.Scheme) != "https" {
		return CredentialTarget{}, "", magpieTargetErr("只接受 HTTPS 服务根地址。")
	}
	if parsed.RawPath != "" || strings.Contains(parsed.EscapedPath(), "%") {
		return CredentialTarget{}, "", magpieTargetErr("地址路径不规范，请填写服务根地址。")
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "" || strings.HasSuffix(parsed.Host, ":") {
		return CredentialTarget{}, "", magpieTargetErr("服务根地址无效。")
	}
	if strings.ContainsAny(parsed.Host, " \t\r\n/@\\[]") && !strings.HasPrefix(parsed.Host, "[") {
		return CredentialTarget{}, "", magpieTargetErr("服务根地址无效。")
	}
	port := 443
	if portText := parsed.Port(); portText != "" {
		value, convErr := strconv.Atoi(portText)
		if convErr != nil || value < 1 || value > 65535 {
			return CredentialTarget{}, "", magpieTargetErr("服务根地址无效。")
		}
		port = value
	}
	if ip := net.ParseIP(host); ip != nil {
		host = ip.String()
	}
	if rawPath := parsed.Path; rawPath != "" {
		if suggestionPath, isMe := magpieSuggestionFromMePath(rawPath); isMe {
			suggestion := CredentialTarget{Scheme: "https", Host: host, Port: port, PathPrefix: suggestionPath}
			if err := suggestion.Validate(); err == nil {
				return CredentialTarget{}, DisplayMagpieTarget(suggestion), &MagpieTargetError{
					Message:    "请改填服务根地址。",
					Suggestion: DisplayMagpieTarget(suggestion),
				}
			}
		}
	}
	prefix, err := normalizeMagpiePath(parsed.Path)
	if err != nil {
		return CredentialTarget{}, "", magpieTargetErr("地址路径不规范，请填写服务根地址。")
	}
	target := CredentialTarget{Scheme: "https", Host: host, Port: port, PathPrefix: prefix}
	if err := target.Validate(); err != nil {
		return CredentialTarget{}, "", magpieTargetErr("服务根地址无效。")
	}
	return target, "", nil
}

// DisplayMagpieTarget renders the canonical target without the default 443
// port or a root trailing slash.
func DisplayMagpieTarget(target CredentialTarget) string {
	host := target.Host
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if target.Port != 443 {
		host = net.JoinHostPort(target.Host, strconv.Itoa(target.Port))
	}
	path := target.PathPrefix
	if path == "/" || path == "" {
		path = ""
	}
	return "https://" + host + path
}

// MagpieEndpointURL builds the request URL under the canonical target path
// prefix.
func MagpieEndpointURL(target CredentialTarget, endpoint string) string {
	prefix := strings.TrimSuffix(target.PathPrefix, "/")
	host := target.Host
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if target.Port != 443 {
		host = net.JoinHostPort(target.Host, strconv.Itoa(target.Port))
	}
	return "https://" + host + prefix + endpoint
}
