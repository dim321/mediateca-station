package tv

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const (
	recordRemotePath = "/sdcard/.mediateca_screenrecord.mp4"
	VoxelPackage     = "com.voxel.mediastream"
	mainActivity     = VoxelPackage + "/.MainActivity"

	reconnectBackoff1 = 1 * time.Second
	reconnectBackoff2 = 2 * time.Second
	reconnectBackoff3 = 4 * time.Second
	wolSettle         = 5 * time.Second
)

type Runner interface {
	Run(ctx context.Context, argv ...string) error
	RunOut(ctx context.Context, argv ...string) ([]byte, error)
}

type ExecRunner struct{}

func (ExecRunner) Run(ctx context.Context, argv ...string) error {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("adb: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (ExecRunner) RunOut(ctx context.Context, argv ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	out, err := cmd.Output()
	if err != nil {
		if len(out) > 0 {
			return nil, fmt.Errorf("adb: %w: %s", err, strings.TrimSpace(string(out)))
		}
		return nil, fmt.Errorf("adb: %w", err)
	}
	return out, nil
}

func DefaultWOL(mac string) error {
	if err := exec.Command("wakeonlan", mac).Run(); err == nil {
		return nil
	}
	return exec.Command("etherwake", mac).Run()
}

type Device struct {
	Serial string
	MAC    string
	// Orientation is the Hub screen orientation ("landscape" | "portrait").
	// ScreenPlayer re-applies it on connect/playback so a rebooted TV recovers.
	Orientation string
	Runner      Runner
	WOL         func(mac string) error
	// Pause waits between reconnect/WOL attempts. Tests inject a no-op.
	Pause func(time.Duration)
	// Agent is the :8989 player client. Nil uses NewAgent(Serial).
	Agent *Agent
}

func (d *Device) runner() Runner {
	if d.Runner != nil {
		return d.Runner
	}
	return ExecRunner{}
}

func (d *Device) Connect(ctx context.Context) error {
	return d.runner().Run(ctx, "adb", "connect", d.Serial)
}

func (d *Device) Disconnect(ctx context.Context) error {
	return d.runner().Run(ctx, "adb", "disconnect", d.Serial)
}

func (d *Device) pause(dur time.Duration) {
	if d.Pause != nil {
		d.Pause(dur)
		return
	}
	time.Sleep(dur)
}

// adbUnavailable reports stale network-ADB states that need disconnect/reconnect
// (common on Xiaomi after KEYCODE_SLEEP).
func adbUnavailable(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "offline") || strings.Contains(s, "not found")
}

// ensureReady connects and requires adb get-state == "device".
// A successful connect with state offline/unauthorized is still an error.
func (d *Device) ensureReady(ctx context.Context) error {
	if err := d.Connect(ctx); err != nil {
		return err
	}
	out, err := d.runner().RunOut(ctx, "adb", "-s", d.Serial, "get-state")
	if err != nil {
		return err
	}
	state := strings.TrimSpace(string(out))
	if !strings.EqualFold(state, "device") {
		return fmt.Errorf("adb: device offline: get-state %s", state)
	}
	return nil
}

func (d *Device) reconnectOnce(ctx context.Context, wait time.Duration) error {
	_ = d.Disconnect(ctx)
	d.pause(wait)
	return d.ensureReady(ctx)
}

// reconnectWithBackoff tries disconnect→pause→connect up to three times (1s/2s/4s).
func (d *Device) reconnectWithBackoff(ctx context.Context) error {
	var last error
	for _, wait := range []time.Duration{reconnectBackoff1, reconnectBackoff2, reconnectBackoff3} {
		last = d.reconnectOnce(ctx, wait)
		if last == nil {
			return nil
		}
	}
	return last
}

func (d *Device) wolAndReconnect(ctx context.Context) error {
	if d.MAC == "" {
		return fmt.Errorf("adb: device offline: no mac for WOL")
	}
	if err := d.wolFn()(d.MAC); err != nil {
		return err
	}
	d.pause(wolSettle)
	return d.ensureReady(ctx)
}

