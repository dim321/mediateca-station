package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"mediateca-station/internal/air"
	"mediateca-station/internal/buildinfo"
	"mediateca-station/internal/cache"
	"mediateca-station/internal/commands"
	"mediateca-station/internal/config"
	"mediateca-station/internal/fsutil"
	"mediateca-station/internal/health"
	"mediateca-station/internal/hours"
	"mediateca-station/internal/httpmedia"
	"mediateca-station/internal/hub"
	"mediateca-station/internal/leases"
	"mediateca-station/internal/player"
	"mediateca-station/internal/report"
	"mediateca-station/internal/schedule"
	"mediateca-station/internal/tv"
	"mediateca-station/internal/voxel"
)

type Hub interface {
	FetchConfig(ctx context.Context) (hub.Config, error)
	FetchPackage(ctx context.Context, ifNoneMatch string) (hub.Package, bool, error)
	PostPlayEvent(ctx context.Context, screenID, mediaID int, startedAt time.Time) (int, string, error)
	PostTelemetry(ctx context.Context, tel hub.Telemetry) error
	FetchCommands(ctx context.Context, ifNoneMatch string) (hub.CommandsResponse, error)
	PostCommandResults(ctx context.Context, results []hub.CommandResult) error
	UploadArtifact(ctx context.Context, uploadURL string, r io.Reader, contentType string) error
}

const packageSourceV3 = "v3"

type commandRunner interface {
	Run(ctx context.Context, cmd hub.Command) hub.CommandResult
}

type Player interface {
	Start(ctx context.Context, serial, mediaURL, mime string) error
	Stop(ctx context.Context, serial string) error
}

type Air interface {
	Start(ctx context.Context, req air.StartReq) error
	Stop(ctx context.Context, serial string, screenID int) error
}

type Agent struct {
	cfg                config.File
	hub                Hub
	player             Player
	air                Air
	voxel              *voxel.Manager
	cache              *cache.Cache
	queue              *report.Queue
	log                *slog.Logger
	now                func() time.Time
	commandPollDelayFn func() time.Duration
	http               *http.Server
	hubCfg             *hub.Config
	hubRaw             []byte
	pkg                *hub.Package
	etag               string
	v3Accepted         bool
	pending            *hub.Package
	pendingETag        string
	onScreen           map[int]schedule.Key
	onScreenMu         sync.RWMutex
	lastStart          map[int]time.Time
	lastStartMu        sync.RWMutex
	logged             map[string]struct{}
	reportPaused       bool
	telemetryInterval  time.Duration
	healthWatcher      *health.Watcher
	cmdExec            commandRunner
	leaseFile          leases.File
	startedAt          time.Time
	// ensureDiscoveredTV installs Voxel APK on a TV found by fetch_screens (ip without :port).
	// Nil uses adb against ip:5555. Failures are logged; they do not fail discovery.
	ensureDiscoveredTV func(ctx context.Context, ip, apk string) error
	// probeDeviceKind returns "tv" / "mediabox" for a DHCP client, or "" to drop it.
	// Nil probes adb at ip:5555 once during fetch_screens (not on telemetry ticks).
	probeDeviceKind func(ctx context.Context, ip string) (string, error)
	// pinStaticDHCP records an Android TV in the dnsmasq hosts file.
	// Nil writes /etc/dnsmasq.static. Failures are logged and do not fail discovery.
	pinStaticDHCP func(mac, ip string) error
	// detectedDeviceKind caches MAC → kind from the last successful fetch_screens probe.
	detectedDeviceKind map[string]string
	detectedKindMu     sync.RWMutex
	playerVersionMu    sync.Mutex
	playerVersionSeen  map[int]string
	// Test seams for screenTelemetry (nil = production defaults).
	wakefulnessFn func(ctx context.Context, serial string) (string, error)
	reachableFn   func(ctx context.Context, serial string) bool
	tvStatusFn    func(ctx context.Context, serial string) (tv.Status, error)
	// setOrientationFn applies Hub screens[].orientation via ADB (nil = tv.Device).
	setOrientationFn func(ctx context.Context, serial, orientation string) error

	stateMu      sync.RWMutex
	promoteMu    sync.RWMutex
	doneMu       sync.Mutex
	doneCmdOrder []string
	doneCmdSet   map[string]struct{}

	cacheMu      sync.Mutex
	cacheRunning bool
	cacheAgain   bool
	cacheWG      sync.WaitGroup
	cacheNotify  chan struct{}
	pollNotify   chan struct{}
	drainNotify  chan struct{}
	pollWG       sync.WaitGroup
	drainWG      sync.WaitGroup
	drainMu      sync.Mutex
	syncMu       sync.Mutex
	hubRawMu     sync.Mutex
	cmdRunMu     sync.Mutex
	runningCmds  map[string]struct{}

	cacheCtx      context.Context
	cacheCancel   context.CancelFunc
	workerCtx     context.Context
	workerCancel  context.CancelFunc
	screenMu      sync.Mutex
	screenWorkers map[int]*screenWorker
	screenWG      sync.WaitGroup
}

type screenJob struct {
	cmd      schedule.Command
	startCtx context.Context
}

type screenWorker struct {
	serial      string
	mu          sync.Mutex
	pending     []screenJob
	running     bool
	inFlight    schedule.Key
	inFlightOn  bool
	startCancel context.CancelFunc
}

const maxDoneCommands = 100

func Run(ctx context.Context, cfg config.File) error {
	a, err := newAgent(cfg, hub.New(cfg.HubBaseURL, cfg.AgentToken), player.New(), slog.Default())
	if err != nil {
		return err
	}
	if !cfg.VoxelPath() && cfg.HTTPListen != "" {
		ln, err := net.Listen("tcp", cfg.HTTPListen)
		if err != nil {
			return err
		}
		a.http = &http.Server{Handler: httpmedia.Handler(cfg.HTTPSecret, a.cache.Open)}
		go func() {
			err := a.http.Serve(ln)
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				a.log.Error("media http", "err", err.Error())
			}
		}()
		defer func() {
			if err := a.http.Shutdown(context.Background()); err != nil {
				a.log.Error("media http shutdown", "err", err.Error())
			}
		}()
	}
	a.ensureBroadcasts(ctx)
	a.applyScreenOrientations(ctx)
	if a.air != nil {
		go a.runHealthWatcher(ctx)
	}
	return a.loop(ctx)
}

