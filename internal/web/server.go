package web

import (
	"bytes"
	"context"
	"crypto/tls"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	preSessionCookieName     = "__Host-multica_pre"
	sessionCookieName        = "__Host-multica_session"
	httpPreSessionCookieName = "multica_pre"
	httpSessionCookieName    = "multica_session"
	maximumFormBytes         = 4096
	maximumPasswordBytes     = 1024
)

//go:embed templates/*.html static/*
var webAssets embed.FS

type Server struct {
	cfg            Config
	allowedHosts   allowedHostSet
	digest         PasswordDigest
	cert           tls.Certificate
	verifyPassword func(string) bool
	sessions       *sessionManager
	store          *Store
	stateErr       error
	runtime        *RuntimeController
	updates        *webUpdateManager
	confirm        *ConfirmManager
	harnessProbes  *harnessProbeCache
	loginTmpl      *template.Template
	overviewTmpl   *template.Template
	multicaTmpl    *template.Template
	magpieTmpl     *template.Template
	syncTmpl       *template.Template
	harnessTmpl    *template.Template
	handler        http.Handler
}

type overviewPageData struct {
	Overview Overview
	Shell    ShellView
	CSRF     string
	Now      time.Time
}

type loginPageData struct {
	CSRF  string
	Error string
}

type syncPageData struct {
	View       SyncPageView
	Shell      ShellView
	CSRF       string
	Now        time.Time
	OpenResult bool
}

func parsePageTemplate(name string) (*template.Template, error) {
	data, err := webAssets.ReadFile("templates/" + name + ".html")
	if err != nil {
		return nil, err
	}
	funcs := template.FuncMap{
		// text pre-escapes arbitrary strings and marks only the escaped result
		// safe, preserving characters such as '+' in UTC+8 timestamps that
		// html/template would otherwise encode as numeric entities.
		"text": func(value string) template.HTML {
			return template.HTML(template.HTMLEscapeString(value))
		},
		"assetURL":               assetURL,
		"magpieTokens":           magpieFormatTokens,
		"magpieTokensM":          magpieFormatTokensM,
		"adminTime":              formatAdminTime,
		"syncTime":               formatSyncTime,
		"syncResultDescription":  SyncResultRowDescription,
		"syncResultNextStep":     SyncResultNextStep,
		"syncRestoreFailureText": syncResultRestoreFailureText,
		"syncResultBadgeClass":   SyncResultBadgeClass,
		"syncResultBadgeLabel":   SyncResultBadgeLabel,
		"syncResultKeyHint":      SyncResultKeyHint,
		"syncRefusalLabel":       syncRefusalLabel,
		"syncToolName":           SyncToolDisplayNameTemplate,
		"magpieMCPRetryable":     magpieMCPRetryableFailure,
		"magpieMCPTone":          magpieMCPFailureTone,
	}
	return template.New(name + ".html").Funcs(funcs).Parse(string(data))
}

func validateWebScheme(scheme string) error {
	switch scheme {
	case SchemeHTTP, SchemeHTTPS:
		return nil
	default:
		return fmt.Errorf("unsupported MULTICA_WEB_SCHEME %q (want http or https)", scheme)
	}
}

func loadAdminMaterial(cfg Config) (tls.Certificate, PasswordDigest, error) {
	if err := validateWebScheme(cfg.Scheme); err != nil {
		return tls.Certificate{}, PasswordDigest{}, err
	}
	digest, err := LoadPasswordDigest(cfg.AdminDigestFile)
	if err != nil {
		return tls.Certificate{}, PasswordDigest{}, err
	}
	if cfg.Scheme == SchemeHTTP {
		return tls.Certificate{}, digest, nil
	}
	certPEM, err := readLimitedFile(cfg.CertFile, 1<<20)
	if err != nil {
		return tls.Certificate{}, PasswordDigest{}, fmt.Errorf("admin certificate unavailable: %w", err)
	}
	if err := ValidateAdminCertificate(certPEM, cfg.Now()); err != nil {
		return tls.Certificate{}, PasswordDigest{}, err
	}
	cert, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return tls.Certificate{}, PasswordDigest{}, fmt.Errorf("admin certificate/key invalid: %w", err)
	}
	warnUncoveredAllowedHosts(cfg, certPEM)
	return cert, digest, nil
}

