package proto

import (
	"errors"
	"testing"
)

// Another JPEG codec is used when set, Go's does the work whenever it
// fails, and it is dropped after a run of failures.
func TestFastJPEG(t *testing.T) {
	defer SetFastJPEG(nil)
	const w, h = 64, 64
	fb := make([]byte, w*h*4)
	for i := range fb {
		fb[i] = byte(i*7 + i/97*13) // not flat: a "photograph"
	}
	r := Rect{0, 0, w, h}
	enc, plain := EncodeRect(fb, w, r, 80)
	if enc != EncJPEG {
		t.Fatalf("test picture was not sent as JPEG (%d)", enc)
	}

	encodes, decodes := 0, 0
	SetFastJPEG(&FastJPEG{
		Encode: func(bgr []byte, gw, gh, q int) ([]byte, error) {
			encodes++
			if gw != w || gh != h || q != 80 || len(bgr) < w*h*3 || bgr[0] != fb[0] || bgr[3] != fb[4] {
				t.Errorf("encoder given the wrong thing")
			}
			return []byte("made by the other codec"), nil
		},
		Decode: func(data, bgr []byte, gw, gh int) error {
			decodes++
			for i := 0; i < gw*gh*3; i++ {
				bgr[i] = 9
			}
			return nil
		},
	})
	if _, data := EncodeRect(fb, w, r, 80); string(data) != "made by the other codec" || encodes != 1 {
		t.Fatalf("other encoder not used")
	}
	out := make([]byte, w*h*4)
	if err := DecodeRect(EncJPEG, plain, r, out, w, h); err != nil || decodes != 1 || out[0] != 9 || out[3] != 255 {
		t.Fatalf("other decoder not used: %v", err)
	}

	// Failing: Go's codec does every area, and the other is given up.
	FastJPEGFailures.Store(0)
	SetFastJPEG(&FastJPEG{
		Encode: func([]byte, int, int, int) ([]byte, error) { return nil, errors.New("no") },
		Decode: func([]byte, []byte, int, int) error { return errors.New("no") },
	})
	for i := 0; i < 6; i++ {
		if _, data := EncodeRect(fb, w, r, 80); string(data) != string(plain) {
			t.Fatalf("Go's encoder did not take over")
		}
		if err := DecodeRect(EncJPEG, plain, r, out, w, h); err != nil || out[0] == 9 {
			t.Fatalf("Go's decoder did not take over: %v", err)
		}
	}
	if e, d := FastJPEGInUse(); e || d {
		t.Fatalf("failing codec still in use")
	}
	if n := FastJPEGFailures.Load(); n != 8 {
		t.Fatalf("%d failures counted, want 8", n)
	}
}
