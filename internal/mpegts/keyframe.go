package mpegts

// HeaderCache remembers the last PAT and PMT so a joining client can start
// on a keyframe with decoder config.
type HeaderCache struct {
	pat []byte
	pmt []byte
}

// ChunkInfo describes a join point inside one fan-out chunk.
type ChunkInfo struct {
	KeyStart int    // offset of the keyframe packet, -1 if none
	Config   []byte // PAT+PMT for a new client
}

// Analyze finds H.264 IDR / random_access_indicator and records PAT/PMT.
func (h *HeaderCache) Analyze(chunk []byte) ChunkInfo {
	res := ChunkInfo{KeyStart: -1}
	videoStart := -1
	var videoPID uint16

	for off := 0; off+PacketSize <= len(chunk); off += PacketSize {
		pkt := chunk[off : off+PacketSize]
		if pkt[0] != 0x47 {
			continue
		}
		pid := PID(pkt)
		if pid == nullPID {
			continue
		}
		pusi := pkt[1]&0x40 != 0
		if !pusi {
			if videoStart >= 0 && pid == videoPID {
				if poff := PayloadOffset(pkt); poff >= 0 && hasIDR(pkt[poff:]) {
					return h.keyAt(res, videoStart)
				}
			}
			continue
		}
		poff := PayloadOffset(pkt)
		if poff < 0 {
			continue
		}
		payload := pkt[poff:]

		if pid == 0 {
			h.pat = append(h.pat[:0], pkt...)
			continue
		}
		if len(payload) >= 2 && int(payload[0])+1 < len(payload) && payload[1+int(payload[0])] == 0x02 {
			h.pmt = append(h.pmt[:0], pkt...)
			continue
		}
		if len(payload) >= 9 && payload[0] == 0 && payload[1] == 0 && payload[2] == 1 &&
			payload[3] >= 0xe0 && payload[3] <= 0xef {
			hdrLen := int(payload[8])
			nalStart := 9 + hdrLen
			if hasRAI(pkt) || (nalStart < len(payload) && hasIDR(payload[nalStart:])) {
				return h.keyAt(res, off)
			}
			videoStart = off
			videoPID = pid
			continue
		}
		if pid == videoPID {
			videoStart = -1
		}
	}
	return res
}

func (h *HeaderCache) keyAt(res ChunkInfo, off int) ChunkInfo {
	res.KeyStart = off
	if h.pat != nil {
		res.Config = append(res.Config, h.pat...)
	}
	if h.pmt != nil {
		res.Config = append(res.Config, h.pmt...)
	}
	return res
}

func hasRAI(pkt []byte) bool {
	if (pkt[3]>>4)&2 == 0 || pkt[4] < 1 {
		return false
	}
	return pkt[5]&0x40 != 0
}

func hasIDR(b []byte) bool {
	for i := 0; i+3 < len(b); i++ {
		if b[i] == 0 && b[i+1] == 0 && b[i+2] == 1 {
			if b[i+3]&0x1f == 5 {
				return true
			}
			i += 2
		}
	}
	return false
}
