package web

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestVersionNormalizationAndComparison(t *testing.T) {
	cases := []struct {
		left, right string
		want        int
	}{
		{"1.0.9", "1.0.10", -1},
		{"1.0.10", "1.0.9", 1},
		{"1.0.9", "1.0.9", 0},
		{"v1.2.3", "1.2.3", 0},
		{"1.10.0", "1.9.9", 1},
	}
	for _, tc := range cases {
		got, ok := compareVersions(tc.left, tc.right)
		if !ok || got != tc.want {
			t.Fatalf("compareVersions(%q,%q) = %d,%v want %d,true", tc.left, tc.right, got, ok, tc.want)
		}
	}
	if got := normalizeCurrentVersion("v1.0.8"); got != "1.0.8" {
		t.Fatalf("normalizeCurrentVersion(v1.0.8) = %q", got)
	}
	if got := normalizeCurrentVersion("dev"); got != "" {
		t.Fatalf("normalizeCurrentVersion(dev) = %q want empty", got)
	}
	if got := normalizeCurrentVersion("1.0.8-beta"); got != "" {
		t.Fatalf("normalizeCurrentVersion(prerelease) = %q want empty", got)
	}
	if got := VersionLabel(""); got != "dev" {
		t.Fatalf("VersionLabel(empty) = %q", got)
	}
	if got := VersionLabel("1.0.8"); got != "v1.0.8" {
		t.Fatalf("VersionLabel(1.0.8) = %q", got)
	}
	validTags := []string{"v1.0.9", "v1.0.10", "v0.0.1"}
	for _, tag := range validTags {
		if version, ok := parseReleaseTag(tag); !ok || "v"+version != tag {
			t.Fatalf("parseReleaseTag(%q) = %q,%v", tag, version, ok)
		}
	}
	invalidTags := []string{"1.0.9", "v1.0", "v1.0.9-rc.1", "v1.0.9+build", "vv1.0.9", "latest", ""}
	for _, tag := range invalidTags {
		if version, ok := parseReleaseTag(tag); ok {
			t.Fatalf("parseReleaseTag(%q) accepted as %q", tag, version)
		}
	}
}

func TestUpdateDefaultsHourlyWithMinuteRetryAndThreeRetries(t *testing.T) {
	cfg := Config{}.withDefaults()
	if cfg.UpdateInterval != time.Hour {
		t.Fatalf("UpdateInterval = %v want 1h", cfg.UpdateInterval)
	}
	if cfg.UpdateRetryDelay != time.Minute {
		t.Fatalf("UpdateRetryDelay = %v want 1m", cfg.UpdateRetryDelay)
	}
	if cfg.UpdateMaxRetries != 3 {
		t.Fatalf("UpdateMaxRetries = %d want 3", cfg.UpdateMaxRetries)
	}
	if cfg.UpdateRequestTimeout <= 0 {
		t.Fatalf("UpdateRequestTimeout = %v want positive", cfg.UpdateRequestTimeout)
	}
}

func TestUpdateSnapshotUpdateAvailability(t *testing.T) {
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	cfg := Config{
		Version: "1.0.9",
		DataDir: t.TempDir(),
		Home:    t.TempDir(),
		Now:     func() time.Time { return now },
	}.withDefaults()
	manager := newWebUpdateManager(cfg)
	manager.latest = "1.0.10"
	manager.hasChecked = true
	manager.checkedAt = now
	view := manager.snapshot()
	if !view.UpdateAvailable || view.LatestVersion != "1.0.10" {
		t.Fatalf("view = %+v want update available 1.0.10", view)
	}
	if view.VersionLabel != "v1.0.9" || !view.VersionKnown {
		t.Fatalf("view version fields = %+v", view)
	}

	manager.latest = "1.0.9"
	if view := manager.snapshot(); view.UpdateAvailable {
		t.Fatalf("same version reported update available: %+v", view)
	}
	manager.latest = "1.0.8"
	if view := manager.snapshot(); view.UpdateAvailable {
		t.Fatalf("lower version reported update available: %+v", view)
	}

	devCfg := Config{Version: "dev", DataDir: t.TempDir(), Home: t.TempDir()}.withDefaults()
	devManager := newWebUpdateManager(devCfg)
	devManager.latest = "1.0.10"
	devManager.hasChecked = true
	devView := devManager.snapshot()
	if devView.VersionKnown || devView.UpdateAvailable || devView.VersionLabel != "dev" {
		t.Fatalf("dev view = %+v want unknown version and no update", devView)
	}
}

