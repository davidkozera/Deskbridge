package proto

import (
	"bytes"
	"compress/flate"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"sync"
	"sync/atomic"

	"github.com/klauspost/compress/zstd"
)

// Frames are 32-bit BGRA, top-down, stride = width*4 (a Windows DIB section).

type Rect struct{ X, Y, W, H int }

const (
	EncJPEG  = 0
	EncFlate = 1 // deflated BGR, lossless; used for text and flat UI
	EncZstd  = 2 // the same pixels compressed with Zstandard: smaller and about twice as quick both ways
)

// WithZstd, added to the quality given to EncodeRect, has text and flat
// areas compressed with Zstandard instead of deflate, for a client that
// says it can read that (CanZstd).
const WithZstd = 256

// CanZstd is the bit a client sets (with the Can values in proto.go) to
// say it can draw areas sent as EncZstd.
const CanZstd = 128

// One compressor and one decompressor serve everyone: both are made to be
// used from many goroutines at once. Areas are small, so they are told to
// keep little memory.
var (
	zstdOnce sync.Once
	zstdEnc  *zstd.Encoder
	zstdDec  *zstd.Decoder
)

func zstdReady() {
	zstdOnce.Do(func() {
		zstdEnc, _ = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithWindowSize(1<<20),
			zstd.WithLowerEncoderMem(true), zstd.WithEncoderCRC(false))
		zstdDec, _ = zstd.NewReader(nil, zstd.WithDecoderLowmem(true), zstd.WithDecoderMaxMemory(64<<20), zstd.WithDecoderMaxWindow(8<<20))
	})
}

// DirtyRects compares cur with prev in tile-sized blocks and returns the
// changed areas, merging neighbouring tiles in the same band. prev == nil
// means everything changed.
func DirtyRects(cur, prev []byte, w, h, tile int) []Rect {
	var out []Rect
	stride := w * 4
	for y := 0; y < h; y += tile {
		bh := min(tile, h-y)
		runStart := -1
		for x := 0; ; x += tile {
			dirty := false
			if x < w {
				bw := min(tile, w-x)
				if prev == nil {
					dirty = true
				} else {
					for r := y; r < y+bh; r++ {
						o := r*stride + x*4
						if !bytes.Equal(cur[o:o+bw*4], prev[o:o+bw*4]) {
							dirty = true
							break
						}
					}
				}
			}
			if dirty && runStart < 0 {
				runStart = x
			}
			if !dirty && runStart >= 0 {
				out = append(out, Rect{runStart, y, min(x, w) - runStart, bh})
				runStart = -1
			}
			if x >= w {
				break
			}
		}
	}
	return out
}

// DirtyRectsIn is DirtyRects for when it is known that nothing outside
// areas has changed since prev: only the tiles those touch are compared,
// which on a large screen with a small change is nearly all of the work
// saved. It gives what DirtyRects would, provided that is true.
func DirtyRectsIn(cur, prev []byte, w, h, tile int, areas []Rect) []Rect {
	if prev == nil || w <= 0 || h <= 0 {
		return DirtyRects(cur, prev, w, h, tile)
	}
	cols, rows := (w+tile-1)/tile, (h+tile-1)/tile
	look := make([]bool, cols*rows)
	any := false
	for _, a := range areas {
		x0, y0 := max(a.X, 0), max(a.Y, 0)
		x1, y1 := min(a.X+a.W, w), min(a.Y+a.H, h)
		if x1 <= x0 || y1 <= y0 {
			continue
		}
		for ty := y0 / tile; ty <= (y1-1)/tile; ty++ {
			for tx := x0 / tile; tx <= (x1-1)/tile; tx++ {
				look[ty*cols+tx] = true
			}
		}
		any = true
	}
	if !any {
		return nil
	}
	var out []Rect
	stride := w * 4
	for ty := 0; ty < rows; ty++ {
		y := ty * tile
		bh := min(tile, h-y)
		runStart := -1
		for tx := 0; tx <= cols; tx++ {
			x := tx * tile
			dirty := false
			if tx < cols && look[ty*cols+tx] {
				bw := min(tile, w-x)
				for r := y; r < y+bh; r++ {
					o := r*stride + x*4
					if !bytes.Equal(cur[o:o+bw*4], prev[o:o+bw*4]) {
						dirty = true
						break
					}
				}
			}
			if dirty && runStart < 0 {
				runStart = x
			}
			if !dirty && runStart >= 0 {
				out = append(out, Rect{runStart, y, min(x, w) - runStart, bh})
				runStart = -1
			}
		}
	}
	return out
}

