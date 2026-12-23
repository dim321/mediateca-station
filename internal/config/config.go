package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	DeviceKindTV       = "tv"
	DeviceKindMediabox = "mediabox"
)

type Screen struct {
	ScreenID   int
	ADBSerial  string
	StreamPort int
	MAC        string
	DeviceKind string // optional: "tv" | "mediabox"
}

type File struct {
	HubBaseURL     string
	AgentToken     string
	HTTPListen     string
	HTTPPublic     string
	HTTPSecret     string
	LateThreshold  time.Duration
	PollInterval   time.Duration
	DataDir        string
	BroadcastBind  string
	BroadcastBin   string
	StreamBackend  string // "builtin" | "voxel_bin" | "" (legacy: BroadcastBin ⇒ voxel_bin)
	FifoDir        string
	VoxelAPK       string
	ChunkSize      int
	FeederPace     string // "realtime" | "max"
	StreamBufferMs int
	AirBufferMs    int
	Screens        []Screen
}

// VoxelPath is the production air path (stream ports + Voxel APK), as opposed to lab httpmedia+VLC.
func (f File) VoxelPath() bool {
	switch f.StreamBackend {
	case "builtin", "voxel_bin":
		return true
	case "":
		return f.BroadcastBin != ""
	default:
		return false
	}
}

// UseBuiltinStreamer reports whether production air uses the in-process HTTP streamer.
func (f File) UseBuiltinStreamer() bool {
	if !f.VoxelPath() {
		return false
	}
	if f.StreamBackend == "builtin" {
		return true
	}
	if f.StreamBackend == "voxel_bin" {
		return false
	}
	// Empty backend with BroadcastBin: legacy external binary.
	return false
}

func (f File) Serial(screenID int) (string, bool) {
	s, ok := f.ScreenByID(screenID)
	if !ok {
		return "", false
	}
	return s.ADBSerial, true
}

func (f File) ScreenByID(id int) (Screen, bool) {
	for _, s := range f.Screens {
		if s.ScreenID == id {
			return s, true
		}
	}
	return Screen{}, false
}

func (f File) StreamURL(screenID int) (string, bool) {
	s, ok := f.ScreenByID(screenID)
	if !ok || s.StreamPort == 0 {
		return "", false
	}
	return fmt.Sprintf("http://%s:%d/", f.BroadcastBind, s.StreamPort), true
}

type fileYAML struct {
	HubBaseURL     string       `yaml:"hub_base_url"`
	AgentToken     string       `yaml:"agent_token"`
	HTTPListen     string       `yaml:"http_listen"`
	HTTPPublic     string       `yaml:"http_public"`
	HTTPSecret     string       `yaml:"http_secret"`
	LateThreshold  string       `yaml:"late_threshold"`
	PollInterval   string       `yaml:"poll_interval"`
	DataDir        string       `yaml:"data_dir"`
	BroadcastBind  string       `yaml:"broadcast_bind"`
	BroadcastBin   string       `yaml:"broadcast_bin"`
	StreamBackend  string       `yaml:"stream_backend"`
	FifoDir        string       `yaml:"fifo_dir"`
	VoxelAPK       string       `yaml:"voxel_apk"`
	ChunkSize      int          `yaml:"chunk_size"`
	FeederPace     string       `yaml:"feeder_pace"`
	StreamBufferMs int          `yaml:"stream_buffer_ms"`
	AirBufferMs    int          `yaml:"air_buffer_ms"`
	Screens        []screenYAML `yaml:"screens"`
}

type screenYAML struct {
	ScreenID   int    `yaml:"screen_id"`
	ADBSerial  string `yaml:"adb_serial"`
	StreamPort int    `yaml:"stream_port"`
	MAC        string `yaml:"mac"`
	DeviceKind string `yaml:"device_kind"`
}

func Load(path string) (File, error) {
	info, err := os.Stat(path)
	if err != nil {
		return File{}, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return File{}, fmt.Errorf("config %s is group or world readable", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return File{}, err
	}
	var doc fileYAML
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return File{}, err
	}
	cfg := File{
		HubBaseURL:     doc.HubBaseURL,
		AgentToken:     doc.AgentToken,
		HTTPListen:     doc.HTTPListen,
		HTTPPublic:     doc.HTTPPublic,
		HTTPSecret:     doc.HTTPSecret,
		LateThreshold:  2 * time.Second,
		PollInterval:   time.Minute,
		DataDir:        doc.DataDir,
		BroadcastBind:  doc.BroadcastBind,
		BroadcastBin:   doc.BroadcastBin,
		StreamBackend:  doc.StreamBackend,
		FifoDir:        doc.FifoDir,
		VoxelAPK:       doc.VoxelAPK,
		ChunkSize:      18800,
		FeederPace:     "realtime",
		StreamBufferMs: 1500,
		AirBufferMs:    1500,
	}
	if doc.ChunkSize != 0 {
		cfg.ChunkSize = doc.ChunkSize
	}
	if doc.FeederPace != "" {
		cfg.FeederPace = doc.FeederPace
	}
	if doc.StreamBufferMs != 0 {
		cfg.StreamBufferMs = doc.StreamBufferMs
	}
	if doc.AirBufferMs != 0 {
		cfg.AirBufferMs = doc.AirBufferMs
	}
	if err := cfg.applyDurations(doc); err != nil {
		return File{}, err
	}
	if err := cfg.validate(doc); err != nil {
		return File{}, err
	}
	return cfg, nil
}

