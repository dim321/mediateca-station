package hub

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestFetchConfig(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agent/v1/config" {
			t.Errorf("path %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("auth %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"station_id":3,"offline_cache_hours":24,"screens":[{"id":7,"name":"Entrance","orientation":"landscape"}]}`)
	}))
	defer srv.Close()
	cfg, err := New(srv.URL, "tok").FetchConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StationID != 3 || cfg.OfflineCacheHours != 24 || cfg.Screens[0].Orientation != "landscape" {
		t.Fatalf("%+v", cfg)
	}
}

func TestFetchConfigReadsScreenWiring(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"station_id":3,"offline_cache_hours":24,"screens":[
			{"id":7,"name":"Entrance","orientation":"landscape","adb_serial":"192.168.33.182:5555","mac":"78:53:33:4b:2c:29","stream_port":8091},
			{"id":8,"name":"Window","orientation":"portrait"}
		]}`)
	}))
	defer srv.Close()
	cfg, err := New(srv.URL, "tok").FetchConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Screens[0].ADBSerial != "192.168.33.182:5555" || cfg.Screens[0].MAC != "78:53:33:4b:2c:29" || cfg.Screens[0].StreamPort != 8091 {
		t.Fatalf("wired %+v", cfg.Screens[0])
	}
	if cfg.Screens[1].ADBSerial != "" || cfg.Screens[1].StreamPort != 0 {
		t.Fatalf("unwired %+v", cfg.Screens[1])
	}
}

func TestFetchPackageStoresHeaderETagAnd304(t *testing.T) {
	var sawNoneMatch string
	var sawAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agent/v3/package" {
			t.Errorf("path %s", r.URL.Path)
		}
		sawAuth = r.Header.Get("Authorization")
		sawNoneMatch = r.Header.Get("If-None-Match")
		if sawNoneMatch == `"abc"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"abc"`)
		io.WriteString(w, `{"version":"abc","etag":"abc","generated_at":"2026-09-02T12:00:00Z","valid_until":"2026-09-03T12:00:00Z","catalog":[{"id":19,"url":"/rails/active_storage/blobs/redirect/x","mime_type":"video/mp2t"}],"entries":[{"position":1,"starts_at":"2026-09-02T02:00:00Z","duration_seconds":10,"screen_ids":[7],"media_id":19},{"position":2,"starts_at":"2026-09-02T02:00:10Z","duration_seconds":10,"screen_ids":[7],"media_id":19}]}`)
	}))
	defer srv.Close()
	client := New(srv.URL, "tok")
	pkg, notMod, err := client.FetchPackage(context.Background(), "")
	if err != nil || notMod {
		t.Fatalf("notMod=%v err=%v", notMod, err)
	}
	if pkg.HeaderETag != `"abc"` || len(pkg.Entries) != 2 {
		t.Fatalf("%+v", pkg)
	}
	if pkg.Entries[0].Media.ID != 19 || pkg.Entries[1].Media.ID != 19 {
		t.Fatalf("joined ids %+v", pkg.Entries)
	}
	if pkg.Entries[0].Media.URL != pkg.Entries[1].Media.URL || pkg.Entries[0].Media.MimeType != "video/mp2t" {
		t.Fatalf("joined media %+v", pkg.Entries)
	}
	_, notMod, err = client.FetchPackage(context.Background(), pkg.HeaderETag)
	if err != nil || !notMod {
		t.Fatalf("second notMod=%v err=%v", notMod, err)
	}
	if sawNoneMatch != `"abc"` {
		t.Fatalf("If-None-Match %q", sawNoneMatch)
	}
	if sawAuth != "Bearer tok" {
		t.Fatalf("Authorization %q", sawAuth)
	}
}

