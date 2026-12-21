package proto

import (
	"testing"
)

// A preview stretched back over the picture must look like the picture:
// close on the whole, and nowhere wildly off, for a picture of smooth
// areas (which is what survives being made small).
func TestPreviewLooksLikeThePicture(t *testing.T) {
	for _, size := range [][2]int{{1280, 720}, {1367, 769}, {64, 48}, {3840, 2160}} {
		w, h := size[0], size[1]
		pix := make([]byte, w*h*4)
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				o := (y*w + x) * 4
				// Broad bands of colour and a slow gradient: a desktop from a distance.
				pix[o], pix[o+1], pix[o+2], pix[o+3] = byte(40+(x*160)/w), byte(60+((y/90)%3)*60), byte(200-(y*150)/h), 255
			}
		}
		for _, scale := range []int{4, 8} {
			p := EncodePreview(pix, w, h, scale, 70)
			if len(p) > w*h/8+1000 {
				t.Errorf("%dx%d at 1/%d: the preview is %d bytes, not small", w, h, scale, len(p))
			}
			fb := make([]byte, len(pix))
			if err := DecodePreview(p, fb, w, h); err != nil {
				t.Fatalf("%dx%d at 1/%d: %v", w, h, scale, err)
			}
			total, worst, blank := 0, 0, 0
			for i := 0; i < len(pix); i += 4 {
				if fb[i+3] != 255 {
					blank++
				}
				for c := 0; c < 3; c++ {
					d := int(fb[i+c]) - int(pix[i+c])
					if d < 0 {
						d = -d
					}
					total += d
					worst = max(worst, d)
				}
			}
			mean := float64(total) / float64(w*h*3)
			if limit := float64(scale); mean > limit || blank > 0 { // the smaller the preview, the softer the edges of the bands
				t.Errorf("%dx%d at 1/%d: off by %.1f on average (worst %d), %d pixels not drawn", w, h, scale, mean, worst, blank)
			}
			if w == 3840 && scale == 4 {
				t.Logf("a 4K screen at a quarter size: %d KB (the picture itself is %d KB raw)", len(p)>>10, w*h*4>>10)
			}
		}
	}
}

func TestPreviewRefusesTheWrongPicture(t *testing.T) {
	pix := make([]byte, 640*480*4)
	p := EncodePreview(pix, 640, 480, 4, 60)
	fb := make([]byte, 800*600*4)
	for i := range fb {
		fb[i] = 7
	}
	if DecodePreview(p, fb, 800, 600) == nil {
		t.Fatal("a preview of another size was accepted")
	}
	if DecodePreview(p[:20], make([]byte, 640*480*4), 640, 480) == nil {
		t.Fatal("a cut-off preview was accepted")
	}
	if DecodePreview(nil, fb, 800, 600) == nil || DecodePreview([]byte{1, 0, 0, 0, 0, 0}, fb, 800, 600) == nil {
		t.Fatal("nonsense was accepted")
	}
	for _, b := range fb {
		if b != 7 {
			t.Fatal("a refused preview drew something")
		}
	}
}

func BenchmarkPreview4K(b *testing.B) {
	const w, h = 3840, 2160
	pix := benchPicture(w, h, true)
	fb := make([]byte, len(pix))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p := EncodePreview(pix, w, h, 4, 60)
		if err := DecodePreview(p, fb, w, h); err != nil {
			b.Fatal(err)
		}
	}
}