func newAgent(cfg config.File, h Hub, p Player, log *slog.Logger) (*Agent, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	media := filepath.Join(cfg.DataDir, "media")
	if err := os.MkdirAll(media, 0o700); err != nil {
		return nil, err
	}
	q, err := report.Open(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	workerCtx, workerCancel := context.WithCancel(context.Background())
	cacheCtx, cacheCancel := context.WithCancel(context.Background())
	a := &Agent{
		cfg:           cfg,
		hub:           h,
		player:        p,
		cache:         cache.New(media),
		queue:         q,
		log:           log,
		now:           func() time.Time { return time.Now().UTC() },
		onScreen:      map[int]schedule.Key{},
		lastStart:     map[int]time.Time{},
		logged:        map[string]struct{}{},
		startedAt:     time.Now().UTC(),
		cacheNotify:   make(chan struct{}, 1),
		pollNotify:    make(chan struct{}, 1),
		drainNotify:   make(chan struct{}, 1),
		workerCtx:     workerCtx,
		workerCancel:  workerCancel,
		cacheCtx:      cacheCtx,
		cacheCancel:   cacheCancel,
		screenWorkers: map[int]*screenWorker{},
		runningCmds:   map[string]struct{}{},
	}
	_, _, a.telemetryInterval = health.TVMonitorSettings(nil)
	if cfg.VoxelPath() {
		if err := os.MkdirAll(cfg.FifoDir, 0o700); err != nil {
			return nil, err
		}
		vm := &voxel.Manager{
			Bin:            cfg.BroadcastBin,
			FifoDir:        cfg.FifoDir,
			DataDir:        cfg.DataDir,
			Bind:           cfg.BroadcastBind,
			Builtin:        cfg.UseBuiltinStreamer(),
			StreamBufferMs: cfg.StreamBufferMs,
		}
		a.voxel = vm
		ctrl := &air.Controller{
			Pace:        cfg.FeederPace,
			ChunkSize:   cfg.ChunkSize,
			AirBufferMs: cfg.AirBufferMs,
			Log:         log,
			NewTV: func(serial string) air.TV {
				return tv.ScreenPlayer{
					Agent: tv.NewAgent(serial),
					Dev: &tv.Device{
						Serial:      serial,
						Orientation: a.orientationForSerial(serial),
						Runner:      tv.ExecRunner{},
					},
					Log: log,
				}
			},
			MediaPath: a.cache.Path,
			StreamURL: func(screenID int) string {
				u, ok := a.streamURL(screenID)
				if !ok {
					return ""
				}
				return u
			},
			OpenWriter: func(port int) (io.WriteCloser, error) {
				if err := vm.Ensure(context.Background(), port); err != nil {
					return nil, err
				}
				return vm.OpenFifo(port)
			},
		}
		a.air = ctrl
	}
	a.loadDisk()
	a.leaseFile = leases.File{
		Path: leases.DefaultPath,
		Now:  func() time.Time { return a.now() },
	}
	return a, nil
}

func (a *Agent) screens() []config.Screen {
	if len(a.cfg.Screens) > 0 {
		return a.cfg.Screens
	}
	hubCfg := a.currentHubConfig()
	if hubCfg == nil {
		return nil
	}
	seen := map[int]struct{}{}
	var out []config.Screen
	for _, hs := range hubCfg.Screens {
		if _, dup := seen[hs.ID]; dup {
			continue
		}
		if !hubScreenWired(hs) {
			continue
		}
		seen[hs.ID] = struct{}{}
		out = append(out, config.Screen{
			ScreenID:   hs.ID,
			ADBSerial:  hs.ADBSerial,
			MAC:        hs.MAC,
			StreamPort: hs.StreamPort,
			DeviceKind: hs.DeviceKind,
		})
	}
	return out
}

func hubScreenWired(hs hub.Screen) bool {
	if hs.StreamPort <= 0 {
		return false
	}
	s := hs.ADBSerial
	i := strings.IndexByte(s, ':')
	return i > 0 && i < len(s)-1
}

func (a *Agent) screenByID(id int) (config.Screen, bool) {
	for _, s := range a.screens() {
		if s.ScreenID == id {
			return s, true
		}
	}
	return config.Screen{}, false
}

func (a *Agent) streamURL(screenID int) (string, bool) {
	s, ok := a.screenByID(screenID)
	if !ok || s.StreamPort == 0 || a.cfg.BroadcastBind == "" {
		return "", false
	}
	return fmt.Sprintf("http://%s:%d/", a.cfg.BroadcastBind, s.StreamPort), true
}

func (a *Agent) ensureBroadcasts(ctx context.Context) {
	if a.voxel == nil {
		return
	}
	seen := map[int]struct{}{}
	for _, screen := range a.screens() {
		if screen.StreamPort <= 0 {
			continue
		}
		if _, ok := seen[screen.StreamPort]; ok {
			continue
		}
		seen[screen.StreamPort] = struct{}{}
		if err := a.voxel.Ensure(ctx, screen.StreamPort); err != nil {
			a.log.Error("broadcast ensure", "screen_id", screen.ScreenID, "port", screen.StreamPort, "err", err.Error())
		}
	}
}

func (a *Agent) loop(ctx context.Context) error {
	schedule := time.NewTimer(time.Until(a.wake(a.now())))
	defer schedule.Stop()

	// Command poll stays off the tick select so a slow Hub call cannot
	// push covering past late_threshold. Config, package, telemetry, and
	// play-event POST wait for hub commands (or one-shot cold start).
	a.pollWG.Add(1)
	go func() {
		defer a.pollWG.Done()
		a.pollLoop(ctx)
	}()

	// Voxel Ensure stays local on the previous telemetry-scale interval.
	// Health of the broadcaster must not wait for a hub command or POST.
	a.pollWG.Add(1)
	go func() {
		defer a.pollWG.Done()
		a.ensureLoop(ctx)
	}()

	// drainLoop stays as a local waiter. Play events stay on disk until
	// flush_play_events; notifyDrain must not POST on its own.
	a.drainWG.Add(1)
	go func() {
		defer a.drainWG.Done()
		a.drainLoop(ctx)
	}()

	// Start missing-media downloads for a disk-loaded package immediately,
	// even if the first FetchPackage is slow or fails. Downloads run off
	// the playback loop so tick can keep starting and stopping the current
	// playlist while files arrive (#22).
	if a.currentPackage() != nil || a.currentPending() != nil {
		a.kickCache(ctx)
	}

	a.tick(ctx)
	a.notifyDrain()
	resetScheduleTimer(schedule, a.wake(a.now()))

	for {
		select {
		case <-ctx.Done():
			a.pollWG.Wait()
			a.drainWG.Wait()
			a.stopCache()
			a.cacheWG.Wait()
			a.stopWorkers()
			return nil
		case <-a.pollNotify:
			a.tick(ctx)
			a.notifyDrain()
			resetScheduleTimer(schedule, a.wake(a.now()))
		case <-schedule.C:
			a.tick(ctx)
			a.notifyDrain()
			resetScheduleTimer(schedule, a.wake(a.now()))
		case <-a.cacheNotify:
			a.tick(ctx)
			a.notifyDrain()
			resetScheduleTimer(schedule, a.wake(a.now()))
		}
	}
}

func (a *Agent) drainLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.drainNotify:
		}
	}
}

func (a *Agent) notifyDrain() {
	if a.drainNotify == nil {
		return
	}
	select {
	case a.drainNotify <- struct{}{}:
	default:
	}
}

func commandPollDelay() time.Duration {
	jitter := time.Duration(rand.IntN(31)-15) * time.Second
	return 60*time.Second + jitter
}

func (a *Agent) nextCommandPollDelay() time.Duration {
	if a.commandPollDelayFn != nil {
		return a.commandPollDelayFn()
	}
	return commandPollDelay()
}

func (a *Agent) pollLoop(ctx context.Context) {
	a.coldStartIfNeeded(ctx)
	if !a.isReportPaused() {
		a.pollCommands(ctx)
	}
	a.notifyPoll()
	for {
		timer := time.NewTimer(a.nextCommandPollDelay())
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			// 401 pauses reporting, but the timer still GETs /commands so a
			// later success can clear the pause the way the old poll did.
			a.pollCommands(ctx)
			a.maybeRetryMissingCache(ctx)
			a.notifyPoll()
		}
	}
}

func (a *Agent) ensureLoop(ctx context.Context) {
	interval := a.effectiveTelemetryInterval()
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if next := a.effectiveTelemetryInterval(); next != interval {
				tick.Stop()
				interval = next
				tick = time.NewTicker(interval)
			}
			a.ensureBroadcasts(ctx)
		}
	}
}

func (a *Agent) effectiveTelemetryInterval() time.Duration {
	a.stateMu.RLock()
	interval := a.telemetryInterval
	a.stateMu.RUnlock()
	if interval > 0 {
		return interval
	}
	_, _, d := health.TVMonitorSettings(nil)
	return d
}

func (a *Agent) coldStartIfNeeded(ctx context.Context) {
	if a.currentPackage() != nil || a.currentPending() != nil {
		return
	}
	a.syncPackage(ctx)
}

func (a *Agent) syncPackage(ctx context.Context) {
	a.poll(ctx)
}

func stationCommandOK(id string, finished time.Time) hub.CommandResult {
	return hub.CommandResult{CommandID: id, OK: true, FinishedAt: finished.UTC()}
}

func stationCommandFail(id, msg string, finished time.Time) hub.CommandResult {
	if msg == "" {
		msg = "command failed"
	}
	return hub.CommandResult{CommandID: id, OK: false, Error: &msg, FinishedAt: finished.UTC()}
}

func (a *Agent) maybeRetryMissingCache(ctx context.Context) {
	cfg := a.currentHubConfig()
	if cfg == nil {
		return
	}
	now := a.now()
	if _, err := hours.LoadLocation(cfg.TimeZone); err != nil {
		a.logBadTimeZone(cfg.TimeZone, err)
	}
	open := hours.OpenAt(cfg.TimeZone, cfg.OperatingHours, now)
	night := hours.NightStarted(cfg.TimeZone, cfg.OperatingHours, now)
	if !open && !night {
		return
	}
	if a.packageHasMissingMedia() || a.pendingReadyToPromote() {
		a.kickCache(ctx)
	}
}

func (a *Agent) pendingReadyToPromote() bool {
	pending := a.currentPending()
	return pending != nil && a.packageMediaReady(*pending)
}

func (a *Agent) nightNow() bool {
	cfg := a.currentHubConfig()
	if cfg == nil {
		return false
	}
	if _, err := hours.LoadLocation(cfg.TimeZone); err != nil {
		a.logBadTimeZone(cfg.TimeZone, err)
	}
	return hours.NightStarted(cfg.TimeZone, cfg.OperatingHours, a.now())
}

func (a *Agent) cacheLocation(tz string) *time.Location {
	loc, err := hours.LoadLocation(tz)
	if err != nil {
		a.logBadTimeZone(tz, err)
		return nil
	}
	return loc
}

func (a *Agent) logBadTimeZone(tz string, err error) {
	if a.log == nil {
		return
	}
	a.logOnce("tz:"+tz, func() {
		a.log.Error("time zone", "time_zone", tz, "err", err.Error())
	})
}

func (a *Agent) cacheToday() string {
	tz := ""
	if cfg := a.currentHubConfig(); cfg != nil {
		tz = cfg.TimeZone
	}
	loc := a.cacheLocation(tz)
	if loc == nil {
		return ""
	}
	return a.now().In(loc).Format("2006-01-02")
}

func (a *Agent) cacheDownloadItems(pkg *hub.Package) []cache.Item {
	return mediaItemsForCache(pkg, a.cacheToday(), a.nightNow())
}

func (a *Agent) packageHasMissingMedia() bool {
	if a.cache == nil {
		return false
	}
	for _, pkg := range []*hub.Package{a.currentPackage(), a.currentPending()} {
		if pkg == nil {
			continue
		}
		for _, item := range a.cacheDownloadItems(pkg) {
			if !a.cache.Available(item.ID, item.URL) {
				return true
			}
		}
	}
	return false
}

func (a *Agent) notifyPoll() {
	if a.pollNotify == nil {
		return
	}
	select {
	case a.pollNotify <- struct{}{}:
	default:
	}
}

func resetScheduleTimer(t *time.Timer, wakeAt time.Time) {
	next := time.Until(wakeAt)
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(next)
}

func (a *Agent) currentPackage() *hub.Package {
	a.stateMu.RLock()
	pkg := a.pkg
	a.stateMu.RUnlock()
	return pkg
}

func (a *Agent) currentETag() string {
	a.stateMu.RLock()
	etag := a.etag
	a.stateMu.RUnlock()
	return etag
}

