// Package stream provides an in-process live MPEG-TS HTTP server.
// Clients join on a keyframe; a slow client is closed instead of dropping
// packets in the middle of a GOP.
package stream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"mediateca-station/internal/mpegts"
)

const (
	readBufSize     = 188 * 100
	fifoOpenTimeout = 5 * time.Second
	defaultBuffer   = 1500 * time.Millisecond
	maxSendBuf      = 256 * 1024
)

// Port is one live HTTP MPEG-TS listener bound to bind:port, fed from a FIFO.
type Port struct {
	bind   string
	port   int
	fifo   string
	buffer time.Duration

	mu       sync.Mutex
	clients  map[uint64]*client
	nextID   uint64
	ln       net.Listener
	server   *http.Server
	fifoFile *os.File
	cancel   context.CancelFunc
	done     chan struct{}
	running  atomic.Bool
	hdr      mpegts.HeaderCache
}

type queuedChunk struct {
	data []byte
	at   time.Time
}

type client struct {
	id      uint64
	mu      sync.Mutex
	cond    *sync.Cond
	q       []queuedChunk
	done    bool
	waiting bool
}

// Start listens on bind:port, opens fifoPath for reading, and fans out bytes
// to HTTP GET clients as video/mp2t. buffer is the per-client queue lag limit.
func Start(ctx context.Context, bind string, port int, fifoPath string, buffer time.Duration) (*Port, error) {
	if bind == "" {
		return nil, fmt.Errorf("stream: bind is required")
	}
	if port <= 0 {
		return nil, fmt.Errorf("stream: invalid port %d", port)
	}
	if buffer <= 0 {
		buffer = defaultBuffer
	}
	if err := ensureFifo(fifoPath); err != nil {
		return nil, err
	}

	addr := net.JoinHostPort(bind, fmt.Sprintf("%d", port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("stream listen %s: %w", addr, err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	p := &Port{
		bind:    bind,
		port:    port,
		fifo:    fifoPath,
		buffer:  buffer,
		clients: map[uint64]*client{},
		ln:      ln,
		cancel:  cancel,
		done:    make(chan struct{}),
	}
	p.running.Store(true)

	mux := http.NewServeMux()
	mux.HandleFunc("/", p.handle)
	p.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ConnState: func(c net.Conn, state http.ConnState) {
			if state != http.StateNew {
				return
			}
			if tc, ok := c.(*net.TCPConn); ok {
				_ = tc.SetWriteBuffer(maxSendBuf)
			}
		},
	}

	fifoFile, err := openFifoReader(fifoPath, fifoOpenTimeout)
	if err != nil {
		cancel()
		_ = ln.Close()
		p.running.Store(false)
		return nil, fmt.Errorf("stream open fifo %s: %w", fifoPath, err)
	}
	p.fifoFile = fifoFile

	go func() {
		err := p.server.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			cancel()
		}
	}()
	go p.readLoop(runCtx)

	return p, nil
}

func (p *Port) Running() bool {
	return p != nil && p.running.Load()
}

func (p *Port) ClientCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.clients)
}

func (p *Port) Stop() error {
	if p == nil {
		return nil
	}
	if !p.running.Swap(false) {
		return nil
	}
	p.cancel()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = p.server.Shutdown(ctx)
	if p.fifoFile != nil {
		_ = p.fifoFile.Close()
	}
	<-p.done
	p.mu.Lock()
	for id, c := range p.clients {
		c.close()
		delete(p.clients, id)
	}
	p.mu.Unlock()
	return nil
}

func (p *Port) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "video/mp2t")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	flusher.Flush()

	c := p.addClient()
	defer p.removeClient(c.id)
	rc := http.NewResponseController(w)

	for {
		select {
		case <-r.Context().Done():
			return
		default:
		}
		chunk, ok := c.next()
		if !ok {
			return
		}
		_ = rc.SetWriteDeadline(time.Now().Add(p.buffer))
		if _, err := w.Write(chunk); err != nil {
			return
		}
		flusher.Flush()
	}
}