// New validates the admin certificate and password digest, initializes the
// state store and builds the HTTP handler. Missing/invalid certificate or
// digest is an error so Serve can close the listener; a state store failure is
// recorded (writes are disabled) but does not prevent admin access.
func New(cfg Config) (*Server, error) {
	cfg = cfg.withDefaults()
	allowedHosts, err := parseAllowedHosts(cfg.AllowedHosts)
	if err != nil {
		return nil, err
	}
	cert, digest, err := loadAdminMaterial(cfg)
	if err != nil {
		return nil, err
	}
	loginTmpl, err := parsePageTemplate("login")
	if err != nil {
		return nil, err
	}
	overviewTmpl, err := parsePageTemplate("overview")
	if err != nil {
		return nil, err
	}
	multicaTmpl, err := parsePageTemplate("multica")
	if err != nil {
		return nil, err
	}
	magpieTmpl, err := parsePageTemplate("magpie")
	if err != nil {
		return nil, err
	}
	syncTmpl, err := parsePageTemplate("sync")
	if err != nil {
		return nil, err
	}
	harnessTmpl, err := parsePageTemplate("harness")
	if err != nil {
		return nil, err
	}
	store, runtime, stateErr := newRuntimeCore(cfg, true)
	s := &Server{
		cfg:            cfg,
		allowedHosts:   allowedHosts,
		digest:         digest,
		cert:           cert,
		verifyPassword: digest.Verify,
		sessions:       newSessionManager(cfg.SessionIdle, cfg.SessionMax, cfg.PreSessionTTL, cfg.LoginWindow, cfg.LoginMaxAttempts, cfg.Now),
		store:          store,
		stateErr:       stateErr,
		runtime:        runtime,
		updates:        newWebUpdateManager(cfg),
		loginTmpl:      loginTmpl,
		overviewTmpl:   overviewTmpl,
		multicaTmpl:    multicaTmpl,
		magpieTmpl:     magpieTmpl,
		syncTmpl:       syncTmpl,
		harnessTmpl:    harnessTmpl,
		confirm:        NewConfirmManager(cfg.Now),
		harnessProbes:  newHarnessProbeCache(cfg.Now),
	}
	s.handler = s.buildHandler()
	return s, nil
}

// newRuntimeCore acquires runtime.lock before reading state.json/pending/marker.
// If the lock is unavailable the controller is read-only and never writes
// state.json; state reads are skipped when a state-store error occurred.
func newRuntimeCore(cfg Config, registerStartup bool) (*Store, *RuntimeController, error) {
	cfg = cfg.withDefaults()
	lock, lockErr := AcquireRuntimeLock(cfg.Home)
	if lockErr != nil {
		fmt.Fprintf(cfg.Stderr, "[web] runtime lock unavailable: another entry or error\n")
	}
	store := NewStore(cfg.StateFile, cfg.MasterKeyFile, cfg.Now)
	runtime := newRuntimeController(cfg, store, lock, lockErr)
	var stateErr error
	if lockErr == nil {
		if preErr := runtime.preflightBeforeStart(); preErr != nil {
			runtime.setRecovery(preErr)
		} else if registerStartup {
			if err := store.Start(); err != nil {
				stateErr = err
				fmt.Fprintf(cfg.Stderr, "[web] state store read-only: %v\n", err)
			} else {
				fmt.Fprintf(cfg.Stderr, "[web] state store ready\n")
			}
		} else {
			created, err := store.StartUnregistered()
			if err != nil {
				stateErr = err
				fmt.Fprintf(cfg.Stderr, "[web] state store read-only: %v\n", err)
			} else if created {
				fmt.Fprintf(cfg.Stderr, "[web] state snapshot created; admin listener disabled so this startup was not registered\n")
			} else {
				fmt.Fprintf(cfg.Stderr, "[web] admin listener disabled; this startup was not registered and the state snapshot was not rewritten\n")
			}
		}
	}
	runtime.initializeRuntime(stateErr)
	return store, runtime, stateErr
}

// Close stops the owned daemon child (before the admin process exits) and
// releases the runtime lock. It is safe to call more than once.
func (s *Server) Close() {
	if s.runtime != nil {
		s.runtime.close()
	}
}

func (s *Server) Handler() http.Handler {
	return s.handler
}