func (a *Agent) currentPending() *hub.Package {
	a.stateMu.RLock()
	pkg := a.pending
	a.stateMu.RUnlock()
	return pkg
}

func (a *Agent) fetchETag() string {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	if !a.v3Accepted {
		return ""
	}
	if a.pendingETag != "" {
		return a.pendingETag
	}
	return a.etag
}

func (a *Agent) currentHubConfig() *hub.Config {
	a.stateMu.RLock()
	cfg := a.hubCfg
	a.stateMu.RUnlock()
	return cfg
}

func (a *Agent) isReportPaused() bool {
	a.stateMu.RLock()
	paused := a.reportPaused
	a.stateMu.RUnlock()
	return paused
}

func (a *Agent) setReportPaused(paused bool) {
	a.stateMu.Lock()
	a.reportPaused = paused
	a.stateMu.Unlock()
}

func (a *Agent) poll(ctx context.Context) {
	_, _ = a.syncHubPackage(ctx, true)
}

// syncHubPackage fetches config then package. packageOK is true when the
// package was accepted or the hub returned 304 after a v3 package was
// already accepted. configStored is true only when FetchConfig and
// storeConfig both succeeded. When requireConfig is set (sync_package and
// cold start), a config fetch or store failure skips package accept so
// the previous package stays.
func (a *Agent) syncHubPackage(ctx context.Context, requireConfig bool) (configStored bool, packageOK bool) {
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	cfg, err := a.hub.FetchConfig(ctx)
	if errors.Is(err, hub.ErrUnauthorized) {
		a.pauseToken()
		return false, false
	}
	var cfgOK *hub.Config
	if err != nil {
		a.log.Error("hub config", "err", err.Error())
		if requireConfig {
			return false, false
		}
	} else {
		cfgOK = &cfg
	}
	if requireConfig && cfgOK != nil {
		if storeErr := a.storeConfig(*cfgOK); storeErr != nil {
			a.log.Error("store config", "err", storeErr.Error())
			return false, false
		}
		configStored = true
	}
	pkg, notMod, err := a.hub.FetchPackage(ctx, a.fetchETag())
	if errors.Is(err, hub.ErrUnauthorized) {
		a.pauseToken()
		return false, false
	}
	if err != nil {
		a.log.Error("hub package", "err", err.Error())
		if cfgOK != nil && !configStored {
			if storeErr := a.storeConfig(*cfgOK); storeErr == nil {
				configStored = true
			} else {
				a.log.Error("store config", "err", storeErr.Error())
			}
		}
		// Do not starve play-event drain notify or missing cache
		// downloads for an already loaded package when FetchPackage fails.
		a.afterPoll(ctx)
		if a.currentPackage() != nil || a.currentPending() != nil {
			a.kickCache(ctx)
		}
		return configStored, false
	}
	if cfgOK != nil && !configStored {
		if storeErr := a.storeConfig(*cfgOK); storeErr == nil {
			configStored = true
		} else {
			a.log.Error("store config", "err", storeErr.Error())
			if requireConfig {
				return false, false
			}
		}
	}
	if requireConfig && !configStored {
		return false, false
	}
	if notMod {
		if !a.hasV3Source() {
			a.log.Error("hub package", "err", "v3 304 before first accepted package")
			a.afterPoll(ctx)
			if a.currentPackage() != nil || a.currentPending() != nil {
				a.kickCache(ctx)
			}
			return configStored, false
		}
		a.setReportPaused(false)
		a.log.Info("poll", "result", "not_modified")
		// Package body unchanged, but a prior download may have failed
		// (timeout, 5xx, truncated .partial). Ready items no-op inside
		// Reconcile; missing ones must be retried or the miss stays sticky
		// across every 304 until the etag finally moves.
		if a.currentPackage() != nil || a.currentPending() != nil {
			a.kickCache(ctx)
		}
		a.afterPoll(ctx)
		return configStored, true
	}
	if err := a.acceptPackage(pkg); err != nil {
		a.log.Error("store package", "err", err.Error())
		a.afterPoll(ctx)
		return configStored, false
	}
	a.setReportPaused(false)
	a.kickCache(ctx)
	a.afterPoll(ctx)
	return configStored, true
}

func (a *Agent) acceptPackage(pkg hub.Package) error {
	if !packageJoinOK(pkg) {
		return fmt.Errorf("package join incomplete")
	}
	if a.packageMediaReady(pkg) {
		if err := a.promotePackage(pkg); err != nil {
			return err
		}
		if err := a.markV3Source(); err != nil {
			return err
		}
		a.log.Info("poll", "result", "package")
		return nil
	}
	if err := a.storePending(pkg); err != nil {
		return err
	}
	if err := a.markV3Source(); err != nil {
		return err
	}
	a.log.Info("poll", "result", "package_pending")
	return nil
}

func packageJoinOK(pkg hub.Package) bool {
	for _, entry := range pkg.Entries {
		if !entry.Media.Complete() {
			return false
		}
	}
	return true
}

func (a *Agent) hasV3Source() bool {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return a.v3Accepted
}

func (a *Agent) markV3Source() error {
	if err := fsutil.WriteAtomic(filepath.Join(a.cfg.DataDir, "package.source"), []byte(packageSourceV3+"\n")); err != nil {
		return err
	}
	a.stateMu.Lock()
	a.v3Accepted = true
	a.stateMu.Unlock()
	return nil
}

func (a *Agent) cacheContext() context.Context {
	if a.cacheCtx != nil {
		return a.cacheCtx
	}
	return context.Background()
}

func (a *Agent) stopCache() {
	if a.cacheCancel != nil {
		a.cacheCancel()
	}
}

func (a *Agent) kickCache(context.Context) {
	if a.cache == nil {
		return
	}
	ctx := a.cacheContext()
	if ctx.Err() != nil {
		return
	}
	a.cacheMu.Lock()
	if a.cacheRunning {
		a.cacheAgain = true
		a.cacheMu.Unlock()
		return
	}
	a.cacheRunning = true
	a.cacheWG.Add(1)
	a.cacheMu.Unlock()
	go a.runCacheLoop(ctx)
}

func (a *Agent) runCacheLoop(ctx context.Context) {
	defer a.cacheWG.Done()
	for {
		a.runCachePass(ctx)
		a.cacheMu.Lock()
		if !a.cacheAgain || ctx.Err() != nil {
			a.cacheRunning = false
			a.cacheAgain = false
			a.cacheMu.Unlock()
			return
		}
		a.cacheAgain = false
		a.cacheMu.Unlock()
	}
}

func (a *Agent) waitCacheIdle() {
	a.cacheWG.Wait()
}

func (a *Agent) runCachePass(ctx context.Context) {
	if a.cache == nil {
		return
	}
	current := a.currentPackage()
	pending := a.currentPending()
	if current == nil && pending == nil {
		return
	}
	night := a.nightNow()
	today := a.cacheToday()
	keep := map[int]struct{}{}
	var todayItems, laterItems []cache.Item
	if current != nil {
		for _, item := range mediaItemsOf(current) {
			keep[item.ID] = struct{}{}
		}
		todayItems = append(todayItems, mediaItemsForCache(current, today, false)...)
		if night {
			laterItems = append(laterItems, laterHorizonItems(current, today)...)
		}
	}
	if pending != nil {
		for _, item := range mediaItemsOf(pending) {
			keep[item.ID] = struct{}{}
		}
		todayItems = append(todayItems, mediaItemsForCache(pending, today, false)...)
		if night {
			laterItems = append(laterItems, laterHorizonItems(pending, today)...)
		}
	}
	items := uniqueItems(append(todayItems, laterItems...))
	laterKeys := laterOnlyKeys(todayItems, laterItems)
	allow := func(item cache.Item) bool {
		if _, later := laterKeys[itemKey(item)]; !later {
			return true
		}
		return a.nightNow()
	}
	if err := a.cache.ReconcileKeepIf(ctx, a.cfg.HubBaseURL, items, keep, allow); err != nil {
		a.log.Error("cache", "err", err.Error())
	}
	pending = a.currentPending()
	if pending != nil && a.packageMediaReady(*pending) {
		if err := a.promotePackage(*pending); err != nil {
			a.log.Error("promote package", "err", err.Error())
			return
		}
		a.log.Info("poll", "result", "package")
		a.notifyCache()
		return
	}
	a.commitLiveStaged()
}

func (a *Agent) commitLiveStaged() {
	if a.cache == nil {
		return
	}
	a.promoteMu.Lock()
	defer a.promoteMu.Unlock()
	current := a.currentPackage()
	if current == nil {
		return
	}
	if err := a.cache.CommitStaged(mediaItemsOf(current)); err != nil {
		a.log.Error("commit staged", "err", err.Error())
	}
}

func (a *Agent) notifyCache() {
	if a.cacheNotify == nil {
		return
	}
	select {
	case a.cacheNotify <- struct{}{}:
	default:
	}
}

func (a *Agent) afterPoll(context.Context) {
	a.notifyDrain()
}

func (a *Agent) pollCommands(ctx context.Context) {
	resp, err := a.hub.FetchCommands(ctx, "")
	if errors.Is(err, hub.ErrUnauthorized) {
		a.pauseToken()
		return
	}
	if err != nil {
		a.log.Error("hub commands", "err", err.Error())
		return
	}
	// A successful command poll is the quiet-loop equivalent of the old
	// config/package 200/304: it proves the token works again. Telemetry,
	// package, config, and play-event posts still wait for hub commands.
	a.setReportPaused(false)
	if len(resp.Commands) == 0 {
		return
	}
	commands := a.takeNewCommands(resp.Commands)
	if len(commands) == 0 {
		return
	}
	go func() {
		defer a.releaseCommands(commands)
		a.runCommands(context.WithoutCancel(ctx), commands)
	}()
}

