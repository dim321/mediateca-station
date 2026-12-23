package tv

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAgentStartStream(t *testing.T) {
	var gotURL, gotBuf, gotOrient, gotConn string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/start_stream" || r.Method != http.MethodPost {
			t.Fatalf("%s %s", r.Method, r.URL.Path)
		}
		gotURL = r.URL.Query().Get("url")
		gotBuf = r.URL.Query().Get("buffer_ms")
		gotOrient = r.URL.Query().Get("orientation")
		gotConn = r.Header.Get("Connection")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "url": gotURL})
	}))
	defer srv.Close()
	a := &Agent{BaseURL: srv.URL, HTTP: srv.Client()}
	orient := 1
	if err := a.StartStream(context.Background(), "http://192.168.33.1:8091/", 1500, &orient); err != nil {
		t.Fatal(err)
	}
	if gotURL != "http://192.168.33.1:8091/" || gotBuf != "1500" || gotOrient != "1" {
		t.Fatalf("url=%q buffer_ms=%q orientation=%q", gotURL, gotBuf, gotOrient)
	}
	if !strings.EqualFold(gotConn, "close") {
		t.Fatalf("Connection=%q", gotConn)
	}
}

func TestAgentStartStreamOmitsOrientation(t *testing.T) {
	var hasOrient bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, hasOrient = r.URL.Query()["orientation"]
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	defer srv.Close()
	a := &Agent{BaseURL: srv.URL, HTTP: srv.Client()}
	if err := a.StartStream(context.Background(), "http://x/", 1500, nil); err != nil {
		t.Fatal(err)
	}
	if hasOrient {
		t.Fatal("orientation query must be omitted when nil")
	}
}

func TestAgentHealth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/health" {
			t.Fatalf("path %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"app": "voxel-media-stream", "version": "1.1.11", "ok": true})
	}))
	defer srv.Close()
	a := &Agent{BaseURL: srv.URL, HTTP: srv.Client()}
	h, err := a.Health(context.Background())
	if err != nil || !h.OK || h.Version != "1.1.11" || h.App != "voxel-media-stream" {
		t.Fatalf("%v %#v", err, h)
	}
}

func TestAgentStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"playing": true, "url": "http://x/", "buffer_ms": 1500, "orientation": 1, "volume": 40,
		})
	}))
	defer srv.Close()
	a := &Agent{BaseURL: srv.URL, HTTP: srv.Client()}
	st, err := a.Status(context.Background())
	if err != nil || !st.Playing || st.Orientation != 1 || st.Volume != 40 {
		t.Fatalf("%v %#v", err, st)
	}
}

func TestAgentSetOrientationRejectsInvalid(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	defer srv.Close()
	a := &Agent{BaseURL: srv.URL, HTTP: srv.Client()}
	if err := a.SetOrientation(context.Background(), 4); err == nil {
		t.Fatal("expected local orientation error")
	}
	if called {
		t.Fatal("invalid orientation must not hit HTTP")
	}
}

func TestAgentSetOrientation(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/set_orientation" {
			t.Fatalf("path %s", r.URL.Path)
		}
		got = r.URL.Query().Get("orientation")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "orientation": 1})
	}))
	defer srv.Close()
	a := &Agent{BaseURL: srv.URL, HTTP: srv.Client()}
	if err := a.SetOrientation(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	if got != "1" {
		t.Fatalf("orientation=%q", got)
	}
}

func TestAgentRestartAppIgnoresReset(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/restart" {
			t.Fatalf("path %s", r.URL.Path)
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Fatal("no hijack")
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.Close()
	}))
	defer srv.Close()
	a := &Agent{BaseURL: srv.URL, HTTP: srv.Client()}
	if err := a.RestartApp(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestAgentDoesNotCallSleep(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "playing": true})
	}))
	defer srv.Close()
	a := &Agent{BaseURL: srv.URL, HTTP: srv.Client()}
	_ = a.StartStream(context.Background(), "http://x/", 1500, nil)
	_ = a.Stop(context.Background())
	_, _ = a.Status(context.Background())
	_, _ = a.Health(context.Background())
	for _, p := range paths {
		if p == "/api/sleep" {
			t.Fatal("client must not call /api/sleep")
		}
	}
}

func TestAgentHTTPErrorBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"missing url param"}`))
	}))
	defer srv.Close()
	a := &Agent{BaseURL: srv.URL, HTTP: srv.Client()}
	err := a.StartStream(context.Background(), "", 1500, nil)
	if err == nil || !strings.Contains(err.Error(), "missing url param") {
		t.Fatalf("err=%v", err)
	}
}
