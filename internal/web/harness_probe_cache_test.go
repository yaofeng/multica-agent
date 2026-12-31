package web

import (
	"context"
	"encoding/json"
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

func TestHarnessProbeCacheSingleflightTTLAndInvalidate(t *testing.T) {
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 31, 8, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	cache := newHarnessProbeCache(clock)

	var loads int32
	started := make(chan struct{})
	release := make(chan struct{})
	load := func() (string, error) {
		n := atomic.AddInt32(&loads, 1)
		if n == 1 {
			close(started)
			<-release
			return "v1", nil
		}
		return "v2", nil
	}

	const callers = 4
	results := make(chan string, callers)
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		go func() {
			value, err := harnessProbeCached(cache, "deps", time.Second, load)
			if err != nil {
				errs <- err
				return
			}
			results <- value
		}()
	}
	<-started
	close(release)
	for i := 0; i < callers; i++ {
		select {
		case err := <-errs:
			t.Fatalf("cache load error: %v", err)
		case value := <-results:
			if value != "v1" {
				t.Fatalf("concurrent cache value = %q, want v1", value)
			}
		}
	}
	if got := atomic.LoadInt32(&loads); got != 1 {
		t.Fatalf("singleflight loads = %d, want 1", got)
	}

	// Within the TTL, the cached value is reused without a probe.
	value, err := harnessProbeCached(cache, "deps", time.Second, load)
	if err != nil || value != "v1" {
		t.Fatalf("cached value = %q err=%v", value, err)
	}
	if got := atomic.LoadInt32(&loads); got != 1 {
		t.Fatalf("TTL hit triggered extra load: %d", got)
	}

	// After the TTL expires, a new probe runs.
	clockMu.Lock()
	now = now.Add(2 * time.Second)
	clockMu.Unlock()
	value, err = harnessProbeCached(cache, "deps", time.Second, load)
	if err != nil || value != "v2" {
		t.Fatalf("expired value = %q err=%v", value, err)
	}
	if got := atomic.LoadInt32(&loads); got != 2 {
		t.Fatalf("TTL expiry loads = %d, want 2", got)
	}

	// An invalidation during an in-flight probe drops the stale result and
	// retries so the caller sees data produced after the invalidation.
	first := make(chan struct{})
	secondRelease := make(chan struct{})
	var retryLoads int32
	retryLoad := func() (string, error) {
		n := atomic.AddInt32(&retryLoads, 1)
		if n == 1 {
			close(first)
			<-secondRelease
			return "stale", nil
		}
		return "fresh", nil
	}
	retryResult := make(chan string, 1)
	go func() {
		value, err := harnessProbeCached(cache, "invalidate-key", time.Second, retryLoad)
		if err != nil {
			retryResult <- "error:" + err.Error()
			return
		}
		retryResult <- value
	}()
	<-first
	cache.invalidate()
	close(secondRelease)
	if got := <-retryResult; got != "fresh" {
		t.Fatalf("invalidation retry value = %q, want fresh", got)
	}
	if got := atomic.LoadInt32(&retryLoads); got != 2 {
		t.Fatalf("invalidation retry loads = %d, want 2", got)
	}
	// The fresh value is cached for the new generation.
	value, err = harnessProbeCached(cache, "invalidate-key", time.Second, retryLoad)
	if err != nil || value != "fresh" {
		t.Fatalf("post-invalidation cached value = %q err=%v", value, err)
	}
	if got := atomic.LoadInt32(&retryLoads); got != 2 {
		t.Fatalf("post-invalidation cache hit triggered load: %d", got)
	}
}

