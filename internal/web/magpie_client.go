package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	FailureRateLimited      = "请求受限"
	FailureInvalidResponse  = "响应无效"
	FailureResponseTooLarge = "响应过大"
)

func magpieFailure(class, reason, nextStep string) FailureInfo {
	return FailureInfo{Class: class, Reason: reason, NextStep: nextStep}
}

func magpieStatusFailure(status int) FailureInfo {
	switch {
	case status == http.StatusUnauthorized:
		return magpieFailure(FailureCredentialRejected, "网关拒绝了这组密钥，请检查密钥是否正确或已失效。", "请更换为正确的密钥后重新查询。")
	case status == http.StatusForbidden:
		return magpieFailure(FailureForbidden, "网关未向这组密钥开放共享访问。", "请确认密钥是否开通了所需权限，或联系部署者。")
	case status == http.StatusTooManyRequests:
		return magpieFailure(FailureRateLimited, "请求过于频繁或额度受限。", "请稍后重试。")
	case status == http.StatusNotFound:
		return magpieFailure(FailureInvalidResponse, "网关未找到查询路径，可能填写的是页面地址或不是服务根地址。", "请检查并改填 Magpie 服务根地址，不要包含 /me 等页面路径。")
	case status >= 300 && status < 400:
		return magpieFailure(FailureInvalidResponse, "网关返回了重定向，已拒绝跟随。", "请核对服务根地址，确保填写的是 Magpie 服务根地址。")
	case status >= 500 && status <= 599:
		return magpieFailure(FailureServerError, "Magpie 网关返回了服务端错误。", "请稍后重试；若持续出现，请联系部署者检查网关。")
	case status >= 400 && status <= 499:
		return magpieFailure(FailureInvalidResponse, "Magpie 网关拒绝了请求。", "请核对服务根地址和密钥后重试。")
	default:
		return magpieFailure(FailureInvalidResponse, "Magpie 网关返回了无法识别的状态。", "请核对服务根地址后重试。")
	}
}

func magpieHTMLFailure() FailureInfo {
	return magpieFailure(FailureInvalidResponse, "网关返回了网页而不是数据接口。", "请改填 Magpie 服务根地址，不要填写管理页面或其他网页地址。")
}

func magpieMalformedFailure() FailureInfo {
	return magpieFailure(FailureInvalidResponse, "网关返回的数据格式异常，无法识别所需字段。", "请确认该地址是 Magpie 服务根地址，并稍后重试。")
}

func magpieTooLargeFailure() FailureInfo {
	return magpieFailure(FailureResponseTooLarge, "网关响应超过 8 MiB 上限，已停止读取。", "请确认该地址是 Magpie 服务根地址，或联系部署者检查网关响应。")
}

func magpieTimeoutFailure() FailureInfo {
	return magpieFailure(FailureTimeout, "请求 Magpie 网关超时。", "请稍后重试，并确认网络与网关状态。")
}

func magpieCertFailure() FailureInfo {
	return magpieFailure(FailureNetwork, "无法建立安全连接：证书或 TLS 版本不符合要求。", "请确认服务根地址、证书与 TLS 版本；使用私有 CA 时由部署者挂载证书并设置 MULTICA_WEB_MAGPIE_CA_FILE。")
}

func magpieNetworkFailure() FailureInfo {
	return magpieFailure(FailureNetwork, "无法连接 Magpie 网关。", "请核对服务根地址、DNS 与网络后重试。")
}

func isCertOrTLSFailure(err error) bool {
	if err == nil {
		return false
	}
	var unknownAuthority x509.UnknownAuthorityError
	var hostnameErr x509.HostnameError
	var certInvalid x509.CertificateInvalidError
	if errors.As(err, &unknownAuthority) || errors.As(err, &hostnameErr) || errors.As(err, &certInvalid) {
		return true
	}
	var recordErr tls.RecordHeaderError
	if errors.As(err, &recordErr) {
		return true
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "x509:") || strings.Contains(text, "tls:") || strings.Contains(text, "certificate")
}

func magpieFailureFromError(err error, ctxErr error) FailureInfo {
	if errors.Is(ctxErr, context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return magpieTimeoutFailure()
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return magpieTimeoutFailure()
	}
	if isCertOrTLSFailure(err) {
		return magpieCertFailure()
	}
	return magpieNetworkFailure()
}

func magpieRootCAs(cfg Config) (*x509.CertPool, *FailureInfo) {
	if cfg.MagpieCAFile == "" {
		return cfg.MagpieRootCAs, nil
	}
	readFile := cfg.ReadFile
	if readFile == nil {
		readFile = os.ReadFile
	}
	raw, err := readFile(cfg.MagpieCAFile)
	if err != nil {
		f := magpieFailure(FailureNetwork, "无法读取配置的私有 CA 文件。", "请部署者检查 MULTICA_WEB_MAGPIE_CA_FILE 指向的挂载文件。")
		return nil, &f
	}
	// Start from the trusted system roots (or an injected root pool in
	// tests) and append the configured private CA(s). Trusting only the file
	// would break public gateways as soon as a private CA is configured.
	var pool *x509.CertPool
	if cfg.MagpieRootCAs != nil {
		pool = cfg.MagpieRootCAs.Clone()
	} else {
		systemRoots := cfg.MagpieSystemRootCAs
		if systemRoots == nil {
			systemRoots = x509.SystemCertPool
		}
		if system, err := systemRoots(); err == nil && system != nil {
			pool = system.Clone()
		} else {
			pool = x509.NewCertPool()
		}
	}
	if !pool.AppendCertsFromPEM(raw) {
		f := magpieFailure(FailureNetwork, "配置的私有 CA 文件不含有效 PEM 证书。", "请部署者检查 MULTICA_WEB_MAGPIE_CA_FILE 指向的证书内容。")
		return nil, &f
	}
	return pool, nil
}

