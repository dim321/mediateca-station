package tv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	TargetVersion   = "1.1.11"
	DefaultBufferMs = 1500
	playWait        = 5 * time.Second
	playPoll        = 200 * time.Millisecond
)

type Health struct {
	App     string `json:"app"`
	Version string `json:"version"`
	OK      bool   `json:"ok"`
}

type Status struct {
	Playing     bool   `json:"playing"`
	URL         string `json:"url"`
	BufferMs    int    `json:"buffer_ms"`
	Orientation int    `json:"orientation"`
	Volume      int    `json:"volume"`
}

type Agent struct {
	BaseURL string // e.g. http://192.168.33.182:8989
	HTTP    *http.Client
}

func NewAgent(tvHost string) *Agent {
	host := tvHost
	if i := strings.IndexByte(tvHost, ':'); i >= 0 {
		// adb_serial is host:5555 — agent is host:8989
		host = tvHost[:i]
	}
	return &Agent{
		BaseURL: fmt.Sprintf("http://%s:8989", host),
		HTTP:    newHTTPClient(),
	}
}

func newHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
		},
	}
}

func (a *Agent) client() *http.Client {
	if a.HTTP != nil {
		return a.HTTP
	}
	return newHTTPClient()
}

func (a *Agent) Health(ctx context.Context) (Health, error) {
	var h Health
	err := a.json(ctx, http.MethodGet, "/api/health", nil, &h)
	return h, err
}

func (a *Agent) Status(ctx context.Context) (Status, error) {
	var st Status
	err := a.json(ctx, http.MethodGet, "/api/status", nil, &st)
	return st, err
}

// StartStream asks the player to open streamURL. orientation == nil leaves the
// current player orientation unchanged.
func (a *Agent) StartStream(ctx context.Context, streamURL string, bufferMs int, orientation *int) error {
	q := url.Values{}
	q.Set("url", streamURL)
	q.Set("buffer_ms", strconv.Itoa(bufferMs))
	if orientation != nil {
		if *orientation < 0 || *orientation > 3 {
			return fmt.Errorf("orientation must be 0,1,2,3")
		}
		q.Set("orientation", strconv.Itoa(*orientation))
	}
	return a.json(ctx, http.MethodPost, "/api/start_stream?"+q.Encode(), nil, nil)
}

func (a *Agent) RestartStream(ctx context.Context) error {
	return a.json(ctx, http.MethodPost, "/api/restart_stream", nil, nil)
}

func (a *Agent) Stop(ctx context.Context) error {
	return a.json(ctx, http.MethodPost, "/api/stop", nil, nil)
}

func (a *Agent) RestartApp(ctx context.Context) error {
	err := a.json(ctx, http.MethodPost, "/api/restart", nil, nil)
	if err != nil && restartInterrupted(err) {
		return nil
	}
	return err
}

func (a *Agent) SetOrientation(ctx context.Context, code int) error {
	if code < 0 || code > 3 {
		return fmt.Errorf("orientation must be 0,1,2,3")
	}
	q := url.Values{}
	q.Set("orientation", strconv.Itoa(code))
	return a.json(ctx, http.MethodPost, "/api/set_orientation?"+q.Encode(), nil, nil)
}

func (a *Agent) GetOrientation(ctx context.Context) (int, error) {
	var out struct {
		Orientation int `json:"orientation"`
	}
	err := a.json(ctx, http.MethodGet, "/api/get_orientation", nil, &out)
	return out.Orientation, err
}

func (a *Agent) SetVolume(ctx context.Context, volume int) error {
	if volume < 0 || volume > 100 {
		return fmt.Errorf("volume must be 0..100")
	}
	q := url.Values{}
	q.Set("volume", strconv.Itoa(volume))
	return a.json(ctx, http.MethodPost, "/api/set_volume?"+q.Encode(), nil, nil)
}

func (a *Agent) GetVolume(ctx context.Context) (int, error) {
	var out struct {
		Volume int `json:"volume"`
	}
	err := a.json(ctx, http.MethodGet, "/api/get_volume", nil, &out)
	return out.Volume, err
}

func (a *Agent) WaitPlaying(ctx context.Context) error {
	return waitPlaying(ctx, a, playWait, playPoll)
}

func waitPlaying(ctx context.Context, agent *Agent, wait, poll time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		st, err := agent.Status(ctx)
		if err == nil && st.Playing {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("player did not start")
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func restartInterrupted(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection reset") || strings.Contains(msg, "eof")
}

func (a *Agent) json(ctx context.Context, method, path string, body any, out any) error {
	var rdr *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(a.BaseURL, "/")+path, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("Connection", "close")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	if resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(bodyBytes))
		if msg == "" {
			return fmt.Errorf("tv agent %s: %s", path, resp.Status)
		}
		return fmt.Errorf("tv agent %s: %s: %s", path, resp.Status, msg)
	}
	if out != nil {
		return json.Unmarshal(bodyBytes, out)
	}
	return nil
}