func (a *Agent) takeNewCommands(cmds []hub.Command) []hub.Command {
	a.cmdRunMu.Lock()
	defer a.cmdRunMu.Unlock()
	if a.runningCmds == nil {
		a.runningCmds = map[string]struct{}{}
	}
	out := make([]hub.Command, 0, len(cmds))
	for _, cmd := range cmds {
		if cmd.ID != "" {
			if _, running := a.runningCmds[cmd.ID]; running {
				continue
			}
			a.runningCmds[cmd.ID] = struct{}{}
		}
		out = append(out, cmd)
	}
	return out
}

func (a *Agent) releaseCommands(cmds []hub.Command) {
	a.cmdRunMu.Lock()
	defer a.cmdRunMu.Unlock()
	for _, cmd := range cmds {
		delete(a.runningCmds, cmd.ID)
	}
}

func (a *Agent) runCommands(ctx context.Context, cmds []hub.Command) {
	exec := a.commandExecutor()
	results := make([]hub.CommandResult, 0, len(cmds))
	for _, cmd := range cmds {
		if a.commandAlreadyDone(cmd.ID) {
			msg := "already_done"
			results = append(results, hub.CommandResult{
				CommandID:  cmd.ID,
				OK:         true,
				Error:      &msg,
				FinishedAt: time.Now().UTC(),
			})
			continue
		}
		switch cmd.Type {
		case "fetch_screens":
			res := commands.FetchScreens(cmd, a.leaseFile.Active, a.now())
			if res.OK && res.Result != nil {
				res.Result.Screens = a.keepAndroidTVs(ctx, res.Result.Screens)
				a.pinAndroidTVStatic(res.Result.Screens)
				a.ensureVoxelOnScreens(ctx, res.Result.Screens)
			}
			results = append(results, res)
			continue
		case "report_telemetry":
			results = append(results, a.runReportTelemetry(ctx, cmd))
			continue
		case "sync_package":
			results = append(results, a.runSyncPackage(ctx, cmd))
			continue
		case "flush_play_events":
			results = append(results, a.runFlushPlayEvents(ctx, cmd))
			continue
		}
		results = append(results, exec.Run(ctx, cmd))
	}
	if err := a.hub.PostCommandResults(ctx, results); errors.Is(err, hub.ErrUnauthorized) {
		a.pauseToken()
		return
	} else if err != nil {
		var status *hub.HTTPStatusError
		if errors.As(err, &status) && status.Status == http.StatusUnprocessableEntity {
			a.log.Error("hub command_results rejected", "status", status.Status, "command_ids", commandIDs(results))
			return
		}
		a.log.Error("hub command_results", "err", err.Error(), "command_ids", commandIDs(results))
		return
	}
	for _, res := range results {
		if res.OK && (res.Error == nil || *res.Error != "already_done") {
			a.markCommandDone(res.CommandID)
		}
	}
}

func commandIDs(results []hub.CommandResult) []string {
	ids := make([]string, len(results))
	for i, res := range results {
		ids[i] = res.CommandID
	}
	return ids
}

func (a *Agent) keepAndroidTVs(ctx context.Context, screens []hub.ScreenEndpoint) []hub.ScreenEndpoint {
	probe := a.probeDeviceKind
	if probe == nil {
		probe = defaultProbeDeviceKind
	}
	kept := make([]hub.ScreenEndpoint, 0, len(screens))
	detected := map[string]string{}
	for _, screen := range screens {
		if screen.IPAddress == "" {
			continue
		}
		kind, err := probe(ctx, screen.IPAddress)
		if err != nil || kind == "" {
			if err != nil {
				a.log.Info("fetch_screens skip non-android-tv", "ip", screen.IPAddress, "mac", screen.MACAddress, "err", err.Error())
			} else {
				a.log.Info("fetch_screens skip non-android-tv", "ip", screen.IPAddress, "mac", screen.MACAddress)
			}
			continue
		}
		if !validDeviceKind(kind) {
			a.log.Info("fetch_screens skip non-android-tv", "ip", screen.IPAddress, "mac", screen.MACAddress, "kind", kind)
			continue
		}
		screen.DeviceKind = kind
		if screen.MACAddress != "" {
			detected[strings.ToLower(screen.MACAddress)] = kind
		}
		kept = append(kept, screen)
	}
	a.storeDetectedDeviceKinds(detected)
	return kept
}

func defaultProbeDeviceKind(ctx context.Context, ip string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	serial := ip
	if !strings.Contains(ip, ":") {
		serial = net.JoinHostPort(ip, "5555")
	}
	d := &tv.Device{Serial: serial, Runner: tv.ExecRunner{}}
	return d.DeviceKind(ctx)
}

func (a *Agent) storeDetectedDeviceKinds(kinds map[string]string) {
	a.detectedKindMu.Lock()
	defer a.detectedKindMu.Unlock()
	a.detectedDeviceKind = kinds
}

func (a *Agent) detectedKindForMAC(mac string) string {
	if mac == "" {
		return ""
	}
	a.detectedKindMu.RLock()
	defer a.detectedKindMu.RUnlock()
	if a.detectedDeviceKind == nil {
		return ""
	}
	return a.detectedDeviceKind[strings.ToLower(mac)]
}

func (a *Agent) pinAndroidTVStatic(screens []hub.ScreenEndpoint) {
	pin := a.pinStaticDHCP
	if pin == nil {
		pin = defaultPinStaticDHCP
	}
	for _, screen := range screens {
		if screen.MACAddress == "" || screen.IPAddress == "" {
			continue
		}
		if err := pin(screen.MACAddress, screen.IPAddress); err != nil {
			a.log.Error("fetch_screens static dhcp", "ip", screen.IPAddress, "mac", screen.MACAddress, "err", err.Error())
		}
	}
}

func defaultPinStaticDHCP(mac, ip string) error {
	_, err := leases.EnsureStatic(leases.DefaultStaticPath, mac, ip)
	return err
}

func (a *Agent) ensureVoxelOnScreens(ctx context.Context, screens []hub.ScreenEndpoint) {
	apk := a.cfg.VoxelAPK
	if apk == "" || len(screens) == 0 {
		return
	}
	ensure := a.ensureDiscoveredTV
	if ensure == nil {
		ensure = defaultEnsureDiscoveredTV
	}
	for _, screen := range screens {
		if screen.IPAddress == "" {
			continue
		}
		if err := ensure(ctx, screen.IPAddress, apk); err != nil {
			a.log.Error("fetch_screens ensure voxel apk", "ip", screen.IPAddress, "err", err.Error())
		}
	}
}

func defaultEnsureDiscoveredTV(ctx context.Context, ip, apk string) error {
	serial := ip
	if !strings.Contains(ip, ":") {
		serial = net.JoinHostPort(ip, "5555")
	}
	d := &tv.Device{Serial: serial, Runner: tv.ExecRunner{}, Agent: tv.NewAgent(serial)}
	return d.EnsurePackageInstalled(ctx, tv.VoxelPackage, apk)
}

func (a *Agent) commandAlreadyDone(id string) bool {
	a.doneMu.Lock()
	defer a.doneMu.Unlock()
	if a.doneCmdSet == nil {
		return false
	}
	_, ok := a.doneCmdSet[id]
	return ok
}

func (a *Agent) markCommandDone(id string) {
	if id == "" {
		return
	}
	a.doneMu.Lock()
	defer a.doneMu.Unlock()
	if a.doneCmdSet == nil {
		a.doneCmdSet = map[string]struct{}{}
	}
	if _, ok := a.doneCmdSet[id]; ok {
		return
	}
	a.doneCmdOrder = append(a.doneCmdOrder, id)
	a.doneCmdSet[id] = struct{}{}
	for len(a.doneCmdOrder) > maxDoneCommands {
		oldest := a.doneCmdOrder[0]
		a.doneCmdOrder = a.doneCmdOrder[1:]
		delete(a.doneCmdSet, oldest)
	}
}

func (a *Agent) commandExecutor() commandRunner {
	if a.cmdExec != nil {
		return a.cmdExec
	}
	return &commands.Executor{
		Screen: a.screenByID,
		StreamURL: func(id int) string {
			u, ok := a.streamURL(id)
			if !ok {
				return ""
			}
			return u
		},
		APKPath:           func() string { return a.cfg.VoxelAPK },
		ScreenOrientation: a.screenOrientation,
		TV: func(screenID int) commands.AgentClient {
			screen, ok := a.screenByID(screenID)
			if !ok || screen.ADBSerial == "" {
				return nil
			}
			return tv.NewAgent(screen.ADBSerial)
		},
		Device: func(screenID int) commands.DeviceClient {
			screen, ok := a.screenByID(screenID)
			if !ok {
				return nil
			}
			return &commandDevice{Device: tv.Device{Serial: screen.ADBSerial, MAC: screen.MAC, Runner: tv.ExecRunner{}}}
		},
		Upload: func(ctx context.Context, url string, r io.Reader, contentType string) error {
			return a.hub.UploadArtifact(ctx, url, r, contentType)
		},
	}
}

func (a *Agent) runReportTelemetry(ctx context.Context, cmd hub.Command) hub.CommandResult {
	if err := a.postTelemetry(ctx); err != nil {
		return stationCommandFail(cmd.ID, err.Error(), a.now())
	}
	return stationCommandOK(cmd.ID, a.now())
}