// newMagpieStrictHTTPClient builds the Magpie transport used by the page's
// key query and model refresh requests: it dials only the pre-resolved
// validated IPs, never uses environment proxies, never follows redirects, and
// enforces the bounded timeout. HTTPS targets verify TLS >= 1.2 with the target
// hostname and optional private CA; HTTP targets use plain HTTP without TLS or
// private CA loading. Inherited startup auto-render does not use this
// transport; it keeps the render package's default HTTP client.
func newMagpieStrictHTTPClient(cfg Config, target CredentialTarget, addrs []string, timeout time.Duration, rootCAs *x509.CertPool) *http.Client {
	cfg = cfg.withDefaults()
	if timeout <= 0 {
		timeout = DefaultMagpieTimeout
	}
	dial := cfg.DialProxy
	if dial == nil {
		dialer := &net.Dialer{Timeout: 5 * time.Second}
		dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		}
	}
	port := strconv.Itoa(target.Port)
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var lastErr error
			for _, addr := range addrs {
				conn, err := dial(ctx, "tcp", net.JoinHostPort(addr, port))
				if err == nil {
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
	if target.Scheme != SchemeHTTP {
		transport.TLSClientConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
			ServerName: target.Host,
			RootCAs:    rootCAs,
		}
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// fetchMagpieRaw performs one read-only Magpie gateway request and returns the
// validated JSON body bytes. It re-resolves and validates the target for every
// request, dials only the validated IPs, never uses environment proxies, never
// follows redirects, verifies TLS >= 1.2 for HTTPS targets (HTTP targets use
// plain HTTP), enforces the configured timeout and the 8 MiB response cap, and
// only accepts an HTTP 200 non-HTML response. Raw status bodies and gateway
// messages never leave this function.
func fetchMagpieRaw(cfg Config, mode string, target CredentialTarget, key string, endpoint string) ([]byte, *FailureInfo) {
	body, _, failure := fetchMagpieRawStatus(cfg, mode, target, key, endpoint)
	return body, failure
}

// fetchMagpieRawStatus is fetchMagpieRaw with the gateway HTTP status code
// returned on non-200 responses so endpoint-specific callers can distinguish
// unsupported routes (404/405/501) from other failures. The body of a non-200
// response is still discarded.
func fetchMagpieRawStatus(cfg Config, mode string, target CredentialTarget, key string, endpoint string) ([]byte, int, *FailureInfo) {
	cfg = cfg.withDefaults()
	if mode != ConnectionModeInherited && mode != ConnectionModeTakeover {
		f := magpieFailure("已停用", "Magpie 未处于可读取模式。", "请恢复继承配置或保存连接后重试。")
		return nil, 0, &f
	}
	rawAddrs, class, resolveErr := resolveMulticaTargetForMode(cfg, mode, target)
	if resolveErr != nil {
		if class == FailureTargetNotApproved {
			if target.Scheme == SchemeHTTP && mode != ConnectionModeInherited && !targetAllowlisted(target, cfg.AllowedTargets) {
				f := magpieFailure(FailureTargetNotApproved, httpTargetAllowlistRequiredMessage, "请部署者在 MULTICA_WEB_ALLOWED_TARGETS 中逐字列出该 HTTP 根地址后重试。")
				return nil, 0, &f
			}
			f := failureForClass(FailureTargetNotApproved)
			return nil, 0, &f
		}
		f := magpieFailure(FailureNetwork, "无法解析 Magpie 网关地址。", "请检查服务根地址、DNS 和网络后重试。")
		return nil, 0, &f
	}
	seen := make(map[string]bool, len(rawAddrs))
	addrs := make([]string, 0, len(rawAddrs))
	for _, raw := range rawAddrs {
		ip := net.ParseIP(strings.TrimSpace(raw))
		if ip == nil {
			continue
		}
		normalized := ip.String()
		if !seen[normalized] {
			seen[normalized] = true
			addrs = append(addrs, normalized)
		}
	}
	if len(addrs) == 0 {
		f := magpieFailure(FailureNetwork, "无法解析 Magpie 网关地址。", "请检查服务根地址、DNS 和网络后重试。")
		return nil, 0, &f
	}
	if strings.TrimSpace(key) == "" {
		f := magpieFailure("未配置密钥", "尚未配置 Magpie 密钥。", "请填写并保存 Magpie 密钥后重试。")
		return nil, 0, &f
	}
	var rootCAs *x509.CertPool
	if target.Scheme != SchemeHTTP {
		var caFailure *FailureInfo
		rootCAs, caFailure = magpieRootCAs(cfg)
		if caFailure != nil {
			return nil, 0, caFailure
		}
	}
	timeout := cfg.MagpieTimeout
	if timeout <= 0 {
		timeout = DefaultMagpieTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	client := newMagpieStrictHTTPClient(cfg, target, addrs, timeout, rootCAs)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, MagpieEndpointURL(target, endpoint), nil)
	if err != nil {
		f := magpieMalformedFailure()
		return nil, 0, &f
	}
	request.Header.Set("Authorization", "Bearer "+key)
	request.Header.Set("Accept", "application/json")
	response, err := client.Do(request)
	if err != nil {
		f := magpieFailureFromError(err, ctx.Err())
		return nil, 0, &f
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		f := magpieStatusFailure(response.StatusCode)
		return nil, response.StatusCode, &f
	}
	body, readErr := io.ReadAll(io.LimitReader(response.Body, magpieMaxResponseSize+1))
	if readErr != nil {
		f := magpieFailureFromError(readErr, ctx.Err())
		return nil, 0, &f
	}
	if len(body) > magpieMaxResponseSize {
		f := magpieTooLargeFailure()
		return nil, 0, &f
	}
	contentType := strings.ToLower(response.Header.Get("Content-Type"))
	trimmed := bytes.TrimSpace(body)
	if strings.Contains(contentType, "text/html") || bytes.HasPrefix(trimmed, []byte("<")) {
		f := magpieHTMLFailure()
		return nil, 0, &f
	}
	return body, http.StatusOK, nil
}

func decodeMagpieJSONObject(body []byte) (map[string]any, *FailureInfo) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		f := magpieMalformedFailure()
		return nil, &f
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		f := magpieMalformedFailure()
		return nil, &f
	}
	object, ok := decoded.(map[string]any)
	if !ok {
		f := magpieMalformedFailure()
		return nil, &f
	}
	return object, nil
}

