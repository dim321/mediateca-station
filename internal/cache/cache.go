package cache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Item struct {
	ID   int
	URL  string
	Mime string
}

// DownloadTimeout caps one media GET. Cellular VPN links can sit near
// 10 KiB/s; a ~15 MiB broadcast clip then needs ~25 minutes, and larger
// clips need correspondingly longer. The previous 10-minute cap aborted
// those transfers, left a .partial, and with package 304 skipping
// Reconcile the miss stayed sticky.
const DownloadTimeout = 300 * time.Minute

// StallTimeout aborts a media GET that makes no byte progress. A half-open
// or dead TCP path can otherwise hold one of the two download slots until
// DownloadTimeout (hours), freezing the rest of Reconcile. Slow-but-steady
// links keep resetting the idle timer on every read.
const StallTimeout = 5 * time.Minute

// HeaderTimeout caps waiting for response headers on a media GET. This is
// intentionally much shorter than StallTimeout: TTFB from MinIO should be
// seconds, not minutes. Tying it to StallTimeout (5m) made hung connects /
// dead keep-alives look like "cache stuck, no .partial" for a long window
// while telemetry (#22) kept reporting a healthy 6/8 snapshot.
const HeaderTimeout = 60 * time.Second

type Cache struct {
	Dir  string
	HTTP *http.Client
	// Stall is the no-progress abort; zero means StallTimeout.
	Stall time.Duration
	sem   chan struct{}
}

func New(dir string) *Cache {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = HeaderTimeout
	// Cellular VPN paths leave half-open keep-alives that accept Write
	// of the request and then never deliver headers. Prefer a fresh
	// dial per media GET over reusing a dead pooled conn.
	tr.DisableKeepAlives = true
	return &Cache{
		Dir: dir,
		HTTP: &http.Client{
			Timeout:   DownloadTimeout,
			Transport: tr,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("too many redirects")
				}
				req.Header.Del("Authorization")
				return nil
			},
		},
		sem: make(chan struct{}, 2),
	}
}

func (c *Cache) stallTimeout() time.Duration {
	if c.Stall > 0 {
		return c.Stall
	}
	return StallTimeout
}

func Resolve(base, raw string) (string, error) {
	b, err := url.Parse(strings.TrimRight(base, "/"))
	if err != nil {
		return "", err
	}
	ref, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	return b.ResolveReference(ref).String(), nil
}

func (c *Cache) Ready(id int, rawURL string) bool {
	got, err := os.ReadFile(c.sidecar(id, ".url"))
	if err != nil || !sameMediaURL(string(got), rawURL) {
		return false
	}
	info, err := os.Stat(c.final(id))
	return err == nil && info.Mode().IsRegular()
}

// signatureQueryKeys are presign fields that change when the hub refreshes
// a media URL. They are not content identity: the package has no
// checksum, size, or updated marker, so cache readiness uses media id
// (the cache filename) plus the URL with these query keys removed.
var signatureQueryKeys = map[string]struct{}{
	"x-amz-algorithm":      {},
	"x-amz-credential":     {},
	"x-amz-date":           {},
	"x-amz-expires":        {},
	"x-amz-signedheaders":  {},
	"x-amz-signature":      {},
	"x-amz-security-token": {},
	"x-amz-content-sha256": {},
	"awsaccesskeyid":       {},
	"signature":            {},
	"expires":              {},
	"security-token":       {},
}

func sameMediaURL(cached, want string) bool {
	if cached == want {
		return true
	}
	return mediaURLIdentity(cached) == mediaURLIdentity(want)
}

func mediaURLIdentity(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	q := u.Query()
	for key := range q {
		if _, ok := signatureQueryKeys[strings.ToLower(key)]; ok {
			q.Del(key)
		}
	}
	u.RawQuery = q.Encode()
	u.Fragment = ""
	return u.String()
}

// StagedReady reports a completed download kept aside because the live
// file still belongs to the current playlist (same id, different URL).
func (c *Cache) StagedReady(id int, rawURL string) bool {
	got, err := os.ReadFile(c.sidecar(id, ".staged.url"))
	if err != nil || !sameMediaURL(string(got), rawURL) {
		return false
	}
	info, err := os.Stat(c.sidecar(id, ".staged"))
	return err == nil && info.Mode().IsRegular()
}

// Available is true when the clip can be published for rawURL, either as
// the live file or as a staged replacement waiting for package promotion.
func (c *Cache) Available(id int, rawURL string) bool {
	return c.Ready(id, rawURL) || c.StagedReady(id, rawURL)
}

func (c *Cache) Path(id int) string {
	return c.final(id)
}

func (c *Cache) Open(id int) (*os.File, string, error) {
	f, err := os.Open(c.final(id))
	if err != nil {
		return nil, "", err
	}
	mime, err := os.ReadFile(c.sidecar(id, ".mime"))
	if err != nil {
		f.Close()
		return nil, "", err
	}
	return f, string(mime), nil
}

