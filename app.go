package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"kafka-client/internal/certutil"
	"kafka-client/internal/kafka"
	"kafka-client/internal/profile"
	"kafka-client/internal/remotefetch"
	"kafka-client/internal/updater"

	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

// App is the root struct bound to the Wails runtime. Every exported method
// becomes callable from the React frontend.
type App struct {
	ctx      context.Context
	profiles *profile.Store
	manager  *kafka.Manager
	updater  *updater.Updater

	// version is set from main() after NewApp(); the updater is built lazily on
	// startup once we know the value.
	version string

	installing atomic.Bool // single-flight guard for installUpdate

	// In-flight Consume()/ConsumeRange()/tail registrations, keyed by
	// profileID. The UI is single-fetch per profile so we keep at most one
	// entry per id; see claimConsume.
	consumeMu     sync.Mutex
	consumeCancel map[string]*consumeSlot
}

// consumeSlot is one registration in App.consumeCancel. It is held by pointer
// so a finishing call can tell whether the entry is still its own.
type consumeSlot struct {
	cancel context.CancelFunc
}

// claimConsume cancels whatever consume or tail is registered for the profile
// and installs a new registration in its place. The returned release removes
// the registration only if it is still ours and reports whether it was.
//
// The ownership check matters because the cancelled call unwinds after its
// successor has registered. Deleting the entry unconditionally there drops
// the successor's cancel: CancelConsume then finds nothing, a tail keeps
// streaming with no way to stop it, and the next tail runs beside it — every
// record reaches the table twice.
func (a *App) claimConsume(profileID string) (context.Context, func() bool) {
	ctx, cancel := context.WithCancel(a.ctx)
	slot := &consumeSlot{cancel: cancel}
	a.consumeMu.Lock()
	if prev := a.consumeCancel[profileID]; prev != nil {
		prev.cancel()
	}
	a.consumeCancel[profileID] = slot
	a.consumeMu.Unlock()
	return ctx, func() bool {
		a.consumeMu.Lock()
		current := a.consumeCancel[profileID] == slot
		if current {
			delete(a.consumeCancel, profileID)
		}
		a.consumeMu.Unlock()
		cancel()
		return current
	}
}

// NewApp wires up the dependencies.
func NewApp() *App {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	store, err := profile.New(home)
	if err != nil {
		// surfaced via logs; methods will return errors on save attempts.
		fmt.Println("profile store init failed:", err)
	}
	return &App{
		profiles:      store,
		manager:       kafka.NewManager(),
		consumeCancel: map[string]*consumeSlot{},
	}
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	if a.version == "" {
		a.version = "dev"
	}
	configDir := ""
	if a.profiles != nil {
		configDir = a.profiles.Dir()
	}
	a.updater = updater.New(updater.Config{
		Owner:          "Leejinik",
		Repo:           "kafka-client",
		AssetName:      releaseAssetName(),
		CurrentVersion: a.version,
		ConfigDir:      configDir,
	})
	// Sweep leftovers of a previous update (half-copied <exe>.new, old-scheme
	// <exe>.old, the %TEMP% staging folder).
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
		// e.g. kafka-client-linux-amd64. GOARCH keeps this honest if an arm64
		// job is ever added to the workflow.
		return "kafka-client-linux-" + runtime.GOARCH
	case "darwin":
		// One universal .app (Intel + Apple Silicon), zipped by the macOS job.
		return "kafka-client-macos-universal.zip"
	default:
		return "kafka-client.exe"
	}
}

func (a *App) shutdown(ctx context.Context) {
	if a.manager != nil {
		a.manager.CloseAll()
	}
}

// --- Profile management -------------------------------------------------

func (a *App) ListProfiles() ([]profile.Profile, error) {
	return a.profiles.List()
}

func (a *App) SaveProfile(p profile.Profile) (profile.Profile, error) {
	saved, err := a.profiles.Save(p)
	if err != nil {
		return saved, err
	}
	// Drop any existing connection for this profile so the next Connect
	// picks up the updated bootstrap servers / host aliases.
	if saved.ID != "" {
		a.manager.Disconnect(saved.ID)
	}
	return saved, nil
}

func (a *App) DeleteProfile(id string) error {
	a.manager.Disconnect(id)
	return a.profiles.Delete(id)
}