// fetchMagpieJSON performs one read-only Magpie gateway request and decodes
// its JSON object body.
func fetchMagpieJSON(cfg Config, mode string, target CredentialTarget, key string, endpoint string) (map[string]any, *FailureInfo) {
	body, failure := fetchMagpieRaw(cfg, mode, target, key, endpoint)
	if failure != nil {
		return nil, failure
	}
	return decodeMagpieJSONObject(body)
}

func magpieObject(value any) (map[string]any, bool) {
	object, ok := value.(map[string]any)
	return object, ok
}

func magpieArray(value any) ([]any, bool) {
	array, ok := value.([]any)
	return array, ok
}

func magpieField(object map[string]any, names ...string) (any, string, bool) {
	for _, name := range names {
		if value, ok := object[name]; ok {
			return value, name, true
		}
	}
	return nil, "", false
}

func magpieStringField(object map[string]any, names ...string) (string, bool, bool) {
	value, _, present := magpieField(object, names...)
	if !present {
		return "", false, true
	}
	if value == nil {
		return "", false, true
	}
	text, ok := value.(string)
	if !ok {
		return "", true, false
	}
	return text, true, true
}

func magpieBoolField(object map[string]any, names ...string) (bool, bool, bool) {
	value, _, present := magpieField(object, names...)
	if !present || value == nil {
		return false, false, true
	}
	flag, ok := value.(bool)
	if !ok {
		return false, true, false
	}
	return flag, true, true
}

func magpieNumberText(value any) (string, bool) {
	switch typed := value.(type) {
	case json.Number:
		text := typed.String()
		if _, err := strconv.ParseFloat(text, 64); err != nil {
			return "", false
		}
		return text, true
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64), true
	case int:
		return strconv.Itoa(typed), true
	case int64:
		return strconv.FormatInt(typed, 10), true
	default:
		return "", false
	}
}

func magpieNumberField(object map[string]any, names ...string) (text string, present bool, valid bool) {
	value, _, exists := magpieField(object, names...)
	if !exists || value == nil {
		return "", false, true
	}
	text, ok := magpieNumberText(value)
	if !ok {
		return "", true, false
	}
	return text, true, true
}

func magpieNumberFloat(object map[string]any, names ...string) (*float64, bool) {
	text, present, valid := magpieNumberField(object, names...)
	if !valid {
		return nil, false
	}
	if !present {
		return nil, true
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return nil, false
	}
	return &value, true
}

func magpieBoolAny(object map[string]any, names ...string) (bool, bool, bool) {
	return magpieBoolField(object, names...)
}

func magpieFormatFloat(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64)
}

// magpieFormatCost renders a cost with two fixed decimal places and thousands
// separators, without a currency prefix.
func magpieFormatCost(text string, present bool) string {
	if !present {
		return "未知"
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return "未知"
	}
	formatted := strconv.FormatFloat(value, 'f', 2, 64)
	if formatted == "-0.00" {
		formatted = "0.00"
	}
	return magpieGroupThousands(formatted)
}

// magpieFormatTokens renders a token count with a dynamic K/M unit while
// keeping the result an integer. Counts below 1,000 stay unchanged.
func magpieFormatTokens(text string) string {
	if text == "" || text == MagpieUnknownText {
		return text
	}
	digits := strings.ReplaceAll(text, ",", "")
	if digits == "" {
		return text
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return text
		}
	}
	value, ok := new(big.Int).SetString(digits, 10)
	if !ok {
		return text
	}
	thousand := big.NewInt(1000)
	million := big.NewInt(1000000)
	if value.Cmp(thousand) < 0 {
		return digits
	}
	if value.Cmp(million) < 0 {
		scaled := magpieRoundDivInt(value, 1000)
		if scaled.Cmp(thousand) < 0 {
			return magpieGroupThousands(scaled.String()) + "K"
		}
	}
	scaled := magpieRoundDivInt(value, 1000000)
	return magpieGroupThousands(scaled.String()) + "M"
}

// magpieFormatTokensM renders top-model token counts in whole M units,
// rounding to the nearest million without thousands separators (for example
// 4535171 -> "5M", 500000 -> "1M"). Valid numeric strings below one million
// also remain in M units ("0M" or "1M"); unknown, empty, or non-numeric values
// fall back to their original display.
func magpieFormatTokensM(text string) string {
	if text == "" || text == MagpieUnknownText {
		return text
	}
	digits := strings.ReplaceAll(text, ",", "")
	if digits == "" {
		return text
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return text
		}
	}
	value, ok := new(big.Int).SetString(digits, 10)
	if !ok {
		return text
	}
	return magpieRoundDivInt(value, 1000000).String() + "M"
}

