package tv

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

const (
	activityWait = 5 * time.Second
	activityPoll = 200 * time.Millisecond
)

// EnsureActivity reports whether it had to launch MainActivity.
// A non-empty status URL means the activity is already bound to the agent.
// An empty URL, or an agent that does not answer, is launched over adb and
// polled until the activity publishes a URL.
func EnsureActivity(ctx context.Context, agent *Agent, dev *Device, streamURL string, bufferMs int) (bool, error) {
	return ensureActivity(ctx, agent, dev, streamURL, bufferMs, activityWait, activityPoll)
}

func ensureActivity(ctx context.Context, agent *Agent, dev *Device, streamURL string, bufferMs int, wait, poll time.Duration) (bool, error) {
	if up, err := activityUp(ctx, agent); err == nil && up {
		return false, nil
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
	st, err := agent.Status(ctx)
	if err != nil {
		return false, err
	}
	return st.URL != "", nil
}

// ScreenPlayer starts the Voxel activity over adb when the :8989 agent has
// no activity, then tells that activity to play the channel URL.
type ScreenPlayer struct {
	Agent *Agent
	Dev   *Device
	Log   *slog.Logger
}

func (p ScreenPlayer) StartStream(ctx context.Context, streamURL string, bufferMs int) error {
	return p.open(ctx, streamURL, bufferMs)
}

func (p ScreenPlayer) Stop(ctx context.Context) error {
	return p.Agent.Stop(ctx)
}

// Recover puts a not-playing screen back on the channel URL.
// An activity that is already up is switched with start_stream.
// A missing activity is launched over adb first.
func (p ScreenPlayer) Recover(ctx context.Context, streamURL string, bufferMs int) error {
	if streamURL == "" {
		up, err := activityUp(ctx, p.Agent)
		if err == nil && up {
			return p.Agent.RestartStream(ctx)
		}
		return fmt.Errorf("no stream url")
	}
	return p.open(ctx, streamURL, bufferMs)
}

func (p ScreenPlayer) open(ctx context.Context, streamURL string, bufferMs int) error {
	if p.Dev != nil && p.Dev.Orientation != "" {
		if err := p.Dev.SetDisplayOrientation(ctx, p.Dev.Orientation); err != nil && p.Log != nil {
			p.Log.Error("display orientation", "serial", p.Dev.Serial, "orientation", p.Dev.Orientation, "err", err.Error())
		}
	}
	launched, err := EnsureActivity(ctx, p.Agent, p.Dev, streamURL, bufferMs)
	if err != nil {
		return err
	}
	if launched && p.Log != nil {
		p.Log.Info("player activity", "url", streamURL)
	}
	return p.Agent.StartStream(ctx, streamURL, bufferMs)
}
