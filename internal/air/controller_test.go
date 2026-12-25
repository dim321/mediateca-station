package air

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mediateca-station/internal/mpegts"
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
		MediaID: 19, Duration: time.Second, CoverKey: "7:19:slot-a",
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

func TestControllerSameMediaReplayAfterEOFRefeeds(t *testing.T) {
	dir := t.TempDir()
	media := filepath.Join(dir, "133")
	first := uniqueVideoPacket()
	if err := os.WriteFile(media, first, 0o600); err != nil {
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
		MediaID: 133, Duration: 50 * time.Millisecond, CoverKey: "33:133:slot-a",
	}
	if err := c.Start(ctx, req); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	replay := uniqueVideoPacket()
	replay[20] = 0xB2
	replay[21] = 0x21
	if err := os.WriteFile(media, replay, 0o600); err != nil {
		t.Fatal(err)
	}
	next := req
	next.CoverKey = "33:133:slot-b"
	if err := c.Start(ctx, next); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if err := c.Stop(ctx, req.Serial, req.ScreenID); err != nil {
		t.Fatal(err)
	}
	_ = pipeW.Close()
	out := <-got
	if n := bytes.Count(out, []byte{0xB2, 0x21}); n < 1 {
		t.Fatalf("replay marker copies=%d want file reopen after EOF", n)
	}
}