func (a *Agent) runSyncPackage(ctx context.Context, cmd hub.Command) hub.CommandResult {
	configStored, packageOK := a.syncHubPackage(ctx, true)
	if configStored && packageOK {
		a.notifyPoll()
		return stationCommandOK(cmd.ID, a.now())
	}
	return stationCommandFail(cmd.ID, "sync_package failed", a.now())
}

const flushPlayEventsBudget = 2 * time.Minute
const flushPlayEventsRetryWait = 200 * time.Millisecond
const flushPlayEventsRetryMax = 5 * time.Second

func (a *Agent) runFlushPlayEvents(ctx context.Context, cmd hub.Command) hub.CommandResult {
	deadline := time.Now().Add(flushPlayEventsBudget)
	wait := flushPlayEventsRetryWait
	for {
		a.drain(ctx)
		_, queued, err := a.queue.Peek()
		if err != nil {
			return stationCommandFail(cmd.ID, err.Error(), a.now())
		}
		if !queued {
			return stationCommandOK(cmd.ID, a.now())
		}
		if a.isReportPaused() || ctx.Err() != nil || !time.Now().Before(deadline) {
			return stationCommandFail(cmd.ID, "play events remain", a.now())
		}
		sleep := wait
		if remain := time.Until(deadline); remain < sleep {
			sleep = remain
		}
		if sleep <= 0 {
			return stationCommandFail(cmd.ID, "play events remain", a.now())
		}
		timer := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			timer.Stop()
			return stationCommandFail(cmd.ID, "play events remain", a.now())
		case <-timer.C:
		}
		wait *= 2
		if wait > flushPlayEventsRetryMax {
			wait = flushPlayEventsRetryMax
		}
	}
}

func (a *Agent) postTelemetry(ctx context.Context) error {
	if a.isReportPaused() {
		return errors.New("reporting paused")
	}
	tel := a.buildTelemetry(ctx)
	if err := a.hub.PostTelemetry(ctx, tel); errors.Is(err, hub.ErrUnauthorized) {
		a.pauseToken()
		return err
	} else if err != nil {
		a.log.Error("hub telemetry", "err", err.Error())
		return err
	}
	return nil
}

func (a *Agent) buildTelemetry(ctx context.Context) hub.Telemetry {
	now := a.now().UTC()
	uptime := int(now.Sub(a.startedAt).Seconds())
	if uptime < 0 {
		uptime = 0
	}
	ok, ensureErr := a.broadcastStatus(ctx)
	station := hub.StationTelemetry{
		UptimeSeconds: uptime,
		PackageETag:   a.currentETag(),
		BroadcastOK:   ok,
		AgentVersion:  buildinfo.AgentVersion(),
	}
	if ensureErr != "" {
		station.BroadcastError = &ensureErr
	}
	a.fillCacheDiskStats(&station)
	cfgScreens := a.screens()
	screens := make([]hub.ScreenTelemetry, 0, len(cfgScreens))
	for _, screen := range cfgScreens {
		screens = append(screens, a.screenTelemetry(ctx, screen))
	}
	return hub.Telemetry{
		ReportedAt: now,
		Station:    station,
		Screens:    screens,
	}
}

func (a *Agent) fillCacheDiskStats(station *hub.StationTelemetry) {
	if a.cache != nil {
		items := a.mediaItems()
		wanted := len(items)
		ready := 0
		for _, item := range items {
			if a.cache.Ready(item.ID, item.URL) {
				ready++
			}
		}
		station.CacheWantedCount = &wanted
		station.CacheReadyCount = &ready
		if free, err := fsutil.DiskFreeBytes(a.cache.Dir); err == nil {
			station.DiskFreeBytes = &free
		} else if a.log != nil {
			a.log.Debug("disk_free", "err", err.Error())
		}
		return
	}
	if free, err := fsutil.DiskFreeBytes(a.cfg.DataDir); err == nil {
		station.DiskFreeBytes = &free
	} else if a.log != nil {
		a.log.Debug("disk_free", "err", err.Error())
	}
}

// broadcastStatus runs Voxel Ensure per stream port. Lab path (voxel nil) is ok with no error.
func (a *Agent) broadcastStatus(ctx context.Context) (bool, string) {
	if a.voxel == nil {
		return true, ""
	}
	seen := map[int]struct{}{}
	for _, screen := range a.screens() {
		if screen.StreamPort <= 0 {
			continue
		}
		if _, ok := seen[screen.StreamPort]; ok {
			continue
		}
		seen[screen.StreamPort] = struct{}{}
		if err := a.voxel.Ensure(ctx, screen.StreamPort); err != nil {
			return false, err.Error()
		}
	}
	return true, ""
}

func (a *Agent) screenTelemetry(ctx context.Context, screen config.Screen) hub.ScreenTelemetry {
	out := hub.ScreenTelemetry{
		ScreenID:   screen.ScreenID,
		StreamPort: screen.StreamPort,
	}
	if kind := a.resolveDeviceKind(screen); kind != "" {
		out.DeviceKind = kind
	}
	out.Reachable = a.screenReachable(ctx, screen.ADBSerial)
	serial := screen.ADBSerial
	if serial == "" {
		return out
	}
	if out.Reachable {
		wCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		w, err := a.screenWakefulness(wCtx, serial)
		cancel()
		if err == nil {
			out.Wakefulness = w
		} else {
			a.log.Debug("wakefulness", "screen_id", screen.ScreenID, "err", err.Error())
		}
	}
	st, err := a.screenStatus(ctx, serial)
	if err != nil {
		msg := err.Error()
		out.LastError = &msg
		return out
	}
	out.AgentOK = true
	out.Playing = st.Playing
	out.URL = st.URL
	buf := st.BufferMs
	out.BufferMs = &buf
	return out
}

// resolveDeviceKind: Hub config > YAML/local screen > last fetch_screens detect > omit.
// Detection runs only on screen refresh, never on telemetry ticks.
func (a *Agent) resolveDeviceKind(screen config.Screen) string {
	if hubCfg := a.currentHubConfig(); hubCfg != nil {
		for _, hs := range hubCfg.Screens {
			if hs.ID == screen.ScreenID && validDeviceKind(hs.DeviceKind) {
				return hs.DeviceKind
			}
		}
	}
	if validDeviceKind(screen.DeviceKind) {
		return screen.DeviceKind
	}
	if kind := a.detectedKindForMAC(screen.MAC); validDeviceKind(kind) {
		return kind
	}
	return ""
}

func validDeviceKind(kind string) bool {
	return kind == config.DeviceKindTV || kind == config.DeviceKindMediabox
}

func (a *Agent) screenReachable(ctx context.Context, adbSerial string) bool {
	if a.reachableFn != nil {
		return a.reachableFn(ctx, adbSerial)
	}
	return screenReachable(ctx, adbSerial)
}

func (a *Agent) screenWakefulness(ctx context.Context, serial string) (string, error) {
	if a.wakefulnessFn != nil {
		return a.wakefulnessFn(ctx, serial)
	}
	return (&tv.Device{Serial: serial}).Wakefulness(ctx)
}

func (a *Agent) screenStatus(ctx context.Context, serial string) (tv.Status, error) {
	if a.tvStatusFn != nil {
		return a.tvStatusFn(ctx, serial)
	}
	return tv.NewAgent(serial).Status(ctx)
}

type commandDevice struct {
	tv.Device
}

func (d *commandDevice) EnsureApp(ctx context.Context, agent commands.AgentClient, apk string) error {
	tvAgent, ok := agent.(*tv.Agent)
	if !ok {
		return fmt.Errorf("unexpected tv agent type")
	}
	return d.Device.EnsureApp(ctx, tvAgent, apk)
}

func screenReachable(ctx context.Context, adbSerial string) bool {
	if adbSerial == "" {
		return false
	}
	dial := (&net.Dialer{Timeout: 2 * time.Second}).DialContext
	if conn, err := dial(ctx, "tcp", adbSerial); err == nil {
		conn.Close()
		return true
	}
	host := adbSerial
	if i := strings.IndexByte(adbSerial, ':'); i >= 0 {
		host = adbSerial[:i]
	}
	if conn, err := dial(ctx, "tcp", net.JoinHostPort(host, "8989")); err == nil {
		conn.Close()
		return true
	}
	return false
}

func (a *Agent) tick(_ context.Context) {
	type screenApply struct {
		screenID int
		serial   string
		cmds     []schedule.Command
	}

	a.promoteMu.RLock()
	now := a.now()
	entries := a.entries()
	a.logMapping()
	screenList := a.screens()
	var jobs []screenApply
	for _, screenID := range a.playable() {
		serial, ok := serialForScreen(screenList, screenID)
		if !ok {
			continue
		}
		var on *schedule.Key
		a.onScreenMu.RLock()
		key, found := a.onScreen[screenID]
		a.onScreenMu.RUnlock()
		if !found {
			key, found = a.inFlightKey(screenID)
		}
		if found {
			on = &key
		}
		cmds := schedule.Commands(now, a.cfg.LateThreshold, screenID, entries, a.queue.Played, a.cache.Ready, on)
		jobs = append(jobs, screenApply{screenID: screenID, serial: serial, cmds: cmds})
	}
	a.promoteMu.RUnlock()

	for _, job := range jobs {
		a.dispatchScreen(job.screenID, job.serial, job.cmds)
	}
}