// recoverOnline brings ADB back when the TV went offline after sleep.
// Offline/not-found: disconnect/reconnect with backoff, then WOL if MAC is set.
// Other connect failures with MAC: WOL + settle (legacy path).
func (d *Device) recoverOnline(ctx context.Context, first error) error {
	err := first
	if adbUnavailable(err) {
		err = d.reconnectWithBackoff(ctx)
		if err == nil {
			return nil
		}
	}
	if d.MAC == "" {
		if err != nil {
			return err
		}
		return first
	}
	if wolErr := d.wolAndReconnect(ctx); wolErr != nil {
		if err != nil {
			return err
		}
		return wolErr
	}
	return nil
}

// DisplayRotation maps Hub screen orientation to Android user_rotation.
// landscape (and empty) → 0; portrait → 1 (90°). Unknown values are false.
func DisplayRotation(orientation string) (int, bool) {
	switch strings.ToLower(strings.TrimSpace(orientation)) {
	case "", "landscape":
		return 0, true
	case "portrait":
		return 1, true
	default:
		return 0, false
	}
}

// SetDisplayOrientation locks system display rotation via ADB settings.
// accelerometer_rotation is forced off so the TV does not fight Hub orientation.
// After settings put, WindowManager is asked to lock the same rotation.
// Mediabox / non-Leanback devices also pin the display to user rotation and
// ignore app orientation requests. Unknown wm commands fall back to settings.
func (d *Device) SetDisplayOrientation(ctx context.Context, orientation string) error {
	rot, ok := DisplayRotation(orientation)
	if !ok {
		return fmt.Errorf("unknown orientation %q", orientation)
	}
	if err := d.Connect(ctx); err != nil {
		return err
	}
	if err := d.runner().Run(ctx, "adb", "-s", d.Serial, "shell", "settings", "put", "system", "accelerometer_rotation", "0"); err != nil {
		return err
	}
	if err := d.runner().Run(ctx, "adb", "-s", d.Serial, "shell", "settings", "put", "system", "user_rotation", strconv.Itoa(rot)); err != nil {
		return err
	}
	return d.applyWMOrientation(ctx, rot)
}

// applyWMOrientation locks rotation through wm after settings put.
// Unknown wm commands are ignored: settings put already ran.
func (d *Device) applyWMOrientation(ctx context.Context, rot int) error {
	if d.needsFixedToUserRotation(ctx) {
		if err := d.runWMOrientation(ctx, "fixed-to-user-rotation", "enabled"); err != nil {
			return err
		}
		if err := d.runWMOrientation(ctx, "set-ignore-orientation-request", "true"); err != nil {
			return err
		}
	}
	return d.runWMOrientation(ctx, "user-rotation", "lock", strconv.Itoa(rot))
}

func (d *Device) runWMOrientation(ctx context.Context, args ...string) error {
	argv := append([]string{"adb", "-s", d.Serial, "shell", "wm"}, args...)
	err := d.runner().Run(ctx, argv...)
	if err == nil || wmCommandUnknown(err) {
		return nil
	}
	return err
}

func wmCommandUnknown(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	if strings.Contains(s, "offline") {
		return false
	}
	for _, needle := range []string{
		"unknown command",
		"unknown option",
		"invalid command",
		"no shell command implementation",
		"wm: not found",
		"wm: inaccessible or not found",
	} {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}

// needsFixedToUserRotation reports mediabox or a display without Leanback.
// Leanback TVs already default to fixed-to-user-rotation.
func (d *Device) needsFixedToUserRotation(ctx context.Context) bool {
	kind, _ := d.DeviceKind(ctx)
	if kind == "mediabox" {
		return true
	}
	return !d.hasLeanback(ctx)
}

func (d *Device) hasLeanback(ctx context.Context) bool {
	out, err := d.runner().RunOut(ctx, "adb", "-s", d.Serial, "shell", "pm", "list", "features")
	if err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(string(out)), "android.software.leanback")
}

