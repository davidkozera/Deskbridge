// Package kms reads what a Linux computer is showing straight from its
// display hardware, for a computer with no desktop to ask.
//
// On a desktop, the program that draws the desktop can be asked for the
// picture. A Raspberry Pi running RetroPie has no such program: the game
// menu and each emulator draw to the display themselves, one at a time,
// through the kernel's display interface (called KMS). The kernel knows
// which piece of memory is on the screen at any moment, and lets a
// program with the right to (the system administrator's) look at it.
// That is what this does: it asks which picture each screen is showing,
// and copies it.
//
// It needs nothing from whatever is drawing, so it shows the game menu,
// any emulator, and the text console alike.
package kms

import "fmt"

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