func pacedVideoFile(t *testing.T, dir, name string, packets int) []byte {
	t.Helper()
	var payload []byte
	for i := 0; i < packets; i++ {
		pkt := make([]byte, 188)
		pkt[0] = 0x47
		pkt[1] = 0x41
		pkt[2] = 0x00
		pkt[3] = 0x10 | byte(i&0x0f)
		p := pkt[4:]
		p[0], p[1], p[2], p[3] = 0, 0, 1, 0xe0
		p[6] = 0x80
		p[7] = 0x80
		p[8] = 5
		pts := int64(90000 + i*3600)
		p[9] = 0x21 | byte((pts>>30)&7)<<1
		p[10] = byte(pts >> 22)
		p[11] = byte((pts>>15)&0x7f)<<1 | 1
		p[12] = byte(pts >> 7)
		p[13] = byte(pts&0x7f)<<1 | 1
		pkt[40] = 0xC3
		pkt[41] = byte(i)
		if i == 0 {
			copy(pkt[18:], []byte{0x00, 0x00, 0x01, 0x65})
		}
		payload = append(payload, pkt...)
	}
	if err := os.WriteFile(filepath.Join(dir, name), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestControllerSameMediaHoldThenReopenDuringTail(t *testing.T) {
	dir := t.TempDir()
	_ = pacedVideoFile(t, dir, "133", 8)
	media := filepath.Join(dir, "133")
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
		Pace:       "realtime",
		ChunkSize:  188,
	}
	ctx := context.Background()
	req := StartReq{
		ScreenID: 33, Serial: "192.168.33.100:5555", Port: 8091,
		MediaID: 133, Duration: 80 * time.Millisecond, CoverKey: "33:133:slot-a",
	}
	if err := c.Start(ctx, req); err != nil {
		t.Fatal(err)
	}
	time.Sleep(90 * time.Millisecond)
	rewritten := pacedVideoFile(t, dir, "133", 8)
	for i := 0; i < 8; i++ {
		rewritten[i*188+41] = byte(0x80 + i)
	}
	if err := os.WriteFile(media, rewritten, 0o600); err != nil {
		t.Fatal(err)
	}
	next := req
	next.CoverKey = "33:133:slot-b"
	start := time.Now()
	if err := c.Start(ctx, next); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 80*time.Millisecond {
		t.Fatal("same-media start during tail returned before EOF hold")
	}
	time.Sleep(200 * time.Millisecond)
	if err := c.Stop(ctx, req.Serial, req.ScreenID); err != nil {
		t.Fatal(err)
	}
	_ = pipeW.Close()
	out := <-got
	if n := bytes.Count(out, []byte{0xC3, 0x80}); n < 1 {
		t.Fatalf("rewritten first packet copies=%d want reopen after EOF", n)
	}
}

func TestControllerDifferentMediaWaitsForEOF(t *testing.T) {
	dir := t.TempDir()
	_ = pacedVideoFile(t, dir, "19", 8)
	second := uniqueVideoPacket()
	if err := os.WriteFile(filepath.Join(dir, "20"), second, 0o600); err != nil {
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
		MediaPath: func(id int) string {
			return filepath.Join(dir, strconv.Itoa(id))
		},
		StreamURL: func(screenID int) string { return "http://192.168.33.1:8091/" },
		Pace:      "realtime",
		ChunkSize: 188,
	}
	ctx := context.Background()
	req := StartReq{ScreenID: 7, Serial: "192.168.33.182:5555", Port: 8091, MediaID: 19, Duration: 80 * time.Millisecond, CoverKey: "7:19:slot-a"}
	if err := c.Start(ctx, req); err != nil {
		t.Fatal(err)
	}
	time.Sleep(90 * time.Millisecond)
	if err := c.Start(ctx, StartReq{ScreenID: 7, Serial: req.Serial, Port: 8091, MediaID: 20, Duration: time.Second, CoverKey: "7:20:slot-b"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if err := c.Stop(ctx, req.Serial, req.ScreenID); err != nil {
		t.Fatal(err)
	}
	_ = pipeW.Close()
	out := <-got
	lastFirst := []byte{0xC3, 0x07}
	secondMark := []byte{0xB2, 0x20}
	if bytes.Count(out, lastFirst) < 1 {
		t.Fatal("first file was cut before EOF")
	}
	if bytes.Count(out, secondMark) < 1 {
		t.Fatal("second file did not start after EOF")
	}
	firstEnd := bytes.Index(out, lastFirst)
	secondAt := bytes.Index(out, secondMark)
	if firstEnd < 0 || secondAt < 0 || secondAt < firstEnd {
		t.Fatalf("switch order firstEnd=%d secondAt=%d", firstEnd, secondAt)
	}
}

func TestControllerIdleAfterLongClipKeepsKeyframe(t *testing.T) {
	dir := t.TempDir()
	const packets = 120
	payload := pacedVideoFile(t, dir, "19", packets)
	media := filepath.Join(dir, "19")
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
		ChunkSize:  18800,
	}
	ctx := context.Background()
	req := StartReq{ScreenID: 7, Serial: "192.168.33.182:5555", Port: 8091, MediaID: 19, Duration: time.Second}
	if err := c.Start(ctx, req); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	if err := c.Stop(ctx, req.Serial, req.ScreenID); err != nil {
		t.Fatal(err)
	}
	_ = pipeW.Close()
	out := <-got
	fileEnd := joinNullPackets*mpegts.PacketSize + len(payload)
	if len(out) <= fileEnd {
		t.Fatalf("output len=%d want idle bytes after %d-packet clip", len(out), packets)
	}
	idle := out[fileEnd:]
	var hdr mpegts.HeaderCache
	info := hdr.Analyze(idle)
	if info.KeyStart < 0 {
		t.Fatal("post-EOF idle bytes missing keyframe")
	}
}

func TestControllerIdleAfterEOFKeepsVideoPackets(t *testing.T) {
	dir := t.TempDir()
	_ = pacedVideoFile(t, dir, "19", 4)
	media := filepath.Join(dir, "19")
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
	req := StartReq{ScreenID: 7, Serial: "192.168.33.182:5555", Port: 8091, MediaID: 19, Duration: time.Second}
	if err := c.Start(ctx, req); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	if err := c.Stop(ctx, req.Serial, req.ScreenID); err != nil {
		t.Fatal(err)
	}
	_ = pipeW.Close()
	out := <-got
	video := 0
	for i := 0; i+188 <= len(out); i += 188 {
		if mpegts.PID(out[i:i+188]) != 0x1FFF {
			video++
		}
	}
	if video < 5 {
		t.Fatalf("video packets=%d want idle GOP repeat after EOF", video)
	}
}

func TestControllerLastViewerStopCancelsFeed(t *testing.T) {
	dir := t.TempDir()
	_ = pacedVideoFile(t, dir, "19", 12)
	media := filepath.Join(dir, "19")
	r, pipeW, _ := os.Pipe()
	go io.Copy(io.Discard, r)
	tv := &memTV{}
	c := &Controller{
		OpenWriter: func(port int) (io.WriteCloser, error) { return pipeW, nil },
		NewTV:      func(serial string) TV { return tv },
		MediaPath:  func(id int) string { return media },
		StreamURL:  func(screenID int) string { return "http://192.168.33.1:8091/" },
		Pace:       "realtime",
		ChunkSize:  188,
	}
	ctx := context.Background()
	req := StartReq{ScreenID: 7, Serial: "192.168.33.182:5555", Port: 8091, MediaID: 19, Duration: time.Second}
	if err := c.Start(ctx, req); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := c.Stop(ctx, req.Serial, req.ScreenID); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 400*time.Millisecond {
		t.Fatalf("stop waited for EOF: %s", time.Since(start))
	}
}

func bytesRepeatTS(n int) []byte {
	pkt := make([]byte, 188)
	pkt[0] = 0x47
	return bytes.Repeat(pkt, n)
}

func uniqueVideoPacket() []byte {
	pkt := make([]byte, 188)
	pkt[0] = 0x47
	pkt[1] = 0x41
	pkt[2] = 0x00
	pkt[3] = 0x10
	pkt[4] = 0x51
	pkt[5] = 0xA5
	pkt[20] = 0xB2
	pkt[21] = 0x20
	return pkt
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

func TestControllerCancelDuringFeedWaitDoesNotReplaceFeed(t *testing.T) {
	dir := t.TempDir()
	media19 := filepath.Join(dir, "19")
	media20 := filepath.Join(dir, "20")
	clip := bytes.Repeat([]byte{0x47, 0x00}, 188*40)
	if err := os.WriteFile(media19, clip, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(media20, clip, 0o600); err != nil {
		t.Fatal(err)
	}
	r, pipeW, _ := os.Pipe()
	go io.Copy(io.Discard, r)
	tv := &memTV{}
	c := &Controller{
		OpenWriter: func(port int) (io.WriteCloser, error) { return pipeW, nil },
		NewTV:      func(serial string) TV { return tv },
		MediaPath: func(id int) string {
			if id == 20 {
				return media20
			}
			return media19
		},
		StreamURL: func(screenID int) string { return "http://192.168.33.1:8091/" },
		Pace:      "realtime",
		ChunkSize: 188,
	}
	ctx := context.Background()
	first := StartReq{ScreenID: 7, Serial: "192.168.33.182:5555", Port: 8091, MediaID: 19, Duration: 2 * time.Second, CoverKey: "7:19:a"}
	if err := c.Start(ctx, first); err != nil {
		t.Fatal(err)
	}

	startCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- c.Start(startCtx, StartReq{ScreenID: 7, Serial: first.Serial, Port: 8091, MediaID: 20, Duration: 2 * time.Second, CoverKey: "7:20:b"})
	}()
	time.Sleep(80 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled Start returned nil")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled Start did not return")
	}
	c.mu.Lock()
	ch := c.channels[first.Port]
	mediaID := 0
	if ch != nil {
		mediaID = ch.mediaID
	}
	c.mu.Unlock()
	if mediaID != 19 {
		t.Fatalf("cancelled Start replaced feed media=%d", mediaID)
	}
	if err := c.Stop(ctx, first.Serial, first.ScreenID); err != nil {
		t.Fatal(err)
	}
}
