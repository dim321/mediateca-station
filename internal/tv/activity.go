package tv

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

const (
	activityWait = 5 * time.Second
	activityPoll = 200 * time.Millisecond
)

// VoxelOrientationCode maps Hub orientation to the player code 0..3.
func VoxelOrientationCode(hub string) (int, bool) {
	switch strings.ToLower(strings.TrimSpace(hub)) {
	case "", "landscape":
		return 0, true
	case "portrait":
		return 1, true
	default:
		return 0, false
	}
}

// EnsureActivity reports whether it had to launch MainActivity.
// A live /api/health means start_stream can raise the activity itself.
// ADB launch is the fallback when the player agent does not answer.
// If health stays up but playing never becomes true, ScreenPlayer raises
// MainActivity through ADB after the start wait.
func EnsureActivity(ctx context.Context, agent *Agent, dev *Device, streamURL string, bufferMs int) (bool, error) {
	return ensureActivity(ctx, agent, dev, streamURL, bufferMs, activityWait, activityPoll)
}

func ensureActivity(ctx context.Context, agent *Agent, dev *Device, streamURL string, bufferMs int, wait, poll time.Duration) (bool, error) {
	if up, err := activityUp(ctx, agent); err == nil && up {
		return false, nil
	}
	if dev == nil {
		return false, fmt.Errorf("player agent is down")
	}
	if err := dev.LaunchPlayback(ctx, streamURL, bufferMs); err != nil {
		return false, err
	}
	deadline := time.Now().Add(wait)
	for {
		if up, err := activityUp(ctx, agent); err == nil && up {
			return true, nil
		}
		if !time.Now().Before(deadline) {
			return true, fmt.Errorf("player activity did not start")
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return true, ctx.Err()
		case <-timer.C:
		}
	}
}

func activityUp(ctx context.Context, agent *Agent) (bool, error) {
	h, err := agent.Health(ctx)
	if err != nil {
		return false, err
	}
	return h.OK, nil
}

// ScreenPlayer starts playback through the Voxel HTTP API. ADB launch is used
// when :8989 does not answer, and again when start_stream returns ok but the
// player never reaches playing=true.
type ScreenPlayer struct {
	Agent *Agent
	Dev   *Device
	Log   *slog.Logger
}

func (p ScreenPlayer) StartStream(ctx context.Context, streamURL string, bufferMs int) error {
	return p.open(ctx, streamURL, bufferMs, p.orientationPtr())
}

func (p ScreenPlayer) Stop(ctx context.Context) error {
	return p.Agent.Stop(ctx)
}

// Recover puts a not-playing screen back on the channel URL.
func (p ScreenPlayer) Recover(ctx context.Context, streamURL string, bufferMs int) error {
	if p.Agent == nil {
		return fmt.Errorf("no player agent")
	}
	if _, err := p.Agent.Health(ctx); err != nil {
		if streamURL == "" {
			return err
		}
		return p.open(ctx, streamURL, bufferMs, p.orientationPtr())
	}
	st, err := p.Agent.Status(ctx)
	if err != nil {
		if streamURL == "" {
			return err
		}
		return p.open(ctx, streamURL, bufferMs, p.orientationPtr())
	}
	if streamURL == "" {
		if st.URL != "" {
			return p.restartThenApp(ctx)
		}
		return fmt.Errorf("no stream url")
	}
	if st.URL == "" {
		return p.open(ctx, streamURL, bufferMs, p.orientationPtr())
	}
	if st.Playing {
		return nil
	}
	return p.restartThenApp(ctx)
}

func (p ScreenPlayer) restartThenApp(ctx context.Context) error {
	if err := p.Agent.RestartStream(ctx); err != nil {
		return p.Agent.RestartApp(ctx)
	}
	if err := waitPlaying(ctx, p.Agent, 2*time.Second, activityPoll); err != nil {
		return p.Agent.RestartApp(ctx)
	}
	return nil
}

func (p ScreenPlayer) orientationPtr() *int {
	if p.Dev == nil || p.Dev.Orientation == "" {
		return nil
	}
	code, ok := VoxelOrientationCode(p.Dev.Orientation)
	if !ok {
		return nil
	}
	return &code
}

func (p ScreenPlayer) open(ctx context.Context, streamURL string, bufferMs int, orientation *int) error {
	p.applyOrientation(ctx, orientation)
	launched, err := EnsureActivity(ctx, p.Agent, p.Dev, streamURL, bufferMs)
	if err != nil {
		return err
	}
	if launched && p.Log != nil {
		p.Log.Info("player activity", "url", streamURL)
	}
	if err := p.Agent.StartStream(ctx, streamURL, bufferMs, orientation); err != nil {
		return err
	}
	return p.waitPlayingOrRaise(ctx, streamURL, bufferMs)
}

// waitPlayingOrRaise waits for playing=true. Some boxes keep :8989 alive while
// MainActivity stays in the background: start_stream then returns ok and never
// opens the channel URL. ADB LaunchPlayback raises the activity in that case.
func (p ScreenPlayer) waitPlayingOrRaise(ctx context.Context, streamURL string, bufferMs int) error {
	err := p.Agent.WaitPlaying(ctx)
	if err == nil || p.Dev == nil || ctx.Err() != nil {
		return err
	}
	if launchErr := p.Dev.LaunchPlayback(ctx, streamURL, bufferMs); launchErr != nil {
		return err
	}
	if p.Log != nil {
		p.Log.Info("player activity", "url", streamURL)
	}
	return p.Agent.WaitPlaying(ctx)
}

func (p ScreenPlayer) applyOrientation(ctx context.Context, orientation *int) {
	if orientation == nil || p.Agent == nil {
		return
	}
	if err := p.Agent.SetOrientation(ctx, *orientation); err == nil {
		return
	}
	if p.Dev != nil && p.Dev.Orientation != "" {
		if err := p.Dev.SetDisplayOrientation(ctx, p.Dev.Orientation); err != nil && p.Log != nil {
			p.Log.Error("display orientation", "serial", p.Dev.Serial, "orientation", p.Dev.Orientation, "err", err.Error())
		}
	}
}
