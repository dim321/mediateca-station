package tv

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestLaunchPlaybackPassesStreamURL(t *testing.T) {
	r := &recRunner{}
	d := &Device{Serial: "192.168.33.114:5555", Runner: r}
	if err := d.LaunchPlayback(context.Background(), "http://192.168.33.1:8091/", 300); err != nil {
		t.Fatal(err)
	}
	if !r.hasSubslice("connect", "192.168.33.114:5555") {
		t.Fatalf("connect %v", r.calls)
	}
	if !r.hasSubslice("am", "start", "-n", "com.voxel.mediastream/.MainActivity", "--es", "url", "http://192.168.33.1:8091/", "--ei", "buffer_ms", "300") {
		t.Fatalf("%v", r.calls)
	}
}

func TestEnsureActivitySkipsLaunchWhenActivityUp(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"playing":false,"url":"http://192.168.33.1:8080/","buffer_ms":300}`))
	}))
	defer srv.Close()
	r := &recRunner{}
	launched, err := EnsureActivity(context.Background(), &Agent{BaseURL: srv.URL, HTTP: srv.Client()}, &Device{Serial: "192.168.33.114:5555", Runner: r}, "http://192.168.33.1:8091/", 300)
	if err != nil || launched {
		t.Fatalf("launched=%v err=%v", launched, err)
	}
	if r.hasSubslice("am", "start") {
		t.Fatalf("launched while activity was up: %v", r.calls)
	}
}

func TestEnsureActivityLaunchesUntilURLAppears(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if hits.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"playing":false,"url":"","buffer_ms":0}`))
			return
		}
		_, _ = w.Write([]byte(`{"playing":false,"url":"http://192.168.33.1:8091/","buffer_ms":300}`))
	}))
	defer srv.Close()
	r := &recRunner{}
	launched, err := EnsureActivity(context.Background(), &Agent{BaseURL: srv.URL, HTTP: srv.Client()}, &Device{Serial: "192.168.33.114:5555", Runner: r}, "http://192.168.33.1:8091/", 300)
	if err != nil || !launched {
		t.Fatalf("launched=%v err=%v", launched, err)
	}
	if !r.hasSubslice("--es", "url", "http://192.168.33.1:8091/") {
		t.Fatalf("%v", r.calls)
	}
}

func TestEnsureActivityTimesOutWhileActivityMissing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"playing":false,"url":"","buffer_ms":0}`))
	}))
	defer srv.Close()
	r := &recRunner{}
	_, err := ensureActivity(context.Background(), &Agent{BaseURL: srv.URL, HTTP: srv.Client()}, &Device{Serial: "192.168.33.114:5555", Runner: r}, "http://192.168.33.1:8091/", 300, 0, time.Millisecond)
	if err == nil {
		t.Fatal("expected timeout")
	}
	if !r.hasSubslice("am", "start") {
		t.Fatalf("%v", r.calls)
	}
}

func TestScreenPlayerStartStreamLaunchesThenStarts(t *testing.T) {
	var hits atomic.Int32
	var started string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/start_stream" {
			started = r.URL.Query().Get("url")
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		if hits.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"playing":false,"url":"","buffer_ms":0}`))
			return
		}
		_, _ = w.Write([]byte(`{"playing":false,"url":"http://192.168.33.1:8091/","buffer_ms":300}`))
	}))
	defer srv.Close()
	r := &recRunner{}
	p := ScreenPlayer{
		Agent: &Agent{BaseURL: srv.URL, HTTP: srv.Client()},
		Dev:   &Device{Serial: "192.168.33.114:5555", Runner: r},
	}
	if err := p.StartStream(context.Background(), "http://192.168.33.1:8091/", 300); err != nil {
		t.Fatal(err)
	}
	if started != "http://192.168.33.1:8091/" || !r.hasSubslice("am", "start") {
		t.Fatalf("started=%q calls=%v", started, r.calls)
	}
}

func TestScreenPlayerReappliesOrientationOnOpen(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/start_stream" {
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"playing":false,"url":"http://192.168.33.1:8091/","buffer_ms":300}`))
	}))
	defer srv.Close()
	r := &recRunner{}
	p := ScreenPlayer{
		Agent: &Agent{BaseURL: srv.URL, HTTP: srv.Client()},
		Dev:   &Device{Serial: "192.168.33.114:5555", Orientation: "portrait", Runner: r},
	}
	if err := p.StartStream(context.Background(), "http://192.168.33.1:8091/", 300); err != nil {
		t.Fatal(err)
	}
	if !r.hasSubslice("settings", "put", "system", "user_rotation", "1") {
		t.Fatalf("expected portrait rotation before stream: %v", r.calls)
	}
	if !r.hasSubslice("settings", "put", "system", "accelerometer_rotation", "0") {
		t.Fatalf("expected accelerometer lock: %v", r.calls)
	}
	if !r.hasSubslice("wm", "user-rotation", "lock", "1") {
		t.Fatalf("expected wm user-rotation lock before stream: %v", r.calls)
	}
}

func TestScreenPlayerSkipsOrientationWhenUnset(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/start_stream" {
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"playing":false,"url":"http://192.168.33.1:8091/","buffer_ms":300}`))
	}))
	defer srv.Close()
	r := &recRunner{}
	p := ScreenPlayer{
		Agent: &Agent{BaseURL: srv.URL, HTTP: srv.Client()},
		Dev:   &Device{Serial: "192.168.33.114:5555", Runner: r},
	}
	if err := p.StartStream(context.Background(), "http://192.168.33.1:8091/", 300); err != nil {
		t.Fatal(err)
	}
	if r.hasSubslice("settings", "put") {
		t.Fatalf("unexpected orientation apply: %v", r.calls)
	}
}

func TestRecoverUsesStartStreamWhenActivityUp(t *testing.T) {
	var started string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/start_stream" {
			started = r.URL.Query().Get("url")
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"playing":false,"url":"http://192.168.33.1:8080/","buffer_ms":300}`))
	}))
	defer srv.Close()
	r := &recRunner{}
	p := ScreenPlayer{
		Agent: &Agent{BaseURL: srv.URL, HTTP: srv.Client()},
		Dev:   &Device{Serial: "192.168.33.114:5555", Runner: r},
	}
	if err := p.Recover(context.Background(), "http://192.168.33.1:8091/", 300); err != nil {
		t.Fatal(err)
	}
	if started != "http://192.168.33.1:8091/" {
		t.Fatalf("started=%q", started)
	}
	if r.hasSubslice("am", "start") {
		t.Fatalf("adb launch while activity was up: %v", r.calls)
	}
}
