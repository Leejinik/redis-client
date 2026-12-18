package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"time"

	wruntime "github.com/wailsapp/wails/v2/pkg/runtime"

	"redis-client/internal/mdb"
	"redis-client/internal/profile"
	"redis-client/internal/rc"
	"redis-client/internal/topo"
	"redis-client/internal/updater"
)

// App is the root struct bound to Wails. Every exported method is callable from
// the React frontend via the generated bindings.
type App struct {
	ctx      context.Context
	profiles *profile.Store
	mgr      *rc.Manager
	db       *mdb.Manager
	updater  *updater.Updater

	// version is set from main() after NewApp(); the updater is built lazily on
	// startup once we know the value.
	version string

	installing atomic.Bool // single-flight guard for installUpdate
}

func NewApp() *App { return &App{} }

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	store, err := profile.New()
	if err != nil {
		fmt.Println("profile store init failed:", err)
	}
	a.profiles = store
	a.mgr = rc.NewManager(a.emit)
	a.db = mdb.NewManager()

	if a.version == "" {
		a.version = "dev"
	}
	home, _ := os.UserHomeDir()
	cfgDir := filepath.Join(home, ".redis-client")
	a.updater = updater.New(updater.Config{
		Owner:          "Leejinik",
		Repo:           "redis-client",
		AssetName:      releaseAssetName(),
		CurrentVersion: a.version,
		ConfigDir:      cfgDir,
	})
	if exe, err := os.Executable(); err == nil {
		a.updater.CleanupLeftovers(exe)
	}
}

// releaseAssetName is the GitHub Release asset this build should look for. It
// must match the filenames produced by .github/workflows/release.yml character
// for character: when the GitHub API is rate-limited the updater falls back to
// assembling the download URL from this name (see internal/updater/updater.go).
func releaseAssetName() string {
	switch runtime.GOOS {
	case "linux":
		// e.g. redis-client-linux-amd64. GOARCH keeps this honest if an arm64
		// job is ever added to the workflow.
		return "redis-client-linux-" + runtime.GOARCH
	case "darwin":
		// One universal .app (Intel + Apple Silicon), zipped by the macOS job.
		return "redis-client-macos-universal.zip"
	default:
		return "redis-client.exe"
	}
}

func (a *App) shutdown(ctx context.Context) {
	if a.mgr != nil {
		a.mgr.CloseAll()
	}
	if a.db != nil {
		a.db.CloseAll()
	}
}

func (a *App) emit(event string, data interface{}) {
	if a.ctx != nil {
		wruntime.EventsEmit(a.ctx, event, data)
	}
}

// ---- Profile management ----

func (a *App) ListProfiles() ([]profile.Profile, error) {
	if a.profiles == nil {
		return nil, fmt.Errorf("profile store not initialized")
	}
	return a.profiles.List()
}

func (a *App) GetProfile(id string) (profile.Profile, error) {
	if a.profiles == nil {
		return profile.Profile{}, fmt.Errorf("profile store not initialized")
	}
	return a.profiles.Get(id)
}

func (a *App) SaveProfile(p profile.Profile) (profile.Profile, error) {
	if a.profiles == nil {
		return p, fmt.Errorf("profile store not initialized")
	}
	saved, err := a.profiles.Save(p)
	if err != nil {
		return saved, err
	}
	// drop any live connection so the next Connect uses the updated config
	if saved.ID != "" {
		a.Disconnect(saved.ID)
	}
	return saved, nil
}

func (a *App) DeleteProfile(id string) error {
	if a.profiles == nil {
		return fmt.Errorf("profile store not initialized")
	}
	a.Disconnect(id)
	return a.profiles.Delete(id)
}

// ---- Connection ----

// Connect resolves the master (and starts the failover watcher) for a profile,
// returning the initial topology. Servers that discovery found beyond the
// profile's node list (often the user typed a single IP) are written back to
// the profile, so a later connect can start from any of them.
func (a *App) Connect(profileID string) (topo.Topology, error) {
	p, err := a.profiles.Get(profileID)
	if err != nil {
		return topo.Topology{}, err
	}
	t, err := a.mgr.Connect(a.ctx, p)
	if err == nil && len(t.FoundNodes) > 0 {
		// Saved straight to the store, not via SaveProfile, so the live
		// connection stays up.
		p.Nodes = appendNew(p.Nodes, t.FoundNodes)
		if _, serr := a.profiles.Save(p); serr != nil {
			t.Warnings = append(t.Warnings, "찾은 서버를 프로필에 저장하지 못했습니다: "+serr.Error())
			t.FoundNodes = nil
		}
	}
	return t, err
}

// appendNew appends the items of add that base doesn't already contain.
func appendNew(base, add []string) []string {
	out := append([]string(nil), base...)
	have := map[string]bool{}
	for _, s := range base {
		have[s] = true
	}
	for _, s := range add {
		if !have[s] {
			have[s] = true
			out = append(out, s)
		}
	}
	return out
}

