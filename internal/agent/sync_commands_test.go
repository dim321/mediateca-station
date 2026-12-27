package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"mediateca-station/internal/hub"
	"mediateca-station/internal/report"
	"mediateca-station/internal/tv"
)

func TestCommandPollDelayStaysWithinJitter(t *testing.T) {
	for i := 0; i < 200; i++ {
		d := commandPollDelay()
		if d < 45*time.Second || d > 75*time.Second {
			t.Fatalf("delay=%s", d)
		}
	}
}

func TestWorkingHoursPollHitsOnlyCommands(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	pkg := pkgAt(now, 19, []int{7})
	writeDiskPackage(t, dir, pkg)
	writeDiskConfig(t, dir, openHoursConfig())

	h := &fakeHub{
		cfg:  openHoursConfig(),
		pkg:  pkg,
		post: 201,
	}
	cfg := testCfg(dir)
	cfg.PollInterval = 20 * time.Millisecond
	a, _ := newTestAgent(t, cfg, h, &fakePlayer{})
	a.now = func() time.Time { return now }
	a.telemetryInterval = 20 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.loop(ctx) }()

	deadline := time.Now().Add(2 * time.Second)
	for h.commandFetches() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond)
	cancel()
	<-done

	if h.commandFetches() < 1 {
		t.Fatalf("FetchCommands=%d want >= 1", h.commandFetches())
	}
	if h.configFetches() != 0 {
		t.Fatalf("FetchConfig=%d want 0", h.configFetches())
	}
	if h.packageFetches() != 0 {
		t.Fatalf("FetchPackage=%d want 0", h.packageFetches())
	}
	if h.telemetryPosts() != 0 {
		t.Fatalf("PostTelemetry=%d want 0", h.telemetryPosts())
	}
	_, media := h.playPosts()
	if len(media) != 0 {
		t.Fatalf("PostPlayEvent=%v want 0", media)
	}
}

func TestColdStartFetchesPackageOnceWhenDiskEmpty(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	h := &fakeHub{
		cfg: openHoursConfig(),
		pkg: pkgAt(now, 19, []int{7}),
	}
	cfg := testCfg(dir)
	cfg.PollInterval = 20 * time.Millisecond
	a, _ := newTestAgent(t, cfg, h, &fakePlayer{})
	a.now = func() time.Time { return now }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.loop(ctx) }()

	deadline := time.Now().Add(2 * time.Second)
	for h.packageFetches() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond)
	cancel()
	<-done

	if h.configFetches() != 1 {
		t.Fatalf("FetchConfig=%d want 1 cold start", h.configFetches())
	}
	if h.packageFetches() != 1 {
		t.Fatalf("FetchPackage=%d want 1 cold start", h.packageFetches())
	}
	if h.commandFetches() != 1 {
		t.Fatalf("FetchCommands=%d want 1 cold start", h.commandFetches())
	}
	if a.currentPackage() == nil && a.currentPending() == nil {
		t.Fatal("cold start did not accept a package")
	}
}

func TestColdStart401DoesNotFetchCommands(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	h := &fakeHub{
		cfgErr:      hub.ErrUnauthorized,
		pkg:         pkgAt(now, 19, []int{7}),
		fetchCmdErr: hub.ErrUnauthorized,
	}
	cfg := testCfg(dir)
	a, _ := newTestAgent(t, cfg, h, &fakePlayer{})
	a.now = func() time.Time { return now }
	a.commandPollDelayFn = func() time.Duration { return 20 * time.Millisecond }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.loop(ctx) }()

	deadline := time.Now().Add(2 * time.Second)
	for !a.isReportPaused() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !a.isReportPaused() {
		cancel()
		<-done
		t.Fatal("cold start 401 did not pause reporting")
	}

	deadline = time.Now().Add(2 * time.Second)
	for h.commandFetches() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	if !a.isReportPaused() {
		t.Fatal("repeated commands 401 must keep reporting paused")
	}
	if h.commandFetches() < 1 {
		t.Fatalf("FetchCommands=%d want timer polls after cold-start 401", h.commandFetches())
	}
	if h.packageFetches() != 0 {
		t.Fatalf("FetchPackage=%d want 0 after config 401", h.packageFetches())
	}
	if h.configFetches() != 1 {
		t.Fatalf("FetchConfig=%d want 1 cold start", h.configFetches())
	}
	if h.telemetryPosts() != 0 {
		t.Fatalf("PostTelemetry=%d want 0", h.telemetryPosts())
	}
}

