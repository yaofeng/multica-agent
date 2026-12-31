package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	webUpgradeRecordFile    = "web-upgrade.json"
	upgradeRecordSuccess    = "success"
	upgradeRecordFailed     = "failed"
	containerUpgradeMessage = "当前为容器环境，请更新容器"
)

type webUpgradeRecord struct {
	Status        string `json:"status"`
	TargetVersion string `json:"target_version,omitempty"`
	OldVersion    string `json:"old_version,omitempty"`
	Message       string `json:"message,omitempty"`
	At            string `json:"at,omitempty"`
}

type webVersionView struct {
	CurrentVersion  string `json:"current_version"`
	VersionKnown    bool   `json:"version_known"`
	VersionLabel    string `json:"version_label"`
	LatestVersion   string `json:"latest_version,omitempty"`
	UpdateAvailable bool   `json:"update_available"`
	NativeMode      bool   `json:"native_mode"`
	UpgradeRunning  bool   `json:"upgrade_running"`
	CheckedAt       string `json:"checked_at,omitempty"`
}

type releaseInfo struct {
	Version string
	Token   string
	Assets  map[string]bool
}

type githubReleaseAsset struct {
	Name string `json:"name"`
}

type githubReleasePayload struct {
	TagName    string               `json:"tag_name"`
	Draft      bool                 `json:"draft"`
	Prerelease bool                 `json:"prerelease"`
	Assets     []githubReleaseAsset `json:"assets"`
}

func upgradeRecordPath(cfg Config) string {
	return filepath.Join(cfg.DataDir, webUpgradeRecordFile)
}

func parseUpgradeRecord(raw []byte) *webUpgradeRecord {
	var record webUpgradeRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return nil
	}
	if record.Status != upgradeRecordSuccess && record.Status != upgradeRecordFailed {
		return nil
	}
	return &record
}

func readUpgradeRecord(cfg Config) *webUpgradeRecord {
	raw, err := os.ReadFile(upgradeRecordPath(cfg))
	if err != nil {
		return nil
	}
	return parseUpgradeRecord(raw)
}

func writeUpgradeRecord(cfg Config, record webUpgradeRecord) error {
	raw, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	return writePrivateFileAtomic(upgradeRecordPath(cfg), append(raw, '\n'))
}

// oneLineMessage collapses control characters and bounds diagnostics shown in
// JSON responses and the sidebar note.
func oneLineMessage(raw string, limit int) string {
	raw = strings.TrimSpace(raw)
	var builder strings.Builder
	for _, r := range raw {
		if r == '\n' || r == '\r' || r == '\t' {
			r = ' '
		}
		if r < 0x20 {
			continue
		}
		builder.WriteRune(r)
	}
	out := strings.TrimSpace(builder.String())
	if limit > 0 {
		runes := []rune(out)
		if len(runes) > limit {
			out = string(runes[:limit]) + "…"
		}
	}
	return out
}

type webUpdateManager struct {
	cfg Config

	mu         sync.Mutex
	checkMu    sync.Mutex
	latest     string
	checkedAt  time.Time
	hasChecked bool
	upgrading  bool
	launchedAt time.Time
	running    bool

	// Test seams. Production uses the defaults installed by
	// newWebUpdateManager.
	sleep          func(context.Context, time.Duration) error
	fetchRelease   func(context.Context) (releaseInfo, error)
	prepareUpgrade func(context.Context, Config, releaseInfo, string) error
	launchUpgrade  func(context.Context, Config, string, upgradePlan) error
}

func defaultUpdateSleep(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func newWebUpdateManager(cfg Config) *webUpdateManager {
	cfg = cfg.withDefaults()
	manager := &webUpdateManager{cfg: cfg}
	manager.sleep = defaultUpdateSleep
	manager.fetchRelease = manager.fetchLatestRelease
	manager.prepareUpgrade = prepareUpgradeBinary
	manager.launchUpgrade = defaultLaunchUpgrade
	return manager
}

// Run performs the initial check immediately after the admin listener is
// ready, then checks once per configured interval. Each instance runs at most
// one scheduler; retries happen inside that single round.
func (m *webUpdateManager) Run(ctx context.Context) {
	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return
	}
	m.running = true
	m.mu.Unlock()
	ticker := time.NewTicker(m.cfg.UpdateInterval)
	defer ticker.Stop()
	m.runCheck(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if ctx.Err() != nil {
				return
			}
			m.runCheck(ctx)
		}
	}
}

// errUpdateCheckInProgress is returned when a manual check runs while the
// scheduler or another manual check is already querying GitHub.
var errUpdateCheckInProgress = errors.New("正在检查更新，请稍候。")

func (m *webUpdateManager) recordChecked(info releaseInfo) {
	m.mu.Lock()
	m.latest = info.Version
	m.checkedAt = m.cfg.Now()
	m.hasChecked = true
	m.mu.Unlock()
}

// runCheck performs one detection round: one initial attempt plus up to
// UpdateMaxRetries retries separated by UpdateRetryDelay. On complete failure
// the last successful result stays untouched until the next hourly round.
func (m *webUpdateManager) runCheck(ctx context.Context) bool {
	m.checkMu.Lock()
	defer m.checkMu.Unlock()
	attempts := m.cfg.UpdateMaxRetries + 1
	if attempts < 1 {
		attempts = 1
	}
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			if err := m.sleep(ctx, m.cfg.UpdateRetryDelay); err != nil {
				return false
			}
		}
		if ctx.Err() != nil {
			return false
		}
		info, err := m.fetchRelease(ctx)
		if err != nil {
			continue
		}
		m.recordChecked(info)
		return true
	}
	return false
}