func (s *Server) buildHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("POST /login", s.handleLogin)
	mux.HandleFunc("POST /logout", s.handleLogout)
	mux.HandleFunc("GET /api/overview", s.handleOverviewAPI)
	mux.HandleFunc("GET /api/overview/cli/{name}", s.handleOverviewCLIAPI)
	mux.HandleFunc("GET /multica", s.handleMulticaPage)
	mux.HandleFunc("GET /api/multica", s.handleMulticaAPI)
	mux.HandleFunc("POST /api/multica/connection/preview", s.handleConnectionPreview)
	mux.HandleFunc("POST /api/multica/connection/save", s.handleConnectionSave)
	mux.HandleFunc("POST /api/multica/connection/clear/preview", s.handleClearPreview)
	mux.HandleFunc("POST /api/multica/connection/clear/confirm", s.handleClearConfirm)
	mux.HandleFunc("POST /api/multica/connection/clear", s.handleClear)
	mux.HandleFunc("POST /api/multica/connection/restore/confirm", s.handleRestoreConfirm)
	mux.HandleFunc("POST /api/multica/connection/restore", s.handleRestore)
	mux.HandleFunc("POST /api/multica/connection/cleanup/retry", s.handleCleanupRetry)
	mux.HandleFunc("POST /api/multica/login/confirm", s.handleLoginConfirm)
	mux.HandleFunc("POST /api/multica/login", s.handleLoginStart)
	mux.HandleFunc("POST /api/multica/login/retry/1", s.handleLoginStart)
	mux.HandleFunc("POST /api/multica/confirm/cancel", s.handleConfirmCancel)
	mux.HandleFunc("GET /api/multica/operations/{id}", s.handleOperationGet)
	mux.HandleFunc("GET /api/multica/cli/versions", s.handleCLIVersions)
	mux.HandleFunc("POST /api/multica/cli/prepare", s.handleCLIPrepare)
	mux.HandleFunc("POST /api/multica/cli/install", s.handleCLIInstall)
	mux.HandleFunc("POST /api/multica/workspaces/query", s.handleWorkspacesQuery)
	mux.HandleFunc("POST /api/multica/workspaces/preview", s.handleWorkspacePreview)
	mux.HandleFunc("POST /api/multica/workspaces/change", s.handleWorkspaceChange)
	mux.HandleFunc("POST /api/multica/device-name/preview", s.handleDeviceNamePreview)
	mux.HandleFunc("POST /api/multica/device-name/save", s.handleDeviceNameSave)
	mux.HandleFunc("POST /api/multica/daemon/start", s.handleDaemonStart)
	mux.HandleFunc("POST /api/multica/daemon/stop/prepare", s.handleDaemonStopPrepare)
	mux.HandleFunc("POST /api/multica/daemon/stop", s.handleDaemonStop)
	mux.HandleFunc("POST /api/multica/daemon/restart/prepare", s.handleDaemonRestartPrepare)
	mux.HandleFunc("POST /api/multica/daemon/restart", s.handleDaemonRestart)
	mux.HandleFunc("GET /magpie", s.handleMagpiePage)
	mux.HandleFunc("GET /api/magpie", s.handleMagpieAPI)
	mux.HandleFunc("POST /api/magpie/connection/preview", s.handleMagpiePreview)
	mux.HandleFunc("POST /api/magpie/connection/save", s.handleMagpieSave)
	mux.HandleFunc("POST /api/magpie/connection/clear/confirm", s.handleMagpieClearConfirm)
	mux.HandleFunc("POST /api/magpie/connection/clear", s.handleMagpieClear)
	mux.HandleFunc("POST /api/magpie/connection/restore/confirm", s.handleMagpieRestoreConfirm)
	mux.HandleFunc("POST /api/magpie/connection/restore", s.handleMagpieRestore)
	mux.HandleFunc("POST /api/magpie/key/query", s.handleMagpieKeyQuery)
	mux.HandleFunc("POST /api/magpie/models/refresh", s.handleMagpieModelsRefresh)
	mux.HandleFunc("POST /api/magpie/mcp/directory", s.handleMagpieMCPDirectory)
	mux.HandleFunc("POST /api/magpie/mcp/hub", s.handleMagpieMCPHub)
	mux.HandleFunc("GET /api/sync", s.handleSyncAPI)
	mux.HandleFunc("POST /api/sync/mcp/refresh", s.handleSyncMCPRefresh)
	mux.HandleFunc("POST /api/sync/preview", s.handleSyncPreview)
	mux.HandleFunc("POST /api/sync/apply", s.handleSyncApply)
	mux.HandleFunc("POST /api/sync/reconcile-retry", s.handleSyncReconcileRetry)
	mux.HandleFunc("GET /api/sync/operations/{id}", s.handleSyncOperationGet)
	mux.HandleFunc("POST /api/sync/confirm/cancel", s.handleSyncConfirmCancel)
	mux.HandleFunc("GET /api/magpie/startup-render", s.handleMagpieStartupRenderStatus)
	mux.HandleFunc("POST /api/magpie/startup-render/retry", s.handleMagpieStartupRetry)
	mux.HandleFunc("POST /api/magpie/confirm/cancel", s.handleConfirmCancel)
	mux.HandleFunc("GET /sync", s.handleSyncRedirect)
	mux.HandleFunc("GET /harness", s.handleHarnessPage)
	mux.HandleFunc("GET /harness/sync", s.handleHarnessSyncPage)
	mux.HandleFunc("GET /api/harness", s.handleHarnessAPI)
	mux.HandleFunc("POST /api/harness/refresh", s.handleHarnessRefresh)
	mux.HandleFunc("GET /api/harness/versions", s.handleHarnessVersions)
	mux.HandleFunc("POST /api/harness/version/apply", s.handleHarnessVersionApply)
	mux.HandleFunc("POST /api/harness/dsh/bundle", s.handleHarnessDSHBundleUpload)
	mux.HandleFunc("POST /api/harness/deps/repair", s.handleHarnessDepsRepair)
	mux.HandleFunc("GET /api/harness/startup", s.handleHarnessStartupAPI)
	mux.HandleFunc("GET /api/web/version", s.handleWebVersionAPI)
	mux.HandleFunc("POST /api/web/version/check", s.handleWebVersionCheck)
	mux.HandleFunc("POST /api/web/upgrade", s.handleWebUpgrade)
	mux.HandleFunc("POST /api/web/upgrade-result/consume", s.handleWebUpgradeResultConsume)
	staticFS, err := fs.Sub(webAssets, "static")
	if err == nil {
		mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))
	}

	protection := http.NewCrossOriginProtection()
	protection.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTextError(w, http.StatusForbidden, "forbidden")
	}))

	var handler http.Handler = mux
	handler = s.requireStrictOrigin(handler)
	handler = protection.Handler(handler)
	handler = s.requireAllowedHost(handler)
	handler = s.securityHeaders(handler)
	return handler
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers := w.Header()
		if strings.HasPrefix(r.URL.Path, "/static/") {
			// Embedded static assets are addressed through content-hashed URLs
			// (assetURL), so browsers may cache them aggressively. Pages and
			// JSON APIs keep no-store below.
			headers.Set("Cache-Control", "public, max-age=31536000, immutable")
			if name := strings.TrimPrefix(r.URL.Path, "/static/"); name != "" && !strings.Contains(name, "/") {
				if version := staticAssetVersion(name); version != "" {
					headers.Set("ETag", `"`+version+`"`)
				}
			}
		} else {
			headers.Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
			headers.Set("Pragma", "no-cache")
			headers.Set("Expires", "0")
		}
		headers.Set("X-Content-Type-Options", "nosniff")
		headers.Set("X-Frame-Options", "DENY")
		headers.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		headers.Set("Cross-Origin-Opener-Policy", "same-origin")
		headers.Set("Cross-Origin-Resource-Policy", "same-origin")
		headers.Set("Referrer-Policy", "same-origin")
		headers.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		next.ServeHTTP(w, r)
	})
}

