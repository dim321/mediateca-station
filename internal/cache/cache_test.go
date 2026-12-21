package cache

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDownloadTimeoutAllowsSlowCellularTransfers(t *testing.T) {
	// 15 MiB at ~10 KiB/s needs ~25 minutes; 300 minutes covers larger clips
	// on the same cellular VPN path.
	if DownloadTimeout != 300*time.Minute {
		t.Fatalf("DownloadTimeout=%s want 300m", DownloadTimeout)
	}
	if StallTimeout != 5*time.Minute {
		t.Fatalf("StallTimeout=%s want 5m", StallTimeout)
	}
	if HeaderTimeout != 60*time.Second {
		t.Fatalf("HeaderTimeout=%s want 60s", HeaderTimeout)
	}
	c := New(t.TempDir())
	if c.HTTP.Timeout != DownloadTimeout {
		t.Fatal("HTTP client timeout must match DownloadTimeout")
	}
	tr, ok := c.HTTP.Transport.(*http.Transport)
	if !ok || tr.ResponseHeaderTimeout != HeaderTimeout {
		t.Fatal("ResponseHeaderTimeout must match HeaderTimeout")
	}
	if !tr.DisableKeepAlives {
		t.Fatal("media downloads must disable keep-alives on flaky VPN paths")
	}
}

func TestDownloadAbortsOnHeaderStall(t *testing.T) {
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		// Accept the connection but never send response headers.
		select {
		case <-r.Context().Done():
		case <-time.After(30 * time.Second):
			t.Error("request was not canceled after header stall")
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	c := New(dir)
	tr := c.HTTP.Transport.(*http.Transport)
	tr.ResponseHeaderTimeout = 200 * time.Millisecond
	start := time.Now()
	err := c.Reconcile(context.Background(), srv.URL, []Item{{ID: 105, URL: "/clip.ts", Mime: "video/mp2t"}})
	if err == nil {
		t.Fatal("expected header stall abort")
	}
	if !strings.Contains(err.Error(), "media 105:") {
		t.Fatalf("error must name media id: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("header abort took %s, want well under StallTimeout", time.Since(start))
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("handler never accepted request")
	}
	if _, statErr := os.Stat(filepath.Join(dir, "105.partial")); !os.IsNotExist(statErr) {
		t.Fatal("partial must not exist when headers never arrived")
	}
	if c.Ready(105, "/clip.ts") {
		t.Fatal("header-stalled download must not be ready")
	}
}

func TestDownloadErrorNamesMediaID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	err := New(t.TempDir()).Reconcile(context.Background(), srv.URL, []Item{{ID: 108, URL: "/clip.ts", Mime: "video/mp2t"}})
	if err == nil {
		t.Fatal("expected status error")
	}
	if !strings.Contains(err.Error(), "media 108:") || !strings.Contains(err.Error(), "status 403") {
		t.Fatalf("error %v", err)
	}
}

func TestDownloadAbortsOnBodyStall(t *testing.T) {
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("flusher")
		}
		_, _ = w.Write([]byte("ab"))
		flusher.Flush()
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-time.After(30 * time.Second):
			t.Error("request was not canceled after stall")
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	c := New(dir)
	c.Stall = 200 * time.Millisecond
	start := time.Now()
	err := c.Reconcile(context.Background(), srv.URL, []Item{{ID: 52, URL: "/clip.ts", Mime: "video/mp2t"}})
	if err == nil {
		t.Fatal("expected stall abort")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("stall abort took %s, want well under DownloadTimeout", time.Since(start))
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("handler never started body")
	}
	if _, statErr := os.Stat(filepath.Join(dir, "52.partial")); !os.IsNotExist(statErr) {
		t.Fatal("partial should be removed after stall")
	}
	if c.Ready(52, "/clip.ts") {
		t.Fatal("stalled download must not be ready")
	}
}

