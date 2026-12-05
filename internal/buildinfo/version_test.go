package buildinfo

import "testing"

func TestAgentVersionPrefersLdflags(t *testing.T) {
	prev := Version
	t.Cleanup(func() { Version = prev })
	Version = "v1.2.3"
	if got := AgentVersion(); got != "v1.2.3" {
		t.Fatalf("got %q", got)
	}
}

func TestAgentVersionFallsBack(t *testing.T) {
	prev := Version
	t.Cleanup(func() { Version = prev })
	Version = ""
	if got := AgentVersion(); got == "" {
		t.Fatal("expected non-empty fallback")
	}
}