func (a *Agent) dispatchScreen(screenID int, serial string, cmds []schedule.Command) {
	if len(cmds) == 0 {
		return
	}
	w := a.screenWorker(screenID, serial)
	w.mu.Lock()
	defer w.mu.Unlock()

	var jobs []screenJob
	for _, cmd := range cmds {
		switch cmd.Kind {
		case schedule.KindStart:
			key := schedule.EntryKey(cmd.ScreenID, cmd.Entry)
			if w.inFlightOn && w.inFlight == key {
				continue
			}
			if w.startCancel != nil {
				w.startCancel()
			}
			startCtx, cancel := context.WithCancel(a.workerContext())
			w.inFlight = key
			w.inFlightOn = true
			w.startCancel = cancel
			jobs = append(jobs, screenJob{cmd: cmd, startCtx: startCtx})
		case schedule.KindStop:
			if w.startCancel != nil {
				w.startCancel()
			}
			jobs = append(jobs, screenJob{cmd: cmd})
		default:
			jobs = append(jobs, screenJob{cmd: cmd})
		}
	}
	if len(jobs) == 0 {
		return
	}
	w.pending = append(w.pending, jobs...)
	if w.running {
		return
	}
	w.running = true
	a.screenWG.Add(1)
	go a.runScreenWorker(w)
}

func (a *Agent) screenWorker(screenID int, serial string) *screenWorker {
	a.screenMu.Lock()
	defer a.screenMu.Unlock()
	if a.screenWorkers == nil {
		a.screenWorkers = map[int]*screenWorker{}
	}
	w, ok := a.screenWorkers[screenID]
	if !ok {
		w = &screenWorker{serial: serial}
		a.screenWorkers[screenID] = w
		return w
	}
	if serial != "" {
		w.mu.Lock()
		w.serial = serial
		w.mu.Unlock()
	}
	return w
}

func (a *Agent) runScreenWorker(w *screenWorker) {
	defer a.screenWG.Done()
	for {
		w.mu.Lock()
		if len(w.pending) == 0 {
			w.running = false
			w.mu.Unlock()
			return
		}
		batch := w.pending
		w.pending = nil
		w.mu.Unlock()
		for _, job := range batch {
			ctx := a.workerContext()
			if job.startCtx != nil {
				ctx = job.startCtx
			}
			w.mu.Lock()
			serial := w.serial
			w.mu.Unlock()
			a.apply(ctx, serial, job.cmd)
			if job.cmd.Kind == schedule.KindStart {
				a.finishStart(job.cmd.ScreenID, job.cmd)
			}
		}
	}
}

func (a *Agent) finishStart(screenID int, cmd schedule.Command) {
	w := a.screenWorker(screenID, "")
	w.mu.Lock()
	defer w.mu.Unlock()
	key := schedule.EntryKey(cmd.ScreenID, cmd.Entry)
	if w.inFlightOn && w.inFlight == key {
		w.inFlightOn = false
		w.startCancel = nil
	}
}

func (a *Agent) inFlightKey(screenID int) (schedule.Key, bool) {
	a.screenMu.Lock()
	w := a.screenWorkers[screenID]
	a.screenMu.Unlock()
	if w == nil {
		return schedule.Key{}, false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.inFlightOn {
		return schedule.Key{}, false
	}
	return w.inFlight, true
}

func (a *Agent) workerContext() context.Context {
	if a.workerCtx != nil {
		return a.workerCtx
	}
	return context.Background()
}

func (a *Agent) stopWorkers() {
	if a.workerCancel != nil {
		a.workerCancel()
	}
	a.screenMu.Lock()
	workers := make([]*screenWorker, 0, len(a.screenWorkers))
	for _, w := range a.screenWorkers {
		workers = append(workers, w)
	}
	a.screenMu.Unlock()
	for _, w := range workers {
		w.mu.Lock()
		if w.startCancel != nil {
			w.startCancel()
		}
		w.mu.Unlock()
	}
	a.screenWG.Wait()
}

func (a *Agent) apply(ctx context.Context, serial string, cmd schedule.Command) {
	switch cmd.Kind {
	case schedule.KindStop:
		if a.air != nil {
			if err := a.air.Stop(ctx, serial, cmd.ScreenID); err != nil {
				a.log.Error("air stop failed", "screen_id", cmd.ScreenID)
				return
			}
		} else if err := a.player.Stop(ctx, serial); err != nil {
			a.log.Error("adb stop failed", "screen_id", cmd.ScreenID)
			return
		}
		a.onScreenMu.Lock()
		delete(a.onScreen, cmd.ScreenID)
		a.onScreenMu.Unlock()
		a.log.Info("stop", "screen_id", cmd.ScreenID)
	case schedule.KindStart:
		started := a.now().UTC()
		if orient := a.screenOrientation(cmd.ScreenID); orient != "" {
			if err := a.setDisplayOrientation(ctx, serial, orient); err != nil {
				a.log.Error("display orientation", "screen_id", cmd.ScreenID, "orientation", orient, "err", err.Error())
			}
		}
		if a.air != nil {
			screen, ok := a.screenByID(cmd.ScreenID)
			if !ok || screen.StreamPort <= 0 {
				a.log.Error("air start failed", "screen_id", cmd.ScreenID, "media_id", cmd.Entry.Media.ID, "reason", "no_stream_port")
				return
			}
			if err := a.air.Start(ctx, air.StartReq{
				ScreenID:    cmd.ScreenID,
				Serial:      serial,
				Port:        screen.StreamPort,
				MediaID:     cmd.Entry.Media.ID,
				Duration:    cmd.Entry.Duration,
				Orientation: a.screenOrientation(cmd.ScreenID),
				CoverKey:    schedule.EntryKey(cmd.ScreenID, cmd.Entry).String(),
			}); err != nil {
				a.log.Error("air start failed", "screen_id", cmd.ScreenID, "media_id", cmd.Entry.Media.ID, "err", err.Error())
				_ = a.air.Stop(a.workerContext(), serial, cmd.ScreenID)
				return
			}
			if ctx.Err() != nil {
				_ = a.air.Stop(a.workerContext(), serial, cmd.ScreenID)
				return
			}
			a.markScreenStarted(cmd.ScreenID)
		} else if err := a.player.Start(ctx, serial, a.mediaURL(cmd.Entry.Media.ID), cmd.Entry.Media.MimeType); err != nil {
			a.log.Error("adb start failed", "screen_id", cmd.ScreenID, "media_id", cmd.Entry.Media.ID)
			_ = a.player.Stop(a.workerContext(), serial)
			return
		} else if ctx.Err() != nil {
			_ = a.player.Stop(a.workerContext(), serial)
			return
		}
		key := schedule.EntryKey(cmd.ScreenID, cmd.Entry).String()
		if a.queue.Played(key) {
			a.onScreenMu.Lock()
			a.onScreen[cmd.ScreenID] = schedule.EntryKey(cmd.ScreenID, cmd.Entry)
			a.onScreenMu.Unlock()
			return
		}
		if err := a.queue.Enqueue(report.Event{
			ScreenID:     cmd.ScreenID,
			MediaAssetID: cmd.Entry.Media.ID,
			StartedAt:    started,
		}, key); err != nil {
			a.log.Error("enqueue play event", "screen_id", cmd.ScreenID)
			a.stopPlayback(ctx, serial, cmd.ScreenID)
			return
		}
		a.onScreenMu.Lock()
		a.onScreen[cmd.ScreenID] = schedule.EntryKey(cmd.ScreenID, cmd.Entry)
		a.onScreenMu.Unlock()
		a.notifyDrain()
		a.log.Info("start", "screen_id", cmd.ScreenID, "media_id", cmd.Entry.Media.ID, "starts_at", cmd.Entry.StartsAtRaw)
	case schedule.KindSkip:
		id := "skip:" + schedule.EntryKey(cmd.ScreenID, cmd.Entry).String() + ":" + cmd.Reason
		a.logOnce(id, func() {
			a.log.Info("skip", "reason", cmd.Reason, "screen_id", cmd.ScreenID, "media_id", cmd.Entry.Media.ID, "starts_at", cmd.Entry.StartsAtRaw)
		})
	}
}

func (a *Agent) stopPlayback(ctx context.Context, serial string, screenID int) {
	if a.air != nil {
		_ = a.air.Stop(ctx, serial, screenID)
		return
	}
	_ = a.player.Stop(ctx, serial)
}

func (a *Agent) drain(ctx context.Context) {
	a.drainMu.Lock()
	defer a.drainMu.Unlock()
	if a.isReportPaused() {
		return
	}
	for {
		ev, ok, err := a.queue.Peek()
		if err != nil || !ok {
			return
		}
		status, body, err := a.hub.PostPlayEvent(ctx, ev.ScreenID, ev.MediaAssetID, ev.StartedAt)
		switch report.OutcomeFor(status, err != nil) {
		case report.OutcomeRemove:
			_ = a.queue.RemoveFirst()
		case report.OutcomeDrop:
			a.log.Error("drop play event", "status", status, "body", body)
			_ = a.queue.RemoveFirst()
		case report.OutcomePause:
			a.pauseToken()
			return
		default:
			return
		}
	}
}

func (a *Agent) pauseToken() {
	a.setReportPaused(true)
	a.logOnce("token", func() {
		a.log.Error("hub token rejected")
	})
	a.log.Info("poll", "result", "unauthorized")
}

func serialForScreen(screens []config.Screen, screenID int) (string, bool) {
	for _, s := range screens {
		if s.ScreenID == screenID {
			if s.ADBSerial == "" {
				return "", false
			}
			return s.ADBSerial, true
		}
	}
	return "", false
}

func (a *Agent) playable() []int {
	if len(a.cfg.Screens) == 0 {
		screens := a.screens()
		ids := make([]int, 0, len(screens))
		for _, screen := range screens {
			ids = append(ids, screen.ScreenID)
		}
		return ids
	}
	hubCfg := a.currentHubConfig()
	if hubCfg == nil {
		ids := make([]int, 0, len(a.cfg.Screens))
		for _, screen := range a.cfg.Screens {
			ids = append(ids, screen.ScreenID)
		}
		return ids
	}
	allow := map[int]struct{}{}
	for _, screen := range hubCfg.Screens {
		allow[screen.ID] = struct{}{}
	}
	var ids []int
	for _, screen := range a.cfg.Screens {
		if _, ok := allow[screen.ScreenID]; ok {
			ids = append(ids, screen.ScreenID)
		}
	}
	return ids
}

func (a *Agent) logMapping() {
	hubCfg := a.currentHubConfig()
	if hubCfg == nil {
		return
	}
	if len(a.cfg.Screens) == 0 {
		wired := map[int]struct{}{}
		for _, s := range a.screens() {
			wired[s.ScreenID] = struct{}{}
		}
		for _, screen := range hubCfg.Screens {
			if _, ok := wired[screen.ID]; ok {
				continue
			}
			id := screen.ID
			a.logOnce(fmt.Sprintf("map:%d:waiting_for_wiring", id), func() {
				a.log.Error("screen mapping", "screen_id", id, "reason", "waiting_for_wiring")
			})
		}
		return
	}
	local := map[int]struct{}{}
	for _, screen := range a.cfg.Screens {
		local[screen.ScreenID] = struct{}{}
	}
	hubIDs := map[int]struct{}{}
	for _, screen := range hubCfg.Screens {
		hubIDs[screen.ID] = struct{}{}
		if _, ok := local[screen.ID]; !ok {
			id := screen.ID
			a.logOnce(fmt.Sprintf("map:%d:no_serial", id), func() {
				a.log.Error("screen mapping", "screen_id", id, "reason", "no_serial")
			})
		}
	}
	for _, screen := range a.cfg.Screens {
		if _, ok := hubIDs[screen.ScreenID]; !ok {
			id := screen.ScreenID
			a.logOnce(fmt.Sprintf("map:%d:not_in_hub_config", id), func() {
				a.log.Error("screen mapping", "screen_id", id, "reason", "not_in_hub_config")
			})
		}
	}
}

func (a *Agent) entries() []schedule.Entry {
	pkg := a.currentPackage()
	if pkg == nil {
		return nil
	}
	var out []schedule.Entry
	for _, raw := range pkg.Entries {
		entry, err := schedule.ParseEntryDuration(raw.StartsAt, raw.DurationSeconds, raw.DurationMs, raw.ScreenIDs, raw.Media.ID, raw.Media.URL, raw.Media.MimeType, raw.Position)
		if err != nil {
			pos := raw.Position
			mediaID := raw.Media.ID
			a.logOnce(fmt.Sprintf("ignored:%d:%d", pos, mediaID), func() {
				a.log.Info("skip", "reason", "ignored_entry", "position", pos, "media_id", mediaID)
			})
			continue
		}
		out = append(out, entry)
	}
	return out
}

// mediaItems lists every package media blob the station must keep on disk.
// It intentionally does NOT go through schedule.ParseEntry: entries missing
// starts_at / duration are ignored for playback but must still stay in the
// Reconcile "want" set. Otherwise deleteMissing treats them as unreferenced
// and deletes a just-downloaded file — Ready flaps missing_file↔late while
// package.json still shows the URL (seen with media 105/108).
func (a *Agent) mediaItems() []cache.Item {
	if pending := a.currentPending(); pending != nil {
		return mediaItemsOf(pending)
	}
	return mediaItemsOf(a.currentPackage())
}

func mediaItemsOf(pkg *hub.Package) []cache.Item {
	return mediaItemsForCache(pkg, "", true)
}

// mediaItemsForCache is the download set for a cache pass. keep is built
// separately from every complete media id. Night downloads every wanted
// clip; otherwise only entries whose ForDate is today. A missing ForDate
// counts as today so older single-day packages still download.
func mediaItemsForCache(pkg *hub.Package, today string, night bool) []cache.Item {
	if pkg == nil {
		return nil
	}
	seen := map[int]cache.Item{}
	var order []int
	for _, raw := range pkg.Entries {
		id, rawURL, mime := raw.Media.ID, raw.Media.URL, raw.Media.MimeType
		if !raw.Media.Complete() {
			continue
		}
		if !night && raw.ForDate != "" && raw.ForDate != today {
			continue
		}
		if _, ok := seen[id]; !ok {
			order = append(order, id)
		}
		seen[id] = cache.Item{ID: id, URL: rawURL, Mime: mime}
	}
	out := make([]cache.Item, 0, len(order))
	for _, id := range order {
		out = append(out, seen[id])
	}
	return out
}

func uniqueItems(items []cache.Item) []cache.Item {
	seen := map[string]struct{}{}
	out := make([]cache.Item, 0, len(items))
	for _, item := range items {
		key := itemKey(item)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, item)
	}
	return out
}