func TestDownloadAllowsSlowButSteadyProgress(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("flusher")
		}
		for i := 0; i < 5; i++ {
			_, _ = w.Write([]byte("x"))
			flusher.Flush()
			time.Sleep(80 * time.Millisecond)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	c := New(dir)
	c.Stall = 250 * time.Millisecond
	if err := c.Reconcile(context.Background(), srv.URL, []Item{{ID: 7, URL: "/slow.ts", Mime: "video/mp2t"}}); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(dir, "7"))
	if err != nil || string(body) != "xxxxx" {
		t.Fatalf("body %q err %v", body, err)
	}
	if !c.Ready(7, "/slow.ts") {
		t.Fatal("slow steady download must be ready")
	}
}

func TestFailedDownloadRemovesPartial(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "8")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("abcd"))
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Fatal("hijack")
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
	}))
	defer srv.Close()
	dir := t.TempDir()
	c := New(dir)
	err := c.Reconcile(context.Background(), srv.URL, []Item{{ID: 52, URL: "/clip.ts", Mime: "video/mp2t"}})
	if err == nil {
		t.Fatal("expected truncated body error")
	}
	if _, statErr := os.Stat(filepath.Join(dir, "52.partial")); !os.IsNotExist(statErr) {
		t.Fatal("partial should be removed after failed download")
	}
	if c.Ready(52, "/clip.ts") {
		t.Fatal("failed download must not be ready")
	}
}

func TestResolveJoinsRelativeURL(t *testing.T) {
	got, err := Resolve("https://hub.example", "/rails/active_storage/blobs/redirect/x")
	if err != nil || got != "https://hub.example/rails/active_storage/blobs/redirect/x" {
		t.Fatalf("%s %v", got, err)
	}
}

func TestResolveKeepsAbsoluteStationURL(t *testing.T) {
	const raw = "http://10.11.0.2:9000/media/clip.ts?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Signature=abc"
	got, err := Resolve("https://hub.example", raw)
	if err != nil || got != raw {
		t.Fatalf("%s %v", got, err)
	}
}

func TestDownloadAbsoluteStationURLDoesNotJoinHub(t *testing.T) {
	const raw = "http://10.11.0.2:9000/media/clip.ts?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Signature=abc"
	const hub = "https://hub.example"
	var requested string
	dir := t.TempDir()
	c := New(dir)
	c.HTTP.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requested = r.URL.String()
		if strings.HasPrefix(r.URL.String(), hub) {
			t.Errorf("joined hub base: %s", r.URL.String())
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("ts-bytes")),
			Header:     make(http.Header),
			Request:    r,
		}, nil
	})
	item := Item{ID: 19, URL: raw, Mime: "video/mp2t"}
	if err := c.Reconcile(context.Background(), hub, []Item{item}); err != nil {
		t.Fatal(err)
	}
	if requested != raw {
		t.Fatalf("downloaded %q", requested)
	}
	body, err := os.ReadFile(filepath.Join(dir, "19"))
	if err != nil || string(body) != "ts-bytes" {
		t.Fatalf("body %q err %v", body, err)
	}
	if !c.Ready(19, raw) {
		t.Fatal("not ready")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestDownloadFollowsRedirectWithoutBearer(t *testing.T) {
	file := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("bearer leaked: %q", r.Header.Get("Authorization"))
		}
		w.Write([]byte("ts-bytes"))
	}))
	defer file.Close()
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, file.URL, http.StatusFound)
	}))
	defer hub.Close()
	dir := t.TempDir()
	c := New(dir)
	item := Item{ID: 19, URL: "/rails/active_storage/blobs/redirect/x", Mime: "video/mp2t"}
	if err := c.Reconcile(context.Background(), hub.URL, []Item{item}); err != nil {
		t.Fatal(err)
	}
	if !c.Ready(19, item.URL) {
		t.Fatal("not ready")
	}
	body, err := os.ReadFile(filepath.Join(dir, "19"))
	if err != nil || string(body) != "ts-bytes" {
		t.Fatalf("body %q err %v", body, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "19.partial")); !os.IsNotExist(err) {
		t.Fatal("partial remained")
	}
}

func TestPartialIsNotReady(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "19.partial"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if New(dir).Ready(19, "/clip") {
		t.Fatal("partial was ready")
	}
}

