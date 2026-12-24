package air

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type memTV struct {
	mu       sync.Mutex
	urls     []string
	bufs     []int
	stops    int
	startErr error
}

func (m *memTV) StartStream(ctx context.Context, url string, bufferMs int) error {
	if m.startErr != nil {
		return m.startErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.urls = append(m.urls, url)
	m.bufs = append(m.bufs, bufferMs)
	return nil
}
func (m *memTV) Stop(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stops++
	return nil
}

func TestControllerSameStartWhileFeedingKeepsOneWriter(t *testing.T) {
	dir := t.TempDir()
	media := filepath.Join(dir, "19")
	if err := os.WriteFile(media, bytesRepeatTS(8), 0o600); err != nil {
		t.Fatal(err)
	}
	var openCalls atomic.Int32
	r, pipeW, _ := os.Pipe()
	go io.Copy(io.Discard, r)
	tv := &memTV{}
	c := &Controller{
		OpenWriter: func(port int) (io.WriteCloser, error) {
			openCalls.Add(1)
			return pipeW, nil
		},
		NewTV:     func(serial string) TV { return tv },
		MediaPath: func(id int) string { return media },
		StreamURL: func(screenID int) string { return "http://192.168.33.1:8091/" },
		Pace:      "max",
		ChunkSize: 18800,
	}
	ctx := context.Background()
	req := StartReq{
		ScreenID: 7, Serial: "192.168.33.182:5555", Port: 8091,
		MediaID: 19, Duration: time.Second,
	}
	if err := c.Start(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx, req); err != nil {
		t.Fatal(err)
	}
	tv.mu.Lock()
	urls := len(tv.urls)
	tv.mu.Unlock()
	if openCalls.Load() != 1 {
		t.Fatalf("OpenWriter calls=%d want 1", openCalls.Load())
	}
	if urls != 1 {
		t.Fatalf("StartStream calls=%d want 1", urls)
	}
	if err := c.Stop(ctx, req.Serial, req.ScreenID); err != nil {
		t.Fatal(err)
	}
}

func TestControllerSameMediaReplayAfterEOFDoesNotRefeed(t *testing.T) {
	dir := t.TempDir()
	media := filepath.Join(dir, "133")
	payload := uniqueVideoPacket()
	if err := os.WriteFile(media, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	r, pipeW, _ := os.Pipe()
	got := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(r)
		got <- b
	}()
	tv := &memTV{}
	c := &Controller{
		OpenWriter: func(port int) (io.WriteCloser, error) { return pipeW, nil },
		NewTV:      func(serial string) TV { return tv },
		MediaPath:  func(id int) string { return media },
		StreamURL:  func(screenID int) string { return "http://192.168.33.1:8091/" },
		Pace:       "max",
		ChunkSize:  188,
	}
	ctx := context.Background()
	req := StartReq{
		ScreenID: 33, Serial: "192.168.33.100:5555", Port: 8091,
		MediaID: 133, Duration: 50 * time.Millisecond,
	}
	if err := c.Start(ctx, req); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if err := c.Start(ctx, req); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if err := c.Stop(ctx, req.Serial, req.ScreenID); err != nil {
		t.Fatal(err)
	}
	_ = pipeW.Close()
	out := <-got
	if n := bytesCount(out, payload); n != 1 {
		t.Fatalf("file payload copies=%d want 1 (current same-media replay stall)", n)
	}
}

func bytesRepeatTS(n int) []byte {
	out := make([]byte, 0, 188*n)
	for i := 0; i < n; i++ {
		pkt := make([]byte, 188)
		pkt[0] = 0x47
		out = append(out, pkt...)
	}
	return out
}

func uniqueVideoPacket() []byte {
	pkt := make([]byte, 188)
	pkt[0] = 0x47
	pkt[1] = 0x41
	pkt[2] = 0x00
	pkt[3] = 0x10
	pkt[4] = 0x51
	pkt[5] = 0xA5
	return pkt
}

func bytesCount(haystack, needle []byte) int {
	if len(needle) == 0 {
		return 0
	}
	n := 0
	for i := 0; i+len(needle) <= len(haystack); i++ {
		ok := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
				ok = false
				break
			}
		}
		if ok {
			n++
			i += len(needle) - 1
		}
	}
	return n
}