var flateWriters = sync.Pool{New: func() any {
	fw, _ := flate.NewWriter(nil, flate.BestSpeed)
	return fw
}}

// looksFlat reports whether the area is mostly runs of identical pixels,
// which is what text and UI look like and photos and video do not.
var flateReaders = sync.Pool{New: func() any { return flate.NewReader(bytes.NewReader(nil)) }}

func looksFlat(fb []byte, fbW int, r Rect) bool {
	same, total := 0, 0
	for y := r.Y; y < r.Y+r.H; y += 2 {
		o := (y*fbW + r.X) * 4
		for x := 1; x < r.W; x++ {
			p := o + x*4
			if fb[p] == fb[p-4] && fb[p+1] == fb[p-3] && fb[p+2] == fb[p-2] {
				same++
			}
			total++
		}
	}
	return total == 0 || same*10 >= total*6
}

// FastJPEG is another JPEG codec to use in place of Go's: pictures are
// three bytes a pixel (blue, green, red). Either half may be missing.
type FastJPEG struct {
	Encode func(bgr []byte, w, h, quality int) ([]byte, error)
	Decode func(data, bgr []byte, w, h int) error

	failures atomic.Int32
}

var fastJPEG atomic.Pointer[FastJPEG]

// FastJPEGFailures is how many times the other codec has failed and Go's
// has done the work instead.
var FastJPEGFailures atomic.Int64

// SetFastJPEG has areas that are photographs encoded and decoded by f
// from now on (nil: by Go's codec, as at the start). Whenever f fails Go's
// codec does that area instead, and after a run of failures f is dropped.
func SetFastJPEG(f *FastJPEG) { fastJPEG.Store(f) }

// FastJPEGInUse reports which halves of another codec are in use.
func FastJPEGInUse() (encode, decode bool) {
	f := fastJPEG.Load()
	return f != nil && f.Encode != nil, f != nil && f.Decode != nil
}

func fastFailed(f *FastJPEG) {
	FastJPEGFailures.Add(1)
	if f.failures.Add(1) >= 8 {
		fastJPEG.CompareAndSwap(f, nil)
	}
}

func EncodeRect(fb []byte, fbW int, r Rect, quality int) (byte, []byte) {
	useZstd := quality&WithZstd != 0
	quality &= 0xFF
	var out bytes.Buffer
	if looksFlat(fb, fbW, r) {
		raw := Buffer(r.W * r.H * 3) // scratch, used again (see pool.go)
		defer Release(raw)
		i := 0
		for y := r.Y; y < r.Y+r.H; y++ {
			o := (y*fbW + r.X) * 4
			for x := 0; x < r.W; x++ {
				raw[i], raw[i+1], raw[i+2] = fb[o], fb[o+1], fb[o+2]
				i += 3
				o += 4
			}
		}
		if useZstd {
			zstdReady()
			return EncZstd, zstdEnc.EncodeAll(raw, make([]byte, 0, len(raw)/8))
		}
		fw := flateWriters.Get().(*flate.Writer)
		fw.Reset(&out)
		fw.Write(raw)
		fw.Close()
		flateWriters.Put(fw)
		return EncFlate, out.Bytes()
	}
	if fast := fastJPEG.Load(); fast != nil && fast.Encode != nil {
		// The system's own codec, where it has been tried and found
		// right and quicker (see SetFastJPEG). Anything it cannot do
		// falls through to the codec below.
		bgr := Buffer(r.W * r.H * 3)
		i := 0
		for y := r.Y; y < r.Y+r.H; y++ {
			o := (y*fbW + r.X) * 4
			for x := 0; x < r.W; x++ {
				bgr[i], bgr[i+1], bgr[i+2] = fb[o], fb[o+1], fb[o+2]
				i += 3
				o += 4
			}
		}
		data, err := fast.Encode(bgr, r.W, r.H, quality)
		Release(bgr)
		if err == nil && len(data) > 0 {
			return EncJPEG, data
		}
		fastFailed(fast)
	}
	pix := Buffer(r.W * r.H * 4) // scratch, used again
	defer Release(pix)
	img := &image.RGBA{Pix: pix, Stride: r.W * 4, Rect: image.Rect(0, 0, r.W, r.H)}
	i := 0
	for y := r.Y; y < r.Y+r.H; y++ {
		o := (y*fbW + r.X) * 4
		for x := 0; x < r.W; x++ {
			img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = fb[o+2], fb[o+1], fb[o], 255
			i += 4
			o += 4
		}
	}
	jpeg.Encode(&out, img, &jpeg.Options{Quality: quality})
	return EncJPEG, out.Bytes()
}