func TestFetchPackageUnauthorized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agent/v3/package" {
			t.Errorf("path %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":"unauthorized"}`)
	}))
	defer srv.Close()
	_, _, err := New(srv.URL, "tok").FetchPackage(context.Background(), "")
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("err=%v", err)
	}
}

func TestFetchPackageDecodesOptionalTimingFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"version":"ms","etag":"ms","catalog":[{"id":19,"url":"/clip.ts","mime_type":"video/mp2t"}],"entries":[{"position":1,"starts_at":"2026-09-02T02:00:00.040Z","duration_seconds":10,"duration_ms":10040,"offset_ms":40,"screen_ids":[7],"media_id":19,"future_field":true}]}`)
	}))
	defer srv.Close()
	pkg, _, err := New(srv.URL, "tok").FetchPackage(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	got := pkg.Entries[0]
	if got.DurationSeconds != 10 || got.DurationMs == nil || *got.DurationMs != 10040 || got.OffsetMs == nil || *got.OffsetMs != 40 {
		t.Fatalf("%+v", got)
	}
	if got.Media.URL != "/clip.ts" || got.Media.MimeType != "video/mp2t" {
		t.Fatalf("joined %+v", got.Media)
	}
}

func TestFetchPackageIntegerTimingStillDecodes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"version":"int","etag":"int","catalog":[{"id":19,"url":"/clip.ts","mime_type":"video/mp2t"}],"entries":[{"position":1,"starts_at":"2026-09-02T02:00:00Z","duration_seconds":10,"screen_ids":[7],"media_id":19}]}`)
	}))
	defer srv.Close()
	pkg, _, err := New(srv.URL, "tok").FetchPackage(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	got := pkg.Entries[0]
	if got.DurationSeconds != 10 || got.DurationMs != nil || got.OffsetMs != nil {
		t.Fatalf("%+v", got)
	}
}

func TestFetchPackageRejectsMissingCatalogMedia(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"version":"hole","etag":"hole","catalog":[{"id":19,"url":"/clip.ts","mime_type":"video/mp2t"}],"entries":[{"position":1,"starts_at":"2026-09-02T02:00:00Z","duration_seconds":10,"screen_ids":[7],"media_id":20}]}`)
	}))
	defer srv.Close()
	_, _, err := New(srv.URL, "tok").FetchPackage(context.Background(), "")
	if err == nil {
		t.Fatal("expected catalog hole error")
	}
}

func TestFetchPackageRejectsEmptyCatalogURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"version":"empty","etag":"empty","catalog":[{"id":19,"url":"","mime_type":"video/mp2t"}],"entries":[{"position":1,"starts_at":"2026-09-02T02:00:00Z","duration_seconds":10,"screen_ids":[7],"media_id":19}]}`)
	}))
	defer srv.Close()
	_, _, err := New(srv.URL, "tok").FetchPackage(context.Background(), "")
	if err == nil {
		t.Fatal("expected empty catalog url error")
	}
}

func TestFetchPackageRejectsMissingCatalogArray(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"version":"v2","etag":"v2","entries":[{"position":1,"starts_at":"2026-09-02T02:00:00Z","duration_seconds":10,"screen_ids":[7],"media":{"id":19,"url":"/clip.ts","mime_type":"video/mp2t"}}],"screen_map":{"7":[0]}}`)
	}))
	defer srv.Close()
	_, _, err := New(srv.URL, "tok").FetchPackage(context.Background(), "")
	if err == nil {
		t.Fatal("expected missing catalog array error")
	}
}

func TestFetchPackageAcceptsEmptyCatalogAndEntries(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"version":"empty-day","etag":"empty-day","catalog":[],"entries":[]}`)
	}))
	defer srv.Close()
	pkg, notMod, err := New(srv.URL, "tok").FetchPackage(context.Background(), "")
	if err != nil || notMod {
		t.Fatalf("notMod=%v err=%v", notMod, err)
	}
	if len(pkg.Entries) != 0 {
		t.Fatalf("%+v", pkg)
	}
}

func TestUnauthorized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":"unauthorized"}`)
	}))
	defer srv.Close()
	_, err := New(srv.URL, "tok").FetchConfig(context.Background())
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("err=%v", err)
	}
}

func TestPostPlayEvent(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agent/v1/play_events" || r.Method != http.MethodPost {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"play_log_ids":[101]}`)
	}))
	defer srv.Close()
	started := time.Date(2026, 9, 2, 2, 0, 1, 0, time.UTC)
	status, resp, err := New(srv.URL, "tok").PostPlayEvent(context.Background(), 7, 19, started)
	if err != nil || status != 201 {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if !strings.Contains(body, `"screen_id":7`) || !strings.Contains(body, `"media_asset_id":19`) || !strings.Contains(body, `"started_at":"2026-09-02T02:00:01Z"`) {
		t.Fatalf("body %s", body)
	}
	if !strings.Contains(resp, "101") {
		t.Fatalf("resp %s", resp)
	}
}

