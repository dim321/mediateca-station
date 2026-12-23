package mpegts

import "testing"

func pesNoIDR(pkt []byte, cc byte) {
	pkt[0] = 0x47
	pkt[1] = 0x41
	pkt[2] = 0x00
	pkt[3] = 0x10 | (cc & 0x0f)
	p := pkt[4:]
	p[0], p[1], p[2] = 0, 0, 1
	p[3] = 0xe0
	p[6] = 0x80
	p[9], p[10], p[11], p[12] = 0, 0, 1, 0x67
}

func TestKeyframeMissingIDR(t *testing.T) {
	chunk := make([]byte, PacketSize)
	pesNoIDR(chunk, 0)
	var h HeaderCache
	info := h.Analyze(chunk)
	if info.KeyStart != -1 {
		t.Fatalf("KeyStart=%d want -1", info.KeyStart)
	}
}

func TestKeyframePATPMTIDR(t *testing.T) {
	pat := make([]byte, PacketSize)
	pat[0], pat[1], pat[2], pat[3] = 0x47, 0x40, 0x00, 0x10
	pmt := make([]byte, PacketSize)
	pmt[0], pmt[1], pmt[2], pmt[3] = 0x47, 0x40, 0x10, 0x10
	pmt[4] = 0x00
	pmt[5] = 0x02
	pes := make([]byte, PacketSize)
	pes[0], pes[1], pes[2], pes[3] = 0x47, 0x41, 0x00, 0x10
	p := pes[4:]
	p[0], p[1], p[2], p[3] = 0, 0, 1, 0xe0
	p[9], p[10], p[11], p[12] = 0, 0, 1, 0x65
	chunk := append(append(append([]byte{}, pat...), pmt...), pes...)
	var h HeaderCache
	info := h.Analyze(chunk)
	if info.KeyStart != 2*PacketSize {
		t.Fatalf("KeyStart=%d", info.KeyStart)
	}
	if len(info.Config) != 2*PacketSize {
		t.Fatalf("config len=%d", len(info.Config))
	}
}

func TestKeyframeSplitIDR(t *testing.T) {
	chunk := make([]byte, 2*PacketSize)
	pesNoIDR(chunk[0:PacketSize], 0)
	cont := chunk[PacketSize : 2*PacketSize]
	cont[0], cont[1], cont[2], cont[3] = 0x47, 0x01, 0x00, 0x10
	cont[4], cont[5], cont[6], cont[7] = 0, 0, 1, 0x65
	var h HeaderCache
	info := h.Analyze(chunk)
	if info.KeyStart != 0 {
		t.Fatalf("KeyStart=%d want 0", info.KeyStart)
	}
}

func TestKeyframeByRAI(t *testing.T) {
	chunk := make([]byte, PacketSize)
	pkt := chunk
	pkt[0], pkt[1], pkt[2], pkt[3] = 0x47, 0x41, 0x00, 0x30
	pkt[4] = 1
	pkt[5] = 0x40
	p := pkt[6:]
	p[0], p[1], p[2], p[3] = 0, 0, 1, 0xe0
	p[9], p[10], p[11], p[12] = 0, 0, 1, 0x67
	var h HeaderCache
	info := h.Analyze(chunk)
	if info.KeyStart != 0 {
		t.Fatalf("KeyStart=%d want 0", info.KeyStart)
	}
}