func TestUpdateCheckRetriesThreeTimesAfterFirstFailure(t *testing.T) {
	var mu sync.Mutex
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		n := requests
		mu.Unlock()
		if n < 4 {
			http.Error(w, "temporary failure", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"tag_name":"v1.0.10","draft":false,"prerelease":false,"assets":[]}`)
	}))
	defer srv.Close()

	cfg := Config{
		Version:              "1.0.9",
		DataDir:              t.TempDir(),
		Home:                 t.TempDir(),
		ReleaseAPIURL:        srv.URL,
		UpdateHTTPClient:     srv.Client(),
		UpdateRequestTimeout: time.Second,
	}.withDefaults()
	manager := newWebUpdateManager(cfg)
	var delays []time.Duration
	manager.sleep = func(ctx context.Context, delay time.Duration) error {
		delays = append(delays, delay)
		return nil
	}
	if !manager.runCheck(context.Background()) {
		t.Fatal("runCheck failed, want success on 4th attempt")
	}
	if requests != 4 {
		t.Fatalf("requests = %d want 4 (initial + 3 retries)", requests)
	}
	if len(delays) != 3 {
		t.Fatalf("retry delays = %d want 3", len(delays))
	}
	for index, delay := range delays {
		if delay != time.Minute {
			t.Fatalf("retry delay[%d] = %v want 1m", index, delay)
		}
	}
	view := manager.snapshot()
	if !view.UpdateAvailable || view.LatestVersion != "1.0.10" {
		t.Fatalf("view = %+v want update available 1.0.10", view)
	}
}

func TestUpdateCheckAllAttemptsFailKeepsLastSuccess(t *testing.T) {
	var mu sync.Mutex
	requests := 0
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		shouldFail := fail
		mu.Unlock()
		if shouldFail {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"tag_name":"v1.0.10","draft":false,"prerelease":false,"assets":[]}`)
	}))
	defer srv.Close()
	now := time.Date(2026, 12, 30, 11, 0, 0, 0, time.UTC)
	cfg := Config{
		Version:              "1.0.9",
		DataDir:              t.TempDir(),
		Home:                 t.TempDir(),
		Now:                  func() time.Time { return now },
		ReleaseAPIURL:        srv.URL,
		UpdateHTTPClient:     srv.Client(),
		UpdateRequestTimeout: time.Second,
	}.withDefaults()
	manager := newWebUpdateManager(cfg)
	var delays []time.Duration
	manager.sleep = func(ctx context.Context, delay time.Duration) error {
		delays = append(delays, delay)
		return nil
	}
	if !manager.runCheck(context.Background()) {
		t.Fatal("first check failed")
	}
	first := manager.snapshot()
	mu.Lock()
	fail = true
	requests = 0
	mu.Unlock()
	now = now.Add(time.Hour)
	if manager.runCheck(context.Background()) {
		t.Fatal("full failure round reported success")
	}
	mu.Lock()
	gotRequests := requests
	mu.Unlock()
	if gotRequests != 4 {
		t.Fatalf("failed round requests = %d want 4", gotRequests)
	}
	if len(delays) != 3 {
		t.Fatalf("failed round retry delays = %d want 3", len(delays))
	}
	second := manager.snapshot()
	if !second.UpdateAvailable || second.LatestVersion != "1.0.10" || second.CheckedAt != first.CheckedAt {
		t.Fatalf("last successful result not retained: first=%+v second=%+v", first, second)
	}
}

func TestUpdateCheckRejectsDraftPrereleaseAndBadTags(t *testing.T) {
	payloads := []string{
		`{"tag_name":"v1.0.10","draft":true,"prerelease":false,"assets":[]}`,
		`{"tag_name":"v1.0.10","draft":false,"prerelease":true,"assets":[]}`,
		`{"tag_name":"1.0.10","draft":false,"prerelease":false,"assets":[]}`,
		`{"tag_name":"v1.0.10-rc.1","draft":false,"prerelease":false,"assets":[]}`,
	}
	for _, payload := range payloads {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, payload)
		}))
		cfg := Config{
			Version:              "1.0.9",
			DataDir:              t.TempDir(),
			Home:                 t.TempDir(),
			ReleaseAPIURL:        srv.URL,
			UpdateHTTPClient:     srv.Client(),
			UpdateRequestTimeout: time.Second,
		}.withDefaults()
		manager := newWebUpdateManager(cfg)
		manager.sleep = func(ctx context.Context, delay time.Duration) error { return nil }
		if manager.runCheck(context.Background()) {
			srv.Close()
			t.Fatalf("payload %s accepted as valid release", payload)
		}
		view := manager.snapshot()
		if view.LatestVersion != "" || view.UpdateAvailable {
			srv.Close()
			t.Fatalf("payload %s produced view %+v", payload, view)
		}
		srv.Close()
	}
}

