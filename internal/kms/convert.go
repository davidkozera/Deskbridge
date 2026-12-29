// Package kms reads what a Linux computer is showing straight from its
// display hardware, for a computer with no desktop to ask.
//
// On a desktop, the program that draws the desktop can be asked for the
// picture. A computer made only for games may have no such program, or one
// that cannot be asked: the game menu and each emulator draw to the
// display through the kernel's display interface (called KMS). The kernel knows
// which piece of memory is on the screen at any moment, and lets a
// program with the right to (the system administrator's) look at it.
// That is what this does: it asks which picture each screen is showing,
// and copies it.
//
// It needs nothing from whatever is drawing, so it shows the game menu,
// any emulator, and the text console alike.
package kms

import (
	"bytes"
	"fmt"
	"runtime"
	"sync"
)

// Pixel layouts this can read, by the four-letter codes the kernel uses.
// Each is 32 bits a pixel except the last.
const (
	FormatXRGB8888 = 0x34325258 // "XR24": blue, green, red, unused (the usual one)
	FormatARGB8888 = 0x34325241 // "AR24"
	FormatXBGR8888 = 0x34324258 // "XB24": red, green, blue, unused
	FormatABGR8888 = 0x34324241 // "AB24"
	FormatRGB565   = 0x36314752 // "RG16": 16 bits a pixel
)

// FormatName writes a pixel layout's code as its four letters.
func FormatName(f uint32) string {
	b := []byte{byte(f), byte(f >> 8), byte(f >> 16), byte(f >> 24)}
	for i, c := range b {
		if c < 32 || c > 126 {
			b[i] = '?'
		}
	}
	return string(b)
}

// Readable reports whether a pixel layout is one Convert can read.
func Readable(format uint32) bool {
	switch format {
	case FormatXRGB8888, FormatARGB8888, FormatXBGR8888, FormatABGR8888, FormatRGB565:
		return true
	}
	return false
}

// Convert copies a picture as the display holds it (src: rows of pitch
// bytes each, in the given layout) into dst as Deskbridge holds pictures:
// w*h pixels of blue, green, red and a byte that is always 255, with no
// gaps between rows.
func Convert(dst, src []byte, w, h, pitch int, format uint32) error {
	bpp := 4
	if format == FormatRGB565 {
		bpp = 2
	}
	if w <= 0 || h <= 0 || pitch < w*bpp || len(dst) < w*h*4 || len(src) < (h-1)*pitch+w*bpp {
		return fmt.Errorf("a picture of %dx%d with rows of %d bytes does not fit what was given (%d bytes in, %d out)", w, h, pitch, len(src), len(dst))
	}
	switch format {
	case FormatXRGB8888, FormatARGB8888:
		for y := 0; y < h; y++ {
			row := dst[y*w*4 : (y+1)*w*4]
			copy(row, src[y*pitch:y*pitch+w*4])
			for i := 3; i < len(row); i += 4 {
				row[i] = 255
			}
		}
	case FormatXBGR8888, FormatABGR8888:
		for y := 0; y < h; y++ {
			s, d := src[y*pitch:y*pitch+w*4], dst[y*w*4:(y+1)*w*4]
			for i := 0; i < len(d); i += 4 {
				d[i], d[i+1], d[i+2], d[i+3] = s[i+2], s[i+1], s[i], 255
			}
		}
	case FormatRGB565:
		for y := 0; y < h; y++ {
			s, d := src[y*pitch:y*pitch+w*2], dst[y*w*4:(y+1)*w*4]
			for x := 0; x < w; x++ {
				v := uint16(s[x*2]) | uint16(s[x*2+1])<<8
				r, g, b := byte(v>>11), byte(v>>5)&0x3F, byte(v)&0x1F
				// (The top bits are repeated at the bottom, so that
				// full white is full white.)
				d[x*4], d[x*4+1], d[x*4+2], d[x*4+3] = b<<3|b>>2, g<<2|g>>4, r<<3|r>>2, 255
			}
		}
	default:
		return fmt.Errorf("the display's pixels are laid out as %q, which this cannot read", FormatName(format))
	}
	return nil
}

// ConvertFast is Convert done by several processor cores at once, each
// taking a band of rows. A display's memory is slow to read (it is kept
// out of the processor's cache), and that reading, not the work on the
// pixels, is what copying a picture costs: cores reading side by side
// get through it several times quicker than one.
func ConvertFast(dst, src []byte, w, h, pitch int, format uint32) error {
	bands := min(runtime.NumCPU(), 4)
	if bands < 2 || w*h < 512*512 {
		return Convert(dst, src, w, h, pitch, format)
	}
	// Checked once for the whole, so that every band is known to fit.
	bpp := 4
	if format == FormatRGB565 {
		bpp = 2
	}
	if w <= 0 || h <= 0 || pitch < w*bpp || len(dst) < w*h*4 || len(src) < (h-1)*pitch+w*bpp || !Readable(format) {
		return Convert(dst, src, w, h, pitch, format) // (which says what is wrong)
	}
	var wg sync.WaitGroup
	for b := 0; b < bands; b++ {
		from, to := h*b/bands, h*(b+1)/bands
		wg.Add(1)
		go func() {
			defer wg.Done()
			Convert(dst[from*w*4:to*w*4], src[from*pitch:], w, to-from, pitch, format)
		}()
	}
	wg.Wait()
	return nil
}

