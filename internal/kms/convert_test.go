package kms

import (
	"bytes"
	"testing"
	"unsafe"
)

func TestConvert(t *testing.T) {
	const w, h, pitch = 3, 2, 16 // rows longer than the picture is wide, as displays have them
	// XRGB: blue, green, red, anything.
	src := make([]byte, h*pitch)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			o := y*pitch + x*4
			src[o], src[o+1], src[o+2], src[o+3] = byte(10+x), byte(20+y), byte(30+x+y), 7
		}
		for i := w * 4; i < pitch; i++ {
			src[y*pitch+i] = 0xEE // the gap at the end of a row must not be taken
		}
	}
	dst := make([]byte, w*h*4)
	if err := Convert(dst, src, w, h, pitch, FormatXRGB8888); err != nil {
		t.Fatal(err)
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			o := (y*w + x) * 4
			if dst[o] != byte(10+x) || dst[o+1] != byte(20+y) || dst[o+2] != byte(30+x+y) || dst[o+3] != 255 {
				t.Fatalf("XRGB pixel %d,%d came out %v", x, y, dst[o:o+4])
			}
		}
	}
	// XBGR: red and blue the other way about.
	if err := Convert(dst, src, w, h, pitch, FormatABGR8888); err != nil {
		t.Fatal(err)
	}
	if dst[0] != 30 || dst[1] != 20 || dst[2] != 10 || dst[3] != 255 {
		t.Fatalf("XBGR pixel came out %v", dst[:4])
	}
	// 16 bits: full red, full green, full blue, white.
	px := []uint16{0xF800, 0x07E0, 0x001F, 0xFFFF}
	s16 := make([]byte, 8)
	for i, v := range px {
		s16[i*2], s16[i*2+1] = byte(v), byte(v>>8)
	}
	d16 := make([]byte, 16)
	if err := Convert(d16, s16, 4, 1, 8, FormatRGB565); err != nil {
		t.Fatal(err)
	}
	want := []byte{0, 0, 255, 255, 0, 255, 0, 255, 255, 0, 0, 255, 255, 255, 255, 255}
	for i := range want {
		if d16[i] != want[i] {
			t.Fatalf("16-bit pixels came out %v, want %v", d16, want)
		}
	}
	// What cannot be read, and what does not fit, is refused.
	if Convert(dst, src, w, h, pitch, 0x3231564e) == nil { // "NV12"
		t.Error("read a layout it cannot read")
	}
	if Convert(dst[:5], src, w, h, pitch, FormatXRGB8888) == nil || Convert(dst, src[:10], w, h, pitch, FormatXRGB8888) == nil || Convert(dst, src, w, h, 8, FormatXRGB8888) == nil {
		t.Error("accepted a picture that does not fit")
	}
	if FormatName(FormatXRGB8888) != "XR24" || FormatName(FormatRGB565) != "RG16" {
		t.Error("format names")
	}
}

// The kernel's layouts, by size: a wrong size here would send the kernel
// reading the wrong memory.
func TestLayouts(t *testing.T) {
	for name, got := range sizes() {
		if got[0] != got[1] {
			t.Errorf("%s is %d bytes, the kernel's is %d", name, got[0], got[1])
		}
	}
}

var _ = unsafe.Sizeof(0)

// Converting with several cores at once gives exactly what one gives,
// for every layout, with rows longer than the picture is wide, and for
// heights that do not divide evenly.
func TestConvertFast(t *testing.T) {
	for _, format := range []uint32{FormatXRGB8888, FormatARGB8888, FormatXBGR8888, FormatABGR8888, FormatRGB565} {
		for _, size := range [][2]int{{1920, 1080}, {1281, 721}, {640, 479}, {513, 513}} {
			w, h := size[0], size[1]
			bpp := 4
			if format == FormatRGB565 {
				bpp = 2
			}
			pitch := w*bpp + 12
			src := make([]byte, (h-1)*pitch+w*bpp)
			for i := range src {
				src[i] = byte(i*7 + i>>9)
			}
			one, fast := make([]byte, w*h*4), make([]byte, w*h*4)
			if err := Convert(one, src, w, h, pitch, format); err != nil {
				t.Fatal(err)
			}
			if err := ConvertFast(fast, src, w, h, pitch, format); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(one, fast) {
				t.Fatalf("%s at %dx%d: several cores gave a different picture", FormatName(format), w, h)
			}
		}
	}
	// What does not fit is refused, not read past its end.
	if ConvertFast(make([]byte, 1920*1080*4), make([]byte, 100), 1920, 1080, 7680, FormatXRGB8888) == nil {
		t.Fatal("a picture too small for its size was accepted")
	}
	if ConvertFast(make([]byte, 1920*1080*4), make([]byte, 1920*1080*4), 1920, 1080, 7680, 0x12345678) == nil {
		t.Fatal("a layout not known was accepted")
	}
}

