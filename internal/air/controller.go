package air

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"time"

	"mediateca-station/internal/feeder"
	"mediateca-station/internal/mpegts"
)

const joinNullPackets = 100

const defaultAirBufferMs = 1500

const idleFloor = 40 * time.Millisecond

type TV interface {
	StartStream(ctx context.Context, url string, bufferMs int) error
	Stop(ctx context.Context) error
}

type StartReq struct {
	ScreenID    int
	Serial      string
	Port        int
	MediaID     int
	Duration    time.Duration
	Orientation string
	CoverKey    string
}

type channel struct {
	mediaID  int
	writer   io.WriteCloser
	cancel   context.CancelFunc
	done     chan struct{}
	feedDone chan struct{}
	feeding  bool
	viewers  map[int]string // screenID -> serial
	covers   map[int]string // screenID -> covering key
	timeline *feeder.Timeline
	gop      []byte
}

type Controller struct {
	OpenWriter  func(port int) (io.WriteCloser, error)
	NewTV       func(serial string) TV
	MediaPath   func(id int) string
	StreamURL   func(screenID int) string
	Pace        string
	ChunkSize   int
	AirBufferMs int
	Log         *slog.Logger

	mu       sync.Mutex
	channels map[int]*channel // port -> shared stream channel
}

func (c *Controller) Start(ctx context.Context, req StartReq) error {
	path := c.MediaPath(req.MediaID)
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	_ = f.Close()

	c.mu.Lock()
	if c.channels == nil {
		c.channels = map[int]*channel{}
	}
	ch := c.channels[req.Port]
	if ch != nil {
		_, alreadyViewer := ch.viewers[req.ScreenID]
		sameMedia := ch.mediaID == req.MediaID
		sameCover := alreadyViewer && ch.covers[req.ScreenID] == req.CoverKey
		feeding := ch.feeding
		feedDone := ch.feedDone
		if sameMedia && alreadyViewer && sameCover {
			c.mu.Unlock()
			return nil
		}
		if sameMedia && !alreadyViewer {
			ch.viewers[req.ScreenID] = req.Serial
			if ch.covers == nil {
				ch.covers = map[int]string{}
			}
			ch.covers[req.ScreenID] = req.CoverKey
			c.mu.Unlock()
			return c.startViewer(ctx, req)
		}
		c.mu.Unlock()

		if feeding {
			if err := waitFeed(ctx, feedDone); err != nil {
				return err
			}
		}
		c.mu.Lock()
		cur := c.channels[req.Port]
		c.mu.Unlock()
		if cur != ch {
			if cur == nil {
				return nil
			}
			return c.Start(ctx, req)
		}
		return c.replaceFeed(ctx, req, path, alreadyViewer)
	}
	c.mu.Unlock()

	w, err := c.OpenWriter(req.Port)
	if err != nil {
		return err
	}

	feedCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	feedDone := make(chan struct{})
	newCh := &channel{
		mediaID:  req.MediaID,
		writer:   w,
		cancel:   cancel,
		done:     done,
		feedDone: feedDone,
		feeding:  true,
		viewers:  map[int]string{req.ScreenID: req.Serial},
		covers:   map[int]string{req.ScreenID: req.CoverKey},
		timeline: feeder.NewTimeline(),
	}

	c.mu.Lock()
	existing := c.channels[req.Port]
	if existing != nil {
		cancel()
		_ = w.Close()
		c.mu.Unlock()
		return c.Start(ctx, req)
	}
	c.channels[req.Port] = newCh
	c.mu.Unlock()

	// Priming nulls so broadcast has TS before the TV agent probes the URL.
	// Without bytes on the FIFO, broadcast accepts TCP but sends nothing → APK often returns 400.
	if err := (&feeder.Feeder{}).WriteNullPackets(w, joinNullPackets); err != nil {
		cancel()
		_ = w.Close()
		c.mu.Lock()
		if c.channels[req.Port] == newCh {
			delete(c.channels, req.Port)
		}
		c.mu.Unlock()
		return err
	}

	c.launchFeed(newCh, feedCtx, path, req)
	time.Sleep(100 * time.Millisecond)

	if err := c.startViewer(ctx, req); err != nil {
		cancel()
		<-done
		_ = w.Close()
		c.mu.Lock()
		if c.channels[req.Port] == newCh {
			delete(c.channels, req.Port)
		}
		c.mu.Unlock()
		return err
	}
	return nil
}

