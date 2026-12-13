package tv

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

type recRunner struct {
	calls  [][]string
	out    []byte
	err    error // Run
	outErr error // RunOut
}

func (r *recRunner) Run(ctx context.Context, argv ...string) error {
	cp := append([]string{}, argv...)
	r.calls = append(r.calls, cp)
	return r.err
}

func (r *recRunner) RunOut(ctx context.Context, argv ...string) ([]byte, error) {
	cp := append([]string{}, argv...)
	r.calls = append(r.calls, cp)
	if r.outErr != nil {
		return r.out, r.outErr
	}
	if r.out != nil {
		return r.out, nil
	}
	return []byte{0x89, 0x50, 0x4e, 0x47}, nil
}

func (r *recRunner) hasSubslice(parts ...string) bool {
	for _, call := range r.calls {
		if subslice(call, parts) {
			return true
		}
	}
	return false
}

func subslice(haystack, needle []string) bool {
	if len(needle) > len(haystack) {
		return false
	}
	for i := 0; i <= len(haystack)-len(needle); i++ {
		ok := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func TestAndroidTVReadsCharacteristics(t *testing.T) {
	r := &recRunner{out: []byte("nosdcard,tv\n")}
	d := &Device{Serial: "192.168.33.182:5555", Runner: r}
	ok, err := d.AndroidTV(context.Background())
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if !r.hasSubslice("connect", "192.168.33.182:5555") || !r.hasSubslice("getprop", "ro.build.characteristics") {
		t.Fatalf("%v", r.calls)
	}
}

func TestAndroidTVAcceptsMediaBox(t *testing.T) {
	r := &recRunner{out: []byte("mbx,nosdcard\n")}
	d := &Device{Serial: "192.168.33.114:5555", Runner: r}
	ok, err := d.AndroidTV(context.Background())
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}

func TestDeviceKindFromCharacteristics(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"nosdcard,tv\n", "tv"},
		{"TV,nosdcard", "tv"},
		{"mbx,nosdcard\n", "mediabox"},
		{"MBX", "mediabox"},
		{"tv,mbx", "tv"},
		{"tablet", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := DeviceKindFromCharacteristics(tc.raw); got != tc.want {
			t.Fatalf("raw=%q got=%q want=%q", tc.raw, got, tc.want)
		}
	}
}

func TestDeviceKindProbesADB(t *testing.T) {
	r := &recRunner{out: []byte("mbx,nosdcard\n")}
	d := &Device{Serial: "192.168.33.114:5555", Runner: r}
	kind, err := d.DeviceKind(context.Background())
	if err != nil || kind != "mediabox" {
		t.Fatalf("kind=%q err=%v", kind, err)
	}
	if !r.hasSubslice("connect", "192.168.33.114:5555") || !r.hasSubslice("getprop", "ro.build.characteristics") {
		t.Fatalf("%v", r.calls)
	}
}

func TestAndroidTVRejectsClosedPort(t *testing.T) {
	r := &recRunner{err: errors.New("connection refused")}
	d := &Device{Serial: "192.168.33.168:5555", Runner: r}
	ok, err := d.AndroidTV(context.Background())
	if err != nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if r.hasSubslice("getprop", "ro.build.characteristics") {
		t.Fatalf("probed a host that did not connect: %v", r.calls)
	}
}

func TestAndroidTVRejectsNonTV(t *testing.T) {
	r := &recRunner{out: []byte("tablet\n")}
	d := &Device{Serial: "192.168.33.50:5555", Runner: r}
	ok, err := d.AndroidTV(context.Background())
	if err != nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}

func TestWakeUsesKeyevent(t *testing.T) {
	r := &recRunner{}
	d := &Device{Serial: "192.168.33.182:5555", Runner: r, MAC: "78:53:33:4b:2c:29"}
	if err := d.Wake(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !r.hasSubslice("keyevent", "KEYCODE_WAKEUP") {
		t.Fatalf("%v", r.calls)
	}
}

func TestSleepUsesKeyevent(t *testing.T) {
	r := &recRunner{}
	d := &Device{Serial: "192.168.33.182:5555", Runner: r}
	if err := d.Sleep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !r.hasSubslice("keyevent", "KEYCODE_SLEEP") {
		t.Fatalf("%v", r.calls)
	}
}

func TestScreenshotScreencap(t *testing.T) {
	r := &recRunner{}
	d := &Device{Serial: "192.168.33.182:5555", Runner: r}
	b, err := d.Screenshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(b) < 4 {
		t.Fatalf("short png %d", len(b))
	}
	if !r.hasSubslice("exec-out", "screencap", "-p") {
		t.Fatalf("%v", r.calls)
	}
}

func TestInstallAPK(t *testing.T) {
	r := &recRunner{}
	d := &Device{Serial: "1.2.3.4:5555", Runner: r}
	if err := d.InstallAPK(context.Background(), "/home/voxel/apk/voxel-debug.apk"); err != nil {
		t.Fatal(err)
	}
	if !r.hasSubslice("install", "-r", "/home/voxel/apk/voxel-debug.apk") {
		t.Fatalf("%v", r.calls)
	}
}

func TestLaunchMain(t *testing.T) {
	r := &recRunner{}
	d := &Device{Serial: "1.2.3.4:5555", Runner: r}
	if err := d.LaunchMain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !r.hasSubslice("am", "start", "-n", "com.voxel.mediastream/.MainActivity") {
		t.Fatalf("%v", r.calls)
	}
}

func TestRecordScreenrecordAndPull(t *testing.T) {
	r := &recRunner{}
	d := &Device{Serial: "10.0.0.5:5555", Runner: r}
	if err := d.Record(context.Background(), 5, "/tmp/cap.mp4"); err != nil {
		t.Fatal(err)
	}
	if !r.hasSubslice("screenrecord", "--time-limit", "5") {
		t.Fatalf("screenrecord %v", r.calls)
	}
	if !r.hasSubslice("pull") {
		t.Fatalf("pull %v", r.calls)
	}
}

func TestWakeCallsWOLWhenStillAsleep(t *testing.T) {
	r := &recRunner{out: []byte("mWakefulness=Asleep\n")}
	var wolMAC string
	d := &Device{
		Serial: "192.168.33.182:5555",
		Runner: r,
		MAC:    "78:53:33:4b:2c:29",
		WOL: func(mac string) error {
			wolMAC = mac
			return nil
		},
	}
	if err := d.Wake(context.Background()); err != nil {
		t.Fatal(err)
	}
	if wolMAC != "78:53:33:4b:2c:29" {
		t.Fatalf("wol %q", wolMAC)
	}
}

func TestParseWakefulness(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"awake", "foo\nmWakefulness=Awake\nbar", "Awake"},
		{"asleep", "mWakefulness=Asleep", "Asleep"},
		{"dozing", "mWakefulness=Dozing\n", "Dozing"},
		{"dreaming", "prefix mWakefulness=Dreaming trailing", "Dreaming"},
		{"missing", "PowerManagerService:\n  mDirty=0", ""},
		{"empty", "", ""},
		{"underscore", "mWakefulness=Some_State\n", "Some_State"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseWakefulness([]byte(tc.in)); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}

func TestWakefulnessAwake(t *testing.T) {
	r := &recRunner{out: []byte("mWakefulness=Awake\n")}
	d := &Device{Serial: "192.168.33.182:5555", Runner: r}
	got, err := d.Wakefulness(context.Background())
	if err != nil || got != "Awake" {
		t.Fatalf("got %q err=%v", got, err)
	}
	if !r.hasSubslice("dumpsys", "power") {
		t.Fatalf("argv %v", r.calls)
	}
}

func TestWakefulnessConnectsBeforeDumpsys(t *testing.T) {
	r := &recRunner{out: []byte("mWakefulness=Awake\n")}
	serial := "10.20.0.4:5555"
	d := &Device{Serial: serial, Runner: r}
	got, err := d.Wakefulness(context.Background())
	if err != nil || got != "Awake" {
		t.Fatalf("got %q err=%v", got, err)
	}
	if len(r.calls) < 2 {
		t.Fatalf("calls %v", r.calls)
	}
	if !subslice(r.calls[0], []string{"adb", "connect", serial}) {
		t.Fatalf("want connect first, got %v", r.calls)
	}
	if !subslice(r.calls[1], []string{"adb", "-s", serial, "shell", "dumpsys", "power"}) {
		t.Fatalf("want dumpsys second, got %v", r.calls)
	}
}

func TestWakefulnessConnectError(t *testing.T) {
	r := &recRunner{err: errors.New("device offline")}
	d := &Device{Serial: "1.2.3.4:5555", Runner: r}
	got, err := d.Wakefulness(context.Background())
	if err == nil || got != "" {
		t.Fatalf("got %q err=%v", got, err)
	}
	if !r.hasSubslice("connect", "1.2.3.4:5555") {
		t.Fatalf("%v", r.calls)
	}
	if r.hasSubslice("dumpsys", "power") {
		t.Fatalf("dumpsys after connect fail: %v", r.calls)
	}
}

func TestWakefulnessAsleep(t *testing.T) {
	r := &recRunner{out: []byte("mWakefulness=Asleep\n")}
	d := &Device{Serial: "1.2.3.4:5555", Runner: r}
	got, err := d.Wakefulness(context.Background())
	if err != nil || got != "Asleep" {
		t.Fatalf("got %q err=%v", got, err)
	}
	asleep, err := d.asleep(context.Background())
	if err != nil || !asleep {
		t.Fatalf("asleep=%v err=%v", asleep, err)
	}
}

func TestWakefulnessDozingNotAsleep(t *testing.T) {
	r := &recRunner{out: []byte("mWakefulness=Dozing\n")}
	d := &Device{Serial: "1.2.3.4:5555", Runner: r}
	got, err := d.Wakefulness(context.Background())
	if err != nil || got != "Dozing" {
		t.Fatalf("got %q err=%v", got, err)
	}
	asleep, err := d.asleep(context.Background())
	if err != nil || asleep {
		t.Fatalf("asleep=%v err=%v", asleep, err)
	}
}

func TestWakefulnessMissingToken(t *testing.T) {
	r := &recRunner{out: []byte("no wakefulness here\n")}
	d := &Device{Serial: "1.2.3.4:5555", Runner: r}
	got, err := d.Wakefulness(context.Background())
	if err != nil || got != "" {
		t.Fatalf("got %q err=%v", got, err)
	}
}

func TestWakefulnessRunnerError(t *testing.T) {
	r := &recRunner{outErr: errors.New("adb hung")}
	d := &Device{Serial: "1.2.3.4:5555", Runner: r}
	got, err := d.Wakefulness(context.Background())
	if err == nil || got != "" {
		t.Fatalf("got %q err=%v", got, err)
	}
}

func TestPackageInstalledTrue(t *testing.T) {
	r := &recRunner{out: []byte("package:/data/app/com.voxel.mediastream-1/base.apk\n")}
	d := &Device{Serial: "1.2.3.4:5555", Runner: r}
	ok, err := d.PackageInstalled(context.Background(), VoxelPackage)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if !r.hasSubslice("pm", "path", VoxelPackage) {
		t.Fatalf("%v", r.calls)
	}
}

func TestPackageInstalledFalse(t *testing.T) {
	r := &recRunner{outErr: errors.New("exit status 1")}
	d := &Device{Serial: "1.2.3.4:5555", Runner: r}
	ok, err := d.PackageInstalled(context.Background(), VoxelPackage)
	if err != nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}

func TestEnsurePackageInstalledSkipsWhenPresent(t *testing.T) {
	r := &recRunner{out: []byte("package:/data/app/x.apk\n")}
	d := &Device{Serial: "1.2.3.4:5555", Runner: r}
	if err := d.EnsurePackageInstalled(context.Background(), VoxelPackage, "/apk/x.apk"); err != nil {
		t.Fatal(err)
	}
	if r.hasSubslice("install") {
		t.Fatalf("unexpected install %v", r.calls)
	}
}

func TestEnsurePackageInstalledInstallsWhenMissing(t *testing.T) {
	r := &recRunner{outErr: errors.New("exit status 1")}
	d := &Device{Serial: "1.2.3.4:5555", Runner: r}
	if err := d.EnsurePackageInstalled(context.Background(), VoxelPackage, "/home/voxel/apk/voxel-debug.apk"); err != nil {
		t.Fatal(err)
	}
	if !r.hasSubslice("install", "-r", "/home/voxel/apk/voxel-debug.apk") {
		t.Fatalf("%v", r.calls)
	}
	if r.hasSubslice("am", "start") {
		t.Fatalf("must not launch on ensure package: %v", r.calls)
	}
}

func TestEnsureAppSkipsWhenAgentUp(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = jsonStatus(w)
	}))
	defer srv.Close()
	r := &recRunner{}
	d := &Device{Serial: "1.2.3.4:5555", Runner: r}
	a := &Agent{BaseURL: srv.URL, HTTP: srv.Client()}
	if err := d.EnsureApp(context.Background(), a, "/apk/x.apk"); err != nil {
		t.Fatal(err)
	}
	if r.hasSubslice("install") {
		t.Fatalf("installed while agent up: %v", r.calls)
	}
}

