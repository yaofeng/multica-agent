package web

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func dshTestBundleBytes(t *testing.T, name, version, rangeExpr string) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "dsh-runtime.tgz")
	writeDSHTestBundle(t, path, name, version, rangeExpr)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestResolveDSHProfileBundleFallsBackToBundledDataDir(t *testing.T) {
	env, _ := setupHarnessTestEnv(t, map[string]string{"dsh": "0.3.0-rc.5", "codex": "1.0.0", "claude": "1.0.0"})
	cfg := dshProfileTestConfig(env, "", "")
	bundled := filepath.Join(cfg.DataDir, harnessDSHProfileBundleDirName, harnessDSHProfileBundleFileName)
	writeDSHTestBundle(t, bundled, harnessDSHPluginPackage, "0.2.1-private.1", ">=0.2.2-rc.1 <0.3.0")

	resolved := resolveDSHProfileBundle(cfg)
	if resolved.Path != bundled || resolved.Source != harnessDSHProfileBundleSourceData || resolved.Configured {
		t.Fatalf("bundled resolution = %+v, want %s from data dir", resolved, bundled)
	}
	if got := configuredDSHProfileBundle(cfg); got != bundled {
		t.Fatalf("configuredDSHProfileBundle = %q, want %q", got, bundled)
	}
	// Compatibility metadata must also fall back to the bundled artifact when
	// no profile is installed yet.
	compat := dshCompatibilityFor(cfg, "0.3.0-rc.5")
	if compat == nil || compat.Source != "bundle" || compat.Requirement != ">=0.2.2-rc.1 <0.3.0" || !compat.CurrentCompatible {
		t.Fatalf("compat from bundled tgz = %+v", compat)
	}

	explicit := filepath.Join(t.TempDir(), "custom-bundle.tgz")
	writeDSHTestBundle(t, explicit, harnessDSHPluginPackage, "0.2.1-private.1", ">=0.2.2-rc.1 <0.3.0")
	envCfg := dshProfileTestConfig(env, "", explicit)
	envResolved := resolveDSHProfileBundle(envCfg)
	if envResolved.Path != explicit || envResolved.Source != harnessDSHProfileBundleSourceEnv || !envResolved.Configured {
		t.Fatalf("explicit resolution = %+v, want env %s", envResolved, explicit)
	}

	// An explicitly empty env var keeps its documented "disable automatic
	// install" meaning even when the standalone data dir has a bundled tgz.
	disabledCfg := dshProfileTestConfig(env, "", "")
	baseEnv := disabledCfg.Environ
	disabledCfg.Env = func(string) string { return "" }
	disabledCfg.Environ = func() []string {
		return append(baseEnv(), harnessDSHProfileBundleEnv+"=")
	}
	disabled := resolveDSHProfileBundle(disabledCfg)
	if disabled.Path != "" || !disabled.Configured || disabled.Source != harnessDSHProfileBundleSourceEnv {
		t.Fatalf("disabled resolution = %+v, want explicit empty env", disabled)
	}
	view := dshProfileViewForConfig(disabledCfg)
	if view.BundleAvailable || view.BundleLabel() != "已禁用（环境变量为空）" {
		t.Fatalf("disabled profile bundle view = %+v", view)
	}
	if !view.BundleDisabled || view.BundleSource != harnessDSHProfileBundleSourceEnv {
		t.Fatalf("disabled profile bundle flags = %+v", view)
	}
}