func TestCommandPollTimerHitsOnlyCommands(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	pkg := pkgAt(now, 19, []int{7})
	writeDiskPackage(t, dir, pkg)
	writeDiskConfig(t, dir, openHoursConfig())

	h := &fakeHub{
		cfg:  openHoursConfig(),
		pkg:  pkg,
		post: 201,
	}
	cfg := testCfg(dir)
	a, _ := newTestAgent(t, cfg, h, &fakePlayer{})
	a.now = func() time.Time { return now }
	a.commandPollDelayFn = func() time.Duration { return 20 * time.Millisecond }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.loop(ctx) }()

	deadline := time.Now().Add(2 * time.Second)
	for h.commandFetches() < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	if h.commandFetches() < 3 {
		t.Fatalf("FetchCommands=%d want >= 3 timer ticks", h.commandFetches())
	}
	if h.configFetches() != 0 {
		t.Fatalf("FetchConfig=%d want 0", h.configFetches())
	}
	if h.packageFetches() != 0 {
		t.Fatalf("FetchPackage=%d want 0", h.packageFetches())
	}
	if h.telemetryPosts() != 0 {
		t.Fatalf("PostTelemetry=%d want 0", h.telemetryPosts())
	}
	_, media := h.playPosts()
	if len(media) != 0 {
		t.Fatalf("PostPlayEvent=%v want 0", media)
	}
}

func TestCommandPollTimerKeepsFetchingAfter401(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	pkg := pkgAt(now, 19, []int{7})
	writeDiskPackage(t, dir, pkg)
	writeDiskConfig(t, dir, openHoursConfig())

	h := &fakeHub{
		cfg:         openHoursConfig(),
		pkg:         pkg,
		post:        201,
		fetchCmdErr: hub.ErrUnauthorized,
	}
	cfg := testCfg(dir)
	a, _ := newTestAgent(t, cfg, h, &fakePlayer{})
	a.now = func() time.Time { return now }
	a.commandPollDelayFn = func() time.Duration { return 20 * time.Millisecond }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.loop(ctx) }()

	deadline := time.Now().Add(2 * time.Second)
	for !a.isReportPaused() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !a.isReportPaused() {
		cancel()
		<-done
		t.Fatal("commands 401 did not pause reporting")
	}
	after401 := h.commandFetches()
	deadline = time.Now().Add(2 * time.Second)
	for h.commandFetches() <= after401 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	if after401 < 1 {
		t.Fatalf("FetchCommands=%d want >= 1 before later ticks", after401)
	}
	if h.commandFetches() <= after401 {
		t.Fatalf("FetchCommands=%d want > %d while paused", h.commandFetches(), after401)
	}
	if !a.isReportPaused() {
		t.Fatal("repeated commands 401 must keep reporting paused")
	}
	if h.configFetches() != 0 || h.packageFetches() != 0 {
		t.Fatalf("config=%d package=%d want quiet paused command poll", h.configFetches(), h.packageFetches())
	}
	if h.telemetryPosts() != 0 {
		t.Fatalf("PostTelemetry=%d want 0", h.telemetryPosts())
	}
	_, media := h.playPosts()
	if len(media) != 0 {
		t.Fatalf("PostPlayEvent=%v want 0", media)
	}
}