func TestUpdateSchedulerChecksImmediatelyAndPeriodically(t *testing.T) {
	hits := make(chan struct{}, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case hits <- struct{}{}:
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"tag_name":"v1.0.10","draft":false,"prerelease":false,"assets":[]}`)
	}))
	defer srv.Close()
	cfg := Config{
		Version:              "1.0.9",
		DataDir:              t.TempDir(),
		Home:                 t.TempDir(),
		UpdateInterval:       30 * time.Millisecond,
		ReleaseAPIURL:        srv.URL,
		UpdateHTTPClient:     srv.Client(),
		UpdateRequestTimeout: time.Second,
	}.withDefaults()
	manager := newWebUpdateManager(cfg)
	manager.sleep = func(ctx context.Context, delay time.Duration) error { return nil }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		manager.Run(ctx)
		close(done)
	}()
	for index := 0; index < 2; index++ {
		select {
		case <-hits:
		case <-time.After(3 * time.Second):
			cancel()
			t.Fatalf("timed out waiting for scheduler check %d", index+1)
		}
	}
	// A second scheduler on the same instance must not start a parallel loop.
	manager.Run(ctx)
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("scheduler did not stop on cancel")
	}
}

func TestWebVersionAPIPollingDoesNotExtendIdleSession(t *testing.T) {
	env := newTestEnv(t)
	env.cfg.Version = "1.0.8"
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	session, _ := loginSession(t, srv)
	env.clock.Advance(20 * time.Minute)
	rec := performRequest(srv, http.MethodGet, "/api/web/version", nil, nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("version API at 20m status = %d body=%s", rec.Code, rec.Body.String())
	}
	var view webVersionView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode version API: %v", err)
	}
	if view.VersionLabel != "v1.0.8" || !view.VersionKnown {
		t.Fatalf("version API view = %+v", view)
	}
	// Polling must not have touched lastSeen, so 31 minutes after login the
	// session is idle-expired even though the poll happened at 20 minutes.
	env.clock.Advance(11 * time.Minute)
	rec = performRequest(srv, http.MethodGet, "/api/web/version", nil, nil, session)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("version API after idle deadline status = %d want 401 body=%s", rec.Code, rec.Body.String())
	}
}

func TestAllPageTemplatesRenderSidebarVersionSlot(t *testing.T) {
	for _, name := range []string{"overview", "multica", "magpie", "harness", "sync"} {
		raw, err := webAssets.ReadFile("templates/" + name + ".html")
		if err != nil {
			t.Fatalf("read template %s: %v", name, err)
		}
		text := string(raw)
		for _, needle := range []string{
			`class="sideinfo-status"><i class="led {{.Shell.StatusTone}}"></i>{{.Shell.StatusLabel}} · {{.Shell.Uptime}}</span>`,
			`class="web-version-row"`,
			`id="web-version-line"`,
			`id="web-check-btn"`,
			`id="web-check-status"`,
			`id="web-upgrade-btn"`,
			`id="web-upgrade-dialog"`,
			`id="web-upgrade-dialog-title"`,
			`id="web-upgrade-dialog-confirm"`,
			`id="web-upgrade-dialog-cancel"`,
		} {
			if !strings.Contains(text, needle) {
				t.Fatalf("template %s missing %s", name, needle)
			}
		}
		if strings.Contains(text, "web-upgrade-note") {
			t.Fatalf("template %s still has inline upgrade note", name)
		}
		rowIndex := strings.Index(text, `class="web-version-row"`)
		rowEnd := strings.Index(text[rowIndex:], `</div><span class="web-check-status"`)
		versionIndex := strings.Index(text, `id="web-version-line"`)
		checkIndex := strings.Index(text, `id="web-check-btn"`)
		buttonIndex := strings.Index(text, `id="web-upgrade-btn"`)
		if rowIndex < 0 || rowEnd < 0 || versionIndex < rowIndex || checkIndex < versionIndex || buttonIndex < checkIndex || buttonIndex > rowIndex+rowEnd {
			t.Fatalf("template %s version, check, and upgrade controls are not in the same row", name)
		}
		if versionIndex < strings.Index(text, `{{.Shell.Uptime}}`) {
			t.Fatalf("template %s version row is not below uptime", name)
		}
		if rowIndex > strings.Index(text, "退出管理") {
			t.Fatalf("template %s version block is not above logout", name)
		}
	}

	env := newTestEnv(t)
	env.cfg.Version = "1.0.8"
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv.updates.mu.Lock()
	srv.updates.latest = "1.0.9"
	srv.updates.hasChecked = true
	srv.updates.checkedAt = env.clock.Now()
	srv.updates.mu.Unlock()
	session, _ := loginSession(t, srv)
	rec := performRequest(srv, http.MethodGet, "/", nil, nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, needle := range []string{`id="web-version-line">v1.0.8</span>`, "升级至 v1.0.9", `id="web-check-btn"`, `id="web-upgrade-btn"`, `id="web-upgrade-dialog"`} {
		if !strings.Contains(body, needle) {
			t.Fatalf("overview body missing %q", needle)
		}
	}
	if strings.Contains(body, "web-upgrade-note") {
		t.Fatal("overview body still renders inline upgrade note")
	}
}

func performJSONRequest(t *testing.T, s *Server, method, path, body, csrf string, session *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	target := s.scheme() + "://127.0.0.1:18443" + path
	req := httptest.NewRequest(method, target, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Origin", s.scheme()+"://127.0.0.1:18443")
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	req.AddCookie(session)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestWebVersionCheckAPIRequiresSessionCSRFAndUpdatesSnapshot(t *testing.T) {
	env := newTestEnv(t)
	env.cfg.Version = "1.0.9"
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	failCheck := false
	srv.updates.fetchRelease = func(ctx context.Context) (releaseInfo, error) {
		calls++
		if failCheck {
			return releaseInfo{}, errors.New("检查更新超时")
		}
		return releaseInfo{Version: "1.0.10"}, nil
	}
	session, _ := loginSession(t, srv)
	csrf := overviewCSRF(t, srv, session)
	// GET /api/web/version stays cache-only and never reaches GitHub.
	rec := performRequest(srv, http.MethodGet, "/api/web/version", nil, nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET cached version status = %d", rec.Code)
	}
	if calls != 0 {
		t.Fatalf("cached version GET triggered %d release checks", calls)
	}
	if rec := performJSONRequest(t, srv, http.MethodPost, "/api/web/version/check", "{}", "", session); rec.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF check status = %d want 403", rec.Code)
	}
	if rec := performRequest(srv, http.MethodPost, "/api/web/version/check", nil, map[string]string{
		"Origin": srv.scheme() + "://127.0.0.1:18443", "Content-Type": "application/json",
	}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated check status = %d want 401", rec.Code)
	}
	if calls != 0 {
		t.Fatalf("rejected check requests reached GitHub %d times", calls)
	}
	rec = performJSONRequest(t, srv, http.MethodPost, "/api/web/version/check", "{}", csrf, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("manual check status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		OK    bool           `json:"ok"`
		Error string         `json:"error"`
		View  webVersionView `json:"view"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode check response: %v", err)
	}
	if !payload.OK || calls != 1 || !payload.View.UpdateAvailable || payload.View.LatestVersion != "1.0.10" {
		t.Fatalf("manual check payload = %+v calls=%d", payload, calls)
	}
	failCheck = true
	rec = performJSONRequest(t, srv, http.MethodPost, "/api/web/version/check", "{}", csrf, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("failed manual check status = %d body=%s", rec.Code, rec.Body.String())
	}
	payload.OK = true
	payload.Error = ""
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode failed check response: %v", err)
	}
	if payload.OK || payload.Error != "检查更新超时" || !payload.View.UpdateAvailable || payload.View.LatestVersion != "1.0.10" {
		t.Fatalf("failed manual check payload = %+v", payload)
	}
}

func TestWebVersionCheckNowRejectsConcurrentCheck(t *testing.T) {
	cfg := Config{Version: "1.0.9", DataDir: t.TempDir(), Home: t.TempDir()}.withDefaults()
	manager := newWebUpdateManager(cfg)
	started := make(chan struct{})
	release := make(chan struct{})
	manager.fetchRelease = func(ctx context.Context) (releaseInfo, error) {
		close(started)
		<-release
		return releaseInfo{Version: "1.0.10"}, nil
	}
	done := make(chan error, 1)
	go func() {
		done <- manager.checkNow(context.Background())
	}()
	<-started
	if err := manager.checkNow(context.Background()); !errors.Is(err, errUpdateCheckInProgress) {
		t.Fatalf("concurrent checkNow error = %v want errUpdateCheckInProgress", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("first checkNow error = %v", err)
	}
	if view := manager.snapshot(); !view.UpdateAvailable || view.LatestVersion != "1.0.10" {
		t.Fatalf("snapshot after manual check = %+v", view)
	}
}

func TestUpgradeRejectedInContainerMode(t *testing.T) {
	var releaseHits atomic.Int32
	release := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		releaseHits.Add(1)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	defer release.Close()
	env := newTestEnv(t)
	env.cfg.Version = "1.0.8"
	env.cfg.NativeMode = false
	env.cfg.ReleaseAPIURL = release.URL
	env.cfg.UpdateHTTPClient = release.Client()
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	session, _ := loginSession(t, srv)
	csrf := overviewCSRF(t, srv, session)
	rec := performJSONRequest(t, srv, http.MethodPost, "/api/web/upgrade", "{}", csrf, session)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("container upgrade status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["error"] != containerUpgradeMessage {
		t.Fatalf("container upgrade error = %q want %q", payload["error"], containerUpgradeMessage)
	}
	if releaseHits.Load() != 0 {
		t.Fatalf("container mode contacted release API %d times", releaseHits.Load())
	}
	// Missing CSRF and missing session are rejected before any upgrade work.
	if rec := performJSONRequest(t, srv, http.MethodPost, "/api/web/upgrade", "{}", "", session); rec.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF status = %d", rec.Code)
	}
}