func TestSignatureQueryChangeDoesNotRedownload(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write([]byte("clip-bytes"))
	}))
	defer srv.Close()
	dir := t.TempDir()
	c := New(dir)
	yesterday := Item{
		ID:   160,
		URL:  srv.URL + "/media/clips/160.ts?response-content-type=video%2Fmp2t&X-Amz-Date=20261220T000000Z&X-Amz-Expires=172800&X-Amz-Signature=aaa",
		Mime: "video/mp2t",
	}
	today := Item{
		ID:   160,
		URL:  srv.URL + "/media/clips/160.ts?response-content-type=video%2Fmp2t&X-Amz-Date=20261221T000000Z&X-Amz-Expires=172800&X-Amz-Signature=bbb",
		Mime: "video/mp2t",
	}
	if err := c.Reconcile(context.Background(), srv.URL, []Item{yesterday}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(dir, "160"))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Reconcile(context.Background(), srv.URL, []Item{today}); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits %d, signature refresh must not download again", hits.Load())
	}
	after, err := os.ReadFile(filepath.Join(dir, "160"))
	if err != nil || string(after) != string(before) {
		t.Fatalf("cached file changed: %q err %v", after, err)
	}
	if !c.Ready(160, today.URL) {
		t.Fatal("complete clip must stay ready after signature refresh")
	}
	if _, err := os.Stat(filepath.Join(dir, "160.partial")); !os.IsNotExist(err) {
		t.Fatal("signature refresh must not start a partial download")
	}
}

func TestContentIdentityChangeDownloadsAgain(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write([]byte(r.URL.Path))
	}))
	defer srv.Close()
	dir := t.TempDir()
	c := New(dir)
	first := Item{
		ID:   167,
		URL:  srv.URL + "/media/clips/old-key.ts?X-Amz-Date=20261220T000000Z&X-Amz-Signature=aaa",
		Mime: "video/mp2t",
	}
	second := Item{
		ID:   167,
		URL:  srv.URL + "/media/clips/new-key.ts?X-Amz-Date=20261221T000000Z&X-Amz-Signature=bbb",
		Mime: "video/mp2t",
	}
	if err := c.Reconcile(context.Background(), srv.URL, []Item{first}); err != nil {
		t.Fatal(err)
	}
	if err := c.Reconcile(context.Background(), srv.URL, []Item{second}); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 2 {
		t.Fatalf("hits %d, content identity change must download", hits.Load())
	}
	body, err := os.ReadFile(filepath.Join(dir, "167"))
	if err != nil || string(body) != "/media/clips/new-key.ts" {
		t.Fatalf("body %q err %v", body, err)
	}
	if !c.Ready(167, second.URL) {
		t.Fatal("replacement clip must be ready")
	}
	if c.Ready(167, first.URL) {
		t.Fatal("old object path must not stay ready")
	}
}

func TestLegacySignedURLSidecarStillReady(t *testing.T) {
	dir := t.TempDir()
	legacy := "http://10.11.0.2:9000/media/clips/160.ts?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=akid%2F20261220%2Fru-central-1%2Fs3%2Faws4_request&X-Amz-Date=20261220T000000Z&X-Amz-Expires=172800&X-Amz-SignedHeaders=host&X-Amz-Signature=yesterday"
	today := "http://10.11.0.2:9000/media/clips/160.ts?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=akid%2F20261221%2Fru-central-1%2Fs3%2Faws4_request&X-Amz-Date=20261221T000000Z&X-Amz-Expires=172800&X-Amz-SignedHeaders=host&X-Amz-Signature=today"
	if err := os.WriteFile(filepath.Join(dir, "160"), []byte("cached-clip"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "160.url"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "160.mime"), []byte("video/mp2t"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := New(dir)
	if !c.Ready(160, today) {
		t.Fatal("upgrade must treat yesterday's signed sidecar as ready")
	}
	var hits atomic.Int32
	c.HTTP.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hits.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("should-not-download")),
			Header:     make(http.Header),
			Request:    r,
		}, nil
	})
	if err := c.Reconcile(context.Background(), "https://hub.example", []Item{{ID: 160, URL: today, Mime: "video/mp2t"}}); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 0 {
		t.Fatalf("hits %d, existing cache must not re-download after upgrade", hits.Load())
	}
	body, err := os.ReadFile(filepath.Join(dir, "160"))
	if err != nil || string(body) != "cached-clip" {
		t.Fatalf("cached file overwritten: %q err %v", body, err)
	}
}