func magpieRoundDivInt(value *big.Int, divisor int64) *big.Int {
	numerator := new(big.Int).Add(value, big.NewInt(divisor/2))
	return numerator.Quo(numerator, big.NewInt(divisor))
}

// magpieGroupThousands inserts a comma every three digits of the integer part
// of a display number. Values up to 999, unknown values, percentages,
// exponent notation and other non-numeric strings are returned unchanged; a
// fractional part is kept exactly as given without adding or removing zeros.
func magpieGroupThousands(text string) string {
	if text == "" || text == MagpieUnknownText {
		return text
	}
	if strings.ContainsAny(text, "eEpP") {
		return text
	}
	sign := ""
	digits := text
	if strings.HasPrefix(digits, "-") || strings.HasPrefix(digits, "+") {
		sign = digits[:1]
		digits = digits[1:]
	}
	intPart := digits
	rest := ""
	if dot := strings.IndexByte(digits, '.'); dot >= 0 {
		intPart = digits[:dot]
		rest = digits[dot:]
	}
	if len(intPart) <= 3 {
		return text
	}
	for _, r := range intPart {
		if r < '0' || r > '9' {
			return text
		}
	}
	var builder strings.Builder
	builder.WriteString(sign)
	lead := len(intPart) % 3
	if lead > 0 {
		builder.WriteString(intPart[:lead])
	}
	for index := lead; index < len(intPart); index += 3 {
		if builder.Len() > len(sign) {
			builder.WriteByte(',')
		}
		builder.WriteString(intPart[index : index+3])
	}
	builder.WriteString(rest)
	return builder.String()
}

// magpieFormatK renders a model context or output limit in whole K units,
// rounding to the nearest K (for example 1048576 -> "1024K").
func magpieFormatK(text string) string {
	if text == "" || text == MagpieUnknownText {
		return text
	}
	cleaned := strings.ReplaceAll(text, ",", "")
	if cleaned == "" {
		return text
	}
	allDigits := true
	for _, r := range cleaned {
		if r < '0' || r > '9' {
			allDigits = false
			break
		}
	}
	if allDigits {
		value, ok := new(big.Int).SetString(cleaned, 10)
		if !ok {
			return text
		}
		return magpieRoundDivInt(value, 1024).String() + "K"
	}
	value, err := strconv.ParseFloat(cleaned, 64)
	if err != nil || value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
		return text
	}
	return strconv.FormatFloat(math.Round(value/1024), 'f', 0, 64) + "K"
}

func magpieDisplayCount(text string) string {
	if text == "" || text == "未知" {
		return text
	}
	for _, r := range text {
		if r < '0' || r > '9' {
			return text
		}
	}
	if len(text) <= 3 {
		return text
	}
	var builder strings.Builder
	lead := len(text) % 3
	if lead > 0 {
		builder.WriteString(text[:lead])
	}
	for index := lead; index < len(text); index += 3 {
		if builder.Len() > 0 {
			builder.WriteByte(',')
		}
		builder.WriteString(text[index : index+3])
	}
	return builder.String()
}

func maskMagpieName(raw string) string {
	runes := []rune(raw)
	if len(runes) <= 1 {
		return "***"
	}
	return string(runes[:1]) + "***"
}

func magpieZoneLabel(t time.Time) string {
	_, offset := t.Zone()
	if offset == 0 {
		return "UTC"
	}
	sign := "+"
	if offset < 0 {
		sign = "-"
		offset = -offset
	}
	hours := offset / 3600
	minutes := (offset % 3600) / 60
	if minutes == 0 {
		return fmt.Sprintf("UTC%s%d", sign, hours)
	}
	return fmt.Sprintf("UTC%s%d:%02d", sign, hours, minutes)
}

func formatMagpieTime(t time.Time) string {
	return t.Format("2006-01-02 15:04:05") + " " + magpieZoneLabel(t)
}

func formatMagpieShortTime(t time.Time) string {
	return t.Format("2006-01-02 15:04") + " " + magpieZoneLabel(t)
}

type MagpieModelOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type MagpieTier struct {
	Tier  string `json:"tier"`
	Model string `json:"model"`
}

type MagpieUsagePeriod struct {
	Key        string `json:"key"`
	Label      string `json:"label"`
	Calls      string `json:"calls"`
	Errors     string `json:"errors"`
	Input      string `json:"input"`
	Output     string `json:"output"`
	CacheRead  string `json:"cache_read"`
	CacheWrite string `json:"cache_write"`
	Total      string `json:"total"`
	Cost       string `json:"cost"`
}

type MagpieTopModel struct {
	ID     string `json:"id"`
	Tokens string `json:"tokens"`
}

type MagpieLimit struct {
	Period     string `json:"period"`
	Model      string `json:"model"`
	Exhausted  string `json:"exhausted"`
	ExhaustedC bool   `json:"exhausted_exhausted,omitempty"`
	ResetAt    string `json:"reset_at"`
	Total      bool   `json:"total"`
	Tokens     string `json:"tokens"`
	TokenLimit string `json:"token_limit"`
	Cost       string `json:"cost"`
	CostLimit  string `json:"cost_limit"`
	AccountUse string `json:"account_used"`
	UsedPct    string `json:"used_pct"`
}

type MagpieQueryView struct {
	At         string              `json:"at"`
	AtText     string              `json:"at_text,omitempty"`
	AtTitle    string              `json:"at_title,omitempty"`
	AtDatetime string              `json:"at_datetime,omitempty"`
	Status     string              `json:"status"`
	Name       string              `json:"name"`
	Version    string              `json:"version"`
	ReadOnly   bool                `json:"read_only"`
	Models     []MagpieModelOption `json:"models"`
	Tiers      []MagpieTier        `json:"tiers"`
	Usage      []MagpieUsagePeriod `json:"usage"`
	Top        []MagpieTopModel    `json:"top_models"`
	Limits     []MagpieLimit       `json:"limits"`
}