func TestEnsureAppInstallsWhenAgentDown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	r := &recRunner{}
	d := &Device{Serial: "1.2.3.4:5555", Runner: r}
	a := &Agent{BaseURL: srv.URL, HTTP: srv.Client()}
	if err := d.EnsureApp(context.Background(), a, "/home/voxel/apk/voxel-debug.apk"); err != nil {
		t.Fatal(err)
	}
	if !r.hasSubslice("install", "-r", "/home/voxel/apk/voxel-debug.apk") {
		t.Fatalf("install %v", r.calls)
	}
	if !r.hasSubslice("am", "start", "-n", "com.voxel.mediastream/.MainActivity") {
		t.Fatalf("launch %v", r.calls)
	}
}

func TestConnect(t *testing.T) {
	r := &recRunner{}
	d := &Device{Serial: "192.168.1.5:5555", Runner: r}
	if err := d.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !r.hasSubslice("connect", "192.168.1.5:5555") {
		t.Fatalf("%v", r.calls)
	}
}

func TestDisplayRotation(t *testing.T) {
	cases := []struct {
		in     string
		want   int
		wantOK bool
	}{
		{"landscape", 0, true},
		{"Landscape", 0, true},
		{"", 0, true},
		{"  ", 0, true},
		{"portrait", 1, true},
		{"Portrait", 1, true},
		{"square", 0, false},
		{"upside-down", 0, false},
	}
	for _, tc := range cases {
		got, ok := DisplayRotation(tc.in)
		if ok != tc.wantOK || got != tc.want {
			t.Fatalf("in=%q got=%d ok=%v want=%d wantOK=%v", tc.in, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestSetDisplayOrientationPortrait(t *testing.T) {
	r := &recRunner{}
	d := &Device{Serial: "192.168.33.182:5555", Runner: r}
	if err := d.SetDisplayOrientation(context.Background(), "portrait"); err != nil {
		t.Fatal(err)
	}
	if !r.hasSubslice("connect", "192.168.33.182:5555") {
		t.Fatalf("connect %v", r.calls)
	}
	if !r.hasSubslice("settings", "put", "system", "accelerometer_rotation", "0") {
		t.Fatalf("accelerometer %v", r.calls)
	}
	if !r.hasSubslice("settings", "put", "system", "user_rotation", "1") {
		t.Fatalf("user_rotation %v", r.calls)
	}
}

func TestSetDisplayOrientationLandscape(t *testing.T) {
	r := &recRunner{}
	d := &Device{Serial: "10.0.0.5:5555", Runner: r}
	if err := d.SetDisplayOrientation(context.Background(), "landscape"); err != nil {
		t.Fatal(err)
	}
	if !r.hasSubslice("settings", "put", "system", "user_rotation", "0") {
		t.Fatalf("%v", r.calls)
	}
}

func TestSetDisplayOrientationIdempotent(t *testing.T) {
	r := &recRunner{}
	d := &Device{Serial: "1.2.3.4:5555", Runner: r}
	for i := 0; i < 2; i++ {
		if err := d.SetDisplayOrientation(context.Background(), "portrait"); err != nil {
			t.Fatal(err)
		}
	}
	n := 0
	for _, call := range r.calls {
		if subslice(call, []string{"settings", "put", "system", "user_rotation", "1"}) {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("user_rotation calls=%d want 2; %v", n, r.calls)
	}
}

func TestSetDisplayOrientationUnknown(t *testing.T) {
	r := &recRunner{}
	d := &Device{Serial: "1.2.3.4:5555", Runner: r}
	if err := d.SetDisplayOrientation(context.Background(), "diagonal"); err == nil {
		t.Fatal("expected error")
	}
	if len(r.calls) != 0 {
		t.Fatalf("adb before validation: %v", r.calls)
	}
}

func TestSetDisplayOrientationConnectError(t *testing.T) {
	r := &recRunner{err: errors.New("offline")}
	d := &Device{Serial: "1.2.3.4:5555", Runner: r}
	if err := d.SetDisplayOrientation(context.Background(), "portrait"); err == nil {
		t.Fatal("expected error")
	}
	if r.hasSubslice("settings", "put") {
		t.Fatalf("settings after connect fail: %v", r.calls)
	}
}

func TestWakePropagatesRunnerError(t *testing.T) {
	r := &recRunner{err: errors.New("adb down")}
	d := &Device{Serial: "x:5555", Runner: r}
	if err := d.Wake(context.Background()); err == nil {
		t.Fatal("expected error")
	}
}

func TestWakeWOLOnConnectFailure(t *testing.T) {
	connects := 0
	r := &recRunner{}
	r.err = errors.New("connect failed")
	d := &Device{
		Serial: "192.168.33.182:5555",
		Runner: &connectCountRunner{inner: r, onConnect: func() { connects++ }},
		MAC:    "78:53:33:4b:2c:29",
		WOL: func(mac string) error {
			r.err = nil
			return nil
		},
	}
	if err := d.Wake(context.Background()); err != nil {
		t.Fatal(err)
	}
	if connects < 2 {
		t.Fatalf("connect attempts=%d want >=2", connects)
	}
}

type connectCountRunner struct {
	inner     *recRunner
	onConnect func()
}

func (c *connectCountRunner) Run(ctx context.Context, argv ...string) error {
	if len(argv) >= 2 && argv[1] == "connect" {
		c.onConnect()
	}
	return c.inner.Run(ctx, argv...)
}

func (c *connectCountRunner) RunOut(ctx context.Context, argv ...string) ([]byte, error) {
	return c.inner.RunOut(ctx, argv...)
}

func jsonStatus(w http.ResponseWriter) error {
	w.Header().Set("Content-Type", "application/json")
	_, err := w.Write([]byte(`{"playing":false,"url":"","buffer_ms":0}`))
	return err
}