func (a *App) Disconnect(profileID string) {
	if a.mgr != nil {
		a.mgr.Disconnect(profileID)
	}
	if a.db != nil {
		a.db.Disconnect(profileID)
	}
}

// IsConnected reports the Redis connection; the MariaDB login rides along and
// is reported by GetDBInfo.
func (a *App) IsConnected(profileID string) bool {
	return a.mgr != nil && a.mgr.IsConnected(profileID)
}

// ---- MariaDB (alongside Redis) ----

// ConnectDB logs in to the profile's MariaDB, trying its servers in order. The
// frontend calls it right after Connect; a failure here leaves Redis usable.
func (a *App) ConnectDB(profileID string) (mdb.Info, error) {
	p, err := a.profiles.Get(profileID)
	if err != nil {
		return mdb.Info{}, err
	}
	if !p.HasDB() {
		return mdb.Info{}, fmt.Errorf("프로필에 MariaDB 사용자가 없습니다")
	}
	return a.db.Connect(a.ctx, p)
}

// GetDBInfo returns what ConnectDB reported for a live MariaDB connection.
func (a *App) GetDBInfo(profileID string) (mdb.Info, error) {
	return a.db.Info(profileID)
}

// LookupCheckpoints returns the DB rows (name, unit, conversion, device) for
// checkpoint ids, so Redis checkpoint values can be read in context.
func (a *App) LookupCheckpoints(profileID string, ids []int64) ([]mdb.CheckpointInfo, error) {
	return a.db.LookupCheckpoints(a.ctx, profileID, ids)
}

func (a *App) GetTopology(profileID string) (topo.Topology, error) {
	conn, err := a.mgr.Conn(profileID)
	if err != nil {
		return topo.Topology{}, err
	}
	return conn.Topology(), nil
}

// ---- Reads ----

func (a *App) ScanKeys(profileID string, cursor uint64, match string, count int64) (rc.ScanResult, error) {
	conn, err := a.mgr.Conn(profileID)
	if err != nil {
		return rc.ScanResult{}, err
	}
	return conn.ScanKeys(a.ctx, cursor, match, count)
}

func (a *App) KeyMeta(profileID, key string) (rc.KeyMeta, error) {
	conn, err := a.mgr.Conn(profileID)
	if err != nil {
		return rc.KeyMeta{}, err
	}
	return conn.KeyMeta(a.ctx, key)
}

func (a *App) ReadValue(profileID, key string) (rc.ValueResult, error) {
	conn, err := a.mgr.Conn(profileID)
	if err != nil {
		return rc.ValueResult{}, err
	}
	return conn.ReadValue(a.ctx, key)
}

func (a *App) MGetRange(profileID, prefix string, from, to int64) ([]rc.RangeItem, error) {
	conn, err := a.mgr.Conn(profileID)
	if err != nil {
		return nil, err
	}
	return conn.MGetRange(a.ctx, prefix, from, to)
}

func (a *App) MGet(profileID string, keys []string) ([]rc.RangeItem, error) {
	conn, err := a.mgr.Conn(profileID)
	if err != nil {
		return nil, err
	}
	return conn.MGet(a.ctx, keys)
}

// ---- Writes (guarded) ----

func (a *App) Write(profileID string, ops []rc.WriteOp) ([]rc.WriteResult, error) {
	conn, err := a.mgr.Conn(profileID)
	if err != nil {
		return nil, err
	}
	return conn.Write(a.ctx, ops)
}

// --- Auto-update --------------------------------------------------------

// GetCurrentVersion returns the build-time version (or "dev" for local builds).
func (a *App) GetCurrentVersion() string {
	if a.updater == nil {
		return a.version
	}
	return a.updater.CurrentVersion()
}

// CheckForUpdate queries GitHub Releases for a newer build. Pure check — it
// does NOT record an auto-apply attempt.
func (a *App) CheckForUpdate() (updater.UpdateInfo, error) {
	if a.updater == nil {
		return updater.UpdateInfo{CurrentVersion: a.version}, nil
	}
	return a.updater.Check(a.ctx)
}

// UpdateInstallSupported tells the frontend whether "update now" installs in
// the app (Windows) or only opens the release page (Linux, macOS).
func (a *App) UpdateInstallSupported() bool { return updater.InstallSupported() }

// ApplyUpdate is the manual "update now" button. It installs the new version
// the same way the startup path does (download to %TEMP%, verify, hand off to
// the new exe, quit). If the in-app install cannot start, it falls back to
// opening the release page in the browser and returns the reason.
func (a *App) ApplyUpdate(info updater.UpdateInfo) error {
	if a.updater == nil {
		return errors.New("updater not initialised")
	}
	if updater.InstallSupported() {
		err := a.installUpdate(info)
		if err == nil {
			return nil
		}
		a.openReleasePage(info)
		return fmt.Errorf("자동 설치 실패, 다운로드 페이지를 엽니다: %w", err)
	}
	a.openReleasePage(info)
	return nil
}

