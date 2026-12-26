//go:build darwin

package avfoundation

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ebitengine/purego"
)

// writeTestMovie writes a tiny Motion-JPEG QuickTime file. It is built here
// rather than committed so the repository carries no binary, and it gives the
// darwin lane a real movie to decode.
func writeTestMovie(t *testing.T) string {
	t.Helper()
	const w, h, frames, scale, delta = 64, 48, 5, 600, 20

	var samples [][]byte
	for i := 0; i < frames; i++ {
		img := image.NewRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				img.Set(x, y, color.RGBA{uint8(x * 4), uint8(y * 5), uint8(i * 40), 255})
			}
		}
		var b bytes.Buffer
		if err := jpeg.Encode(&b, img, nil); err != nil {
			t.Fatal(err)
		}
		samples = append(samples, b.Bytes())
	}

	u16 := func(v ...uint16) []byte {
		var out []byte
		for _, x := range v {
			out = binary.BigEndian.AppendUint16(out, x)
		}
		return out
	}
	u32 := func(v ...uint32) []byte {
		var out []byte
		for _, x := range v {
			out = binary.BigEndian.AppendUint32(out, x)
		}
		return out
	}
	atom := func(name string, parts ...[]byte) []byte {
		body := bytes.Join(parts, nil)
		return bytes.Join([][]byte{u32(uint32(8 + len(body))), []byte(name), body}, nil)
	}
	matrix := u32(0x10000, 0, 0, 0, 0x10000, 0, 0, 0, 0x40000000)

	ftyp := atom("ftyp", []byte("qt  "), u32(0x200), []byte("qt  "))
	mdat := atom("mdat", samples...)
	var sizes []uint32
	for _, s := range samples {
		sizes = append(sizes, uint32(len(s)))
	}
	dur := uint32(frames * delta)

	entry := atom("jpeg",
		make([]byte, 6), u16(1), // reserved, data reference index
		u16(0, 0), u32(0, 0, 0), // version, revision, vendor, qualities
		u16(w, h), u32(0x480000, 0x480000, 0), u16(1),
		make([]byte, 32), u16(24, 0xffff))
	stbl := atom("stbl",
		atom("stsd", u32(0, 1), entry),
		atom("stts", u32(0, 1, frames, delta)),
		atom("stsc", u32(0, 1, 1, frames, 1)),
		atom("stsz", u32(0, 0, frames), u32(sizes...)),
		atom("stco", u32(0, 1, uint32(len(ftyp)+8))))
	minf := atom("minf",
		atom("vmhd", u32(1, 0, 0)),
		atom("hdlr", u32(0), []byte("dhlr"), []byte("url "), u32(0, 0, 0), []byte{0}),
		atom("dinf", atom("dref", u32(0, 1), atom("url ", u32(1)))),
		stbl)
	mdia := atom("mdia",
		atom("mdhd", u32(0, 0, 0, scale, dur), u16(0, 0)),
		atom("hdlr", u32(0), []byte("mhlr"), []byte("vide"), u32(0, 0, 0), []byte{0}),
		minf)
	trak := atom("trak",
		atom("tkhd", u32(7, 0, 0, 1, 0, dur, 0, 0), u16(0, 0, 0, 0), matrix, u32(w<<16, h<<16)),
		mdia)
	moov := atom("moov",
		atom("mvhd", u32(0, 0, 0, scale, dur, 0x10000), u16(0x100, 0), u32(0, 0), matrix,
			u32(0, 0, 0, 0, 0, 0, 2)),
		trak)

	path := filepath.Join(t.TempDir(), "tiny.mov")
	if err := os.WriteFile(path, bytes.Join([][]byte{ftyp, mdat, moov}, nil), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// mallocStats is malloc_statistics_t.
type mallocStats struct {
	blocksInUse   uint32
	sizeInUse     uintptr
	maxSizeInUse  uintptr
	sizeAllocated uintptr
}

// liveBlocks counts the blocks in use across every malloc zone, once the count
// has stopped falling: AVFoundation tears an asset down on its own queues.
func liveBlocks(t *testing.T) int {
	t.Helper()
	lib, err := purego.Dlopen(libSystem, purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		t.Fatal(err)
	}
	var statistics func(zone uintptr, stats *mallocStats)
	purego.RegisterLibFunc(&statistics, lib, "malloc_zone_statistics")

	best := int(^uint(0) >> 1)
	for still := 0; still < 5; {
		time.Sleep(100 * time.Millisecond)
		var s mallocStats
		statistics(0, &s) // a NULL zone sums all of them
		if n := int(s.blocksInUse); n < best {
			best, still = n, 0
		} else {
			still++
		}
	}
	return best
}

// TestOpenReadCloseDoesNotAccumulate is the regression test for the
// autorelease leak: NextFrame and Close ran without a pool on threads that
// never exit, so everything AVFoundation autoreleased there stayed alive and
// kept the whole asset graph with it.
func TestOpenReadCloseDoesNotAccumulate(t *testing.T) {
	path := writeTestMovie(t)
	cycle := func(n int) {
		for i := 0; i < n; i++ {
			r, err := Open(path)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			frames := 0
			for {
				f, err := r.NextFrame()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatalf("NextFrame: %v", err)
				}
				frames++
				f.Release()
			}
			if frames != 5 {
				t.Fatalf("decoded %d frames, want 5", frames)
			}
			if err := r.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}

	cycle(50) // one-time framework caches

	// A leak grows in every window; a cache that is still filling does not. The
	// verdict is therefore the smallest rate of several windows: one window
	// measured 25.6 on a virtualised CI Mac from code that measures under 3
	// elsewhere.
	const windows, n = 3, 100
	per := math.Inf(1)
	before := liveBlocks(t)
	for w := 0; w < windows; w++ {
		cycle(n)
		after := liveBlocks(t)
		rate := float64(after-before) / n
		t.Logf("window %d: live malloc blocks %d -> %d, %.1f per open/read/close", w, before, after, rate)
		per = min(per, rate)
		before = after
	}
	// One leaked asset graph is hundreds of blocks.
	if per > 20 {
		t.Errorf("at least %.1f malloc blocks retained per open/read/close in every window, want at most 20", per)
	}
}
