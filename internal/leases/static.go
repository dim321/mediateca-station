package leases

import (
	"errors"
	"os"
	"strings"
	"sync"
)

// DefaultStaticPath is the dnsmasq dhcp-hostsfile for Android TV reservations.
// Each line is "mac,ip", the text to the right of '=' in dhcp-host.
const DefaultStaticPath = "/etc/dnsmasq.static"

var staticMu sync.Mutex

// EnsureStatic records mac and ip in the dnsmasq hosts file when that IPv4
// address is not already reserved. An existing reservation for the same MAC
// is updated to ip. An address reserved for a different MAC is left alone.
// added is true when the file contents change.
func EnsureStatic(path, mac, ip string) (bool, error) {
	if path == "" {
		path = DefaultStaticPath
	}
	mac, err := canonicalMAC(mac)
	if err != nil {
		return false, err
	}
	ip, err = canonicalIPv4(ip)
	if err != nil {
		return false, err
	}

	staticMu.Lock()
	defer staticMu.Unlock()

	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	next, changed := mergeStatic(string(data), mac, ip)
	if !changed {
		return false, nil
	}
	return true, writeStatic(path, []byte(next))
}

func mergeStatic(text, mac, ip string) (string, bool) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(text, "\n")
	// Split keeps a trailing empty line when the file ends with a newline.
	trailingNL := strings.HasSuffix(text, "\n") || text == ""
	if trailingNL && len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	macAt := -1
	ipAt := -1
	for i, line := range lines {
		lineMAC, lineIP, ok := staticHost(line)
		if !ok {
			continue
		}
		if lineMAC == mac {
			macAt = i
		}
		if lineIP == ip {
			ipAt = i
		}
	}
	if ipAt >= 0 {
		return text, false
	}
	if macAt >= 0 {
		lines[macAt] = mac + "," + ip
	} else {
		lines = append(lines, mac+","+ip)
	}
	body := strings.Join(lines, "\n")
	if body != "" {
		body += "\n"
	}
	return body, true
}

func staticHost(line string) (mac, ip string, ok bool) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", "", false
	}
	line = strings.TrimPrefix(line, "dhcp-host=")
	for _, field := range strings.Split(line, ",") {
		field = strings.TrimSpace(field)
		if m, err := canonicalMAC(field); err == nil {
			mac = m
			continue
		}
		if addr, err := canonicalIPv4(field); err == nil {
			ip = addr
		}
	}
	if mac == "" || ip == "" {
		return "", "", false
	}
	return mac, ip, true
}

func writeStatic(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return os.WriteFile(path, data, 0o644)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Truncate(0); err != nil {
		return err
	}
	if _, err := f.WriteAt(data, 0); err != nil {
		return err
	}
	return nil
}