func validPort(value string) bool {
	if value == "" || len(value) > 5 {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	port, err := strconv.Atoi(value)
	return err == nil && port >= 1 && port <= 65535
}

func (s *Server) requireAllowedHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.allowedHost(r.Host) {
			writeTextError(w, http.StatusMisdirectedRequest, "misdirected request")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func sameOriginForScheme(r *http.Request, origin, scheme string) bool {
	if origin == "" {
		return false
	}
	parsed, err := url.Parse(origin)
	if err != nil || !strings.EqualFold(parsed.Scheme, scheme) || parsed.Opaque != "" || parsed.User != nil ||
		parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	return strings.EqualFold(parsed.Host, r.Host)
}

func sameOrigin(r *http.Request, origin string) bool {
	return sameOriginForScheme(r, origin, SchemeHTTPS)
}

func (s *Server) sameOrigin(r *http.Request, origin string) bool {
	return sameOriginForScheme(r, origin, s.scheme()) && s.allowedHost(r.Host)
}

// requireStrictOrigin requires an exact same-origin Origin header on every
// non-safe method (including login and logout). Safe requests carrying an
// Origin header are also checked so cross-origin scripted reads are rejected.
func (s *Server) requireStrictOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		unsafe := r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions
		origin := r.Header.Get("Origin")
		if unsafe {
			if !s.sameOrigin(r, origin) {
				writeTextError(w, http.StatusForbidden, "forbidden")
				return
			}
		} else if origin != "" && !s.sameOrigin(r, origin) {
			writeTextError(w, http.StatusForbidden, "forbidden")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeTextError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(message + "\n"))
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

func writeJSONErrorCode(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message, "code": code})
}

func (s *Server) scheme() string {
	if s.cfg.Scheme == SchemeHTTP {
		return SchemeHTTP
	}
	return SchemeHTTPS
}

func (s *Server) wireCookieName(name string) string {
	if s.scheme() != SchemeHTTP {
		return name
	}
	switch name {
	case preSessionCookieName, httpPreSessionCookieName:
		return httpPreSessionCookieName
	case sessionCookieName, httpSessionCookieName:
		return httpSessionCookieName
	default:
		return name
	}
}

func (s *Server) preSessionCookieName() string {
	return s.wireCookieName(preSessionCookieName)
}

func (s *Server) sessionCookieName() string {
	return s.wireCookieName(sessionCookieName)
}

func (s *Server) hasSessionCookie(r *http.Request) bool {
	_, err := r.Cookie(s.sessionCookieName())
	return err == nil
}