func TestCommandPollSuccessClears401Pause(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	pkg := pkgAt(now, 19, []int{7})
	writeDiskPackage(t, dir, pkg)
	writeDiskConfig(t, dir, openHoursConfig())

	h := &fakeHub{
		cfg:         openHoursConfig(),
		pkg:         pkg,
		post:        201,
		fetchCmdErr: hub.ErrUnauthorized,
	}
	exec := &fakeCmdExec{}
	cfg := testCfg(dir)
	a, _ := newTestAgent(t, cfg, h, &fakePlayer{})
	a.now = func() time.Time { return now }
	a.cmdExec = exec
	a.commandPollDelayFn = func() time.Duration { return 20 * time.Millisecond }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.loop(ctx) }()

	deadline := time.Now().Add(2 * time.Second)
	for !a.isReportPaused() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !a.isReportPaused() {
		cancel()
		<-done
		t.Fatal("commands 401 did not pause reporting")
	}

	h.setCommands([]hub.Command{{
		ID: "cmd_recover", ScreenID: 7, Type: "restart_stream", IssuedAt: "2026-12-28T10:00:00Z",
	}})
	h.setFetchCmdErr(nil)

	deadline = time.Now().Add(2 * time.Second)
	for a.isReportPaused() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		exec.mu.Lock()
		runs := len(exec.runs)
		exec.mu.Unlock()
		if runs == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	if a.isReportPaused() {
		t.Fatal("successful command poll did not clear reporting pause")
	}
	exec.mu.Lock()
	runs := append([]hub.Command(nil), exec.runs...)
	exec.mu.Unlock()
	if len(runs) != 1 || runs[0].ID != "cmd_recover" {
		t.Fatalf("runs %+v want recovered command", runs)
	}
	if h.configFetches() != 0 || h.packageFetches() != 0 {
		t.Fatalf("config=%d package=%d want no automatic resume", h.configFetches(), h.packageFetches())
	}
	if h.telemetryPosts() != 0 {
		t.Fatalf("PostTelemetry=%d want 0 automatic resume", h.telemetryPosts())
	}
	_, media := h.playPosts()
	if len(media) != 0 {
		t.Fatalf("PostPlayEvent=%v want 0 automatic resume", media)
	}
}

