package mpegts

const (
	PacketSize = 188
	nullPID    = 0x1FFF
	mask33     = (1 << 33) - 1
)

// ValidPacket reports a 188-byte MPEG-TS packet with sync byte 0x47.
func ValidPacket(pkt []byte) bool {
	return len(pkt) == PacketSize && pkt[0] == 0x47
}

// PID returns the 13-bit packet identifier. Callers must pass a valid packet.
func PID(pkt []byte) uint16 {
	return uint16(pkt[1]&0x1f)<<8 | uint16(pkt[2])
}

// PayloadOffset returns the payload start, or -1 when the packet has no payload.
func PayloadOffset(pkt []byte) int {
	if !ValidPacket(pkt) {
		return -1
	}
	afc := (pkt[3] >> 4) & 3
	if afc == 1 {
		return 4
	}
	if afc == 3 {
		off := 5 + int(pkt[4])
		if off < PacketSize {
			return off
		}
	}
	return -1
}
