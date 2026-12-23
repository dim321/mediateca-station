package mpegts

// Patcher keeps continuity counters across files and shifts PTS/DTS/PCR.
type Patcher struct {
	ccLast map[uint16]byte
}

func NewPatcher() *Patcher {
	return &Patcher{ccLast: make(map[uint16]byte)}
}

// PatchPacket rewrites one 188-byte packet in place. delta is in 90 kHz ticks.
func (p *Patcher) PatchPacket(pkt []byte, delta int64) {
	if !ValidPacket(pkt) {
		return
	}
	pr := PID(pkt)
	if pr == nullPID {
		return
	}

	off := PayloadOffset(pkt)
	if off >= 0 {
		cur := pkt[3] & 0x0f
		last, ok := p.ccLast[pr]
		if !ok {
			p.ccLast[pr] = cur
		} else {
			next := (last + 1) & 0x0f
			pkt[3] = pkt[3]&0xf0 | next
			p.ccLast[pr] = next
		}

		if pkt[1]&0x40 != 0 {
			if pos, hasDTS := pesPTSPos(pkt, off); pos >= 0 {
				writePTS(pkt[pos:], (readPTS(pkt[pos:])+delta)&mask33)
				if hasDTS {
					writePTS(pkt[pos+5:], (readPTS(pkt[pos+5:])+delta)&mask33)
				}
			}
		}
	}

	patchPCR(pkt, delta)
}

func patchPCR(pkt []byte, delta int64) {
	if (pkt[3]>>4)&2 == 0 {
		return
	}
	if int(pkt[4]) < 7 || pkt[5]&0x10 == 0 {
		return
	}
	b := pkt[6:12]
	base := int64(b[0])<<25 | int64(b[1])<<17 | int64(b[2])<<9 | int64(b[3])<<1 | int64(b[4]>>7)
	ext := int64(b[4]&1)<<8 | int64(b[5])
	base = (base + delta) & mask33
	b[0] = byte(base >> 25)
	b[1] = byte(base >> 17)
	b[2] = byte(base >> 9)
	b[3] = byte(base >> 1)
	b[4] = byte((base&1)<<7) | 0x7e | byte(ext>>8)
	b[5] = byte(ext)
}
