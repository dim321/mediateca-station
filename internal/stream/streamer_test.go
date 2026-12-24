package stream

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"mediateca-station/internal/mpegts"
)

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func keyChunk() []byte {
	pat := make([]byte, mpegts.PacketSize)
	pat[0], pat[1], pat[2], pat[3] = 0x47, 0x40, 0x00, 0x10
	pmt := make([]byte, mpegts.PacketSize)
	pmt[0], pmt[1], pmt[2], pmt[3] = 0x47, 0x40, 0x10, 0x10
	pmt[4], pmt[5] = 0x00, 0x02
	pes := make([]byte, mpegts.PacketSize)
	pes[0], pes[1], pes[2], pes[3] = 0x47, 0x41, 0x00, 0x10
	p := pes[4:]
	p[0], p[1], p[2], p[3] = 0, 0, 1, 0xe0
	p[9], p[10], p[11], p[12] = 0, 0, 1, 0x65
	return append(append(append([]byte{}, pat...), pmt...), pes...)
}

func waitClients(t *testing.T, p *Port, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for p.ClientCount() < n && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if p.ClientCount() < n {
		t.Fatalf("clients=%d want %d", p.ClientCount(), n)
	}
}

func TestPortServesFIFOBytes(t *testing.T) {
	dir := t.TempDir()
	port := freePort(t)
	fifo := filepath.Join(dir, "stream.ts")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	p, err := Start(ctx, "127.0.0.1", port, fifo, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Stop() }()

	payload := keyChunk()
	url := "http://127.0.0.1:" + strconv.Itoa(port) + "/"
	got := make(chan []byte, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := http.Get(url)
		if resp != nil {
			defer resp.Body.Close()
		}
		if err != nil {
			errCh <- err
			return
		}
		if ct := resp.Header.Get("Content-Type"); ct != "video/mp2t" {
			errCh <- fmt.Errorf("content-type=%s", ct)
			return
		}
		buf := make([]byte, len(payload)+2*mpegts.PacketSize)
		n, err := io.ReadFull(resp.Body, buf[:len(payload)])
		if err != nil {
			errCh <- err
			return
		}
		got <- buf[:n]
	}()

	waitClients(t, p, 1)

	w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(payload); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()

	select {
	case err := <-errCh:
		t.Fatal(err)
	case buf := <-got:
		if len(buf) < mpegts.PacketSize {
			t.Fatalf("short body %d", len(buf))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for stream body")
	}
}

func TestPortNullOnlyIdleGivesNoBodyBytes(t *testing.T) {
	dir := t.TempDir()
	port := freePort(t)
	fifo := filepath.Join(dir, "stream.ts")
	p, err := Start(context.Background(), "127.0.0.1", port, fifo, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Stop() }()

	w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	nullPkt := make([]byte, mpegts.PacketSize)
	nullPkt[0], nullPkt[1], nullPkt[2], nullPkt[3] = 0x47, 0x1f, 0xff, 0x10
	for i := 0; i < 20; i++ {
		if _, err := w.Write(nullPkt); err != nil {
			t.Fatal(err)
		}
	}

	url := "http://127.0.0.1:" + strconv.Itoa(port) + "/"
	got := make(chan int, 1)
	go func() {
		resp, err := http.Get(url)
		if resp != nil {
			defer resp.Body.Close()
		}
		if err != nil {
			got <- -1
			return
		}
		buf := make([]byte, mpegts.PacketSize)
		n, _ := resp.Body.Read(buf)
		got <- n
	}()
	waitClients(t, p, 1)
	for i := 0; i < 20; i++ {
		if _, err := w.Write(nullPkt); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case n := <-got:
		t.Fatalf("client received %d bytes on null-only idle", n)
	case <-time.After(400 * time.Millisecond):
	}
	_ = w.Close()
}

func TestPortIdleGOPRepeatDeliversBody(t *testing.T) {
	dir := t.TempDir()
	port := freePort(t)
	fifo := filepath.Join(dir, "stream.ts")
	p, err := Start(context.Background(), "127.0.0.1", port, fifo, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Stop() }()

	w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	gop := keyChunk()
	if _, err := w.Write(gop); err != nil {
		t.Fatal(err)
	}

	url := "http://127.0.0.1:" + strconv.Itoa(port) + "/"
	got := make(chan []byte, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := http.Get(url)
		if resp != nil {
			defer resp.Body.Close()
		}
		if err != nil {
			errCh <- err
			return
		}
		buf := make([]byte, mpegts.PacketSize)
		n, err := io.ReadFull(resp.Body, buf)
		if err != nil {
			errCh <- err
			return
		}
		got <- buf[:n]
	}()
	waitClients(t, p, 1)
	deadline := time.Now().Add(800 * time.Millisecond)
	for time.Now().Before(deadline) {
		if _, err := w.Write(gop); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-errCh:
			t.Fatal(err)
		case buf := <-got:
			if len(buf) < mpegts.PacketSize {
				t.Fatalf("short body %d", len(buf))
			}
			_ = w.Close()
			return
		case <-time.After(40 * time.Millisecond):
		}
	}
	_ = w.Close()
	t.Fatal("idle GOP repeat produced no body bytes")
}