// AndroidTV reports whether the device is an Android TV / media box.
// A host that refuses adb, or whose ro.build.characteristics does not
// include the tv or mbx token, is not one. That result is (false, nil).
func (d *Device) AndroidTV(ctx context.Context) (bool, error) {
	kind, err := d.DeviceKind(ctx)
	return kind != "", err
}

// DeviceKind returns "tv" or "mediabox" from ro.build.characteristics.
// Empty string means the host is not an Android TV / media box (or adb failed).
// Connect / getprop failures are ( "", nil ) so discovery can skip quietly.
func (d *Device) DeviceKind(ctx context.Context) (string, error) {
	if err := d.Connect(ctx); err != nil {
		return "", nil
	}
	out, err := d.runner().RunOut(ctx, "adb", "-s", d.Serial, "shell", "getprop", "ro.build.characteristics")
	if err != nil {
		return "", nil
	}
	return DeviceKindFromCharacteristics(string(out)), nil
}

// DeviceKindFromCharacteristics maps getprop ro.build.characteristics to inventory kind.
// Token "tv" (any case) → "tv"; "mbx" → "mediabox". "tv" wins when both appear.
func DeviceKindFromCharacteristics(raw string) string {
	raw = strings.TrimSpace(raw)
	hasTV, hasMBX := false, false
	for _, part := range strings.Split(raw, ",") {
		token := strings.TrimSpace(part)
		switch {
		case strings.EqualFold(token, "tv"):
			hasTV = true
		case strings.EqualFold(token, "mbx"):
			hasMBX = true
		}
	}
	switch {
	case hasTV:
		return "tv"
	case hasMBX:
		return "mediabox"
	default:
		return ""
	}
}

func (d *Device) wolFn() func(string) error {
	if d.WOL != nil {
		return d.WOL
	}
	return DefaultWOL
}

func (d *Device) Wake(ctx context.Context) error {
	if err := d.ensureReady(ctx); err != nil {
		if rerr := d.recoverOnline(ctx, err); rerr != nil {
			return rerr
		}
	}
	if err := d.runner().Run(ctx, "adb", "-s", d.Serial, "shell", "input", "keyevent", "KEYCODE_WAKEUP"); err != nil {
		if !adbUnavailable(err) {
			return err
		}
		if rerr := d.recoverOnline(ctx, err); rerr != nil {
			return rerr
		}
		if err := d.runner().Run(ctx, "adb", "-s", d.Serial, "shell", "input", "keyevent", "KEYCODE_WAKEUP"); err != nil {
			return err
		}
	}
	if d.MAC == "" {
		return nil
	}
	asleep, err := d.asleep(ctx)
	if err != nil || !asleep {
		return err
	}
	return d.wolFn()(d.MAC)
}

// Wakefulness returns the Android mWakefulness token (e.g. "Awake", "Asleep").
// Empty string and nil error if the token is absent from dumpsys output.
// ADB/runner failures return ("", err).
func (d *Device) Wakefulness(ctx context.Context) (string, error) {
	if err := d.Connect(ctx); err != nil {
		return "", err
	}
	out, err := d.runner().RunOut(ctx, "adb", "-s", d.Serial, "shell", "dumpsys", "power")
	if err != nil {
		return "", err
	}
	return parseWakefulness(out), nil
}

func parseWakefulness(dumpsys []byte) string {
	const key = "mWakefulness="
	s := string(dumpsys)
	i := strings.Index(s, key)
	if i < 0 {
		return ""
	}
	token := s[i+len(key):]
	end := 0
	for end < len(token) {
		c := token[end]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' {
			end++
			continue
		}
		break
	}
	return token[:end]
}

func (d *Device) asleep(ctx context.Context) (bool, error) {
	w, err := d.Wakefulness(ctx)
	if err != nil {
		return false, err
	}
	return w == "Asleep", nil
}

func (d *Device) Sleep(ctx context.Context) error {
	if err := d.Connect(ctx); err != nil {
		return err
	}
	return d.runner().Run(ctx, "adb", "-s", d.Serial, "shell", "input", "keyevent", "KEYCODE_SLEEP")
}

