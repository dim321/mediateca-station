package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mediateca-station/internal/air"
	"mediateca-station/internal/config"
	"mediateca-station/internal/hub"
	"mediateca-station/internal/report"
	"mediateca-station/internal/schedule"
	"mediateca-station/internal/tv"
	"mediateca-station/internal/voxel"
)

type fakeHub struct {
	mu sync.Mutex

	cfg           hub.Config
	pkg           hub.Package
	cfgErr        error
	pkgErr        error
	notMod        bool
	lastNoneMatch string
	posts         []int
	postedMedia   []int
	post          int
	postSeq       []int
	postCalls     int
	cfgHold       <-chan struct{}
	pkgHold       <-chan struct{}
	cmdHold       <-chan struct{}
	postHold      func()

	commands       []hub.Command
	fetchCmdErr    error
	postResultsErr error
	holdResults    func()
	teleErr        error
	telePosts      int
	lastTelemetry  hub.Telemetry
	commandResults []hub.CommandResult
	cfgFetches     int
	pkgFetches     int
	cmdFetches     int
	cmdStarted     int
}

func (f *fakeHub) FetchConfig(context.Context) (hub.Config, error) {
	if f.cfgHold != nil {
		<-f.cfgHold
	}
	f.mu.Lock()
	f.cfgFetches++
	cfg, err := f.cfg, f.cfgErr
	f.mu.Unlock()
	return cfg, err
}

func (f *fakeHub) FetchPackage(_ context.Context, ifNoneMatch string) (hub.Package, bool, error) {
	if f.pkgHold != nil {
		<-f.pkgHold
	}
	f.mu.Lock()
	f.pkgFetches++
	f.lastNoneMatch = ifNoneMatch
	pkg, notMod, err := f.pkg, f.notMod, f.pkgErr
	f.mu.Unlock()
	return pkg, notMod, err
}

func (f *fakeHub) configFetches() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cfgFetches
}

func (f *fakeHub) packageFetches() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pkgFetches
}

func (f *fakeHub) commandFetches() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cmdFetches
}

func (f *fakeHub) commandStarts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cmdStarted
}

func (f *fakeHub) setFetchCmdErr(err error) {
	f.mu.Lock()
	f.fetchCmdErr = err
	f.mu.Unlock()
}

func (f *fakeHub) setCommands(cmds []hub.Command) {
	f.mu.Lock()
	f.commands = append([]hub.Command(nil), cmds...)
	f.mu.Unlock()
}

func (f *fakeHub) PostPlayEvent(_ context.Context, _, mediaID int, _ time.Time) (int, string, error) {
	if f.postHold != nil {
		f.postHold()
	}
	f.mu.Lock()
	post := f.post
	if len(f.postSeq) > 0 {
		if f.postCalls < len(f.postSeq) {
			post = f.postSeq[f.postCalls]
		} else {
			post = f.postSeq[len(f.postSeq)-1]
		}
		f.postCalls++
	}
	f.posts = append(f.posts, post)
	f.postedMedia = append(f.postedMedia, mediaID)
	f.mu.Unlock()
	if post == 0 {
		return 0, "", errors.New("dial")
	}
	return post, `{"error":"x"}`, nil
}

func (f *fakeHub) playPosts() (statuses []int, media []int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int(nil), f.posts...), append([]int(nil), f.postedMedia...)
}

func (f *fakeHub) PostTelemetry(_ context.Context, tel hub.Telemetry) error {
	f.mu.Lock()
	f.telePosts++
	f.lastTelemetry = tel
	err := f.teleErr
	f.mu.Unlock()
	return err
}

func (f *fakeHub) telemetryPosts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.telePosts
}

func (f *fakeHub) FetchCommands(context.Context, string) (hub.CommandsResponse, error) {
	f.mu.Lock()
	f.cmdStarted++
	hold := f.cmdHold
	f.mu.Unlock()
	if hold != nil {
		<-hold
	}
	f.mu.Lock()
	f.cmdFetches++
	err := f.fetchCmdErr
	cmds := append([]hub.Command(nil), f.commands...)
	f.mu.Unlock()
	if err != nil {
		return hub.CommandsResponse{}, err
	}
	return hub.CommandsResponse{Commands: cmds}, nil
}

func (f *fakeHub) PostCommandResults(_ context.Context, results []hub.CommandResult) error {
	if f.holdResults != nil {
		f.holdResults()
	}
	f.mu.Lock()
	f.commandResults = append(f.commandResults, results...)
	err := f.postResultsErr
	f.mu.Unlock()
	return err
}

func (f *fakeHub) UploadArtifact(context.Context, string, io.Reader, string) error {
	return nil
}

type fakePlayer struct {
	mu        sync.Mutex
	starts    int
	stops     int
	err       error
	urls      []string
	startHold func(serial string)
}

func (f *fakePlayer) Start(ctx context.Context, serial, mediaURL, _ string) error {
	if f.startHold != nil {
		holdDone := make(chan struct{})
		go func() {
			f.startHold(serial)
			close(holdDone)
		}()
		select {
		case <-holdDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts++
	f.urls = append(f.urls, mediaURL)
	return f.err
}

func (f *fakePlayer) Stop(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops++
	return nil
}

func (f *fakePlayer) startCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts
}

type fakeAir struct {
	mu        sync.Mutex
	starts    []air.StartReq
	stops     int
	err       error
	startHold func(req air.StartReq)
}

func (f *fakeAir) Start(ctx context.Context, req air.StartReq) error {
	if f.startHold != nil {
		holdDone := make(chan struct{})
		go func() {
			f.startHold(req)
			close(holdDone)
		}()
		select {
		case <-holdDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts = append(f.starts, req)
	return f.err
}

func (f *fakeAir) Stop(context.Context, string, int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops++
	return nil
}

func (f *fakeAir) recordedStarts() []air.StartReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]air.StartReq(nil), f.starts...)
}

func (f *fakeAir) stopCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stops
}

func (f *fakeAir) startedScreen(screenID int) bool {
	for _, req := range f.recordedStarts() {
		if req.ScreenID == screenID {
			return true
		}
	}
	return false
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) Bytes() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]byte(nil), l.b.Bytes()...)
}

func (l *lockedBuffer) String() string {
	return string(l.Bytes())
}

func (l *lockedBuffer) Reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.b.Reset()
}

func testCfg(dir string) config.File {
	return config.File{
		HubBaseURL:    "https://hub.example",
		AgentToken:    "super-secret-token",
		HTTPListen:    "192.168.1.10:8080",
		HTTPSecret:    "0123456789abcdef0123456789abcdef",
		LateThreshold: 2 * time.Second,
		PollInterval:  time.Minute,
		DataDir:       dir,
		Screens:       []config.Screen{{ScreenID: 7, ADBSerial: "192.168.1.21:5555"}},
	}
}

func voxelTestCfg(dir string) config.File {
	return config.File{
		HubBaseURL:    "https://hub.example",
		AgentToken:    "super-secret-token",
		LateThreshold: 2 * time.Second,
		PollInterval:  time.Minute,
		DataDir:       dir,
		BroadcastBin:  "/usr/local/bin/broadcast",
		BroadcastBind: "192.168.1.10",
		FifoDir:       filepath.Join(dir, "fifo"),
		VoxelAPK:      "/opt/voxel.apk",
		Screens:       []config.Screen{{ScreenID: 7, ADBSerial: "192.168.1.21:5555", StreamPort: 8091}},
	}
}

func seedReady(t *testing.T, dir string, id int, rawURL string) {
	t.Helper()
	media := filepath.Join(dir, "media")
	if err := os.MkdirAll(media, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(media, "19"), []byte("ts"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(media, "19.url"), []byte(rawURL), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(media, "19.mime"), []byte("video/mp2t"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = id
}

func pkgAt(start time.Time, mediaID int, screens []int) hub.Package {
	raw := start.UTC().Format(time.RFC3339)
	return hub.Package{
		HeaderETag: `"v1"`,
		Entries: []hub.Entry{{
			Position:        1,
			StartsAt:        &raw,
			DurationSeconds: 30,
			ScreenIDs:       screens,
			Media:           hub.Media{ID: mediaID, URL: "/clip.ts", MimeType: "video/mp2t"},
		}},
	}
}

func newTestAgent(t *testing.T, cfg config.File, h *fakeHub, p *fakePlayer) (*Agent, *lockedBuffer) {
	t.Helper()
	buf := &lockedBuffer{}
	log := slog.New(slog.NewTextHandler(buf, nil))
	a, err := newAgent(cfg, h, p, log)
	if err != nil {
		t.Fatal(err)
	}
	a.probeDeviceKind = func(context.Context, string) (string, error) { return config.DeviceKindTV, nil }
	a.pinStaticDHCP = func(string, string) error { return nil }
	a.setOrientationFn = func(context.Context, string, string) error { return nil }
	t.Cleanup(func() {
		a.stopWorkers()
		a.stopCache()
		a.waitCacheIdle()
	})
	return a, buf
}

func waitTick(t *testing.T, a *Agent) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		a.screenWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("screen workers did not finish")
	}
}

func tickWait(t *testing.T, a *Agent) {
	t.Helper()
	a.tick(context.Background())
	waitTick(t, a)
}

func waitCache(t *testing.T, a *Agent) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		a.cacheMu.Lock()
		running := a.cacheRunning
		a.cacheMu.Unlock()
		if !running {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("cache did not become idle")
}

func TestTickVoxelPathUsesAir(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 9, 2, 2, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	p := &fakePlayer{}
	fa := &fakeAir{}
	a, _ := newTestAgent(t, voxelTestCfg(dir), &fakeHub{}, p)
	a.air = fa
	a.now = func() time.Time { return start }
	a.pkg = ptrPkg(pkgAt(start, 19, []int{7}))
	tickWait(t, a)
	if p.starts != 0 || p.stops != 0 {
		t.Fatalf("player starts=%d stops=%d", p.starts, p.stops)
	}
	if len(fa.starts) != 1 {
		t.Fatalf("air starts=%d", len(fa.starts))
	}
	req := fa.starts[0]
	if req.ScreenID != 7 || req.Port != 8091 || req.MediaID != 19 || req.Duration != 30*time.Second {
		t.Fatalf("start req %+v", req)
	}
	if !a.queue.Played("7:19:2026-09-02T02:00:00Z") {
		t.Fatal("played key missing")
	}
}

func TestTickJoinSecondScreenEnqueuesPlayEvent(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 9, 2, 2, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	cfg := voxelTestCfg(dir)
	cfg.Screens = append(cfg.Screens, config.Screen{ScreenID: 8, ADBSerial: "192.168.1.22:5555", StreamPort: 8091})
	fa := &fakeAir{}
	a, buf := newTestAgent(t, cfg, &fakeHub{}, &fakePlayer{})
	a.air = fa
	a.now = func() time.Time { return start }
	a.pkg = ptrPkg(pkgAt(start, 19, []int{7, 8}))
	tickWait(t, a)
	if len(fa.starts) != 2 {
		t.Fatalf("air starts=%d log=%s", len(fa.starts), buf.String())
	}
	if !a.queue.Played("7:19:2026-09-02T02:00:00Z") || !a.queue.Played("8:19:2026-09-02T02:00:00Z") {
		t.Fatal("join screen play event missing")
	}
}

func TestPromotePackageWhileAirStartBlocks(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 9, 2, 2, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	started := make(chan struct{})
	release := make(chan struct{})
	fa := &fakeAir{startHold: func(air.StartReq) {
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
	}}
	a, _ := newTestAgent(t, voxelTestCfg(dir), &fakeHub{}, &fakePlayer{})
	a.air = fa
	a.now = func() time.Time { return start }
	a.pkg = ptrPkg(pkgAt(start, 19, []int{7}))

	tickDone := make(chan struct{})
	go func() {
		a.tick(context.Background())
		close(tickDone)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("air.Start did not block")
	}

	next := pkgAt(start, 19, []int{7})
	next.HeaderETag = `"v2"`
	promoteDone := make(chan error, 1)
	go func() {
		promoteDone <- a.promotePackage(next)
	}()
	select {
	case err := <-promoteDone:
		if err != nil {
			close(release)
			t.Fatal(err)
		}
	case <-time.After(500 * time.Millisecond):
		close(release)
		<-tickDone
		t.Fatal("promotePackage waited for air.Start")
	}
	close(release)
	select {
	case <-tickDone:
	case <-time.After(2 * time.Second):
		t.Fatal("tick did not finish after Start release")
	}
	waitTick(t, a)
}

func TestTickBlockedStartDoesNotDelaySiblingScreen(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 9, 2, 2, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	cfg := voxelTestCfg(dir)
	cfg.Screens = append(cfg.Screens, config.Screen{ScreenID: 8, ADBSerial: "192.168.1.22:5555", StreamPort: 8092})

	entered7 := make(chan struct{})
	release7 := make(chan struct{})
	var screen7Returned atomic.Bool
	fa := &fakeAir{startHold: func(req air.StartReq) {
		if req.ScreenID != 7 {
			return
		}
		select {
		case <-entered7:
		default:
			close(entered7)
		}
		<-release7
		screen7Returned.Store(true)
	}}
	a, buf := newTestAgent(t, cfg, &fakeHub{}, &fakePlayer{})
	a.air = fa
	a.now = func() time.Time { return start }
	a.pkg = ptrPkg(pkgAt(start, 19, []int{7, 8}))

	tickDone := make(chan struct{})
	go func() {
		a.tick(context.Background())
		close(tickDone)
	}()
	select {
	case <-entered7:
	case <-time.After(2 * time.Second):
		close(release7)
		t.Fatal("screen 7 Start did not block")
	}

	deadline := time.Now().Add(200 * time.Millisecond)
	for !fa.startedScreen(8) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !fa.startedScreen(8) {
		close(release7)
		<-tickDone
		t.Fatalf("screen 8 Start did not occur while screen 7 was blocked log=%s", buf.String())
	}
	if screen7Returned.Load() {
		close(release7)
		<-tickDone
		t.Fatal("screen 7 Start returned before screen 8 Start was recorded")
	}
	close(release7)
	select {
	case <-tickDone:
	case <-time.After(2 * time.Second):
		t.Fatal("tick did not finish after releasing screen 7")
	}
	waitTick(t, a)
	starts := fa.recordedStarts()
	if len(starts) != 2 {
		t.Fatalf("air starts=%d log=%s", len(starts), buf.String())
	}
	if !a.queue.Played("7:19:2026-09-02T02:00:00Z") || !a.queue.Played("8:19:2026-09-02T02:00:00Z") {
		t.Fatal("play event missing after blocked sibling start")
	}
}

func TestLoopSiblingStartHoldDoesNotDelayLaterCovering(t *testing.T) {
	dir := t.TempDir()
	seedReady(t, dir, 19, "/clip.ts")
	start := time.Now().UTC().Truncate(time.Second)
	screen7At := start.Format(time.RFC3339)
	screen8At := start.Add(time.Second).Format(time.RFC3339)
	pkg := hub.Package{
		HeaderETag: `"v1"`,
		Entries: []hub.Entry{
			{Position: 1, StartsAt: &screen7At, DurationSeconds: 30, ScreenIDs: []int{7},
				Media: hub.Media{ID: 19, URL: "/clip.ts", MimeType: "video/mp2t"}},
			{Position: 2, StartsAt: &screen8At, DurationSeconds: 10, ScreenIDs: []int{8},
				Media: hub.Media{ID: 19, URL: "/clip.ts", MimeType: "video/mp2t"}},
		},
	}
	writeDiskPackage(t, dir, pkg)

	entered7 := make(chan struct{})
	release7 := make(chan struct{})
	fa := &fakeAir{startHold: func(req air.StartReq) {
		if req.ScreenID != 7 {
			return
		}
		select {
		case <-entered7:
		default:
			close(entered7)
		}
		<-release7
	}}
	cfg := voxelTestCfg(dir)
	cfg.PollInterval = time.Hour
	cfg.Screens = append(cfg.Screens, config.Screen{ScreenID: 8, ADBSerial: "192.168.1.22:5555", StreamPort: 8092})
	h := &fakeHub{
		cfg:    hub.Config{Screens: []hub.Screen{{ID: 7}, {ID: 8}}},
		pkg:    pkg,
		notMod: true,
		post:   201,
	}
	a, buf := newTestAgent(t, cfg, h, &fakePlayer{})
	a.air = fa

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.loop(ctx) }()

	select {
	case <-entered7:
	case <-time.After(2 * time.Second):
		close(release7)
		cancel()
		<-done
		t.Fatal("screen 7 Start did not block")
	}

	deadline := start.Add(2*time.Second + 500*time.Millisecond)
	for !fa.startedScreen(8) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	started8 := fa.startedScreen(8)
	close(release7)
	cancel()
	<-done
	if !started8 {
		t.Fatalf("screen 8 did not start while screen 7 Start was held log=%s", buf.String())
	}
}

