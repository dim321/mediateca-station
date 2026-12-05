package leases

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnsureStaticAppendsMACAndIP(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dnsmasq.static")
	if err := os.WriteFile(path, []byte("# keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	added, err := EnsureStatic(path, "AA:BB:CC:DD:EE:01", "192.168.33.182")
	if err != nil || !added {
		t.Fatalf("added=%v err=%v", added, err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "# keep\naa:bb:cc:dd:ee:01,192.168.33.182\n" {
		t.Fatalf("%q", got)
	}
	added, err = EnsureStatic(path, "aa:bb:cc:dd:ee:01", "192.168.33.182")
	if err != nil || added {
		t.Fatalf("second added=%v err=%v", added, err)
	}
}

func TestEnsureStaticTreatsExistingIPAsPresent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dnsmasq.static")
	original := "dhcp-host=11:22:33:44:55:66,192.168.33.168\n"
	if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	added, err := EnsureStatic(path, "aa:bb:cc:dd:ee:02", "192.168.33.168")
	if err != nil || added {
		t.Fatalf("added=%v err=%v", added, err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != original {
		t.Fatalf("%q", got)
	}
}

func TestEnsureStaticUpdatesMACToCurrentIP(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dnsmasq.static")
	if err := os.WriteFile(path, []byte("aa:bb:cc:dd:ee:01,192.168.33.100\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	added, err := EnsureStatic(path, "aa:bb:cc:dd:ee:01", "192.168.33.182")
	if err != nil || !added {
		t.Fatalf("added=%v err=%v", added, err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != "aa:bb:cc:dd:ee:01,192.168.33.182" {
		t.Fatalf("%q", got)
	}
}

func TestEnsureStaticRejectsBadMAC(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dnsmasq.static")
	if _, err := EnsureStatic(path, "not-a-mac", "192.168.33.182"); err == nil {
		t.Fatal("expected error")
	}
}
