package web

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeManagedCLI(t *testing.T, target, version string) string {
	t.Helper()
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFakeCLI(t, target, version)
	raw, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256HexBytes(raw)
	if err := os.WriteFile(filepath.Join(dir, CLIVersionStampFile), []byte(version+"\n"+digest+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return digest
}

func newCLIManageFixture(t *testing.T, mutate func(env *testEnv, dir, installDir, target string)) (*Server, *testEnv, string, *http.Cookie, string) {
	t.Helper()
	dir := t.TempDir()
	offlineDir := filepath.Join(dir, "offline")
	installDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(offlineDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFakeCLI(t, filepath.Join(offlineDir, "multica"), "0.17.1")
	raw, err := os.ReadFile(filepath.Join(offlineDir, "multica"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(offlineDir, "SHA256SUMS"), []byte(sha256HexBytes(raw)+"  multica\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(installDir, "multica")
	env := newTestEnv(t)
	env.cfg.NativeMode = true
	env.cfg.Scheme = SchemeHTTPS
	env.cfg.CLIOfflineDir = offlineDir
	env.cfg.CLIInstallDir = installDir
	env.cfg.LookPath = func(name string) (string, error) {
		if name == "multica" {
			if _, statErr := os.Stat(target); statErr == nil {
				return target, nil
			}
		}
		return "", errors.New("not found")
	}
	env.cfg.RunCommand = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return []byte("multica 0.17.1\n"), nil
	}
	if mutate != nil {
		mutate(env, dir, installDir, target)
	}
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { srv.Close() })
	session, csrf := newBAPISession(t, srv)
	return srv, env, dir, session, csrf
}

func waitCLIOperation(t *testing.T, srv *Server, session *http.Cookie, csrf, opID string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	var op map[string]any
	for time.Now().Before(deadline) {
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodGet, "/api/multica/operations/"+opID, nil)
		if code != http.StatusOK {
			t.Fatalf("operation code=%d payload=%v", code, payload)
		}
		op = payload
		if op["status"] != "running" {
			return op
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("operation %s did not finish: %v", opID, op)
	return nil
}

func TestCLIVersionsStates(t *testing.T) {
	t.Run("missing installable", func(t *testing.T) {
		srv, _, _, session, csrf := newCLIManageFixture(t, nil)
		code, view := apiJSONCall(t, srv, session, csrf, http.MethodGet, "/api/multica/cli/versions", nil)
		if code != http.StatusOK {
			t.Fatalf("code=%d view=%v", code, view)
		}
		if view["current_state"] != "missing" || view["action"] != CLIActionInstall ||
			view["allowed"] != true || view["recommended"] != "0.17.1" ||
			view["source"] != "offline" || view["daemon_running"] != false ||
			view["backup_required"] != false {
			t.Fatalf("missing view = %v", view)
		}
	})
	t.Run("verified up to date", func(t *testing.T) {
		srv, _, _, session, csrf := newCLIManageFixture(t, func(_ *testEnv, _ string, _, target string) {
			writeManagedCLI(t, target, "0.17.1")
		})
		code, view := apiJSONCall(t, srv, session, csrf, http.MethodGet, "/api/multica/cli/versions", nil)
		if code != http.StatusOK {
			t.Fatalf("code=%d view=%v", code, view)
		}
		if view["current_state"] != "verified" || view["allowed"] != false ||
			view["disabled_code"] != "up_to_date" || view["backup_required"] != false ||
			view["current_version"] != "0.17.1" {
			t.Fatalf("up-to-date view = %v", view)
		}
	})
	t.Run("upgrade available from unverified version", func(t *testing.T) {
		srv, _, _, session, csrf := newCLIManageFixture(t, func(env *testEnv, _ string, _, target string) {
			writeManagedCLI(t, target, "0.16.0")
			env.cfg.RunCommand = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				return []byte("multica 0.16.0\n"), nil
			}
		})
		code, view := apiJSONCall(t, srv, session, csrf, http.MethodGet, "/api/multica/cli/versions", nil)
		if code != http.StatusOK {
			t.Fatalf("code=%d view=%v", code, view)
		}
		if view["current_state"] != "unverified" || view["current_unverified"] != true ||
			view["action"] != CLIActionUpgrade || view["allowed"] != true ||
			view["backup_required"] != false {
			t.Fatalf("upgrade view = %v", view)
		}
	})
	t.Run("higher unverified refuses downgrade", func(t *testing.T) {
		srv, _, _, session, csrf := newCLIManageFixture(t, func(env *testEnv, _ string, _, target string) {
			writeManagedCLI(t, target, "0.18.0")
			env.cfg.RunCommand = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				return []byte("multica 0.18.0\n"), nil
			}
		})
		code, view := apiJSONCall(t, srv, session, csrf, http.MethodGet, "/api/multica/cli/versions", nil)
		if code != http.StatusOK {
			t.Fatalf("code=%d view=%v", code, view)
		}
		if view["current_state"] != "unverified" || view["action"] != CLIActionNone ||
			view["allowed"] != false || view["disabled_code"] != "no_downgrade" {
			t.Fatalf("higher view = %v", view)
		}
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/prepare", map[string]any{
			"action": "upgrade", "version": "0.17.1",
		})
		if code != http.StatusConflict || payload["code"] != "no_downgrade" {
			t.Fatalf("downgrade prepare code=%d payload=%v", code, payload)
		}
	})
	t.Run("path conflict", func(t *testing.T) {
		other := "/opt/external/multica"
		srv, _, _, session, csrf := newCLIManageFixture(t, func(env *testEnv, _ string, _, _ string) {
			env.cfg.LookPath = func(string) (string, error) { return other, nil }
		})
		code, view := apiJSONCall(t, srv, session, csrf, http.MethodGet, "/api/multica/cli/versions", nil)
		if code != http.StatusOK {
			t.Fatalf("code=%d view=%v", code, view)
		}
		if view["path_conflict"] != true || view["allowed"] != false ||
			view["disabled_code"] != "path_conflict" || view["effective_path"] != other {
			t.Fatalf("conflict view = %v", view)
		}
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/prepare", map[string]any{
			"action": "install", "version": "0.17.1",
		})
		if code != http.StatusConflict || payload["code"] != "path_conflict" {
			t.Fatalf("conflict prepare code=%d payload=%v", code, payload)
		}
	})
	t.Run("lock busy and readonly", func(t *testing.T) {
		srv, _, _, session, csrf := newCLIManageFixture(t, nil)
		srv.runtime.lockErr = ErrRuntimeLockBusy
		code, view := apiJSONCall(t, srv, session, csrf, http.MethodGet, "/api/multica/cli/versions", nil)
		if code != http.StatusOK || view["disabled_code"] != "lock" || view["allowed"] != false {
			t.Fatalf("lock view code=%d view=%v", code, view)
		}
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/prepare", map[string]any{
			"action": "install", "version": "0.17.1",
		})
		if code != http.StatusConflict || payload["code"] != "lock" {
			t.Fatalf("lock prepare code=%d payload=%v", code, payload)
		}

		readonlySrv, _, _, rSession, rCSRF := newCLIManageFixture(t, nil)
		readonlySrv.runtime.stateErr = errors.New("readonly")
		code, view = apiJSONCall(t, readonlySrv, rSession, rCSRF, http.MethodGet, "/api/multica/cli/versions", nil)
		if code != http.StatusOK || view["disabled_code"] != "readonly" || view["allowed"] != false {
			t.Fatalf("readonly view code=%d view=%v", code, view)
		}
	})
	t.Run("recovery blocks writes", func(t *testing.T) {
		srv, _, _, session, csrf := newCLIManageFixture(t, nil)
		srv.runtime.setCLIRecovery(errors.New("恢复未完成"))
		code, view := apiJSONCall(t, srv, session, csrf, http.MethodGet, "/api/multica/cli/versions", nil)
		if code != http.StatusOK || view["disabled_code"] != "recovery" || view["allowed"] != false {
			t.Fatalf("recovery view code=%d view=%v", code, view)
		}
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/prepare", map[string]any{
			"action": "install", "version": "0.17.1",
		})
		if code != http.StatusConflict || payload["code"] != "recovery" {
			t.Fatalf("recovery prepare code=%d payload=%v", code, payload)
		}
	})
	t.Run("operation and web upgrade mutex", func(t *testing.T) {
		srv, _, _, session, csrf := newCLIManageFixture(t, nil)
		srv.runtime.ops.mu.Lock()
		srv.runtime.ops.cliRunning = true
		srv.runtime.ops.mu.Unlock()
		code, view := apiJSONCall(t, srv, session, csrf, http.MethodGet, "/api/multica/cli/versions", nil)
		if code != http.StatusOK || view["disabled_code"] != "busy" || view["allowed"] != false {
			t.Fatalf("busy view code=%d view=%v", code, view)
		}
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/prepare", map[string]any{
			"action": "install", "version": "0.17.1",
		})
		if code != http.StatusConflict || payload["code"] != "busy" {
			t.Fatalf("busy prepare code=%d payload=%v", code, payload)
		}
		code, _ = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/web/upgrade", map[string]any{})
		if code != http.StatusConflict {
			t.Fatalf("web upgrade while CLI operation running code=%d, want 409", code)
		}
	})
	t.Run("web upgrade blocks CLI operations", func(t *testing.T) {
		srv, _, _, session, csrf := newCLIManageFixture(t, nil)
		if !srv.updates.beginUpgrade() {
			t.Fatal("could not mark web upgrade active")
		}
		code, view := apiJSONCall(t, srv, session, csrf, http.MethodGet, "/api/multica/cli/versions", nil)
		if code != http.StatusOK || view["disabled_code"] != "busy" || view["allowed"] != false {
			t.Fatalf("web busy view code=%d view=%v", code, view)
		}
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/prepare", map[string]any{
			"action": "install", "version": "0.17.1",
		})
		if code != http.StatusConflict || payload["code"] != "busy" {
			t.Fatalf("web busy prepare code=%d payload=%v", code, payload)
		}
	})
	t.Run("container boundary", func(t *testing.T) {
		srv, _, dir, session, csrf := newCLIManageFixture(t, func(env *testEnv, _ string, _, _ string) {
			env.cfg.NativeMode = false
		})
		code, view := apiJSONCall(t, srv, session, csrf, http.MethodGet, "/api/multica/cli/versions", nil)
		if code != http.StatusOK || view["container"] != true || view["allowed"] != false ||
			view["disabled_code"] != "container" {
			t.Fatalf("container view code=%d view=%v", code, view)
		}
		code, _ = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/prepare", map[string]any{
			"action": "install", "version": "0.17.1",
		})
		if code != http.StatusForbidden {
			t.Fatalf("container prepare code=%d, want 403", code)
		}
		code, _ = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/install", map[string]any{"confirm_token": "x"})
		if code != http.StatusForbidden {
			t.Fatalf("container install code=%d, want 403", code)
		}
		if _, err := os.Stat(filepath.Join(dir, "bin", "multica")); err == nil {
			t.Fatal("container prepare/install wrote a binary")
		}
	})
}