func (c *Cache) Reconcile(ctx context.Context, base string, items []Item) error {
	return c.ReconcileKeep(ctx, base, items, itemIDs(items))
}

// ReconcileKeep downloads items and then deletes cache files whose id is
// not in keep. keep may be a superset of items so a pending playlist can
// download without deleting files the still-current playlist needs.
func (c *Cache) ReconcileKeep(ctx context.Context, base string, items []Item, keep map[int]struct{}) error {
	return c.ReconcileKeepIf(ctx, base, items, keep, nil)
}

// ReconcileKeepIf is ReconcileKeep with a start gate. allow is checked
// immediately before each download starts; a false result skips that item.
// Items are started in slice order with the same two-download cap.
func (c *Cache) ReconcileKeepIf(ctx context.Context, base string, items []Item, keep map[int]struct{}, allow func(Item) bool) error {
	if err := os.MkdirAll(c.Dir, 0o700); err != nil {
		return err
	}
	if keep == nil {
		keep = itemIDs(items)
	}
	jobs := make(chan Item)
	var wg sync.WaitGroup
	errCh := make(chan error, len(items))
	workers := 2
	if len(items) < workers {
		workers = len(items)
	}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range jobs {
				if allow != nil && !allow(item) {
					continue
				}
				if err := c.ensure(ctx, base, item); err != nil {
					errCh <- err
				}
			}
		}()
	}
	for _, item := range items {
		select {
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			close(errCh)
			var errs []error
			for err := range errCh {
				errs = append(errs, err)
			}
			errs = append(errs, ctx.Err())
			return errors.Join(errs...)
		case jobs <- item:
		}
	}
	close(jobs)
	wg.Wait()
	close(errCh)
	var errs []error
	for err := range errCh {
		errs = append(errs, err)
	}
	if err := c.deleteMissing(keep); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// CommitStaged publishes staged replacements into the live cache names.
// Call for the live package after a cache pass, and after a pending
// package has become current.
func (c *Cache) CommitStaged(items []Item) error {
	var errs []error
	for _, item := range items {
		if !c.StagedReady(item.ID, item.URL) {
			continue
		}
		if err := os.Rename(c.sidecar(item.ID, ".staged"), c.final(item.ID)); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := os.Rename(c.sidecar(item.ID, ".staged.url"), c.sidecar(item.ID, ".url")); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := os.Rename(c.sidecar(item.ID, ".staged.mime"), c.sidecar(item.ID, ".mime")); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Prune deletes cache files whose id is not in keep.
func (c *Cache) Prune(keep map[int]struct{}) error {
	if keep == nil {
		keep = map[int]struct{}{}
	}
	return c.deleteMissing(keep)
}

func (c *Cache) ensure(ctx context.Context, base string, item Item) error {
	if c.Available(item.ID, item.URL) {
		return nil
	}
	resolved, err := Resolve(base, item.URL)
	if err != nil {
		return fmt.Errorf("media %d: resolve: %w", item.ID, err)
	}
	if err := c.download(ctx, item, resolved); err != nil {
		return fmt.Errorf("media %d: %w", item.ID, err)
	}
	return nil
}

func (c *Cache) download(ctx context.Context, item Item, resolved string) error {
	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	case <-ctx.Done():
		return ctx.Err()
	}
	return c.downloadOnce(ctx, item, resolved, true)
}

func (c *Cache) downloadOnce(ctx context.Context, item Item, resolved string, allowRangeRetry bool) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	partial := c.sidecar(item.ID, ".partial")
	offset, err := c.resumeOffset(item)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, resolved, nil)
	if err != nil {
		return err
	}
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		offset = 0
	case http.StatusPartialContent:
		start, ok := contentRangeStart(resp.Header.Get("Content-Range"))
		if !ok || start != offset {
			_ = os.Remove(partial)
			_ = os.Remove(c.sidecar(item.ID, ".partial.url"))
			return fmt.Errorf("unexpected content-range %q", resp.Header.Get("Content-Range"))
		}
	case http.StatusRequestedRangeNotSatisfiable:
		_ = resp.Body.Close()
		_ = os.Remove(partial)
		_ = os.Remove(c.sidecar(item.ID, ".partial.url"))
		if allowRangeRetry && offset > 0 {
			return c.downloadOnce(ctx, item, resolved, false)
		}
		return fmt.Errorf("status %d", resp.StatusCode)
	default:
		return fmt.Errorf("status %d", resp.StatusCode)
	}

	flags := os.O_CREATE | os.O_WRONLY
	if offset == 0 {
		flags |= os.O_TRUNC
	} else {
		flags |= os.O_APPEND
	}
	f, err := os.OpenFile(partial, flags, 0o600)
	if err != nil {
		return err
	}
	if err := os.WriteFile(c.sidecar(item.ID, ".partial.url"), []byte(item.URL), 0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := copyWithStall(ctx, cancel, f, resp.Body, c.stallTimeout()); err != nil {
		_ = f.Sync()
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return c.publishDownload(item)
}

func (c *Cache) resumeOffset(item Item) (int64, error) {
	partial := c.sidecar(item.ID, ".partial")
	info, err := os.Stat(partial)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		_ = os.Remove(partial)
		return 0, nil
	}
	got, err := os.ReadFile(c.sidecar(item.ID, ".partial.url"))
	if err != nil || !sameMediaURL(string(got), item.URL) {
		_ = os.Remove(partial)
		_ = os.Remove(c.sidecar(item.ID, ".partial.url"))
		return 0, nil
	}
	return info.Size(), nil
}