func TestDSHProfileDisabledBundleHidesUploadAndExplainsRecovery(t *testing.T) {
	env, _ := setupHarnessTestEnv(t, map[string]string{"dsh": "0.3.0-rc.5", "codex": "1.0.0", "claude": "1.0.0"})
	home := env.cfg.Home
	cfg := dshProfileTestConfig(env, filepath.Join(home, ".dsh"), "")
	baseEnv := cfg.Environ
	cfg.Env = func(string) string { return "" }
	cfg.Environ = func() []string {
		return append(baseEnv(), harnessDSHProfileBundleEnv+"=")
	}
	if _, err := ensureHarnessInitialized(cfg); err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	session, _ := loginSession(t, srv)
	page := performRequest(srv, http.MethodGet, "/harness", nil, nil, session)
	if page.Code != http.StatusOK {
		t.Fatalf("GET /harness status = %d", page.Code)
	}
	body := page.Body.String()
	for _, want := range []string{
		`data-harness-dsh-profile`,
		`data-dsh-bundle-available="false"`,
		`data-dsh-bundle-disabled="true"`,
		`data-harness-dsh-bundle-disabled-note`,
		harnessDSHProfileBundleEnv + "=",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("disabled bundle page missing %q", want)
		}
	}
	for _, forbidden := range []string{"harness-dsh-bundle-input", "上传 bundle (.tgz)"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("disabled bundle page still rendered upload control %q", forbidden)
		}
	}
	api := performRequest(srv, http.MethodGet, "/api/harness", nil, nil, session)
	if api.Code != http.StatusOK {
		t.Fatalf("GET /api/harness status = %d", api.Code)
	}
	apiData := map[string]any{}
	if err := json.Unmarshal(api.Body.Bytes(), &apiData); err != nil {
		t.Fatal(err)
	}
	tools, _ := apiData["tools"].([]any)
	found := false
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		if tool["id"] != "dsh" {
			continue
		}
		profile, _ := tool["dsh_profile"].(map[string]any)
		if profile["bundle_disabled"] == true && profile["bundle_available"] == false && profile["bundle_source"] == harnessDSHProfileBundleSourceEnv {
			found = true
		}
	}
	if !found {
		t.Fatalf("API should report disabled DSH bundle: %+v", apiData)
	}
	csrf := overviewCSRF(t, srv, session)
	valid := dshTestBundleBytes(t, harnessDSHPluginPackage, "0.2.1-private.1", ">=0.2.2-rc.1 <0.3.0")
	rec, data := dshBundleUploadRequest(t, srv, session, csrf, "dsh-runtime.tgz", valid)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("disabled bundle upload status = %d %v", rec.Code, data)
	}
	if msg, _ := data["error"].(string); !strings.Contains(msg, harnessDSHProfileBundleEnv) {
		t.Fatalf("disabled bundle upload error = %q", msg)
	}
}