func TestCLIRecommendedVersionSorting(t *testing.T) {
	original := append([]string(nil), VerifiedMulticaCLIVersions...)
	defer func() { VerifiedMulticaCLIVersions = original }()
	VerifiedMulticaCLIVersions = []string{"0.16.0", "0.18.0-beta.1", "0.17.1"}
	sorted := verifiedCLIVersionsSorted()
	want := []string{"0.17.1", "0.16.0", "0.18.0-beta.1"}
	if len(sorted) != len(want) {
		t.Fatalf("sorted = %v", sorted)
	}
	for i := range want {
		if sorted[i] != want[i] {
			t.Fatalf("sorted = %v want %v", sorted, want)
		}
	}
	if got := recommendedCLIVersion(); got != "0.17.1" {
		t.Fatalf("recommended = %q, want 0.17.1", got)
	}
}

func TestCLIPrepareValidationExpiryAndInstall(t *testing.T) {
	srv, _, _, session, csrf := newCLIManageFixture(t, nil)
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/prepare", map[string]any{
		"action": "install", "version": "0.18.0",
	})
	if code != http.StatusBadRequest || payload["code"] != "bad_version" {
		t.Fatalf("unverified version prepare code=%d payload=%v", code, payload)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/prepare", map[string]any{
		"action": "install", "version": "0.17.1;rm",
	})
	if code != http.StatusBadRequest || payload["code"] != "bad_version" {
		t.Fatalf("malformed version prepare code=%d payload=%v", code, payload)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/prepare", map[string]any{
		"action": "upgrade", "version": "0.17.1",
	})
	if code != http.StatusConflict || payload["code"] != "not_installed" {
		t.Fatalf("upgrade while missing code=%d payload=%v", code, payload)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/install", map[string]any{})
	if code != http.StatusBadRequest {
		t.Fatalf("empty token install code=%d, want 400", code)
	}

	// Token expires after the five-minute window.
	code, prepared := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/prepare", map[string]any{
		"action": "install", "version": "0.17.1",
	})
	if code != http.StatusOK {
		t.Fatalf("prepare code=%d payload=%v", code, prepared)
	}
	preview, _ := prepared["preview"].(map[string]any)
	if preview["action"] != "install" || preview["version"] != "0.17.1" ||
		!strings.Contains(preview["warning"].(string), "后台服务保持停止") {
		t.Fatalf("preview = %v", preview)
	}
	expiredToken, _ := prepared["confirm_token"].(string)
	if expiredToken == "" {
		t.Fatalf("missing confirm token: %v", prepared)
	}
	originalNow := srv.confirm.now
	baseNow := originalNow()
	srv.confirm.now = func() time.Time { return baseNow.Add(6 * time.Minute) }
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/install", map[string]any{
		"confirm_token": expiredToken,
	})
	srv.confirm.now = originalNow
	if code != http.StatusForbidden || !strings.Contains(payload["error"].(string), "过期") {
		t.Fatalf("expired token install code=%d payload=%v", code, payload)
	}

	// Fresh confirm and successful install.
	code, prepared = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/prepare", map[string]any{
		"action": "install", "version": "0.17.1",
	})
	if code != http.StatusOK {
		t.Fatalf("second prepare code=%d payload=%v", code, prepared)
	}
	token, _ := prepared["confirm_token"].(string)
	code, started := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/install", map[string]any{
		"confirm_token": token,
	})
	if code != http.StatusAccepted {
		t.Fatalf("install code=%d payload=%v", code, started)
	}
	opID, _ := started["operation_id"].(string)
	if opID == "" {
		t.Fatalf("missing operation id: %v", started)
	}
	// A second session cannot read this operation.
	otherSession, otherCSRF := newBAPISession(t, srv)
	code, _ = apiJSONCall(t, srv, otherSession, otherCSRF, http.MethodGet, "/api/multica/operations/"+opID, nil)
	if code != http.StatusNotFound {
		t.Fatalf("other session operation code=%d, want 404", code)
	}
	// Replaying the consumed token is rejected.
	code, _ = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/install", map[string]any{
		"confirm_token": token,
	})
	if code == http.StatusAccepted || code == http.StatusOK {
		t.Fatalf("replay accepted: code=%d", code)
	}

	op := waitCLIOperation(t, srv, session, csrf, opID)
	if op["status"] != "success" {
		t.Fatalf("operation = %v", op)
	}
	steps, _ := op["steps"].([]any)
	if len(steps) != 4 {
		t.Fatalf("steps = %v", steps)
	}
	for _, raw := range steps {
		step, _ := raw.(map[string]any)
		if step["status"] != "success" {
			t.Fatalf("step not success: %v", step)
		}
	}
	cli, _ := op["cli"].(map[string]any)
	if cli["ok"] != true || cli["action"] != CLIActionInstall || cli["version"] != "0.17.1" ||
		cli["daemon_running"] != false || cli["daemon_needs_restart"] != false {
		t.Fatalf("cli result = %v", cli)
	}
	// Daemon was stopped and stays stopped.
	if srv.runtime.daemon.Running() {
		t.Fatal("daemon was started by CLI install")
	}
	target := cliInstallPath(srv.runtime.cfg)
	raw, err := os.ReadFile(target)
	if err != nil || !strings.Contains(string(raw), "multica 0.17.1") {
		t.Fatalf("installed binary err=%v content=%q", err, string(raw))
	}
	code, view := apiJSONCall(t, srv, session, csrf, http.MethodGet, "/api/multica/cli/versions", nil)
	if code != http.StatusOK || view["current_state"] != "verified" || view["disabled_code"] != "up_to_date" {
		t.Fatalf("post-install view code=%d view=%v", code, view)
	}
}