func TestUpgradeResultIsConsumedOnceAfterRelogin(t *testing.T) {
	cases := []webUpgradeRecord{
		{
			Status:        upgradeRecordSuccess,
			TargetVersion: "1.0.10",
			OldVersion:    "1.0.9",
			Message:       "已升级至 v1.0.10",
		},
		{
			Status:        upgradeRecordFailed,
			TargetVersion: "1.0.10",
			OldVersion:    "1.0.9",
			Message:       "新版本启动校验失败：新版本服务未就绪；已切回 v1.0.9 并重启服务",
		},
	}
	for _, record := range cases {
		t.Run(record.Status, func(t *testing.T) {
			env := newTestEnv(t)
			env.cfg.Version = "1.0.10"
			env.cfg.NativeMode = true
			srv, err := New(env.cfg)
			if err != nil {
				t.Fatal(err)
			}
			record.At = env.clock.Now().Format(time.RFC3339Nano)
			if err := writeUpgradeRecord(env.cfg, record); err != nil {
				t.Fatal(err)
			}
			session, _ := loginSession(t, srv)
			csrf := overviewCSRF(t, srv, session)

			versionRec := performJSONRequest(t, srv, http.MethodGet, "/api/web/version", "", "", session)
			if versionRec.Code != http.StatusOK {
				t.Fatalf("version status = %d body=%s", versionRec.Code, versionRec.Body.String())
			}
			for _, forbidden := range []string{"upgrade_note", "upgrade_failed", "last_upgrade"} {
				if strings.Contains(versionRec.Body.String(), forbidden) {
					t.Fatalf("version API still exposes %s: %s", forbidden, versionRec.Body.String())
				}
			}

			if rec := performJSONRequest(t, srv, http.MethodPost, "/api/web/upgrade-result/consume", "{}", "", session); rec.Code != http.StatusForbidden {
				t.Fatalf("missing CSRF status = %d body=%s", rec.Code, rec.Body.String())
			}
			first := performJSONRequest(t, srv, http.MethodPost, "/api/web/upgrade-result/consume", "{}", csrf, session)
			if first.Code != http.StatusOK {
				t.Fatalf("first consume status = %d body=%s", first.Code, first.Body.String())
			}
			var firstPayload struct {
				OK     bool              `json:"ok"`
				Result *webUpgradeRecord `json:"result"`
			}
			if err := json.Unmarshal(first.Body.Bytes(), &firstPayload); err != nil {
				t.Fatal(err)
			}
			if !firstPayload.OK || firstPayload.Result == nil ||
				firstPayload.Result.Status != record.Status ||
				firstPayload.Result.TargetVersion != "1.0.10" ||
				firstPayload.Result.OldVersion != "1.0.9" ||
				firstPayload.Result.Message != record.Message {
				t.Fatalf("first consume payload = %+v body=%s", firstPayload, first.Body.String())
			}
			if _, err := os.Stat(upgradeRecordPath(env.cfg)); !os.IsNotExist(err) {
				t.Fatalf("upgrade record still exists after consume: %v", err)
			}
			second := performJSONRequest(t, srv, http.MethodPost, "/api/web/upgrade-result/consume", "{}", csrf, session)
			if second.Code != http.StatusOK {
				t.Fatalf("second consume status = %d body=%s", second.Code, second.Body.String())
			}
			var secondPayload struct {
				OK     bool              `json:"ok"`
				Result *webUpgradeRecord `json:"result"`
			}
			if err := json.Unmarshal(second.Body.Bytes(), &secondPayload); err != nil {
				t.Fatal(err)
			}
			if !secondPayload.OK || secondPayload.Result != nil {
				t.Fatalf("second consume payload = %+v body=%s", secondPayload, second.Body.String())
			}
		})
	}
}

func buildStandaloneArchive(t *testing.T, version, arch string, binary []byte, versionContent string) ([]byte, string) {
	t.Helper()
	root := fmt.Sprintf("multica-web-standalone-linux-%s-%s", arch, version)
	if versionContent == "" {
		versionContent = version + "\n"
	}
	var buffer bytes.Buffer
	gzipWriter := gzip.NewWriter(&buffer)
	tarWriter := tar.NewWriter(gzipWriter)
	writeFile := func(name string, mode int64, data []byte) {
		header := &tar.Header{Name: name, Mode: mode, Size: int64(len(data)), Typeflag: tar.TypeReg}
		if err := tarWriter.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := tarWriter.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(root+"/runtime-manager", 0o755, binary)
	writeFile(root+"/VERSION", 0o644, []byte(versionContent))
	if err := tarWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buffer.Bytes())
	return buffer.Bytes(), hex.EncodeToString(sum[:])
}

type upgradeFixture struct {
	env          *testEnv
	srv          *Server
	session      *http.Cookie
	csrf         string
	libDir       string
	dataDir      string
	release      *httptest.Server
	mu           sync.Mutex
	payload      []byte
	files        map[string][]byte
	releaseHits  int
	downloadHits int
	launchCount  int
	launchedPlan upgradePlan
	launchedPath string
}