func TestOpenHoursTimerRetriesMissingClip(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/clip.ts" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		hits.Add(1)
		_, _ = w.Write([]byte("ts-open-hours"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	pkg := pkgAt(now, 19, []int{7})
	writeDiskPackage(t, dir, pkg)
	writeDiskConfig(t, dir, openHoursConfig())

	h := &fakeHub{cfg: openHoursConfig(), pkg: pkg, post: 201}
	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	a, _ := newTestAgent(t, cfg, h, &fakePlayer{})
	a.now = func() time.Time { return now }
	a.commandPollDelayFn = func() time.Duration { return 20 * time.Millisecond }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.loop(ctx) }()

	deadline := time.Now().Add(2 * time.Second)
	for h.commandFetches() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	waitCache(t, a)
	if err := os.Remove(filepath.Join(dir, "media", "19")); err != nil {
		cancel()
		<-done
		t.Fatal(err)
	}

	deadline = time.Now().Add(2 * time.Second)
	for hits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	waitCache(t, a)
	cancel()
	<-done

	if hits.Load() < 1 {
		t.Fatal("open hours timer must retry missing media")
	}
	if !a.cache.Ready(19, "/clip.ts") {
		t.Fatal("open hours timer did not restore missing media")
	}
	if h.configFetches() != 0 {
		t.Fatalf("FetchConfig=%d want 0", h.configFetches())
	}
	if h.packageFetches() != 0 {
		t.Fatalf("FetchPackage=%d want 0", h.packageFetches())
	}
	if h.telemetryPosts() != 0 {
		t.Fatalf("PostTelemetry=%d want 0", h.telemetryPosts())
	}
	_, media := h.playPosts()
	if len(media) != 0 {
		t.Fatalf("PostPlayEvent=%v want 0", media)
	}
}

func TestNightPollLoopKicksCache(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/clip.ts" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		hits.Add(1)
		_, _ = w.Write([]byte("ts-night-loop"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 19, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	pkg := pkgAt(now.Add(-9*time.Hour), 19, []int{7})
	writeDiskPackage(t, dir, pkg)
	nightCfg := openHoursConfig()
	writeDiskConfig(t, dir, nightCfg)

	h := &fakeHub{cfg: nightCfg, pkg: pkg, post: 201}
	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	a, _ := newTestAgent(t, cfg, h, &fakePlayer{})
	a.now = func() time.Time { return now }
	a.commandPollDelayFn = func() time.Duration { return 20 * time.Millisecond }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.loop(ctx) }()

	deadline := time.Now().Add(2 * time.Second)
	for h.commandFetches() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	waitCache(t, a)
	if err := os.Remove(filepath.Join(dir, "media", "19")); err != nil {
		cancel()
		<-done
		t.Fatal(err)
	}

	deadline = time.Now().Add(2 * time.Second)
	for hits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	waitCache(t, a)
	cancel()
	<-done

	if hits.Load() < 1 {
		t.Fatal("night poll loop must kick cache for missing media")
	}
	if !a.cache.Ready(19, "/clip.ts") {
		t.Fatal("night poll loop did not restore missing media")
	}
	if h.configFetches() != 0 || h.packageFetches() != 0 {
		t.Fatalf("config=%d package=%d want quiet night command poll", h.configFetches(), h.packageFetches())
	}
}

func TestUnknownHoursStayQuietWhenPackageOnDisk(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	writeDiskPackage(t, dir, pkgAt(now, 19, []int{7}))

	h := &fakeHub{post: 201}
	cfg := testCfg(dir)
	a, _ := newTestAgent(t, cfg, h, &fakePlayer{})
	a.now = func() time.Time { return now }
	a.commandPollDelayFn = func() time.Duration { return 20 * time.Millisecond }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.loop(ctx) }()

	deadline := time.Now().Add(2 * time.Second)
	for h.commandFetches() < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	if h.commandFetches() < 3 {
		t.Fatalf("FetchCommands=%d want >= 3 timer ticks", h.commandFetches())
	}
	if h.configFetches() != 0 || h.packageFetches() != 0 {
		t.Fatalf("config=%d package=%d want quiet unknown hours", h.configFetches(), h.packageFetches())
	}
	if h.telemetryPosts() != 0 {
		t.Fatalf("PostTelemetry=%d want 0", h.telemetryPosts())
	}
}

func TestUnknownHoursTimerDoesNotDownloadMissingClip(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("ts-unknown"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	writeDiskPackage(t, dir, pkgAt(now, 19, []int{7}))

	h := &fakeHub{post: 201}
	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	a, _ := newTestAgent(t, cfg, h, &fakePlayer{})
	a.now = func() time.Time { return now }
	a.commandPollDelayFn = func() time.Duration { return 20 * time.Millisecond }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.loop(ctx) }()

	deadline := time.Now().Add(2 * time.Second)
	for h.commandFetches() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	waitCache(t, a)
	if err := os.Remove(filepath.Join(dir, "media", "19")); err != nil {
		cancel()
		<-done
		t.Fatal(err)
	}

	afterStart := h.commandFetches()
	deadline = time.Now().Add(2 * time.Second)
	for h.commandFetches() < afterStart+3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	waitCache(t, a)
	cancel()
	<-done

	if h.commandFetches() < afterStart+3 {
		t.Fatalf("FetchCommands=%d want timer ticks after missing clip", h.commandFetches())
	}
	if hits.Load() != 0 {
		t.Fatalf("unknown hours timer started downloads hits=%d", hits.Load())
	}
	if a.cache.Ready(19, "/clip.ts") {
		t.Fatal("unknown hours timer restored missing media")
	}
	if h.configFetches() != 0 || h.packageFetches() != 0 {
		t.Fatalf("config=%d package=%d want quiet unknown hours", h.configFetches(), h.packageFetches())
	}
	if h.telemetryPosts() != 0 {
		t.Fatalf("PostTelemetry=%d want 0", h.telemetryPosts())
	}
	_, media := h.playPosts()
	if len(media) != 0 {
		t.Fatalf("PostPlayEvent=%v want 0", media)
	}
}

func TestGapTimerDoesNotRetryMissingClip(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("ts-gap"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 13, 30, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	pkg := pkgAt(now.Add(-4*time.Hour), 19, []int{7})
	writeDiskPackage(t, dir, pkg)
	writeDiskConfig(t, dir, gapHoursConfig())

	h := &fakeHub{cfg: gapHoursConfig(), pkg: pkg, post: 201}
	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	a, _ := newTestAgent(t, cfg, h, &fakePlayer{})
	a.now = func() time.Time { return now }
	a.commandPollDelayFn = func() time.Duration { return 20 * time.Millisecond }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.loop(ctx) }()

	deadline := time.Now().Add(2 * time.Second)
	for h.commandFetches() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	waitCache(t, a)
	if err := os.Remove(filepath.Join(dir, "media", "19")); err != nil {
		cancel()
		<-done
		t.Fatal(err)
	}

	afterStart := h.commandFetches()
	deadline = time.Now().Add(2 * time.Second)
	for h.commandFetches() < afterStart+3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	waitCache(t, a)
	cancel()
	<-done

	if h.commandFetches() < afterStart+3 {
		t.Fatalf("FetchCommands=%d want timer ticks during gap", h.commandFetches())
	}
	if hits.Load() != 0 {
		t.Fatalf("gap timer started a new retry hits=%d", hits.Load())
	}
	if a.cache.Ready(19, "/clip.ts") {
		t.Fatal("gap timer restored missing media")
	}
	if h.configFetches() != 0 || h.packageFetches() != 0 {
		t.Fatalf("config=%d package=%d want quiet gap poll", h.configFetches(), h.packageFetches())
	}
	if h.telemetryPosts() != 0 {
		t.Fatalf("PostTelemetry=%d want 0", h.telemetryPosts())
	}
	_, media := h.playPosts()
	if len(media) != 0 {
		t.Fatalf("PostPlayEvent=%v want 0", media)
	}
}

func TestMaybeRetryMissingCacheDownloadsAtNight(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/clip.ts" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		hits.Add(1)
		_, _ = w.Write([]byte("ts-night"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 19, 0, 0, 0, time.UTC)
	pkg := pkgAt(now.Add(-9*time.Hour), 19, []int{7})
	writeDiskPackage(t, dir, pkg)
	nightCfg := openHoursConfig()
	writeDiskConfig(t, dir, nightCfg)

	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	a, _ := newTestAgent(t, cfg, &fakeHub{cfg: nightCfg, pkg: pkg}, &fakePlayer{})
	a.now = func() time.Time { return now }

	a.maybeRetryMissingCache(context.Background())
	waitCache(t, a)
	if hits.Load() < 1 {
		t.Fatal("night poll must kick cache for missing media")
	}
	if !a.cache.Ready(19, "/clip.ts") {
		t.Fatal("night cache did not store missing media")
	}
}

func TestMaybeRetryMissingCacheSkipsGap(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("ts-gap-unit"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 13, 30, 0, 0, time.UTC)
	pkg := pkgAt(now.Add(-4*time.Hour), 19, []int{7})
	writeDiskPackage(t, dir, pkg)
	writeDiskConfig(t, dir, gapHoursConfig())

	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	a, _ := newTestAgent(t, cfg, &fakeHub{cfg: gapHoursConfig(), pkg: pkg}, &fakePlayer{})
	a.now = func() time.Time { return now }

	a.maybeRetryMissingCache(context.Background())
	waitCache(t, a)
	if hits.Load() != 0 {
		t.Fatalf("gap maybeRetryMissingCache downloaded hits=%d", hits.Load())
	}
}

func TestCommandPollTimerReTicksPlaybackAfterClockCorrection(t *testing.T) {
	dir := t.TempDir()
	// Schedule wake uses time.Until against the real clock. Anchor staleNow to
	// real UTC so the first wake stays in the future until we bump the fake clock.
	staleNow := time.Now().UTC().Truncate(time.Second)
	playAt := staleNow.Add(2 * time.Hour)
	correctedNow := playAt.Add(1 * time.Second)
	seedReady(t, dir, 19, "/clip.ts")
	pkg := pkgAt(playAt, 19, []int{7})
	writeDiskPackage(t, dir, pkg)

	h := &fakeHub{
		cfg: hub.Config{Screens: []hub.Screen{{ID: 7, ADBSerial: "192.168.1.21:5555"}}},
		pkg: pkg,
	}
	p := &fakePlayer{}
	cfg := testCfg(dir)
	a, buf := newTestAgent(t, cfg, h, p)

	var clock atomic.Int64
	clock.Store(staleNow.UnixNano())
	a.now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	a.commandPollDelayFn = func() time.Duration { return 20 * time.Millisecond }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.loop(ctx) }()

	deadline := time.Now().Add(2 * time.Second)
	for h.commandFetches() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if h.commandFetches() < 2 {
		cancel()
		<-done
		t.Fatal("command poll timer did not tick")
	}
	if p.startCount() != 0 {
		cancel()
		<-done
		t.Fatalf("started before clock correction starts=%d log=%s", p.startCount(), buf.String())
	}

	clock.Store(correctedNow.UnixNano())

	deadline = time.Now().Add(2 * time.Second)
	for p.startCount() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done

	if p.startCount() != 1 {
		t.Fatalf("starts=%d want 1 after command poll re-tick log=%s", p.startCount(), buf.String())
	}
	if h.configFetches() != 0 || h.packageFetches() != 0 {
		t.Fatalf("config=%d package=%d want quiet disk playback", h.configFetches(), h.packageFetches())
	}
}

func TestReportTelemetryCommandPostsOnce(t *testing.T) {
	dir := t.TempDir()
	h := &fakeHub{
		cfg: openHoursConfig(),
		pkg: pkgAt(time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC), 19, []int{7}),
		commands: []hub.Command{{
			ID: "cmd_tele", Type: "report_telemetry", ScreenAbsent: true, IssuedAt: "2026-12-28T10:00:00Z",
		}},
	}
	exec := &fakeCmdExec{}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	a.cmdExec = exec
	a.reachableFn = func(context.Context, string) bool { return false }
	a.tvStatusFn = func(context.Context, string) (tv.Status, error) {
		return tv.Status{}, errors.New("offline")
	}

	a.pollCommands(context.Background())
	posted := waitCommandResults(t, h, 1)

	if h.telemetryPosts() != 1 {
		t.Fatalf("PostTelemetry=%d want 1", h.telemetryPosts())
	}
	if len(posted) != 1 || posted[0].CommandID != "cmd_tele" || !posted[0].OK {
		t.Fatalf("results %+v", posted)
	}
	if posted[0].FinishedAt.IsZero() {
		t.Fatal("FinishedAt not set")
	}
	exec.mu.Lock()
	runs := append([]hub.Command(nil), exec.runs...)
	exec.mu.Unlock()
	if len(runs) != 0 {
		t.Fatalf("screen executor ran %+v", runs)
	}
}

