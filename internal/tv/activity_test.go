package tv

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func playerMux(playing bool, startHits *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/health":
			_, _ = w.Write([]byte(`{"app":"voxel-media-stream","version":"1.1.11","ok":true}`))
		case "/api/status":
			if playing || (startHits != nil && startHits.Load() > 0) {
				_, _ = w.Write([]byte(`{"playing":true,"url":"http://192.168.33.1:8091/","buffer_ms":1500,"orientation":0,"volume":50}`))
				return
			}
			_, _ = w.Write([]byte(`{"playing":false,"url":"","buffer_ms":0,"orientation":0,"volume":50}`))
		case "/api/start_stream":
			if startHits != nil {
				startHits.Add(1)
			}
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/set_orientation":
			_, _ = w.Write([]byte(`{"ok":true,"orientation":1}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}
}

func TestLaunchPlaybackPassesStreamURL(t *testing.T) {
	r := &recRunner{}
	d := &Device{Serial: "192.168.33.114:5555", Runner: r}
	if err := d.LaunchPlayback(context.Background(), "http://192.168.33.1:8091/", 1500); err != nil {
		t.Fatal(err)
	}
	if !r.hasSubslice("connect", "192.168.33.114:5555") {
		t.Fatalf("connect %v", r.calls)
	}
	if !r.hasSubslice("am", "start", "-n", "com.voxel.mediastream/.MainActivity", "--es", "url", "http://192.168.33.1:8091/", "--ei", "buffer_ms", "1500") {
		t.Fatalf("%v", r.calls)
	}
}

func TestEnsureActivitySkipsLaunchWhenHealthOK(t *testing.T) {
	srv := httptest.NewServer(playerMux(false, nil))
	defer srv.Close()
	r := &recRunner{}
	launched, err := EnsureActivity(context.Background(), &Agent{BaseURL: srv.URL, HTTP: srv.Client()}, &Device{Serial: "192.168.33.114:5555", Runner: r}, "http://192.168.33.1:8091/", 1500)
	if err != nil || launched {
		t.Fatalf("launched=%v err=%v", launched, err)
	}
	if r.hasSubslice("am", "start") {
		t.Fatalf("launched while health was ok: %v", r.calls)
	}
}

func TestEnsureActivityLaunchesWhenHealthDown(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"app":"voxel-media-stream","version":"1.1.11","ok":true}`))
	}))
	defer srv.Close()
	r := &recRunner{}
	launched, err := EnsureActivity(context.Background(), &Agent{BaseURL: srv.URL, HTTP: srv.Client()}, &Device{Serial: "192.168.33.114:5555", Runner: r}, "http://192.168.33.1:8091/", 1500)
	if err != nil || !launched {
		t.Fatalf("launched=%v err=%v", launched, err)
	}
	if !r.hasSubslice("--es", "url", "http://192.168.33.1:8091/") {
		t.Fatalf("%v", r.calls)
	}
}

func TestEnsureActivityTimesOutWhileHealthMissing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	r := &recRunner{}
	_, err := ensureActivity(context.Background(), &Agent{BaseURL: srv.URL, HTTP: srv.Client()}, &Device{Serial: "192.168.33.114:5555", Runner: r}, "http://192.168.33.1:8091/", 1500, 0, time.Millisecond)
	if err == nil {
		t.Fatal("expected timeout")
	}
	if !r.hasSubslice("am", "start") {
		t.Fatalf("%v", r.calls)
	}
}

func TestScreenPlayerStartStreamUsesAPIFirst(t *testing.T) {
	var started atomic.Int32
	var gotOrient string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/health":
			_, _ = w.Write([]byte(`{"ok":true,"version":"1.1.11"}`))
		case "/api/start_stream":
			started.Add(1)
			gotOrient = r.URL.Query().Get("orientation")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/status":
			playing := "false"
			if started.Load() > 0 {
				playing = "true"
			}
			_, _ = w.Write([]byte(`{"playing":` + playing + `,"url":"http://192.168.33.1:8091/","buffer_ms":1500}`))
		case "/api/set_orientation":
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()
	r := &recRunner{}
	p := ScreenPlayer{
		Agent: &Agent{BaseURL: srv.URL, HTTP: srv.Client()},
		Dev:   &Device{Serial: "192.168.33.114:5555", Runner: r},
	}
	if err := p.StartStream(context.Background(), "http://192.168.33.1:8091/", 1500); err != nil {
		t.Fatal(err)
	}
	if started.Load() != 1 {
		t.Fatalf("start hits=%d", started.Load())
	}
	if r.hasSubslice("am", "start") {
		t.Fatalf("ADB launch while health was up: %v", r.calls)
	}
	if gotOrient != "" {
		t.Fatalf("orientation=%q", gotOrient)
	}
}