func TestApplyHarnessVersionDSHAutoInstallsBundledDataDirBundle(t *testing.T) {
	env, root := setupHarnessTestEnv(t, map[string]string{"dsh": "0.3.0-rc.5", "codex": "1.0.0", "claude": "1.0.0"})
	home := env.cfg.Home
	dshHome := filepath.Join(home, ".dsh")
	cfg := dshProfileTestConfig(env, dshHome, "")
	writeTestPnpmInHarnessPATH(t, home)
	bundled := filepath.Join(cfg.DataDir, harnessDSHProfileBundleDirName, harnessDSHProfileBundleFileName)
	writeDSHTestBundle(t, bundled, harnessDSHPluginPackage, "0.2.1-private.1", ">=0.2.2-rc.1 <0.3.0")
	writeHarnessFile(t, filepath.Join(dshHome, "profiles", "multica", "cordis.patch.yml"), []byte("- id: llm-pi-ai\n"))
	if _, err := ensureHarnessInitialized(cfg); err != nil {
		t.Fatal(err)
	}
	dshBin := filepath.Join(root, "versions", "dsh", "0.3.0-rc.5", "bin", "dsh")
	script := "#!/bin/sh\n" +
		"echo 0.3.0-rc.5\n" +
		"if [ \"$1\" = \"--profile\" ] && [ \"$2\" = \"multica\" ] && [ \"$3\" = \"--probe\" ]; then\n" +
		"  echo '{\"v\":1,\"type\":\"probe\",\"runtime\":\"dsh\",\"plugin_version\":\"0.2.1-private.1\",\"protocol_version\":1}'\n" +
		"  exit 0\n" +
		"fi\n" +
		"if [ \"$1\" = \"plugin\" ] && [ \"$2\" = \"--profile\" ] && [ \"$3\" = \"multica\" ] && [ \"$4\" = \"add\" ]; then\n" +
		"  [ -f \"$5\" ] || exit 2\n" +
		"  mkdir -p \"$DSH_HOME/profiles/multica/node_modules/@multica-ai/dsh-runtime\"\n" +
		"  printf '%s' '{\"name\":\"@multica-ai/dsh-runtime\",\"version\":\"0.2.1-private.1\",\"engines\":{\"dsh\":\">=0.2.2-rc.1 <0.3.0\"}}' > \"$DSH_HOME/profiles/multica/node_modules/@multica-ai/dsh-runtime/package.json\"\n" +
		"  printf '%s' '{\"name\":\"dsh-profile-multica\",\"dependencies\":{\"@multica-ai/dsh-runtime\":\"0.2.1-private.1\"}}' > \"$DSH_HOME/profiles/multica/package.json\"\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 1\n"
	if err := os.WriteFile(dshBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	tool, _ := harnessToolByID("dsh")
	res := applyHarnessVersion(context.Background(), cfg, tool, harnessActionSwitch, "0.3.0-rc.5")
	if !res.OK {
		t.Fatalf("bundled auto-install switch result = %+v", res)
	}
	if !strings.Contains(res.Steps[1].Detail, "已自动安装 DSH profile bundle") {
		t.Fatalf("verify detail = %q", res.Steps[1].Detail)
	}
	if status := inspectDSHProfile(cfg, nil); !status.OK() {
		t.Fatalf("profile after bundled auto-install = %+v", status)
	}
	view := buildHarnessToolView(cfg, emptyHarnessSelection(), tool)
	if view.DSHProfile == nil || !view.DSHProfile.OK || view.DSHProfile.State != dshProfileStateOK {
		t.Fatalf("profile card view = %+v", view.DSHProfile)
	}
}

func dshBundleUploadRequest(t *testing.T, srv *Server, session *http.Cookie, csrf, filename string, payload []byte) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("bundle", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, srv.scheme()+"://127.0.0.1:18443/api/harness/dsh/bundle", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Origin", srv.scheme()+"://127.0.0.1:18443")
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	if session != nil {
		req.AddCookie(session)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	data := map[string]any{}
	if rec.Body.Len() > 0 {
		_ = json.Unmarshal(rec.Body.Bytes(), &data)
	}
	return rec, data
}

func TestHarnessDSHBundleUploadEndpointInstallsProfile(t *testing.T) {
	env, _ := setupHarnessTestEnv(t, map[string]string{"dsh": "0.3.0-rc.5", "codex": "1.0.0", "claude": "1.0.0"})
	home := env.cfg.Home
	dshHome := filepath.Join(home, ".dsh")
	cfg := dshProfileTestConfig(env, dshHome, "")
	if _, err := ensureHarnessInitialized(cfg); err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	session, _ := loginSession(t, srv)
	csrf := overviewCSRF(t, srv, session)

	oldInstall := harnessDSHProfileBundleInstall
	defer func() { harnessDSHProfileBundleInstall = oldInstall }()
	calledBundle := ""
	harnessDSHProfileBundleInstall = func(ctx context.Context, cfg Config, binPath, bundlePath string, baseEnv []string) error {
		calledBundle = bundlePath
		if _, err := os.Stat(bundlePath); err != nil {
			return err
		}
		profileDir := filepath.Join(dshHome, "profiles", "multica")
		runtimeDir := filepath.Join(profileDir, "node_modules", "@multica-ai", "dsh-runtime")
		if err := os.MkdirAll(runtimeDir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(runtimeDir, "package.json"), []byte(`{"name":"@multica-ai/dsh-runtime","version":"0.2.1-private.1","engines":{"dsh":">=0.2.2-rc.1 <0.3.0"}}`), 0o644); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(profileDir, "package.json"), []byte(`{"name":"dsh-profile-multica","private":true,"dsh":{"profile":{"bundles":["@multica-ai/dsh-runtime"]}}}`), 0o644)
	}

	valid := dshTestBundleBytes(t, harnessDSHPluginPackage, "0.2.1-private.1", ">=0.2.2-rc.1 <0.3.0")
	dest := filepath.Join(cfg.DataDir, harnessDSHProfileBundleDirName, harnessDSHProfileBundleFileName)

	// Before the profile is initialized the section and upload fallback are
	// visible so the user can act on the missing profile.
	before := performRequest(srv, http.MethodGet, "/harness", nil, nil, session)
	if before.Code != http.StatusOK || !strings.Contains(before.Body.String(), "data-harness-dsh-profile") ||
		!strings.Contains(before.Body.String(), "harness-dsh-bundle-input") {
		t.Fatalf("harness page should show DSH profile section when missing (status=%d)", before.Code)
	}

	if rec, _ := dshBundleUploadRequest(t, srv, nil, "", "dsh-runtime.tgz", valid); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated upload status = %d, want 401", rec.Code)
	}
	if rec, _ := dshBundleUploadRequest(t, srv, session, "wrong-csrf", "dsh-runtime.tgz", valid); rec.Code != http.StatusForbidden {
		t.Fatalf("bad csrf upload status = %d, want 403", rec.Code)
	}
	wrongPkg := dshTestBundleBytes(t, "@other/runtime", "1.0.0", ">=0.1.0")
	if rec, data := dshBundleUploadRequest(t, srv, session, csrf, "wrong.tgz", wrongPkg); rec.Code != http.StatusBadRequest {
		t.Fatalf("wrong package upload status = %d %v", rec.Code, data)
	} else if msg, _ := data["error"].(string); !strings.Contains(msg, "包名") {
		t.Fatalf("wrong package upload error = %q", msg)
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("invalid upload created destination: %v", err)
	}
	notArchive := []byte("not a gzip archive")
	if rec, _ := dshBundleUploadRequest(t, srv, session, csrf, "bad.tgz", notArchive); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid archive upload status = %d, want 400", rec.Code)
	}

	rec, data := dshBundleUploadRequest(t, srv, session, csrf, "dsh-runtime.tgz", valid)
	if rec.Code != http.StatusOK || data["ok"] != true || data["installed"] != true {
		t.Fatalf("valid upload = %d %v", rec.Code, data)
	}
	if calledBundle != dest {
		t.Fatalf("profile installer bundle path = %q, want %q", calledBundle, dest)
	}
	stored, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(stored, valid) {
		t.Fatalf("stored bundle mismatch: err=%v bytes=%d", err, len(stored))
	}
	profile, _ := data["profile"].(map[string]any)
	if profile["ok"] != true || profile["state"] != dshProfileStateOK {
		t.Fatalf("upload profile payload = %+v", profile)
	}
	if status := inspectDSHProfile(cfg, nil); !status.OK() {
		t.Fatalf("profile after upload = %+v", status)
	}

	// A rejected replacement must leave the working bundle untouched.
	if rec, _ := dshBundleUploadRequest(t, srv, session, csrf, "wrong.tgz", wrongPkg); rec.Code != http.StatusBadRequest {
		t.Fatalf("replacement invalid upload status = %d", rec.Code)
	}
	stored, _ = os.ReadFile(dest)
	if !bytes.Equal(stored, valid) {
		t.Fatalf("invalid replacement modified existing bundle")
	}

	page := performRequest(srv, http.MethodGet, "/harness", nil, nil, session)
	if page.Code != http.StatusOK {
		t.Fatalf("GET /harness status = %d", page.Code)
	}
	// Once the profile is ready and the bundle is available the entire section
	// is hidden; the API still exposes the full profile state.
	if strings.Contains(page.Body.String(), "data-harness-dsh-profile") ||
		strings.Contains(page.Body.String(), "harness-dsh-bundle-input") ||
		strings.Contains(page.Body.String(), "DSH 运行时 profile") {
		t.Fatalf("ready DSH profile section should be hidden from the Harness page")
	}
	api := performRequest(srv, http.MethodGet, "/api/harness", nil, nil, session)
	if api.Code != http.StatusOK {
		t.Fatalf("GET /api/harness status = %d", api.Code)
	}
	apiData := map[string]any{}
	if err := json.Unmarshal(api.Body.Bytes(), &apiData); err != nil {
		t.Fatal(err)
	}
	tools, _ := apiData["tools"].([]any)
	foundProfile := false
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		if tool["id"] != "dsh" {
			continue
		}
		profile, _ := tool["dsh_profile"].(map[string]any)
		if profile["ok"] == true && profile["bundle_available"] == true {
			foundProfile = true
		}
	}
	if !foundProfile {
		t.Fatalf("API should still report ready DSH profile: %+v", apiData)
	}
}