func TestSyncPackageCommandFetchesConfigAndPackage(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	writeDiskPackage(t, dir, pkgAt(now, 19, []int{7}))
	writeDiskConfig(t, dir, openHoursConfig())

	h := &fakeHub{
		cfg: openHoursConfig(),
		pkg: pkgAt(now, 19, []int{7}),
		commands: []hub.Command{{
			ID: "cmd_sync", Type: "sync_package", ScreenAbsent: true, IssuedAt: "2026-12-28T10:00:00Z",
		}},
	}
	exec := &fakeCmdExec{}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	a.cmdExec = exec
	beforeCfg := h.configFetches()
	beforePkg := h.packageFetches()

	a.pollCommands(context.Background())
	posted := waitCommandResults(t, h, 1)

	if h.configFetches() <= beforeCfg {
		t.Fatalf("FetchConfig=%d want increase from %d", h.configFetches(), beforeCfg)
	}
	if h.packageFetches() <= beforePkg {
		t.Fatalf("FetchPackage=%d want increase from %d", h.packageFetches(), beforePkg)
	}
	if len(posted) != 1 || posted[0].CommandID != "cmd_sync" || !posted[0].OK {
		t.Fatalf("results %+v", posted)
	}
	if posted[0].FinishedAt.IsZero() {
		t.Fatal("FinishedAt not set")
	}
	if a.currentPackage() == nil && a.currentPending() == nil {
		t.Fatal("sync_package did not accept a package")
	}
	exec.mu.Lock()
	runs := append([]hub.Command(nil), exec.runs...)
	exec.mu.Unlock()
	if len(runs) != 0 {
		t.Fatalf("screen executor ran %+v", runs)
	}
}

