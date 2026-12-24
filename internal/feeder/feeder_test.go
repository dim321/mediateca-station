package feeder

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFeedFileRealtimeWritesAllBytes(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "clip.ts")
	payload := bytes.Repeat([]byte{0x47}, 18800*2)
	if err := os.WriteFile(src, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	done := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- b
	}()
	f := &Feeder{ChunkSize: 18800, Pace: PaceMax}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := f.FeedFile(ctx, src, w); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	got := <-done
	if !bytes.Equal(got, payload) {
		t.Fatalf("len got=%d want=%d", len(got), len(payload))
	}
}

func TestFeedDropsUnalignedTail(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "clip.ts")
	payload := append(bytes.Repeat([]byte{0x47}, 188*2), 0x01, 0x02, 0x03)
	if err := os.WriteFile(src, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	done := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- b
	}()
	f := &Feeder{ChunkSize: 18800, Pace: PaceMax}
	if err := f.FeedFile(context.Background(), src, w); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	got := <-done
	if len(got) != 188*2 {
		t.Fatalf("len=%d want %d", len(got), 188*2)
	}
}

func TestFeedTimelineContinuesPTSAndCC(t *testing.T) {
	dir := t.TempDir()
	writePES := func(name string, pts int64, cc byte) string {
		path := filepath.Join(dir, name)
		pkt := make([]byte, 188)
		pkt[0] = 0x47
		pkt[1] = 0x41
		pkt[2] = 0x00
		pkt[3] = 0x10 | (cc & 0x0f)
		p := pkt[4:]
		p[0], p[1], p[2], p[3] = 0, 0, 1, 0xe0
		p[6] = 0x80
		p[7] = 0x80
		p[8] = 5
		p[9] = 0x21 | byte((pts>>30)&7)<<1
		p[10] = byte(pts >> 22)
		p[11] = byte((pts>>15)&0x7f)<<1 | 1
		p[12] = byte(pts >> 7)
		p[13] = byte(pts&0x7f)<<1 | 1
		if err := os.WriteFile(path, pkt, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	readAll := func(path string, tl *Timeline) []byte {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan []byte, 1)
		go func() {
			b, _ := io.ReadAll(r)
			done <- b
		}()
		f := &Feeder{ChunkSize: 188, Pace: PaceMax}
		if err := f.FeedFileDuration(context.Background(), path, w, 0, tl); err != nil {
			t.Fatal(err)
		}
		_ = w.Close()
		got := <-done
		_ = r.Close()
		return got
	}
	tl := NewTimeline()
	first := readAll(writePES("a.ts", 1000, 3), tl)
	second := readAll(writePES("b.ts", 1000, 0), tl)
	if len(first) != 188 || len(second) != 188 {
		t.Fatalf("lens %d %d", len(first), len(second))
	}
	readPTS := func(pkt []byte) int64 {
		b := pkt[13:18]
		return (int64(b[0]>>1)&7)<<30 | int64(b[1])<<22 | int64(b[2]>>1)<<15 | int64(b[3])<<7 | int64(b[4]>>1)
	}
	if got := readPTS(first); got != 90000 {
		t.Fatalf("first PTS=%d want 90000", got)
	}
	if second[3]&0x0f != 4 {
		t.Fatalf("second CC=%d want 4", second[3]&0x0f)
	}
}

func TestFeedRealtimeDoesNotFinishInstantly(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "clip.ts")
	var payload []byte
	for i := 0; i < 4; i++ {
		pkt := make([]byte, 188)
		pkt[0] = 0x47
		pkt[1] = 0x41
		pkt[3] = 0x10 | byte(i)
		p := pkt[4:]
		p[0], p[1], p[2], p[3] = 0, 0, 1, 0xe0
		p[6] = 0x80
		p[7] = 0x80
		p[8] = 5
		pts := int64(90000 + i*45000)
		p[9] = 0x21 | byte((pts>>30)&7)<<1
		p[10] = byte(pts >> 22)
		p[11] = byte((pts>>15)&0x7f)<<1 | 1
		p[12] = byte(pts >> 7)
		p[13] = byte(pts&0x7f)<<1 | 1
		payload = append(payload, pkt...)
	}
	if err := os.WriteFile(src, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	go io.Copy(io.Discard, r)
	f := &Feeder{ChunkSize: 188, Pace: PaceRealtime}
	start := time.Now()
	if err := f.FeedFileDuration(context.Background(), src, w, time.Second, NewTimeline()); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	_ = r.Close()
	if time.Since(start) < 200*time.Millisecond {
		t.Fatalf("realtime pace finished too fast: %s", time.Since(start))
	}
}

func writePESFile(t *testing.T, dir, name string, pts []int64) string {
	t.Helper()
	path := filepath.Join(dir, name)
	var payload []byte
	for i, v := range pts {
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
		p[9] = 0x21 | byte((v>>30)&7)<<1
		p[10] = byte(v >> 22)
		p[11] = byte((v>>15)&0x7f)<<1 | 1
		p[12] = byte(v >> 7)
		p[13] = byte(v&0x7f)<<1 | 1
		payload = append(payload, pkt...)
	}
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func feedCapture(t *testing.T, path string, duration time.Duration, tl *Timeline, pace PaceMode) []byte {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- b
	}()
	f := &Feeder{ChunkSize: 188, Pace: pace}
	if err := f.FeedFileDuration(context.Background(), path, w, duration, tl); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	got := <-done
	_ = r.Close()
	return got
}

func packetPTS(pkt []byte) int64 {
	b := pkt[13:18]
	return (int64(b[0]>>1)&7)<<30 | int64(b[1])<<22 | int64(b[2]>>1)<<15 | int64(b[3])<<7 | int64(b[4]>>1)
}

func TestFeedNextPTSFollowsWrittenFileNotSlot(t *testing.T) {
	dir := t.TempDir()
	path := writePESFile(t, dir, "long.ts", []int64{1000, 46000, 91000})
	tl := NewTimeline()
	got := feedCapture(t, path, 5*time.Second, tl, PaceMax)
	if len(got) != 188*3 {
		t.Fatalf("len=%d want %d", len(got), 188*3)
	}
	last := packetPTS(got[188*2 : 188*3])
	want := last + 3600
	if tl.NextPTS != want {
		t.Fatalf("NextPTS=%d want last written PTS+3600=%d (slot would be %d)", tl.NextPTS, want, 90000+5*90000)
	}
}

func TestFeedSecondFileContinuesFromWrittenEnd(t *testing.T) {
	dir := t.TempDir()
	first := writePESFile(t, dir, "a.ts", []int64{1000, 46000})
	second := writePESFile(t, dir, "b.ts", []int64{1000, 46000})
	tl := NewTimeline()
	out1 := feedCapture(t, first, 50*time.Millisecond, tl, PaceMax)
	out2 := feedCapture(t, second, 50*time.Millisecond, tl, PaceMax)
	last1 := packetPTS(out1[188 : 188*2])
	first2 := packetPTS(out2[:188])
	if first2 != last1+3600 {
		t.Fatalf("second first PTS=%d want %d", first2, last1+3600)
	}
}

func TestFeedRealtimeLongerFileDoesNotSleepSlotError(t *testing.T) {
	dir := t.TempDir()
	path := writePESFile(t, dir, "span.ts", []int64{90000, 135000, 180000})
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	go io.Copy(io.Discard, r)
	f := &Feeder{ChunkSize: 188, Pace: PaceRealtime}
	start := time.Now()
	if err := f.FeedFileDuration(context.Background(), path, w, 200*time.Millisecond, NewTimeline()); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	_ = w.Close()
	_ = r.Close()
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("realtime feed slept past file span: %s", elapsed)
	}
	if elapsed < 400*time.Millisecond {
		t.Fatalf("realtime feed finished too fast: %s", elapsed)
	}
}

func TestWriteNullPackets(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	buf := make([]byte, 188*100)
	done := make(chan int, 1)
	go func() {
		n, _ := io.ReadFull(r, buf)
		done <- n
	}()
	f := &Feeder{ChunkSize: 18800}
	if err := f.WriteNullPackets(w, 100); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	n := <-done
	if n != 188*100 {
		t.Fatalf("n=%d", n)
	}
	if buf[0] != 0x47 || buf[1] != 0x1f || buf[2] != 0xff {
		t.Fatalf("not a null packet header: %x %x %x", buf[0], buf[1], buf[2])
	}
}