func TestDSHProfileSectionStaysVisibleWhenReadyButBundleUnavailable(t *testing.T) {
	env, _ := setupHarnessTestEnv(t, map[string]string{"dsh": "0.3.0-rc.5", "codex": "1.0.0", "claude": "1.0.0"})
	home := env.cfg.Home
	dshHome := filepath.Join(home, ".dsh")
	// Valid multica profile, but no bundle configured/bundled: the section must
	// stay visible so the user can upload/recover the local bundle fallback.
	writeDSHPluginManifest(t, home, "0.2.1-private.1", ">=0.2.2-rc.1 <0.3.0")
	cfg := dshProfileTestConfig(env, dshHome, "")
	writeTestPnpmInHarnessPATH(t, home)
	if _, err := ensureHarnessInitialized(cfg); err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	session, _ := loginSession(t, srv)
	page := performRequest(srv, http.MethodGet, "/harness", nil, nil, session)
	if page.Code != http.StatusOK {
		t.Fatalf("GET /harness status = %d", page.Code)
	}
	for _, want := range []string{`data-harness-dsh-profile`, `data-dsh-profile-state="ok"`, `data-dsh-bundle-available="false"`, "harness-dsh-bundle-input"} {
		if !strings.Contains(page.Body.String(), want) {
			t.Fatalf("ready profile with missing bundle should show section, missing %q", want)
		}
	}
}