func TestSyncPackageCommandFailedFetchKeepsPreviousPackage(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	prev := pkgAt(now, 19, []int{7})
	seedReady(t, dir, 19, "/clip.ts")
	writeDiskPackage(t, dir, prev)
	writeDiskConfig(t, dir, openHoursConfig())

	h := &fakeHub{
		cfg:    openHoursConfig(),
		pkgErr: errors.New("hub package timeout"),
		commands: []hub.Command{{
			ID: "cmd_sync_fail", Type: "sync_package", ScreenAbsent: true, IssuedAt: "2026-12-28T10:00:00Z",
		}},
	}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})

	a.pollCommands(context.Background())
	posted := waitCommandResults(t, h, 1)

	if h.packageFetches() < 1 {
		t.Fatalf("FetchPackage=%d want failed fetch attempt", h.packageFetches())
	}
	if len(posted) != 1 || posted[0].CommandID != "cmd_sync_fail" || posted[0].OK {
		t.Fatalf("results %+v", posted)
	}
	if posted[0].Error == nil || *posted[0].Error == "" {
		t.Fatalf("failed sync_package missing error: %+v", posted[0])
	}
	if posted[0].FinishedAt.IsZero() {
		t.Fatal("FinishedAt not set")
	}
	got := a.currentPackage()
	if got == nil || got.HeaderETag != prev.HeaderETag || len(got.Entries) != 1 || got.Entries[0].Media.ID != 19 {
		t.Fatalf("previous package replaced: %+v", got)
	}
}