func itemKey(item cache.Item) string {
	return strconv.Itoa(item.ID) + "\x00" + item.URL
}

func itemKeySet(items []cache.Item) map[string]struct{} {
	out := map[string]struct{}{}
	for _, item := range items {
		out[itemKey(item)] = struct{}{}
	}
	return out
}

func laterHorizonItems(pkg *hub.Package, today string) []cache.Item {
	todayItems := mediaItemsForCache(pkg, today, false)
	todayKeys := itemKeySet(todayItems)
	var later []cache.Item
	for _, item := range mediaItemsForCache(pkg, today, true) {
		if _, ok := todayKeys[itemKey(item)]; ok {
			continue
		}
		later = append(later, item)
	}
	return later
}

// laterOnlyKeys is the night-end skip set. A clip that is today's clip in
// either package stays downloadable after night ends, even if the other
// package lists the same clip on a later date.
func laterOnlyKeys(todayItems, laterItems []cache.Item) map[string]struct{} {
	todayKeys := itemKeySet(uniqueItems(todayItems))
	out := map[string]struct{}{}
	for _, item := range uniqueItems(laterItems) {
		key := itemKey(item)
		if _, today := todayKeys[key]; today {
			continue
		}
		out[key] = struct{}{}
	}
	return out
}

func packageHasDatedMedia(pkg hub.Package) bool {
	for _, raw := range pkg.Entries {
		if raw.Media.Complete() && raw.ForDate != "" {
			return true
		}
	}
	return false
}

func (a *Agent) cacheZoneUnloadable() bool {
	cfg := a.currentHubConfig()
	if cfg == nil || cfg.TimeZone == "" {
		return false
	}
	_, err := hours.LoadLocation(cfg.TimeZone)
	return err != nil
}

func (a *Agent) packageMediaReady(pkg hub.Package) bool {
	if a.cache == nil {
		return true
	}
	if a.cacheZoneUnloadable() && packageHasDatedMedia(pkg) {
		return false
	}
	for _, item := range a.cacheDownloadItems(&pkg) {
		if !a.cache.Available(item.ID, item.URL) {
			return false
		}
	}
	return true
}

func (a *Agent) mediaURL(id int) string {
	host := a.cfg.HTTPListen
	if a.cfg.HTTPPublic != "" {
		host = a.cfg.HTTPPublic
	}
	return "http://" + host + "/m/" + a.cfg.HTTPSecret + "/" + strconv.Itoa(id)
}

func (a *Agent) wake(now time.Time) time.Time {
	wake := now.Add(24 * time.Hour)
	entries := a.entries()
	for _, screenID := range a.playable() {
		at := schedule.WakeAt(now, a.cfg.LateThreshold, screenID, entries, a.queue.Played, a.cache.Ready)
		if at.Before(wake) {
			wake = at
		}
	}
	if !wake.After(now) {
		return now
	}
	return wake
}

func (a *Agent) storeConfig(cfg hub.Config) error {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	a.hubRawMu.Lock()
	defer a.hubRawMu.Unlock()
	if a.hubRaw != nil && bytes.Equal(a.hubRaw, raw) {
		copied := cfg
		a.stateMu.Lock()
		a.hubCfg = &copied
		a.stateMu.Unlock()
		a.applyTVMonitor(cfg)
		return nil
	}
	if err := fsutil.WriteAtomic(filepath.Join(a.cfg.DataDir, "config.json"), raw); err != nil {
		return err
	}
	a.hubRaw = append([]byte(nil), raw...)
	copied := cfg
	a.stateMu.Lock()
	a.hubCfg = &copied
	a.stateMu.Unlock()
	a.applyTVMonitor(cfg)
	a.log.Info("config", "station_id", cfg.StationID, "offline_cache_hours", cfg.OfflineCacheHours)
	for _, screen := range cfg.Screens {
		a.log.Info("screen", "screen_id", screen.ID, "orientation", screen.Orientation, "name", screen.Name)
	}
	a.ensureBroadcasts(context.Background())
	a.applyScreenOrientations(context.Background())
	return nil
}

func (a *Agent) storePackage(pkg hub.Package) error {
	raw, err := json.Marshal(pkg)
	if err != nil {
		return err
	}
	if err := fsutil.WriteAtomic(filepath.Join(a.cfg.DataDir, "package.json"), raw); err != nil {
		return err
	}
	if err := fsutil.WriteAtomic(filepath.Join(a.cfg.DataDir, "package.etagheader"), []byte(pkg.HeaderETag)); err != nil {
		return err
	}
	copied := pkg
	a.stateMu.Lock()
	a.pkg = &copied
	a.etag = pkg.HeaderETag
	a.stateMu.Unlock()
	return nil
}