func waitFeed(ctx context.Context, feedDone chan struct{}) error {
	if feedDone == nil {
		return nil
	}
	select {
	case <-feedDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Controller) replaceFeed(ctx context.Context, req StartReq, path string, alreadyViewer bool) error {
	c.mu.Lock()
	ch := c.channels[req.Port]
	if ch == nil {
		c.mu.Unlock()
		return c.Start(ctx, req)
	}
	ch.viewers[req.ScreenID] = req.Serial
	if ch.covers == nil {
		ch.covers = map[int]string{}
	}
	ch.covers[req.ScreenID] = req.CoverKey
	oldCancel := ch.cancel
	oldDone := ch.done
	w := ch.writer
	c.mu.Unlock()

	if oldCancel != nil {
		oldCancel()
	}
	if oldDone != nil {
		<-oldDone
	}

	if ch.mediaID != req.MediaID {
		if err := (&feeder.Feeder{}).WriteNullPackets(w, joinNullPackets); err != nil {
			c.teardownPort(req.Port, ch, w)
			return err
		}
	}

	feedCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	feedDone := make(chan struct{})

	c.mu.Lock()
	cur := c.channels[req.Port]
	if cur != ch {
		c.mu.Unlock()
		cancel()
		return fmt.Errorf("stream port %d gone during media switch", req.Port)
	}
	ch.mediaID = req.MediaID
	ch.cancel = cancel
	ch.done = done
	ch.feedDone = feedDone
	ch.feeding = true
	c.mu.Unlock()

	c.launchFeed(ch, feedCtx, path, req)
	time.Sleep(100 * time.Millisecond)

	if alreadyViewer {
		return nil
	}
	if err := c.startViewer(ctx, req); err != nil {
		c.teardownPort(req.Port, ch, w)
		return err
	}
	return nil
}

func (c *Controller) launchFeed(ch *channel, feedCtx context.Context, path string, req StartReq) {
	feed := &feeder.Feeder{ChunkSize: c.ChunkSize, Pace: feeder.PaceMode(c.Pace)}
	done := ch.done
	feedDone := ch.feedDone
	go func() {
		defer close(done)
		c.feedUntilDone(feedCtx, feed, path, ch, req, feedDone)
	}()
}

// teardownPort cancels feed, closes writer, and drops the channel if it is still ch.
func (c *Controller) teardownPort(port int, ch *channel, w io.WriteCloser) {
	c.mu.Lock()
	cur := c.channels[port]
	var cancel context.CancelFunc
	var done chan struct{}
	if cur == ch {
		cancel = ch.cancel
		done = ch.done
		delete(c.channels, port)
	}
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
	if w != nil {
		_ = w.Close()
	}
}

func (c *Controller) startViewer(ctx context.Context, req StartReq) error {
	url := c.StreamURL(req.ScreenID)
	if url == "" {
		return fmt.Errorf("empty stream url for screen %d", req.ScreenID)
	}
	buf := c.AirBufferMs
	if buf <= 0 {
		buf = defaultAirBufferMs
	}
	return c.NewTV(req.Serial).StartStream(ctx, url, buf)
}

func (c *Controller) feedUntilDone(ctx context.Context, feed *feeder.Feeder, path string, ch *channel, req StartReq, feedDone chan struct{}) {
	tap := &gopTap{dst: ch.writer, ch: ch, mu: &c.mu}
	if err := feed.FeedFileDuration(ctx, path, tap, req.Duration, ch.timeline); err != nil && ctx.Err() == nil && c.Log != nil {
		c.Log.Error("feed", "screen_id", req.ScreenID, "media_id", req.MediaID, "err", err.Error())
	}
	c.mu.Lock()
	if ch.feedDone == feedDone {
		ch.feeding = false
	}
	c.mu.Unlock()
	if feedDone != nil {
		select {
		case <-feedDone:
		default:
			close(feedDone)
		}
	}
	if ctx.Err() != nil {
		return
	}
	c.idleJoinable(ctx, ch)
}

func (c *Controller) idleJoinable(ctx context.Context, ch *channel) {
	timer := time.NewTimer(idleFloor)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			c.mu.Lock()
			gop := append([]byte(nil), ch.gop...)
			tl := ch.timeline
			w := ch.writer
			c.mu.Unlock()
			if len(gop) == 0 {
				timer.Reset(idleFloor)
				continue
			}
			out := patchIdleGOP(gop, tl)
			if _, err := w.Write(out); err != nil {
				return
			}
			timer.Reset(idleGOPInterval(gop))
		}
	}
}