func (a *App) ExportProfiles() (string, error) {
	b, err := a.profiles.Export()
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (a *App) ImportProfiles(jsonText string) (int, error) {
	return a.profiles.Import([]byte(jsonText))
}

func (a *App) ConfigDir() string {
	if a.profiles == nil {
		return ""
	}
	return a.profiles.Dir()
}

// --- Connection ---------------------------------------------------------

// toKafkaTLS maps a stored profile TLS config to the kafka package's transient
// TLS options. Returns nil (PLAINTEXT) when TLS is absent or disabled.
func toKafkaTLS(t *profile.TLSConfig) *kafka.TLSOptions {
	if t == nil || !t.Enabled {
		return nil
	}
	return &kafka.TLSOptions{
		Enabled:            true,
		CACertPEM:          t.CACert,
		ClientCertPEM:      t.ClientCert,
		ClientKeyPEM:       t.ClientKey,
		InsecureSkipVerify: t.InsecureSkipVerify,
		ServerName:         t.ServerName,
	}
}

// RemoteListDir lists a directory on a remote host over SSH (dirs + files),
// powering the FTP-style cert browser in the SSL dialog.
func (a *App) RemoteListDir(host string, port int, user, password, dir string) ([]remotefetch.Entry, error) {
	return remotefetch.ListDir(a.ctx, host, port, user, password, dir)
}

// RemoteReadFile reads a single remote file over SSH and returns its contents
// (used to pull the selected certificate into the dialog).
func (a *App) RemoteReadFile(host string, port int, user, password, path string) (string, error) {
	return remotefetch.ReadFile(a.ctx, host, port, user, password, path)
}

// ParseCert summarizes a PEM certificate (CN/SAN, CA-or-leaf) so the dialog can
// auto-fill the broker hostname and show whether it will be used as a CA
// (truststore) or pinned (broker cert trusted directly).
func (a *App) ParseCert(pemText string) (certutil.Info, error) {
	return certutil.Parse(pemText)
}

// TestConnection probes the given seed brokers, optionally rewriting
// advertised hostnames via the supplied alias map and using the given TLS
// settings (nil / disabled = PLAINTEXT).
func (a *App) TestConnection(servers []string, hostAliases map[string]string, tls *profile.TLSConfig) error {
	return a.manager.Test(a.ctx, servers, hostAliases, toKafkaTLS(tls))
}

// TestConnectionInfo probes the brokers like TestConnection but returns the
// discovered cluster metadata (controller + broker list) so the dialog can
// confirm what it connected to.
func (a *App) TestConnectionInfo(servers []string, hostAliases map[string]string, tls *profile.TLSConfig) (kafka.ClusterInfo, error) {
	return a.manager.TestInfo(a.ctx, servers, hostAliases, toKafkaTLS(tls))
}

func (a *App) Connect(profileID string) error {
	p, err := a.profiles.Get(profileID)
	if err != nil {
		return err
	}
	return a.manager.Connect(a.ctx, profileID, p.BootstrapServers, p.HostAliases, toKafkaTLS(p.TLS))
}

func (a *App) Disconnect(profileID string) {
	a.manager.Disconnect(profileID)
}

func (a *App) IsConnected(profileID string) bool {
	return a.manager.IsConnected(profileID)
}

// --- Admin --------------------------------------------------------------

func (a *App) ListTopics(profileID string) ([]kafka.TopicSummary, error) {
	return a.manager.ListTopics(a.ctx, profileID)
}

func (a *App) ListBrokers(profileID string) ([]kafka.BrokerInfo, error) {
	return a.manager.ListBrokers(a.ctx, profileID)
}

func (a *App) GetTopicPartitions(profileID, topic string) ([]kafka.PartitionDetail, error) {
	return a.manager.GetTopicPartitions(a.ctx, profileID, topic)
}

func (a *App) GetClusterInfo(profileID string) (kafka.ClusterInfo, error) {
	return a.manager.GetClusterInfo(a.ctx, profileID)
}

func (a *App) ListGroupsForTopic(profileID, topic string) ([]kafka.GroupView, error) {
	return a.manager.ListGroupsForTopic(a.ctx, profileID, topic)
}

func (a *App) MessageRates(profileID string, topics []string, lookbackMs int64) ([]kafka.MessageRate, error) {
	return a.manager.MessageRates(a.ctx, profileID, topics, lookbackMs)
}

// TopicEndOffsets returns a point-in-time snapshot of every partition's end
// offset. The frontend rate meter polls this to measure ingress msg/sec
// without consuming records.
func (a *App) TopicEndOffsets(profileID, topic string) (kafka.EndOffsetsSnapshot, error) {
	return a.manager.TopicEndOffsets(a.ctx, profileID, topic)
}

// --- Topic admin --------------------------------------------------------

func (a *App) DescribeTopic(profileID, topic string) (kafka.TopicDescribe, error) {
	return a.manager.DescribeTopic(a.ctx, profileID, topic)
}

func (a *App) CreateTopic(profileID, name string, partitions int, replicationFactor int, configs map[string]string) error {
	return a.manager.CreateTopic(a.ctx, profileID, name, int32(partitions), int16(replicationFactor), configs)
}

func (a *App) DeleteTopic(profileID, topic string) error {
	return a.manager.DeleteTopic(a.ctx, profileID, topic)
}

func (a *App) UpdateTopicPartitions(profileID, topic string, partitions int) error {
	return a.manager.UpdateTopicPartitions(a.ctx, profileID, topic, partitions)
}

func (a *App) AlterTopicConfigs(profileID, topic string, configs map[string]string, deletes []string) error {
	return a.manager.AlterTopicConfigs(a.ctx, profileID, topic, configs, deletes)
}

func (a *App) ReassignPartitions(profileID, topic string, changes []kafka.PartitionReassignment) error {
	return a.manager.AlterPartitionAssignments(a.ctx, profileID, topic, changes)
}

func (a *App) ListPartitionReassignments(profileID, topic string) ([]kafka.ReassignmentProgress, error) {
	return a.manager.ListPartitionReassignments(a.ctx, profileID, topic)
}

// ElectPreferredLeader runs a preferred-leader election for the given
// partitions (all partitions of the topic when the list is empty), making each
// partition's preferred replica (replica[0]) the live leader.
func (a *App) ElectPreferredLeader(profileID, topic string, partitions []int32) ([]kafka.LeaderElectionResult, error) {
	return a.manager.ElectPreferredLeaders(a.ctx, profileID, topic, partitions)
}

// --- Consumer-group admin -----------------------------------------------

func (a *App) DeleteGroup(profileID, group string) error {
	return a.manager.DeleteGroup(a.ctx, profileID, group)
}

func (a *App) ResetGroupOffsetsForTopic(
	profileID, group, topic, mode string,
	timestampMs int64,
	explicit []kafka.ExplicitOffset,
) error {
	return a.manager.ResetGroupOffsetsForTopic(a.ctx, profileID, group, topic, mode, timestampMs, explicit)
}

// --- Consume / Produce --------------------------------------------------

func (a *App) Consume(profileID string, opts kafka.ConsumeOptions) ([]kafka.Message, error) {
	ctx, release := a.claimConsume(profileID)
	defer release()
	return a.manager.Consume(ctx, profileID, opts)
}

// ConsumeRange fetches one page of records whose timestamps fall in
// [StartMs, EndMs]. The returned page includes a Cursor; pass it back as
// opts.Cursor on the next call to retrieve the following page. Uses the
// same cancel slot as Consume so CancelConsume() aborts an in-flight page.
func (a *App) ConsumeRange(profileID string, opts kafka.ConsumeRangeOptions) (kafka.ConsumeRangePage, error) {
	ctx, release := a.claimConsume(profileID)
	defer release()
	return a.manager.ConsumeRange(ctx, profileID, opts)
}

// SearchConsume scans a topic for records matching a search until
// opts.MaxMessages matches are found (or the range / timeout runs out).
// Progress streams via "consume.search.progress:<profileID>" (payload:
// kafka.SearchProgress). Shares the Consume cancel slot, so CancelConsume()
// stops it and the matches found so far are returned.
func (a *App) SearchConsume(profileID string, opts kafka.SearchOptions) (kafka.SearchResult, error) {
	ctx, release := a.claimConsume(profileID)
	defer release()
	return a.manager.SearchConsume(ctx, profileID, opts, func(p kafka.SearchProgress) {
		wailsruntime.EventsEmit(a.ctx, "consume.search.progress:"+profileID, p)
	})
}

// CancelConsume cancels an in-flight Consume() for the given profile. Returns
// whatever has been collected so far via the original Consume call (the
// manager honours ctx cancellation by returning partial results). The same
// cancel slot is shared with StartTailConsume so this also stops a tail.
func (a *App) CancelConsume(profileID string) {
	a.consumeMu.Lock()
	slot := a.consumeCancel[profileID]
	a.consumeMu.Unlock()
	if slot != nil {
		slot.cancel()
	}
}

// StartTailConsume kicks off a continuous "tail -f" consume against `topic`
// for the given profile. Records are streamed to the frontend via the
// event "consume.tail.batch:<profileID>" (payload: []kafka.Message).
// On natural termination or cancel, "consume.tail.stopped:<profileID>" fires
// (payload: optional error string, empty on clean stop).
//
// CancelConsume(profileID) stops the tail.
func (a *App) StartTailConsume(profileID, topic string) error {
	if topic == "" {
		return errors.New("topic is required")
	}
	ctx, release := a.claimConsume(profileID)

	go func() {
		err := a.manager.TailConsume(ctx, profileID, topic, func(batch []kafka.Message) {
			wailsruntime.EventsEmit(a.ctx, "consume.tail.batch:"+profileID, batch)
		})
		// A tail replaced by a newer call stays quiet: the page is already
		// showing its successor, and a "stopped" here would reset the UI out
		// from under it.
		if !release() {
			return
		}
		errMsg := ""
		if err != nil && !errors.Is(err, context.Canceled) {
			errMsg = err.Error()
		}
		wailsruntime.EventsEmit(a.ctx, "consume.tail.stopped:"+profileID, errMsg)
	}()
	return nil
}

func (a *App) Produce(profileID string, req kafka.ProduceRequest) (kafka.ProduceResult, error) {
	return a.manager.Produce(a.ctx, profileID, req)
}

// --- Loop produce -------------------------------------------------------

func (a *App) StartLoopProduce(profileID string, opts kafka.LoopProduceOptions) error {
	return a.manager.StartLoopProduce(a.ctx, profileID, opts)
}

func (a *App) StopLoopProduce(profileID string) {
	a.manager.StopLoopProduce(profileID)
}

func (a *App) GetLoopProduceStatus(profileID string) kafka.LoopProduceStatus {
	return a.manager.GetLoopProduceStatus(profileID)
}

// --- Special publish (liz canned ops) -----------------------------------

// PublishMonitorTogglePair replicates the Admin Console's device-monitoring
// ON/OFF toggle for one chunk of device ids: it produces the
// DEVICE_UPDATED_NOTIFICATION + SPECIFY_RULE_UPDATED_NOTIFICATION pair to the
// target topic and returns the exact JSON that was sent plus ack coordinates.
func (a *App) PublishMonitorTogglePair(profileID string, req kafka.MonitorTogglePairRequest) (kafka.MonitorTogglePairResult, error) {
	return a.manager.PublishMonitorTogglePair(a.ctx, profileID, req)
}

// PreviewMonitorTogglePair builds the same pair WITHOUT producing it, so the UI
// can show exactly what the next send will look like. uuid/time are regenerated
// at actual send time.
func (a *App) PreviewMonitorTogglePair(req kafka.MonitorTogglePairRequest) (kafka.MonitorTogglePairResult, error) {
	return a.manager.PreviewMonitorTogglePair(req)
}

// --- Auto-update --------------------------------------------------------

// GetCurrentVersion returns the build-time version (or "dev" for local builds).
func (a *App) GetCurrentVersion() string {
	if a.updater == nil {
		return a.version
	}
	return a.updater.CurrentVersion()
}

// CheckForUpdate queries GitHub Releases for a newer build.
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
// opening the release page in the browser and returns the reason. On
// platforms without in-app install (Linux) it just opens the release page.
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
	url := "https://github.com/Leejinik/kafka-client/releases/latest"
	if info.LatestVersion != "" {
		url = fmt.Sprintf("https://github.com/Leejinik/kafka-client/releases/tag/%s", info.LatestVersion)
	}
	wailsruntime.BrowserOpenURL(a.ctx, url)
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
			wailsruntime.EventsEmit(a.ctx, "update:cancelled")
			return
		}
		wailsruntime.Quit(a.ctx)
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

// GetPendingReleaseNotes returns release notes stashed by the previous
// version right before it triggered the update, iff they belong to the
// current binary version. Returns nil when there's nothing to show. Used to
// pop release notes exactly once after an auto-update.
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