func TestPartialSidecarIsNotReadyEvenWithCompleteName(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "160.partial"), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "160.url"), []byte("http://10.11.0.2:9000/media/clips/160.ts?X-Amz-Signature=aaa"), 0o600); err != nil {
		t.Fatal(err)
	}
	if New(dir).Ready(160, "http://10.11.0.2:9000/media/clips/160.ts?X-Amz-Signature=bbb") {
		t.Fatal("partial file must not be ready for air")
	}
}

func TestChangedURLDownloadsAgain(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write([]byte(r.URL.Path))
	}))
	defer srv.Close()
	dir := t.TempDir()
	c := New(dir)
	first := Item{ID: 19, URL: "/a.ts", Mime: "video/mp2t"}
	second := Item{ID: 19, URL: "/b.ts", Mime: "video/mp2t"}
	if err := c.Reconcile(context.Background(), srv.URL, []Item{first}); err != nil {
		t.Fatal(err)
	}
	if err := c.Reconcile(context.Background(), srv.URL, []Item{second}); err != nil {
		t.Fatal(err)
	}
	if !c.Ready(19, "/b.ts") || c.Ready(19, "/a.ts") {
		t.Fatal("url sidecar")
	}
	if hits.Load() != 2 {
		t.Fatalf("hits %d", hits.Load())
	}
}

func TestDeleteUnreferencedEvenWhenAnotherDownloadFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Write([]byte("ok"))
	}))
	defer srv.Close()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "19"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "19.url"), []byte("/old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "20"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "20.url"), []byte("/previous"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := New(dir).Reconcile(context.Background(), srv.URL, []Item{{ID: 20, URL: "/bad", Mime: "video/mp2t"}})
	if err == nil {
		t.Fatal("expected download error")
	}
	if _, statErr := os.Stat(filepath.Join(dir, "19")); !os.IsNotExist(statErr) {
		t.Fatal("unreferenced file kept")
	}
	if _, statErr := os.Stat(filepath.Join(dir, "20")); statErr != nil {
		t.Fatal("wanted file removed")
	}
}

func TestAtMostTwoDownloads(t *testing.T) {
	var current atomic.Int32
	var max atomic.Int32
	var started atomic.Int32
	release := make(chan struct{})
	var entered sync.WaitGroup
	entered.Add(2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := current.Add(1)
		arrival := started.Add(1)
		for {
			old := max.Load()
			if n <= old || max.CompareAndSwap(old, n) {
				break
			}
		}
		if arrival <= 2 {
			entered.Done()
		}
		<-release
		current.Add(-1)
		w.Write([]byte("x"))
	}))
	defer srv.Close()
	c := New(t.TempDir())
	done := make(chan struct{})
	go func() {
		_ = c.Reconcile(context.Background(), srv.URL, []Item{
			{ID: 1, URL: "/f", Mime: "video/mp2t"},
			{ID: 2, URL: "/f", Mime: "video/mp2t"},
			{ID: 3, URL: "/f", Mime: "video/mp2t"},
		})
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("reconcile finished before the third download was released")
	case <-waitEntered(&entered):
	case <-time.After(2 * time.Second):
		t.Fatal("two downloads did not start")
	}
	time.Sleep(50 * time.Millisecond)
	if max.Load() != 2 {
		t.Fatalf("max %d", max.Load())
	}
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reconcile did not finish")
	}
}

func waitEntered(wg *sync.WaitGroup) <-chan struct{} {
	ch := make(chan struct{})
	go func() {
		wg.Wait()
		close(ch)
	}()
	return ch
}