func TestHarnessDSHBundleUploadWithoutDSHInstalledSavesForLater(t *testing.T) {
	env, _ := setupHarnessTestEnv(t, map[string]string{"codex": "1.0.0"})
	cfg := dshProfileTestConfig(env, filepath.Join(env.cfg.Home, ".dsh"), "")
	if _, err := ensureHarnessInitialized(cfg); err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	session, _ := loginSession(t, srv)
	csrf := overviewCSRF(t, srv, session)
	valid := dshTestBundleBytes(t, harnessDSHPluginPackage, "0.2.1-private.1", ">=0.2.2-rc.1 <0.3.0")
	rec, data := dshBundleUploadRequest(t, srv, session, csrf, "dsh-runtime.tgz", valid)
	if rec.Code != http.StatusOK || data["ok"] != true || data["installed"] != false {
		t.Fatalf("upload without DSH = %d %v", rec.Code, data)
	}
	dest := filepath.Join(cfg.DataDir, harnessDSHProfileBundleDirName, harnessDSHProfileBundleFileName)
	if _, err := os.Stat(dest); err != nil {
		t.Fatalf("bundle not saved for later: %v", err)
	}
	profile, _ := data["profile"].(map[string]any)
	if profile["ok"] == true || profile["bundle_available"] != true {
		t.Fatalf("profile payload without DSH = %+v", profile)
	}
	msg, _ := data["message"].(string)
	if !strings.Contains(msg, "安装 DSH 后") {
		t.Fatalf("upload without DSH message = %q", msg)
	}
}