func (a *App) openReleasePage(info updater.UpdateInfo) {
	url := "https://github.com/Leejinik/redis-client/releases/latest"
	if info.LatestVersion != "" {
		url = fmt.Sprintf("https://github.com/Leejinik/redis-client/releases/tag/%s", info.LatestVersion)
	}
	wruntime.BrowserOpenURL(a.ctx, url)
}

// installUpdate stages and verifies the new exe, starts it in install mode,
// and quits this app once the installer confirms it is alive. Single-flight:
// a second call while one is running returns an error.
func (a *App) installUpdate(info updater.UpdateInfo) error {
	if !a.installing.CompareAndSwap(false, true) {
		return errors.New("이미 업데이트를 설치하는 중입니다")
	}
	a.updater.Logf("install %s → %s: download %s", a.version, info.LatestVersion, info.DownloadURL)
	staged, err := a.updater.Stage(a.ctx, info)
	if err != nil {
		a.installing.Store(false)
		a.updater.Logf("install aborted (download/verify): %v", err)
		return err
	}
	inst, err := a.updater.Launch(staged, info)
	if err != nil {
		a.installing.Store(false)
		a.updater.Logf("install aborted (launch): %v", err)
		return err
	}
	a.updater.Logf("installer is running; quitting %s", a.version)
	go func() {
		time.Sleep(1500 * time.Millisecond) // let the frontend show "installing…"
		// If the installer died meanwhile (killed by an antivirus) or gave up
		// (this app was frozen past its 30 s wait), nobody would start an app
		// after we quit. Stay open; the manual badge comes back.
		if !inst.Alive() {
			a.updater.Logf("installer is gone before quitting; staying on %s", a.version)
			a.installing.Store(false)
			wruntime.EventsEmit(a.ctx, "update:cancelled")
			return
		}
		wruntime.Quit(a.ctx)
	}()
	// The installer waits 30 s for this process to exit. If we are still alive
	// after 45 s, quitting was blocked (e.g. a "discard unsaved changes?" prompt)
	// and the installer gave up without changing anything: allow another try.
	time.AfterFunc(45*time.Second, func() {
		a.updater.Logf("still running 45 s after handing off; install did not happen")
		a.installing.Store(false)
	})
	return nil
}

// GetPendingReleaseNotes returns release notes stashed by the previous version
// right before it triggered the update, iff they belong to the current binary
// version. Returns nil when there's nothing to show.
func (a *App) GetPendingReleaseNotes() *updater.PendingNotes {
	if a.updater == nil {
		return nil
	}
	notes, ok, _ := a.updater.LoadPendingNotes()
	if !ok {
		return nil
	}
	return &notes
}

// MarkReleaseNotesSeen deletes the stashed notes file so it won't pop again.
func (a *App) MarkReleaseNotesSeen() error {
	if a.updater == nil {
		return nil
	}
	return a.updater.ClearPendingNotes()
}

// AutoUpdate is the startup update check. If a newer release exists it installs
// it (Applying=true, the app quits shortly and the new version starts). It
// falls back to the manual badge (Blocked=true) when installing is not
// supported, when this run follows a failed install (--skip-update), when the
// same target already failed maxAutoTries times, or when staging fails.
func (a *App) AutoUpdate() updater.AutoUpdateResult {
	if a.updater == nil {
		return updater.AutoUpdateResult{}
	}
	if updater.StartedByUpdate() {
		a.updater.Logf("started by update as %s", a.version)
	}
	info, err := a.updater.Check(a.ctx)
	if err != nil {
		a.updater.Logf("check failed: %v", err)
		return updater.AutoUpdateResult{Info: info}
	}
	if !info.Available {
		return updater.AutoUpdateResult{Info: info}
	}
	block := func(reason string) updater.AutoUpdateResult {
		a.updater.Logf("auto-update %s → %s not applied: %s", a.version, info.LatestVersion, reason)
		return updater.AutoUpdateResult{Blocked: true, Reason: reason, Info: info}
	}
	switch {
	case !updater.InstallSupported():
		return block("이 OS에서는 자동 설치를 지원하지 않습니다")
	case updater.SkipUpdateRequested():
		return block("직전 설치가 실패해 이번 실행에서는 자동 설치를 건너뜁니다")
	case !a.updater.ShouldAutoApply(info):
		return block("이 버전 자동 설치가 여러 번 실패해 멈췄습니다")
	}
	if err := a.installUpdate(info); err != nil {
		return block(err.Error())
	}
	return updater.AutoUpdateResult{Applying: true, Info: info}
}