func TestCLIPrepareRejectsStaleTokenAfterStateChange(t *testing.T) {
	srv, _, _, session, csrf := newCLIManageFixture(t, nil)
	code, prepared := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/prepare", map[string]any{
		"action": "install", "version": "0.17.1",
	})
	if code != http.StatusOK {
		t.Fatalf("prepare code=%d payload=%v", code, prepared)
	}
	token, _ := prepared["confirm_token"].(string)
	// Host state changes between prepare and install: a CLI appears.
	target := cliInstallPath(srv.runtime.cfg)
	writeManagedCLI(t, target, "0.17.1")
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/install", map[string]any{
		"confirm_token": token,
	})
	if code != http.StatusConflict {
		t.Fatalf("stale state install code=%d payload=%v", code, payload)
	}
	if srv.runtime.ops.cliOperationRunning() {
		t.Fatal("operation started despite stale state")
	}
}

func TestCLINonManagedTargetRequiresBackupConsent(t *testing.T) {
	srv, _, _, session, csrf := newCLIManageFixture(t, func(env *testEnv, _ string, _, target string) {
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFakeCLI(t, target, "0.16.0")
		env.cfg.RunCommand = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return []byte("multica 0.16.0\n"), nil
		}
	})
	code, view := apiJSONCall(t, srv, session, csrf, http.MethodGet, "/api/multica/cli/versions", nil)
	if code != http.StatusOK || view["backup_required"] != true || view["action"] != CLIActionUpgrade {
		t.Fatalf("view code=%d view=%v", code, view)
	}
	code, prepared := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/prepare", map[string]any{
		"action": "upgrade", "version": "0.17.1",
	})
	if code != http.StatusOK || prepared["confirm_token"] != "" || prepared["backup_required"] != true {
		t.Fatalf("no-consent prepare code=%d payload=%v", code, prepared)
	}
	preview, _ := prepared["preview"].(map[string]any)
	if preview["backup_required"] != true || preview["backup_consent"] != false {
		t.Fatalf("no-consent preview = %v", preview)
	}
	code, prepared = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/prepare", map[string]any{
		"action": "upgrade", "version": "0.17.1", "backup_consent": true,
	})
	if code != http.StatusOK {
		t.Fatalf("consent prepare code=%d payload=%v", code, prepared)
	}
	token, _ := prepared["confirm_token"].(string)
	if token == "" {
		t.Fatalf("consent prepare missing token: %v", prepared)
	}
	code, started := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/install", map[string]any{
		"confirm_token": token,
	})
	if code != http.StatusAccepted {
		t.Fatalf("install code=%d payload=%v", code, started)
	}
	opID, _ := started["operation_id"].(string)
	op := waitCLIOperation(t, srv, session, csrf, opID)
	if op["status"] != "success" {
		t.Fatalf("operation = %v", op)
	}
	cli, _ := op["cli"].(map[string]any)
	backupPath, _ := cli["backup"].(string)
	if backupPath == "" {
		t.Fatalf("non-managed target not backed up: %v", cli)
	}
	backupRaw, err := os.ReadFile(backupPath)
	if err != nil || !strings.Contains(string(backupRaw), "multica 0.16.0") {
		t.Fatalf("backup err=%v content=%q", err, string(backupRaw))
	}
}

