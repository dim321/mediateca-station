package buildinfo

import (
	"runtime/debug"
	"strings"
)

// Version may be set via -ldflags "-X mediateca-station/internal/buildinfo.Version=…".
var Version = ""

// AgentVersion returns the station binary version for telemetry.
// Prefer ldflags Version; otherwise vcs.revision from build info; else "devel".
func AgentVersion() string {
	if v := strings.TrimSpace(Version); v != "" {
		return v
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "devel"
	}
	var rev, modified string
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			modified = s.Value
		}
	}
	if rev == "" {
		if info.Main.Version != "" && info.Main.Version != "(devel)" {
			return info.Main.Version
		}
		return "devel"
	}
	if len(rev) > 7 {
		rev = rev[:7]
	}
	if modified == "true" {
		return rev + "-dirty"
	}
	return rev
}