// checkNow performs a single user-triggered check. It never queues behind an
// in-flight check so repeated clicks cannot pile up GitHub requests, and it
// does not retry: the HTTP response carries the outcome back to the sidebar.
func (m *webUpdateManager) checkNow(ctx context.Context) error {
	if !m.checkMu.TryLock() {
		return errUpdateCheckInProgress
	}
	defer m.checkMu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	info, err := m.fetchRelease(ctx)
	if err != nil {
		return err
	}
	m.recordChecked(info)
	return nil
}

func (m *webUpdateManager) fetchLatestRelease(ctx context.Context) (releaseInfo, error) {
	cfg := m.cfg
	callCtx, cancel := context.WithTimeout(ctx, cfg.UpdateRequestTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(callCtx, http.MethodGet, cfg.ReleaseAPIURL, nil)
	if err != nil {
		return releaseInfo{}, fmt.Errorf("构建 Release 请求失败")
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	request.Header.Set("User-Agent", "multica-runtime-manager/"+VersionLabel(currentVersionFor(cfg)))
	response, err := cfg.UpdateHTTPClient.Do(request)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return releaseInfo{}, errors.New("检查更新超时")
		}
		return releaseInfo{}, errors.New("无法连接 GitHub Release 接口")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return releaseInfo{}, fmt.Errorf("GitHub Release 接口返回 HTTP %d", response.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, MaxReleasePayloadBytes+1))
	if err != nil {
		return releaseInfo{}, errors.New("读取 Release 响应失败")
	}
	if len(raw) > MaxReleasePayloadBytes {
		return releaseInfo{}, errors.New("Release 响应过大")
	}
	var payload githubReleasePayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return releaseInfo{}, errors.New("Release 响应格式无效")
	}
	if payload.Draft || payload.Prerelease {
		return releaseInfo{}, errors.New("最新 Release 是草稿或预发布版本")
	}
	version, ok := parseReleaseTag(payload.TagName)
	if !ok {
		return releaseInfo{}, errors.New("Release 标签不是 vX.Y.Z 形式")
	}
	assets := make(map[string]bool, len(payload.Assets))
	for _, asset := range payload.Assets {
		assets[strings.TrimSpace(asset.Name)] = true
	}
	return releaseInfo{Version: version, Token: "v" + version, Assets: assets}, nil
}

func (m *webUpdateManager) snapshot() webVersionView {
	cfg := m.cfg
	current := currentVersionFor(cfg)
	view := webVersionView{
		CurrentVersion: current,
		VersionKnown:   current != "",
		VersionLabel:   VersionLabel(current),
		NativeMode:     cfg.NativeMode,
	}
	m.mu.Lock()
	latest := m.latest
	hasChecked := m.hasChecked
	checkedAt := m.checkedAt
	upgrading := m.upgrading
	launchedAt := m.launchedAt
	record := readUpgradeRecord(cfg)
	if upgrading && !launchedAt.IsZero() {
		if record != nil {
			if at, err := time.Parse(time.RFC3339Nano, record.At); err == nil && !at.Before(launchedAt) {
				upgrading = false
				m.upgrading = false
			}
		}
		if upgrading && cfg.Now().Sub(launchedAt) > 10*time.Minute {
			upgrading = false
			m.upgrading = false
		}
	}
	m.mu.Unlock()
	if hasChecked {
		view.CheckedAt = checkedAt.UTC().Format(time.RFC3339Nano)
		view.LatestVersion = latest
		if current != "" && latest != "" {
			if comparison, ok := compareVersions(latest, current); ok && comparison > 0 {
				view.UpdateAvailable = true
			}
		}
	}
	view.UpgradeRunning = upgrading
	return view
}

// consumeUpgradeResult atomically moves aside the persisted helper result and
// returns it once. A second caller sees no result, so the post-login dialog is
// shown only once even though the record survives restarts on disk.
func (m *webUpdateManager) consumeUpgradeResult() *webUpgradeRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	path := upgradeRecordPath(m.cfg)
	tmp := fmt.Sprintf("%s.consume.%d.%d", path, os.Getpid(), time.Now().UnixNano())
	if err := os.Rename(path, tmp); err != nil {
		return nil
	}
	defer os.Remove(tmp)
	raw, err := os.ReadFile(tmp)
	if err != nil {
		return nil
	}
	record := parseUpgradeRecord(raw)
	if record == nil {
		return nil
	}
	if m.upgrading && !m.launchedAt.IsZero() {
		if at, err := time.Parse(time.RFC3339Nano, record.At); err == nil && !at.Before(m.launchedAt) {
			m.upgrading = false
			m.launchedAt = time.Time{}
		}
	}
	return record
}

// shellUpdateFields copies the cached version state into the sidebar shell.
func (m *webUpdateManager) applyShell(shell *ShellView) {
	if m == nil {
		return
	}
	view := m.snapshot()
	shell.WebVersion = view.VersionLabel
	shell.LatestVersion = view.LatestVersion
	shell.UpdateAvailable = view.UpdateAvailable
	shell.UpgradeRunning = view.UpgradeRunning
	shell.NativeMode = view.NativeMode
}

func requireNativeUpgrade(cfg Config) error {
	if !cfg.NativeMode {
		return errors.New(containerUpgradeMessage)
	}
	return nil
}

func upgradeArchiveName(version, arch string) string {
	return fmt.Sprintf("multica-web-standalone-linux-%s-%s.tar.gz", arch, version)
}