func TestPostPlayEventTransportError(t *testing.T) {
	client := New("http://127.0.0.1:1", "tok")
	status, _, err := client.PostPlayEvent(context.Background(), 7, 19, time.Now().UTC())
	if err == nil || status != 0 {
		t.Fatalf("status=%d err=%v", status, err)
	}
}

func TestFetchConfigTVMonitor(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"station_id":3,"offline_cache_hours":24,"screens":[],"tv_monitor":{"health_interval_seconds":45,"auto_restart_when_not_playing":false,"telemetry_interval_seconds":90}}`)
	}))
	defer srv.Close()
	cfg, err := New(srv.URL, "tok").FetchConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TVMonitor == nil || cfg.TVMonitor.HealthIntervalSeconds != 45 ||
		cfg.TVMonitor.AutoRestartWhenNotPlaying || cfg.TVMonitor.TelemetryIntervalSeconds != 90 {
		t.Fatalf("%+v", cfg.TVMonitor)
	}
}

func TestPostTelemetry(t *testing.T) {
	var got Telemetry
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agent/v1/telemetry" {
			t.Fatalf("%s", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	c := New(srv.URL, "tok")
	c.HTTP = srv.Client()
	err := c.PostTelemetry(context.Background(), Telemetry{
		ReportedAt: time.Date(2026, 10, 9, 11, 0, 0, 0, time.UTC),
		Station:    StationTelemetry{UptimeSeconds: 10, BroadcastOK: true},
		Screens:    []ScreenTelemetry{{ScreenID: 7, Playing: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Screens[0].ScreenID != 7 {
		t.Fatalf("%+v", got)
	}
}

func TestPostTelemetry204(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c := New(srv.URL, "tok")
	c.HTTP = srv.Client()
	if err := c.PostTelemetry(context.Background(), Telemetry{}); err != nil {
		t.Fatal(err)
	}
}

func TestFetchCommands(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agent/v1/commands" {
			t.Fatal(r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(CommandsResponse{Commands: []Command{{
			ID: "cmd_1", ScreenID: 7, Type: "restart_stream", IssuedAt: "2026-10-09T11:01:00Z",
		}}})
	}))
	defer srv.Close()
	c := New(srv.URL, "tok")
	c.HTTP = srv.Client()
	list, err := c.FetchCommands(context.Background(), "")
	if err != nil || len(list.Commands) != 1 || list.Commands[0].Type != "restart_stream" {
		t.Fatalf("%v %+v", err, list)
	}
}

func TestPostCommandResults(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agent/v1/command_results" {
			t.Fatal(r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	c := New(srv.URL, "tok")
	c.HTTP = srv.Client()
	if err := c.PostCommandResults(context.Background(), []CommandResult{{
		CommandID: "cmd_1", OK: true, FinishedAt: time.Now().UTC(),
	}}); err != nil {
		t.Fatal(err)
	}
}

func TestFetchCommandsNumericAndNullScreenID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("auth %q", r.Header.Get("Authorization"))
		}
		io.WriteString(w, `{"commands":[`+
			`{"id":"cmd_screen","screen_id":7,"type":"wake","params":{},"issued_at":"2026-10-13T14:00:00Z"},`+
			`{"id":"cmd_station","screen_id":null,"type":"fetch_screens","params":{},"issued_at":"2026-10-13T14:00:00Z"}`+
			`]}`)
	}))
	defer srv.Close()
	c := New(srv.URL, "tok")
	c.HTTP = srv.Client()
	list, err := c.FetchCommands(context.Background(), "")
	if err != nil || len(list.Commands) != 2 {
		t.Fatalf("%v %+v", err, list)
	}
	screen := list.Commands[0]
	if screen.ScreenAbsent || screen.ScreenID != 7 || screen.Type != "wake" {
		t.Fatalf("%+v", screen)
	}
	station := list.Commands[1]
	if !station.ScreenAbsent || station.ScreenID != 0 || station.Type != "fetch_screens" {
		t.Fatalf("%+v", station)
	}
}

func TestPostCommandResultsScreensJSON(t *testing.T) {
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agent/v1/command_results" {
			t.Fatalf("path %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("auth %q", r.Header.Get("Authorization"))
		}
		body, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	c := New(srv.URL, "tok")
	c.HTTP = srv.Client()
	err := c.PostCommandResults(context.Background(), []CommandResult{{
		CommandID:  "cmd_7b03539f-6ea8-4cf0-a719-1831b833f639",
		OK:         true,
		FinishedAt: time.Date(2026, 10, 13, 14, 0, 3, 0, time.UTC),
		Result: &ScreensResult{Screens: []ScreenEndpoint{{
			MACAddress: "aa:bb:cc:dd:ee:ff",
			IPAddress:  "192.168.1.10",
		}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := compactJSON(t, body)
	want := `{"results":[{"command_id":"cmd_7b03539f-6ea8-4cf0-a719-1831b833f639","ok":true,"error":null,"finished_at":"2026-10-13T14:00:03Z","result":{"screens":[{"mac_address":"aa:bb:cc:dd:ee:ff","ip_address":"192.168.1.10"}]}}]}`
	if got != want {
		t.Fatalf("got %s", got)
	}
}

func TestPostCommandResultsEmptyScreens(t *testing.T) {
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	c := New(srv.URL, "tok")
	c.HTTP = srv.Client()
	err := c.PostCommandResults(context.Background(), []CommandResult{{
		CommandID:  "cmd_empty",
		OK:         true,
		FinishedAt: time.Date(2026, 10, 13, 14, 0, 3, 0, time.UTC),
		Result:     &ScreensResult{Screens: []ScreenEndpoint{}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(compactJSON(t, body), `"screens":[]`) || strings.Contains(string(body), `"screens":null`) {
		t.Fatalf("%s", body)
	}
}

func TestPostCommandResultsErrorOmitsResult(t *testing.T) {
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	c := New(srv.URL, "tok")
	c.HTTP = srv.Client()
	msg := "invalid_lease_file"
	err := c.PostCommandResults(context.Background(), []CommandResult{{
		CommandID:  "cmd_7b03539f-6ea8-4cf0-a719-1831b833f639",
		OK:         false,
		Error:      &msg,
		FinishedAt: time.Date(2026, 10, 13, 14, 0, 3, 0, time.UTC),
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := compactJSON(t, body)
	want := `{"results":[{"command_id":"cmd_7b03539f-6ea8-4cf0-a719-1831b833f639","ok":false,"error":"invalid_lease_file","finished_at":"2026-10-13T14:00:03Z"}]}`
	if got != want || strings.Contains(got, "screens") || strings.Contains(got, `"result":`) {
		t.Fatalf("%s", got)
	}
}

func TestPostCommandResultsStatus422DoesNotIncludeBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		io.WriteString(w, `{"error":"aa:bb:cc:dd:ee:ff","token":"tok"}`)
	}))
	defer srv.Close()
	c := New(srv.URL, "tok")
	c.HTTP = srv.Client()
	err := c.PostCommandResults(context.Background(), []CommandResult{{
		CommandID: "cmd_1", OK: true, FinishedAt: time.Date(2026, 10, 13, 14, 0, 3, 0, time.UTC),
	}})
	var status *HTTPStatusError
	if !errors.As(err, &status) || status.Status != http.StatusUnprocessableEntity || status.Op != "command_results" {
		t.Fatalf("%v", err)
	}
	if strings.Contains(err.Error(), "aa:bb") || strings.Contains(err.Error(), "tok") {
		t.Fatalf("leaked %q", err.Error())
	}
}

func TestPostCommandResultsStatus5xx(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	c := New(srv.URL, "tok")
	c.HTTP = srv.Client()
	err := c.PostCommandResults(context.Background(), []CommandResult{{
		CommandID: "cmd_1", OK: true, FinishedAt: time.Date(2026, 10, 13, 14, 0, 3, 0, time.UTC),
	}})
	var status *HTTPStatusError
	if !errors.As(err, &status) || status.Status != http.StatusBadGateway {
		t.Fatalf("%v", err)
	}
}

func TestPostCommandResultsNetworkError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	c := New(srv.URL, "tok")
	c.HTTP = srv.Client()
	srv.Close()
	err := c.PostCommandResults(context.Background(), []CommandResult{{
		CommandID: "cmd_1", OK: true, FinishedAt: time.Date(2026, 10, 13, 14, 0, 3, 0, time.UTC),
	}})
	var status *HTTPStatusError
	if err == nil || errors.As(err, &status) || errors.Is(err, ErrUnauthorized) {
		t.Fatalf("%v", err)
	}
}

func compactJSON(t *testing.T, raw []byte) string {
	t.Helper()
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func TestUploadArtifact(t *testing.T) {
	var method, ct string
	var length int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method = r.Method
		ct = r.Header.Get("Content-Type")
		length = r.ContentLength
		io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	c := New(srv.URL, "tok")
	c.HTTP = srv.Client()
	body := "png-bytes"
	if err := c.UploadArtifact(context.Background(), srv.URL+"/upload", strings.NewReader(body), "image/png"); err != nil {
		t.Fatal(err)
	}
	if method != http.MethodPut || ct != "image/png" || length != int64(len(body)) {
		t.Fatalf("method=%s ct=%s length=%d", method, ct, length)
	}
}

func TestNewClientTimeoutsAndTransport(t *testing.T) {
	if DefaultTimeout != 30*time.Second {
		t.Fatalf("DefaultTimeout=%s want 30s", DefaultTimeout)
	}
	if PackageTimeout != 10*time.Minute {
		t.Fatalf("PackageTimeout=%s want 10m", PackageTimeout)
	}
	if PackageHeaderTimeout != 60*time.Second {
		t.Fatalf("PackageHeaderTimeout=%s want 60s", PackageHeaderTimeout)
	}
	if PackageStallTimeout != 2*time.Minute {
		t.Fatalf("PackageStallTimeout=%s want 2m", PackageStallTimeout)
	}
	c := New("https://hub.example", "tok")
	if c.HTTP == nil || c.HTTP.Timeout != DefaultTimeout {
		t.Fatalf("HTTP timeout=%v want %s", c.HTTP, DefaultTimeout)
	}
	if c.PackageHTTP == nil || c.PackageHTTP == c.HTTP {
		t.Fatal("PackageHTTP must be a separate client from HTTP")
	}
	if c.PackageHTTP.Timeout != PackageTimeout {
		t.Fatalf("PackageHTTP timeout=%s want %s", c.PackageHTTP.Timeout, PackageTimeout)
	}
	tr, ok := c.PackageHTTP.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("PackageHTTP transport=%T want *http.Transport", c.PackageHTTP.Transport)
	}
	if tr.ResponseHeaderTimeout != PackageHeaderTimeout {
		t.Fatalf("ResponseHeaderTimeout=%s want %s", tr.ResponseHeaderTimeout, PackageHeaderTimeout)
	}
	if !tr.DisableKeepAlives {
		t.Fatal("PackageHTTP must disable keep-alives on flaky VPN links")
	}
	if tr.DisableCompression {
		t.Fatal("PackageHTTP must keep automatic gzip compression enabled")
	}
}

func TestFetchPackageAllowsSlowButProgressingBody(t *testing.T) {
	const payload = `{"version":"v1","etag":"e1","catalog":[{"id":105,"url":"/clip.ts","mime_type":"video/mp2t"}],"entries":[{"position":1,"duration_seconds":10,"screen_ids":[7],"media_id":105}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/agent/v3/package":
			w.Header().Set("ETag", `"e1"`)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			flusher, ok := w.(http.Flusher)
			if !ok {
				t.Error("flusher missing")
				return
			}
			// Stream payload in 8 chunks over ~400ms (well past c.HTTP.Timeout=80ms,
			// while keeping each chunk under c.PackageStall=200ms).
			chunk := (len(payload) + 7) / 8
			for off := 0; off < len(payload); off += chunk {
				end := off + chunk
				if end > len(payload) {
					end = len(payload)
				}
				_, _ = io.WriteString(w, payload[off:end])
				flusher.Flush()
				time.Sleep(50 * time.Millisecond)
			}
		case "/api/agent/v1/config":
			select {
			case <-time.After(250 * time.Millisecond):
				_, _ = io.WriteString(w, `{"station_id":1}`)
			case <-r.Context().Done():
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := New(srv.URL, "tok")
	c.HTTP.Timeout = 80 * time.Millisecond
	c.PackageStall = 200 * time.Millisecond

	pkg, notMod, err := c.FetchPackage(context.Background(), "")
	if err != nil || notMod {
		t.Fatalf("FetchPackage slow body failed: notMod=%v err=%v", notMod, err)
	}
	if pkg.HeaderETag != `"e1"` || len(pkg.Entries) != 1 || pkg.Entries[0].Media.ID != 105 {
		t.Fatalf("unexpected pkg %+v", pkg)
	}

	// Short timeout on other hub calls must remain intact.
	if _, err := c.FetchConfig(context.Background()); err == nil {
		t.Fatal("FetchConfig must still obey short c.HTTP.Timeout")
	}
}

func TestFetchPackageGzipAutomaticDecompression(t *testing.T) {
	var sawAcceptEncoding string
	const payload = `{"version":"v-gz","etag":"gz1","catalog":[{"id":108,"url":"/gz.ts","mime_type":"video/mp2t"}],"entries":[{"position":1,"duration_seconds":15,"screen_ids":[7],"media_id":108}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAcceptEncoding = r.Header.Get("Accept-Encoding")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"gz1"`)
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("flusher missing")
			return
		}
		gz := gzip.NewWriter(w)
		mid := len(payload) / 2
		_, _ = io.WriteString(gz, payload[:mid])
		_ = gz.Flush()
		flusher.Flush()
		time.Sleep(50 * time.Millisecond)
		_, _ = io.WriteString(gz, payload[mid:])
		_ = gz.Close()
		flusher.Flush()
	}))
	defer srv.Close()

	c := New(srv.URL, "tok")
	c.PackageStall = 200 * time.Millisecond
	pkg, notMod, err := c.FetchPackage(context.Background(), "")
	if err != nil || notMod {
		t.Fatalf("gzip FetchPackage failed: notMod=%v err=%v", notMod, err)
	}
	if !strings.Contains(sawAcceptEncoding, "gzip") {
		t.Fatalf("Accept-Encoding=%q want gzip negotiation", sawAcceptEncoding)
	}
	if pkg.HeaderETag != `"gz1"` || pkg.Version != "v-gz" || len(pkg.Entries) != 1 || pkg.Entries[0].Media.ID != 108 {
		t.Fatalf("unexpected pkg %+v", pkg)
	}
}

