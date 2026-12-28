package kms

import (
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