func (s *Server) sessionFromRequest(r *http.Request) (sessionRecord, bool) {
	cookie, err := r.Cookie(s.sessionCookieName())
	if err != nil || cookie.Value == "" {
		return sessionRecord{}, false
	}
	return s.sessions.session(cookie.Value)
}

func (s *Server) setCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     s.wireCookieName(name),
		Value:    value,
		Path:     "/",
		Secure:   s.scheme() != SchemeHTTP,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   maxAge,
	})
}

func (s *Server) setSessionCookie(w http.ResponseWriter, id string, maxAge int) {
	s.setCookie(w, sessionCookieName, id, maxAge)
}

func (s *Server) setPreSessionCookie(w http.ResponseWriter, id string, maxAge int) {
	s.setCookie(w, preSessionCookieName, id, maxAge)
}

func (s *Server) clearCookie(w http.ResponseWriter, name string) {
	s.setCookie(w, name, "", -1)
}

func (s *Server) ensurePreSession(w http.ResponseWriter, r *http.Request) (string, string) {
	if cookie, err := r.Cookie(s.preSessionCookieName()); err == nil {
		if csrf, ok := s.sessions.preSession(cookie.Value); ok {
			return cookie.Value, csrf
		}
	}
	id, csrf, err := s.sessions.newPreSession()
	if err != nil {
		return "", ""
	}
	s.setPreSessionCookie(w, id, int(s.cfg.PreSessionTTL/time.Second))
	return id, csrf
}

func (s *Server) renderTemplate(w http.ResponseWriter, status int, tmpl *template.Template, data any) {
	var buffer bytes.Buffer
	if err := tmpl.Execute(&buffer, data); err != nil {
		fmt.Fprintf(s.cfg.Stderr, "[web] template render failed: %v\n", err)
		writeTextError(w, http.StatusInternalServerError, "internal error")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buffer.Bytes())
}