func (a *Agent) storePending(pkg hub.Package) error {
	raw, err := json.Marshal(pkg)
	if err != nil {
		return err
	}
	if err := fsutil.WriteAtomic(filepath.Join(a.cfg.DataDir, "package.pending.json"), raw); err != nil {
		return err
	}
	if err := fsutil.WriteAtomic(filepath.Join(a.cfg.DataDir, "package.pending.etagheader"), []byte(pkg.HeaderETag)); err != nil {
		return err
	}
	copied := pkg
	a.stateMu.Lock()
	a.pending = &copied
	a.pendingETag = pkg.HeaderETag
	a.stateMu.Unlock()
	return nil
}

func (a *Agent) clearPending() {
	_ = os.Remove(filepath.Join(a.cfg.DataDir, "package.pending.json"))
	_ = os.Remove(filepath.Join(a.cfg.DataDir, "package.pending.etagheader"))
	a.stateMu.Lock()
	a.pending = nil
	a.pendingETag = ""
	a.stateMu.Unlock()
}

func (a *Agent) promotePackage(pkg hub.Package) error {
	a.promoteMu.Lock()
	defer a.promoteMu.Unlock()
	if a.cache != nil {
		if err := a.cache.CommitStaged(mediaItemsOf(&pkg)); err != nil {
			return err
		}
	}
	if err := a.storePackage(pkg); err != nil {
		return err
	}
	a.clearPending()
	if a.cache != nil {
		keep := map[int]struct{}{}
		for _, item := range mediaItemsOf(&pkg) {
			keep[item.ID] = struct{}{}
		}
		if err := a.cache.Prune(keep); err != nil {
			return err
		}
	}
	return nil
}

func (a *Agent) loadDisk() {
	if raw, err := os.ReadFile(filepath.Join(a.cfg.DataDir, "config.json")); err == nil {
		var cfg hub.Config
		if json.Unmarshal(raw, &cfg) == nil {
			a.hubCfg = &cfg
			a.hubRaw = raw
		}
	}
	if raw, err := os.ReadFile(filepath.Join(a.cfg.DataDir, "package.source")); err == nil {
		a.v3Accepted = strings.TrimSpace(string(raw)) == packageSourceV3
	}
	if raw, err := os.ReadFile(filepath.Join(a.cfg.DataDir, "package.json")); err == nil {
		var pkg hub.Package
		if json.Unmarshal(raw, &pkg) == nil && packageJoinOK(pkg) {
			a.pkg = &pkg
		}
	}
	if raw, err := os.ReadFile(filepath.Join(a.cfg.DataDir, "package.etagheader")); err == nil {
		a.etag = string(raw)
		if a.pkg != nil {
			a.pkg.HeaderETag = a.etag
		}
	}
	if raw, err := os.ReadFile(filepath.Join(a.cfg.DataDir, "package.pending.json")); err == nil {
		var pkg hub.Package
		if json.Unmarshal(raw, &pkg) == nil && packageJoinOK(pkg) {
			a.pending = &pkg
		}
	}
	if raw, err := os.ReadFile(filepath.Join(a.cfg.DataDir, "package.pending.etagheader")); err == nil {
		a.pendingETag = string(raw)
		if a.pending != nil {
			a.pending.HeaderETag = a.pendingETag
		}
	}
}

func (a *Agent) logOnce(key string, fn func()) {
	a.stateMu.Lock()
	if a.logged == nil {
		a.logged = map[string]struct{}{}
	}
	if _, ok := a.logged[key]; ok {
		a.stateMu.Unlock()
		return
	}
	a.logged[key] = struct{}{}
	a.stateMu.Unlock()
	fn()
}

func (a *Agent) applyTVMonitor(cfg hub.Config) {
	_, _, telemetry := health.TVMonitorSettings(cfg.TVMonitor)
	a.stateMu.Lock()
	a.telemetryInterval = telemetry
	hw := a.healthWatcher
	a.stateMu.Unlock()
	if hw != nil {
		hw.ApplyTVMonitor(cfg.TVMonitor)
	}
}

func (a *Agent) screenOrientation(screenID int) string {
	if hubCfg := a.currentHubConfig(); hubCfg != nil {
		for _, hs := range hubCfg.Screens {
			if hs.ID == screenID && hs.Orientation != "" {
				return hs.Orientation
			}
		}
	}
	return "landscape"
}

func (a *Agent) orientationForSerial(serial string) string {
	for _, s := range a.screens() {
		if s.ADBSerial == serial {
			return a.screenOrientation(s.ScreenID)
		}
	}
	return "landscape"
}

func (a *Agent) applyScreenOrientations(ctx context.Context) {
	for _, screen := range a.screens() {
		if screen.ADBSerial == "" {
			continue
		}
		orient := a.screenOrientation(screen.ScreenID)
		if err := a.setDisplayOrientation(ctx, screen.ADBSerial, orient); err != nil {
			a.log.Error("display orientation", "screen_id", screen.ScreenID, "orientation", orient, "err", err.Error())
		}
	}
}

func (a *Agent) setDisplayOrientation(ctx context.Context, serial, orientation string) error {
	if a.setOrientationFn != nil {
		return a.setOrientationFn(ctx, serial, orientation)
	}
	code, ok := tv.VoxelOrientationCode(orientation)
	if !ok {
		return fmt.Errorf("unknown orientation %q", orientation)
	}
	return tv.NewAgent(serial).SetOrientation(ctx, code)
}

func (a *Agent) runHealthWatcher(ctx context.Context) {
	screens := a.screens()
	ids := make([]int, 0, len(screens))
	for _, screen := range screens {
		ids = append(ids, screen.ScreenID)
	}
	w := health.NewWatcher()
	w.OnAir = a.screenOnAir
	w.StartedRecently = a.screenStartedRecently
	w.Client = a.tvHealthClient
	w.ScreenIDs = func() []int {
		list := a.screens()
		out := make([]int, 0, len(list))
		for _, s := range list {
			out = append(out, s.ScreenID)
		}
		return out
	}
	a.stateMu.Lock()
	a.healthWatcher = w
	a.stateMu.Unlock()
	if hubCfg := a.currentHubConfig(); hubCfg != nil {
		a.applyTVMonitor(*hubCfg)
	} else {
		_, _, telemetry := health.TVMonitorSettings(nil)
		a.stateMu.Lock()
		a.telemetryInterval = telemetry
		a.stateMu.Unlock()
		w.ApplyTVMonitor(nil)
	}
	if err := w.Run(ctx, ids); ctx.Err() == nil {
		a.log.Error("health watcher", "err", err.Error())
	}
}

func (a *Agent) screenOnAir(screenID int) bool {
	a.onScreenMu.RLock()
	_, ok := a.onScreen[screenID]
	a.onScreenMu.RUnlock()
	return ok
}

func (a *Agent) markScreenStarted(screenID int) {
	a.lastStartMu.Lock()
	a.lastStart[screenID] = a.now()
	a.lastStartMu.Unlock()
}

func (a *Agent) screenStartedRecently(screenID int) bool {
	a.lastStartMu.RLock()
	at, ok := a.lastStart[screenID]
	a.lastStartMu.RUnlock()
	return ok && a.now().Sub(at) < 10*time.Second
}

func (a *Agent) tvHealthClient(screenID int) health.ScreenClient {
	serial, ok := serialForScreen(a.screens(), screenID)
	if !ok {
		return nil
	}
	return &tvScreenClient{
		agent: a,
		player: tv.ScreenPlayer{
			Agent: tv.NewAgent(serial),
			Dev: &tv.Device{
				Serial:      serial,
				Orientation: a.screenOrientation(screenID),
				Runner:      tv.ExecRunner{},
			},
			Log: a.log,
		},
		streamURL: func() string {
			u, ok := a.streamURL(screenID)
			if !ok {
				return ""
			}
			return u
		},
		log:      a.log,
		screenID: screenID,
	}
}

type tvScreenClient struct {
	agent     *Agent
	player    tv.ScreenPlayer
	streamURL func() string
	log       *slog.Logger
	screenID  int
}

func (c *tvScreenClient) logPlayerVersion(version string) {
	if c.agent != nil {
		c.agent.playerVersionMu.Lock()
		if c.agent.playerVersionSeen == nil {
			c.agent.playerVersionSeen = map[int]string{}
		}
		if c.agent.playerVersionSeen[c.screenID] == version {
			c.agent.playerVersionMu.Unlock()
			return
		}
		c.agent.playerVersionSeen[c.screenID] = version
		c.agent.playerVersionMu.Unlock()
	}
	if c.log != nil {
		c.log.Info("player health", "screen_id", c.screenID, "version", version)
	}
}

func (c *tvScreenClient) Status(ctx context.Context) (health.TvStatus, error) {
	if h, err := c.player.Agent.Health(ctx); err == nil && c.log != nil && h.Version != "" {
		c.logPlayerVersion(h.Version)
	}
	st, err := c.player.Agent.Status(ctx)
	return health.TvStatus{Playing: st.Playing, URL: st.URL}, err
}

func (c *tvScreenClient) RestartStream(ctx context.Context) error {
	url := ""
	if c.streamURL != nil {
		url = c.streamURL()
	}
	err := c.player.Recover(ctx, url, tv.DefaultBufferMs)
	if err != nil && c.log != nil {
		c.log.Error("player recover", "screen_id", c.screenID, "err", err.Error())
	}
	return err
}