func TestSyncPackageCommandFailedConfigKeepsPreviousPackage(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	prev := pkgAt(now, 19, []int{7})
	seedReady(t, dir, 19, "/clip.ts")
	writeDiskPackage(t, dir, prev)
	writeDiskConfig(t, dir, openHoursConfig())

	next := pkgAt(now, 19, []int{7})
	next.HeaderETag = `"v2"`
	h := &fakeHub{
		cfgErr: errors.New("hub config timeout"),
		pkg:    next,
		commands: []hub.Command{{
			ID: "cmd_sync_cfg_fail", Type: "sync_package", ScreenAbsent: true, IssuedAt: "2026-12-28T10:00:00Z",
		}},
	}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})

	a.pollCommands(context.Background())
	posted := waitCommandResults(t, h, 1)

	if h.configFetches() < 1 {
		t.Fatalf("FetchConfig=%d want failed fetch attempt", h.configFetches())
	}
	if len(posted) != 1 || posted[0].CommandID != "cmd_sync_cfg_fail" || posted[0].OK {
		t.Fatalf("results %+v", posted)
	}
	if posted[0].Error == nil || *posted[0].Error == "" {
		t.Fatalf("failed sync_package missing error: %+v", posted[0])
	}
	if posted[0].FinishedAt.IsZero() {
		t.Fatal("FinishedAt not set")
	}
	got := a.currentPackage()
	if got == nil || got.HeaderETag != prev.HeaderETag || len(got.Entries) != 1 || got.Entries[0].Media.ID != 19 {
		t.Fatalf("previous package replaced: %+v pending=%+v", got, a.currentPending())
	}
	if pending := a.currentPending(); pending != nil {
		t.Fatalf("previous package replaced by pending: %+v", pending)
	}
}

