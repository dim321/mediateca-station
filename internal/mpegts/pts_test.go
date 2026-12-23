package mpegts

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func encPTS(v int64) []byte {
	b := make([]byte, 5)
	b[0] = 0x21 | byte((v>>30)&7)<<1
	b[1] = byte(v >> 22)
	b[2] = byte((v>>15)&0x7f)<<1 | 1
	b[3] = byte(v >> 7)
	b[4] = byte(v&0x7f)<<1 | 1
	return b
}

func pesPacket(pr uint16, cc byte, pts, dts int64) []byte {
	pkt := make([]byte, PacketSize)
	pkt[0] = 0x47
	pkt[1] = 0x40 | byte(pr>>8)
	pkt[2] = byte(pr)
	pkt[3] = 0x10 | (cc & 0x0f)
	p := pkt[4:]
	p[0], p[1], p[2] = 0, 0, 1
	p[3] = 0xe0
	p[6] = 0x80
	p[7] = 0xc0
	p[8] = 10
	copy(p[9:14], encPTS(pts))
	copy(p[14:19], encPTS(dts))
	return pkt
}

func pcrPacket(pr uint16, cc byte, base int64, ext int) []byte {
	pkt := make([]byte, PacketSize)
	pkt[0] = 0x47
	pkt[1] = 0x40 | byte(pr>>8)
	pkt[2] = byte(pr)
	pkt[3] = 0x30 | (cc & 0x0f)
	pkt[4] = 7
	pkt[5] = 0x10
	pkt[6] = byte(base >> 25)
	pkt[7] = byte(base >> 17)
	pkt[8] = byte(base >> 9)
	pkt[9] = byte(base >> 1)
	pkt[10] = byte((base&1)<<7) | 0x7e | byte(ext>>8)
	pkt[11] = byte(ext)
	return pkt
}

func TestScanReader(t *testing.T) {
	var buf bytes.Buffer
	buf.Write(pesPacket(0x100, 0, 90000, 90000))
	buf.Write(pesPacket(0x100, 1, 180000, 180000))
	info, err := ScanReader(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if !info.OK || info.FirstPTS != 90000 || info.LastPTS != 180000 {
		t.Fatalf("info=%+v", info)
	}
}

func TestMaxPTS(t *testing.T) {
	var buf bytes.Buffer
	buf.Write(pesPacket(0x100, 0, 90000, 90000))
	buf.Write(pesPacket(0x100, 1, 180000, 180000))
	if got, ok := MaxPTS(buf.Bytes()); !ok || got != 180000 {
		t.Fatalf("MaxPTS=%d ok=%v", got, ok)
	}
}

func TestScanFileCache(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "clip.ts")
	var buf bytes.Buffer
	buf.Write(pesPacket(0x100, 0, 90000, 90000))
	buf.Write(pesPacket(0x100, 1, 180000, 180000))
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	first, err := ScanFile(path)
	if err != nil {
		t.Fatal(err)
	}
	second, err := ScanFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if first != second || !first.OK || first.FirstPTS != 90000 {
		t.Fatalf("first=%+v second=%+v", first, second)
	}
}