func (c *Cache) publishDownload(item Item) error {
	partial := c.sidecar(item.ID, ".partial")
	if c.mustStage(item) {
		if err := os.Rename(partial, c.sidecar(item.ID, ".staged")); err != nil {
			return err
		}
		if err := os.WriteFile(c.sidecar(item.ID, ".staged.url"), []byte(item.URL), 0o600); err != nil {
			return err
		}
		if err := os.WriteFile(c.sidecar(item.ID, ".staged.mime"), []byte(item.Mime), 0o600); err != nil {
			return err
		}
		_ = os.Remove(c.sidecar(item.ID, ".partial.url"))
		return nil
	}
	if err := os.Rename(partial, c.final(item.ID)); err != nil {
		return err
	}
	if err := os.WriteFile(c.sidecar(item.ID, ".url"), []byte(item.URL), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(c.sidecar(item.ID, ".mime"), []byte(item.Mime), 0o600); err != nil {
		return err
	}
	_ = os.Remove(c.sidecar(item.ID, ".partial.url"))
	return nil
}

// mustStage keeps the live file when it still belongs to another URL.
// Playback of the current playlist reads that live file.
func (c *Cache) mustStage(item Item) bool {
	info, err := os.Stat(c.final(item.ID))
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	got, err := os.ReadFile(c.sidecar(item.ID, ".url"))
	if err != nil {
		return false
	}
	return !sameMediaURL(string(got), item.URL)
}

func contentRangeStart(header string) (int64, bool) {
	header = strings.TrimSpace(header)
	if !strings.HasPrefix(header, "bytes ") {
		return 0, false
	}
	rest := strings.TrimPrefix(header, "bytes ")
	dash := strings.IndexByte(rest, '-')
	if dash <= 0 {
		return 0, false
	}
	n, err := strconv.ParseInt(rest[:dash], 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// copyWithStall is io.Copy plus an idle abort: if src yields no bytes for
// idle, cancel is called so the HTTP request (and blocked Read) unwinds.
func copyWithStall(ctx context.Context, cancel context.CancelFunc, dst io.Writer, src io.Reader, idle time.Duration) (int64, error) {
	if idle <= 0 {
		return io.Copy(dst, src)
	}
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				if time.Since(time.Unix(0, last.Load())) > idle {
					cancel()
					return
				}
			}
		}
	}()
	buf := make([]byte, 32*1024)
	var written int64
	for {
		nr, er := src.Read(buf)
		if nr > 0 {
			last.Store(time.Now().UnixNano())
			nw, ew := dst.Write(buf[0:nr])
			if nw < 0 || nr < nw {
				nw = 0
				if ew == nil {
					ew = errors.New("invalid write result")
				}
			}
			written += int64(nw)
			if ew != nil {
				return written, ew
			}
			if nr != nw {
				return written, io.ErrShortWrite
			}
		}
		if er != nil {
			if er == io.EOF {
				return written, nil
			}
			return written, er
		}
	}
}

func (c *Cache) deleteMissing(want map[int]struct{}) error {
	entries, err := os.ReadDir(c.Dir)
	if err != nil {
		return err
	}
	seen := map[int]struct{}{}
	for _, entry := range entries {
		name := entry.Name()
		idPart := name
		if dot := strings.IndexByte(name, '.'); dot >= 0 {
			idPart = name[:dot]
		}
		id, err := strconv.Atoi(idPart)
		if err != nil {
			continue
		}
		if _, ok := want[id]; ok {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		for _, suffix := range cacheSuffixes {
			_ = os.Remove(filepath.Join(c.Dir, strconv.Itoa(id)+suffix))
		}
	}
	return nil
}

var cacheSuffixes = []string{
	"", ".url", ".mime", ".partial", ".partial.url",
	".staged", ".staged.url", ".staged.mime",
}

func itemIDs(items []Item) map[int]struct{} {
	want := map[int]struct{}{}
	for _, item := range items {
		want[item.ID] = struct{}{}
	}
	return want
}

func (c *Cache) final(id int) string {
	return filepath.Join(c.Dir, strconv.Itoa(id))
}

func (c *Cache) sidecar(id int, suffix string) string {
	return filepath.Join(c.Dir, strconv.Itoa(id)+suffix)
}
