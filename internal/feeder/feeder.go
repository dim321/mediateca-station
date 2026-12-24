package feeder

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"mediateca-station/internal/mpegts"
)

type PaceMode string

const (
	PaceRealtime PaceMode = "realtime"
	PaceMax      PaceMode = "max"
	startPTS              = int64(90000)
)

// Timeline is the continuous channel clock shared across clips.
type Timeline struct {
	Patcher      *mpegts.Patcher
	NextPTS      int64
	EpochStart   time.Time
	EpochBasePTS int64
}

func NewTimeline() *Timeline {
	return &Timeline{Patcher: mpegts.NewPatcher(), NextPTS: startPTS}
}

type Feeder struct {
	ChunkSize int
	Pace      PaceMode
}

func (f *Feeder) chunk() int {
	if f.ChunkSize <= 0 {
		return 18800
	}
	n := f.ChunkSize
	if n < mpegts.PacketSize {
		return mpegts.PacketSize
	}
	return (n / mpegts.PacketSize) * mpegts.PacketSize
}

func (f *Feeder) FeedFile(ctx context.Context, path string, dst io.Writer) error {
	return f.FeedFileDuration(ctx, path, dst, 0, nil)
}

// FeedFileDuration writes complete 188-byte packets. When tl is set, PTS/DTS/PCR
// and continuity counters continue the channel timeline and realtime pace follows PTS.
func (f *Feeder) FeedFileDuration(ctx context.Context, path string, dst io.Writer, duration time.Duration, tl *Timeline) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	size := info.Size()

	var delta int64
	fileStart := int64(0)
	span := duration
	var lastPTS int64
	havePTS := false
	if tl != nil {
		if tl.Patcher == nil {
			tl.Patcher = mpegts.NewPatcher()
		}
		if tl.NextPTS == 0 {
			tl.NextPTS = startPTS
		}
		fileStart = tl.NextPTS
		scan, serr := mpegts.ScanFile(path)
		if serr == nil && scan.OK {
			delta = fileStart - scan.FirstPTS
			if scan.LastPTS > scan.FirstPTS {
				ptsDur := time.Duration(scan.LastPTS-scan.FirstPTS+3600) * time.Second / 90000
				if span <= 0 || ptsDur > span {
					span = ptsDur
				}
			}
		}
	}

	buf := make([]byte, f.chunk())
	pending := make([]byte, 0, f.chunk()+mpegts.PacketSize)
	var written int64
	start := time.Now()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := file.Read(buf)
		if n > 0 {
			pending = append(pending, buf[:n]...)
			k := (len(pending) / mpegts.PacketSize) * mpegts.PacketSize
			if k > 0 {
				out := pending[:k]
				if tl != nil {
					for i := 0; i < k; i += mpegts.PacketSize {
						tl.Patcher.PatchPacket(out[i:i+mpegts.PacketSize], delta)
					}
					if pts, ok := mpegts.MaxPTS(out); ok {
						lastPTS = pts
						havePTS = true
					}
				}
				if _, err := dst.Write(out); err != nil {
					return err
				}
				written += int64(k)
				pending = append(pending[:0], pending[k:]...)
				if f.Pace != PaceMax {
					if err := f.pace(ctx, tl, fileStart, out, written, size, span, start); err != nil {
						return err
					}
				}
			}
		}
		if readErr == io.EOF {
			if tl != nil && havePTS {
				tl.NextPTS = lastPTS + 3600
			}
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

func (f *Feeder) pace(ctx context.Context, tl *Timeline, fileStart int64, chunk []byte, written, size int64, duration time.Duration, start time.Time) error {
	var expected time.Duration
	if tl != nil {
		if tl.EpochStart.IsZero() {
			tl.EpochStart = time.Now()
			tl.EpochBasePTS = fileStart
		}
		base := float64(fileStart-tl.EpochBasePTS) / 90000
		if maxPTS, ok := mpegts.MaxPTS(chunk); ok {
			rel := (maxPTS - fileStart) & ((1 << 33) - 1)
			expected = time.Duration((base + float64(rel)/90000) * float64(time.Second))
		} else if duration > 0 && size > 0 {
			expected = time.Duration(float64(duration) * float64(written) / float64(size))
		}
		elapsed := time.Since(tl.EpochStart)
		if expected > elapsed {
			return sleepCtx(ctx, expected-elapsed)
		}
		return nil
	}
	if duration > 0 && size > 0 {
		target := time.Duration(float64(duration) * float64(written) / float64(size))
		if sleep := target - time.Since(start); sleep > 0 {
			return sleepCtx(ctx, sleep)
		}
	}
	return nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	select {
	case <-ctx.Done():
		timer.Stop()
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// WriteNullPackets writes count MPEG-TS null packets (PID 0x1FFF).
func (f *Feeder) WriteNullPackets(dst io.Writer, count int) error {
	pkt := make([]byte, 188)
	pkt[0] = 0x47
	pkt[1] = 0x1f
	pkt[2] = 0xff
	pkt[3] = 0x10
	for i := 0; i < count; i++ {
		if _, err := dst.Write(pkt); err != nil {
			return fmt.Errorf("null packet: %w", err)
		}
	}
	return nil
}