func TestTickReturnsWhileStartBlocked(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 9, 2, 2, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	entered := make(chan struct{})
	release := make(chan struct{})
	fa := &fakeAir{startHold: func(air.StartReq) {
		select {
		case <-entered:
		default:
			close(entered)
		}
		<-release
	}}
	a, _ := newTestAgent(t, voxelTestCfg(dir), &fakeHub{}, &fakePlayer{})
	a.air = fa
	a.now = func() time.Time { return start }
	a.pkg = ptrPkg(pkgAt(start, 19, []int{7}))

	tickDone := make(chan struct{})
	go func() {
		a.tick(context.Background())
		close(tickDone)
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("air.Start did not block")
	}
	select {
	case <-tickDone:
	case <-time.After(200 * time.Millisecond):
		close(release)
		t.Fatal("tick waited for air.Start")
	}
	close(release)
}

func TestTickInFlightStartIsNotDuplicated(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 9, 2, 2, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	entered := make(chan struct{})
	release := make(chan struct{})
	var starts atomic.Int32
	fa := &fakeAir{startHold: func(air.StartReq) {
		starts.Add(1)
		select {
		case <-entered:
		default:
			close(entered)
		}
		<-release
	}}
	a, _ := newTestAgent(t, voxelTestCfg(dir), &fakeHub{}, &fakePlayer{})
	a.air = fa
	a.now = func() time.Time { return start }
	a.pkg = ptrPkg(pkgAt(start, 19, []int{7}))

	go a.tick(context.Background())
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("air.Start did not block")
	}
	secondDone := make(chan struct{})
	go func() {
		a.tick(context.Background())
		close(secondDone)
	}()
	select {
	case <-secondDone:
	case <-time.After(200 * time.Millisecond):
		close(release)
		t.Fatal("second tick waited for in-flight Start")
	}
	time.Sleep(50 * time.Millisecond)
	got := starts.Load()
	close(release)
	if got != 1 {
		t.Fatalf("air.Start calls=%d want 1 while covering is in flight", got)
	}
}

func TestStopCancelsHeldStartWithoutPlayEvent(t *testing.T) {
	dir := t.TempDir()
	seedReady(t, dir, 19, "/clip.ts")
	start := time.Now().UTC().Truncate(time.Second)
	raw := start.Format(time.RFC3339)
	pkg := hub.Package{
		HeaderETag: `"v1"`,
		Entries: []hub.Entry{{
			Position: 1, StartsAt: &raw, DurationSeconds: 1, ScreenIDs: []int{7},
			Media: hub.Media{ID: 19, URL: "/clip.ts", MimeType: "video/mp2t"},
		}},
	}
	writeDiskPackage(t, dir, pkg)
	entered := make(chan struct{})
	release := make(chan struct{})
	fa := &fakeAir{startHold: func(air.StartReq) {
		select {
		case <-entered:
		default:
			close(entered)
		}
		<-release
	}}
	cfg := voxelTestCfg(dir)
	cfg.PollInterval = time.Hour
	h := &fakeHub{
		cfg:    hub.Config{Screens: []hub.Screen{{ID: 7}}},
		pkg:    pkg,
		notMod: true,
		post:   201,
	}
	a, buf := newTestAgent(t, cfg, h, &fakePlayer{})
	a.air = fa

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.loop(ctx) }()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		close(release)
		cancel()
		<-done
		t.Fatal("air.Start did not block")
	}

	deadline := start.Add(1500 * time.Millisecond)
	for fa.stopCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	stops := fa.stopCount()
	played := a.queue.Played("7:19:" + raw)
	close(release)
	cancel()
	<-done
	if stops == 0 {
		t.Fatalf("held start was not stopped after covering ended log=%s", buf.String())
	}
	if played {
		t.Fatal("cancelled start enqueued a play event")
	}
}

func TestLabPlayerHoldDoesNotDelaySiblingSerial(t *testing.T) {
	dir := t.TempDir()
	seedReady(t, dir, 19, "/clip.ts")
	start := time.Now().UTC().Truncate(time.Second)
	firstAt := start.Format(time.RFC3339)
	secondAt := start.Add(time.Second).Format(time.RFC3339)
	pkg := hub.Package{
		HeaderETag: `"v1"`,
		Entries: []hub.Entry{
			{Position: 1, StartsAt: &firstAt, DurationSeconds: 30, ScreenIDs: []int{7},
				Media: hub.Media{ID: 19, URL: "/clip.ts", MimeType: "video/mp2t"}},
			{Position: 2, StartsAt: &secondAt, DurationSeconds: 10, ScreenIDs: []int{8},
				Media: hub.Media{ID: 19, URL: "/clip.ts", MimeType: "video/mp2t"}},
		},
	}
	writeDiskPackage(t, dir, pkg)
	entered := make(chan struct{})
	release := make(chan struct{})
	p := &fakePlayer{startHold: func(serial string) {
		if serial != "192.168.1.21:5555" {
			return
		}
		select {
		case <-entered:
		default:
			close(entered)
		}
		<-release
	}}
	cfg := testCfg(dir)
	cfg.PollInterval = time.Hour
	cfg.Screens = append(cfg.Screens, config.Screen{ScreenID: 8, ADBSerial: "192.168.1.22:5555"})
	h := &fakeHub{
		cfg:    hub.Config{Screens: []hub.Screen{{ID: 7, ADBSerial: "192.168.1.21:5555"}, {ID: 8, ADBSerial: "192.168.1.22:5555"}}},
		pkg:    pkg,
		notMod: true,
		post:   201,
	}
	a, buf := newTestAgent(t, cfg, h, p)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.loop(ctx) }()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		close(release)
		cancel()
		<-done
		t.Fatal("screen 7 player.Start did not block")
	}
	deadline := start.Add(2*time.Second + 500*time.Millisecond)
	for p.startCount() < 1 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	starts := p.startCount()
	close(release)
	cancel()
	<-done
	if starts < 1 {
		t.Fatalf("starts=%d want sibling start while screen 7 held log=%s", starts, buf.String())
	}
}

func TestLoopDrainHoldDoesNotDelayNextCovering(t *testing.T) {
	dir := t.TempDir()
	seedReady(t, dir, 19, "/clip.ts")
	start := time.Now().UTC().Truncate(time.Second)
	firstAt := start.Format(time.RFC3339)
	secondAt := start.Add(3 * time.Second).Format(time.RFC3339)
	pkg := hub.Package{
		HeaderETag: `"v1"`,
		Entries: []hub.Entry{
			{Position: 1, StartsAt: &firstAt, DurationSeconds: 1, ScreenIDs: []int{7},
				Media: hub.Media{ID: 19, URL: "/clip.ts", MimeType: "video/mp2t"}},
			{Position: 2, StartsAt: &secondAt, DurationSeconds: 10, ScreenIDs: []int{7},
				Media: hub.Media{ID: 19, URL: "/clip.ts", MimeType: "video/mp2t"}},
		},
	}
	writeDiskPackage(t, dir, pkg)

	hold := make(chan struct{})
	h := &fakeHub{
		cfg:      hub.Config{Screens: []hub.Screen{{ID: 7, ADBSerial: "192.168.1.21:5555"}}},
		pkg:      pkg,
		notMod:   true,
		post:     201,
		postHold: func() { <-hold },
	}
	p := &fakePlayer{}
	cfg := testCfg(dir)
	cfg.PollInterval = time.Hour
	a, buf := newTestAgent(t, cfg, h, p)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.loop(ctx) }()

	deadline := time.Now().Add(2 * time.Second)
	for p.startCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if p.startCount() == 0 {
		close(hold)
		cancel()
		<-done
		t.Fatal("first covering did not start")
	}

	secondDeadline := start.Add(4*time.Second + 500*time.Millisecond)
	for p.startCount() < 2 && time.Now().Before(secondDeadline) {
		time.Sleep(20 * time.Millisecond)
	}
	starts := p.startCount()
	close(hold)
	cancel()
	<-done
	if starts < 2 {
		t.Fatalf("starts=%d want 2 while play-event POST is held log=%s", starts, buf.String())
	}
}

func TestLoopStartPostsPlayEventOnce(t *testing.T) {
	dir := t.TempDir()
	seedReady(t, dir, 19, "/clip.ts")
	start := time.Now().UTC().Truncate(time.Second)
	pkg := pkgAt(start, 19, []int{7})
	writeDiskPackage(t, dir, pkg)
	h := &fakeHub{
		cfg:    hub.Config{Screens: []hub.Screen{{ID: 7, ADBSerial: "192.168.1.21:5555"}}},
		pkg:    pkg,
		notMod: true,
		post:   201,
	}
	p := &fakePlayer{}
	cfg := testCfg(dir)
	cfg.PollInterval = time.Hour
	a, buf := newTestAgent(t, cfg, h, p)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.loop(ctx) }()

	deadline := time.Now().Add(2 * time.Second)
	for p.startCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if p.startCount() != 1 {
		cancel()
		<-done
		t.Fatalf("start=%d log=%s", p.startCount(), buf.String())
	}
	time.Sleep(300 * time.Millisecond)
	_, media := h.playPosts()
	_, queued, err := a.queue.Peek()
	cancel()
	<-done
	if err != nil {
		t.Fatal(err)
	}
	if len(media) != 0 {
		t.Fatalf("posts=%v want 0 automatic play-event posts", media)
	}
	if !queued {
		t.Fatal("play event must stay queued locally until flush")
	}
}

func TestLoopCommands401PausesAndKeepsPlayback(t *testing.T) {
	dir := t.TempDir()
	seedReady(t, dir, 19, "/clip.ts")
	start := time.Now().UTC().Truncate(time.Second)
	pkg := pkgAt(start, 19, []int{7})
	writeDiskPackage(t, dir, pkg)
	h := &fakeHub{
		cfg:         hub.Config{Screens: []hub.Screen{{ID: 7, ADBSerial: "192.168.1.21:5555"}}},
		pkg:         pkg,
		post:        201,
		fetchCmdErr: hub.ErrUnauthorized,
	}
	p := &fakePlayer{}
	cfg := testCfg(dir)
	cfg.PollInterval = 50 * time.Millisecond
	a, buf := newTestAgent(t, cfg, h, p)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.loop(ctx) }()

	deadline := time.Now().Add(2 * time.Second)
	for p.startCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if p.startCount() != 1 {
		cancel()
		<-done
		t.Fatalf("playback did not continue after 401 log=%s", buf.String())
	}
	deadline = time.Now().Add(time.Second)
	for !a.isReportPaused() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !a.isReportPaused() {
		cancel()
		<-done
		t.Fatal("commands 401 did not pause reporting")
	}
	_, media := h.playPosts()
	cancel()
	<-done
	if len(media) != 0 {
		t.Fatalf("posts=%v want 0 automatic play-event posts", media)
	}
}

func TestLoopPackageErrorDrainDoesNotBlockCovering(t *testing.T) {
	dir := t.TempDir()
	seedReady(t, dir, 19, "/clip.ts")
	start := time.Now().UTC().Truncate(time.Second)
	pkg := pkgAt(start, 19, []int{7})
	writeDiskPackage(t, dir, pkg)
	hold := make(chan struct{})
	h := &fakeHub{
		cfg:     hub.Config{Screens: []hub.Screen{{ID: 7, ADBSerial: "192.168.1.21:5555"}}},
		pkg:     pkg,
		post:    201,
		cmdHold: hold,
	}
	p := &fakePlayer{}
	cfg := testCfg(dir)
	cfg.PollInterval = time.Hour
	a, buf := newTestAgent(t, cfg, h, p)
	ev := report.Event{ScreenID: 7, MediaAssetID: 19, StartedAt: start}
	if err := a.queue.Enqueue(ev, "7:19:queued"); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.loop(ctx) }()

	deadline := time.Now().Add(1500 * time.Millisecond)
	for (p.startCount() == 0 || h.commandStarts() == 0) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	started := p.startCount()
	held := h.commandStarts()
	completed := h.commandFetches()
	close(hold)
	time.Sleep(200 * time.Millisecond)
	_, media := h.playPosts()
	_, queued, err := a.queue.Peek()
	cancel()
	<-done
	if err != nil {
		t.Fatal(err)
	}
	if held == 0 {
		t.Fatalf("command poll did not start while covering from disk package log=%s", buf.String())
	}
	if completed != 0 {
		t.Fatalf("command poll completed while held fetches=%d", completed)
	}
	if started != 1 {
		t.Fatalf("starts=%d want 1 while command poll is held log=%s", started, buf.String())
	}
	if len(media) != 0 {
		t.Fatalf("queued event posted automatically: posts=%v", media)
	}
	if !queued {
		t.Fatal("queued event must stay local until flush")
	}
}