func (p *Port) addClient() *client {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nextID++
	c := &client{id: p.nextID, waiting: true}
	c.cond = sync.NewCond(&c.mu)
	p.clients[c.id] = c
	return c
}

func (p *Port) removeClient(id uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if c, ok := p.clients[id]; ok {
		c.close()
		delete(p.clients, id)
	}
}

func (c *client) next() ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(c.q) == 0 && !c.done {
		c.cond.Wait()
	}
	if c.done {
		return nil, false
	}
	ch := c.q[0]
	c.q = c.q[1:]
	if len(c.q) == 0 {
		c.q = nil
	}
	return ch.data, true
}

func (c *client) close() {
	c.mu.Lock()
	c.done = true
	c.q = nil
	c.cond.Broadcast()
	c.mu.Unlock()
}

func (p *Port) readLoop(ctx context.Context) {
	defer close(p.done)
	buf := make([]byte, readBufSize)
	pending := make([]byte, 0, readBufSize+mpegts.PacketSize)
	for {
		if ctx.Err() != nil {
			return
		}
		n, err := p.fifoFile.Read(buf)
		if n > 0 {
			pending = append(pending, buf[:n]...)
			k := (len(pending) / mpegts.PacketSize) * mpegts.PacketSize
			if k > 0 {
				chunk := make([]byte, k)
				copy(chunk, pending[:k])
				p.fanOut(chunk)
				pending = append(pending[:0], pending[k:]...)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, os.ErrClosed) || errors.Is(err, syscall.EBADF) {
				select {
				case <-ctx.Done():
					return
				case <-time.After(20 * time.Millisecond):
					continue
				}
			}
			if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) {
				select {
				case <-ctx.Done():
					return
				case <-time.After(5 * time.Millisecond):
					continue
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(50 * time.Millisecond):
				continue
			}
		}
	}
}

func (p *Port) fanOut(chunk []byte) {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	info := p.hdr.Analyze(chunk)
	for id, c := range p.clients {
		c.mu.Lock()
		if c.done {
			c.mu.Unlock()
			continue
		}
		if len(c.q) > 0 && now.Sub(c.q[0].at) > p.buffer {
			c.done = true
			c.q = nil
			c.cond.Broadcast()
			c.mu.Unlock()
			delete(p.clients, id)
			continue
		}
		var out []byte
		if c.waiting {
			if info.KeyStart < 0 {
				c.mu.Unlock()
				continue
			}
			c.waiting = false
			if len(info.Config) > 0 {
				c.q = append(c.q, queuedChunk{data: append([]byte{}, info.Config...), at: now})
			}
			out = append([]byte{}, chunk[info.KeyStart:]...)
		} else {
			out = chunk
		}
		c.q = append(c.q, queuedChunk{data: out, at: now})
		c.cond.Signal()
		c.mu.Unlock()
	}
}

func openFifoReader(path string, timeout time.Duration) (*os.File, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err == nil {
			return f, nil
		}
		lastErr = err
		if time.Now().After(deadline) {
			return nil, lastErr
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func ensureFifo(path string) error {
	if st, err := os.Stat(path); err == nil {
		if st.Mode()&os.ModeNamedPipe != 0 {
			f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
			if err == nil {
				_ = f.Close()
				return nil
			}
			if errors.Is(err, syscall.ENXIO) {
				return nil
			}
			if os.IsPermission(err) || errors.Is(err, syscall.EACCES) {
				if remErr := os.Remove(path); remErr != nil {
					return fmt.Errorf("fifo %s not writable: %w (remove: %v)", path, err, remErr)
				}
			} else {
				return err
			}
		} else if err := os.Remove(path); err != nil {
			return err
		}
	}
	return syscall.Mkfifo(path, 0o600)
}
