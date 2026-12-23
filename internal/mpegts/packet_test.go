package mpegts

import "testing"

func TestValidPacketAndPID(t *testing.T) {
	pkt := make([]byte, PacketSize)
	pkt[0] = 0x47
	pkt[1] = 0x41
	pkt[2] = 0x00
	if !ValidPacket(pkt) {
		t.Fatal("expected valid packet")
	}
	if PID(pkt) != 0x100 {
		t.Fatalf("pid=%d", PID(pkt))
	}
	if PayloadOffset(func() []byte { pkt[3] = 0x10; return pkt }()) != 4 {
		t.Fatal("payload offset")
	}
	if ValidPacket(pkt[:10]) {
		t.Fatal("short packet")
	}
}