func TestTickSameMediaReopenEnqueuesNewStartsAt(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 9, 2, 2, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	firstRaw := start.Format(time.RFC3339)
	secondRaw := start.Add(10 * time.Second).Format(time.RFC3339)
	pkg := hub.Package{
		HeaderETag: `"v1"`,
		Entries: []hub.Entry{
			{Position: 1, StartsAt: &firstRaw, DurationSeconds: 10, ScreenIDs: []int{7}, Media: hub.Media{ID: 19, URL: "/clip.ts", MimeType: "video/mp2t"}},
			{Position: 2, StartsAt: &secondRaw, DurationSeconds: 10, ScreenIDs: []int{7}, Media: hub.Media{ID: 19, URL: "/clip.ts", MimeType: "video/mp2t"}},
		},
	}
	fa := &fakeAir{}
	a, buf := newTestAgent(t, voxelTestCfg(dir), &fakeHub{}, &fakePlayer{})
	a.air = fa
	now := start
	a.now = func() time.Time { return now }
	a.pkg = ptrPkg(pkg)
	tickWait(t, a)
	now = start.Add(10 * time.Second)
	tickWait(t, a)
	if len(fa.starts) != 2 {
		t.Fatalf("air starts=%d log=%s", len(fa.starts), buf.String())
	}
	if fa.starts[1].CoverKey != "7:19:"+secondRaw {
		t.Fatalf("reopen cover=%q", fa.starts[1].CoverKey)
	}
	if !a.queue.Played("7:19:" + secondRaw) {
		t.Fatal("reopen play event missing")
	}
}

func TestTickHubWiringStartsAirWithoutYAMLScreens(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 9, 2, 2, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	cfg := voxelTestCfg(dir)
	cfg.Screens = nil
	fa := &fakeAir{}
	a, buf := newTestAgent(t, cfg, &fakeHub{}, &fakePlayer{})
	a.air = fa
	a.now = func() time.Time { return start }
	a.pkg = ptrPkg(pkgAt(start, 19, []int{7}))
	a.hubCfg = &hub.Config{Screens: []hub.Screen{
		{ID: 7, ADBSerial: "192.168.33.182:5555", MAC: "78:53:33:4b:2c:29", StreamPort: 8091},
	}}
	tickWait(t, a)
	if len(fa.starts) != 1 {
		t.Fatalf("air starts=%d log=%s", len(fa.starts), buf.String())
	}
	req := fa.starts[0]
	if req.ScreenID != 7 || req.Port != 8091 || req.Serial != "192.168.33.182:5555" || req.MediaID != 19 {
		t.Fatalf("start req %+v", req)
	}
	if !a.queue.Played("7:19:2026-09-02T02:00:00Z") {
		t.Fatal("played key missing")
	}
}

func TestStreamURLUsesHubWiringWithoutYAMLScreens(t *testing.T) {
	cfg := voxelTestCfg(t.TempDir())
	cfg.Screens = nil
	a, _ := newTestAgent(t, cfg, &fakeHub{}, &fakePlayer{})
	a.hubCfg = &hub.Config{Screens: []hub.Screen{
		{ID: 7, ADBSerial: "192.168.33.182:5555", StreamPort: 8091},
	}}
	u, ok := a.streamURL(7)
	if !ok || u != "http://192.168.1.10:8091/" {
		t.Fatalf("stream url %q ok=%v", u, ok)
	}
	if got := a.air.(*air.Controller).StreamURL(7); got != u {
		t.Fatalf("controller stream url %q want %q", got, u)
	}
}

func TestTickStartsAndDoesNotRepeat(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 9, 2, 2, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	h := &fakeHub{post: 201}
	p := &fakePlayer{}
	a, buf := newTestAgent(t, testCfg(dir), h, p)
	a.now = func() time.Time { return start }
	a.pkg = ptrPkg(pkgAt(start, 19, []int{7}))
	tickWait(t, a)
	if p.starts != 1 || p.stops != 0 {
		t.Fatalf("starts %d stops %d", p.starts, p.stops)
	}
	if p.urls[0] != "http://192.168.1.10:8080/m/0123456789abcdef0123456789abcdef/19" {
		t.Fatalf("url %s", p.urls[0])
	}
	if !a.queue.Played("7:19:2026-09-02T02:00:00Z") {
		t.Fatal("played key missing")
	}
	tickWait(t, a)
	if p.starts != 1 {
		t.Fatalf("repeated start %d", p.starts)
	}
	if bytes.Contains(buf.Bytes(), []byte("super-secret-token")) || bytes.Contains(buf.Bytes(), []byte(a.cfg.HTTPSecret)) {
		t.Fatal("secret logged")
	}
}

func TestMediaURLUsesHTTPPublic(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 9, 2, 2, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	cfg := testCfg(dir)
	cfg.HTTPListen = "0.0.0.0:8080"
	cfg.HTTPPublic = "10.0.0.8:8080"
	p := &fakePlayer{}
	a, _ := newTestAgent(t, cfg, &fakeHub{}, p)
	a.now = func() time.Time { return start }
	a.pkg = ptrPkg(pkgAt(start, 19, []int{7}))
	tickWait(t, a)
	if len(p.urls) != 1 || p.urls[0] != "http://10.0.0.8:8080/m/0123456789abcdef0123456789abcdef/19" {
		t.Fatalf("url %v", p.urls)
	}
}

func TestFailedStartRetriesInsideWindow(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 9, 2, 2, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	p := &fakePlayer{err: errors.New("http://192.168.1.10:8080/m/0123456789abcdef0123456789abcdef/19 boom")}
	a, buf := newTestAgent(t, testCfg(dir), &fakeHub{}, p)
	a.now = func() time.Time { return start }
	a.pkg = ptrPkg(pkgAt(start, 19, []int{7}))
	tickWait(t, a)
	if p.starts != 1 || p.stops != 1 {
		t.Fatalf("starts %d stops %d", p.starts, p.stops)
	}
	if a.queue.Played("7:19:2026-09-02T02:00:00Z") {
		t.Fatal("failed start was marked played")
	}
	p.err = nil
	tickWait(t, a)
	if p.starts != 2 {
		t.Fatalf("starts %d", p.starts)
	}
	if bytes.Contains(buf.Bytes(), []byte(a.cfg.HTTPSecret)) {
		t.Fatal("secret logged")
	}
}

func TestRestartMidClipDoesNotResume(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 9, 2, 2, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	p := &fakePlayer{}
	a, _ := newTestAgent(t, testCfg(dir), &fakeHub{}, p)
	a.now = func() time.Time { return start.Add(5 * time.Second) }
	a.pkg = ptrPkg(pkgAt(start, 19, []int{7}))
	tickWait(t, a)
	if p.starts != 0 {
		t.Fatalf("resumed mid clip starts=%d", p.starts)
	}
}