// MagpieLimitBar is a display-ready limit bar. Missing or unparseable numbers
// produce HasBar=false so the template shows text only.
type MagpieLimitBar struct {
	Limit     MagpieLimit
	HasBar    bool
	Percent   int
	Exhausted bool
}

// MagpieTopBar is a display-ready bar for a recent-30-day popular model.
type MagpieTopBar struct {
	ID      string
	Tokens  string
	HasBar  bool
	Percent int
}

const (
	magpieBarNumberMaxLen      = 40
	magpieBarMaxExponentDigits = 6
	magpieBarMaxExponent       = 1000
)

func parseMagpieBarNumber(raw string) (*big.Rat, bool) {
	text := strings.TrimSpace(raw)
	if len(raw) > magpieBarNumberMaxLen || len(text) > magpieBarNumberMaxLen {
		return nil, false
	}
	if text == "" || text == MagpieUnknownText {
		return nil, false
	}
	text = strings.ReplaceAll(text, ",", "")
	text = strings.TrimPrefix(text, "US$")
	text = strings.TrimPrefix(text, "$")
	text = strings.TrimPrefix(text, "¥")
	if text == "" || len(text) > magpieBarNumberMaxLen {
		return nil, false
	}
	if !safeMagpieBarExponent(text) {
		return nil, false
	}
	value, ok := new(big.Rat).SetString(text)
	if !ok || value.Sign() < 0 {
		return nil, false
	}
	return value, true
}

// safeMagpieBarExponent bounds exponent notation before big.Rat.SetString can
// allocate huge integers for inputs such as "1e999999999".
func safeMagpieBarExponent(text string) bool {
	hex := strings.HasPrefix(text, "0x") || strings.HasPrefix(text, "0X")
	marker := -1
	for i := 0; i < len(text); i++ {
		c := text[i]
		isMarker := c == 'e' || c == 'E' || c == 'p' || c == 'P'
		if hex {
			isMarker = c == 'p' || c == 'P'
		}
		if isMarker {
			if marker >= 0 {
				return false
			}
			marker = i
		}
	}
	if marker < 0 {
		return true
	}
	exponent := text[marker+1:]
	if exponent == "" || len(exponent) > magpieBarMaxExponentDigits {
		return false
	}
	value, err := strconv.Atoi(exponent)
	if err != nil || value < -magpieBarMaxExponent || value > magpieBarMaxExponent {
		return false
	}
	return true
}

func magpieBarPercent(used, limit *big.Rat) int {
	if used == nil || limit == nil || limit.Sign() <= 0 {
		return 0
	}
	ratio := new(big.Rat).Quo(used, limit)
	percent := new(big.Rat).Mul(ratio, big.NewRat(100, 1))
	value, _ := percent.Float64()
	if value < 0 {
		return 0
	}
	if value > 100 {
		return 100
	}
	return int(value + 0.5)
}

func (q *MagpieQueryView) LimitBars() []MagpieLimitBar {
	if q == nil {
		return nil
	}
	bars := make([]MagpieLimitBar, 0, len(q.Limits))
	for _, limit := range q.Limits {
		bar := MagpieLimitBar{
			Limit:     limit,
			Exhausted: limit.ExhaustedC || limit.Exhausted == "已耗尽",
		}
		if used, ok := parseMagpieBarNumber(limit.Tokens); ok {
			if total, ok := parseMagpieBarNumber(limit.TokenLimit); ok && total.Sign() > 0 {
				bar.HasBar = true
				bar.Percent = magpieBarPercent(used, total)
			}
		}
		if !bar.HasBar {
			if used, ok := parseMagpieBarNumber(limit.Cost); ok {
				if total, ok := parseMagpieBarNumber(limit.CostLimit); ok && total.Sign() > 0 {
					bar.HasBar = true
					bar.Percent = magpieBarPercent(used, total)
				}
			}
		}
		bars = append(bars, bar)
	}
	return bars
}

func (q *MagpieQueryView) TopBars() []MagpieTopBar {
	if q == nil {
		return nil
	}
	values := make([]*big.Rat, len(q.Top))
	var max *big.Rat
	for i, item := range q.Top {
		value, ok := parseMagpieBarNumber(item.Tokens)
		if !ok {
			continue
		}
		values[i] = value
		if max == nil || value.Cmp(max) > 0 {
			max = value
		}
	}
	bars := make([]MagpieTopBar, 0, len(q.Top))
	for i, item := range q.Top {
		bar := MagpieTopBar{ID: item.ID, Tokens: item.Tokens}
		if max != nil && max.Sign() > 0 && values[i] != nil {
			bar.HasBar = true
			bar.Percent = magpieBarPercent(values[i], max)
		}
		bars = append(bars, bar)
	}
	return bars
}

type MagpieModelEntry struct {
	ID         string `json:"id"`
	Label      string `json:"label"`
	Context    string `json:"context"`
	MaxOutput  string `json:"max_output"`
	Modalities string `json:"modalities"`
}

type MagpieModelsView struct {
	At         string             `json:"at"`
	AtText     string             `json:"at_text,omitempty"`
	AtTitle    string             `json:"at_title,omitempty"`
	AtDatetime string             `json:"at_datetime,omitempty"`
	Status     string             `json:"status"`
	Models     []MagpieModelEntry `json:"models"`
}