func TestHarnessFirstPaintSkipsSubprocessProbesAndAPIFills(t *testing.T) {
	env, _ := setupHarnessTestEnv(t, map[string]string{"dsh": "1.0.0", "codex": "1.0.0", "claude": "1.0.0"})
	// Missing image marker forces the DSH version into the probe path; first
	// paint must still render a placeholder instead of running subprocesses.
	if err := os.Remove(filepath.Join(env.cfg.HarnessImageDir, "dsh.version")); err != nil {
		t.Fatal(err)
	}
	nodeMarker := filepath.Join(env.dir, "node-probe-calls")
	nodeScript := "#!/bin/sh\nprintf x >> " + shellSingleQuote(nodeMarker) + "\necho 24.0.0\n"
	if err := os.MkdirAll(filepath.Join(env.cfg.HarnessDir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.cfg.HarnessDir, "bin", "node"), []byte(nodeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	emptyBin := filepath.Join(env.dir, "empty-bin")
	if err := os.MkdirAll(emptyBin, 0o755); err != nil {
		t.Fatal(err)
	}
	home := env.cfg.Home
	env.cfg.Environ = func() []string {
		return []string{"HOME=" + home, "PATH=" + emptyBin}
	}
	var runCalls int32
	env.cfg.RunCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		atomic.AddInt32(&runCalls, 1)
		return harnessTestRunCommand(ctx, name, args...)
	}
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	session, _ := loginSession(t, srv)
	_ = os.Remove(nodeMarker)
	atomic.StoreInt32(&runCalls, 0)

	page := performRequest(srv, http.MethodGet, "/harness", nil, nil, session)
	if page.Code != http.StatusOK {
		t.Fatalf("GET /harness status = %d body=%s", page.Code, page.Body.String())
	}
	pageBody := page.Body.String()
	if got := atomic.LoadInt32(&runCalls); got != 0 {
		t.Fatalf("first paint executed %d RunCommand probes, want 0", got)
	}
	if _, err := os.Stat(nodeMarker); !os.IsNotExist(err) {
		t.Fatalf("first paint executed dependency probe: marker exists (err=%v)", err)
	}
	for _, want := range []string{
		`data-harness-live-state="loading"`,
		`data-deps-pending="true"`, `data-deps-needs-repair="false"`, "加载中…",
		`data-harness-daemon-pending="true"`, `data-version-pending="true"`,
		`id="harness-live-error"`, `id="harness-live-retry"`, `role="alert"`,
	} {
		if !strings.Contains(pageBody, want) {
			t.Fatalf("first paint missing placeholder/live-error markup %q", want)
		}
	}
	if strings.Contains(pageBody, `data-deps-needs-repair="true"`) {
		t.Fatal("first paint misclassified pending probes as needing repair")
	}

	api := performRequest(srv, http.MethodGet, "/api/harness", nil, nil, session)
	if api.Code != http.StatusOK {
		t.Fatalf("GET /api/harness status = %d body=%s", api.Code, api.Body.String())
	}
	if got := atomic.LoadInt32(&runCalls); got == 0 {
		t.Fatal("GET /api/harness did not run the pending DSH version probe")
	}
	markerRaw, err := os.ReadFile(nodeMarker)
	if err != nil || len(markerRaw) == 0 {
		t.Fatalf("GET /api/harness did not run dependency probes: marker=%q err=%v", string(markerRaw), err)
	}
	var view HarnessPageView
	if err := json.Unmarshal(api.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Dependencies) != 4 || view.DependenciesPending() {
		t.Fatalf("API dependencies = %+v", view.Dependencies)
	}
	for _, dep := range view.Dependencies {
		if dep.Pending {
			t.Fatalf("API dependency still pending: %+v", dep)
		}
		if dep.Name == "node" && (!dep.Available || dep.Version != "24.0.0") {
			t.Fatalf("API node dependency = %+v", dep)
		}
	}
	if len(view.Tools) != len(HarnessTools) {
		t.Fatalf("API tools = %d", len(view.Tools))
	}
	for _, tool := range view.Tools {
		if tool.VersionPending {
			t.Fatalf("API tool still version-pending: %+v", tool)
		}
		if tool.DaemonRuntime.Pending {
			t.Fatalf("API daemon runtime still pending: %+v", tool.DaemonRuntime)
		}
		if tool.ID == "dsh" && tool.CurrentVersion != "1.0.0" {
			t.Fatalf("API dsh current version = %q, want 1.0.0", tool.CurrentVersion)
		}
	}
}

func TestHarnessProbeCacheTTLAndRefreshInvalidation(t *testing.T) {
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"x","dist-tags":{"latest":"1.0.0"},"versions":{"1.0.0":{}}}`))
	}))
	defer registry.Close()
	env, _ := setupHarnessTestEnv(t, map[string]string{"dsh": "1.0.0", "codex": "1.0.0", "claude": "1.0.0"})
	env.cfg.HarnessRegistry = registry.URL
	nodeMarker := filepath.Join(env.dir, "node-probe-calls")
	nodeScript := "#!/bin/sh\nprintf x >> " + shellSingleQuote(nodeMarker) + "\necho 24.0.0\n"
	if err := os.MkdirAll(filepath.Join(env.cfg.HarnessDir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.cfg.HarnessDir, "bin", "node"), []byte(nodeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	emptyBin := filepath.Join(env.dir, "empty-bin")
	if err := os.MkdirAll(emptyBin, 0o755); err != nil {
		t.Fatal(err)
	}
	home := env.cfg.Home
	env.cfg.Environ = func() []string {
		return []string{"HOME=" + home, "PATH=" + emptyBin}
	}
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	session, csrf := newBAPISession(t, srv)
	_ = os.Remove(nodeMarker)
	nodeCalls := func() int {
		raw, err := os.ReadFile(nodeMarker)
		if err != nil {
			return 0
		}
		return len(raw)
	}

	first := performRequest(srv, http.MethodGet, "/api/harness", nil, nil, session)
	if first.Code != http.StatusOK {
		t.Fatalf("first API status = %d body=%s", first.Code, first.Body.String())
	}
	firstCalls := nodeCalls()
	if firstCalls == 0 {
		t.Fatal("first API call did not run dependency probe")
	}

	// Same clock tick: served from the TTL cache with no new subprocess.
	second := performRequest(srv, http.MethodGet, "/api/harness", nil, nil, session)
	if second.Code != http.StatusOK {
		t.Fatalf("second API status = %d", second.Code)
	}
	if got := nodeCalls(); got != firstCalls {
		t.Fatalf("cache hit re-ran dependency probe: calls %d -> %d", firstCalls, got)
	}

	// Past the 30s dependency TTL the probe runs again.
	env.clock.Advance(harnessDependencyProbeTTL + time.Second)
	third := performRequest(srv, http.MethodGet, "/api/harness", nil, nil, session)
	if third.Code != http.StatusOK {
		t.Fatalf("expired API status = %d", third.Code)
	}
	expiredCalls := nodeCalls()
	if expiredCalls <= firstCalls {
		t.Fatalf("TTL expiry did not re-probe dependencies: calls %d -> %d", firstCalls, expiredCalls)
	}

	// Explicit refresh clears the probe cache and captures fresh data.
	code, body := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/harness/refresh", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("refresh status = %d body=%+v", code, body)
	}
	refreshCalls := nodeCalls()
	if refreshCalls <= expiredCalls {
		t.Fatalf("explicit refresh did not clear dependency cache: calls %d -> %d", expiredCalls, refreshCalls)
	}
	// The refresh response itself carries the fresh full view; the subsequent
	// page API call hits the cache and does not probe again.
	code, body = apiJSONCall(t, srv, session, "", http.MethodGet, "/api/harness", nil)
	if code != http.StatusOK {
		t.Fatalf("API after refresh status = %d", code)
	}
	if got := nodeCalls(); got != refreshCalls {
		t.Fatalf("API after refresh re-ran dependency probe: calls %d -> %d", refreshCalls, got)
	}
}

func TestHarnessStateChangingEndpointsInvalidateProbeCache(t *testing.T) {
	srv, _ := newTestServer(t)
	session, csrf := newBAPISession(t, srv)
	for _, path := range []string{"/api/multica/daemon/restart", "/api/multica/daemon/stop"} {
		before := srv.harnessProbes.generationValue()
		// An invalid confirm token is rejected after the handler has already
		// armed its deferred invalidation; the real operation path shares it.
		code, _ := apiJSONCall(t, srv, session, csrf, http.MethodPost, path, map[string]any{"confirm_token": "bogus"})
		if code != http.StatusForbidden {
			t.Fatalf("%s with bogus token status = %d, want 403", path, code)
		}
		if got := srv.harnessProbes.generationValue(); got <= before {
			t.Fatalf("%s did not invalidate probe cache: generation %d -> %d", path, before, got)
		}
	}
}