func TestPortWaitsForKeyframe(t *testing.T) {
	dir := t.TempDir()
	port := freePort(t)
	fifo := filepath.Join(dir, "stream.ts")
	p, err := Start(context.Background(), "127.0.0.1", port, fifo, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Stop() }()

	url := "http://127.0.0.1:" + strconv.Itoa(port) + "/"
	got := make(chan int, 1)
	go func() {
		resp, err := http.Get(url)
		if resp != nil {
			defer resp.Body.Close()
		}
		if err != nil {
			got <- -1
			return
		}
		buf := make([]byte, mpegts.PacketSize)
		n, _ := resp.Body.Read(buf)
		got <- n
	}()
	waitClients(t, p, 1)

	w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	noise := make([]byte, mpegts.PacketSize)
	noise[0] = 0x47
	noise[1] = 0x01
	if _, err := w.Write(noise); err != nil {
		t.Fatal(err)
	}
	select {
	case n := <-got:
		t.Fatalf("client received %d bytes before keyframe", n)
	case <-time.After(150 * time.Millisecond):
	}
	if _, err := w.Write(keyChunk()); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	select {
	case n := <-got:
		if n <= 0 {
			t.Fatalf("n=%d", n)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timeout after keyframe")
	}
}

func TestPortClosesSlowClientAndKeepsFast(t *testing.T) {
	dir := t.TempDir()
	port := freePort(t)
	fifo := filepath.Join(dir, "stream.ts")
	p, err := Start(context.Background(), "127.0.0.1", port, fifo, 200*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Stop() }()

	url := "http://127.0.0.1:" + strconv.Itoa(port) + "/"
	slowDone := make(chan struct{})
	go func() {
		defer close(slowDone)
		resp, err := http.Get(url)
		if resp != nil {
			defer resp.Body.Close()
		}
		if err != nil {
			return
		}
		time.Sleep(800 * time.Millisecond)
	}()

	fastGot := make(chan []byte, 1)
	go func() {
		resp, err := http.Get(url)
		if resp != nil {
			defer resp.Body.Close()
		}
		if err != nil {
			return
		}
		buf := make([]byte, mpegts.PacketSize)
		n, _ := io.ReadFull(resp.Body, buf)
		fastGot <- buf[:n]
	}()

	waitClients(t, p, 2)

	w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	chunk := keyChunk()
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if _, err := w.Write(chunk); err != nil {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	_ = w.Close()

	select {
	case buf := <-fastGot:
		if len(buf) != mpegts.PacketSize {
			t.Fatalf("fast client got %d bytes", len(buf))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("fast client blocked by slow peer")
	}

	<-slowDone
	if !p.Running() {
		t.Fatal("listener should stay alive")
	}
}

func TestPortStopClosesListener(t *testing.T) {
	dir := t.TempDir()
	port := freePort(t)
	fifo := filepath.Join(dir, "stream.ts")
	p, err := Start(context.Background(), "127.0.0.1", port, fifo, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Stop(); err != nil {
		t.Fatal(err)
	}
	if p.Running() {
		t.Fatal("expected not running")
	}
	_, err = net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), 200*time.Millisecond)
	if err == nil {
		t.Fatal("listener still accepting")
	}
}

func TestEnsureIdempotentFifo(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.ts")
	if err := ensureFifo(path); err != nil {
		t.Fatal(err)
	}
	if err := ensureFifo(path); err != nil {
		t.Fatal(err)
	}
}