func parseMagpieUsagePeriod(raw any) (MagpieUsagePeriod, bool) {
	period := MagpieUsagePeriod{
		Calls: "未知", Errors: "未知", Input: "未知", Output: "未知",
		CacheRead: "未知", CacheWrite: "未知", Total: "未知", Cost: "未知",
	}
	if raw == nil {
		return period, true
	}
	object, ok := magpieObject(raw)
	if !ok {
		return MagpieUsagePeriod{}, false
	}
	calls, callsPresent, valid := magpieNumberField(object, "calls")
	if !valid {
		return MagpieUsagePeriod{}, false
	}
	if callsPresent {
		period.Calls = magpieGroupThousands(calls)
	}
	errorsText, errorsPresent, valid := magpieNumberField(object, "errors")
	if !valid {
		return MagpieUsagePeriod{}, false
	}
	if errorsPresent {
		period.Errors = magpieGroupThousands(errorsText)
	}
	parts := []*string{&period.Input, &period.Output, &period.CacheRead, &period.CacheWrite}
	partNames := []string{"input", "output", "cache_read", "cache_write"}
	allPresent := true
	var sum big.Rat
	for index, name := range partNames {
		text, present, ok := magpieNumberField(object, name)
		if !ok {
			return MagpieUsagePeriod{}, false
		}
		if !present {
			allPresent = false
			continue
		}
		*parts[index] = magpieGroupThousands(text)
		value, ok := new(big.Rat).SetString(text)
		if !ok {
			return MagpieUsagePeriod{}, false
		}
		sum.Add(&sum, value)
	}
	if allPresent {
		period.Total = magpieGroupThousands(sumString(sum))
	}
	cost, costPresent, valid := magpieNumberField(object, "cost")
	if !valid {
		return MagpieUsagePeriod{}, false
	}
	if costPresent {
		period.Cost = magpieFormatCost(cost, true)
	}
	if unpriced, _, valid := magpieNumberField(object, "unpriced"); !valid {
		return MagpieUsagePeriod{}, false
	} else {
		_ = unpriced
	}
	return period, true
}

func sumString(value big.Rat) string {
	if value.IsInt() {
		return value.Num().String()
	}
	return strings.TrimRight(strings.TrimRight(value.FloatString(6), "0"), ".")
}

func parseMagpieQueryResponse(raw map[string]any, now time.Time) (*MagpieQueryView, *FailureInfo) {
	name, namePresent, valid := magpieStringField(raw, "name")
	if !valid || !namePresent {
		f := magpieMalformedFailure()
		return nil, &f
	}
	readOnly, readOnlyPresent, valid := magpieBoolField(raw, "readOnly")
	if !valid || !readOnlyPresent {
		f := magpieMalformedFailure()
		return nil, &f
	}
	version, versionPresent, valid := magpieStringField(raw, "version")
	if !valid {
		f := magpieMalformedFailure()
		return nil, &f
	}
	if !versionPresent {
		version = "未知"
	}
	view := &MagpieQueryView{
		At: formatMagpieShortTime(now), Status: "查询成功",
		Name: maskMagpieName(name), Version: version, ReadOnly: readOnly,
	}
	formatted := formatSyncTime(view.At, now)
	view.AtText, view.AtTitle, view.AtDatetime = formatted.Display, formatted.Title, formatted.Datetime
	if modelsRaw, present := raw["models"]; present && modelsRaw != nil {
		array, ok := magpieArray(modelsRaw)
		if !ok {
			f := magpieMalformedFailure()
			return nil, &f
		}
		for _, item := range array {
			object, ok := magpieObject(item)
			if !ok {
				f := magpieMalformedFailure()
				return nil, &f
			}
			id, idPresent, valid := magpieStringField(object, "id")
			if !valid || !idPresent || strings.TrimSpace(id) == "" {
				f := magpieMalformedFailure()
				return nil, &f
			}
			label, labelPresent, valid := magpieStringField(object, "label")
			if !valid {
				f := magpieMalformedFailure()
				return nil, &f
			}
			if !labelPresent {
				label = "未知"
			}
			view.Models = append(view.Models, MagpieModelOption{ID: id, Label: label})
		}
	}
	if tiersRaw, present := raw["tiers"]; present && tiersRaw != nil {
		object, ok := magpieObject(tiersRaw)
		if !ok {
			f := magpieMalformedFailure()
			return nil, &f
		}
		for _, key := range []string{"opus", "sonnet", "haiku"} {
			if value, ok := object[key]; ok && value != nil {
				model, valid := parseMagpieTierValue(value)
				if !valid {
					f := magpieMalformedFailure()
					return nil, &f
				}
				if model != "" {
					view.Tiers = append(view.Tiers, MagpieTier{Tier: key, Model: model})
				}
			}
		}
	}
	usageRaw, usagePresent := raw["usage"]
	if usagePresent && usageRaw != nil {
		usageObject, ok := magpieObject(usageRaw)
		if !ok {
			f := magpieMalformedFailure()
			return nil, &f
		}
		for _, period := range []struct{ Key, Label string }{{"today", "今天"}, {"7d", "近 7 天"}, {"30d", "近 30 天"}} {
			parsed, ok := parseMagpieUsagePeriod(usageObject[period.Key])
			if !ok {
				f := magpieMalformedFailure()
				return nil, &f
			}
			parsed.Key = period.Key
			parsed.Label = period.Label
			view.Usage = append(view.Usage, parsed)
		}
	} else {
		for _, period := range []struct{ Key, Label string }{{"today", "今天"}, {"7d", "近 7 天"}, {"30d", "近 30 天"}} {
			view.Usage = append(view.Usage, MagpieUsagePeriod{
				Key: period.Key, Label: period.Label,
				Calls: "未知", Errors: "未知", Input: "未知", Output: "未知",
				CacheRead: "未知", CacheWrite: "未知", Total: "未知", Cost: "未知",
			})
		}
	}
	if topRaw, present := raw["topModels"]; present && topRaw != nil {
		array, ok := magpieArray(topRaw)
		if !ok {
			f := magpieMalformedFailure()
			return nil, &f
		}
		for _, item := range array {
			object, ok := magpieObject(item)
			if !ok {
				f := magpieMalformedFailure()
				return nil, &f
			}
			id, idPresent, valid := magpieStringField(object, "model", "id", "model_id", "modelId")
			if !valid || !idPresent || strings.TrimSpace(id) == "" {
				f := magpieMalformedFailure()
				return nil, &f
			}
			tokens, tokensPresent, valid := magpieNumberField(object, "tokens", "total_tokens", "totalTokens")
			if !valid {
				f := magpieMalformedFailure()
				return nil, &f
			}
			if !tokensPresent {
				var sum big.Rat
				allPresent := true
				for _, field := range []string{"input", "output", "cache_read", "cache_write"} {
					text, present, ok := magpieNumberField(object, field)
					if !ok {
						f := magpieMalformedFailure()
						return nil, &f
					}
					if !present {
						allPresent = false
						continue
					}
					value, ok := new(big.Rat).SetString(text)
					if !ok {
						f := magpieMalformedFailure()
						return nil, &f
					}
					sum.Add(&sum, value)
				}
				if allPresent {
					tokens = sumString(sum)
					tokensPresent = true
				}
			}
			if !tokensPresent {
				tokens = "未知"
			}
			view.Top = append(view.Top, MagpieTopModel{ID: id, Tokens: magpieGroupThousands(tokens)})
		}
	}
	if limitsRaw, present := raw["limits"]; present && limitsRaw != nil {
		array, ok := magpieArray(limitsRaw)
		if !ok {
			f := magpieMalformedFailure()
			return nil, &f
		}
		for _, item := range array {
			limit, ok := parseMagpieLimit(item)
			if !ok {
				f := magpieMalformedFailure()
				return nil, &f
			}
			view.Limits = append(view.Limits, limit)
		}
	}
	return view, nil
}