func idleGOPInterval(gop []byte) time.Duration {
	first, ok := firstPTS(gop)
	last, found := mpegts.MaxPTS(gop)
	if !ok || !found || last <= first {
		return idleFloor
	}
	d := time.Duration(last-first) * time.Second / 90000
	if d < idleFloor {
		return idleFloor
	}
	return d
}

func patchIdleGOP(gop []byte, tl *feeder.Timeline) []byte {
	out := append([]byte(nil), gop...)
	if tl == nil {
		return out
	}
	if tl.Patcher == nil {
		tl.Patcher = mpegts.NewPatcher()
	}
	first, ok := firstPTS(out)
	var delta int64
	if ok {
		delta = tl.NextPTS - first
	}
	for i := 0; i+mpegts.PacketSize <= len(out); i += mpegts.PacketSize {
		tl.Patcher.PatchPacket(out[i:i+mpegts.PacketSize], delta)
	}
	if last, found := mpegts.MaxPTS(out); found {
		tl.NextPTS = last + 3600
	}
	return out
}

func firstPTS(data []byte) (int64, bool) {
	for i := 0; i+mpegts.PacketSize <= len(data); i += mpegts.PacketSize {
		if pts, ok := mpegts.MaxPTS(data[i : i+mpegts.PacketSize]); ok {
			return pts, true
		}
	}
	return 0, false
}

type gopTap struct {
	dst io.Writer
	ch  *channel
	mu  *sync.Mutex
	hdr mpegts.HeaderCache
}

func (t *gopTap) Write(p []byte) (int, error) {
	n, err := t.dst.Write(p)
	if n > 0 {
		t.capture(p[:n])
	}
	return n, err
}

func (t *gopTap) capture(p []byte) {
	info := t.hdr.Analyze(p)
	t.mu.Lock()
	defer t.mu.Unlock()
	if info.KeyStart >= 0 {
		chunk := p[info.KeyStart:]
		if len(info.Config) > 0 {
			t.ch.gop = append(append([]byte{}, info.Config...), chunk...)
		} else {
			t.ch.gop = append([]byte{}, chunk...)
		}
		return
	}
	t.ch.gop = append(t.ch.gop, p...)
}

func (c *Controller) Stop(ctx context.Context, serial string, screenID int) error {
	c.mu.Lock()
	var ch *channel
	var port int
	for p, cch := range c.channels {
		if _, ok := cch.viewers[screenID]; ok {
			ch = cch
			port = p
			break
		}
	}
	if ch != nil {
		delete(ch.viewers, screenID)
		delete(ch.covers, screenID)
	}
	remaining := ch != nil && len(ch.viewers) > 0
	var waitDone chan struct{}
	var w io.WriteCloser
	var cancel context.CancelFunc
	if ch != nil && !remaining {
		waitDone = ch.done
		cancel = ch.cancel
		w = ch.writer
		delete(c.channels, port)
	}
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if waitDone != nil {
		<-waitDone
	}
	if w != nil {
		_ = w.Close()
	}
	return c.NewTV(serial).Stop(ctx)
}

func (c *Controller) GapNull(screenID int, count int) error {
	c.mu.Lock()
	var w io.WriteCloser
	for _, ch := range c.channels {
		if _, ok := ch.viewers[screenID]; ok {
			w = ch.writer
			break
		}
	}
	c.mu.Unlock()
	if w == nil {
		return nil
	}
	f := &feeder.Feeder{}
	return f.WriteNullPackets(w, count)
}
