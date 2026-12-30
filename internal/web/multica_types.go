package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// VerifiedMulticaCLIVersions is the Web login version gate. The image's
// current CLI version is 0.17.1; this list is marked "pending remote
// verification lock" until the real image/CLI login path is verified remotely.
var VerifiedMulticaCLIVersions = []string{"0.17.1"}

// VerifiedMulticaCLIVersionsNote documents the pending remote verification.
const VerifiedMulticaCLIVersionsNote = "待远程验证锁定"

func isVerifiedMulticaCLIVersion(version string) bool {
	for _, candidate := range VerifiedMulticaCLIVersions {
		if version == candidate {
			return true
		}
	}
	return false
}

type VersionGate struct {
	Verified bool   `json:"verified"`
	Version  string `json:"version,omitempty"`
	Path     string `json:"path,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Note     string `json:"note,omitempty"`
	// Status classifies the probe result: missing, timeout, unreadable,
	// unrecognized, unverified or verified.
	Status string `json:"status,omitempty"`
}

// probeMulticaVersion runs only `multica --version` through the configured
// probe command. It never returns raw command output.
func probeMulticaVersion(cfg Config) VersionGate {
	cfg = cfg.withDefaults()
	gate := VersionGate{Note: VerifiedMulticaCLIVersionsNote, Status: "missing"}
	name := strings.TrimSpace(cfg.MulticaCLI)
	if name == "" {
		path, err := cfg.LookPath("multica")
		if err != nil || strings.TrimSpace(path) == "" {
			gate.Reason = "CLI 缺失，无法确认版本。可在宿主执行 runtime-manager install-cli 安装已验证版本到 ~/.local/bin。"
			return gate
		}
		name = path
		gate.Path = path
	} else {
		gate.Path = name
		if !filepath.IsAbs(name) {
			resolved, err := cfg.LookPath(name)
			if err != nil || strings.TrimSpace(resolved) == "" {
				gate.Path = ""
				gate.Reason = "CLI 缺失，无法确认版本。"
				return gate
			}
			gate.Path = resolved
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), cfg.CLIProbeTimeout)
	defer cancel()
	var output []byte
	var runErr error
	func() {
		defer func() {
			if recover() != nil {
				runErr = errors.New("probe panicked")
			}
		}()
		output, runErr = cfg.RunCommand(ctx, name, "--version")
	}()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		gate.Status = "timeout"
		gate.Reason = "CLI 版本检查超时。"
		return gate
	}
	if runErr != nil {
		gate.Status = "unreadable"
		gate.Reason = "CLI 缺失或无法执行。"
		return gate
	}
	version := parseVersion("multica", string(output))
	if version == "" {
		gate.Status = "unrecognized"
		gate.Reason = "CLI 版本无法识别。"
		return gate
	}
	gate.Version = version
	if !isVerifiedMulticaCLIVersion(version) {
		gate.Status = "unverified"
		gate.Reason = "CLI 版本未验证，Web 不提供代登录；旧入口不受影响。可在宿主执行 runtime-manager install-cli --version " + defaultCLIInstallVersion() + " 安装已验证版本到 ~/.local/bin。"
		return gate
	}
	gate.Verified = true
	gate.Status = "verified"
	return gate
}

func targetAllowlisted(target CredentialTarget, entries []string) bool {
	for _, entry := range entries {
		parsed, err := ParseCredentialTarget(entry)
		if err == nil && parsed == target {
			return true
		}
	}
	return false
}

func isPrivateOrLocalHost(host string, resolver func(string) ([]string, error)) bool {
	lower := strings.ToLower(strings.TrimSpace(host))
	if lower == "" {
		return true
	}
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") ||
		strings.HasSuffix(lower, ".local") || strings.HasSuffix(lower, ".internal") ||
		strings.HasSuffix(lower, ".home.arpa") {
		return true
	}
	if ip := net.ParseIP(lower); ip != nil {
		return isNonPublicIP(ip)
	}
	if resolver != nil {
		if values, err := resolver(lower); err == nil {
			for _, raw := range values {
				if ip := net.ParseIP(raw); ip != nil && isNonPublicIP(ip) {
					return true
				}
			}
		}
	}
	return false
}

func isLoopbackTargetHost(host string) bool {
	lower := strings.ToLower(strings.TrimSpace(host))
	if lower == "localhost" {
		return true
	}
	if ip := net.ParseIP(lower); ip != nil {
		return isLoopbackIP(ip)
	}
	return false
}

func isLoopbackIP(ip net.IP) bool {
	return ip != nil && (ip.IsLoopback() || ip.IsUnspecified())
}

func isNonPublicIP(ip net.IP) bool {
	if v4 := ip.To4(); v4 != nil {
		if v4.IsLoopback() || v4.IsPrivate() || v4.IsLinkLocalUnicast() || v4.IsLinkLocalMulticast() ||
			v4.IsUnspecified() || v4.IsMulticast() {
			return true
		}
		// Carrier-grade NAT / shared address space (100.64.0.0/10).
		if v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
			return true
		}
		// TEST-NET and reserved ranges are not public service targets.
		if v4[0] == 0 || v4[0] == 127 || v4[0] >= 224 {
			return true
		}
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast()
}

func defaultResolveHost(host string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		out = append(out, addr.IP.String())
	}
	return out, nil
}

// loopbackTargetRejectedMessage is the rejection copy for literal loopback and
// unspecified target hosts used by connection save and preview validation.
const loopbackTargetRejectedMessage = "回环或未指定地址（127.0.0.1、::1、0.0.0.0、::、localhost）无法由 Web 登录出口代理约束，已拒绝；请部署者改用可经代理访问的地址。"

// httpTargetAllowlistRequiredMessage is the rejection copy when an explicitly
// plaintext HTTP target is not listed verbatim in MULTICA_WEB_ALLOWED_TARGETS.
// HTTP targets are refused even for public addresses because PATs and Magpie
// keys would be transmitted without TLS.
const httpTargetAllowlistRequiredMessage = "HTTP 明文目标（即使解析到公网地址）会明文传输 PAT 或 Magpie 密钥，必须由部署者在 MULTICA_WEB_ALLOWED_TARGETS 中逐字列出后才可使用。"

// validateCredentialTargetForMode applies the shared target policy to a parsed
// canonical target. Loopback or unspecified hosts are always rejected (even
// when allowlisted or inherited). In takeover mode HTTP targets must be
// explicitly allowlisted even when public, and non-public targets must be
// allowlisted. An inherited deployer-configured target is pre-approved but
// still must be a non-loopback, non-unspecified address.
func validateCredentialTargetForMode(cfg Config, mode string, target CredentialTarget) error {
	cfg = cfg.withDefaults()
	if isLoopbackTargetHost(target.Host) {
		return errors.New(loopbackTargetRejectedMessage)
	}
	if mode != ConnectionModeInherited && target.Scheme == "http" && !targetAllowlisted(target, cfg.AllowedTargets) {
		return errors.New(httpTargetAllowlistRequiredMessage)
	}
	if mode == ConnectionModeInherited {
		return nil
	}
	resolver := cfg.ResolveHostIP
	if resolver == nil {
		resolver = defaultResolveHost
	}
	if isPrivateOrLocalHost(target.Host, resolver) && !targetAllowlisted(target, cfg.AllowedTargets) {
		return errors.New("目标不受信任：默认只允许公网 HTTPS 地址；如确需此目标，请部署者在核准名单中逐字列出。")
	}
	return nil
}

// validateCredentialTargetLocally applies the shared target policy without
// DNS: loopback/unspecified hosts are always rejected, takeover HTTP targets
// require explicit allowlisting, and takeover targets reject local suffixes
// and non-public IP literals unless allowlisted.
func validateCredentialTargetLocally(cfg Config, mode string, target CredentialTarget) error {
	cfg = cfg.withDefaults()
	if err := target.Validate(); err != nil {
		return err
	}
	if isLoopbackTargetHost(target.Host) {
		return errors.New(loopbackTargetRejectedMessage)
	}
	if mode != ConnectionModeInherited && target.Scheme == "http" && !targetAllowlisted(target, cfg.AllowedTargets) {
		return errors.New(httpTargetAllowlistRequiredMessage)
	}
	if mode == ConnectionModeTakeover && isPrivateOrLocalHost(target.Host, nil) && !targetAllowlisted(target, cfg.AllowedTargets) {
		return errors.New("目标不受信任：默认只允许公网 HTTPS 地址；如确需此目标，请部署者在核准名单中逐字列出。")
	}
	return nil
}

// ValidateMulticaTarget applies the HTTP/HTTPS credential-target parser plus
// the shared target allowlist policy.
func ValidateMulticaTarget(cfg Config, raw string) (CredentialTarget, error) {
	target, err := ParseCredentialTarget(raw)
	if err != nil {
		switch {
		case strings.Contains(err.Error(), "scheme"):
			return CredentialTarget{}, errors.New("只接受 HTTP 或 HTTPS 服务根地址。")
		case strings.Contains(err.Error(), "empty"):
			return CredentialTarget{}, errors.New("请填写服务根地址。")
		case strings.Contains(err.Error(), "userinfo"), strings.Contains(err.Error(), "components"):
			return CredentialTarget{}, errors.New("地址不能包含用户信息、查询参数或片段。")
		case strings.Contains(err.Error(), "dot"), strings.Contains(err.Error(), "empty segment"), strings.Contains(err.Error(), "percent"):
			return CredentialTarget{}, errors.New("地址路径不规范，请填写服务根地址。")
		default:
			return CredentialTarget{}, errors.New("服务根地址无效。")
		}
	}
	if err := validateCredentialTargetForMode(cfg, ConnectionModeTakeover, target); err != nil {
		return CredentialTarget{}, err
	}
	return target, nil
}

// Failure classes are the only externally visible classifications.
const (
	FailureCredentialRejected = "凭据被拒"
	FailureForbidden          = "无权限"
	FailureServerError        = "服务端错误"
	FailureNetwork            = "网络不可达或证书错误"
	FailureCLI                = "CLI 缺失或版本未验证"
	FailureTimeout            = "超时"
	FailureUnknown            = "未识别"
	FailureWriteVerification  = "写入核对未通过"
	FailureTargetNotApproved  = "目标未获核准"
)

type FailureInfo struct {
	Class    string `json:"class"`
	Reason   string `json:"reason"`
	NextStep string `json:"next_step"`
	// rollbackFailed marks a login failure where the real profile could not
	// be restored and the controller entered manual recovery. It is internal
	// only and never serialized.
	rollbackFailed bool
	// manualRecovery marks a login failure that entered manual recovery for a
	// reason other than rollback failure, such as an undeletable
	// profile.recovery record. It is internal only and never serialized.
	manualRecovery bool
}

func failureForClass(class string) FailureInfo {
	switch class {
	case FailureCredentialRejected:
		return FailureInfo{Class: class, Reason: "服务拒绝了这组凭据。", NextStep: "请核对并更换 PAT 后重试。"}
	case FailureForbidden:
		return FailureInfo{Class: class, Reason: "当前账号没有执行此操作的权限。", NextStep: "请检查账号授权或工作区访问权限。"}
	case FailureServerError:
		return FailureInfo{Class: class, Reason: "目标服务返回了服务端错误或无效响应。", NextStep: "请稍后重试。"}
	case FailureNetwork:
		return FailureInfo{Class: class, Reason: "无法连接目标服务，或证书校验失败。", NextStep: "请核对服务根地址、网络与证书后重试。"}
	case FailureCLI:
		return FailureInfo{Class: class, Reason: "Multica CLI 缺失或版本未通过验证。", NextStep: "请检查容器内的 Multica CLI 版本后重试。"}
	case FailureTimeout:
		return FailureInfo{Class: class, Reason: "操作超时。", NextStep: "请稍后重试。"}
	case FailureWriteVerification:
		return FailureInfo{Class: class, Reason: "登录写回的 profile 未通过本地核对，未提交。", NextStep: "请检查 CLI 版本或 profile 内容后重试。"}
	case FailureTargetNotApproved:
		return FailureInfo{Class: class, Reason: "目标未经核准或连接到了非核准地址，已拒绝。", NextStep: "请核对目标地址或部署者核准名单后重试。"}
	default:
		return FailureInfo{Class: FailureUnknown, Reason: "命令未成功完成，原因无法识别。", NextStep: "请查看服务状态后重试。"}
	}
}

func lowerASCII(s string) string { return strings.ToLower(s) }

var (
	// The CLI's raw debug output may contain response bodies; only these two
	// markers are extracted and everything else is discarded in memory.
	debugHTTPStatusPattern  = regexp.MustCompile(`(?m)\[debug\]\s+http:\s+\S+\s+\S+\s+status=([0-9]{3})\b`)
	debugNetworkKindPattern = regexp.MustCompile(`(?m)\[debug\]\s+network:.*\bkind=(network_tls|network_refused|network_offline)\b`)
)

func cliExitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	text := err.Error()
	if idx := strings.LastIndex(text, "exit status "); idx >= 0 {
		rest := strings.TrimSpace(text[idx+len("exit status "):])
		fields := strings.Fields(rest)
		if len(fields) > 0 {
			if code, convErr := strconv.Atoi(fields[0]); convErr == nil {
				return code
			}
		}
	}
	return -1
}

type cliFailureKind int

const (
	cliFailureLogin cliFailureKind = iota
	cliFailureQuery
)

// goJSONDecodeFailure reports whether lowercased CLI stderr contains a Go
// encoding/json decode error raised while parsing a command response. Only
// CLI diagnostic lines are inspected; HTTP debug lines and response-body text
// after body= are ignored.
func goJSONDecodeFailure(text string) bool {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "[debug] http:") {
			continue
		}
		if body := strings.Index(line, "body="); body >= 0 {
			line = line[:body]
		}
		if goJSONDecodeFailureLine(line) {
			return true
		}
	}
	return false
}

var cliDecodeDiagnosticCommands = []string{
	"list workspaces",
	"workspace list",
	"workspace switch",
	"switch workspace",
	"me",
	"login",
	"daemon start",
	"daemon status",
	"daemon stop",
	"version",
}

// goJSONDecodeFailureLine recognizes one lowercased CLI decode diagnostic line:
// an optional [debug] prefix and a known command-name prefix must directly
// precede the Go JSON error, so response-body text and HTTP debug lines do not
// match.
func goJSONDecodeFailureLine(text string) bool {
	trimmed := strings.TrimSpace(text)
	if strings.HasPrefix(trimmed, "[debug] ") {
		trimmed = strings.TrimPrefix(trimmed, "[debug] ")
	}
	diagnostic := ""
	for _, command := range cliDecodeDiagnosticCommands {
		prefix := command + ":"
		if strings.HasPrefix(trimmed, prefix) {
			diagnostic = strings.TrimSpace(trimmed[len(prefix):])
			break
		}
	}
	if diagnostic == "" {
		return false
	}
	if strings.HasPrefix(diagnostic, "json: cannot unmarshal ") ||
		strings.HasPrefix(diagnostic, "unexpected end of json input") {
		return true
	}
	if strings.HasPrefix(diagnostic, "invalid character ") {
		for _, phrase := range []string{
			"looking for beginning of",
			"after top-level value",
			"after object key",
			"after array element",
			"in string literal",
			"in numeric literal",
			"in string escape code",
			"in object key",
		} {
			if strings.Contains(diagnostic, phrase) {
				return true
			}
		}
	}
	return false
}

// networkTextFailure matches the measured CLI exit-2 TLS/connection sentences.
func networkTextFailure(text string) (FailureInfo, bool) {
	switch {
	case strings.Contains(text, "could not establish a secure connection") ||
		strings.Contains(text, "tls/certificate error"):
		return failureForClass(FailureNetwork), true
	case strings.Contains(text, "could not connect to the multica server") ||
		strings.Contains(text, "could not reach the multica server"):
		return failureForClass(FailureNetwork), true
	}
	return FailureInfo{}, false
}

// classifyCLIError maps a login command error and its raw in-memory output to
// a fixed local failure classification. It extracts only the CLI debug markers
// and a few fixed local sentences; raw output (which can contain server
// response bodies) is never returned, logged or persisted. Login keeps the
// measured exit-1 fallback to 服务端错误.
func classifyCLIError(err error, stderr []byte, ctxErr error, cliUnavailable bool) FailureInfo {
	return classifyCLIErrorFor(err, stderr, ctxErr, cliUnavailable, cliFailureLogin)
}

// classifyCLIQueryError classifies workspace and daemon query commands. For
// these commands a markerless exit 1 is a local/unknown incomplete result
// rather than evidence of a server error, except when stderr is a Go JSON
// decode failure of the server response (服务端错误); the fixed "No server
// configured" sentence gets a dedicated configuration hint.
func classifyCLIQueryError(err error, stderr []byte, ctxErr error, cliUnavailable bool) FailureInfo {
	return classifyCLIErrorFor(err, stderr, ctxErr, cliUnavailable, cliFailureQuery)
}

func classifyCLIErrorFor(err error, stderr []byte, ctxErr error, cliUnavailable bool, kind cliFailureKind) FailureInfo {
	if errors.Is(ctxErr, context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return failureForClass(FailureTimeout)
	}
	if cliUnavailable {
		return failureForClass(FailureCLI)
	}
	if err == nil {
		return failureForClass(FailureUnknown)
	}
	lastNon2xx := 0
	has2xx := false
	hasNon2xx := false
	for _, match := range debugHTTPStatusPattern.FindAllSubmatch(stderr, -1) {
		if len(match) != 2 {
			continue
		}
		status, convErr := strconv.Atoi(string(match[1]))
		if convErr != nil {
			continue
		}
		if status >= 200 && status <= 299 {
			has2xx = true
			continue
		}
		hasNon2xx = true
		lastNon2xx = status
	}
	if lastNon2xx != 0 {
		switch {
		case lastNon2xx == 401:
			return failureForClass(FailureCredentialRejected)
		case lastNon2xx == 403:
			return failureForClass(FailureForbidden)
		case lastNon2xx >= 500 && lastNon2xx <= 599:
			return failureForClass(FailureServerError)
		}
	}
	if debugNetworkKindPattern.Match(stderr) {
		return failureForClass(FailureNetwork)
	}
	text := lowerASCII(string(stderr))
	if lastNon2xx >= 400 && lastNon2xx <= 499 {
		// 401 and 403 returned above. Any other 4xx (for example 429) is an
		// explicit server response error for both login and query commands.
		// This check sits after the network marker so a later network marker
		// still wins; 3xx markers are deliberately not handled here. The
		// measured exit-2 TLS/connection sentences also keep their network
		// classification.
		if cliExitCode(err) == 2 {
			if info, ok := networkTextFailure(text); ok {
				return info
			}
		}
		return failureForClass(FailureServerError)
	}
	if has2xx && !hasNon2xx {
		// The CLI only reports an error after a 2xx response when the response
		// body could not be parsed as JSON. An unrecognized non-2xx marker
		// (for example 3xx) disables this fallback so network markers and the
		// exit code still decide the classification.
		return failureForClass(FailureServerError)
	}
	switch {
	case strings.Contains(text, "not authenticated: run 'multica login' first"):
		return failureForClass(FailureCredentialRejected)
	}
	switch cliExitCode(err) {
	case 3:
		return failureForClass(FailureCredentialRejected)
	case 1:
		if kind == cliFailureQuery {
			if strings.Contains(text, "no server configured") {
				return FailureInfo{
					Class:    FailureUnknown,
					Reason:   "CLI 未配置服务地址。",
					NextStep: "请检查服务地址与 profile 配置。",
				}
			}
			if goJSONDecodeFailure(text) {
				return failureForClass(FailureServerError)
			}
			info := failureForClass(FailureUnknown)
			info.Reason = "命令未完成，未获得可识别的服务端响应。"
			return info
		}
		return failureForClass(FailureServerError)
	case 2:
		if info, ok := networkTextFailure(text); ok {
			return info
		}
	}
	if strings.Contains(text, "executable file not found") || strings.Contains(text, "no such file or directory") {
		return failureForClass(FailureCLI)
	}
	return failureForClass(FailureUnknown)
}

// ProfileConfig is the minimal real-profile view. The token is only used in
// memory for comparisons and never serialized to pages/state/logs.
type ProfileConfig struct {
	Path       string
	Exists     bool
	Token      string
	ServerURL  string
	Workspace  string
	Raw        map[string]json.RawMessage
	Mode       os.FileMode
	RawBytes   []byte
	OtherValid bool
}

func profileConfigPath(home, profile string) (string, error) {
	if !validRuntimeProfile(profile) {
		return "", errors.New("profile name invalid")
	}
	return filepath.Join(home, ".multica", "profiles", profile, "config.json"), nil
}

func readProfileConfig(home, profile string) (ProfileConfig, error) {
	path, err := profileConfigPath(home, profile)
	if err != nil {
		return ProfileConfig{}, err
	}
	result := ProfileConfig{Path: path, Mode: 0o600}
	info, lstatErr := os.Lstat(path)
	if lstatErr != nil {
		if errors.Is(lstatErr, os.ErrNotExist) {
			return result, nil
		}
		return result, lstatErr
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return result, errors.New("profile config is not a regular file")
	}
	raw, readErr := readLimitedFile(path, maximumStateBytes)
	if readErr != nil {
		return result, readErr
	}
	result.Exists = true
	result.Mode = info.Mode().Perm()
	result.RawBytes = raw
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	var fields map[string]json.RawMessage
	if err := decoder.Decode(&fields); err != nil {
		return result, errors.New("profile config is invalid")
	}
	result.Raw = fields
	result.OtherValid = true
	var token, serverURL, workspace string
	if rawToken, ok := fields["token"]; ok {
		_ = json.Unmarshal(rawToken, &token)
	}
	if rawURL, ok := fields["server_url"]; ok {
		_ = json.Unmarshal(rawURL, &serverURL)
	}
	if rawWS, ok := fields["workspace_id"]; ok {
		_ = json.Unmarshal(rawWS, &workspace)
	}
	result.Token = token
	result.ServerURL = serverURL
	result.Workspace = workspace
	return result, nil
}

func (p ProfileConfig) HasLogin() bool {
	return p.Exists && strings.TrimSpace(p.Token) != ""
}

// ExternalSources reports configured state only; values are never returned.
type ExternalSources struct {
	ProfileLogin      bool `json:"profile_login"`
	EnvToken          bool `json:"env_token"`
	SecretFile        bool `json:"secret_file"`
	ProfileConfigured bool `json:"profile_configured"`
}

func readSecretToken(path string) (string, bool) {
	if path == "" {
		return "", false
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", false
	}
	raw, err := readLimitedFile(path, 64*1024)
	if err != nil {
		return "", false
	}
	value := strings.TrimSpace(string(raw))
	if value == "" {
		return "", false
	}
	return value, true
}

func collectExternalSources(cfg Config, profileCfg ProfileConfig) ExternalSources {
	cfg = cfg.withDefaults()
	envToken := strings.TrimSpace(cfg.Env("MULTICA_TOKEN"))
	_, secretOK := readSecretToken(cfg.PATSecretFile)
	return ExternalSources{
		ProfileLogin:      profileCfg.HasLogin(),
		EnvToken:          envToken != "",
		SecretFile:        secretOK,
		ProfileConfigured: profileCfg.Exists,
	}
}

// inheritedToken resolves the inherited login token in the old entrypoint
// order: existing profile login, MULTICA_TOKEN, then the mounted secret file.
// The source label is safe to display; the token must not leave memory.
func inheritedToken(cfg Config, profileCfg ProfileConfig) (token, source string, ok bool) {
	if profileCfg.HasLogin() {
		return profileCfg.Token, "profile", true
	}
	if value := strings.TrimSpace(cfg.Env("MULTICA_TOKEN")); value != "" {
		return value, "env", true
	}
	if value, present := readSecretToken(cfg.PATSecretFile); present {
		return value, "secret_file", true
	}
	return "", "", false
}

// ValidateInheritedServerURL accepts the deployer-configured
// MULTICA_SERVER_URL as approved without requiring the Web allowlist, while
// still requiring a valid HTTP or HTTPS root and rejecting loopback or
// unspecified literals because the login egress proxy cannot constrain those
// destinations.
func ValidateInheritedServerURL(raw string) (CredentialTarget, error) {
	target, err := ParseCredentialTarget(raw)
	if err != nil {
		return CredentialTarget{}, errors.New("MULTICA_SERVER_URL 必须是有效的 HTTP 或 HTTPS 根地址。")
	}
	if isLoopbackTargetHost(target.Host) {
		return CredentialTarget{}, errors.New("MULTICA_SERVER_URL 不能使用回环或未指定地址。")
	}
	return target, nil
}

// resolveMulticaTarget resolves and validates the canonical target for a
// takeover login attempt. Resolution failure is classified as 网络不可达; a
// private / loopback / link-local result that is not verbatim allowlisted is
// 目标未获核准. Allowlisted targets still must resolve before dialing.
func resolveMulticaTarget(cfg Config, target CredentialTarget) ([]string, string, error) {
	return resolveMulticaTargetForMode(cfg, ConnectionModeTakeover, target)
}

// resolveMulticaTargetForMode applies the mode-specific target policy. In
// inherited mode the deployer-configured MULTICA_SERVER_URL is pre-approved
// (no Web allowlist needed), but loopback or unspecified literals and
// resolution results are still rejected because the egress proxy cannot
// constrain them.
func resolveMulticaTargetForMode(cfg Config, mode string, target CredentialTarget) ([]string, string, error) {
	cfg = cfg.withDefaults()
	if isLoopbackTargetHost(target.Host) {
		return nil, FailureTargetNotApproved, errors.New("loopback targets cannot be constrained by the login egress proxy")
	}
	inheritedApproved := mode == ConnectionModeInherited
	allowlisted := targetAllowlisted(target, cfg.AllowedTargets)
	if !inheritedApproved && target.Scheme == "http" && !allowlisted {
		return nil, FailureTargetNotApproved, errors.New(httpTargetAllowlistRequiredMessage)
	}
	if ip := net.ParseIP(target.Host); ip != nil {
		if isNonPublicIP(ip) && !inheritedApproved && !allowlisted {
			return nil, FailureTargetNotApproved, errors.New("target is not public and not allowlisted")
		}
		return []string{ip.String()}, "", nil
	}
	resolver := cfg.ResolveHostIP
	if resolver == nil {
		resolver = defaultResolveHost
	}
	addrs, err := resolver(target.Host)
	if err != nil || len(addrs) == 0 {
		return nil, FailureNetwork, errors.New("target resolution failed")
	}
	for _, raw := range addrs {
		ip := net.ParseIP(raw)
		if ip == nil {
			continue
		}
		if isLoopbackIP(ip) {
			return nil, FailureTargetNotApproved, errors.New("target resolved to a loopback address")
		}
		if isNonPublicIP(ip) && !inheritedApproved && !allowlisted {
			return nil, FailureTargetNotApproved, errors.New("target resolved to a non-public address")
		}
	}
	return addrs, "", nil
}

// checkTargetBeforeLogin re-resolves the target immediately before starting
// the login CLI. Resolution failure is rejected locally so the PAT is never
// handed to a CLI that cannot prove where it connects; loopback or unspecified
// literals and resolution results are rejected as 目标未获核准 in both modes,
// and in takeover mode a private result that is not allowlisted is also
// rejected as 目标未获核准.
func checkTargetBeforeLogin(cfg Config, mode string, target CredentialTarget) *FailureInfo {
	_, class, err := resolveMulticaTargetForMode(cfg, mode, target)
	if err == nil {
		return nil
	}
	info := failureForClass(class)
	if class == FailureNetwork {
		info.Reason = "目标域名无法解析，已在启动 CLI 前拒绝。"
		info.NextStep = "请核对服务根地址、DNS 与网络后重试。"
	} else if class == FailureTargetNotApproved {
		if err != nil && err.Error() == httpTargetAllowlistRequiredMessage {
			info.Reason = httpTargetAllowlistRequiredMessage
			info.NextStep = "请部署者在 MULTICA_WEB_ALLOWED_TARGETS 中逐字列出该 HTTP 根地址后重试。"
		} else if mode == ConnectionModeInherited {
			info.Reason = "继承配置的目标是回环或未指定地址，无法由登录出口代理约束，已在启动 CLI 前拒绝。"
		} else {
			info.Reason = "目标解析到非公网地址且不在核准名单中，已在启动 CLI 前拒绝。"
		}
	}
	return &info
}

func normalizePAT(raw string) (string, error) {
	value := strings.TrimRight(raw, "\r\n")
	if value == "" {
		return "", errors.New("PAT 不能为空。")
	}
	if len(value) > 4096 {
		return "", errors.New("PAT 过长。")
	}
	if strings.ContainsAny(value, "\r\n\x00") {
		return "", errors.New("PAT 含非法字符。")
	}
	return value, nil
}

func tokenMatches(a, b string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	return secureEqual(a, b)
}

func sourceLabel(source string) string {
	return sourceLabelFor(Config{}, source)
}

func sourceLabelFor(cfg Config, source string) string {
	switch source {
	case "profile":
		return "profile 已有登录"
	case "env":
		return "MULTICA_TOKEN"
	case "secret_file":
		if strings.TrimSpace(cfg.PATSecretFile) != "" {
			return cfg.PATSecretFile
		}
		return RuntimePATSecretPath
	case "web":
		if cfg.NativeMode {
			return "Web 管理"
		}
		return "Web 管理 · 重建后保留"
	default:
		return "无"
	}
}

func webManagedSourceLabel(native bool) string {
	if native {
		return "Web 管理"
	}
	return "Web 管理 · 重建后保留"
}

func maskStatus(configured bool) string {
	if configured {
		return "已配置"
	}
	return "未配置"
}

func appendUniqueEnv(env []string, key, value string, remove map[string]bool) []string {
	out := make([]string, 0, len(env)+1)
	prefix := key + "="
	for _, entry := range env {
		name := entry
		if idx := strings.IndexByte(entry, '='); idx >= 0 {
			name = entry[:idx]
		}
		if remove[name] || name == key {
			continue
		}
		out = append(out, entry)
	}
	for name := range remove {
		_ = name
	}
	return append(out, prefix+value)
}

func filterEnvironment(env []string, remove map[string]bool) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		name := entry
		if idx := strings.IndexByte(entry, '='); idx >= 0 {
			name = entry[:idx]
		}
		if remove[name] {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func envHas(env []string, key string) bool {
	prefix := key + "="
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			return true
		}
	}
	return false
}

func fmtFailureSummary(info FailureInfo) string {
	return fmt.Sprintf("%s：%s %s", info.Class, info.Reason, info.NextStep)
}
