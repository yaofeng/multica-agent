package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNormalizeDeviceName(t *testing.T) {
	valid := map[string]string{
		"dev-test":              "dev-test",
		"  dev-test  ":          "dev-test",
		"中文设备-1":                "中文设备-1",
		"a.b_c":                 "a.b_c",
		strings.Repeat("a", 64): strings.Repeat("a", 64),
	}
	for raw, want := range valid {
		got, err := normalizeDeviceName(raw)
		if err != nil || got != want {
			t.Errorf("normalizeDeviceName(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}

	invalid := []string{
		"",
		"   ",
		strings.Repeat("a", 65),
		"bad name",
		"bad/name",
		"bad;name",
		"bad\nname",
		"-leading",
		".leading",
		"_leading",
	}
	for _, raw := range invalid {
		if got, err := normalizeDeviceName(raw); err == nil {
			t.Errorf("normalizeDeviceName(%q) = %q, want error", raw, got)
		}
	}
}

func TestMulticaDeviceRowRendersEditControl(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	view := singleCardBaseView()
	view.DeviceName = "新设备-1"
	html := executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
	for _, want := range []string{
		`id="device-name-view"`,
		`id="overview-device-name">新设备-1</span>`,
		`id="device-name-edit" class="btn device-edit-btn" aria-label="编辑设备名称" title="编辑设备名称">`,
		`data-current="新设备-1" hidden autocomplete="off"`,
		`type="text" maxlength="64" value="新设备-1" aria-label="设备名称"`,
		`id="device-name-cancel"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("device row missing %q:\n%s", want, html)
		}
	}

	readonly := singleCardBaseView()
	readonly.DeviceName = "新设备-1"
	readonly.Status.ManualRecovery = true
	readonlyHTML := executeTestPage(t, "multica", multicaPageData{View: readonly, CSRF: "csrf", Now: now})
	if !strings.Contains(readonlyHTML, `title="编辑设备名称" disabled>`) {
		t.Errorf("read-only device edit button not disabled:\n%s", readonlyHTML)
	}

	fallback := singleCardBaseView()
	fallback.DeviceName = ""
	fallback.Daemon.Device = "dev-test"
	fallbackHTML := executeTestPage(t, "multica", multicaPageData{View: fallback, CSRF: "csrf", Now: now})
	if !strings.Contains(fallbackHTML, `data-current="dev-test"`) || !strings.Contains(fallbackHTML, `value="dev-test"`) {
		t.Errorf("device edit form did not fall back to daemon device:\n%s", fallbackHTML)
	}
}

func TestRuntimeDeviceNameStateValidation(t *testing.T) {
	store, statePath, keyPath, clock := newStateTestStore(t)
	if err := store.Start(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var parsed State
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"bad name", "-leading", strings.Repeat("a", 65)} {
		mutated := parsed
		mutated.Runtime.DeviceName = invalid
		data, err := json.Marshal(mutated)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(statePath, data, 0o600); err != nil {
			t.Fatal(err)
		}
		fresh := NewStore(statePath, keyPath, clock.Now)
		if err := fresh.Start(); !errors.Is(err, ErrStateCorrupt) {
			t.Fatalf("invalid device name %q Start error = %v, want ErrStateCorrupt", invalid, err)
		}
	}

	valid := parsed
	valid.Runtime.DeviceName = "新设备-1"
	data, err := json.Marshal(valid)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	fresh := NewStore(statePath, keyPath, clock.Now)
	if err := fresh.Start(); err != nil {
		t.Fatalf("valid device name Start error = %v", err)
	}
	snapshot, err := fresh.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Runtime.DeviceName != "新设备-1" {
		t.Fatalf("persisted device name = %q", snapshot.Runtime.DeviceName)
	}
}

func TestDeviceNameChangeAPIStoppedDaemon(t *testing.T) {
	argsLog := filepath.Join(t.TempDir(), "args.log")
	scriptBody := `if [ "$3" = "daemon" ] && [ "$4" = "start" ]; then
  printf 'start\n' >> "$FAKE_ARGS_LOG"
  exit 0
fi
if [ "$3" = "daemon" ] && [ "$4" = "status" ]; then
  printf '{"status":"stopped"}\n'
  exit 0
fi
exit 0`
	srv, _ := startBEnv(t, func(env *testEnv) {
		env.cfg.DeviceName = "dev-old"
		env.cfg.Environ = func() []string {
			return []string{"PATH=/usr/bin:/bin", "FAKE_ARGS_LOG=" + argsLog}
		}
		writeFakeMultica(t, env.cfg.MulticaCLI, scriptBody)
	})
	session, csrf := newBAPISession(t, srv)

	code, preview := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/device-name/preview", map[string]any{"name": " 新设备-1 "})
	if code != http.StatusOK {
		t.Fatalf("preview code=%d payload=%v", code, preview)
	}
	if preview["old"] != "dev-old" || preview["new"] != "新设备-1" || preview["changed"] != true || preview["restart_required"] != false {
		t.Fatalf("preview payload = %v", preview)
	}
	token, _ := preview["confirm_token"].(string)
	if token == "" {
		t.Fatalf("preview missing confirm_token: %v", preview)
	}
	if impact, _ := preview["impact"].(string); !strings.Contains(impact, "下次启动") {
		t.Fatalf("stopped-daemon impact = %q", impact)
	}

	for _, body := range []map[string]any{
		{"name": ""},
		{"name": "bad name"},
		{"name": strings.Repeat("a", 65)},
		{"name": "dev-old"},
	} {
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/device-name/preview", body)
		if code != http.StatusBadRequest {
			t.Errorf("preview %v code=%d payload=%v, want 400", body, code, payload)
		}
	}

	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/device-name/save", map[string]any{"name": "新设备-1", "confirm_token": "wrong-token"})
	if code != http.StatusForbidden {
		t.Fatalf("save with wrong token code=%d payload=%v, want 403", code, payload)
	}

	// A missing login must not matter while the daemon is stopped; saving only
	// persists the override and must not start the daemon.
	code, saved := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/device-name/save", map[string]any{"name": "新设备-1", "confirm_token": token})
	if code != http.StatusOK {
		t.Fatalf("save code=%d payload=%v", code, saved)
	}
	view := decodeMulticaPageView(t, saved)
	if view.DeviceName != "新设备-1" {
		t.Fatalf("saved view device name = %q", view.DeviceName)
	}
	if view.Daemon.Running || srv.runtime.daemon.Running() {
		t.Fatal("saving while stopped unexpectedly started the daemon")
	}
	if _, err := os.Stat(argsLog); !os.IsNotExist(err) {
		raw, _ := os.ReadFile(argsLog)
		t.Fatalf("saving while stopped invoked daemon start: %q", raw)
	}
	snapshot, err := srv.runtime.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Runtime.DeviceName != "新设备-1" {
		t.Fatalf("state device name = %q", snapshot.Runtime.DeviceName)
	}

	// Confirm tokens are single-use.
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/device-name/save", map[string]any{"name": "新设备-1", "confirm_token": token})
	if code == http.StatusOK {
		t.Fatalf("reused token accepted: %v", payload)
	}

	overviewPayload := apiJSONCallGet(t, srv, session, "/api/overview")
	rawOverview, err := json.Marshal(overviewPayload)
	if err != nil {
		t.Fatal(err)
	}
	var overview Overview
	if err := json.Unmarshal(rawOverview, &overview); err != nil {
		t.Fatal(err)
	}
	if overview.Device != "新设备-1" {
		t.Fatalf("overview device = %q, want 新设备-1", overview.Device)
	}
}

func TestDeviceNameChangeAPIRestartsRunningDaemon(t *testing.T) {
	argsLog := filepath.Join(t.TempDir(), "args.log")
	nameFile := filepath.Join(t.TempDir(), "name.txt")
	scriptBody := `if [ "$3" = "daemon" ] && [ "$4" = "start" ]; then
  printf '%s\n' "$@" >> "$FAKE_ARGS_LOG"
  prev=""
  for arg in "$@"; do
    if [ "$prev" = "--device-name" ]; then
      printf '%s' "$arg" > "$FAKE_NAME_FILE"
    fi
    prev="$arg"
  done
  trap 'exit 0' TERM
  exec sleep 30
fi
if [ "$3" = "daemon" ] && [ "$4" = "status" ]; then
  if [ -s "$FAKE_NAME_FILE" ]; then
    printf '{"status":"running","device_name":"%s","device_id":"device-123"}\n' "$(cat "$FAKE_NAME_FILE")"
  else
    printf '{"status":"stopped"}\n'
  fi
  exit 0
fi
exit 0`
	srv, _ := startBEnv(t, func(env *testEnv) {
		env.cfg.DeviceName = "dev-old"
		env.cfg.DaemonStartGrace = 50 * time.Millisecond
		env.cfg.DaemonStopGrace = 500 * time.Millisecond
		env.cfg.Environ = func() []string {
			return []string{"PATH=/usr/bin:/bin", "FAKE_ARGS_LOG=" + argsLog, "FAKE_NAME_FILE=" + nameFile}
		}
		writeFakeMultica(t, env.cfg.MulticaCLI, scriptBody)
		seedInheritedProfileLogin(t, env)
	})
	session, csrf := newBAPISession(t, srv)

	code, startPayload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/daemon/start", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("daemon start code=%d payload=%v", code, startPayload)
	}
	startView := decodeMulticaPageView(t, startPayload)
	if startView.Status.State != MulticaStateRunning || startView.DeviceName != "dev-old" {
		t.Fatalf("started view = device=%q status=%+v", startView.DeviceName, startView.Status)
	}

	code, preview := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/device-name/preview", map[string]any{"name": "renamed-device"})
	if code != http.StatusOK {
		t.Fatalf("preview code=%d payload=%v", code, preview)
	}
	if preview["old"] != "dev-old" || preview["new"] != "renamed-device" || preview["restart_required"] != true {
		t.Fatalf("running preview payload = %v", preview)
	}
	if impact, _ := preview["impact"].(string); !strings.Contains(impact, "重启 daemon") {
		t.Fatalf("running-daemon impact = %q", impact)
	}
	token, _ := preview["confirm_token"].(string)
	if token == "" {
		t.Fatalf("preview missing confirm_token: %v", preview)
	}
	code, saved := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/device-name/save", map[string]any{"name": "renamed-device", "confirm_token": token})
	if code != http.StatusOK {
		t.Fatalf("save code=%d payload=%v", code, saved)
	}
	view := decodeMulticaPageView(t, saved)
	if view.DeviceName != "renamed-device" {
		t.Fatalf("saved view device name = %q", view.DeviceName)
	}
	if !view.Daemon.Running || view.Status.State != MulticaStateRunning {
		t.Fatalf("saved view daemon/status = %+v / %+v", view.Daemon, view.Status)
	}
	if view.Daemon.Device != "renamed-device" {
		t.Fatalf("saved view reported daemon device = %q", view.Daemon.Device)
	}

	logRaw, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	argsText := string(logRaw)
	if strings.Count(argsText, "--device-name") != 2 {
		t.Fatalf("daemon start count = %d, args:\n%s", strings.Count(argsText, "--device-name"), argsText)
	}
	if !strings.Contains(argsText, "--device-name\ndev-old\n") || !strings.Contains(argsText, "--device-name\nrenamed-device\n") {
		t.Fatalf("daemon args did not switch device name:\n%s", argsText)
	}
	snapshot, err := srv.runtime.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Runtime.DeviceName != "renamed-device" {
		t.Fatalf("state device name = %q", snapshot.Runtime.DeviceName)
	}
}

func TestDeviceNamePreviewRejectsReadOnlyState(t *testing.T) {
	srv, _ := startBEnv(t, func(env *testEnv) {
		env.cfg.DeviceName = "dev-old"
		writeFakeMultica(t, env.cfg.MulticaCLI, `if [ "$3" = "daemon" ] && [ "$4" = "status" ]; then
  printf '{"status":"stopped"}\n'
fi
exit 0`)
	})
	session, csrf := newBAPISession(t, srv)
	srv.runtime.lockErr = ErrRuntimeLockBusy
	code, preview := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/device-name/preview", map[string]any{"name": "dev-new"})
	if code != http.StatusConflict {
		t.Fatalf("read-only preview code=%d payload=%v, want 409", code, preview)
	}
	if preview["error"] != "另一个入口持有运行锁" {
		t.Fatalf("read-only preview error = %v", preview["error"])
	}
	if _, ok := preview["confirm_token"]; ok {
		t.Fatalf("read-only preview issued confirm token: %v", preview)
	}
	saveCode, saved := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/device-name/save", map[string]any{"name": "dev-new", "confirm_token": "synthetic-token"})
	if saveCode != code || saved["error"] != preview["error"] {
		t.Fatalf("preview/save read-only mismatch: preview=(%d %v) save=(%d %v)", code, preview["error"], saveCode, saved["error"])
	}
}

func TestDeviceNameSavePersistsWhenDaemonRestartFails(t *testing.T) {
	nameFile := filepath.Join(t.TempDir(), "name.txt")
	countFile := filepath.Join(t.TempDir(), "starts.txt")
	scriptBody := `if [ "$3" = "daemon" ] && [ "$4" = "start" ]; then
  if [ -s "$FAKE_COUNT_FILE" ]; then
    echo "synthetic start failure" >&2
    exit 1
  fi
  printf '1' > "$FAKE_COUNT_FILE"
  prev=""
  for arg in "$@"; do
    if [ "$prev" = "--device-name" ]; then
      printf '%s' "$arg" > "$FAKE_NAME_FILE"
    fi
    prev="$arg"
  done
  trap 'exit 0' TERM
  exec sleep 30
fi
if [ "$3" = "daemon" ] && [ "$4" = "status" ]; then
  if [ -s "$FAKE_NAME_FILE" ]; then
    printf '{"status":"running","device_name":"%s"}\n' "$(cat "$FAKE_NAME_FILE")"
  else
    printf '{"status":"stopped"}\n'
  fi
  exit 0
fi
exit 0`
	srv, _ := startBEnv(t, func(env *testEnv) {
		env.cfg.DeviceName = "dev-old"
		env.cfg.DaemonStartGrace = 50 * time.Millisecond
		env.cfg.DaemonStopGrace = 500 * time.Millisecond
		env.cfg.Environ = func() []string {
			return []string{"PATH=/usr/bin:/bin", "FAKE_NAME_FILE=" + nameFile, "FAKE_COUNT_FILE=" + countFile}
		}
		writeFakeMultica(t, env.cfg.MulticaCLI, scriptBody)
		seedInheritedProfileLogin(t, env)
	})
	session, csrf := newBAPISession(t, srv)
	code, startPayload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/daemon/start", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("daemon start code=%d payload=%v", code, startPayload)
	}
	code, preview := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/device-name/preview", map[string]any{"name": "broken-device"})
	if code != http.StatusOK {
		t.Fatalf("preview code=%d payload=%v", code, preview)
	}
	token, _ := preview["confirm_token"].(string)
	code, saved := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/device-name/save", map[string]any{"name": "broken-device", "confirm_token": token})
	if code != http.StatusConflict {
		t.Fatalf("save with restart failure code=%d payload=%v, want 409", code, saved)
	}
	if saved["saved"] != true {
		t.Fatalf("restart failure response did not mark saved: %v", saved)
	}
	if msg, _ := saved["error"].(string); !strings.Contains(msg, "设备名称已保存") || !strings.Contains(msg, "daemon 重启失败") {
		t.Fatalf("restart failure message = %q", msg)
	}
	if _, ok := saved["failure"].(map[string]any); !ok {
		t.Fatalf("restart failure response missing failure details: %v", saved)
	}
	snapshot, err := srv.runtime.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Runtime.DeviceName != "broken-device" {
		t.Fatalf("state device name after restart failure = %q", snapshot.Runtime.DeviceName)
	}
}

func TestDeviceNameConfirmTokenRejectsRevisionChange(t *testing.T) {
	srv, _ := startBEnv(t, func(env *testEnv) {
		env.cfg.DeviceName = "dev-old"
		writeFakeMultica(t, env.cfg.MulticaCLI, `if [ "$3" = "daemon" ] && [ "$4" = "status" ]; then
  printf '{"status":"stopped"}\n'
fi
exit 0`)
	})
	session, csrf := newBAPISession(t, srv)
	code, preview := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/device-name/preview", map[string]any{"name": "dev-new"})
	if code != http.StatusOK {
		t.Fatalf("preview code=%d payload=%v", code, preview)
	}
	token, _ := preview["confirm_token"].(string)
	snapshot, err := srv.runtime.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.runtime.store.UpdateWithKeyIfRevision(snapshot.Revision, func(_ []byte, st *State) error {
		st.Runtime.DefaultWorkspace = "ws-concurrent"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	code, saved := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/device-name/save", map[string]any{"name": "dev-new", "confirm_token": token})
	if code != http.StatusConflict {
		t.Fatalf("stale save code=%d payload=%v, want 409", code, saved)
	}
	if msg, _ := saved["error"].(string); !strings.Contains(msg, "重新确认") {
		t.Fatalf("stale save error = %q", msg)
	}
	snapshot, err = srv.runtime.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Runtime.DeviceName != "" {
		t.Fatalf("stale save persisted device name = %q", snapshot.Runtime.DeviceName)
	}
}

func TestRewriteDeviceNameUnitText(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		want    string
		changed bool
	}{
		{
			name:    "separate flag",
			raw:     "[Service]\nExecStart=/usr/bin/multica daemon start --device-name old --foo bar\n",
			want:    "[Service]\nExecStart=/usr/bin/multica daemon start --device-name new --foo bar\n",
			changed: true,
		},
		{
			name:    "equals flag preserves newline",
			raw:     "[Service]\nExecStart=/usr/bin/multica daemon start --device-name=old\n",
			want:    "[Service]\nExecStart=/usr/bin/multica daemon start --device-name=new\n",
			changed: true,
		},
		{
			name:    "same value unchanged",
			raw:     "[Service]\nExecStart=/usr/bin/multica daemon start --device-name new\n",
			want:    "[Service]\nExecStart=/usr/bin/multica daemon start --device-name new\n",
			changed: false,
		},
		{
			name:    "env only unchanged",
			raw:     "[Service]\nEnvironment=MULTICA_DAEMON_DEVICE_NAME=old\nExecStart=/usr/bin/multica daemon start\n",
			want:    "[Service]\nEnvironment=MULTICA_DAEMON_DEVICE_NAME=old\nExecStart=/usr/bin/multica daemon start\n",
			changed: false,
		},
		{
			name:    "flag without value unchanged",
			raw:     "[Service]\nExecStart=/usr/bin/multica daemon start --device-name\n",
			want:    "[Service]\nExecStart=/usr/bin/multica daemon start --device-name\n",
			changed: false,
		},
		{
			name:    "non execstart line ignored",
			raw:     "[Service]\n# ExecStart=/usr/bin/multica --device-name old\nEnvironment=--device-name old\n",
			want:    "[Service]\n# ExecStart=/usr/bin/multica --device-name old\nEnvironment=--device-name old\n",
			changed: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, changed := rewriteDeviceNameUnitText(tc.raw, "new")
			if changed != tc.changed || got != tc.want {
				t.Fatalf("rewrite = (%q, %v), want (%q, %v)", got, changed, tc.want, tc.changed)
			}
		})
	}
}

func TestDaemonRunnerSystemdDeviceNameEnvAndLegacyUnitRewrite(t *testing.T) {
	t.Run("legacy unit flag is rewritten and reloaded", func(t *testing.T) {
		dir := t.TempDir()
		cfg, state, _ := newSystemdRunnerConfig(t, dir)
		unitDir := filepath.Join(cfg.Home, ".config", "systemd", "user")
		if err := os.MkdirAll(unitDir, 0o700); err != nil {
			t.Fatal(err)
		}
		unitPath := filepath.Join(unitDir, "multica-daemon@.service")
		legacy := "[Service]\nEnvironment=MULTICA_DAEMON_DEVICE_NAME=native-host\nEnvironmentFile=-" + cfg.DaemonEnvFile + "\nExecStart=/usr/bin/multica --profile %i daemon start --foreground --no-auto-update --workspaces-root /home/.multica-runs --device-name native-host\n"
		if err := os.WriteFile(unitPath, []byte(legacy), 0o644); err != nil {
			t.Fatal(err)
		}
		runner := NewDaemonRunner(cfg)
		runner.SetDeviceName("新设备-2")
		if err := runner.Start(ConnectionModeTakeover, CredentialTarget{Scheme: "https", Host: "central.example.com"}, "fp"); err != nil {
			t.Fatalf("Start: %v", err)
		}
		envRaw, err := os.ReadFile(cfg.DaemonEnvFile)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(envRaw), "MULTICA_DAEMON_DEVICE_NAME=新设备-2") {
			t.Fatalf("daemon env missing changed device name: %s", envRaw)
		}
		unitRaw, err := os.ReadFile(unitPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(unitRaw), "--device-name 新设备-2") || strings.Contains(string(unitRaw), "--device-name native-host") {
			t.Fatalf("unit was not rewritten: %s", unitRaw)
		}
		if info, err := os.Stat(unitPath); err != nil || info.Mode().Perm() != 0o644 {
			t.Fatalf("unit mode after rewrite = %v, err=%v", info, err)
		}
		if calls := readCalls(t, state); !strings.Contains(calls, "daemon-reload") {
			t.Fatalf("daemon-reload not invoked after unit rewrite: %q", calls)
		}
		runner.Stop(2 * time.Second)
	})

	t.Run("new template reads device name from env file without rewrite", func(t *testing.T) {
		dir := t.TempDir()
		cfg, state, _ := newSystemdRunnerConfig(t, dir)
		unitDir := filepath.Join(cfg.Home, ".config", "systemd", "user")
		if err := os.MkdirAll(unitDir, 0o700); err != nil {
			t.Fatal(err)
		}
		unitPath := filepath.Join(unitDir, "multica-daemon@main.service")
		current := "[Service]\nEnvironment=MULTICA_DAEMON_DEVICE_NAME=native-host\nEnvironmentFile=-" + cfg.DaemonEnvFile + "\nExecStart=/usr/bin/multica --profile %i daemon start --foreground --no-auto-update --workspaces-root /home/.multica-runs\n"
		if err := os.WriteFile(unitPath, []byte(current), 0o644); err != nil {
			t.Fatal(err)
		}
		runner := NewDaemonRunner(cfg)
		runner.SetDeviceName("新设备-3")
		if err := runner.Start(ConnectionModeInherited, CredentialTarget{}, "fp"); err != nil {
			t.Fatalf("Start: %v", err)
		}
		envRaw, err := os.ReadFile(cfg.DaemonEnvFile)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(envRaw), "MULTICA_DAEMON_DEVICE_NAME=新设备-3") {
			t.Fatalf("daemon env missing changed device name: %s", envRaw)
		}
		unitRaw, err := os.ReadFile(unitPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(unitRaw) != current {
			t.Fatalf("env-based unit was unexpectedly rewritten:\n%s", unitRaw)
		}
		if calls := readCalls(t, state); strings.Contains(calls, "daemon-reload") {
			t.Fatalf("daemon-reload unexpectedly invoked without unit rewrite: %q", calls)
		}
		runner.Stop(2 * time.Second)
	})
}
