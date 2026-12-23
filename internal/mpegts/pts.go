package mpegts

import (
	"io"
	"os"
	"sync"
)

// Info is the PTS span of a file in 90 kHz ticks.
type Info struct {
	FirstPTS int64
	LastPTS  int64
	OK       bool
}

func readPTS(b []byte) int64 {
	return (int64(b[0]>>1)&7)<<30 |
		int64(b[1])<<22 |
		int64(b[2]>>1)<<15 |
		int64(b[3])<<7 |
		int64(b[4]>>1)
}

func writePTS(b []byte, v int64) {
	prefix := b[0] & 0xf0
	b[0] = prefix | byte((v>>30)&7)<<1 | 1
	b[1] = byte(v >> 22)
	b[2] = byte((v>>15)&0x7f)<<1 | 1
	b[3] = byte(v >> 7)
	b[4] = byte(v&0x7f)<<1 | 1
}

func pesPTSPos(pkt []byte, off int) (int, bool) {
	if off < 0 || off+14 > PacketSize {
		return -1, false
	}
	p := pkt[off:]
	if p[0] != 0 || p[1] != 0 || p[2] != 1 {
		return -1, false
	}
	switch p[3] {
	case 0xBC, 0xBE, 0xBF, 0xF0, 0xF1, 0xF2, 0xF8, 0xFF:
		return -1, false
	}
	flags := p[7] >> 6
	switch flags {
	case 2:
		return off + 9, false
	case 3:
		return off + 9, off+14+5 <= PacketSize
	}
	return -1, false
}

// ScanReader finds min and max PTS among PES headers.
func ScanReader(r io.Reader) (Info, error) {
	readBuf := make([]byte, PacketSize*256)
	work := make([]byte, PacketSize*256+PacketSize)
	carry := make([]byte, 0, PacketSize)
	var info Info
	var bmin, bmax int64

	for {
		n, err := r.Read(readBuf)
		if n > 0 {
			copy(work, carry)
			copy(work[len(carry):], readBuf[:n])
			data := work[:len(carry)+n]
			for len(data) >= PacketSize {
				pkt := data[:PacketSize]
				if pkt[0] == 0x47 {
					if pkt[1]&0x40 != 0 && PID(pkt) != nullPID {
						if off := PayloadOffset(pkt); off >= 0 {
							if pos, _ := pesPTSPos(pkt, off); pos >= 0 {
								v := readPTS(pkt[pos:])
								if !info.OK || v < bmin {
									bmin = v
								}
								if !info.OK || v > bmax {
									bmax = v
								}
								info.OK = true
							}
						}
					}
					data = data[PacketSize:]
					continue
				}
				data = data[1:]
			}
			carry = append(carry[:0], data...)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return info, err
		}
	}
	info.FirstPTS = bmin
	info.LastPTS = bmax
	return info, nil
}

// MaxPTS returns the highest PES PTS in data.
func MaxPTS(data []byte) (int64, bool) {
	var max int64
	found := false
	for off := 0; off+PacketSize <= len(data); off += PacketSize {
		pkt := data[off : off+PacketSize]
		if pkt[0] != 0x47 || pkt[1]&0x40 == 0 || PID(pkt) == nullPID {
			continue
		}
		po := PayloadOffset(pkt)
		if po < 0 {
			continue
		}
		if pos, _ := pesPTSPos(pkt, po); pos >= 0 {
			v := readPTS(pkt[pos:])
			if !found || v > max {
				max = v
				found = true
			}
		}
	}
	return max, found
}

type cacheKey struct {
	path  string
	size  int64
	mtime int64
}

var (
	cacheMu sync.Mutex
	cache   = make(map[cacheKey]Info)
)

// ScanFile scans path and caches the result by path+size+mtime.
func ScanFile(path string) (Info, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return Info{}, err
	}
	key := cacheKey{path, fi.Size(), fi.ModTime().UnixNano()}
	cacheMu.Lock()
	if info, ok := cache[key]; ok {
		cacheMu.Unlock()
		return info, nil
	}
	cacheMu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		return Info{}, err
	}
	defer f.Close()
	info, err := ScanReader(f)
	if err != nil {
		return info, err
	}
	cacheMu.Lock()
	cache[key] = info
	cacheMu.Unlock()
	return info, nil
}