func TestFetchPackageAbortsOnBodyStall(t *testing.T) {
	started := make(chan struct{}, 1)
	canceled := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("flusher missing")
			return
		}
		_, _ = io.WriteString(w, `{"version":"v1",`)
		flusher.Flush()
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
			select {
			case canceled <- struct{}{}:
			default:
			}
		case <-time.After(15 * time.Second):
			t.Error("server request was not canceled after body stall")
		}
	}))
	defer srv.Close()

	c := New(srv.URL, "tok")
	c.PackageStall = 150 * time.Millisecond
	start := time.Now()
	_, _, err := c.FetchPackage(context.Background(), "")
	if err == nil {
		t.Fatal("expected body stall error")
	}
	if !strings.Contains(err.Error(), "stalled") {
		t.Fatalf("err=%v want stalled mention", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("stall abort took %s, want well under PackageTimeout", time.Since(start))
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("handler never started body")
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("server request context was not canceled")
	}
}

func TestFetchPackageAbortsOnHeaderStall(t *testing.T) {
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-time.After(15 * time.Second):
			t.Error("server request was not canceled after header stall")
		}
	}))
	defer srv.Close()

	c := New(srv.URL, "tok")
	c.PackageHTTP.Transport.(*http.Transport).ResponseHeaderTimeout = 150 * time.Millisecond
	start := time.Now()
	_, _, err := c.FetchPackage(context.Background(), "")
	if err == nil {
		t.Fatal("expected header stall error")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("header stall took %s, want quick abort", time.Since(start))
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("handler never accepted request")
	}
}