func (s *Server) renderLogin(w http.ResponseWriter, r *http.Request, status int, csrf, message string) {
	if csrf == "" {
		_, csrf = s.ensurePreSession(w, r)
	}
	s.renderTemplate(w, status, s.loginTmpl, loginPageData{CSRF: csrf, Error: message})
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if session, ok := s.sessionFromRequest(r); ok {
		overview := s.collectOverview(false)
		shell := shellViewFromOverview(overview)
		if s.updates != nil {
			s.updates.applyShell(&shell)
		}
		s.renderTemplate(w, http.StatusOK, s.overviewTmpl, overviewPageData{
			Overview: overview,
			Shell:    shell,
			CSRF:     session.csrfToken,
			Now:      s.cfg.Now(),
		})
		return
	}
	if s.hasSessionCookie(r) {
		s.clearCookie(w, sessionCookieName)
	}
	_, csrf := s.ensurePreSession(w, r)
	s.renderTemplate(w, http.StatusOK, s.loginTmpl, loginPageData{CSRF: csrf})
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	if r.RemoteAddr == "" {
		return "unknown"
	}
	return r.RemoteAddr
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maximumFormBytes)
	if err := r.ParseForm(); err != nil {
		writeTextError(w, http.StatusBadRequest, "bad request")
		return
	}
	preCookie, err := r.Cookie(s.preSessionCookieName())
	if err != nil || preCookie.Value == "" {
		writeTextError(w, http.StatusForbidden, "forbidden")
		return
	}
	preCSRF, ok := s.sessions.preSession(preCookie.Value)
	if !ok || !secureEqual(preCSRF, r.PostForm.Get("csrf_token")) {
		writeTextError(w, http.StatusForbidden, "forbidden")
		return
	}
	ip := clientIP(r)
	attempt, allowed, retryAfter := s.sessions.beginLoginAttempt(ip)
	if !allowed {
		seconds := int(math.Ceil(retryAfter.Seconds()))
		if seconds < 1 {
			seconds = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		s.renderLogin(w, r, http.StatusTooManyRequests, preCSRF, fmt.Sprintf("尝试次数过多，请 %d 秒后重试。", seconds))
		return
	}
	password := r.PostForm.Get("password")
	if len(password) > maximumPasswordBytes {
		password = ""
	}
	if !s.verifyPassword(password) {
		s.sessions.finishLoginFailure(attempt)
		s.renderLogin(w, r, http.StatusUnauthorized, preCSRF, "管理凭据不正确，请重新输入。")
		return
	}
	id, csrf, exchanged, err := s.sessions.exchangePreSession(preCookie.Value)
	if err != nil {
		s.sessions.cancelLoginAttempt(attempt)
		writeTextError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !exchanged {
		s.sessions.cancelLoginAttempt(attempt)
		writeTextError(w, http.StatusForbidden, "forbidden")
		return
	}
	s.sessions.finishLoginSuccess(attempt)
	// Rotation: a new login always destroys any previous session and issues a
	// fresh 256-bit session ID plus a new bound CSRF token.
	if existing, err := r.Cookie(s.sessionCookieName()); err == nil {
		s.sessions.deleteSession(existing.Value)
		s.confirm.DeleteSession(existing.Value)
	}
	_ = csrf
	s.setSessionCookie(w, id, int(s.cfg.SessionMax/time.Second))
	s.clearCookie(w, preSessionCookieName)
	w.Header().Set("Location", "/")
	w.WriteHeader(http.StatusSeeOther)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	session, ok := s.sessionFromRequest(r)
	if !ok {
		// A browser submitting the logout form after the session expired is
		// returned to the management verification page. Expired API requests
		// keep their 401 response.
		if s.hasSessionCookie(r) {
			s.clearCookie(w, sessionCookieName)
		}
		s.clearCookie(w, preSessionCookieName)
		w.Header().Set("Location", "/")
		w.WriteHeader(http.StatusSeeOther)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maximumFormBytes)
	if err := r.ParseForm(); err != nil {
		writeTextError(w, http.StatusBadRequest, "bad request")
		return
	}
	if !secureEqual(session.csrfToken, r.PostForm.Get("csrf_token")) {
		writeTextError(w, http.StatusForbidden, "forbidden")
		return
	}
	s.sessions.deleteSession(session.id)
	s.confirm.DeleteSession(session.id)
	s.clearCookie(w, sessionCookieName)
	s.clearCookie(w, preSessionCookieName)
	w.Header().Set("Location", "/")
	w.WriteHeader(http.StatusSeeOther)
}

func (s *Server) handleOverviewAPI(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.sessionFromRequest(r); !ok {
		if s.hasSessionCookie(r) {
			s.clearCookie(w, sessionCookieName)
		}
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(s.collectOverview(true))
}

func (s *Server) handleOverviewCLIAPI(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.sessionFromRequest(r); !ok {
		if s.hasSessionCookie(r) {
			s.clearCookie(w, sessionCookieName)
		}
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	name := r.PathValue("name")
	known := false
	for _, candidate := range cliNames {
		if candidate == name {
			known = true
			break
		}
	}
	if !known {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(probeCLI(s.cfg.withDefaults(), name))
}

// handleSyncRedirect preserves the legacy /sync entry (including ?result=1)
// by redirecting to the standalone Harness sync flow.
func (s *Server) handleSyncRedirect(w http.ResponseWriter, r *http.Request) {
	target := "/harness/sync"
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	http.Redirect(w, r, target, http.StatusFound)
}

func (s *Server) handleHarnessSyncPage(w http.ResponseWriter, r *http.Request) {
	session, ok := s.sessionFromRequest(r)
	if !ok {
		if s.hasSessionCookie(r) {
			s.clearCookie(w, sessionCookieName)
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	view := s.runtime.syncPageView(session.id)
	s.renderTemplate(w, http.StatusOK, s.syncTmpl, syncPageData{
		View:       view,
		Shell:      s.shellForHarness(),
		CSRF:       session.csrfToken,
		Now:        s.cfg.Now(),
		OpenResult: r.URL.Query().Get("result") == "1",
	})
}

func (s *Server) handleSyncPage(w http.ResponseWriter, r *http.Request) {
	session, ok := s.sessionFromRequest(r)
	if !ok {
		if s.hasSessionCookie(r) {
			s.clearCookie(w, sessionCookieName)
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	view := s.runtime.syncPageView(session.id)
	s.renderTemplate(w, http.StatusOK, s.syncTmpl, syncPageData{
		View:       view,
		Shell:      s.shellForSync(),
		CSRF:       session.csrfToken,
		Now:        s.cfg.Now(),
		OpenResult: r.URL.Query().Get("result") == "1",
	})
}

// ServeContext runs the configured HTTP or HTTPS listener until ctx is
// cancelled. Missing or invalid admin material is handled by RunServe (listener
// closed); callers here always have a validated certificate (HTTPS only) and
// digest. It does not start the update scheduler or runtime startup; only
// RunServe wires those through serveContext's onReady callback.
func (s *Server) ServeContext(ctx context.Context) error {
	return s.serveContext(ctx, nil)
}

const (
	adminServerReadHeaderTimeout = 5 * time.Second
	adminServerReadTimeout       = 10 * time.Second
	// Longest admin operation is a version apply (5-minute context); keep the
	// response write window wide enough to always deliver the final JSON status
	// instead of cutting long npm/corepack repairs off at 30 seconds.
	adminServerWriteTimeout = 6 * time.Minute
	adminServerIdleTimeout  = 60 * time.Second
)

func newAdminHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: adminServerReadHeaderTimeout,
		ReadTimeout:       adminServerReadTimeout,
		WriteTimeout:      adminServerWriteTimeout,
		IdleTimeout:       adminServerIdleTimeout,
	}
}

func (s *Server) serveContext(ctx context.Context, onReady func()) error {
	listener, err := net.Listen("tcp", s.cfg.ListenAddr)
	if err != nil {
		return err
	}
	scheme := s.scheme()
	server := newAdminHTTPServer(s.handler)
	if scheme == SchemeHTTPS {
		server.TLSConfig = &tls.Config{Certificates: []tls.Certificate{s.cert}, MinVersion: tls.VersionTLS12}
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = server.Shutdown(shutdownCtx)
		case <-done:
		}
	}()
	fmt.Fprintf(s.cfg.Stderr, "[web] admin server listening on %s://%s\n", scheme, listener.Addr().String())
	errCh := make(chan error, 1)
	go func() {
		if scheme == SchemeHTTP {
			errCh <- server.Serve(listener)
			return
		}
		errCh <- server.ServeTLS(listener, "", "")
	}()
	if onReady != nil {
		// The listener is already bound before startup work begins, so the
		// admin page stays reachable while auto login/daemon/render run.
		go onReady()
	}
	err = <-errCh
	close(done)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// startRuntimeStartup launches supervision, Magpie startup rendering and
// restart tool sync reconciliation without blocking the admin listener. The
// reconcile pass waits for startupAuto and startupMagpieRender to finish (or
// service cancellation) so its own write/render locks cannot collide with the
// supervised startup work.
func startRuntimeStartup(runtime *RuntimeController, ctx context.Context) {
	runtime.ensureHarnessContainerStart()
	if _, err := ensureHarnessInitialized(runtime.cfg.withDefaults()); err != nil {
		fmt.Fprintf(runtime.cfg.Stderr, "[web] harness init: %v\n", err)
	}
	autoDone := make(chan struct{})
	go func() {
		defer close(autoDone)
		runtime.startupAuto()
	}()
	renderDone := make(chan struct{})
	go func() {
		defer close(renderDone)
		runtime.startupMagpieRender()
	}()
	go func() {
		for _, done := range []chan struct{}{autoDone, renderDone} {
			select {
			case <-done:
			case <-ctx.Done():
				return
			case <-runtime.rootContext().Done():
				return
			}
		}
		if ctx.Err() != nil || runtime.rootContext().Err() != nil || runtime.shutting.Load() {
			return
		}
		runtime.startupSyncReconcile()
		if ctx.Err() == nil && runtime.rootContext().Err() == nil && !runtime.shutting.Load() {
			runtime.recordHarnessStartup(runtime.harnessStartupTrigger())
		}
	}()
}

// serveWithContext runs the admin listener plus Multica connection/login/
// daemon management (with the shared runtime lock), bounded daemon shutdown
// and startup Magpie tool rendering (Claude keys skipped). Tool sync stays for
// a later segment. When the
// certificate or password digest is missing/invalid the listener stays closed
// (a log line is written) while the process remains alive so daemon shutdown
// and retry guidance remain available.
func serveWithContext(ctx context.Context, cfg Config) int {
	cfg = cfg.withDefaults()
	srv, err := New(cfg)
	if err != nil {
		fmt.Fprintf(cfg.Stderr, "[web] admin listener disabled: %v\n", err)
		// Supervision does not depend on the admin listener: login/daemon
		// startup runs from the runtime lock, marker and state snapshot only.
		_, runtime, _ := newRuntimeCore(cfg, false)
		startRuntimeStartup(runtime, ctx)
		<-ctx.Done()
		runtime.close()
		return 0
	}
	stopDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			srv.Close()
		case <-stopDone:
		}
	}()
	defer close(stopDone)
	defer srv.Close()
	// Start supervision only after the listener is bound and accepting. A
	// bind failure returns before any automatic login/daemon/render work
	// starts, and the admin page stays reachable while startup rendering runs.
	onReady := func() {
		if srv.updates != nil {
			go srv.updates.Run(ctx)
		}
		startRuntimeStartup(srv.runtime, ctx)
	}
	if err := srv.serveContext(ctx, onReady); err != nil {
		fmt.Fprintf(cfg.Stderr, "[web] admin server error: %v\n", err)
		return 1
	}
	return 0
}

// RunServe is the `runtime-manager serve` entry point.
func RunServe(cfg Config) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serveWithContext(ctx, cfg)
}

// RunInit is the `runtime-manager web-init` entry point. It fills missing
// host-side password/digest/master key files and the TLS certificate/key pair
// without ever printing secret values or overwriting existing files. With
// --rotate-admin-password it explicitly replaces only the admin password and
// digest with a fresh pair. serve reads the digest only at startup, so until
// the admin service is restarted the old password remains valid, the new
// password is not active yet and existing sessions stay valid; restarting
// activates the new pair and invalidates those sessions.
func RunInit(cfg Config, args []string) int {
	cfg = cfg.withDefaults()
	hostDir := "/host-web"
	if value := os.Getenv("MULTICA_WEB_HOST_DIR"); value != "" {
		hostDir = value
	}
	secretsDir := "/host-secrets"
	if value := os.Getenv("MULTICA_WEB_HOST_SECRETS_DIR"); value != "" {
		secretsDir = value
	}
	tlsDir := "/host-tls"
	if value := os.Getenv("MULTICA_WEB_HOST_TLS_DIR"); value != "" {
		tlsDir = value
	}
	stateDir := "/host-state"
	if value := os.Getenv("MULTICA_WEB_HOST_STATE_DIR"); value != "" {
		stateDir = value
	}
	rotate := false
	rotateCert := false
	for index := 0; index < len(args); index++ {
		switch args[index] {
		case "--host-dir", "--secrets-dir", "--tls-dir", "--state-dir":
			if index+1 >= len(args) {
				fmt.Fprintf(cfg.Stderr, "web-init: %s requires a value\n", args[index])
				return 2
			}
			value := args[index+1]
			index++
			switch args[index-1] {
			case "--host-dir":
				hostDir = value
			case "--secrets-dir":
				secretsDir = value
			case "--tls-dir":
				tlsDir = value
			case "--state-dir":
				stateDir = value
			}
		case "--rotate-admin-password":
			rotate = true
		case "--rotate-certificate", "--reissue-certificate":
			rotateCert = true
		case "-h", "--help":
			fmt.Fprintln(cfg.Stdout, "usage: runtime-manager web-init [--host-dir DIR] [--secrets-dir DIR] [--tls-dir DIR] [--state-dir DIR] [--rotate-admin-password] [--rotate-certificate]")
			return 0
		default:
			fmt.Fprintf(cfg.Stderr, "web-init: unknown argument %q\n", args[index])
			return 2
		}
	}
	layout := InitLayout{HostDir: hostDir, SecretsDir: secretsDir, TLSDir: tlsDir, StateDir: stateDir}
	if rotateCert {
		if err := RotateAdminCertificate(cfg, layout); err != nil {
			fmt.Fprintf(cfg.Stderr, "web-init: %v\n", err)
			return 1
		}
		fmt.Fprintf(cfg.Stdout, "web-init: admin certificate and key rotated with loopback and MULTICA_WEB_ALLOWED_HOSTS SANs\n")
		fmt.Fprintf(cfg.Stdout, "web-init: restart the admin service to load the new certificate, for example:\n")
		fmt.Fprintf(cfg.Stdout, "web-init:   docker compose -f docker-compose.yml -f docker-compose.web.yml up -d --force-recreate runtime\n")
	}
	if rotate {
		if err := RotateAdminPassword(cfg, layout); err != nil {
			fmt.Fprintf(cfg.Stderr, "web-init: %v\n", err)
			return 1
		}
		fmt.Fprintf(cfg.Stdout, "web-init: admin password and digest rotated\n")
		fmt.Fprintf(cfg.Stdout, "web-init: the running admin service still verifies the old password and existing sessions remain valid, while the new password is not active yet, until the service restarts\n")
		fmt.Fprintf(cfg.Stdout, "web-init: restart the admin service to activate the new password and invalidate existing sessions, for example:\n")
		fmt.Fprintf(cfg.Stdout, "web-init:   docker compose -f docker-compose.yml -f docker-compose.web.yml up -d --force-recreate runtime\n")
		fmt.Fprintf(cfg.Stdout, "web-init: if rotation was interrupted between the password and digest writes, the pair may not match; run web-init --rotate-admin-password again\n")
	} else if !rotateCert {
		if err := InitializeSecrets(cfg, layout); err != nil {
			fmt.Fprintf(cfg.Stderr, "web-init: %v\n", err)
			return 1
		}
	}
	fmt.Fprintf(cfg.Stdout, "web-init: host password file %s\n", filepath.Join(hostDir, "admin-password.txt"))
	fmt.Fprintf(cfg.Stdout, "web-init: admin digest file %s\n", filepath.Join(secretsDir, "web_admin_digest"))
	fmt.Fprintf(cfg.Stdout, "web-init: master key file %s\n", filepath.Join(secretsDir, "web_master"))
	fmt.Fprintf(cfg.Stdout, "web-init: certificate file %s\n", filepath.Join(tlsDir, "admin.crt"))
	fmt.Fprintf(cfg.Stdout, "web-init: private key file %s\n", filepath.Join(tlsDir, "admin.key"))
	fmt.Fprintf(cfg.Stdout, "web-init: state directory %s\n", stateDir)
	return 0
}
