package mpegts

import "testing"

func TestPatcherPTSAndDTS(t *testing.T) {
	p := NewPatcher()
	pkt := pesPacket(0x100, 3, 135000, 133000)
	p.PatchPacket(pkt, 90000)
	pos, hasDTS := pesPTSPos(pkt, 4)
	if pos != 13 || !hasDTS {
		t.Fatalf("pes loc=%d/%v", pos, hasDTS)
	}
	if got := readPTS(pkt[pos:]); got != 225000 {
		t.Fatalf("PTS=%d", got)
	}
	if got := readPTS(pkt[pos+5:]); got != 223000 {
		t.Fatalf("DTS=%d", got)
	}
}

func TestPatcherNegativeAndWrap(t *testing.T) {
	p := NewPatcher()
	pkt := pesPacket(0x100, 0, 90, 60)
	p.PatchPacket(pkt, -200)
	pos, _ := pesPTSPos(pkt, 4)
	if got := readPTS(pkt[pos:]); got != 90-200+1<<33 {
		t.Fatalf("PTS=%d", got)
	}
}

func TestPatcherPCR(t *testing.T) {
	p := NewPatcher()
	pkt := pcrPacket(0x100, 1, 1000, 5)
	p.PatchPacket(pkt, 500)
	b := pkt[6:12]
	base := int64(b[0])<<25 | int64(b[1])<<17 | int64(b[2])<<9 | int64(b[3])<<1 | int64(b[4]>>7)
	ext := int64(b[4]&1)<<8 | int64(b[5])
	if base != 1500 || ext != 5 {
		t.Fatalf("PCR=%d.%d", base, ext)
	}
}

func TestPatcherCCContinuesAcrossFiles(t *testing.T) {
	p := NewPatcher()
	for i, cc := range []byte{3, 4, 5} {
		pkt := pesPacket(0x100, cc, int64(1000+i), int64(1000+i))
		p.PatchPacket(pkt, 0)
		if got := pkt[3] & 0x0f; got != cc {
			t.Fatalf("file1 pkt %d CC=%d want %d", i, got, cc)
		}
	}
	for i, want := range []byte{6, 7} {
		pkt := pesPacket(0x100, byte(i), 1000, 1000)
		p.PatchPacket(pkt, 0)
		if got := pkt[3] & 0x0f; got != want {
			t.Fatalf("file2 pkt %d CC=%d want %d", i, got, want)
		}
	}
}

func TestPatcherLeavesNullPID(t *testing.T) {
	p := NewPatcher()
	pkt := make([]byte, PacketSize)
	pkt[0] = 0x47
	pkt[1] = 0x1f
	pkt[2] = 0xff
	pkt[3] = 0x10
	orig := append([]byte{}, pkt...)
	p.PatchPacket(pkt, 90000)
	if string(pkt) != string(orig) {
		t.Fatal("null packet changed")
	}
}
