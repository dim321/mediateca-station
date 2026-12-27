package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
	for (hits.Load() == 0 || !a.cache.Ready(19, "/clip.ts")) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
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
	for (hits.Load() == 0 || !a.cache.Ready(19, "/clip.ts")) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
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

func TestDayCacheSkipsTomorrowMedia(t *testing.T) {
	var todayHits, tomorrowHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/today.ts":
			todayHits.Add(1)
			_, _ = w.Write([]byte("ts-today"))
		case "/tomorrow.ts":
			tomorrowHits.Add(1)
			_, _ = w.Write([]byte("ts-tomorrow"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	pkg := datedHorizonPackage(now)
	writeDiskPackage(t, dir, pkg)
	writeDiskConfig(t, dir, openHoursConfig())

	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	a, _ := newTestAgent(t, cfg, &fakeHub{cfg: openHoursConfig(), pkg: pkg}, &fakePlayer{})
	a.now = func() time.Time { return now }

	a.kickCache(context.Background())
	waitCache(t, a)

	if todayHits.Load() < 1 {
		t.Fatal("day cache must download today's media")
	}
	if tomorrowHits.Load() != 0 {
		t.Fatalf("day cache requested tomorrow media hits=%d", tomorrowHits.Load())
	}
	if !a.cache.Ready(1, "/today.ts") {
		t.Fatal("today media not stored")
	}
	if a.cache.Ready(2, "/tomorrow.ts") {
		t.Fatal("tomorrow media stored during day")
	}
}

func TestNightCacheDownloadsTomorrowMedia(t *testing.T) {
	var todayHits, tomorrowHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/today.ts":
			todayHits.Add(1)
			_, _ = w.Write([]byte("ts-today"))
		case "/tomorrow.ts":
			tomorrowHits.Add(1)
			_, _ = w.Write([]byte("ts-tomorrow"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 19, 0, 0, 0, time.UTC)
	pkg := datedHorizonPackage(now)
	writeDiskPackage(t, dir, pkg)
	writeDiskConfig(t, dir, openHoursConfig())

	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	a, _ := newTestAgent(t, cfg, &fakeHub{cfg: openHoursConfig(), pkg: pkg}, &fakePlayer{})
	a.now = func() time.Time { return now }

	a.maybeRetryMissingCache(context.Background())
	waitCache(t, a)

	if tomorrowHits.Load() < 1 {
		t.Fatal("night cache must request tomorrow media")
	}
	if !a.cache.Ready(2, "/tomorrow.ts") {
		t.Fatal("night cache did not store tomorrow media")
	}
	if todayHits.Load() < 1 {
		t.Fatal("night cache must still download today's missing media")
	}
}

func TestDayCacheKeepsTomorrowFile(t *testing.T) {
	var tomorrowHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/today.ts":
			_, _ = w.Write([]byte("ts-today"))
		case "/tomorrow.ts":
			tomorrowHits.Add(1)
			_, _ = w.Write([]byte("ts-tomorrow"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	pkg := datedHorizonPackage(now)
	writeDiskPackage(t, dir, pkg)
	writeDiskConfig(t, dir, openHoursConfig())
	seedMedia(t, dir, 2, "/tomorrow.ts")

	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	a, _ := newTestAgent(t, cfg, &fakeHub{cfg: openHoursConfig(), pkg: pkg}, &fakePlayer{})
	a.now = func() time.Time { return now }

	a.kickCache(context.Background())
	waitCache(t, a)

	if tomorrowHits.Load() != 0 {
		t.Fatalf("day cache requested tomorrow media hits=%d", tomorrowHits.Load())
	}
	if !a.cache.Ready(2, "/tomorrow.ts") {
		t.Fatal("day cache deleted tomorrow's already-cached file")
	}
	if !a.cache.Ready(1, "/today.ts") {
		t.Fatal("today media not stored")
	}
}

func TestDayPendingPromotesWhenTodayReady(t *testing.T) {
	var tomorrowHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/today.ts":
			_, _ = w.Write([]byte("ts-today"))
		case "/tomorrow.ts":
			tomorrowHits.Add(1)
			_, _ = w.Write([]byte("ts-tomorrow"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	pkg := datedHorizonPackage(now)
	writeDiskPending(t, dir, pkg)
	writeDiskConfig(t, dir, openHoursConfig())

	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	a, _ := newTestAgent(t, cfg, &fakeHub{cfg: openHoursConfig(), pkg: pkg}, &fakePlayer{})
	a.now = func() time.Time { return now }

	a.kickCache(context.Background())
	waitCache(t, a)

	if tomorrowHits.Load() != 0 {
		t.Fatalf("day cache requested tomorrow media hits=%d", tomorrowHits.Load())
	}
	if a.currentPending() != nil {
		t.Fatal("pending package stayed pending while tomorrow clips were missing")
	}
	if a.currentPackage() == nil || a.currentPackage().HeaderETag != `"horizon"` {
		t.Fatalf("daytime promote did not happen: %+v", a.currentPackage())
	}
	if !a.cache.Ready(1, "/today.ts") {
		t.Fatal("today media not stored")
	}
}

func TestOpenHoursMissingTomorrowDoesNotRetry(t *testing.T) {
	var tomorrowHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/today.ts":
			_, _ = w.Write([]byte("ts-today"))
		case "/tomorrow.ts":
			tomorrowHits.Add(1)
			_, _ = w.Write([]byte("ts-tomorrow"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	pkg := datedHorizonPackage(now)
	writeDiskPackage(t, dir, pkg)
	writeDiskConfig(t, dir, openHoursConfig())
	seedMedia(t, dir, 1, "/today.ts")

	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	a, _ := newTestAgent(t, cfg, &fakeHub{cfg: openHoursConfig(), pkg: pkg}, &fakePlayer{})
	a.now = func() time.Time { return now }

	a.maybeRetryMissingCache(context.Background())
	waitCache(t, a)

	if tomorrowHits.Load() != 0 {
		t.Fatalf("open hours retry downloaded tomorrow media hits=%d", tomorrowHits.Load())
	}
	if a.packageHasMissingMedia() {
		t.Fatal("tomorrow-only miss must not count as missing during the day")
	}
}

func TestHeldCommandRunsOnceAcrossPolls(t *testing.T) {
	dir := t.TempDir()
	hold := make(chan struct{})
	started := make(chan struct{}, 1)
	h := &fakeHub{
		commands: []hub.Command{{
			ID: "cmd_held", ScreenID: 7, Type: "restart_stream", IssuedAt: "2026-12-28T10:00:00Z",
		}},
	}
	exec := &fakeCmdExec{hold: hold, start: started}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	a.cmdExec = exec

	a.pollCommands(context.Background())
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		close(hold)
		t.Fatal("held command did not start")
	}

	a.pollCommands(context.Background())
	time.Sleep(50 * time.Millisecond)
	close(hold)
	posted := waitCommandResults(t, h, 1)

	exec.mu.Lock()
	runs := append([]hub.Command(nil), exec.runs...)
	exec.mu.Unlock()
	if len(runs) != 1 || runs[0].ID != "cmd_held" {
		t.Fatalf("runs %+v want the held command once", runs)
	}
	if len(posted) != 1 || posted[0].CommandID != "cmd_held" || !posted[0].OK {
		t.Fatalf("results %+v", posted)
	}
}

func TestCacheTodayUsesAsiaKrasnoyarsk(t *testing.T) {
	dir := t.TempDir()
	cfg := openHoursConfig()
	cfg.TimeZone = "Asia/Krasnoyarsk"
	writeDiskConfig(t, dir, cfg)
	a, _ := newTestAgent(t, testCfg(dir), &fakeHub{cfg: cfg}, &fakePlayer{})
	// 18:00 UTC on 28 Dec is 01:00 on 29 Dec in Asia/Krasnoyarsk.
	a.now = func() time.Time { return time.Date(2026, 12, 28, 18, 0, 0, 0, time.UTC) }
	if got := a.cacheToday(); got != "2026-12-29" {
		t.Fatalf("cacheToday=%q want 2026-12-29", got)
	}
}

func TestCacheTodayInvalidZoneIsNotUTC(t *testing.T) {
	dir := t.TempDir()
	cfg := openHoursConfig()
	cfg.TimeZone = "Krasnoyarsk"
	writeDiskConfig(t, dir, cfg)
	a, buf := newTestAgent(t, testCfg(dir), &fakeHub{cfg: cfg}, &fakePlayer{})
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	if got := a.cacheToday(); got == "2026-12-28" {
		t.Fatal("invalid zone must not fall back to the UTC date")
	}
	if a.nightNow() {
		t.Fatal("invalid zone must not count as night")
	}
	if !strings.Contains(buf.String(), "Krasnoyarsk") {
		t.Fatalf("bad zone was not logged: %s", buf.String())
	}
}

func TestLivePackageCommitsStagedReplacement(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(r.URL.Path))
	}))
	defer srv.Close()

	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 19, 0, 0, 0, time.UTC)
	todayStart := now.Add(-9 * time.Hour).UTC().Format(time.RFC3339)
	laterStart := now.Add(15 * time.Hour).UTC().Format(time.RFC3339)
	pkg := hub.Package{
		HeaderETag: `"live-staged"`,
		Entries: []hub.Entry{
			{
				ForDate:         "2026-12-28",
				Position:        1,
				StartsAt:        &todayStart,
				DurationSeconds: 30,
				ScreenIDs:       []int{7},
				Media:           hub.Media{ID: 19, URL: "/today.ts", MimeType: "video/mp2t"},
			},
			{
				ForDate:         "2026-12-29",
				Position:        2,
				StartsAt:        &laterStart,
				DurationSeconds: 30,
				ScreenIDs:       []int{7},
				Media:           hub.Media{ID: 19, URL: "/later.ts", MimeType: "video/mp2t"},
			},
		},
	}
	writeDiskPackage(t, dir, pkg)
	writeDiskConfig(t, dir, openHoursConfig())
	seedMedia(t, dir, 19, "/today.ts")

	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	a, _ := newTestAgent(t, cfg, &fakeHub{cfg: openHoursConfig(), pkg: pkg}, &fakePlayer{})
	a.now = func() time.Time { return now }

	a.kickCache(context.Background())
	waitCache(t, a)

	if a.currentPending() != nil {
		t.Fatal("live package must stay current")
	}
	if !a.cache.Ready(19, "/later.ts") {
		t.Fatal("staged later clip was not published for the live package")
	}
	body, err := os.ReadFile(filepath.Join(dir, "media", "19"))
	if err != nil || string(body) != "/later.ts" {
		t.Fatalf("live body %q err %v", body, err)
	}
}

func TestShutdownReturnsWhileCommandCacheDownloadHeld(t *testing.T) {
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-time.After(30 * time.Second):
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	seedReady(t, dir, 19, "/clip.ts")
	writeDiskPackage(t, dir, pkgAt(now, 19, []int{7}))
	writeDiskConfig(t, dir, openHoursConfig())

	next := pkgAt(now, 52, []int{7})
	next.HeaderETag = `"held-cache"`
	next.Entries[0].Media.URL = "/held.ts"
	h := &fakeHub{
		cfg: openHoursConfig(),
		pkg: next,
		commands: []hub.Command{{
			ID: "cmd_sync_hold", Type: "sync_package", ScreenAbsent: true, IssuedAt: "2026-12-28T10:00:00Z",
		}},
	}
	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	a, _ := newTestAgent(t, cfg, h, &fakePlayer{})
	a.now = func() time.Time { return now }
	a.commandPollDelayFn = func() time.Duration { return time.Hour }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.loop(ctx) }()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("command-started cache download did not start")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown waited on a held command-started cache download")
	}
}

func TestNightCacheSkipsLaterDownloadAfterNightEnds(t *testing.T) {
	var todayHits, laterHits atomic.Int32
	releaseToday := make(chan struct{})
	todayStarted := make(chan struct{}, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/today-a.ts", "/today-b.ts":
			todayHits.Add(1)
			select {
			case todayStarted <- struct{}{}:
			default:
			}
			select {
			case <-releaseToday:
			case <-r.Context().Done():
				return
			}
			_, _ = w.Write([]byte(r.URL.Path))
		case "/later.ts":
			laterHits.Add(1)
			_, _ = w.Write([]byte("later"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	night := time.Date(2026, 12, 28, 19, 0, 0, 0, time.UTC)
	morning := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	todayStart := night.Add(-9 * time.Hour).UTC().Format(time.RFC3339)
	todayStartB := night.Add(-8 * time.Hour).UTC().Format(time.RFC3339)
	laterStart := night.Add(15 * time.Hour).UTC().Format(time.RFC3339)
	pkg := hub.Package{
		HeaderETag: `"night-end"`,
		Entries: []hub.Entry{
			{
				ForDate:         "2026-12-28",
				Position:        1,
				StartsAt:        &todayStart,
				DurationSeconds: 30,
				ScreenIDs:       []int{7},
				Media:           hub.Media{ID: 1, URL: "/today-a.ts", MimeType: "video/mp2t"},
			},
			{
				ForDate:         "2026-12-28",
				Position:        2,
				StartsAt:        &todayStartB,
				DurationSeconds: 30,
				ScreenIDs:       []int{7},
				Media:           hub.Media{ID: 2, URL: "/today-b.ts", MimeType: "video/mp2t"},
			},
			{
				ForDate:         "2026-12-29",
				Position:        3,
				StartsAt:        &laterStart,
				DurationSeconds: 30,
				ScreenIDs:       []int{7},
				Media:           hub.Media{ID: 3, URL: "/later.ts", MimeType: "video/mp2t"},
			},
		},
	}
	writeDiskPackage(t, dir, pkg)
	hoursCfg := openHoursConfig()
	hoursCfg.OperatingHours["tue"] = []hub.HoursWindow{{Start: "09:00", End: "18:00"}}
	writeDiskConfig(t, dir, hoursCfg)

	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	a, _ := newTestAgent(t, cfg, &fakeHub{cfg: hoursCfg, pkg: pkg}, &fakePlayer{})
	var clock atomic.Int64
	clock.Store(night.UnixNano())
	a.now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }

	a.kickCache(context.Background())
	deadline := time.Now().Add(2 * time.Second)
	for todayHits.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if todayHits.Load() < 2 {
		close(releaseToday)
		t.Fatal("night cache did not start both today downloads")
	}
	if laterHits.Load() != 0 {
		close(releaseToday)
		t.Fatal("later download started while today slots were held")
	}

	clock.Store(morning.UnixNano())
	close(releaseToday)
	waitCache(t, a)

	if laterHits.Load() != 0 {
		t.Fatalf("later-horizon download started after night ended hits=%d", laterHits.Load())
	}
	if !a.cache.Ready(1, "/today-a.ts") || !a.cache.Ready(2, "/today-b.ts") {
		t.Fatal("today downloads must finish after night ends")
	}
}

func TestColdStartDoesNotStorePackageWhenConfigFails(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	h := &fakeHub{
		cfgErr: errors.New("hub config timeout"),
		pkg:    pkgAt(now, 19, []int{7}),
	}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	a.now = func() time.Time { return now }

	a.coldStartIfNeeded(context.Background())
	waitCache(t, a)

	if a.currentPackage() != nil || a.currentPending() != nil {
		t.Fatal("cold start stored a package without stored config")
	}
	if _, err := os.Stat(filepath.Join(dir, "package.json")); err == nil {
		t.Fatal("package.json written without stored config")
	}
	if _, err := os.Stat(filepath.Join(dir, "package.pending.json")); err == nil {
		t.Fatal("pending package written without stored config")
	}

	restarted, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	if restarted.currentPackage() != nil || restarted.currentPending() != nil {
		t.Fatal("restart loaded a package that cold start should not have stored")
	}
}

func TestPendingPromotesWhenTodayReadyNextDay(t *testing.T) {
	var laterHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/today.ts":
			_, _ = w.Write([]byte("today"))
		case "/later.ts":
			laterHits.Add(1)
			_, _ = w.Write([]byte("later"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	todayStart := now.UTC().Format(time.RFC3339)
	laterStart := now.Add(24 * time.Hour).UTC().Format(time.RFC3339)
	pkg := hub.Package{
		HeaderETag: `"pending-next-day"`,
		Entries: []hub.Entry{
			{
				ForDate:         "2026-12-29",
				Position:        1,
				StartsAt:        &todayStart,
				DurationSeconds: 30,
				ScreenIDs:       []int{7},
				Media:           hub.Media{ID: 1, URL: "/today.ts", MimeType: "video/mp2t"},
			},
			{
				ForDate:         "2026-12-30",
				Position:        2,
				StartsAt:        &laterStart,
				DurationSeconds: 30,
				ScreenIDs:       []int{7},
				Media:           hub.Media{ID: 2, URL: "/later.ts", MimeType: "video/mp2t"},
			},
		},
	}
	writeDiskPending(t, dir, pkg)
	cfgHours := hub.Config{
		StationID: 1,
		TimeZone:  "UTC",
		OperatingHours: map[string][]hub.HoursWindow{
			"tue": {{Start: "09:00", End: "18:00"}},
		},
		Screens: []hub.Screen{{ID: 7, ADBSerial: "192.168.1.21:5555"}},
	}
	writeDiskConfig(t, dir, cfgHours)
	seedMedia(t, dir, 1, "/today.ts")

	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	a, _ := newTestAgent(t, cfg, &fakeHub{cfg: cfgHours, pkg: pkg}, &fakePlayer{})
	a.now = func() time.Time { return now }

	if a.currentPending() == nil {
		t.Fatal("pending package missing")
	}
	a.maybeRetryMissingCache(context.Background())
	waitCache(t, a)

	if laterHits.Load() != 0 {
		t.Fatalf("day retry downloaded later media hits=%d", laterHits.Load())
	}
	if a.currentPending() != nil {
		t.Fatal("pending package stayed pending after today's clips were ready")
	}
	if a.currentPackage() == nil || a.currentPackage().HeaderETag != `"pending-next-day"` {
		t.Fatalf("pending package did not promote: %+v", a.currentPackage())
	}
}

func TestFlushPlayEventsRetriesRetryablePost(t *testing.T) {
	dir := t.TempDir()
	h := &fakeHub{
		postSeq: []int{500, 201, 201},
		commands: []hub.Command{{
			ID: "cmd_flush_retry", Type: "flush_play_events", ScreenAbsent: true, IssuedAt: "2026-12-28T10:00:00Z",
		}},
	}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	first := report.Event{ScreenID: 7, MediaAssetID: 19, StartedAt: time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)}
	second := report.Event{ScreenID: 7, MediaAssetID: 20, StartedAt: time.Date(2026, 12, 28, 10, 1, 0, 0, time.UTC)}
	if err := a.queue.Enqueue(first, "7:19:2026-12-28T10:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if err := a.queue.Enqueue(second, "7:20:2026-12-28T10:01:00Z"); err != nil {
		t.Fatal(err)
	}

	a.pollCommands(context.Background())
	posted := waitCommandResults(t, h, 1)

	statuses, media := h.playPosts()
	if len(statuses) < 2 {
		t.Fatalf("PostPlayEvent statuses=%v want retry after 500", statuses)
	}
	if statuses[0] != 500 {
		t.Fatalf("first status=%d want 500", statuses[0])
	}
	if len(media) < 2 || media[len(media)-1] != 20 {
		t.Fatalf("later play event was not posted media=%v", media)
	}
	_, queued, err := a.queue.Peek()
	if err != nil || queued {
		t.Fatalf("queue leftover ok=%v err=%v", queued, err)
	}
	if len(posted) != 1 || posted[0].CommandID != "cmd_flush_retry" || !posted[0].OK {
		t.Fatalf("results %+v", posted)
	}
}

func TestUnloadableZoneKeepsPreviousDatedPackage(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	prev := datedHorizonPackage(now)
	prev.HeaderETag = `"prev-dated"`
	seedMedia(t, dir, 1, "/today.ts")
	seedMedia(t, dir, 2, "/tomorrow.ts")
	writeDiskPackage(t, dir, prev)

	badCfg := openHoursConfig()
	badCfg.TimeZone = "Krasnoyarsk"
	writeDiskConfig(t, dir, badCfg)

	next := datedHorizonPackage(now)
	next.HeaderETag = `"next-dated"`
	next.Entries[0].Media.ID = 52
	next.Entries[0].Media.URL = "/next-today.ts"
	next.Entries[1].Media.ID = 53
	next.Entries[1].Media.URL = "/next-tomorrow.ts"
	h := &fakeHub{
		cfg: badCfg,
		pkg: next,
		commands: []hub.Command{{
			ID: "cmd_sync_bad_tz", Type: "sync_package", ScreenAbsent: true, IssuedAt: "2026-12-28T10:00:00Z",
		}},
	}
	a, _ := newTestAgent(t, testCfg(dir), h, &fakePlayer{})
	a.now = func() time.Time { return now }

	a.pollCommands(context.Background())
	posted := waitCommandResults(t, h, 1)
	waitCache(t, a)

	if len(posted) != 1 || posted[0].CommandID != "cmd_sync_bad_tz" {
		t.Fatalf("results %+v", posted)
	}
	got := a.currentPackage()
	if got == nil || got.HeaderETag != `"prev-dated"` {
		t.Fatalf("previous package replaced: %+v pending=%+v", got, a.currentPending())
	}
	if _, err := os.Stat(filepath.Join(dir, "media", "1")); err != nil {
		t.Fatal("current clip pruned after unloadable zone package")
	}
	if !a.cache.Ready(1, "/today.ts") {
		t.Fatal("current clip is no longer ready")
	}
}

func TestNightEndDownloadsClipThatIsTodayInOtherPackage(t *testing.T) {
	var todayHits, sharedHits atomic.Int32
	releaseToday := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/today-a.ts", "/today-b.ts":
			todayHits.Add(1)
			select {
			case <-releaseToday:
			case <-r.Context().Done():
				return
			}
			_, _ = w.Write([]byte(r.URL.Path))
		case "/shared.ts":
			sharedHits.Add(1)
			_, _ = w.Write([]byte("shared"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	night := time.Date(2026, 12, 28, 19, 0, 0, 0, time.UTC)
	morning := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	todayStart := night.Add(-9 * time.Hour).UTC().Format(time.RFC3339)
	todayStartB := night.Add(-8 * time.Hour).UTC().Format(time.RFC3339)
	laterStart := night.Add(15 * time.Hour).UTC().Format(time.RFC3339)
	current := hub.Package{
		HeaderETag: `"live-shared"`,
		Entries: []hub.Entry{
			{
				ForDate:         "2026-12-28",
				Position:        1,
				StartsAt:        &todayStart,
				DurationSeconds: 30,
				ScreenIDs:       []int{7},
				Media:           hub.Media{ID: 1, URL: "/today-a.ts", MimeType: "video/mp2t"},
			},
			{
				ForDate:         "2026-12-28",
				Position:        2,
				StartsAt:        &todayStartB,
				DurationSeconds: 30,
				ScreenIDs:       []int{7},
				Media:           hub.Media{ID: 2, URL: "/today-b.ts", MimeType: "video/mp2t"},
			},
			{
				ForDate:         "2026-12-28",
				Position:        3,
				StartsAt:        &todayStart,
				DurationSeconds: 30,
				ScreenIDs:       []int{7},
				Media:           hub.Media{ID: 5, URL: "/shared.ts", MimeType: "video/mp2t"},
			},
		},
	}
	pending := hub.Package{
		HeaderETag: `"pending-shared"`,
		Entries: []hub.Entry{
			{
				ForDate:         "2026-12-29",
				Position:        1,
				StartsAt:        &laterStart,
				DurationSeconds: 30,
				ScreenIDs:       []int{7},
				Media:           hub.Media{ID: 5, URL: "/shared.ts", MimeType: "video/mp2t"},
			},
		},
	}
	writeDiskPackage(t, dir, current)
	writeDiskPending(t, dir, pending)
	hoursCfg := openHoursConfig()
	hoursCfg.OperatingHours["tue"] = []hub.HoursWindow{{Start: "09:00", End: "18:00"}}
	writeDiskConfig(t, dir, hoursCfg)

	cfg := testCfg(dir)
	cfg.HubBaseURL = srv.URL
	a, _ := newTestAgent(t, cfg, &fakeHub{cfg: hoursCfg, pkg: pending}, &fakePlayer{})
	var clock atomic.Int64
	clock.Store(night.UnixNano())
	a.now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }

	a.kickCache(context.Background())
	deadline := time.Now().Add(2 * time.Second)
	for todayHits.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if todayHits.Load() < 2 {
		close(releaseToday)
		t.Fatal("night cache did not start both today downloads")
	}
	if sharedHits.Load() != 0 {
		close(releaseToday)
		t.Fatal("shared download started while today slots were held")
	}

	clock.Store(morning.UnixNano())
	close(releaseToday)
	waitCache(t, a)

	if sharedHits.Load() < 1 {
		t.Fatal("clip that is today in the pending package was skipped after night ended")
	}
	if !a.cache.Available(5, "/shared.ts") {
		t.Fatal("shared clip was not stored after night ended")
	}
}

func datedHorizonPackage(now time.Time) hub.Package {
	todayStart := now.UTC().Format(time.RFC3339)
	tomorrowStart := now.UTC().Add(24 * time.Hour).Format(time.RFC3339)
	today := now.UTC().Format("2006-01-02")
	tomorrow := now.UTC().Add(24 * time.Hour).Format("2006-01-02")
	return hub.Package{
		HeaderETag: `"horizon"`,
		Entries: []hub.Entry{
			{
				ForDate:         today,
				Position:        1,
				StartsAt:        &todayStart,
				DurationSeconds: 30,
				ScreenIDs:       []int{7},
				Media:           hub.Media{ID: 1, URL: "/today.ts", MimeType: "video/mp2t"},
			},
			{
				ForDate:         tomorrow,
				Position:        2,
				StartsAt:        &tomorrowStart,
				DurationSeconds: 30,
				ScreenIDs:       []int{7},
				Media:           hub.Media{ID: 2, URL: "/tomorrow.ts", MimeType: "video/mp2t"},
			},
		},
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

func writeDiskPending(t *testing.T, dir string, pkg hub.Package) {
	t.Helper()
	raw, err := json.Marshal(pkg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.pending.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package.pending.etagheader"), []byte(pkg.HeaderETag), 0o600); err != nil {
		t.Fatal(err)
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