func newUpgradeFixture(t *testing.T, configure func(cfg *Config)) *upgradeFixture {
	t.Helper()
	fixture := &upgradeFixture{files: map[string][]byte{}}
	env := newTestEnv(t)
	libDir := filepath.Join(env.dir, "lib")
	oldDir := filepath.Join(libDir, "1.0.9")
	if err := os.MkdirAll(oldDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldDir, "runtime-manager"), []byte("#!/bin/sh\necho v1.0.9\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("1.0.9", filepath.Join(libDir, "current")); err != nil {
		t.Fatal(err)
	}
	release := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		if r.URL.Path == "/release" {
			fixture.releaseHits++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(fixture.payload)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/download/") {
			fixture.downloadHits++
			name := strings.TrimPrefix(r.URL.Path, "/download/")
			data, ok := fixture.files[name]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(data)
			return
		}
		http.NotFound(w, r)
	}))
	fixture.release = release
	t.Cleanup(release.Close)
	cfg := env.cfg
	cfg.Version = "1.0.9"
	cfg.NativeMode = true
	cfg.UpgradePlatformOS = "linux"
	cfg.UpgradePlatformArch = "amd64"
	cfg.StandaloneLibDir = libDir
	cfg.ReleaseAPIURL = release.URL + "/release"
	cfg.ReleaseDownloadBaseURL = release.URL + "/download"
	cfg.UpdateHTTPClient = release.Client()
	cfg.UpdateRequestTimeout = 2 * time.Second
	cfg.Executable = func() (string, error) {
		return filepath.Join(libDir, "current", "runtime-manager"), nil
	}
	if configure != nil {
		configure(&cfg)
	}
	env.cfg = cfg
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv.updates.launchUpgrade = func(ctx context.Context, cfg Config, helperPath string, plan upgradePlan) error {
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		fixture.launchCount++
		fixture.launchedPlan = plan
		fixture.launchedPath = helperPath
		return nil
	}
	session, _ := loginSession(t, srv)
	csrf := overviewCSRF(t, srv, session)
	fixture.env = env
	fixture.srv = srv
	fixture.session = session
	fixture.csrf = csrf
	fixture.libDir = libDir
	fixture.dataDir = env.cfg.DataDir
	return fixture
}