func TestScreenPlayerStartStreamLaunchesWhenHealthDown(t *testing.T) {
	var healthHits atomic.Int32
	var started atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/health":
			if healthHits.Add(1) == 1 {
				http.Error(w, "down", http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"ok":true,"version":"1.1.11"}`))
		case "/api/start_stream":
			started.Add(1)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/status":
			_, _ = w.Write([]byte(`{"playing":true,"url":"http://192.168.33.1:8091/","buffer_ms":1500}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()
	r := &recRunner{}
	p := ScreenPlayer{
		Agent: &Agent{BaseURL: srv.URL, HTTP: srv.Client()},
		Dev:   &Device{Serial: "192.168.33.114:5555", Runner: r},
	}
	if err := p.StartStream(context.Background(), "http://192.168.33.1:8091/", 1500); err != nil {
		t.Fatal(err)
	}
	if started.Load() != 1 || !r.hasSubslice("am", "start") {
		t.Fatalf("started=%d calls=%v", started.Load(), r.calls)
	}
}

func TestScreenPlayerAppliesAPIOrientation(t *testing.T) {
	var started atomic.Int32
	var setOrient string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/health":
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/set_orientation":
			setOrient = r.URL.Query().Get("orientation")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/start_stream":
			started.Add(1)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/status":
			_, _ = w.Write([]byte(`{"playing":true,"url":"http://192.168.33.1:8091/"}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()
	r := &recRunner{}
	p := ScreenPlayer{
		Agent: &Agent{BaseURL: srv.URL, HTTP: srv.Client()},
		Dev:   &Device{Serial: "192.168.33.114:5555", Orientation: "portrait", Runner: r},
	}
	if err := p.StartStream(context.Background(), "http://192.168.33.1:8091/", 1500); err != nil {
		t.Fatal(err)
	}
	if setOrient != "1" {
		t.Fatalf("set_orientation=%q", setOrient)
	}
	if r.hasSubslice("settings", "put", "system", "user_rotation") {
		t.Fatalf("system user_rotation must stay off: %v", r.calls)
	}
}

func TestScreenPlayerDoesNotRotateSystemWhenSetOrientationFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/health", "/api/status":
			if r.URL.Path == "/api/status" {
				_, _ = w.Write([]byte(`{"playing":true,"url":"http://x/"}`))
				return
			}
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/set_orientation":
			http.NotFound(w, r)
		case "/api/start_stream":
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()
	r := &recRunner{}
	p := ScreenPlayer{
		Agent: &Agent{BaseURL: srv.URL, HTTP: srv.Client()},
		Dev:   &Device{Serial: "192.168.33.114:5555", Orientation: "portrait", Runner: r},
	}
	if err := p.StartStream(context.Background(), "http://192.168.33.1:8091/", 1500); err != nil {
		t.Fatal(err)
	}
	if r.hasSubslice("settings", "put", "system", "user_rotation") {
		t.Fatalf("portrait must stay on Voxel set_orientation: %v", r.calls)
	}
}

func TestScreenPlayerSkipsOrientationWhenUnset(t *testing.T) {
	srv := httptest.NewServer(playerMux(true, nil))
	defer srv.Close()
	r := &recRunner{}
	p := ScreenPlayer{
		Agent: &Agent{BaseURL: srv.URL, HTTP: srv.Client()},
		Dev:   &Device{Serial: "192.168.33.114:5555", Runner: r},
	}
	if err := p.StartStream(context.Background(), "http://192.168.33.1:8091/", 1500); err != nil {
		t.Fatal(err)
	}
	if r.hasSubslice("settings", "put") {
		t.Fatalf("unexpected orientation apply: %v", r.calls)
	}
}

type launchAwareRunner struct {
	recRunner
	launched *atomic.Bool
}

func (r *launchAwareRunner) Run(ctx context.Context, argv ...string) error {
	if err := r.recRunner.Run(ctx, argv...); err != nil {
		return err
	}
	if r.launched != nil && r.hasSubslice("am", "start") {
		r.launched.Store(true)
	}
	return nil
}

func TestScreenPlayerRaisesActivityWhenStartStreamLeavesPlayerIdle(t *testing.T) {
	var launched atomic.Bool
	var started atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/health":
			_, _ = w.Write([]byte(`{"ok":true,"version":"1.1.11"}`))
		case "/api/start_stream":
			started.Add(1)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/status":
			if launched.Load() {
				_, _ = w.Write([]byte(`{"playing":true,"url":"http://192.168.33.1:8091/","buffer_ms":1500}`))
				return
			}
			_, _ = w.Write([]byte(`{"playing":false,"url":"","buffer_ms":0}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()
	r := &launchAwareRunner{launched: &launched}
	p := ScreenPlayer{
		Agent: &Agent{BaseURL: srv.URL, HTTP: srv.Client()},
		Dev:   &Device{Serial: "192.168.33.182:5555", Runner: r},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	if err := p.StartStream(ctx, "http://192.168.33.1:8091/", 1500); err != nil {
		t.Fatal(err)
	}
	if started.Load() != 1 {
		t.Fatalf("start hits=%d", started.Load())
	}
	if !r.hasSubslice("am", "start", "-n", "com.voxel.mediastream/.MainActivity", "--es", "url", "http://192.168.33.1:8091/", "--ei", "buffer_ms", "1500") {
		t.Fatalf("expected ADB MainActivity launch: %v", r.calls)
	}
}

func TestRecoverUsesStartStreamWhenURLEmpty(t *testing.T) {
	var started string
	var startHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/health":
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/start_stream":
			startHits.Add(1)
			started = r.URL.Query().Get("url")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/status":
			if startHits.Load() > 0 {
				_, _ = w.Write([]byte(`{"playing":true,"url":"http://192.168.33.1:8091/"}`))
				return
			}
			_, _ = w.Write([]byte(`{"playing":false,"url":""}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()
	r := &recRunner{}
	p := ScreenPlayer{
		Agent: &Agent{BaseURL: srv.URL, HTTP: srv.Client()},
		Dev:   &Device{Serial: "192.168.33.114:5555", Runner: r},
	}
	if err := p.Recover(context.Background(), "http://192.168.33.1:8091/", 1500); err != nil {
		t.Fatal(err)
	}
	if started != "http://192.168.33.1:8091/" {
		t.Fatalf("started=%q", started)
	}
	if r.hasSubslice("am", "start") {
		t.Fatalf("adb launch while health was up: %v", r.calls)
	}
}