func TestControllerStartFeedsAndStartsTV(t *testing.T) {
	dir := t.TempDir()
	media := filepath.Join(dir, "19")
	if err := os.WriteFile(media, []byte{0x47, 0x00}, 0o600); err != nil {
		t.Fatal(err)
	}
	r, w, _ := os.Pipe()
	go io.Copy(io.Discard, r)
	tv := &memTV{}
	c := &Controller{
		OpenWriter: func(port int) (io.WriteCloser, error) { return w, nil },
		NewTV:      func(serial string) TV { return tv },
		MediaPath:  func(id int) string { return media },
		StreamURL:  func(screenID int) string { return "http://192.168.33.1:8091/" },
		Pace:       "max",
		ChunkSize:  18800,
	}
	ctx := context.Background()
	if err := c.Start(ctx, StartReq{
		ScreenID: 7, Serial: "192.168.33.182:5555", Port: 8091,
		MediaID: 19, Duration: time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	tv.mu.Lock()
	defer tv.mu.Unlock()
	if len(tv.urls) != 1 {
		t.Fatalf("urls=%v", tv.urls)
	}
	if len(tv.bufs) != 1 || tv.bufs[0] != 1500 {
		t.Fatalf("bufs=%v want 1500", tv.bufs)
	}
}

func TestControllerJoinReusesWriterAndSkipsSecondStartStream(t *testing.T) {
	dir := t.TempDir()
	media := filepath.Join(dir, "19")
	if err := os.WriteFile(media, []byte{0x47, 0x00, 0x01}, 0o600); err != nil {
		t.Fatal(err)
	}
	var openCalls atomic.Int32
	var closeCalls atomic.Int32
	r, pipeW, _ := os.Pipe()
	go io.Copy(io.Discard, r)
	tracked := &countCloser{WriteCloser: pipeW, onClose: func() { closeCalls.Add(1) }}
	tv := &memTV{}
	c := &Controller{
		OpenWriter: func(port int) (io.WriteCloser, error) {
			openCalls.Add(1)
			return tracked, nil
		},
		NewTV:     func(serial string) TV { return tv },
		MediaPath: func(id int) string { return media },
		StreamURL: func(screenID int) string { return "http://192.168.33.1:8091/" },
		Pace:      "max",
		ChunkSize: 18800,
	}

	ctx := context.Background()
	req := StartReq{
		ScreenID: 7, Serial: "192.168.33.182:5555", Port: 8091,
		MediaID: 19, Duration: 200 * time.Millisecond,
	}
	if err := c.Start(ctx, req); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	if err := c.Start(ctx, req); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	tv.mu.Lock()
	urls := len(tv.urls)
	tv.mu.Unlock()
	if openCalls.Load() != 1 {
		t.Fatalf("OpenWriter calls=%d want 1", openCalls.Load())
	}
	if urls != 1 {
		t.Fatalf("StartStream calls=%d want 1", urls)
	}
	if err := c.Stop(ctx, req.Serial, req.ScreenID); err != nil {
		t.Fatal(err)
	}
	if closeCalls.Load() != 1 {
		t.Fatalf("Close calls=%d want 1", closeCalls.Load())
	}
}

func TestControllerTwoScreensShareOnePort(t *testing.T) {
	dir := t.TempDir()
	media := filepath.Join(dir, "19")
	if err := os.WriteFile(media, []byte{0x47, 0x00}, 0o600); err != nil {
		t.Fatal(err)
	}
	var openCalls atomic.Int32
	var closeCalls atomic.Int32
	r, pipeW, _ := os.Pipe()
	go io.Copy(io.Discard, r)
	tracked := &countCloser{WriteCloser: pipeW, onClose: func() { closeCalls.Add(1) }}
	tvs := map[string]*memTV{}
	c := &Controller{
		OpenWriter: func(port int) (io.WriteCloser, error) {
			openCalls.Add(1)
			return tracked, nil
		},
		NewTV: func(serial string) TV {
			if tv, ok := tvs[serial]; ok {
				return tv
			}
			tv := &memTV{}
			tvs[serial] = tv
			return tv
		},
		MediaPath: func(id int) string { return media },
		StreamURL: func(screenID int) string { return "http://192.168.33.1:8091/" },
		Pace:      "max",
		ChunkSize: 18800,
	}
	ctx := context.Background()
	first := StartReq{ScreenID: 7, Serial: "192.168.33.182:5555", Port: 8091, MediaID: 19, Duration: time.Second}
	second := StartReq{ScreenID: 8, Serial: "192.168.33.183:5555", Port: 8091, MediaID: 19, Duration: time.Second}
	if err := c.Start(ctx, first); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx, second); err != nil {
		t.Fatal(err)
	}
	if openCalls.Load() != 1 {
		t.Fatalf("OpenWriter=%d", openCalls.Load())
	}
	if len(tvs[first.Serial].urls) != 1 || len(tvs[second.Serial].urls) != 1 {
		t.Fatalf("starts %d %d", len(tvs[first.Serial].urls), len(tvs[second.Serial].urls))
	}
	if err := c.Stop(ctx, first.Serial, first.ScreenID); err != nil {
		t.Fatal(err)
	}
	if closeCalls.Load() != 0 || tvs[first.Serial].stops != 1 {
		t.Fatalf("close=%d stops=%d", closeCalls.Load(), tvs[first.Serial].stops)
	}
	if err := c.Stop(ctx, second.Serial, second.ScreenID); err != nil {
		t.Fatal(err)
	}
	if closeCalls.Load() != 1 {
		t.Fatalf("close=%d", closeCalls.Load())
	}
}

type countCloser struct {
	io.WriteCloser
	onClose func()
}

func (c *countCloser) Close() error {
	if c.onClose != nil {
		c.onClose()
	}
	return c.WriteCloser.Close()
}

func TestControllerMediaIDSwitchOnSharedPort(t *testing.T) {
	dir := t.TempDir()
	media19 := filepath.Join(dir, "19")
	media20 := filepath.Join(dir, "20")
	if err := os.WriteFile(media19, []byte{0x47, 0x00}, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(media20, []byte{0x47, 0x01}, 0o600); err != nil {
		t.Fatal(err)
	}
	var openCalls atomic.Int32
	var closeCalls atomic.Int32
	tvs := map[string]*memTV{}
	c := &Controller{
		OpenWriter: func(port int) (io.WriteCloser, error) {
			openCalls.Add(1)
			r, pipeW, err := os.Pipe()
			if err != nil {
				return nil, err
			}
			go io.Copy(io.Discard, r)
			return &countCloser{WriteCloser: pipeW, onClose: func() { closeCalls.Add(1) }}, nil
		},
		NewTV: func(serial string) TV {
			if tv, ok := tvs[serial]; ok {
				return tv
			}
			tv := &memTV{}
			tvs[serial] = tv
			return tv
		},
		MediaPath: func(id int) string {
			if id == 20 {
				return media20
			}
			return media19
		},
		StreamURL: func(screenID int) string { return "http://192.168.33.1:8091/" },
		Pace:      "max",
		ChunkSize: 18800,
	}
	ctx := context.Background()
	port := 8091
	sameMedia := StartReq{ScreenID: 7, Serial: "192.168.33.182:5555", Port: port, MediaID: 19, Duration: 200 * time.Millisecond}
	otherScreen := StartReq{ScreenID: 8, Serial: "192.168.33.183:5555", Port: port, MediaID: 19, Duration: 200 * time.Millisecond}
	if err := c.Start(ctx, sameMedia); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx, otherScreen); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	if openCalls.Load() != 1 {
		t.Fatalf("OpenWriter after same media=%d want 1", openCalls.Load())
	}

	switched := StartReq{ScreenID: 7, Serial: sameMedia.Serial, Port: port, MediaID: 20, Duration: 200 * time.Millisecond}
	if err := c.Start(ctx, switched); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	if openCalls.Load() != 1 {
		t.Fatalf("OpenWriter after media switch=%d want 1", openCalls.Load())
	}
	if closeCalls.Load() != 0 {
		t.Fatalf("Close after media switch=%d want 0", closeCalls.Load())
	}
	if len(tvs[sameMedia.Serial].urls) != 1 {
		t.Fatalf("first screen StartStream calls=%d want 1", len(tvs[sameMedia.Serial].urls))
	}

	joinNew := StartReq{ScreenID: 8, Serial: otherScreen.Serial, Port: port, MediaID: 20, Duration: 200 * time.Millisecond}
	if err := c.Start(ctx, joinNew); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	if openCalls.Load() != 1 {
		t.Fatalf("OpenWriter after second joins new media=%d want 1", openCalls.Load())
	}
	if len(tvs[otherScreen.Serial].urls) != 1 {
		t.Fatalf("second screen StartStream calls=%d want 1", len(tvs[otherScreen.Serial].urls))
	}
	if closeCalls.Load() != 0 {
		t.Fatalf("Close before Stop=%d want 0", closeCalls.Load())
	}
	if err := c.Stop(ctx, sameMedia.Serial, sameMedia.ScreenID); err != nil {
		t.Fatal(err)
	}
	if err := c.Stop(ctx, otherScreen.Serial, otherScreen.ScreenID); err != nil {
		t.Fatal(err)
	}
	if closeCalls.Load() != 1 {
		t.Fatalf("Close after last Stop=%d want 1", closeCalls.Load())
	}
}

func TestControllerMediaSwitchReusesWriterAndSkipsStartStream(t *testing.T) {
	dir := t.TempDir()
	media19 := filepath.Join(dir, "19")
	media20 := filepath.Join(dir, "20")
	if err := os.WriteFile(media19, []byte{0x47, 0x00}, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(media20, []byte{0x47, 0x01}, 0o600); err != nil {
		t.Fatal(err)
	}
	var openCalls atomic.Int32
	var closeCalls atomic.Int32
	r, pipeW, _ := os.Pipe()
	go io.Copy(io.Discard, r)
	tracked := &countCloser{WriteCloser: pipeW, onClose: func() { closeCalls.Add(1) }}
	tv := &memTV{}
	c := &Controller{
		OpenWriter: func(port int) (io.WriteCloser, error) {
			openCalls.Add(1)
			return tracked, nil
		},
		NewTV: func(serial string) TV { return tv },
		MediaPath: func(id int) string {
			if id == 20 {
				return media20
			}
			return media19
		},
		StreamURL: func(screenID int) string { return "http://192.168.33.1:8091/" },
		Pace:      "max",
		ChunkSize: 18800,
	}
	ctx := context.Background()
	first := StartReq{ScreenID: 7, Serial: "192.168.33.182:5555", Port: 8091, MediaID: 19, Duration: 200 * time.Millisecond}
	if err := c.Start(ctx, first); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	next := StartReq{ScreenID: 7, Serial: first.Serial, Port: 8091, MediaID: 20, Duration: 200 * time.Millisecond}
	if err := c.Start(ctx, next); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	tv.mu.Lock()
	starts := len(tv.urls)
	tv.mu.Unlock()
	if openCalls.Load() != 1 {
		t.Fatalf("OpenWriter=%d want 1", openCalls.Load())
	}
	if starts != 1 {
		t.Fatalf("StartStream=%d want 1", starts)
	}
	if closeCalls.Load() != 0 {
		t.Fatalf("Close before Stop=%d want 0", closeCalls.Load())
	}
	if err := c.Stop(ctx, first.Serial, first.ScreenID); err != nil {
		t.Fatal(err)
	}
	if closeCalls.Load() != 1 || tv.stops != 1 {
		t.Fatalf("after Stop close=%d stops=%d", closeCalls.Load(), tv.stops)
	}
}

func TestControllerMediaSwitchMissingFileLeavesChannel(t *testing.T) {
	dir := t.TempDir()
	media19 := filepath.Join(dir, "19")
	if err := os.WriteFile(media19, []byte{0x47, 0x00}, 0o600); err != nil {
		t.Fatal(err)
	}
	var openCalls atomic.Int32
	var closeCalls atomic.Int32
	r, pipeW, _ := os.Pipe()
	go io.Copy(io.Discard, r)
	tracked := &countCloser{WriteCloser: pipeW, onClose: func() { closeCalls.Add(1) }}
	tv := &memTV{}
	c := &Controller{
		OpenWriter: func(port int) (io.WriteCloser, error) {
			openCalls.Add(1)
			return tracked, nil
		},
		NewTV: func(serial string) TV { return tv },
		MediaPath: func(id int) string {
			if id == 20 {
				return filepath.Join(dir, "missing-20")
			}
			return media19
		},
		StreamURL: func(screenID int) string { return "http://192.168.33.1:8091/" },
		Pace:      "max",
		ChunkSize: 18800,
	}
	ctx := context.Background()
	first := StartReq{ScreenID: 7, Serial: "192.168.33.182:5555", Port: 8091, MediaID: 19, Duration: time.Second}
	if err := c.Start(ctx, first); err != nil {
		t.Fatal(err)
	}
	err := c.Start(ctx, StartReq{ScreenID: 7, Serial: first.Serial, Port: 8091, MediaID: 20, Duration: time.Second})
	if err == nil {
		t.Fatal("expected missing-file error")
	}
	if openCalls.Load() != 1 {
		t.Fatalf("OpenWriter=%d want 1", openCalls.Load())
	}
	if closeCalls.Load() != 0 {
		t.Fatalf("Close on missing next file=%d want 0 (no switch started)", closeCalls.Load())
	}
	c.mu.Lock()
	left := c.channels[8091]
	c.mu.Unlock()
	if left == nil {
		t.Fatal("channel should remain after failed open of next media")
	}
	if left.mediaID != 19 {
		t.Fatalf("mediaID=%d want 19", left.mediaID)
	}
}

func TestControllerStartStreamFailureTearsDownChannel(t *testing.T) {
	dir := t.TempDir()
	media := filepath.Join(dir, "19")
	if err := os.WriteFile(media, []byte{0x47, 0x00}, 0o600); err != nil {
		t.Fatal(err)
	}
	var closeCalls atomic.Int32
	r, pipeW, _ := os.Pipe()
	go io.Copy(io.Discard, r)
	tracked := &countCloser{WriteCloser: pipeW, onClose: func() { closeCalls.Add(1) }}
	wantErr := errors.New("start stream failed")
	tv := &memTV{startErr: wantErr}
	c := &Controller{
		OpenWriter: func(port int) (io.WriteCloser, error) { return tracked, nil },
		NewTV:      func(serial string) TV { return tv },
		MediaPath:  func(id int) string { return media },
		StreamURL:  func(screenID int) string { return "http://192.168.33.1:8091/" },
		Pace:       "max",
		ChunkSize:  18800,
	}
	ctx := context.Background()
	req := StartReq{
		ScreenID: 7, Serial: "192.168.33.182:5555", Port: 8091,
		MediaID: 19, Duration: time.Second,
	}
	if err := c.Start(ctx, req); !errors.Is(err, wantErr) {
		t.Fatalf("Start err=%v want %v", err, wantErr)
	}
	c.mu.Lock()
	left := c.channels[req.Port]
	c.mu.Unlock()
	if left != nil {
		t.Fatal("channel left in map after StartStream failure")
	}
	if closeCalls.Load() != 1 {
		t.Fatalf("writer Close calls=%d want 1", closeCalls.Load())
	}
}