// Reading only what changed.
//
// A display's memory is slow to read, so the less of a picture is read
// the better. ReadChanged makes the new picture from the one before it:
// it looks at one row in every band of bandRows, and only where that row
// differs from the picture before does it read the band; the rest is
// copied from the picture before, which is quick (that one is in ordinary
// memory). A change that misses the row looked at is not seen that time,
// so which row is looked at moves on with each call (phase), and the
// caller reads the whole picture once things go quiet (full); nothing is
// missed for longer than that.

const bandRows = 8

// Span is a run of rows, from From up to but not including To.
type Span struct{ From, To int }

// Fits reports whether display memory of the given length holds a picture
// that gives w by h pixels when every step-th pixel of every step-th row
// is taken.
func Fits(srcLen, w, h, pitch int, format uint32, step int) bool {
	bpp := 4
	if format == FormatRGB565 {
		bpp = 2
	}
	return w > 0 && h > 0 && step >= 1 && pitch > 0 && Readable(format) &&
		pitch >= ((w-1)*step+1)*bpp && srcLen >= (h-1)*step*pitch+((w-1)*step+1)*bpp
}

// row converts one row: w pixels into d, taking every step-th pixel of s,
// a row of the display's memory. scratch is room for a whole row of that
// memory (see rowBytes).
//
// The display's memory is read in one piece, into scratch, and the
// pixels are picked out of that. Reading it a pixel at a time is several
// times slower than copying a row of it whole, even a row of which only
// every second pixel is wanted: it is not memory the processor keeps a
// copy of, and each small read goes all the way out to it.
func row(d, s []byte, w int, format uint32, step int, scratch []byte) {
	if format == FormatXRGB8888 || format == FormatARGB8888 {
		if step == 1 {
			copy(d[:w*4], s[:w*4])
			for i := 3; i < w*4; i += 4 {
				d[i] = 255
			}
			return
		}
	}
	n := rowBytes(w, format, step)
	copy(scratch[:n], s[:n])
	s = scratch[:n]
	switch format {
	case FormatXRGB8888, FormatARGB8888:
		for x, o := 0, 0; x < w; x, o = x+1, o+step*4 {
			d[x*4], d[x*4+1], d[x*4+2], d[x*4+3] = s[o], s[o+1], s[o+2], 255
		}
	case FormatXBGR8888, FormatABGR8888:
		for x, o := 0, 0; x < w; x, o = x+1, o+step*4 {
			d[x*4], d[x*4+1], d[x*4+2], d[x*4+3] = s[o+2], s[o+1], s[o], 255
		}
	case FormatRGB565:
		for x, o := 0, 0; x < w; x, o = x+1, o+step*2 {
			v := uint16(s[o]) | uint16(s[o+1])<<8
			r, g, b := byte(v>>11), byte(v>>5)&0x3F, byte(v)&0x1F
			d[x*4], d[x*4+1], d[x*4+2], d[x*4+3] = b<<3|b>>2, g<<2|g>>4, r<<3|r>>2, 255
		}
	}
}

// rowBytes is how much of a row of the display's memory is read for w
// pixels at every step-th.
func rowBytes(w int, format uint32, step int) int {
	bpp := 4
	if format == FormatRGB565 {
		bpp = 2
	}
	return ((w-1)*step + 1) * bpp
}

// ReadChanged fills dst (w*h pixels) from display memory src, taking
// every step-th pixel of every step-th row, and returns the runs of rows
// that differ from prev, the picture before (nil, or of another size, if
// there is none: then everything is read and returned as changed). With
// full every row is read; otherwise only bands whose looked-at row
// differs. dst and prev must not be the same memory. The caller has
// checked Fits.
func ReadChanged(dst, prev, src []byte, w, h, pitch int, format uint32, step, phase int, full bool) []Span {
	if len(prev) != w*h*4 {
		prev, full = nil, true
	}
	bands := (h + bandRows - 1) / bandRows
	changed := make([]bool, bands)
	workers := min(runtime.NumCPU(), 4, bands)
	if w*h < 256*256 {
		workers = 1
	}
	var wg sync.WaitGroup
	for k := 0; k < workers; k++ {
		wg.Add(1)
		go func(k int) {
			defer wg.Done()
			scratch := make([]byte, rowBytes(w, format, step))
			for b := bands * k / workers; b < bands*(k+1)/workers; b++ {
				y0, y1 := b*bandRows, min((b+1)*bandRows, h)
				look := -1
				if !full {
					// The row looked at, read straight into its place.
					look = y0 + phase%(y1-y0)
					d := dst[look*w*4 : (look+1)*w*4]
					row(d, src[look*step*pitch:], w, format, step, scratch)
					if bytes.Equal(d, prev[look*w*4:(look+1)*w*4]) {
						copy(dst[y0*w*4:look*w*4], prev[y0*w*4:look*w*4])
						copy(dst[(look+1)*w*4:y1*w*4], prev[(look+1)*w*4:y1*w*4])
						continue
					}
				}
				for y := y0; y < y1; y++ {
					if y != look {
						row(dst[y*w*4:(y+1)*w*4], src[y*step*pitch:], w, format, step, scratch)
					}
				}
				changed[b] = prev == nil || !bytes.Equal(dst[y0*w*4:y1*w*4], prev[y0*w*4:y1*w*4])
			}
		}(k)
	}
	wg.Wait()
	var out []Span
	for b, c := range changed {
		if !c {
			continue
		}
		y0, y1 := b*bandRows, min((b+1)*bandRows, h)
		if n := len(out); n > 0 && out[n-1].To == y0 {
			out[n-1].To = y1
		} else {
			out = append(out, Span{y0, y1})
		}
	}
	return out
}
