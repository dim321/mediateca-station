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
	return d.runner().Run(ctx, "adb", "-s", d.Serial, "shell", "settings", "put", "system", "user_rotation", strconv.Itoa(rot))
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
	if err := d.Connect(ctx); err != nil {
		if d.MAC == "" {
			return err
		}
		if wolErr := d.wolFn()(d.MAC); wolErr != nil {
			return err
		}
		if err := d.Connect(ctx); err != nil {
			return err
		}
	}
	if err := d.runner().Run(ctx, "adb", "-s", d.Serial, "shell", "input", "keyevent", "KEYCODE_WAKEUP"); err != nil {
		return err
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

// EnsurePackageInstalled installs apk when pkg is not on the device.
// It does not launch the activity (unlike EnsureApp).
func (d *Device) EnsurePackageInstalled(ctx context.Context, pkg, apk string) error {
	ok, err := d.PackageInstalled(ctx, pkg)
	if err != nil {
		return err
	}
	if ok {
		return nil
	}
	if apk == "" {
		return fmt.Errorf("apk path is empty")
	}
	return d.InstallAPK(ctx, apk)
}

func (d *Device) EnsureApp(ctx context.Context, agent *Agent, apk string) error {
	if _, err := agent.Status(ctx); err == nil {
		return nil
	}
	if err := d.InstallAPK(ctx, apk); err != nil {
		return err
	}
	return d.LaunchMain(ctx)
}