func (f *File) applyDurations(doc fileYAML) error {
	if doc.LateThreshold != "" {
		parsed, err := time.ParseDuration(doc.LateThreshold)
		if err != nil {
			return fmt.Errorf("late_threshold: %w", err)
		}
		f.LateThreshold = parsed
	}
	if doc.PollInterval != "" {
		parsed, err := time.ParseDuration(doc.PollInterval)
		if err != nil {
			return fmt.Errorf("poll_interval: %w", err)
		}
		f.PollInterval = parsed
	}
	return nil
}

func (f *File) validate(doc fileYAML) error {
	if f.HubBaseURL == "" {
		return fmt.Errorf("hub_base_url is required")
	}
	u, err := url.Parse(f.HubBaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("hub_base_url is invalid")
	}
	if u.Path != "" && u.Path != "/" {
		return fmt.Errorf("hub_base_url must not include a path")
	}
	if f.AgentToken == "" {
		return fmt.Errorf("agent_token is required")
	}
	if f.DataDir == "" {
		return fmt.Errorf("data_dir is required")
	}

	if f.StreamBackend != "" && f.StreamBackend != "builtin" && f.StreamBackend != "voxel_bin" {
		return fmt.Errorf("stream_backend must be builtin or voxel_bin")
	}
	if err := validateBufferMs("stream_buffer_ms", f.StreamBufferMs); err != nil {
		return err
	}
	if err := validateBufferMs("air_buffer_ms", f.AirBufferMs); err != nil {
		return err
	}
	voxel := f.VoxelPath()
	if !voxel && len(doc.Screens) == 0 {
		return fmt.Errorf("at least one screen is required")
	}
	if voxel {
		if f.BroadcastBind == "" {
			return fmt.Errorf("broadcast_bind is required")
		}
		if f.FifoDir == "" {
			return fmt.Errorf("fifo_dir is required")
		}
		if f.VoxelAPK == "" {
			return fmt.Errorf("voxel_apk is required")
		}
		if !f.UseBuiltinStreamer() && f.BroadcastBin == "" {
			return fmt.Errorf("broadcast_bin is required when stream_backend is voxel_bin")
		}
	} else {
		if _, _, err := net.SplitHostPort(f.HTTPListen); err != nil {
			return fmt.Errorf("http_listen is invalid")
		}
		if f.HTTPPublic != "" {
			if _, _, err := net.SplitHostPort(f.HTTPPublic); err != nil {
				return fmt.Errorf("http_public is invalid")
			}
		}
		if len(f.HTTPSecret) < 32 {
			return fmt.Errorf("http_secret must be at least 32 characters")
		}
	}

	seenIDs := map[int]struct{}{}
	seenPorts := map[int]struct{}{}
	for _, screen := range doc.Screens {
		if screen.ScreenID == 0 {
			return fmt.Errorf("screen_id is required")
		}
		if _, ok := seenIDs[screen.ScreenID]; ok {
			return fmt.Errorf("duplicate screen_id %d", screen.ScreenID)
		}
		seenIDs[screen.ScreenID] = struct{}{}
		if !stringsContainsColon(screen.ADBSerial) {
			return fmt.Errorf("adb_serial must be host:port")
		}
		if voxel {
			if screen.StreamPort <= 0 {
				return fmt.Errorf("stream_port is required")
			}
			if _, ok := seenPorts[screen.StreamPort]; ok {
				return fmt.Errorf("duplicate stream_port %d", screen.StreamPort)
			}
			seenPorts[screen.StreamPort] = struct{}{}
		}
		if screen.DeviceKind != "" && screen.DeviceKind != DeviceKindTV && screen.DeviceKind != DeviceKindMediabox {
			return fmt.Errorf("device_kind must be tv or mediabox")
		}
		f.Screens = append(f.Screens, Screen(screen))
	}
	return nil
}

func validateBufferMs(name string, ms int) error {
	if ms < 500 || ms > 1500 {
		return fmt.Errorf("%s must be between 500 and 1500", name)
	}
	return nil
}

func stringsContainsColon(value string) bool {
	for _, r := range value {
		if r == ':' {
			return value != "" && value[0] != ':' && value[len(value)-1] != ':'
		}
	}
	return false
}