// truth is what a picture read whole, the slow sure way, looks like.
func truth(src []byte, w, h, pitch int, format uint32, step int) []byte {
	fullW, fullH := (w-1)*step+1, (h-1)*step+1
	whole := make([]byte, fullW*fullH*4)
	if err := Convert(whole, src, fullW, fullH, pitch, format); err != nil {
		panic(err)
	}
	out := make([]byte, w*h*4)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			copy(out[(y*w+x)*4:(y*w+x)*4+4], whole[((y*step)*fullW+x*step)*4:])
		}
	}
	return out
}

// Reading only what changed gives the picture that reading everything
// gives: at once when told to read in full, at once for anything that
// touches a row looked at, and within one turn of the rows looked at for
// the smallest change anywhere. At full and at half size, for every
// layout.
func TestReadChanged(t *testing.T) {
	for _, format := range []uint32{FormatXRGB8888, FormatABGR8888, FormatRGB565} {
		for _, step := range []int{1, 2} {
			const srcW, srcH = 1283, 727 // (odd, so that halves and bands do not come out even)
			bpp := 4
			if format == FormatRGB565 {
				bpp = 2
			}
			pitch := srcW*bpp + 20
			src := make([]byte, (srcH-1)*pitch+srcW*bpp)
			for i := range src {
				src[i] = byte(i*13 + i>>7)
			}
			w, h := srcW/step, srcH/step
			if !Fits(len(src), w, h, pitch, format, step) {
				t.Fatal("the test's own picture does not fit")
			}
			if Fits(len(src)-1, srcW, srcH, pitch, format, 1) || Fits(len(src), srcW+1, srcH, pitch, format, 1) || Fits(len(src), srcW, srcH+1, pitch, format, 1) {
				t.Fatal("a picture that runs past its memory was said to fit")
			}
			// The first read: everything, and all of it new.
			first := make([]byte, w*h*4)
			spans := ReadChanged(first, nil, src, w, h, pitch, format, step, 0, false)
			if !bytes.Equal(first, truth(src, w, h, pitch, format, step)) {
				t.Fatalf("%s step %d: the first read is not the picture", FormatName(format), step)
			}
			if len(spans) != 1 || spans[0] != (Span{0, h}) {
				t.Fatalf("the first read says %v changed, not all of it", spans)
			}
			// Nothing changed: nothing read as changed, the same picture.
			same := make([]byte, w*h*4)
			if spans := ReadChanged(same, first, src, w, h, pitch, format, step, 3, false); len(spans) != 0 || !bytes.Equal(same, first) {
				t.Fatalf("an unchanged picture read as changed: %v", spans)
			}
			// One pixel changes, in a row of the display that the picture
			// takes. Reading in full sees it at once, in its band alone.
			px := ((300*step)*pitch + (500*step)*bpp)
			src[px] ^= 0xFF
			src[px+1] ^= 0x0F
			want := truth(src, w, h, pitch, format, step)
			full := make([]byte, w*h*4)
			spans = ReadChanged(full, first, src, w, h, pitch, format, step, 0, true)
			if !bytes.Equal(full, want) || len(spans) != 1 || spans[0] != (Span{296, 304}) {
				t.Fatalf("%s step %d: read in full, a changed pixel gave %v", FormatName(format), step, spans)
			}
			// Looking at one row in eight, it is seen within eight reads,
			// and never is anything but the old picture or the new given.
			prev, seen := first, -1
			for phase := 0; phase < bandRows; phase++ {
				got := make([]byte, w*h*4)
				spans := ReadChanged(got, prev, src, w, h, pitch, format, step, phase, false)
				switch {
				case bytes.Equal(got, want):
					if seen < 0 {
						seen = phase
						if len(spans) != 1 || spans[0] != (Span{296, 304}) {
							t.Fatalf("seen at phase %d, but said to be %v", phase, spans)
						}
					} else if len(spans) != 0 {
						t.Fatalf("already seen, yet %v read as changed at phase %d", spans, phase)
					}
				case bytes.Equal(got, first) && seen < 0:
					if len(spans) != 0 {
						t.Fatalf("not seen, yet %v read as changed", spans)
					}
				default:
					t.Fatalf("%s step %d phase %d: a picture that is neither the old nor the new", FormatName(format), step, phase)
				}
				prev = got
			}
			if seen != 300%bandRows {
				t.Fatalf("the changed pixel in row 300 was seen at phase %d", seen)
			}
			// A big change is seen whole at once, whichever rows are looked at.
			for i := 100 * step * pitch; i < 320*step*pitch; i++ {
				src[i] += 91
			}
			want = truth(src, w, h, pitch, format, step)
			got := make([]byte, w*h*4)
			spans = ReadChanged(got, prev, src, w, h, pitch, format, step, 5, false)
			if !bytes.Equal(got, want) || len(spans) != 1 || spans[0].From > 100 || spans[0].To < 320 {
				t.Fatalf("%s step %d: a change of 220 rows read as %v", FormatName(format), step, spans)
			}
			// A picture before of another size counts as none.
			if spans := ReadChanged(got, make([]byte, 16), src, w, h, pitch, format, step, 0, false); len(spans) != 1 || spans[0] != (Span{0, h}) {
				t.Fatalf("with a picture before of the wrong size: %v", spans)
			}
		}
	}
}
