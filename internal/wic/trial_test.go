package wic

import "testing"

// The tolerances the Windows codec is held to must be ones the Go codec
// itself meets with room to spare, and ones a wrongly drawn picture fails.
func TestTolerances(t *testing.T) {
	for _, size := range [][2]int{{160, 96}, {77, 31}, {1920, 64}, {64, 64}} {
		w, h := size[0], size[1]
		pic := testPicture(w, h)
		for _, q := range []int{60, 85} {
			back, err := goDecode(goEncode(pic, w, h, q), w, h)
			if err != nil {
				t.Fatal(err)
			}
			mean, worst := apart(back, pic)
			t.Logf("%dx%d q%d: off by %.2f on average, %d at worst", w, h, q, mean, worst)
			if mean > writeTolerance/2 {
				t.Errorf("%dx%d q%d: Go's own codec is off by %.2f, too near the limit of %.0f", w, h, q, mean, writeTolerance)
			}
			swapped := append([]byte(nil), back...)
			for i := 0; i+2 < len(swapped); i += 3 {
				swapped[i], swapped[i+2] = swapped[i+2], swapped[i]
			}
			if mean, _ := apart(swapped, pic); mean < writeTolerance*2 {
				t.Errorf("%dx%d: red and blue swapped is off by only %.2f", w, h, mean)
			}
			flipped := make([]byte, len(back))
			for y := 0; y < h; y++ {
				copy(flipped[y*w*3:(y+1)*w*3], back[(h-1-y)*w*3:(h-y)*w*3])
			}
			if mean, _ := apart(flipped, pic); mean < writeTolerance*2 {
				t.Errorf("%dx%d: upside down is off by only %.2f", w, h, mean)
			}
		}
	}
}