func parseMagpieTierValue(value any) (string, bool) {
	if text, ok := value.(string); ok {
		return text, true
	}
	object, ok := magpieObject(value)
	if !ok {
		return "", false
	}
	text, present, valid := magpieStringField(object, "model", "id", "model_id", "modelId")
	if !valid {
		return "", false
	}
	if !present {
		return "", true
	}
	return text, true
}

func parseMagpiePercent(object map[string]any, names ...string) (string, bool) {
	text, present, valid := magpieNumberField(object, names...)
	if !valid {
		return "", false
	}
	if !present {
		return "未知", true
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return "", false
	}
	return magpieFormatFloat(value) + "%", true
}

func parseMagpieLimit(raw any) (MagpieLimit, bool) {
	limit := MagpieLimit{
		Period: "未知", Exhausted: "未知", ResetAt: "未知",
		Tokens: "未知", TokenLimit: "未知", Cost: "未知", CostLimit: "未知",
		AccountUse: "未知", UsedPct: "未知",
	}
	object, ok := magpieObject(raw)
	if !ok {
		return MagpieLimit{}, false
	}
	period, periodPresent, valid := magpieStringField(object, "period", "window", "scope")
	if !valid {
		return MagpieLimit{}, false
	}
	isTotal, totalPresent, valid := magpieBoolField(object, "isTotal", "is_total", "total")
	if !valid {
		return MagpieLimit{}, false
	}
	if (totalPresent && isTotal) || period == "total" || period == "all" || period == "lifetime" {
		limit.Total = true
	}
	periodKnown := false
	if periodPresent {
		switch strings.ToLower(strings.TrimSpace(period)) {
		case "today", "day", "daily":
			limit.Period = "今天"
			periodKnown = true
		case "7d", "week", "weekly":
			limit.Period = "近 7 天"
			periodKnown = true
		case "30d", "month", "monthly":
			limit.Period = "近 30 天"
			periodKnown = true
		case "total", "all", "lifetime":
			limit.Period = "总额"
			periodKnown = true
		default:
			limit.Period = period
		}
	}
	if model, present, valid := magpieStringField(object, "model", "model_id", "modelId"); !valid {
		return MagpieLimit{}, false
	} else if present {
		model = strings.TrimSpace(model)
		if model != "" && model != "未知" {
			limit.Model = model
		}
	}
	exhaustedPresent := false
	if exhausted, present, valid := magpieBoolField(object, "exhausted"); !valid {
		return MagpieLimit{}, false
	} else if present {
		exhaustedPresent = true
		limit.ExhaustedC = exhausted
		if exhausted {
			limit.Exhausted = "已耗尽"
		} else {
			limit.Exhausted = "未耗尽"
		}
	}
	if limit.Total {
		// A total/lifetime limit without a recognized period is labeled 总额;
		// a real model name is still shown when present, and an omitted
		// exhausted flag means not exhausted.
		if !periodKnown {
			limit.Period = "总额"
		}
		if !exhaustedPresent {
			limit.Exhausted = "未耗尽"
		}
	}
	if reset, present, valid := magpieStringField(object, "resetAt", "reset_at", "reset"); !valid {
		return MagpieLimit{}, false
	} else if present && !limit.Total {
		if reset == "" {
			limit.ResetAt = "未知"
		} else if parsed, err := time.Parse(time.RFC3339, reset); err == nil {
			limit.ResetAt = formatMagpieTime(parsed.In(parsed.Location()))
		} else {
			limit.ResetAt = "未知"
		}
	}
	tokens, tokensPresent, valid := magpieNumberField(object, "tokens", "tokenUsed", "tokensUsed")
	if !valid {
		return MagpieLimit{}, false
	}
	if tokensPresent {
		limit.Tokens = magpieGroupThousands(tokens)
	}
	tokenLimit, tokenLimitPresent, valid := magpieNumberField(object, "tokenLimit", "tokensLimit", "limitTokens")
	if !valid {
		return MagpieLimit{}, false
	}
	if tokenLimitPresent {
		limit.TokenLimit = magpieGroupThousands(tokenLimit)
	}
	cost, costPresent, valid := magpieNumberField(object, "cost", "costUsed")
	if !valid {
		return MagpieLimit{}, false
	}
	if costPresent {
		limit.Cost = magpieFormatCost(cost, true)
	}
	costLimit, costLimitPresent, valid := magpieNumberField(object, "costLimit", "limitCost")
	if !valid {
		return MagpieLimit{}, false
	}
	if costLimitPresent {
		limit.CostLimit = magpieFormatCost(costLimit, true)
	}
	if accountUsed, ok := parseMagpiePercent(object, "accountUsed", "account_used", "accountUsedPct"); !ok {
		return MagpieLimit{}, false
	} else if accountUsed != "未知" {
		limit.AccountUse = accountUsed
	}
	if usedPct, ok := parseMagpiePercent(object, "usedPct", "used_pct", "stopPct"); !ok {
		return MagpieLimit{}, false
	} else if usedPct != "未知" {
		limit.UsedPct = usedPct
	}
	return limit, true
}

