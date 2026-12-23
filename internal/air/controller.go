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
)

const joinNullPackets = 100

const defaultAirBufferMs = 1500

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
}

type channel struct {
	mediaID  int
	writer   io.WriteCloser
	cancel   context.CancelFunc
	done     chan struct{}
	viewers  map[int]string // screenID -> serial
	timeline *feeder.Timeline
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
	if ch != nil && ch.mediaID == req.MediaID {
		if _, ok := ch.viewers[req.ScreenID]; ok {
			c.mu.Unlock()
			return nil
		}
		ch.viewers[req.ScreenID] = req.Serial
		c.mu.Unlock()
		return c.startViewer(ctx, req)
	}

	// Live channel, different media: swap feed in place — keep writer, keep viewers,
	// do not reopen StartStream for screens already on the channel URL.
	if ch != nil {
		_, alreadyViewer := ch.viewers[req.ScreenID]
		ch.viewers[req.ScreenID] = req.Serial
		oldCancel := ch.cancel
		oldDone := ch.done
		w := ch.writer
		c.mu.Unlock()

		oldCancel()
		<-oldDone

		if err := (&feeder.Feeder{}).WriteNullPackets(w, joinNullPackets); err != nil {
			c.teardownPort(req.Port, ch, w)
			return err
		}

		feedCtx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})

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
		c.mu.Unlock()

		feed := &feeder.Feeder{ChunkSize: c.ChunkSize, Pace: feeder.PaceMode(c.Pace)}
		tl := ch.timeline
		go func() {
			defer close(done)
			c.feedUntilDone(feedCtx, feed, path, w, req, tl)
		}()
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

	c.mu.Unlock()

	w, err := c.OpenWriter(req.Port)
	if err != nil {
		return err
	}

	feedCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	newCh := &channel{
		mediaID:  req.MediaID,
		writer:   w,
		cancel:   cancel,
		done:     done,
		viewers:  map[int]string{req.ScreenID: req.Serial},
		timeline: feeder.NewTimeline(),
	}

	c.mu.Lock()
	existing := c.channels[req.Port]
	if existing != nil {
		if existing.mediaID == req.MediaID {
			cancel()
			_ = w.Close()
			if _, ok := existing.viewers[req.ScreenID]; ok {
				c.mu.Unlock()
				return nil
			}
			existing.viewers[req.ScreenID] = req.Serial
			c.mu.Unlock()
			return c.startViewer(ctx, req)
		}
		cancel()
		_ = w.Close()
		c.mu.Unlock()
		return fmt.Errorf("stream port %d busy", req.Port)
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

	feed := &feeder.Feeder{ChunkSize: c.ChunkSize, Pace: feeder.PaceMode(c.Pace)}
	tl := newCh.timeline
	go func() {
		defer close(done)
		c.feedUntilDone(feedCtx, feed, path, w, req, tl)
	}()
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

func (c *Controller) feedUntilDone(ctx context.Context, feed *feeder.Feeder, path string, w io.Writer, req StartReq, tl *feeder.Timeline) {
	if err := feed.FeedFileDuration(ctx, path, w, req.Duration, tl); err != nil && ctx.Err() == nil && c.Log != nil {
		c.Log.Error("feed", "screen_id", req.ScreenID, "media_id", req.MediaID, "err", err.Error())
	}
	ticker := time.NewTicker(40 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := feed.WriteNullPackets(w, 10); err != nil {
				return
			}
		}
	}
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