func TestFlushPlayEventsDrainsQueue(t *testing.T) {
	dir := t.TempDir()
	h := &fakeHub{
		post: 201,
		commands: []hub.Command{{
			ID: "cmd_flush", Type: "flush_play_events", ScreenAbsent: true, IssuedAt: "2026-12-28T10:00:00Z",
		}},
	}
	exec := &fakeCmdExec{}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	a.cmdExec = exec
	ev := report.Event{ScreenID: 7, MediaAssetID: 19, StartedAt: time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)}
	if err := a.queue.Enqueue(ev, "7:19:2026-12-28T10:00:00Z"); err != nil {
		t.Fatal(err)
	}

	a.pollCommands(context.Background())
	posted := waitCommandResults(t, h, 1)

	_, media := h.playPosts()
	if len(media) != 1 || media[0] != 19 {
		t.Fatalf("PostPlayEvent media=%v want [19]", media)
	}
	_, queued, err := a.queue.Peek()
	if err != nil || queued {
		t.Fatalf("queue leftover ok=%v err=%v", queued, err)
	}
	if len(posted) != 1 || posted[0].CommandID != "cmd_flush" || !posted[0].OK {
		t.Fatalf("results %+v", posted)
	}
	if posted[0].FinishedAt.IsZero() {
		t.Fatal("FinishedAt not set")
	}
	exec.mu.Lock()
	runs := append([]hub.Command(nil), exec.runs...)
	exec.mu.Unlock()
	if len(runs) != 0 {
		t.Fatalf("screen executor ran %+v", runs)
	}
}

func waitCommandResults(t *testing.T, h *fakeHub, n int) []hub.CommandResult {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		got := append([]hub.CommandResult(nil), h.commandResults...)
		h.mu.Unlock()
		if len(got) >= n {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.mu.Lock()
	got := append([]hub.CommandResult(nil), h.commandResults...)
	h.mu.Unlock()
	t.Fatalf("command results=%d want %d: %+v", len(got), n, got)
	return nil
}

func openHoursConfig() hub.Config {
	return hub.Config{
		StationID: 1,
		TimeZone:  "UTC",
		OperatingHours: map[string][]hub.HoursWindow{
			"mon": {{Start: "09:00", End: "18:00"}},
		},
		Screens: []hub.Screen{{ID: 7, ADBSerial: "192.168.1.21:5555"}},
	}
}

func gapHoursConfig() hub.Config {
	return hub.Config{
		StationID: 1,
		TimeZone:  "UTC",
		OperatingHours: map[string][]hub.HoursWindow{
			"mon": {{Start: "09:00", End: "13:00"}, {Start: "14:00", End: "18:00"}},
		},
		Screens: []hub.Screen{{ID: 7, ADBSerial: "192.168.1.21:5555"}},
	}
}

func writeDiskConfig(t *testing.T, dir string, cfg hub.Config) {
	t.Helper()
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}