func parseMagpieModelsResponse(raw map[string]any, now time.Time) (*MagpieModelsView, *FailureInfo) {
	var items []any
	if data, present := raw["data"]; present {
		array, ok := magpieArray(data)
		if !ok {
			f := magpieMalformedFailure()
			return nil, &f
		}
		items = array
	} else {
		f := magpieMalformedFailure()
		return nil, &f
	}
	view := &MagpieModelsView{At: formatMagpieShortTime(now), Status: "刷新成功"}
	formatted := formatSyncTime(view.At, now)
	view.AtText, view.AtTitle, view.AtDatetime = formatted.Display, formatted.Title, formatted.Datetime
	for _, item := range items {
		object, ok := magpieObject(item)
		if !ok {
			f := magpieMalformedFailure()
			return nil, &f
		}
		id, idPresent, valid := magpieStringField(object, "id")
		if !valid || !idPresent || strings.TrimSpace(id) == "" {
			f := magpieMalformedFailure()
			return nil, &f
		}
		label, labelPresent, valid := magpieStringField(object, "display_name", "label", "name")
		if !valid {
			f := magpieMalformedFailure()
			return nil, &f
		}
		if !labelPresent {
			label = "未知"
		}
		entry := MagpieModelEntry{ID: id, Label: label, Context: "未知", MaxOutput: "未知", Modalities: "未知"}
		if text, present, valid := magpieNumberField(object, "context_window", "context_length", "contextWindow", "contextLength"); !valid {
			f := magpieMalformedFailure()
			return nil, &f
		} else if present {
			entry.Context = magpieFormatK(text)
		} else if nested, ok := magpieObject(object["top_provider"]); ok {
			if text, present, valid := magpieNumberField(nested, "context_length", "context_window"); !valid {
				f := magpieMalformedFailure()
				return nil, &f
			} else if present {
				entry.Context = magpieFormatK(text)
			}
		} else if object["top_provider"] != nil {
			f := magpieMalformedFailure()
			return nil, &f
		}
		if text, present, valid := magpieNumberField(object, "max_output_tokens", "max_tokens", "maxOutputTokens", "maxTokens"); !valid {
			f := magpieMalformedFailure()
			return nil, &f
		} else if present {
			entry.MaxOutput = magpieFormatK(text)
		} else if nested, ok := magpieObject(object["top_provider"]); ok {
			if text, present, valid := magpieNumberField(nested, "max_completion_tokens", "max_output_tokens", "max_tokens"); !valid {
				f := magpieMalformedFailure()
				return nil, &f
			} else if present {
				entry.MaxOutput = magpieFormatK(text)
			}
		}
		if modalities, ok := parseMagpieModalities(object); !ok {
			f := magpieMalformedFailure()
			return nil, &f
		} else if modalities != "" {
			entry.Modalities = modalities
		}
		view.Models = append(view.Models, entry)
	}
	return view, nil
}

func parseMagpieModalities(object map[string]any) (string, bool) {
	var raw any
	if value, ok := object["input_modalities"]; ok {
		raw = value
	} else if architecture, ok := object["architecture"]; ok {
		if archObject, ok := magpieObject(architecture); ok {
			if value, ok := archObject["input_modalities"]; ok {
				raw = value
			}
		} else if architecture != nil {
			return "", false
		}
	}
	if raw == nil {
		if modalities, ok := object["modalities"]; ok && modalities != nil {
			if modalityObject, ok := magpieObject(modalities); ok {
				if value, ok := modalityObject["input"]; ok {
					raw = value
				}
			} else {
				return "", false
			}
		}
	}
	if raw == nil {
		return "", true
	}
	array, ok := magpieArray(raw)
	if !ok {
		return "", false
	}
	parts := make([]string, 0, len(array))
	for _, item := range array {
		text, ok := item.(string)
		if !ok {
			return "", false
		}
		parts = append(parts, magpieDisplayModality(text))
	}
	return strings.Join(parts, "、"), true
}

func magpieDisplayModality(text string) string {
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "text":
		return "文本"
	case "image":
		return "图像"
	case "audio":
		return "音频"
	case "video":
		return "视频"
	case "file":
		return "文件"
	default:
		return text
	}
}

func magpieKeyHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}