func (f *upgradeFixture) setRelease(t *testing.T, version string, assetNames []string) {
	t.Helper()
	assets := make([]map[string]string, 0, len(assetNames))
	for _, name := range assetNames {
		assets = append(assets, map[string]string{"name": name})
	}
	payload, err := json.Marshal(map[string]any{
		"tag_name":   "v" + version,
		"draft":      false,
		"prerelease": false,
		"assets":     assets,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.payload = payload
	f.mu.Unlock()
}

func (f *upgradeFixture) addAsset(version, arch string, archive []byte, checksum string) string {
	name := upgradeArchiveName(version, arch)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files["v"+version+"/"+name] = archive
	f.files["v"+version+"/"+name+".sha256"] = []byte(checksum + "  " + name + "\n")
	return name
}

func (f *upgradeFixture) currentTarget(t *testing.T) string {
	t.Helper()
	link, err := os.Readlink(filepath.Join(f.libDir, "current"))
	if err != nil {
		t.Fatal(err)
	}
	return link
}

func (f *upgradeFixture) postUpgrade(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	return performJSONRequest(t, f.srv, http.MethodPost, "/api/web/upgrade", body, f.csrf, f.session)
}

func TestStandaloneUpgradeSuccessAndDuplicateClick(t *testing.T) {
	fixture := newUpgradeFixture(t, nil)
	archive, checksum := buildStandaloneArchive(t, "1.0.10", "amd64", []byte("#!/bin/sh\necho 1.0.10\n"), "")
	name := fixture.addAsset("1.0.10", "amd64", archive, checksum)
	fixture.setRelease(t, "1.0.10", []string{name, name + ".sha256"})

	// Client-supplied target/URL/command fields are rejected outright.
	if rec := fixture.postUpgrade(t, `{"version":"9.9.9","url":"https://evil.invalid/x"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("client-supplied fields status = %d body=%s", rec.Code, rec.Body.String())
	}

	rec := fixture.postUpgrade(t, "{}")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("upgrade status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["target_version"] != "1.0.10" || payload["ok"] != true {
		t.Fatalf("upgrade response = %+v", payload)
	}
	if payload["message"] != "升级已提交，服务将短暂重启，请稍后重新登录查看结果。" {
		t.Fatalf("upgrade message = %v", payload["message"])
	}
	if fixture.launchCount != 1 {
		t.Fatalf("launch count = %d want 1", fixture.launchCount)
	}
	plan := fixture.launchedPlan
	if plan.TargetVersion != "1.0.10" || plan.OldTarget != "1.0.9" || plan.Unit != DefaultWebServiceUnit {
		t.Fatalf("plan = %+v", plan)
	}
	if fixture.launchedPath != filepath.Join(fixture.libDir, "1.0.9", "runtime-manager") {
		t.Fatalf("helper path = %q", fixture.launchedPath)
	}
	targetBinary := filepath.Join(fixture.libDir, "1.0.10", "runtime-manager")
	if plan.LibDir != fixture.libDir || plan.TargetDir != filepath.Dir(targetBinary) {
		t.Fatalf("plan dirs = %+v", plan)
	}
	if info, err := os.Stat(targetBinary); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("target binary not extracted with 0755: %v", err)
	}
	if versionRaw, err := os.ReadFile(filepath.Join(plan.TargetDir, "VERSION")); err != nil || strings.TrimSpace(string(versionRaw)) != "1.0.10" {
		t.Fatalf("target VERSION = %q err=%v", versionRaw, err)
	}
	if target := fixture.currentTarget(t); target != "1.0.9" {
		t.Fatalf("current switched before helper ran: %q", target)
	}

	// Repeated clicks while the upgrade is running are rejected and do not
	// prepare or launch a second upgrade.
	rec = fixture.postUpgrade(t, "{}")
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate click status = %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "升级正在进行中") {
		t.Fatalf("duplicate click body = %s", rec.Body.String())
	}
	if fixture.launchCount != 1 {
		t.Fatalf("duplicate click launched %d times", fixture.launchCount)
	}
	if fixture.releaseHits != 1 {
		t.Fatalf("duplicate click re-fetched release: hits=%d", fixture.releaseHits)
	}
	versionRec := performRequest(fixture.srv, http.MethodGet, "/api/web/version", nil, nil, fixture.session)
	if versionRec.Code != http.StatusOK || !strings.Contains(versionRec.Body.String(), `"upgrade_running":true`) {
		t.Fatalf("version snapshot while running = %d %s", versionRec.Code, versionRec.Body.String())
	}
}

func TestStandaloneUpgradeHiddenWhenSameOrLowerVersion(t *testing.T) {
	for _, releaseVersion := range []string{"1.0.9", "1.0.8"} {
		t.Run(releaseVersion, func(t *testing.T) {
			fixture := newUpgradeFixture(t, nil)
			fixture.setRelease(t, releaseVersion, nil)
			rec := fixture.postUpgrade(t, "{}")
			if rec.Code != http.StatusConflict {
				t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "当前已是最新版本") {
				t.Fatalf("error body = %s", rec.Body.String())
			}
			if fixture.launchCount != 0 {
				t.Fatalf("launch count = %d", fixture.launchCount)
			}
			if target := fixture.currentTarget(t); target != "1.0.9" {
				t.Fatalf("current = %q", target)
			}
			// Detection cache also hides same/lower versions.
			version, ok := parseReleaseTag("v" + releaseVersion)
			if !ok || version != releaseVersion {
				t.Fatalf("parseReleaseTag(v%s) = %q,%v", releaseVersion, version, ok)
			}
			if cmp, _ := compareVersions(releaseVersion, "1.0.9"); cmp > 0 {
				t.Fatalf("comparison setup wrong")
			}
		})
	}
}

func TestStandaloneUpgradeRejectsMissingAssetAndArchMismatch(t *testing.T) {
	t.Run("missing checksum asset", func(t *testing.T) {
		fixture := newUpgradeFixture(t, nil)
		name := upgradeArchiveName("1.0.10", "amd64")
		fixture.setRelease(t, "1.0.10", []string{name})
		rec := fixture.postUpgrade(t, "{}")
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "缺少校验文件") {
			t.Fatalf("response = %d %s", rec.Code, rec.Body.String())
		}
		if fixture.downloadHits != 0 || fixture.launchCount != 0 {
			t.Fatalf("downloads=%d launches=%d", fixture.downloadHits, fixture.launchCount)
		}
		if fixture.currentTarget(t) != "1.0.9" {
			t.Fatal("current changed on missing asset")
		}
	})
	t.Run("architecture mismatch", func(t *testing.T) {
		fixture := newUpgradeFixture(t, func(cfg *Config) { cfg.UpgradePlatformArch = "arm64" })
		archive, checksum := buildStandaloneArchive(t, "1.0.10", "amd64", []byte("binary"), "")
		name := fixture.addAsset("1.0.10", "amd64", archive, checksum)
		fixture.setRelease(t, "1.0.10", []string{name, name + ".sha256"})
		rec := fixture.postUpgrade(t, "{}")
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "multica-web-standalone-linux-arm64-1.0.10.tar.gz") {
			t.Fatalf("response = %d %s", rec.Code, rec.Body.String())
		}
		if fixture.launchCount != 0 || fixture.currentTarget(t) != "1.0.9" {
			t.Fatal("arch mismatch should keep original version")
		}
	})
	t.Run("unsupported platform", func(t *testing.T) {
		fixture := newUpgradeFixture(t, func(cfg *Config) { cfg.UpgradePlatformOS = "darwin" })
		rec := fixture.postUpgrade(t, "{}")
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "不支持自动升级") {
			t.Fatalf("response = %d %s", rec.Code, rec.Body.String())
		}
		if fixture.releaseHits != 0 || fixture.launchCount != 0 {
			t.Fatalf("releaseHits=%d launchCount=%d", fixture.releaseHits, fixture.launchCount)
		}
	})
}

func TestStandaloneUpgradeChecksumFailureKeepsOriginal(t *testing.T) {
	fixture := newUpgradeFixture(t, nil)
	archive, _ := buildStandaloneArchive(t, "1.0.10", "amd64", []byte("#!/bin/sh\necho 1.0.10\n"), "")
	wrongChecksum := strings.Repeat("0", 64)
	name := fixture.addAsset("1.0.10", "amd64", archive, wrongChecksum)
	fixture.setRelease(t, "1.0.10", []string{name, name + ".sha256"})
	rec := fixture.postUpgrade(t, "{}")
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "SHA-256 校验失败") {
		t.Fatalf("response = %d %s", rec.Code, rec.Body.String())
	}
	if fixture.launchCount != 0 || fixture.currentTarget(t) != "1.0.9" {
		t.Fatal("checksum failure should keep original version")
	}
	if _, err := os.Stat(filepath.Join(fixture.libDir, "1.0.10", "runtime-manager")); !os.IsNotExist(err) {
		t.Fatalf("failed checksum still extracted binary: %v", err)
	}
}

func TestStandaloneUpgradeRejectsPackageVersionMismatch(t *testing.T) {
	fixture := newUpgradeFixture(t, nil)
	archive, checksum := buildStandaloneArchive(t, "1.0.10", "amd64", []byte("#!/bin/sh\necho 1.0.10\n"), "1.0.99\n")
	name := fixture.addAsset("1.0.10", "amd64", archive, checksum)
	fixture.setRelease(t, "1.0.10", []string{name, name + ".sha256"})
	rec := fixture.postUpgrade(t, "{}")
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "不一致") {
		t.Fatalf("response = %d %s", rec.Code, rec.Body.String())
	}
	if fixture.launchCount != 0 || fixture.currentTarget(t) != "1.0.9" {
		t.Fatal("version mismatch should keep original version")
	}
	if _, err := os.Stat(filepath.Join(fixture.libDir, "1.0.10", "runtime-manager")); !os.IsNotExist(err) {
		t.Fatalf("mismatched package still extracted binary: %v", err)
	}
}

func TestStandaloneUpgradeRejectsUnmanagedInstall(t *testing.T) {
	t.Run("missing current symlink", func(t *testing.T) {
		fixture := newUpgradeFixture(t, func(cfg *Config) {
			cfg.StandaloneLibDir = filepath.Join(cfg.Home, "no-such-lib")
		})
		archive, checksum := buildStandaloneArchive(t, "1.0.10", "amd64", []byte("#!/bin/sh\necho 1.0.10\n"), "")
		name := fixture.addAsset("1.0.10", "amd64", archive, checksum)
		fixture.setRelease(t, "1.0.10", []string{name, name + ".sha256"})
		rec := fixture.postUpgrade(t, "{}")
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "无法确认受管安装") {
			t.Fatalf("response = %d %s", rec.Code, rec.Body.String())
		}
		if fixture.launchCount != 0 {
			t.Fatal("unmanaged install should not launch")
		}
	})
	t.Run("running binary outside managed root", func(t *testing.T) {
		fixture := newUpgradeFixture(t, func(cfg *Config) {
			cfg.Executable = func() (string, error) {
				other := filepath.Join(cfg.Home, "other-runtime-manager")
				if err := os.WriteFile(other, []byte("x"), 0o755); err != nil {
					t.Fatal(err)
				}
				return other, nil
			}
		})
		archive, checksum := buildStandaloneArchive(t, "1.0.10", "amd64", []byte("#!/bin/sh\necho 1.0.10\n"), "")
		name := fixture.addAsset("1.0.10", "amd64", archive, checksum)
		fixture.setRelease(t, "1.0.10", []string{name, name + ".sha256"})
		rec := fixture.postUpgrade(t, "{}")
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "无法确认受管安装") {
			t.Fatalf("response = %d %s", rec.Code, rec.Body.String())
		}
		if fixture.launchCount != 0 || fixture.currentTarget(t) != "1.0.9" {
			t.Fatal("outside managed root should keep original version")
		}
	})
}

func newHelperFixture(t *testing.T, targetVersionBinary string) (Config, upgradePlan, string, string) {
	t.Helper()
	dir := t.TempDir()
	libDir := filepath.Join(dir, "lib")
	oldDir := filepath.Join(libDir, "1.0.9")
	newDir := filepath.Join(libDir, "1.0.10")
	dataDir := filepath.Join(dir, "data")
	for _, path := range []string{oldDir, newDir, dataDir} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(oldDir, "runtime-manager"), []byte("#!/bin/sh\necho 1.0.9\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newDir, "runtime-manager"), []byte(targetVersionBinary), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("1.0.9", filepath.Join(libDir, "current")); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Home: dir, DataDir: dataDir}.withDefaults()
	plan := upgradePlan{
		TargetVersion: "1.0.10",
		OldTarget:     "1.0.9",
		LibDir:        libDir,
		TargetDir:     newDir,
		Unit:          DefaultWebServiceUnit,
		Systemctl:     "/bin/true",
		DataDir:       dataDir,
	}
	return cfg, plan, libDir, dataDir
}

func assertNoTempLinks(t *testing.T, libDir string) {
	t.Helper()
	entries, err := os.ReadDir(libDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".current.tmp") {
			t.Fatalf("temporary current link left behind: %s", entry.Name())
		}
	}
}

func TestUpgradeHelperSuccessSwitchesCurrentAndRecordsResult(t *testing.T) {
	cfg, plan, libDir, dataDir := newHelperFixture(t, "#!/bin/sh\necho 1.0.10\n")
	var mu sync.Mutex
	var restarts []string
	fixedNow := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	hooks := upgradeHooks{
		switchCurrent: switchCurrentSymlink,
		restart: func(ctx context.Context, cfg Config, p upgradePlan) error {
			mu.Lock()
			restarts = append(restarts, p.Unit)
			mu.Unlock()
			return nil
		},
		verifyService: func(ctx context.Context, cfg Config, p upgradePlan) error {
			link, err := os.Readlink(filepath.Join(libDir, "current"))
			if err != nil {
				return err
			}
			if link != "1.0.10" {
				return fmt.Errorf("current = %s", link)
			}
			return nil
		},
		now: func() time.Time { return fixedNow },
	}
	record := runUpgradePlan(context.Background(), cfg, plan, hooks)
	if record.Status != upgradeRecordSuccess || !strings.Contains(record.Message, "已升级至 v1.0.10") {
		t.Fatalf("record = %+v", record)
	}
	link, err := os.Readlink(filepath.Join(libDir, "current"))
	if err != nil || link != "1.0.10" {
		t.Fatalf("current = %q err=%v", link, err)
	}
	if len(restarts) != 1 || restarts[0] != DefaultWebServiceUnit {
		t.Fatalf("restarts = %v want only multica-web.service", restarts)
	}
	assertNoTempLinks(t, libDir)
	stored := readUpgradeRecord(Config{DataDir: dataDir})
	if stored == nil || stored.Status != upgradeRecordSuccess || stored.TargetVersion != "1.0.10" || stored.OldVersion != "1.0.9" || stored.At != fixedNow.Format(time.RFC3339Nano) {
		t.Fatalf("stored record = %+v", stored)
	}
	oldContent, err := os.ReadFile(filepath.Join(libDir, "1.0.9", "runtime-manager"))
	if err != nil || !strings.Contains(string(oldContent), "1.0.9") {
		t.Fatalf("old version dir changed: %q err=%v", oldContent, err)
	}
}

func TestUpgradeHelperStartupVerificationFailureRollsBack(t *testing.T) {
	cfg, plan, libDir, dataDir := newHelperFixture(t, "#!/bin/sh\necho 1.0.10\n")
	var restarts []string
	fixedNow := time.Date(2026, 12, 30, 12, 5, 0, 0, time.UTC)
	hooks := upgradeHooks{
		switchCurrent: switchCurrentSymlink,
		restart: func(ctx context.Context, cfg Config, p upgradePlan) error {
			restarts = append(restarts, p.Unit)
			return nil
		},
		verifyService: func(ctx context.Context, cfg Config, p upgradePlan) error {
			return errors.New("新版本服务未就绪")
		},
		now: func() time.Time { return fixedNow },
	}
	record := runUpgradePlan(context.Background(), cfg, plan, hooks)
	if record.Status != upgradeRecordFailed {
		t.Fatalf("record = %+v", record)
	}
	if !strings.Contains(record.Message, "已切回 v1.0.9 并重启服务") {
		t.Fatalf("rollback message = %q", record.Message)
	}
	link, err := os.Readlink(filepath.Join(libDir, "current"))
	if err != nil || link != "1.0.9" {
		t.Fatalf("current after rollback = %q err=%v", link, err)
	}
	if len(restarts) != 2 || restarts[0] != DefaultWebServiceUnit || restarts[1] != DefaultWebServiceUnit {
		t.Fatalf("restarts = %v want two restarts of multica-web.service", restarts)
	}
	assertNoTempLinks(t, libDir)
	stored := readUpgradeRecord(Config{DataDir: dataDir})
	if stored == nil || stored.Status != upgradeRecordFailed || stored.TargetVersion != "1.0.10" || stored.OldVersion != "1.0.9" {
		t.Fatalf("stored record = %+v", stored)
	}
	if _, err := os.Stat(filepath.Join(libDir, "1.0.9", "runtime-manager")); err != nil {
		t.Fatalf("old version missing after rollback: %v", err)
	}
}

func TestUpgradeHelperRestartFailureRollsBack(t *testing.T) {
	cfg, plan, libDir, dataDir := newHelperFixture(t, "#!/bin/sh\necho 1.0.10\n")
	restartCalls := 0
	verifyCalls := 0
	hooks := upgradeHooks{
		switchCurrent: switchCurrentSymlink,
		restart: func(ctx context.Context, cfg Config, p upgradePlan) error {
			restartCalls++
			if restartCalls == 1 {
				return errors.New("restart failed")
			}
			return nil
		},
		verifyService: func(ctx context.Context, cfg Config, p upgradePlan) error {
			verifyCalls++
			return nil
		},
		now: func() time.Time { return time.Date(2026, 12, 30, 12, 10, 0, 0, time.UTC) },
	}
	record := runUpgradePlan(context.Background(), cfg, plan, hooks)
	if record.Status != upgradeRecordFailed || !strings.Contains(record.Message, "重启 "+DefaultWebServiceUnit+" 失败") {
		t.Fatalf("record = %+v", record)
	}
	if link, _ := os.Readlink(filepath.Join(libDir, "current")); link != "1.0.9" {
		t.Fatalf("current after restart failure rollback = %q", link)
	}
	if restartCalls != 2 || verifyCalls != 0 {
		t.Fatalf("restartCalls=%d verifyCalls=%d", restartCalls, verifyCalls)
	}
	if stored := readUpgradeRecord(Config{DataDir: dataDir}); stored == nil || stored.Status != upgradeRecordFailed {
		t.Fatalf("stored record = %+v", stored)
	}
}

func TestUpgradeHelperRejectsTargetBinaryVersionMismatchBeforeSwitching(t *testing.T) {
	cfg, plan, libDir, dataDir := newHelperFixture(t, "#!/bin/sh\necho 1.0.99\n")
	restartCalls := 0
	hooks := upgradeHooks{
		switchCurrent: switchCurrentSymlink,
		restart: func(ctx context.Context, cfg Config, p upgradePlan) error {
			restartCalls++
			return nil
		},
		now: func() time.Time { return time.Date(2026, 12, 30, 12, 15, 0, 0, time.UTC) },
	}
	record := runUpgradePlan(context.Background(), cfg, plan, hooks)
	if record.Status != upgradeRecordFailed || !strings.Contains(record.Message, "目标程序版本校验失败") {
		t.Fatalf("record = %+v", record)
	}
	if link, _ := os.Readlink(filepath.Join(libDir, "current")); link != "1.0.9" {
		t.Fatalf("current changed despite mismatch: %q", link)
	}
	if restartCalls != 0 {
		t.Fatalf("restartCalls = %d want 0", restartCalls)
	}
	if stored := readUpgradeRecord(Config{DataDir: dataDir}); stored == nil || stored.Status != upgradeRecordFailed {
		t.Fatalf("stored record = %+v", stored)
	}
}

func TestUpgradeResponseTimingAndFrontendPrompt(t *testing.T) {
	if upgradeHelperStartDelay < time.Second || upgradeHelperStartDelay > 2*time.Second {
		t.Fatalf("upgradeHelperStartDelay = %v want between 1s and 2s", upgradeHelperStartDelay)
	}
	rawJS, err := os.ReadFile(filepath.Join("static", "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	script := string(rawJS)
	if strings.Contains(script, "180000") || !strings.Contains(script, "}, 300000).then") {
		t.Fatalf("upgrade request timeout is not 300000ms")
	}
	for _, want := range []string{
		"升级已提交，服务将短暂重启，请稍后重新登录查看结果。",
		"当前为容器环境，请更新容器。",
		"立即升级",
		"取消",
		"升级成功",
		"升级失败",
		"已回滚到原版本 Web v",
		"/api/web/upgrade-result/consume",
		"web-upgrade-dialog",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("app.js missing %q", want)
		}
	}
	if strings.Contains(script, "web-upgrade-note") {
		t.Fatal("app.js still references inline upgrade note")
	}
}

func TestRunUpgradeHelperRejectsInvalidArguments(t *testing.T) {
	var out syncBuffer
	code := RunUpgradeHelper(Config{Stdout: &out, Stderr: &out}, []string{"--unknown", "value"})
	if code != 2 {
		t.Fatalf("RunUpgradeHelper code = %d want 2", code)
	}
	code = RunUpgradeHelper(Config{Stdout: &out, Stderr: &out}, []string{"--target-version", "1.0.10"})
	if code != 2 {
		t.Fatalf("RunUpgradeHelper missing args code = %d want 2", code)
	}
}

func TestSidebarVersionOnNonOverviewPage(t *testing.T) {
	env := newTestEnv(t)
	env.cfg.Version = "1.0.8"
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv.updates.mu.Lock()
	srv.updates.latest = "1.0.10"
	srv.updates.hasChecked = true
	srv.updates.checkedAt = env.clock.Now()
	srv.updates.mu.Unlock()
	session, _ := loginSession(t, srv)
	for _, path := range []string{"/multica", "/magpie", "/harness"} {
		rec := performRequest(srv, http.MethodGet, path, nil, nil, session)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d", path, rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, `id="web-version-line">v1.0.8</span>`) || !strings.Contains(body, "升级至 v1.0.10") {
			t.Fatalf("GET %s sidebar missing version/update: %.400s", path, body)
		}
	}
}