func (d *Device) Screenshot(ctx context.Context) ([]byte, error) {
	if err := d.Connect(ctx); err != nil {
		return nil, err
	}
	return d.runner().RunOut(ctx, "adb", "-s", d.Serial, "exec-out", "screencap", "-p")
}

func (d *Device) Record(ctx context.Context, seconds int, dest string) error {
	if err := d.Connect(ctx); err != nil {
		return err
	}
	limit := strconv.Itoa(seconds)
	if err := d.runner().Run(ctx, "adb", "-s", d.Serial, "shell", "screenrecord", "--time-limit", limit, recordRemotePath); err != nil {
		return err
	}
	if err := d.runner().Run(ctx, "adb", "-s", d.Serial, "pull", recordRemotePath, dest); err != nil {
		return err
	}
	_ = d.runner().Run(ctx, "adb", "-s", d.Serial, "shell", "rm", recordRemotePath)
	return nil
}

func (d *Device) InstallAPK(ctx context.Context, apk string) error {
	if err := d.Connect(ctx); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return d.runner().Run(ctx, "adb", "-s", d.Serial, "install", "-r", apk)
}

func (d *Device) LaunchMain(ctx context.Context) error {
	return d.runner().Run(ctx, "adb", "-s", d.Serial, "shell", "am", "start", "-n", mainActivity)
}

// LaunchPlayback opens MainActivity with the channel URL. The service on :8989
// cannot start the activity on some boxes; adb can.
func (d *Device) LaunchPlayback(ctx context.Context, streamURL string, bufferMs int) error {
	if err := d.Connect(ctx); err != nil {
		return err
	}
	return d.runner().Run(ctx, "adb", "-s", d.Serial, "shell", "am", "start",
		"-n", mainActivity,
		"--es", "url", streamURL,
		"--ei", "buffer_ms", strconv.Itoa(bufferMs),
	)
}

// PackageInstalled reports whether pkg is present on the device (adb pm path).
// A missing package is not an error: (false, nil). Connect failures are returned.
func (d *Device) PackageInstalled(ctx context.Context, pkg string) (bool, error) {
	if err := d.Connect(ctx); err != nil {
		return false, err
	}
	out, err := d.runner().RunOut(ctx, "adb", "-s", d.Serial, "shell", "pm", "path", pkg)
	if strings.Contains(string(out), "package:") {
		return true, nil
	}
	if err != nil {
		// pm path exits non-zero when the package is absent.
		return false, nil
	}
	return false, nil
}

// EnsurePackageInstalled installs apk when pkg is not on the device, or when
// /api/health reports a version other than TargetVersion. It does not launch
// the activity (unlike EnsureApp).
func (d *Device) EnsurePackageInstalled(ctx context.Context, pkg, apk string) error {
	ok, err := d.PackageInstalled(ctx, pkg)
	if err != nil {
		return err
	}
	if ok {
		agent := d.Agent
		if agent == nil {
			agent = NewAgent(d.Serial)
		}
		h, herr := agent.Health(ctx)
		if herr == nil && h.Version == TargetVersion {
			return nil
		}
		if herr == nil && h.Version != "" && h.Version != TargetVersion {
			if apk == "" {
				return fmt.Errorf("apk path is empty")
			}
			return d.InstallAPK(ctx, apk)
		}
		return nil
	}
	if apk == "" {
		return fmt.Errorf("apk path is empty")
	}
	return d.InstallAPK(ctx, apk)
}

func (d *Device) EnsureApp(ctx context.Context, agent *Agent, apk string) error {
	if h, err := agent.Health(ctx); err == nil && h.OK && (h.Version == "" || h.Version == TargetVersion) {
		return nil
	} else if err == nil && h.Version != "" && h.Version != TargetVersion {
		if err := d.InstallAPK(ctx, apk); err != nil {
			return err
		}
		return d.LaunchMain(ctx)
	}
	if _, err := agent.Status(ctx); err == nil {
		return nil
	}
	if err := d.InstallAPK(ctx, apk); err != nil {
		return err
	}
	return d.LaunchMain(ctx)
}
