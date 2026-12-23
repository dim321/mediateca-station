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