func TestPlayedFileBlocksStart(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 9, 2, 2, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	if err := os.WriteFile(filepath.Join(dir, "played.json"), []byte(`["7:19:2026-09-02T02:00:00Z"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	p := &fakePlayer{}
	a, _ := newTestAgent(t, testCfg(dir), &fakeHub{}, p)
	a.now = func() time.Time { return start }
	a.pkg = ptrPkg(pkgAt(start, 19, []int{7}))
	tickWait(t, a)
	if p.starts != 0 {
		t.Fatal("started despite played.json")
	}
}

func TestEmptyPackageStops(t *testing.T) {
	dir := t.TempDir()
	p := &fakePlayer{}
	a, _ := newTestAgent(t, testCfg(dir), &fakeHub{}, p)
	a.onScreen = map[int]schedule.Key{7: {ScreenID: 7, MediaID: 19, StartsAt: "2026-09-02T02:00:00Z"}}
	a.pkg = &hub.Package{}
	tickWait(t, a)
	if p.stops != 1 {
		t.Fatalf("stops %d", p.stops)
	}
}

func TestHubConfigBlocksUnlistedScreen(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 9, 2, 2, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	p := &fakePlayer{}
	a, _ := newTestAgent(t, testCfg(dir), &fakeHub{}, p)
	a.now = func() time.Time { return start }
	a.pkg = ptrPkg(pkgAt(start, 19, []int{7}))
	a.hubCfg = &hub.Config{Screens: []hub.Screen{{ID: 8, Name: "Other", Orientation: "portrait"}}}
	tickWait(t, a)
	tickWait(t, a)
	if p.starts != 0 {
		t.Fatal("played a screen absent from hub config")
	}
}

func TestNoStoredConfigUsesLocalMap(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 9, 2, 2, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	p := &fakePlayer{}
	a, _ := newTestAgent(t, testCfg(dir), &fakeHub{}, p)
	a.now = func() time.Time { return start }
	a.pkg = ptrPkg(pkgAt(start, 19, []int{7}))
	tickWait(t, a)
	if p.starts != 1 {
		t.Fatal("local screen did not play")
	}
}

func TestPoll401DoesNotReplacePackage(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"entries":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	seedReady(t, dir, 19, "/clip.ts")
	h := &fakeHub{cfgErr: hub.ErrUnauthorized}
	a, buf := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	a.poll(context.Background())
	body, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil || string(body) != `{"entries":[]}` {
		t.Fatalf("package %s err %v", body, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "media", "19")); err != nil {
		t.Fatal(err)
	}
	if !a.reportPaused {
		t.Fatal("reporter not paused")
	}
	if bytes.Contains(buf.Bytes(), []byte("super-secret-token")) {
		t.Fatal("token logged")
	}
}

func TestApplyTVMonitorFromPoll(t *testing.T) {
	dir := t.TempDir()
	h := &fakeHub{cfg: hub.Config{
		StationID: 1,
		TVMonitor: &hub.TVMonitor{
			HealthIntervalSeconds:     45,
			AutoRestartWhenNotPlaying: false,
			TelemetryIntervalSeconds:  90,
		},
	}}
	a, _ := newTestAgent(t, voxelTestCfg(dir), h, &fakePlayer{})
	a.poll(context.Background())
	if a.telemetryInterval != 90*time.Second {
		t.Fatalf("telemetry=%v", a.telemetryInterval)
	}
}

func TestApplyTVMonitorDefaultsWithoutHubBlock(t *testing.T) {
	dir := t.TempDir()
	a, _ := newTestAgent(t, voxelTestCfg(dir), &fakeHub{cfg: hub.Config{StationID: 1}}, &fakePlayer{})
	a.applyTVMonitor(hub.Config{})
	if a.telemetryInterval != 60*time.Second {
		t.Fatalf("telemetry=%v", a.telemetryInterval)
	}
}

func TestPollFailureKeepsMedia(t *testing.T) {
	dir := t.TempDir()
	seedReady(t, dir, 19, "/clip.ts")
	h := &fakeHub{pkgErr: errors.New("timeout")}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	a.poll(context.Background())
	if _, err := os.Stat(filepath.Join(dir, "media", "19")); err != nil {
		t.Fatal(err)
	}
}

func TestPollPackageErrorReconcilesExistingPackageAndRunsAfterPoll(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/clip-105.ts" {
			hits.Add(1)
			_, _ = w.Write([]byte("ts-105"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	dir := t.TempDir()
	start := time.Date(2026, 12, 18, 5, 0, 0, 0, time.UTC)
	raw := start.UTC().Format(time.RFC3339)
	diskPkg := hub.Package{
		HeaderETag: `"disk-v1"`,
		Entries: []hub.Entry{{
			Position:        1,
			StartsAt:        &raw,
			DurationSeconds: 30,
			ScreenIDs:       []int{7},
			Media:           hub.Media{ID: 105, URL: "/clip-105.ts", MimeType: "video/mp2t"},
		}},
	}
	pkgBytes, err := json.Marshal(diskPkg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.json"), pkgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	h := &fakeHub{
		cfg:    hub.Config{StationID: 1},
		pkgErr: errors.New("context deadline exceeded"),
		post:   201,
		commands: []hub.Command{{
			ID: "cmd_err_1", ScreenID: 7, Type: "restart_stream", IssuedAt: "2026-12-18T05:00:00Z",
		}},
	}
	a, _ := newTestAgent(t, cfg, h, &fakePlayer{})

	ev := report.Event{ScreenID: 7, MediaAssetID: 105, StartedAt: start}
	if err := a.queue.Enqueue(ev, "7:105:2026-12-18T05:00:00Z"); err != nil {
		t.Fatal(err)
	}

	a.poll(context.Background())
	a.drain(context.Background())
	waitCache(t, a)

	if !a.cache.Ready(105, "/clip-105.ts") {
		t.Fatal("missing cache item must still reconcile when FetchPackage fails with a loaded package")
	}
	if hits.Load() != 1 {
		t.Fatalf("download hits=%d want 1", hits.Load())
	}
	if len(h.posts) != 1 || h.posts[0] != 201 {
		t.Fatalf("play event drain did not run on FetchPackage error: posts=%v", h.posts)
	}
	if h.commandFetches() != 0 {
		t.Fatalf("poll fetched commands=%d; command poll belongs to pollLoop", h.commandFetches())
	}
}

func TestPollPackageErrorWithoutPackageRunsAfterPollAndKeepsMedia(t *testing.T) {
	dir := t.TempDir()
	seedReady(t, dir, 19, "/clip.ts")
	h := &fakeHub{
		pkgErr: errors.New("timeout"),
		post:   201,
		commands: []hub.Command{{
			ID: "cmd_nopkg", ScreenID: 7, Type: "wake", IssuedAt: "2026-12-18T05:00:00Z",
		}},
	}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	ev := report.Event{ScreenID: 7, MediaAssetID: 19, StartedAt: time.Now().UTC()}
	if err := a.queue.Enqueue(ev, "7:19:2026-12-18T05:00:00Z"); err != nil {
		t.Fatal(err)
	}

	a.poll(context.Background())
	a.drain(context.Background())

	if _, err := os.Stat(filepath.Join(dir, "media", "19")); err != nil {
		t.Fatalf("existing media deleted without loaded package: %v", err)
	}
	if len(h.posts) != 1 || h.posts[0] != 201 {
		t.Fatalf("drain did not run: posts=%v", h.posts)
	}
	if h.commandFetches() != 0 {
		t.Fatalf("poll fetched commands=%d; command poll belongs to pollLoop", h.commandFetches())
	}
}

func TestLoopStartupReconcilesDiskPackageWithoutBlockingTelemetry(t *testing.T) {
	dlStarted := make(chan struct{}, 1)
	dlRelease := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/clip-108.ts" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		select {
		case dlStarted <- struct{}{}:
		default:
		}
		select {
		case <-dlRelease:
			_, _ = w.Write([]byte("ts-108"))
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	start := time.Date(2026, 12, 18, 5, 0, 0, 0, time.UTC)
	raw := start.UTC().Format(time.RFC3339)
	diskPkg := hub.Package{
		HeaderETag: `"disk-startup"`,
		Entries: []hub.Entry{{
			Position:        1,
			StartsAt:        &raw,
			DurationSeconds: 30,
			ScreenIDs:       []int{7},
			Media:           hub.Media{ID: 108, URL: "/clip-108.ts", MimeType: "video/mp2t"},
		}},
	}
	pkgBytes, err := json.Marshal(diskPkg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.json"), pkgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	cfg.PollInterval = time.Hour
	hold := make(chan struct{})
	h := &fakeHub{pkgErr: errors.New("hub package timeout"), cfgHold: hold}
	a, _ := newTestAgent(t, cfg, h, &fakePlayer{})
	a.telemetryInterval = 20 * time.Millisecond
	a.reachableFn = func(context.Context, string) bool { return false }
	a.tvStatusFn = func(context.Context, string) (tv.Status, error) {
		return tv.Status{}, errors.New("offline")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.loop(ctx) }()

	// Startup must begin reconciling the disk package immediately.
	select {
	case <-dlStarted:
	case <-time.After(2 * time.Second):
		close(hold)
		close(dlRelease)
		cancel()
		<-done
		t.Fatal("startup did not reconcile disk package")
	}

	// Quiet poll must not post telemetry while startup reconcile waits on download.
	time.Sleep(200 * time.Millisecond)
	if h.telemetryPosts() != 0 {
		close(hold)
		close(dlRelease)
		cancel()
		<-done
		t.Fatalf("telemetry posts=%d during startup reconcile; want 0", h.telemetryPosts())
	}

	close(hold)
	close(dlRelease)
	readyDeadline := time.After(2 * time.Second)
	for !a.cache.Ready(108, "/clip-108.ts") {
		select {
		case <-readyDeadline:
			cancel()
			<-done
			t.Fatal("disk package media did not become ready after download released")
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}

	cancel()
	<-done
}

func TestPollNotModifiedRetriesMissingCache(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte("ts-bytes"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	start := time.Date(2026, 12, 11, 10, 27, 44, 0, time.UTC)
	h := &fakeHub{pkg: pkgAt(start, 52, []int{7})}
	a, _ := newTestAgent(t, cfg, h, &fakePlayer{})

	a.poll(context.Background())
	waitCache(t, a)
	if a.cache.Ready(52, "/clip.ts") {
		t.Fatal("first poll download should have failed")
	}
	if a.currentPackage() != nil {
		t.Fatal("failed download must leave the new package pending")
	}

	h.notMod = true
	a.poll(context.Background())
	waitCache(t, a)
	if !a.cache.Ready(52, "/clip.ts") {
		t.Fatal("304 poll must retry missing media")
	}
	if a.currentPackage() == nil {
		t.Fatal("package must become current after missing media is ready")
	}
	body, err := os.ReadFile(filepath.Join(dir, "media", "52"))
	if err != nil || string(body) != "ts-bytes" {
		t.Fatalf("body %q err %v", body, err)
	}
	if hits.Load() < 2 {
		t.Fatalf("hits=%d want retry", hits.Load())
	}
}

func TestPollNotModifiedSkipsReadyCache(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("ts-bytes"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	start := time.Date(2026, 12, 11, 10, 27, 44, 0, time.UTC)
	h := &fakeHub{pkg: pkgAt(start, 52, []int{7})}
	a, _ := newTestAgent(t, cfg, h, &fakePlayer{})
	a.poll(context.Background())
	waitCache(t, a)
	if !a.cache.Ready(52, "/clip.ts") {
		t.Fatal("seed download")
	}
	before := hits.Load()

	h.notMod = true
	a.poll(context.Background())
	waitCache(t, a)
	if hits.Load() != before {
		t.Fatalf("ready media re-downloaded: hits %d→%d", before, hits.Load())
	}
}

func TestMediaItemsKeepsBlobsIgnoredBySchedule(t *testing.T) {
	dir := t.TempDir()
	cfg := testCfg(dir)
	a, _ := newTestAgent(t, cfg, &fakeHub{}, &fakePlayer{})
	const rawURL = "http://10.11.0.2:9000/media/Umnye%20vesy.ts?X-Amz-Signature=abc"
	a.pkg = &hub.Package{Entries: []hub.Entry{{
		Position:        1,
		StartsAt:        nil, // ignored by schedule.ParseEntry
		DurationSeconds: 30,
		ScreenIDs:       []int{23},
		Media:           hub.Media{ID: 108, URL: rawURL, MimeType: "video/mp2t"},
	}}}
	items := a.mediaItems()
	if len(items) != 1 || items[0].ID != 108 || items[0].URL != rawURL {
		t.Fatalf("mediaItems=%+v want id 108 kept despite nil starts_at", items)
	}
	if len(a.entries()) != 0 {
		t.Fatal("schedule entries must still ignore nil starts_at")
	}
}

func TestReconcileDoesNotPruneMediaWithIgnoredStartsAt(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("ts-bytes"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	start := time.Date(2026, 12, 18, 2, 34, 0, 0, time.UTC)
	raw := start.UTC().Format(time.RFC3339)
	const url105 = "/Hleb.ts"
	const url108 = "/Umnye%20vesy.ts"
	h := &fakeHub{pkg: hub.Package{
		HeaderETag: `"v-flap"`,
		Entries: []hub.Entry{
			{Position: 1, StartsAt: &raw, DurationSeconds: 30, ScreenIDs: []int{23},
				Media: hub.Media{ID: 95, URL: "/ok.ts", MimeType: "video/mp2t"}},
			{Position: 2, StartsAt: &raw, DurationSeconds: 30, ScreenIDs: []int{23},
				Media: hub.Media{ID: 105, URL: url105, MimeType: "video/mp2t"}},
			{Position: 3, StartsAt: &raw, DurationSeconds: 30, ScreenIDs: []int{23},
				Media: hub.Media{ID: 108, URL: url108, MimeType: "video/mp2t"}},
		},
	}}
	a, _ := newTestAgent(t, cfg, h, &fakePlayer{})
	a.poll(context.Background())
	waitCache(t, a)
	for _, idURL := range []struct {
		id  int
		url string
	}{{95, "/ok.ts"}, {105, url105}, {108, url108}} {
		if !a.cache.Ready(idURL.id, idURL.url) {
			t.Fatalf("media %d not ready after download", idURL.id)
		}
	}

	// Playlist regen drops starts_at on 105/108 — schedule ignores them, but
	// cache must keep the blobs (old mediaItems() + deleteMissing pruned them).
	h.pkg = hub.Package{
		HeaderETag: `"v-flap-2"`,
		Entries: []hub.Entry{
			{Position: 1, StartsAt: &raw, DurationSeconds: 30, ScreenIDs: []int{23},
				Media: hub.Media{ID: 95, URL: "/ok.ts", MimeType: "video/mp2t"}},
			{Position: 2, StartsAt: nil, DurationSeconds: 30, ScreenIDs: []int{23},
				Media: hub.Media{ID: 105, URL: url105, MimeType: "video/mp2t"}},
			{Position: 3, StartsAt: nil, DurationSeconds: 0, ScreenIDs: []int{23},
				Media: hub.Media{ID: 108, URL: url108, MimeType: "video/mp2t"}},
		},
	}
	h.notMod = false
	before := hits.Load()
	a.poll(context.Background())
	waitCache(t, a)
	if !a.cache.Ready(105, url105) || !a.cache.Ready(108, url108) {
		t.Fatal("ignored schedule rows must not deleteMissing cached media")
	}
	if !a.cache.Ready(95, "/ok.ts") {
		t.Fatal("unrelated ready media lost")
	}
	if hits.Load() != before {
		t.Fatalf("ready media re-fetched after starts_at drop: hits %d→%d", before, hits.Load())
	}
}

func TestConcurrentDrainPostsEachEventOnce(t *testing.T) {
	dir := t.TempDir()
	var started atomic.Int32
	firstPost := make(chan struct{})
	releaseFirst := make(chan struct{})
	h := &fakeHub{post: 201}
	h.postHold = func() {
		if started.Add(1) == 1 {
			close(firstPost)
			<-releaseFirst
		}
	}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	first := report.Event{ScreenID: 7, MediaAssetID: 19, StartedAt: time.Date(2026, 9, 2, 2, 0, 1, 0, time.UTC)}
	second := report.Event{ScreenID: 7, MediaAssetID: 20, StartedAt: time.Date(2026, 9, 2, 2, 0, 31, 0, time.UTC)}
	if err := a.queue.Enqueue(first, "7:19:2026-09-02T02:00:01Z"); err != nil {
		t.Fatal(err)
	}
	if err := a.queue.Enqueue(second, "7:20:2026-09-02T02:00:31Z"); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	for i := 0; i < 2; i++ {
		go func() {
			defer wg.Done()
			a.drain(context.Background())
		}()
	}

	select {
	case <-firstPost:
	case <-time.After(2 * time.Second):
		t.Fatal("drain did not post the first event")
	}
	// Give a concurrent drain time to Peek/Post the same head while the
	// first POST is still in flight. After drain is serialized this window
	// simply expires and the second drain waits.
	deadline := time.Now().Add(100 * time.Millisecond)
	for time.Now().Before(deadline) {
		_, media := h.playPosts()
		if len(media) > 0 {
			break
		}
		if started.Load() > 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(releaseFirst)

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("concurrent drain hung")
	}

	_, media := h.playPosts()
	counts := map[int]int{}
	for _, id := range media {
		counts[id]++
	}
	if counts[19] != 1 || counts[20] != 1 || len(media) != 2 {
		t.Fatalf("posted media %v, want each of 19 and 20 once", media)
	}
	_, ok, err := a.queue.Peek()
	if err != nil || ok {
		t.Fatalf("queue leftover ok=%v err=%v", ok, err)
	}
}

func TestDrainDrops404AndKeepsNetworkError(t *testing.T) {
	dir := t.TempDir()
	h := &fakeHub{post: 404}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	ev := report.Event{ScreenID: 7, MediaAssetID: 19, StartedAt: time.Date(2026, 9, 2, 2, 0, 1, 0, time.UTC)}
	if err := a.queue.Enqueue(ev, "7:19:2026-09-02T02:00:00Z"); err != nil {
		t.Fatal(err)
	}
	a.drain(context.Background())
	_, ok, err := a.queue.Peek()
	if err != nil || ok {
		t.Fatalf("404 kept the event ok=%v err=%v", ok, err)
	}

	h.post = 0
	if err := a.queue.Enqueue(ev, "7:19:2026-09-02T02:00:00Z"); err != nil {
		t.Fatal(err)
	}
	a.drain(context.Background())
	_, ok, err = a.queue.Peek()
	if err != nil || !ok {
		t.Fatalf("network error dropped the event ok=%v err=%v", ok, err)
	}
}

type fakeCmdExec struct {
	mu    sync.Mutex
	runs  []hub.Command
	hold  <-chan struct{}
	start chan struct{}
}

func (f *fakeCmdExec) Run(_ context.Context, cmd hub.Command) hub.CommandResult {
	if f.start != nil {
		select {
		case f.start <- struct{}{}:
		default:
		}
	}
	if f.hold != nil {
		<-f.hold
	}
	f.mu.Lock()
	f.runs = append(f.runs, cmd)
	f.mu.Unlock()
	return hub.CommandResult{CommandID: cmd.ID, OK: true, FinishedAt: time.Now().UTC()}
}

func TestPollRunsCommandsAndPostsResults(t *testing.T) {
	dir := t.TempDir()
	h := &fakeHub{
		cfg: hub.Config{StationID: 1},
		pkg: pkgAt(time.Now(), 19, []int{7}),
		commands: []hub.Command{{
			ID: "cmd_1", ScreenID: 7, Type: "restart_stream", IssuedAt: "2026-10-09T11:01:00Z",
		}},
	}
	exec := &fakeCmdExec{}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	a.cmdExec = exec
	a.pollCommands(context.Background())
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		exec.mu.Lock()
		runs := len(exec.runs)
		exec.mu.Unlock()
		h.mu.Lock()
		results := len(h.commandResults)
		h.mu.Unlock()
		if runs == 1 && results == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	exec.mu.Lock()
	runs := append([]hub.Command(nil), exec.runs...)
	exec.mu.Unlock()
	h.mu.Lock()
	posted := append([]hub.CommandResult(nil), h.commandResults...)
	h.mu.Unlock()
	if len(runs) != 1 || runs[0].ID != "cmd_1" {
		t.Fatalf("runs %+v", runs)
	}
	if len(posted) != 1 || !posted[0].OK {
		t.Fatalf("results %+v", posted)
	}
}

func stationFetch(id string) hub.Command {
	return hub.Command{ID: id, Type: "fetch_screens", ScreenAbsent: true}
}

func leaseLine() []byte {
	return []byte("0 aa:bb:cc:dd:ee:ff 192.168.1.10 living-room-tv *\n")
}

func TestFetchScreensDoesNotRunScreenExecutor(t *testing.T) {
	dir := t.TempDir()
	h := &fakeHub{}
	exec := &fakeCmdExec{}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	a.cmdExec = exec
	a.now = func() time.Time { return time.Date(2026, 10, 13, 14, 0, 3, 0, time.UTC) }
	reads := 0
	a.leaseFile.Read = func(string) ([]byte, error) {
		reads++
		return leaseLine(), nil
	}
	raw := []byte(`{"commands":[{"id":"cmd_fetch","screen_id":null,"type":"fetch_screens","params":{},"issued_at":"2026-10-13T14:00:00Z"},{"id":"cmd_unknown","screen_id":7,"type":"nope","issued_at":"2026-10-13T14:00:00Z"}]}`)
	var resp hub.CommandsResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err)
	}
	a.runCommands(context.Background(), resp.Commands)
	exec.mu.Lock()
	runs := append([]hub.Command(nil), exec.runs...)
	exec.mu.Unlock()
	if len(runs) != 1 || runs[0].ID != "cmd_unknown" || runs[0].Type != "nope" {
		t.Fatalf("runs %+v", runs)
	}
	if reads != 1 {
		t.Fatalf("reads %d", reads)
	}
	h.mu.Lock()
	posted := append([]hub.CommandResult(nil), h.commandResults...)
	h.mu.Unlock()
	if len(posted) != 2 || !posted[0].OK || posted[0].Result == nil || len(posted[0].Result.Screens) != 1 {
		t.Fatalf("%+v", posted)
	}
	if posted[0].Result.Screens[0].MACAddress != "aa:bb:cc:dd:ee:ff" || posted[0].Result.Screens[0].IPAddress != "192.168.1.10" {
		t.Fatalf("%+v", posted[0].Result.Screens)
	}
	if !a.commandAlreadyDone("cmd_fetch") {
		t.Fatal("successful fetch was not marked delivered")
	}
}

func TestFetchScreensEnsuresVoxelAPK(t *testing.T) {
	dir := t.TempDir()
	h := &fakeHub{}
	cfg := voxelTestCfg(dir)
	a, _ := newTestAgent(t, cfg, h, &fakePlayer{})
	a.cmdExec = &fakeCmdExec{}
	a.leaseFile.Read = func(string) ([]byte, error) { return leaseLine(), nil }
	var seenIP, seenAPK string
	a.ensureDiscoveredTV = func(ctx context.Context, ip, apk string) error {
		seenIP, seenAPK = ip, apk
		return errors.New("adb unreachable")
	}
	a.runCommands(context.Background(), []hub.Command{stationFetch("cmd_apk")})
	if seenIP != "192.168.1.10" || seenAPK != cfg.VoxelAPK {
		t.Fatalf("ip=%q apk=%q", seenIP, seenAPK)
	}
	h.mu.Lock()
	posted := append([]hub.CommandResult(nil), h.commandResults...)
	h.mu.Unlock()
	if len(posted) != 1 || !posted[0].OK || posted[0].Result == nil {
		t.Fatalf("ensure failure must not fail fetch: %+v", posted)
	}
	if !a.commandAlreadyDone("cmd_apk") {
		t.Fatal("fetch should still be marked done")
	}
}

func TestFetchScreensSkipsNonAndroidTV(t *testing.T) {
	dir := t.TempDir()
	h := &fakeHub{}
	cfg := voxelTestCfg(dir)
	a, buf := newTestAgent(t, cfg, h, &fakePlayer{})
	a.cmdExec = &fakeCmdExec{}
	a.leaseFile.Read = func(string) ([]byte, error) {
		return []byte("0 aa:bb:cc:dd:ee:01 192.168.33.182 living-room *\n0 11:22:33:44:55:66 192.168.33.168 router *\n"), nil
	}
	var ensured []string
	var pinned []string
	a.probeDeviceKind = func(ctx context.Context, ip string) (string, error) {
		if ip == "192.168.33.182" {
			return config.DeviceKindTV, nil
		}
		return "", nil
	}
	a.pinStaticDHCP = func(mac, ip string) error {
		pinned = append(pinned, mac+" "+ip)
		return nil
	}
	a.ensureDiscoveredTV = func(ctx context.Context, ip, apk string) error {
		ensured = append(ensured, ip)
		return nil
	}
	a.runCommands(context.Background(), []hub.Command{stationFetch("cmd_filter")})
	h.mu.Lock()
	posted := append([]hub.CommandResult(nil), h.commandResults...)
	h.mu.Unlock()
	if len(posted) != 1 || !posted[0].OK || posted[0].Result == nil || len(posted[0].Result.Screens) != 1 {
		t.Fatalf("%+v", posted)
	}
	got := posted[0].Result.Screens[0]
	if got.IPAddress != "192.168.33.182" || got.MACAddress != "aa:bb:cc:dd:ee:01" {
		t.Fatalf("%+v", got)
	}
	if got.DeviceKind != config.DeviceKindTV {
		t.Fatalf("device_kind=%q", got.DeviceKind)
	}
	if len(ensured) != 1 || ensured[0] != "192.168.33.182" {
		t.Fatalf("ensured %v", ensured)
	}
	if len(pinned) != 1 || pinned[0] != "aa:bb:cc:dd:ee:01 192.168.33.182" {
		t.Fatalf("pinned %v", pinned)
	}
	if strings.Contains(buf.String(), "192.168.33.168") && strings.Contains(buf.String(), "ensure voxel apk") {
		t.Fatalf("router was treated as a tv: %s", buf.String())
	}
	if !strings.Contains(buf.String(), "skip non-android-tv") || !strings.Contains(buf.String(), "192.168.33.168") {
		t.Fatalf("log %s", buf.String())
	}
}

func TestFetchScreensSkipsEnsureWithoutVoxelAPK(t *testing.T) {
	dir := t.TempDir()
	h := &fakeHub{}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	a.cmdExec = &fakeCmdExec{}
	a.leaseFile.Read = func(string) ([]byte, error) { return leaseLine(), nil }
	called := false
	a.ensureDiscoveredTV = func(ctx context.Context, ip, apk string) error {
		called = true
		return nil
	}
	a.runCommands(context.Background(), []hub.Command{stationFetch("cmd_lab")})
	if called {
		t.Fatal("lab config without voxel_apk must not ensure APK")
	}
}

func TestRunCommandsFetchScreensDelivery(t *testing.T) {
	dir := t.TempDir()
	h := &fakeHub{postResultsErr: errors.New("dial tcp")}
	exec := &fakeCmdExec{}
	a, buf := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	a.cmdExec = exec
	reads := 0
	a.leaseFile.Read = func(string) ([]byte, error) {
		reads++
		return leaseLine(), nil
	}
	a.runCommands(context.Background(), []hub.Command{stationFetch("cmd_1")})
	if a.commandAlreadyDone("cmd_1") || reads != 1 {
		t.Fatalf("done=%v reads=%d", a.commandAlreadyDone("cmd_1"), reads)
	}

	h.mu.Lock()
	h.postResultsErr = &hub.HTTPStatusError{Status: 503, Op: "command_results"}
	h.mu.Unlock()
	a.runCommands(context.Background(), []hub.Command{stationFetch("cmd_1")})
	if a.commandAlreadyDone("cmd_1") || reads != 2 {
		t.Fatalf("done=%v reads=%d", a.commandAlreadyDone("cmd_1"), reads)
	}

	buf.Reset()
	h.mu.Lock()
	h.postResultsErr = &hub.HTTPStatusError{Status: 422, Op: "command_results"}
	h.mu.Unlock()
	a.runCommands(context.Background(), []hub.Command{stationFetch("cmd_1")})
	if a.commandAlreadyDone("cmd_1") || reads != 3 {
		t.Fatalf("done=%v reads=%d", a.commandAlreadyDone("cmd_1"), reads)
	}
	logText := buf.String()
	if !strings.Contains(logText, "422") || !strings.Contains(logText, "cmd_1") {
		t.Fatalf("log %s", logText)
	}
	if strings.Contains(logText, "super-secret-token") || strings.Contains(logText, "/var/lib/misc/dnsmasq.leases") || strings.Contains(logText, "aa:bb:cc:dd:ee:ff") {
		t.Fatalf("log leaked %s", logText)
	}

	h.mu.Lock()
	h.postResultsErr = nil
	h.mu.Unlock()
	a.runCommands(context.Background(), []hub.Command{stationFetch("cmd_1")})
	if !a.commandAlreadyDone("cmd_1") || reads != 4 {
		t.Fatalf("done=%v reads=%d", a.commandAlreadyDone("cmd_1"), reads)
	}
	a.runCommands(context.Background(), []hub.Command{stationFetch("cmd_1")})
	if reads != 4 {
		t.Fatalf("delivered command re-read the lease file, reads=%d", reads)
	}
	exec.mu.Lock()
	if len(exec.runs) != 0 {
		t.Fatalf("executor %+v", exec.runs)
	}
	exec.mu.Unlock()
}

func TestFetchScreensResult401Pauses(t *testing.T) {
	dir := t.TempDir()
	h := &fakeHub{postResultsErr: hub.ErrUnauthorized}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	a.leaseFile.Read = func(string) ([]byte, error) { return leaseLine(), nil }
	a.runCommands(context.Background(), []hub.Command{stationFetch("cmd_1")})
	if !a.reportPaused || a.commandAlreadyDone("cmd_1") {
		t.Fatalf("paused=%v done=%v", a.reportPaused, a.commandAlreadyDone("cmd_1"))
	}
}

func TestFetchScreensRetryDoesNotBlockPlayEvents(t *testing.T) {
	dir := t.TempDir()
	entered := make(chan struct{})
	release := make(chan struct{})
	h := &fakeHub{
		cfg:            hub.Config{StationID: 1},
		notMod:         true,
		post:           201,
		postResultsErr: errors.New("dial tcp"),
		commands:       []hub.Command{stationFetch("cmd_1")},
		holdResults: func() {
			close(entered)
			<-release
		},
	}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	a.cmdExec = &fakeCmdExec{}
	a.leaseFile.Read = func(string) ([]byte, error) { return leaseLine(), nil }
	ev := report.Event{ScreenID: 7, MediaAssetID: 19, StartedAt: time.Date(2026, 10, 13, 14, 0, 3, 0, time.UTC)}
	if err := a.queue.Enqueue(ev, "7:19:2026-10-13T14:00:03Z"); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		a.pollCommands(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("pollCommands blocked on command_results")
	}
	a.drain(context.Background())
	if len(h.posts) != 1 || h.posts[0] != 201 {
		t.Fatalf("play posts %+v", h.posts)
	}
	close(release)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("command result was not attempted")
	}
}

func TestRunCommandsSkipsAlreadyDone(t *testing.T) {
	dir := t.TempDir()
	h := &fakeHub{}
	exec := &fakeCmdExec{}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	a.cmdExec = exec
	a.markCommandDone("cmd_1")
	a.runCommands(context.Background(), []hub.Command{{ID: "cmd_1", ScreenID: 7, Type: "wake"}})
	exec.mu.Lock()
	runs := len(exec.runs)
	exec.mu.Unlock()
	if runs != 0 {
		t.Fatalf("runs %d", runs)
	}
	h.mu.Lock()
	results := h.commandResults
	h.mu.Unlock()
	if len(results) != 1 || !results[0].OK || results[0].Error == nil || *results[0].Error != "already_done" {
		t.Fatalf("results %+v", results)
	}
}

func TestPollCommands401PausesReporting(t *testing.T) {
	dir := t.TempDir()
	h := &fakeHub{
		cfg:         hub.Config{StationID: 1},
		notMod:      true,
		fetchCmdErr: hub.ErrUnauthorized,
		post:        201,
	}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	ev := report.Event{ScreenID: 7, MediaAssetID: 19, StartedAt: time.Now().UTC()}
	if err := a.queue.Enqueue(ev, "7:19:2026-09-02T02:00:00Z"); err != nil {
		t.Fatal(err)
	}
	a.pollCommands(context.Background())
	if !a.reportPaused {
		t.Fatal("expected paused")
	}
	if len(h.posts) != 0 {
		t.Fatalf("drain ran while paused posts=%d", len(h.posts))
	}
}

func TestLoopPackageFetchPastLateThresholdStartsCovering(t *testing.T) {
	dir := t.TempDir()
	seedReady(t, dir, 19, "/clip.ts")
	start := time.Now().UTC().Truncate(time.Second)
	pkg := pkgAt(start, 19, []int{7})
	writeDiskPackage(t, dir, pkg)
	hold := make(chan struct{})
	h := &fakeHub{
		cfg:     hub.Config{Screens: []hub.Screen{{ID: 7, ADBSerial: "192.168.1.21:5555"}}},
		pkg:     pkg,
		cmdHold: hold,
	}
	p := &fakePlayer{}
	cfg := testCfg(dir)
	cfg.PollInterval = time.Hour
	a, buf := newTestAgent(t, cfg, h, p)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.loop(ctx) }()

	deadline := time.Now().Add(1500 * time.Millisecond)
	for (p.startCount() == 0 || h.commandStarts() == 0) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	started := p.startCount()
	held := h.commandStarts()
	completed := h.commandFetches()
	close(hold)
	cancel()
	<-done
	if held == 0 {
		t.Fatalf("command poll did not start log=%s", buf.String())
	}
	if completed != 0 {
		t.Fatalf("command poll completed while held fetches=%d", completed)
	}
	if started != 1 {
		t.Fatalf("starts=%d want 1 while command poll is held log=%s", started, buf.String())
	}
	if h.configFetches() != 0 || h.packageFetches() != 0 {
		t.Fatalf("config=%d package=%d want quiet disk playback", h.configFetches(), h.packageFetches())
	}
}

func TestLoopConfigFetchPastLateThresholdStartsCovering(t *testing.T) {
	dir := t.TempDir()
	seedReady(t, dir, 19, "/clip.ts")
	start := time.Now().UTC().Truncate(time.Second)
	pkg := pkgAt(start, 19, []int{7})
	writeDiskPackage(t, dir, pkg)
	hold := make(chan struct{})
	h := &fakeHub{
		cfg:     hub.Config{Screens: []hub.Screen{{ID: 7, ADBSerial: "192.168.1.21:5555"}}},
		pkg:     pkg,
		notMod:  true,
		cmdHold: hold,
	}
	p := &fakePlayer{}
	cfg := testCfg(dir)
	cfg.PollInterval = time.Hour
	a, buf := newTestAgent(t, cfg, h, p)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.loop(ctx) }()

	deadline := time.Now().Add(1500 * time.Millisecond)
	for (p.startCount() == 0 || h.commandStarts() == 0) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	started := p.startCount()
	held := h.commandStarts()
	completed := h.commandFetches()
	close(hold)
	cancel()
	<-done
	if held == 0 {
		t.Fatalf("command poll did not start log=%s", buf.String())
	}
	if completed != 0 {
		t.Fatalf("command poll completed while held fetches=%d", completed)
	}
	if started != 1 {
		t.Fatalf("starts=%d want 1 while command poll is held log=%s", started, buf.String())
	}
	if h.configFetches() != 0 || h.packageFetches() != 0 {
		t.Fatalf("config=%d package=%d want quiet disk playback", h.configFetches(), h.packageFetches())
	}
}

type fakeVoxelProc struct {
	mu    sync.Mutex
	alive bool
}

func (p *fakeVoxelProc) Pid() int { return 42 }
func (p *fakeVoxelProc) Wait() error {
	return nil
}
func (p *fakeVoxelProc) Kill() error {
	p.mu.Lock()
	p.alive = false
	p.mu.Unlock()
	return nil
}
func (p *fakeVoxelProc) Running() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.alive
}
func (p *fakeVoxelProc) die() {
	p.mu.Lock()
	p.alive = false
	p.mu.Unlock()
}

type fakeVoxelRunner struct {
	mu     sync.Mutex
	starts int
	last   *fakeVoxelProc
}

func (r *fakeVoxelRunner) Start(context.Context, ...string) (voxel.Process, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.starts++
	p := &fakeVoxelProc{alive: true}
	r.last = p
	return p, nil
}

func (r *fakeVoxelRunner) startCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.starts
}

func (r *fakeVoxelRunner) lastProc() *fakeVoxelProc {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last
}

func TestLoopEnsuresDeadBroadcastWithoutHub(t *testing.T) {
	dir := t.TempDir()
	seedReady(t, dir, 19, "/clip.ts")
	start := time.Now().UTC().Truncate(time.Second)
	pkg := pkgAt(start, 19, []int{7})
	writeDiskPackage(t, dir, pkg)

	h := &fakeHub{
		cfg:  hub.Config{Screens: []hub.Screen{{ID: 7, ADBSerial: "192.168.1.21:5555", StreamPort: 8091}}},
		pkg:  pkg,
		post: 201,
	}
	cfg := voxelTestCfg(dir)
	cfg.PollInterval = time.Hour
	a, buf := newTestAgent(t, cfg, h, &fakePlayer{})
	if a.voxel == nil {
		t.Fatal("voxel manager missing")
	}
	runner := &fakeVoxelRunner{}
	a.voxel.Runner = runner
	a.telemetryInterval = 20 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.loop(ctx) }()

	deadline := time.Now().Add(2 * time.Second)
	for runner.startCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if runner.startCount() == 0 {
		cancel()
		<-done
		t.Fatalf("loop did not ensure broadcaster log=%s", buf.String())
	}
	proc := runner.lastProc()
	if proc == nil {
		cancel()
		<-done
		t.Fatal("ensured process missing")
	}
	proc.die()

	deadline = time.Now().Add(2 * time.Second)
	for runner.startCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	starts := runner.startCount()
	tele := h.telemetryPosts()
	cfgFetches := h.configFetches()
	pkgFetches := h.packageFetches()
	cancel()
	<-done

	if starts < 2 {
		t.Fatalf("broadcast starts=%d want restart after death log=%s", starts, buf.String())
	}
	if tele != 0 {
		t.Fatalf("PostTelemetry=%d want 0 during local ensure", tele)
	}
	if cfgFetches != 0 || pkgFetches != 0 {
		t.Fatalf("config=%d package=%d want no hub sync during local ensure", cfgFetches, pkgFetches)
	}
}

func TestTelemetryDoesNotPostDuringBlockingColdStart(t *testing.T) {
	hold := make(chan struct{})
	h := &fakeHub{}
	h.cfgHold = hold

	dir := t.TempDir()
	cfg := testCfg(dir)
	cfg.PollInterval = time.Hour
	a, _ := newTestAgent(t, cfg, h, &fakePlayer{})
	a.telemetryInterval = 20 * time.Millisecond
	a.reachableFn = func(context.Context, string) bool { return false }
	a.tvStatusFn = func(context.Context, string) (tv.Status, error) {
		return tv.Status{}, errors.New("offline")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.loop(ctx) }()

	time.Sleep(200 * time.Millisecond)
	if h.telemetryPosts() != 0 {
		close(hold)
		cancel()
		<-done
		t.Fatalf("telemetry posts=%d while cold start held; want 0", h.telemetryPosts())
	}
	close(hold)
	cancel()
	<-done
}

func TestPostTelemetry401Pauses(t *testing.T) {
	dir := t.TempDir()
	h := &fakeHub{teleErr: hub.ErrUnauthorized}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	a.postTelemetry(context.Background())
	if !a.reportPaused {
		t.Fatal("expected paused")
	}
}

func TestPostTelemetrySkipsWhenPaused(t *testing.T) {
	dir := t.TempDir()
	h := &fakeHub{}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	a.reportPaused = true
	a.postTelemetry(context.Background())
	if h.telemetryPosts() != 0 {
		t.Fatalf("telePosts=%d", h.telemetryPosts())
	}
}

func TestBuildTelemetryIncludesScreens(t *testing.T) {
	dir := t.TempDir()
	a, _ := newTestAgent(t, testCfg(dir), &fakeHub{}, &fakePlayer{})
	a.etag = `"v1"`
	a.now = func() time.Time { return time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC) }
	a.startedAt = a.now().Add(-10 * time.Second)
	tel := a.buildTelemetry(context.Background())
	if tel.Station.PackageETag != `"v1"` || tel.Station.UptimeSeconds != 10 {
		t.Fatalf("station %+v", tel.Station)
	}
	if tel.Station.AgentVersion == "" {
		t.Fatal("expected agent_version")
	}
	if tel.Station.BroadcastError != nil {
		t.Fatalf("lab path broadcast_error=%v", tel.Station.BroadcastError)
	}
	if tel.Station.DiskFreeBytes == nil || *tel.Station.DiskFreeBytes <= 0 {
		t.Fatalf("disk_free_bytes %+v", tel.Station.DiskFreeBytes)
	}
	if tel.Station.CacheReadyCount == nil || tel.Station.CacheWantedCount == nil {
		t.Fatalf("cache counts ready=%v wanted=%v", tel.Station.CacheReadyCount, tel.Station.CacheWantedCount)
	}
	if len(tel.Screens) != 1 || tel.Screens[0].ScreenID != 7 {
		t.Fatalf("screens %+v", tel.Screens)
	}
}

func TestScreenTelemetryBufferMsOnStatusOK(t *testing.T) {
	dir := t.TempDir()
	a, _ := newTestAgent(t, testCfg(dir), &fakeHub{}, &fakePlayer{})
	a.reachableFn = func(context.Context, string) bool { return true }
	a.wakefulnessFn = func(context.Context, string) (string, error) { return "Awake", nil }
	a.tvStatusFn = func(context.Context, string) (tv.Status, error) {
		return tv.Status{Playing: true, URL: "http://stream/", BufferMs: 1500}, nil
	}
	tel := a.buildTelemetry(context.Background())
	s := tel.Screens[0]
	if s.BufferMs == nil || *s.BufferMs != 1500 {
		t.Fatalf("buffer_ms %+v", s.BufferMs)
	}
}

func TestScreenTelemetryOmitsBufferMsOnStatusError(t *testing.T) {
	dir := t.TempDir()
	a, _ := newTestAgent(t, testCfg(dir), &fakeHub{}, &fakePlayer{})
	a.reachableFn = func(context.Context, string) bool { return true }
	a.wakefulnessFn = func(context.Context, string) (string, error) { return "", nil }
	a.tvStatusFn = func(context.Context, string) (tv.Status, error) {
		return tv.Status{}, errors.New("down")
	}
	tel := a.buildTelemetry(context.Background())
	if tel.Screens[0].BufferMs != nil {
		t.Fatalf("buffer_ms should be omit on status fail: %+v", tel.Screens[0].BufferMs)
	}
}

func TestDeviceKindHubOverridesYAML(t *testing.T) {
	dir := t.TempDir()
	cfg := testCfg(dir)
	cfg.Screens[0].DeviceKind = config.DeviceKindMediabox
	a, _ := newTestAgent(t, cfg, &fakeHub{}, &fakePlayer{})
	a.hubCfg = &hub.Config{Screens: []hub.Screen{
		{ID: 7, DeviceKind: config.DeviceKindTV},
	}}
	tel := a.buildTelemetry(context.Background())
	if tel.Screens[0].DeviceKind != config.DeviceKindTV {
		t.Fatalf("device_kind=%q want tv", tel.Screens[0].DeviceKind)
	}
}

func TestDeviceKindYAMLWhenHubAbsent(t *testing.T) {
	dir := t.TempDir()
	cfg := testCfg(dir)
	cfg.Screens[0].DeviceKind = config.DeviceKindMediabox
	a, _ := newTestAgent(t, cfg, &fakeHub{}, &fakePlayer{})
	tel := a.buildTelemetry(context.Background())
	if tel.Screens[0].DeviceKind != config.DeviceKindMediabox {
		t.Fatalf("device_kind=%q", tel.Screens[0].DeviceKind)
	}
}

func TestDeviceKindOmittedWhenUnset(t *testing.T) {
	dir := t.TempDir()
	a, _ := newTestAgent(t, testCfg(dir), &fakeHub{}, &fakePlayer{})
	tel := a.buildTelemetry(context.Background())
	if tel.Screens[0].DeviceKind != "" {
		t.Fatalf("device_kind=%q want omit", tel.Screens[0].DeviceKind)
	}
}

func TestFetchScreensDetectsDeviceKind(t *testing.T) {
	dir := t.TempDir()
	h := &fakeHub{}
	cfg := voxelTestCfg(dir)
	a, _ := newTestAgent(t, cfg, h, &fakePlayer{})
	a.cmdExec = &fakeCmdExec{}
	a.leaseFile.Read = func(string) ([]byte, error) {
		return []byte("0 aa:bb:cc:dd:ee:01 192.168.33.182 living *\n0 11:22:33:44:55:66 192.168.33.114 box *\n"), nil
	}
	a.probeDeviceKind = func(ctx context.Context, ip string) (string, error) {
		switch ip {
		case "192.168.33.182":
			return config.DeviceKindTV, nil
		case "192.168.33.114":
			return config.DeviceKindMediabox, nil
		default:
			return "", nil
		}
	}
	a.pinStaticDHCP = func(mac, ip string) error { return nil }
	a.ensureDiscoveredTV = func(ctx context.Context, ip, apk string) error { return nil }
	a.runCommands(context.Background(), []hub.Command{stationFetch("cmd_kind")})
	h.mu.Lock()
	posted := append([]hub.CommandResult(nil), h.commandResults...)
	h.mu.Unlock()
	if len(posted) != 1 || !posted[0].OK || posted[0].Result == nil || len(posted[0].Result.Screens) != 2 {
		t.Fatalf("%+v", posted)
	}
	byIP := map[string]hub.ScreenEndpoint{}
	for _, s := range posted[0].Result.Screens {
		byIP[s.IPAddress] = s
	}
	if byIP["192.168.33.182"].DeviceKind != config.DeviceKindTV {
		t.Fatalf("tv kind %+v", byIP["192.168.33.182"])
	}
	if byIP["192.168.33.114"].DeviceKind != config.DeviceKindMediabox {
		t.Fatalf("mbx kind %+v", byIP["192.168.33.114"])
	}
}

func TestDeviceKindDetectedFallbackWhenHubAndYAMLAbsent(t *testing.T) {
	dir := t.TempDir()
	cfg := testCfg(dir)
	cfg.Screens[0].MAC = "aa:bb:cc:dd:ee:ff"
	cfg.Screens[0].DeviceKind = ""
	a, _ := newTestAgent(t, cfg, &fakeHub{}, &fakePlayer{})
	a.storeDetectedDeviceKinds(map[string]string{
		"aa:bb:cc:dd:ee:ff": config.DeviceKindMediabox,
	})
	tel := a.buildTelemetry(context.Background())
	if tel.Screens[0].DeviceKind != config.DeviceKindMediabox {
		t.Fatalf("device_kind=%q want mediabox from detect cache", tel.Screens[0].DeviceKind)
	}
}

func TestDeviceKindHubOverridesDetected(t *testing.T) {
	dir := t.TempDir()
	cfg := testCfg(dir)
	cfg.Screens[0].MAC = "aa:bb:cc:dd:ee:ff"
	cfg.Screens[0].DeviceKind = ""
	a, _ := newTestAgent(t, cfg, &fakeHub{}, &fakePlayer{})
	a.hubCfg = &hub.Config{Screens: []hub.Screen{
		{ID: 7, DeviceKind: config.DeviceKindTV},
	}}
	a.storeDetectedDeviceKinds(map[string]string{
		"aa:bb:cc:dd:ee:ff": config.DeviceKindMediabox,
	})
	tel := a.buildTelemetry(context.Background())
	if tel.Screens[0].DeviceKind != config.DeviceKindTV {
		t.Fatalf("device_kind=%q want hub tv", tel.Screens[0].DeviceKind)
	}
}

func TestScreenTelemetryWakefulnessWhenReachable(t *testing.T) {
	dir := t.TempDir()
	a, _ := newTestAgent(t, testCfg(dir), &fakeHub{}, &fakePlayer{})
	a.reachableFn = func(context.Context, string) bool { return true }
	a.wakefulnessFn = func(context.Context, string) (string, error) { return "Awake", nil }
	a.tvStatusFn = func(context.Context, string) (tv.Status, error) {
		return tv.Status{Playing: true, URL: "http://stream/"}, nil
	}
	tel := a.buildTelemetry(context.Background())
	if len(tel.Screens) != 1 {
		t.Fatalf("screens %+v", tel.Screens)
	}
	s := tel.Screens[0]
	if !s.Reachable || s.Wakefulness != "Awake" || !s.AgentOK || !s.Playing || s.URL != "http://stream/" {
		t.Fatalf("screen %+v", s)
	}
}

func TestScreenTelemetrySkipsWakefulnessWhenUnreachable(t *testing.T) {
	dir := t.TempDir()
	a, _ := newTestAgent(t, testCfg(dir), &fakeHub{}, &fakePlayer{})
	calls := 0
	a.reachableFn = func(context.Context, string) bool { return false }
	a.wakefulnessFn = func(context.Context, string) (string, error) {
		calls++
		return "Awake", nil
	}
	a.tvStatusFn = func(context.Context, string) (tv.Status, error) {
		return tv.Status{}, errors.New("dial timeout")
	}
	tel := a.buildTelemetry(context.Background())
	if calls != 0 {
		t.Fatalf("wakefulness calls=%d want 0", calls)
	}
	s := tel.Screens[0]
	if s.Reachable || s.Wakefulness != "" {
		t.Fatalf("screen %+v", s)
	}
}

func TestScreenTelemetryWakefulnessSoftFailKeepsStatus(t *testing.T) {
	dir := t.TempDir()
	a, _ := newTestAgent(t, testCfg(dir), &fakeHub{}, &fakePlayer{})
	a.reachableFn = func(context.Context, string) bool { return true }
	a.wakefulnessFn = func(context.Context, string) (string, error) {
		return "", errors.New("dumpsys hung")
	}
	a.tvStatusFn = func(context.Context, string) (tv.Status, error) {
		return tv.Status{Playing: true, URL: "http://ok/"}, nil
	}
	tel := a.buildTelemetry(context.Background())
	s := tel.Screens[0]
	if s.Wakefulness != "" || !s.AgentOK || !s.Playing || s.LastError != nil {
		t.Fatalf("screen %+v", s)
	}
}

func TestScreenTelemetryWakefulnessWithStatusError(t *testing.T) {
	dir := t.TempDir()
	a, _ := newTestAgent(t, testCfg(dir), &fakeHub{}, &fakePlayer{})
	a.reachableFn = func(context.Context, string) bool { return true }
	a.wakefulnessFn = func(context.Context, string) (string, error) { return "Asleep", nil }
	a.tvStatusFn = func(context.Context, string) (tv.Status, error) {
		return tv.Status{}, errors.New("agent down")
	}
	tel := a.buildTelemetry(context.Background())
	s := tel.Screens[0]
	if s.Wakefulness != "Asleep" || s.AgentOK || s.LastError == nil || *s.LastError != "agent down" {
		t.Fatalf("screen %+v", s)
	}
}

func TestScreenTelemetryEmptySerialSkipsProbes(t *testing.T) {
	dir := t.TempDir()
	cfg := testCfg(dir)
	cfg.Screens = []config.Screen{{ScreenID: 7}}
	a, _ := newTestAgent(t, cfg, &fakeHub{}, &fakePlayer{})
	wakeCalls, statusCalls := 0, 0
	a.reachableFn = func(context.Context, string) bool { return true }
	a.wakefulnessFn = func(context.Context, string) (string, error) {
		wakeCalls++
		return "Awake", nil
	}
	a.tvStatusFn = func(context.Context, string) (tv.Status, error) {
		statusCalls++
		return tv.Status{}, nil
	}
	tel := a.buildTelemetry(context.Background())
	if wakeCalls != 0 || statusCalls != 0 {
		t.Fatalf("wake=%d status=%d", wakeCalls, statusCalls)
	}
	s := tel.Screens[0]
	if s.ScreenID != 7 || s.Wakefulness != "" || s.AgentOK {
		t.Fatalf("screen %+v", s)
	}
}

func TestHubWiringScreensWhenYAMLEmpty(t *testing.T) {
	cfg := voxelTestCfg(t.TempDir())
	cfg.Screens = nil
	a := &Agent{
		cfg: cfg,
		hubCfg: &hub.Config{Screens: []hub.Screen{
			{ID: 7, ADBSerial: "192.168.33.182:5555", MAC: "78:53:33:4b:2c:29", StreamPort: 8091},
			{ID: 8, ADBSerial: "192.168.33.183:5555", MAC: "78:53:33:4b:2c:30", StreamPort: 8091},
			{ID: 9, Name: "Window"},
			{ID: 7, ADBSerial: "192.168.33.182:5555", StreamPort: 8091},
		}},
	}
	got := a.screens()
	if len(got) != 2 || got[0].ScreenID != 7 || got[1].ScreenID != 8 {
		t.Fatalf("screens %+v", got)
	}
	if got[0].ADBSerial != "192.168.33.182:5555" || got[0].MAC != "78:53:33:4b:2c:29" || got[0].StreamPort != 8091 || got[1].StreamPort != 8091 {
		t.Fatalf("wiring %+v", got)
	}
	ids := a.playable()
	if len(ids) != 2 || ids[0] != 7 || ids[1] != 8 {
		t.Fatalf("playable %v", ids)
	}
}

func TestLocalYAMLIgnoresHubWiring(t *testing.T) {
	cfg := voxelTestCfg(t.TempDir())
	a := &Agent{
		cfg: cfg,
		hubCfg: &hub.Config{Screens: []hub.Screen{
			{ID: 8, ADBSerial: "192.168.33.183:5555", StreamPort: 8092},
		}},
	}
	ids := a.playable()
	if len(ids) != 0 {
		t.Fatalf("yaml screen 7 is not in hub config, playable %v", ids)
	}
	if len(a.screens()) != 1 || a.screens()[0].ScreenID != 7 {
		t.Fatalf("screens %+v", a.screens())
	}
}

func TestHealthRecoverLaunchesMissingActivity(t *testing.T) {
	var healthHits atomic.Int32
	var started string
	var startHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/health":
			if healthHits.Add(1) <= 2 {
				http.Error(w, "down", http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"ok":true,"version":"1.1.11"}`))
		case "/api/start_stream":
			startHits.Add(1)
			started = r.URL.Query().Get("url")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/status":
			if startHits.Load() > 0 {
				_, _ = w.Write([]byte(`{"playing":true,"url":"http://192.168.33.1:8091/","buffer_ms":1500}`))
				return
			}
			_, _ = w.Write([]byte(`{"playing":false,"url":"","buffer_ms":0}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()
	runner := &adbCallRunner{}
	c := &tvScreenClient{
		player: tv.ScreenPlayer{
			Agent: &tv.Agent{BaseURL: srv.URL, HTTP: srv.Client()},
			Dev:   &tv.Device{Serial: "192.168.33.114:5555", Runner: runner},
		},
		streamURL: func() string { return "http://192.168.33.1:8091/" },
		screenID:  5,
	}
	if err := c.RestartStream(context.Background()); err != nil {
		t.Fatal(err)
	}
	if started != "http://192.168.33.1:8091/" || !runner.saw("--es", "url", "http://192.168.33.1:8091/", "--ei", "buffer_ms", "1500") {
		t.Fatalf("started=%q calls=%v", started, runner.calls)
	}
}

type adbCallRunner struct {
	calls [][]string
}

func (r *adbCallRunner) Run(_ context.Context, argv ...string) error {
	r.calls = append(r.calls, append([]string{}, argv...))
	return nil
}

func (r *adbCallRunner) RunOut(context.Context, ...string) ([]byte, error) {
	return nil, nil
}

func (r *adbCallRunner) saw(parts ...string) bool {
	for _, call := range r.calls {
		if len(parts) > len(call) {
			continue
		}
		for i := 0; i <= len(call)-len(parts); i++ {
			ok := true
			for j := range parts {
				if call[i+j] != parts[j] {
					ok = false
					break
				}
			}
			if ok {
				return true
			}
		}
	}
	return false
}

func TestStoreConfigAppliesScreenOrientations(t *testing.T) {
	dir := t.TempDir()
	cfg := voxelTestCfg(dir)
	cfg.Screens = nil
	a, _ := newTestAgent(t, cfg, &fakeHub{}, &fakePlayer{})
	var calls [][2]string
	a.setOrientationFn = func(_ context.Context, serial, orientation string) error {
		calls = append(calls, [2]string{serial, orientation})
		return nil
	}
	hubCfg := hub.Config{
		StationID:         3,
		OfflineCacheHours: 24,
		Screens: []hub.Screen{
			{ID: 7, Name: "Entrance", Orientation: "landscape", ADBSerial: "192.168.33.182:5555", StreamPort: 8091},
			{ID: 8, Name: "Window", Orientation: "portrait", ADBSerial: "192.168.33.183:5555", StreamPort: 8092},
			{ID: 9, Name: "Unwired", Orientation: "portrait"},
		},
	}
	if err := a.storeConfig(hubCfg); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 {
		t.Fatalf("calls=%v", calls)
	}
	want := map[string]string{
		"192.168.33.182:5555": "landscape",
		"192.168.33.183:5555": "portrait",
	}
	for _, c := range calls {
		if want[c[0]] != c[1] {
			t.Fatalf("got %v want %v", calls, want)
		}
		delete(want, c[0])
	}
	if len(want) != 0 {
		t.Fatalf("missing %v", want)
	}

	// Unchanged config must not re-apply (idempotent skip on equal raw).
	calls = nil
	if err := a.storeConfig(hubCfg); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 0 {
		t.Fatalf("re-apply on unchanged config: %v", calls)
	}
}

func TestStoreConfigOrientationChangeReapplies(t *testing.T) {
	dir := t.TempDir()
	cfg := voxelTestCfg(dir)
	cfg.Screens = nil
	a, _ := newTestAgent(t, cfg, &fakeHub{}, &fakePlayer{})
	var calls []string
	a.setOrientationFn = func(_ context.Context, _, orientation string) error {
		calls = append(calls, orientation)
		return nil
	}
	first := hub.Config{Screens: []hub.Screen{
		{ID: 7, Orientation: "landscape", ADBSerial: "192.168.33.182:5555", StreamPort: 8091},
	}}
	if err := a.storeConfig(first); err != nil {
		t.Fatal(err)
	}
	second := hub.Config{Screens: []hub.Screen{
		{ID: 7, Orientation: "portrait", ADBSerial: "192.168.33.182:5555", StreamPort: 8091},
	}}
	if err := a.storeConfig(second); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || calls[0] != "landscape" || calls[1] != "portrait" {
		t.Fatalf("calls=%v", calls)
	}
}

func TestApplyScreenOrientationsUsesPersistedHubConfig(t *testing.T) {
	dir := t.TempDir()
	cfg := voxelTestCfg(dir)
	cfg.Screens = nil
	a, _ := newTestAgent(t, cfg, &fakeHub{}, &fakePlayer{})
	a.hubCfg = &hub.Config{Screens: []hub.Screen{
		{ID: 7, Orientation: "portrait", ADBSerial: "192.168.33.182:5555", StreamPort: 8091},
	}}
	var serial, orient string
	a.setOrientationFn = func(_ context.Context, s, o string) error {
		serial, orient = s, o
		return nil
	}
	a.applyScreenOrientations(context.Background())
	if serial != "192.168.33.182:5555" || orient != "portrait" {
		t.Fatalf("serial=%q orient=%q", serial, orient)
	}
}

func TestTickStartAppliesOrientationOnLabPath(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 9, 2, 2, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	p := &fakePlayer{}
	a, _ := newTestAgent(t, testCfg(dir), &fakeHub{post: 201}, p)
	a.now = func() time.Time { return start }
	a.pkg = ptrPkg(pkgAt(start, 19, []int{7}))
	a.hubCfg = &hub.Config{Screens: []hub.Screen{
		{ID: 7, Orientation: "portrait", Name: "Entrance"},
	}}
	var gotOrient string
	a.setOrientationFn = func(_ context.Context, serial, orientation string) error {
		if serial != "192.168.1.21:5555" {
			t.Fatalf("serial %q", serial)
		}
		gotOrient = orientation
		return nil
	}
	tickWait(t, a)
	if p.starts != 1 {
		t.Fatalf("starts=%d", p.starts)
	}
	if gotOrient != "portrait" {
		t.Fatalf("orient=%q", gotOrient)
	}
}

func TestScreenOrientationDefaultsLandscape(t *testing.T) {
	a := &Agent{}
	if got := a.screenOrientation(7); got != "landscape" {
		t.Fatalf("got %q", got)
	}
	a.hubCfg = &hub.Config{Screens: []hub.Screen{{ID: 7}}}
	if got := a.screenOrientation(7); got != "landscape" {
		t.Fatalf("empty hub orient got %q", got)
	}
}

func seedMedia(t *testing.T, dir string, id int, rawURL string) {
	t.Helper()
	media := filepath.Join(dir, "media")
	if err := os.MkdirAll(media, 0o700); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(media, strconv.Itoa(id))
	if err := os.WriteFile(name, []byte("ts"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name+".url", []byte(rawURL), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name+".mime", []byte("video/mp2t"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeDiskPackage(t *testing.T, dir string, pkg hub.Package) {
	t.Helper()
	raw, err := json.Marshal(pkg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.etagheader"), []byte(pkg.HeaderETag), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPendingPackageWaitsUntilMediaReady(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/next.ts" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
			_, _ = w.Write([]byte("next-bytes"))
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	start := time.Date(2026, 12, 21, 4, 0, 0, 0, time.UTC)
	seedMedia(t, dir, 19, "/clip.ts")
	current := pkgAt(start, 19, []int{7})
	writeDiskPackage(t, dir, current)

	nextRaw := start.UTC().Format(time.RFC3339)
	next := hub.Package{
		HeaderETag: `"v2"`,
		Entries: []hub.Entry{{
			Position:        1,
			StartsAt:        &nextRaw,
			DurationSeconds: 30,
			ScreenIDs:       []int{7},
			Media:           hub.Media{ID: 52, URL: "/next.ts", MimeType: "video/mp2t"},
		}},
	}
	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	h := &fakeHub{pkg: next}
	p := &fakePlayer{}
	a, _ := newTestAgent(t, cfg, h, p)
	a.now = func() time.Time { return start }
	a.poll(context.Background())

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("pending media download did not start")
	}
	if a.currentPackage() == nil || a.currentPackage().HeaderETag != `"v1"` {
		t.Fatalf("current package changed before media ready: %+v", a.currentPackage())
	}
	if a.currentPending() == nil || a.currentPending().HeaderETag != `"v2"` {
		t.Fatal("new package must stay pending until files are ready")
	}
	body, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(body, []byte("/clip.ts")) {
		t.Fatalf("package.json replaced too early: %s", body)
	}

	close(release)
	waitCache(t, a)
	if a.currentPending() != nil {
		t.Fatal("pending package must clear after media is ready")
	}
	if a.currentPackage() == nil || a.currentPackage().HeaderETag != `"v2"` {
		t.Fatalf("ready package not promoted: %+v", a.currentPackage())
	}
	if !a.cache.Ready(52, "/next.ts") {
		t.Fatal("pending media not ready after download")
	}
}

func TestPreviousPlaylistKeepsPlayingWhilePendingDownloads(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
			_, _ = w.Write([]byte("next-bytes"))
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	start := time.Date(2026, 12, 21, 4, 0, 0, 0, time.UTC)
	seedMedia(t, dir, 19, "/clip.ts")
	writeDiskPackage(t, dir, pkgAt(start, 19, []int{7}))

	nextRaw := start.Add(time.Minute).UTC().Format(time.RFC3339)
	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	h := &fakeHub{pkg: hub.Package{
		HeaderETag: `"v2"`,
		Entries: []hub.Entry{{
			Position:        1,
			StartsAt:        &nextRaw,
			DurationSeconds: 30,
			ScreenIDs:       []int{7},
			Media:           hub.Media{ID: 52, URL: "/next.ts", MimeType: "video/mp2t"},
		}},
	}}
	p := &fakePlayer{}
	a, _ := newTestAgent(t, cfg, h, p)
	a.now = func() time.Time { return start }
	tickWait(t, a)
	if p.starts != 1 {
		t.Fatalf("current playlist did not start: starts=%d", p.starts)
	}

	a.poll(context.Background())
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("pending download did not start")
	}
	tickWait(t, a)
	if p.starts != 1 || p.stops != 0 {
		t.Fatalf("previous playlist interrupted: starts=%d stops=%d", p.starts, p.stops)
	}
	if a.currentPackage() == nil || a.currentPackage().HeaderETag != `"v1"` {
		t.Fatal("current playlist must stay active while pending media downloads")
	}
	close(release)
	waitCache(t, a)
}

func TestCurrentPlaylistFilesKeptWhilePending(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
			_, _ = w.Write([]byte("next-bytes"))
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	start := time.Date(2026, 12, 21, 4, 0, 0, 0, time.UTC)
	seedMedia(t, dir, 19, "/clip.ts")
	writeDiskPackage(t, dir, pkgAt(start, 19, []int{7}))
	nextRaw := start.UTC().Format(time.RFC3339)
	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	h := &fakeHub{pkg: hub.Package{
		HeaderETag: `"v2"`,
		Entries: []hub.Entry{{
			Position:        1,
			StartsAt:        &nextRaw,
			DurationSeconds: 30,
			ScreenIDs:       []int{7},
			Media:           hub.Media{ID: 52, URL: "/next.ts", MimeType: "video/mp2t"},
		}},
	}}
	a, _ := newTestAgent(t, cfg, h, &fakePlayer{})
	a.poll(context.Background())
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("pending download did not start")
	}
	if _, err := os.Stat(filepath.Join(dir, "media", "19")); err != nil {
		close(release)
		t.Fatal("current playlist media deleted while new package is pending")
	}
	close(release)
	waitCache(t, a)
	if _, err := os.Stat(filepath.Join(dir, "media", "19")); !os.IsNotExist(err) {
		t.Fatal("obsolete current media must be deleted after the new package becomes current")
	}
	if !a.cache.Ready(52, "/next.ts") {
		t.Fatal("new media missing after promotion")
	}
}

func TestOfflineRestartUsesLastFullyCachedPlaylist(t *testing.T) {
	dir := t.TempDir()
	yesterday := time.Date(2026, 12, 20, 4, 0, 0, 0, time.UTC)
	seedMedia(t, dir, 19, "/clip.ts")
	pkg := pkgAt(yesterday, 19, []int{7})
	pkg.HeaderETag = `"yesterday"`
	writeDiskPackage(t, dir, pkg)

	h := &fakeHub{
		cfg: hub.Config{
			StationID: 1,
			Screens:   []hub.Screen{{ID: 7, ADBSerial: "192.168.1.21:5555"}},
		},
		pkgErr: errors.New("hub unreachable"),
	}
	p := &fakePlayer{}
	a, _ := newTestAgent(t, testCfg(dir), h, p)
	a.now = func() time.Time { return yesterday }
	if a.currentPackage() == nil || a.currentPackage().HeaderETag != `"yesterday"` {
		t.Fatalf("restart did not load last cached package: %+v", a.currentPackage())
	}
	a.poll(context.Background())
	waitCache(t, a)
	tickWait(t, a)
	if p.starts != 1 {
		t.Fatalf("offline restart did not play last cached playlist: starts=%d", p.starts)
	}
	if a.currentPackage() == nil || a.currentPackage().HeaderETag != `"yesterday"` {
		t.Fatal("failed fetch must keep the last fully cached playlist")
	}
}

func TestEmptyPackageBecomesCurrent(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 12, 21, 4, 0, 0, 0, time.UTC)
	seedMedia(t, dir, 19, "/clip.ts")
	writeDiskPackage(t, dir, pkgAt(start, 19, []int{7}))
	h := &fakeHub{
		cfg: hub.Config{
			StationID: 1,
			Screens:   []hub.Screen{{ID: 7, ADBSerial: "192.168.1.21:5555"}},
		},
		pkg: hub.Package{HeaderETag: `"empty"`, Entries: []hub.Entry{}},
	}
	p := &fakePlayer{}
	a, _ := newTestAgent(t, testCfg(dir), h, p)
	a.now = func() time.Time { return start }
	a.pkg = ptrPkg(pkgAt(start, 19, []int{7}))
	a.onScreen = map[int]schedule.Key{7: {ScreenID: 7, MediaID: 19, StartsAt: start.UTC().Format(time.RFC3339)}}
	a.poll(context.Background())
	waitCache(t, a)
	if a.currentPackage() == nil || len(a.currentPackage().Entries) != 0 {
		t.Fatalf("empty package must become current: %+v", a.currentPackage())
	}
	tickWait(t, a)
	if p.stops != 1 {
		t.Fatalf("empty current package must stop screens: stops=%d", p.stops)
	}
}

func TestPollResumesPartialDownload(t *testing.T) {
	const full = "abcdefgh"
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			w.Header().Set("Content-Length", "8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(full[:4]))
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("hijack")
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
			return
		}
		if r.Header.Get("Range") != "bytes=4-" {
			t.Errorf("resume range %q", r.Header.Get("Range"))
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Range", "bytes 4-7/8")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte(full[4:]))
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	start := time.Date(2026, 12, 21, 4, 0, 0, 0, time.UTC)
	h := &fakeHub{pkg: pkgAt(start, 52, []int{7})}
	a, _ := newTestAgent(t, cfg, h, &fakePlayer{})
	a.poll(context.Background())
	waitCache(t, a)
	if a.cache.Ready(52, "/clip.ts") {
		t.Fatal("partial download must not be ready")
	}
	if a.currentPackage() != nil {
		t.Fatal("incomplete first package must stay pending")
	}
	partial, err := os.ReadFile(filepath.Join(dir, "media", "52.partial"))
	if err != nil || string(partial) != full[:4] {
		t.Fatalf("partial %q err %v", partial, err)
	}

	h.notMod = true
	a.poll(context.Background())
	waitCache(t, a)
	body, err := os.ReadFile(filepath.Join(dir, "media", "52"))
	if err != nil || string(body) != full {
		t.Fatalf("resumed body %q err %v", body, err)
	}
	if !a.cache.Ready(52, "/clip.ts") {
		t.Fatal("resumed file must be ready")
	}
	if a.currentPackage() == nil {
		t.Fatal("package must become current after resume completes")
	}
}

func TestPendingPromotesWhenOnlySignatureChanges(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("should-not-download"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	start := time.Date(2026, 12, 21, 4, 0, 0, 0, time.UTC)
	yesterday := srv.URL + "/media/clips/19.ts?X-Amz-Date=20261220T000000Z&X-Amz-Signature=aaa"
	today := srv.URL + "/media/clips/19.ts?X-Amz-Date=20261221T000000Z&X-Amz-Signature=bbb"
	seedMedia(t, dir, 19, yesterday)
	current := pkgAt(start, 19, []int{7})
	current.Entries[0].Media.URL = yesterday
	writeDiskPackage(t, dir, current)

	next := pkgAt(start, 19, []int{7})
	next.HeaderETag = `"v2"`
	next.Entries[0].Media.URL = today
	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	h := &fakeHub{
		cfg: hub.Config{
			StationID: 1,
			Screens:   []hub.Screen{{ID: 7, ADBSerial: "192.168.1.21:5555"}},
		},
		pkg: next,
	}
	a, _ := newTestAgent(t, cfg, h, &fakePlayer{})
	a.poll(context.Background())
	waitCache(t, a)
	if hits.Load() != 0 {
		t.Fatalf("hits %d, signature refresh must not re-download cached clips", hits.Load())
	}
	if a.currentPending() != nil {
		t.Fatal("pending playlist must promote when cached clips stay ready")
	}
	if a.currentPackage() == nil || a.currentPackage().HeaderETag != `"v2"` {
		t.Fatalf("package not promoted: %+v", a.currentPackage())
	}
	if !a.cache.Ready(19, today) {
		t.Fatal("cached clip must stay ready after signature refresh")
	}
}

func TestUpgradeBootSendsEmptyIfNoneMatch(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 9, 2, 2, 0, 5, 0, time.UTC)
	seedMedia(t, dir, 19, "/clip.ts")
	writeDiskPackage(t, dir, pkgAt(start, 19, []int{7}))
	h := &fakeHub{pkgErr: errors.New("offline")}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	a.poll(context.Background())
	if h.lastNoneMatch != "" {
		t.Fatalf("If-None-Match %q, want empty until first v3 accept", h.lastNoneMatch)
	}
	if a.currentPackage() == nil || a.currentPackage().Entries[0].Media.ID != 19 {
		t.Fatalf("v2 disk package lost: %+v", a.currentPackage())
	}
}

func TestFirstV3NotModifiedKeepsV2Package(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 9, 2, 2, 0, 5, 0, time.UTC)
	seedMedia(t, dir, 19, "/clip.ts")
	writeDiskPackage(t, dir, pkgAt(start, 19, []int{7}))
	h := &fakeHub{notMod: true}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	a.setReportPaused(true)
	a.poll(context.Background())
	if a.currentPackage() == nil || a.currentPackage().HeaderETag != `"v1"` {
		t.Fatalf("304 before v3 marker replaced package: %+v", a.currentPackage())
	}
	if !a.isReportPaused() {
		t.Fatal("304 before first v3 accept cleared the reporting pause")
	}
}

func TestFirstV3PendingKeepsV2Current(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 9, 2, 2, 0, 5, 0, time.UTC)
	seedMedia(t, dir, 19, "/clip.ts")
	writeDiskPackage(t, dir, pkgAt(start, 19, []int{7}))
	nextRaw := start.UTC().Format(time.RFC3339)
	h := &fakeHub{pkg: hub.Package{
		HeaderETag: `"v3"`,
		Entries: []hub.Entry{{
			Position:        1,
			StartsAt:        &nextRaw,
			DurationSeconds: 30,
			ScreenIDs:       []int{7},
			Media:           hub.Media{ID: 52, URL: "/next.ts", MimeType: "video/mp2t"},
		}},
	}}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	a.poll(context.Background())
	if a.currentPackage() == nil || a.currentPackage().Entries[0].Media.ID != 19 {
		t.Fatalf("current must stay v2: %+v", a.currentPackage())
	}
	if a.currentPending() == nil || a.currentPending().Entries[0].Media.URL != "/next.ts" {
		t.Fatalf("pending must be joined v3: %+v", a.currentPending())
	}
	source, err := os.ReadFile(filepath.Join(dir, "package.source"))
	if err != nil || strings.TrimSpace(string(source)) != "v3" {
		t.Fatalf("package.source %q err %v", source, err)
	}

	restarted, _ := newTestAgent(t, testCfg(dir), &fakeHub{pkgErr: errors.New("offline")}, &fakePlayer{})
	if restarted.currentPackage() == nil || restarted.currentPackage().Entries[0].Media.ID != 19 {
		t.Fatalf("restart lost v2 current: %+v", restarted.currentPackage())
	}
	if restarted.currentPending() == nil || restarted.currentPending().Entries[0].Media.ID != 52 {
		t.Fatalf("restart lost v3 pending: %+v", restarted.currentPending())
	}
	if restarted.fetchETag() != `"v3"` {
		t.Fatalf("restart etag %q", restarted.fetchETag())
	}
}

func TestV3PromoteWritesJoinedDiskAndSource(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 9, 2, 2, 0, 5, 0, time.UTC)
	seedMedia(t, dir, 19, "/clip.ts")
	pkg := pkgAt(start, 19, []int{7})
	pkg.HeaderETag = `"v3"`
	h := &fakeHub{pkg: pkg}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	a.poll(context.Background())
	waitCache(t, a)
	body, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(body, []byte(`"media"`)) || !bytes.Contains(body, []byte("/clip.ts")) {
		t.Fatalf("disk package is not joined: %s", body)
	}
	source, err := os.ReadFile(filepath.Join(dir, "package.source"))
	if err != nil || strings.TrimSpace(string(source)) != "v3" {
		t.Fatalf("package.source %q err %v", source, err)
	}

	restarted, _ := newTestAgent(t, testCfg(dir), &fakeHub{pkgErr: errors.New("offline")}, &fakePlayer{})
	if restarted.currentPackage() == nil || restarted.currentPackage().Entries[0].Media.ID != 19 {
		t.Fatalf("restart did not load joined v3: %+v", restarted.currentPackage())
	}
	if restarted.fetchETag() != `"v3"` {
		t.Fatalf("restart etag %q", restarted.fetchETag())
	}
}

func TestUnjoinedV3DecodeDoesNotPromoteOrPrune(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 9, 2, 2, 0, 5, 0, time.UTC)
	seedMedia(t, dir, 19, "/clip.ts")
	writeDiskPackage(t, dir, pkgAt(start, 19, []int{7}))
	raw := []byte(`{"entries":[{"position":1,"starts_at":"2026-09-02T02:00:00Z","duration_seconds":30,"screen_ids":[7],"media_id":19}]}`)
	var decoded hub.Package
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Entries) == 0 || decoded.Entries[0].Media.ID != 0 {
		t.Fatalf("fixture must decode as non-empty entries with empty media: %+v", decoded)
	}
	h := &fakeHub{pkg: decoded}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	a.poll(context.Background())
	waitCache(t, a)
	if a.currentPackage() == nil || a.currentPackage().Entries[0].Media.ID != 19 {
		t.Fatalf("unjoined body promoted: %+v", a.currentPackage())
	}
	if _, err := os.Stat(filepath.Join(dir, "media", "19")); err != nil {
		t.Fatal("v2 cache file was pruned")
	}
}

func TestStoredV3CoveringFindsStartedClip(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 9, 2, 2, 0, 0, 0, time.UTC)
	seedMedia(t, dir, 19, "/clip.ts")
	pkg := pkgAt(start, 19, []int{7})
	pkg.HeaderETag = `"v3"`
	writeDiskPackage(t, dir, pkg)
	if err := os.WriteFile(filepath.Join(dir, "package.source"), []byte("v3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := &fakePlayer{}
	a, _ := newTestAgent(t, testCfg(dir), &fakeHub{pkgErr: errors.New("offline")}, p)
	a.now = func() time.Time { return start.Add(time.Second) }
	tickWait(t, a)
	if p.starts != 1 {
		t.Fatalf("started clip missing from covering: starts=%d", p.starts)
	}
}

func TestV3NotFoundKeepsV2DiskAndLeavesEmptyDiskDark(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 9, 2, 2, 0, 5, 0, time.UTC)
	seedMedia(t, dir, 19, "/clip.ts")
	writeDiskPackage(t, dir, pkgAt(start, 19, []int{7}))
	h := &fakeHub{
		cfg: hub.Config{
			StationID: 1,
			Screens:   []hub.Screen{{ID: 7, ADBSerial: "192.168.1.21:5555"}},
		},
		pkgErr: errors.New("hub package: status 404"),
	}
	p := &fakePlayer{}
	a, _ := newTestAgent(t, testCfg(dir), h, p)
	a.now = func() time.Time { return start.Add(time.Second) }
	a.poll(context.Background())
	tickWait(t, a)
	if a.currentPackage() == nil || a.currentPackage().Entries[0].Media.ID != 19 {
		t.Fatalf("404 dropped v2 package: %+v", a.currentPackage())
	}
	if p.starts != 1 {
		t.Fatalf("404 stopped v2 playback: starts=%d", p.starts)
	}

	empty := t.TempDir()
	dark, _ := newTestAgent(t, testCfg(empty), &fakeHub{pkgErr: errors.New("hub package: status 404")}, &fakePlayer{})
	dark.poll(context.Background())
	if dark.currentPackage() != nil {
		t.Fatalf("empty disk gained a package: %+v", dark.currentPackage())
	}
}

func TestLoadDiskRejectsUnjoinedSnapshotsAndKeepsV2Pending(t *testing.T) {
	dir := t.TempDir()
	seedMedia(t, dir, 19, "/clip.ts")
	unjoined := []byte(`{"header_etag":"\"bad\"","entries":[{"position":1,"starts_at":"2026-09-02T02:00:00Z","duration_seconds":30,"screen_ids":[7],"media_id":19}]}`)
	if err := os.WriteFile(filepath.Join(dir, "package.json"), unjoined, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.pending.json"), unjoined, 0o600); err != nil {
		t.Fatal(err)
	}
	rejected, _ := newTestAgent(t, testCfg(dir), &fakeHub{pkgErr: errors.New("offline")}, &fakePlayer{})
	if rejected.currentPackage() != nil || rejected.currentPending() != nil {
		t.Fatalf("unjoined disk loaded: current=%+v pending=%+v", rejected.currentPackage(), rejected.currentPending())
	}
	rejected.poll(context.Background())
	if _, err := os.Stat(filepath.Join(dir, "media", "19")); err != nil {
		t.Fatal("rejected disk pruned the cached clip")
	}

	kept := t.TempDir()
	start := time.Date(2026, 9, 2, 2, 0, 5, 0, time.UTC)
	seedMedia(t, kept, 19, "/clip.ts")
	writeDiskPackage(t, kept, pkgAt(start, 19, []int{7}))
	pending := pkgAt(start, 52, []int{7})
	pending.HeaderETag = `"v2-pending"`
	raw, err := json.Marshal(pending)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kept, "package.pending.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kept, "package.pending.etagheader"), []byte(pending.HeaderETag), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, _ := newTestAgent(t, testCfg(kept), &fakeHub{pkgErr: errors.New("offline")}, &fakePlayer{})
	if loaded.currentPackage() == nil || loaded.currentPackage().Entries[0].Media.ID != 19 {
		t.Fatalf("v2 current lost: %+v", loaded.currentPackage())
	}
	if loaded.currentPending() == nil || loaded.currentPending().Entries[0].Media.ID != 52 {
		t.Fatalf("v2 pending lost: %+v", loaded.currentPending())
	}
	if loaded.fetchETag() != "" {
		t.Fatalf("upgrade boot sent %q before first v3 accept", loaded.fetchETag())
	}
}

func TestEmptyV3PackagePromotesAndPrunesV2Cache(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 9, 2, 2, 0, 5, 0, time.UTC)
	seedMedia(t, dir, 19, "/clip.ts")
	writeDiskPackage(t, dir, pkgAt(start, 19, []int{7}))
	h := &fakeHub{pkg: hub.Package{HeaderETag: `"empty"`, Entries: []hub.Entry{}}}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	a.poll(context.Background())
	waitCache(t, a)
	if a.currentPackage() == nil || len(a.currentPackage().Entries) != 0 {
		t.Fatalf("empty v3 package was not promoted: %+v", a.currentPackage())
	}
	if _, err := os.Stat(filepath.Join(dir, "media", "19")); !os.IsNotExist(err) {
		t.Fatal("empty v3 promote kept the previous v2 cache file")
	}
	source, err := os.ReadFile(filepath.Join(dir, "package.source"))
	if err != nil || strings.TrimSpace(string(source)) != "v3" {
		t.Fatalf("package.source %q err %v", source, err)
	}
}

func ptrPkg(pkg hub.Package) *hub.Package { return &pkg }