func TestCLIRollbackBehavior(t *testing.T) {
	setup := func(t *testing.T) (Config, string, string) {
		t.Helper()
		dir := t.TempDir()
		offlineDir := filepath.Join(dir, "offline")
		installDir := filepath.Join(dir, "bin")
		if err := os.MkdirAll(offlineDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(installDir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeFakeCLI(t, filepath.Join(offlineDir, "multica"), "0.17.1")
		raw, err := os.ReadFile(filepath.Join(offlineDir, "multica"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(offlineDir, "SHA256SUMS"), []byte(sha256HexBytes(raw)+"  multica\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(installDir, "multica")
		cfg := Config{Home: dir, NativeMode: true, CLIOfflineDir: offlineDir, CLIInstallDir: installDir}
		cfg.LookPath = func(name string) (string, error) {
			if name == "multica" {
				if _, statErr := os.Stat(target); statErr == nil {
					return target, nil
				}
			}
			return "", errors.New("not found")
		}
		return cfg, offlineDir, installDir
	}

	t.Run("restores binary and stamp after switch failure", func(t *testing.T) {
		cfg, offlineDir, installDir := setup(t)
		target := filepath.Join(installDir, "multica")
		stampPath := filepath.Join(installDir, CLIVersionStampFile)
		oldRaw := []byte("#!/bin/sh\necho old\n")
		if err := os.WriteFile(target, oldRaw, 0o755); err != nil {
			t.Fatal(err)
		}
		oldStamp := "0.16.0\n" + strings.Repeat("a", 64) + "\n"
		if err := os.WriteFile(stampPath, []byte(oldStamp), 0o600); err != nil {
			t.Fatal(err)
		}
		result, err := InstallMulticaCLI(t.Context(), cfg, InstallCLIOptions{
			Version: "0.17.1", InstallDir: installDir, OfflineDir: offlineDir,
			TestHook: func(phase string) error {
				if phase == "after_switch" {
					return errors.New("injected switch failure")
				}
				return nil
			},
		})
		if err == nil || !strings.Contains(err.Error(), "injected switch failure") {
			t.Fatalf("install err = %v", err)
		}
		if !result.RolledBack || !result.RollbackOK || result.RecoveryRequire {
			t.Fatalf("result = %+v", result)
		}
		gotRaw, readErr := os.ReadFile(target)
		if readErr != nil || string(gotRaw) != string(oldRaw) {
			t.Fatalf("target not restored: err=%v content=%q", readErr, string(gotRaw))
		}
		gotStamp, readErr := os.ReadFile(stampPath)
		if readErr != nil || string(gotStamp) != oldStamp {
			t.Fatalf("stamp not restored: err=%v content=%q", readErr, string(gotStamp))
		}
	})

	t.Run("cleans first install artifacts after switch failure", func(t *testing.T) {
		cfg, offlineDir, installDir := setup(t)
		result, err := InstallMulticaCLI(t.Context(), cfg, InstallCLIOptions{
			Version: "0.17.1", InstallDir: installDir, OfflineDir: offlineDir,
			TestHook: func(phase string) error {
				if phase == "after_switch" {
					return errors.New("injected failure")
				}
				return nil
			},
		})
		if err == nil {
			t.Fatal("expected failure")
		}
		if !result.RolledBack || !result.RollbackOK {
			t.Fatalf("result = %+v", result)
		}
		if _, statErr := os.Stat(filepath.Join(installDir, "multica")); !os.IsNotExist(statErr) {
			t.Fatalf("first-install target left behind: %v", statErr)
		}
		if _, statErr := os.Stat(filepath.Join(installDir, CLIVersionStampFile)); !os.IsNotExist(statErr) {
			t.Fatalf("first-install stamp left behind: %v", statErr)
		}
	})

	t.Run("rollback failure requires recovery and blocks writes", func(t *testing.T) {
		cfg, offlineDir, installDir := setup(t)
		target := filepath.Join(installDir, "multica")
		if err := os.WriteFile(target, []byte("#!/bin/sh\necho old\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		result, err := InstallMulticaCLI(t.Context(), cfg, InstallCLIOptions{
			Version: "0.17.1", InstallDir: installDir, OfflineDir: offlineDir,
			TestHook: func(phase string) error {
				if phase == "after_switch" {
					backups, _ := filepath.Glob(filepath.Join(installDir, "multica.bak.*"))
					for _, path := range backups {
						_ = os.Remove(path)
					}
					return errors.New("injected switch failure")
				}
				return nil
			},
		})
		if err == nil || !errors.Is(err, ErrCLIRollbackFailed) {
			t.Fatalf("install err = %v", err)
		}
		if !result.RolledBack || result.RollbackOK || !result.RecoveryRequire {
			t.Fatalf("result = %+v", result)
		}
		if !strings.Contains(err.Error(), "恢复原版本未完成") {
			t.Fatalf("error missing recovery guidance: %v", err)
		}
	})

	t.Run("trusted sha mismatch rejects package", func(t *testing.T) {
		cfg, offlineDir, installDir := setup(t)
		target := filepath.Join(installDir, "multica")
		oldRaw := []byte("#!/bin/sh\necho old\n")
		if err := os.WriteFile(target, oldRaw, 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := InstallMulticaCLI(t.Context(), cfg, InstallCLIOptions{
			Version: "0.17.1", InstallDir: installDir, OfflineDir: offlineDir,
			TrustedSHA256: map[string]string{"0.17.1": strings.Repeat("0", 64)},
		})
		if err == nil || !strings.Contains(err.Error(), "可信 SHA-256") {
			t.Fatalf("trusted sha error = %v", err)
		}
		gotRaw, readErr := os.ReadFile(target)
		if readErr != nil || string(gotRaw) != string(oldRaw) {
			t.Fatalf("target changed after trusted sha mismatch: err=%v content=%q", readErr, string(gotRaw))
		}
	})

	t.Run("offline install never touches network", func(t *testing.T) {
		cfg, offlineDir, installDir := setup(t)
		requests := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests++
			http.NotFound(w, r)
		}))
		defer server.Close()
		cfg.CLIDownloadBaseURL = server.URL
		result, err := InstallMulticaCLI(t.Context(), cfg, InstallCLIOptions{
			Version: "0.17.1", InstallDir: installDir, OfflineDir: offlineDir,
			DownloadBaseURL: server.URL,
		})
		if err != nil {
			t.Fatalf("offline install: %v", err)
		}
		if result.Source != "offline" || requests != 0 {
			t.Fatalf("source=%q requests=%d", result.Source, requests)
		}
	})
}

func TestCLIInstallLeavesManagedDaemonRunningWithoutRestart(t *testing.T) {
	srv, _, dir, session, csrf := newCLIManageFixture(t, func(env *testEnv, dir, _, _ string) {
		state := filepath.Join(dir, "systemd-state")
		bin := filepath.Join(dir, "systemd-bin")
		if err := os.MkdirAll(state, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(bin, 0o700); err != nil {
			t.Fatal(err)
		}
		systemctl := filepath.Join(bin, "systemctl")
		writeTestScript(t, systemctl, fakeSystemctlScript)
		if err := os.WriteFile(filepath.Join(state, "next_pid"), []byte("111\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(state, "active"), []byte{}, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(state, "pid"), []byte("111\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		env.cfg.DaemonBackend = DaemonBackendSystemd
		env.cfg.DaemonUnit = "multica-daemon@main.service"
		env.cfg.Systemctl = systemctl
		env.cfg.DaemonEnvFile = filepath.Join(dir, "daemon.env")
		env.cfg.StatusTimeout = 2 * time.Second
		env.cfg.Environ = func() []string {
			return append(os.Environ(), "FAKE_SYSTEMCTL_STATE="+state)
		}
	})
	code, view := apiJSONCall(t, srv, session, csrf, http.MethodGet, "/api/multica/cli/versions", nil)
	if code != http.StatusOK || view["daemon_running"] != true || view["daemon_owned"] != true {
		t.Fatalf("view code=%d view=%v", code, view)
	}
	code, prepared := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/prepare", map[string]any{
		"action": "install", "version": "0.17.1",
	})
	if code != http.StatusOK {
		t.Fatalf("prepare code=%d payload=%v", code, prepared)
	}
	preview, _ := prepared["preview"].(map[string]any)
	if preview["daemon_running"] != true || !strings.Contains(preview["warning"].(string), "不会自动重启") {
		t.Fatalf("preview = %v", preview)
	}
	token, _ := prepared["confirm_token"].(string)
	code, started := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/install", map[string]any{
		"confirm_token": token,
	})
	if code != http.StatusAccepted {
		t.Fatalf("install code=%d payload=%v", code, started)
	}
	opID, _ := started["operation_id"].(string)
	op := waitCLIOperation(t, srv, session, csrf, opID)
	if op["status"] != "success" {
		t.Fatalf("operation = %v", op)
	}
	cli, _ := op["cli"].(map[string]any)
	if cli["daemon_running"] != true || cli["daemon_owned"] != true || cli["daemon_needs_restart"] != true {
		t.Fatalf("cli daemon result = %v", cli)
	}
	if calls := readCalls(t, filepath.Join(dir, "systemd-state")); strings.Contains(calls, "restart") || strings.Contains(calls, "start") || strings.Contains(calls, "stop") {
		t.Fatalf("CLI install invoked daemon lifecycle commands: %q", calls)
	}
}

func TestCLIInfoViewRunningOperationKeepsAllowedFalse(t *testing.T) {
	srv, _, _, _, _ := newCLIManageFixture(t, nil)
	srv.runtime.ops.mu.Lock()
	srv.runtime.ops.operations["op-running"] = &Operation{ID: "op-running", SessionID: "sess-1", Status: "running"}
	srv.runtime.ops.latestCLI["sess-1"] = "op-running"
	srv.runtime.ops.mu.Unlock()
	gate := srv.runtime.refreshVersionGate()
	daemon := srv.runtime.daemon.StatusView()
	view := srv.runtime.buildCLIInfoView(gate, daemon, "sess-1", false)
	if view.OperationID != "op-running" {
		t.Fatalf("operation id = %q, want op-running", view.OperationID)
	}
	if view.Allowed {
		t.Fatalf("allowed must stay false while an operation is running: %+v", view)
	}
	if view.DisabledCode != "busy" {
		t.Fatalf("disabled code = %q, want busy", view.DisabledCode)
	}
}

func TestCLIInfoViewDaemonNeedsRestartComparison(t *testing.T) {
	srv, _, _, _, _ := newCLIManageFixture(t, func(_ *testEnv, _ string, _, target string) {
		writeManagedCLI(t, target, "0.17.1")
	})
	gate := srv.runtime.refreshVersionGate()
	if !gate.Verified || gate.Version != "0.17.1" {
		t.Fatalf("gate = %+v", gate)
	}
	cases := []struct {
		name   string
		daemon DaemonStatusView
		want   bool
	}{
		{
			name:   "running older daemon",
			daemon: DaemonStatusView{Running: true, Owned: true, Version: "0.16.0"},
			want:   true,
		},
		{
			name:   "running same version",
			daemon: DaemonStatusView{Running: true, Owned: true, Version: "0.17.1"},
			want:   false,
		},
		{
			name:   "running unknown daemon version",
			daemon: DaemonStatusView{Running: true, Owned: true},
			want:   true,
		},
		{
			name:   "stopped daemon",
			daemon: DaemonStatusView{Running: false, Version: "0.16.0"},
			want:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			view := srv.runtime.buildCLIInfoView(gate, tc.daemon, "", false)
			if view.DaemonNeedsRestart != tc.want {
				t.Fatalf("daemon_needs_restart = %v, want %v (view=%+v)", view.DaemonNeedsRestart, tc.want, view)
			}
		})
	}
}

func TestCLIDrawerBugfixScriptMarkers(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("static", "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	js := string(raw)
	for _, want := range []string{
		"function cliApplySummary(view)",
		"function cliRefreshSummaryAfterOperation()",
		"cliRefreshSummaryAfterOperation();",
		`getJSON("/api/multica/cli/versions"`,
		"function cliViewNeedsRestart(view)",
		"后台服务待重启生效",
		"daemon_needs_restart",
		"var restartVisible = needsRestart && !!view.daemon_owned;",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js missing %q", want)
		}
	}
	idx := strings.Index(js, `if (op.status === "success")`)
	if idx < 0 || !strings.Contains(js[idx:idx+240], "cliRefreshSummaryAfterOperation();") {
		t.Errorf("successful terminal operation does not refresh the drawer summary")
	}
}