// DecodeRect writes the decoded area into fb. Callers may decode disjoint
// rects concurrently.
// drawBGR puts an area's pixels (three bytes each) into the picture.
func drawBGR(raw []byte, r Rect, fb []byte, fbW int) error {
	i := 0
	for y := r.Y; y < r.Y+r.H; y++ {
		o := (y*fbW + r.X) * 4
		for x := 0; x < r.W; x++ {
			fb[o], fb[o+1], fb[o+2], fb[o+3] = raw[i], raw[i+1], raw[i+2], 255
			i += 3
			o += 4
		}
	}
	return nil
}

func DecodeRect(enc byte, data []byte, r Rect, fb []byte, fbW, fbH int) error {
	if r.W <= 0 || r.H <= 0 || r.X < 0 || r.Y < 0 || r.X+r.W > fbW || r.Y+r.H > fbH {
		return errors.New("rect out of bounds")
	}
	switch enc {
	case EncFlate, EncZstd:
		raw := Buffer(r.W * r.H * 3)
		defer Release(raw)
		if enc == EncZstd {
			zstdReady()
			got, err := zstdDec.DecodeAll(data, raw[:0])
			if err != nil {
				return err
			}
			if len(got) != len(raw) {
				return errors.New("zstd area of the wrong size")
			}
			if &got[0] != &raw[0] {
				copy(raw, got) // (it outgrew the room given and moved; it fits all the same)
			}
			return drawBGR(raw, r, fb, fbW)
		}
		// The reader carries a good deal of working memory of its own:
		// that is used again too.
		fr := flateReaders.Get().(io.ReadCloser)
		fr.(flate.Resetter).Reset(bytes.NewReader(data), nil)
		_, err := io.ReadFull(fr, raw)
		flateReaders.Put(fr)
		if err != nil {
			return err
		}
		return drawBGR(raw, r, fb, fbW)
	case EncJPEG:
		if fast := fastJPEG.Load(); fast != nil && fast.Decode != nil {
			bgr := Buffer(r.W * r.H * 3)
			err := fast.Decode(data, bgr, r.W, r.H)
			if err == nil {
				drawBGR(bgr, r, fb, fbW)
				Release(bgr)
				return nil
			}
			Release(bgr)
			fastFailed(fast) // and the codec below has its turn
		}
		img, err := jpeg.Decode(bytes.NewReader(data))
		if err != nil {
			return err
		}
		b := img.Bounds()
		if b.Dx() != r.W || b.Dy() != r.H {
			return errors.New("jpeg size mismatch")
		}
		if yc, ok := img.(*image.YCbCr); ok {
			// Nearly every picture comes out in this form. Converting
			// it directly is several times quicker than asking for one
			// pixel at a time below, and gives the very same result.
			for y := 0; y < r.H; y++ {
				o := ((r.Y+y)*fbW + r.X) * 4
				yi := yc.YOffset(b.Min.X, b.Min.Y+y)
				for x := 0; x < r.W; x++ {
					ci := yc.COffset(b.Min.X+x, b.Min.Y+y)
					cr, cg, cb := color.YCbCrToRGB(yc.Y[yi+x], yc.Cb[ci], yc.Cr[ci])
					fb[o], fb[o+1], fb[o+2], fb[o+3] = cb, cg, cr, 255
					o += 4
				}
			}
			return nil
		}
		for y := 0; y < r.H; y++ {
			o := ((r.Y+y)*fbW + r.X) * 4
			for x := 0; x < r.W; x++ {
				cr, cg, cb, _ := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
				fb[o], fb[o+1], fb[o+2], fb[o+3] = byte(cb>>8), byte(cg>>8), byte(cr>>8), 255
				o += 4
			}
		}
		return nil
	}
	return errors.New("unknown encoding")
}
