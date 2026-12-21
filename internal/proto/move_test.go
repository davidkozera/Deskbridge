package proto

import (
	"bytes"
	"image/jpeg"
	"math/rand"
	"testing"
)

// page makes a picture that looks like a page of text: rows that differ
// from one another, with blank rows between, as real pages have.
func page(rng *rand.Rand, w, h int) []byte {
	pix := make([]byte, w*h*4)
	for y := 0; y < h; y++ {
		row := pix[y*w*4 : (y+1)*w*4]
		if y%19 < 5 { // the gap between lines
			for i := range row {
				row[i] = 0xFF
			}
			continue
		}
		rng.Read(row)
	}
	return pix
}

func changedArea(cur, prev []byte, w, h int) int {
	n := 0
	for _, r := range DirtyRects(cur, prev, w, h, 64) {
		n += r.W * r.H
	}
	return n
}

func TestApplyMoveOverlapping(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	for round := 0; round < 300; round++ {
		w, h := 20+rng.Intn(60), 20+rng.Intn(60)
		pix := make([]byte, w*h*4)
		rng.Read(pix)
		m := Move{W: 1 + rng.Intn(w), H: 1 + rng.Intn(h)}
		m.SX, m.SY = rng.Intn(w-m.W+1), rng.Intn(h-m.H+1)
		m.DX, m.DY = rng.Intn(w-m.W+1), rng.Intn(h-m.H+1)
		// The plain way: copy the source out first, then put it down.
		want := append([]byte(nil), pix...)
		for y := 0; y < m.H; y++ {
			copy(want[((m.DY+y)*w+m.DX)*4:], pix[((m.SY+y)*w+m.SX)*4:((m.SY+y)*w+m.SX+m.W)*4])
		}
		if !ApplyMove(pix, w, h, m) || !bytes.Equal(pix, want) {
			t.Fatalf("round %d: %+v on %dx%d gave the wrong picture", round, m, w, h)
		}
		if got, ok := DecodeMove(m.Encode()); !ok || got != m {
			t.Fatalf("round trip of %+v gave %+v", m, got)
		}
	}
	if ApplyMove(make([]byte, 64), 4, 4, Move{SX: 2, W: 3, H: 1}) {
		t.Fatal("a move that leaves the picture must be refused")
	}
}

func TestScrollFound(t *testing.T) {
	rng := rand.New(rand.NewSource(5))
	const w, h = 1280, 900
	for _, dy := range []int{-3, -40, -300, 57, 120, 411} {
		long := page(rng, w, h+1000)
		at := 500
		view := func(top int) []byte {
			pix := make([]byte, w*h*4)
			copy(pix, long[top*w*4:(top+h)*w*4])
			// A bar across the top that stays where it is, and a side
			// panel that never changes.
			for y := 0; y < 64; y++ {
				for i := y * w * 4; i < (y+1)*w*4; i++ {
					pix[i] = 0x30
				}
			}
			for y := 0; y < h; y++ {
				for i := (y*w + w - 128) * 4; i < (y+1)*w*4; i++ {
					pix[i] = 0x60
				}
			}
			return pix
		}
		prev, cur := view(at), view(at-dy)
		before := changedArea(cur, prev, w, h)
		var s Scroll
		m, ok := s.Find(cur, prev, w, h, DirtyRects(cur, prev, w, h, 64))
		if !ok {
			t.Fatalf("scroll by %d was not found", dy)
		}
		if m.DY-m.SY != dy || m.DX != m.SX {
			t.Fatalf("scroll by %d was taken for %+v", dy, m)
		}
		if !ApplyMove(prev, w, h, m) {
			t.Fatalf("move %+v does not fit", m)
		}
		after := changedArea(cur, prev, w, h)
		if limit := (abs(dy)+192)*w + 64*w; after > limit || after*2 > before && abs(dy) < 200 {
			t.Errorf("scroll by %d: %d pixels to send before the move, %d after (want at most %d)", dy, before, after, limit)
		}
	}
}

func TestScrollNotImagined(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	const w, h = 800, 600
	var s Scroll
	// A film: every pixel new.
	prev, cur := make([]byte, w*h*4), make([]byte, w*h*4)
	rng.Read(prev)
	rng.Read(cur)
	if m, ok := s.Find(cur, prev, w, h, DirtyRects(cur, prev, w, h, 64)); ok {
		t.Fatalf("found %+v in noise", m)
	}
	// A blank page turning grey: every row could have come from anywhere.
	for i := range prev {
		prev[i], cur[i] = 0xFF, 0xEE
	}
	if m, ok := s.Find(cur, prev, w, h, DirtyRects(cur, prev, w, h, 64)); ok {
		t.Fatalf("found %+v in a blank page", m)
	}
	// Nothing changed, and a change too small to bother with.
	if _, ok := s.Find(cur, cur, w, h, nil); ok {
		t.Fatal("found a move in no change at all")
	}
	small := append([]byte(nil), cur...)
	small[5000] ^= 1
	if _, ok := s.Find(small, cur, w, h, DirtyRects(small, cur, w, h, 64)); ok {
		t.Fatal("found a move in one changed tile")
	}
}

// Half the screen scrolls while the other half plays a film: the move
// must cover the half that scrolled and leave the film alone.
func TestScrollBesideVideo(t *testing.T) {
	rng := rand.New(rand.NewSource(9))
	const w, h = 1280, 720
	long := page(rng, w, h+400)
	view := func(top int) []byte {
		pix := make([]byte, w*h*4)
		copy(pix, long[top*w*4:(top+h)*w*4])
		for y := 0; y < h; y++ {
			rng.Read(pix[(y*w+640)*4 : (y+1)*w*4]) // the film, on the right
		}
		return pix
	}
	prev, cur := view(100), view(180)
	var s Scroll
	m, ok := s.Find(cur, prev, w, h, DirtyRects(cur, prev, w, h, 64))
	if !ok || m.DY-m.SY != -80 {
		t.Fatalf("scroll beside a film: found %v %+v", ok, m)
	}
	if m.SX != 0 || m.W < 500 || m.W > 720 {
		t.Fatalf("the move should cover the left half, not %+v", m)
	}
}

func BenchmarkScrollFind4K(b *testing.B) {
	rng := rand.New(rand.NewSource(1))
	const w, h = 3840, 2160
	long := page(rng, w, h+200)
	prev, cur := long[:w*h*4], long[100*w*4:(100+h)*w*4]
	rects := []Rect{{0, 0, w, h}}
	var s Scroll
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := s.Find(cur, prev, w, h, rects); !ok {
			b.Fatal("not found")
		}
	}
}

func TestNV12RectsAt(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	const w, h, vw, vh, atX, atY = 320, 200, 128, 64, 64, 128
	y, uv := make([]byte, vw*vh), make([]byte, vw*vh/2)
	rng.Read(y)
	rng.Read(uv)
	// What the video looks like drawn at the corner of a picture its size.
	alone := make([]byte, vw*vh*4)
	NV12ToBGRA(alone, vw, y, uv, vw, vw, vh)
	dst := make([]byte, w*h*4)
	// Areas of the big picture: one inside the video, one straddling its
	// left and top edges, one wholly outside.
	NV12RectsToBGRAAt(dst, w, y, uv, vw, vw, vh, atX, atY, []Rect{{128, 128, 64, 64}, {0, 64, 128, 128}, {256, 0, 64, 64}})
	for py := 0; py < h; py++ {
		for px := 0; px < w; px++ {
			got := dst[(py*w+px)*4 : (py*w+px)*4+4]
			in := px >= atX && px < atX+vw && py >= atY && py < atY+vh
			if !in {
				if !bytes.Equal(got, []byte{0, 0, 0, 0}) {
					t.Fatalf("pixel %d,%d outside the video was drawn", px, py)
				}
				continue
			}
			want := alone[((py-atY)*vw+px-atX)*4 : ((py-atY)*vw+px-atX)*4+4]
			if !bytes.Equal(got, want) {
				t.Fatalf("pixel %d,%d: got %v want %v", px, py, got, want)
			}
		}
	}
	// A video that would not fit must be left out, not written past the end.
	NV12RectsToBGRAAt(dst, w, y, uv, vw, vw, vh, 256, 160, []Rect{{0, 0, w, h}})
}

// The quick way of drawing a JPEG area must give exactly what the slow
// way gives.
func TestDecodeRectQuickPath(t *testing.T) {
	rng := rand.New(rand.NewSource(13))
	const w, h = 200, 136
	src := make([]byte, w*h*4)
	for i := 0; i < len(src); i += 4 { // a photograph, near enough: smooth with some noise
		x, y := i/4%w, i/4/w
		src[i], src[i+1], src[i+2], src[i+3] = byte(x+rng.Intn(20)), byte(y*2+rng.Intn(20)), byte(x+y+rng.Intn(20)), 255
	}
	for _, r := range []Rect{{0, 0, 192, 64}, {64, 64, 136, 72}, {1, 3, 77, 31}} {
		kind, data := EncodeRect(src, w, r, 80)
		if kind != EncJPEG {
			t.Fatalf("%v was not sent as a JPEG; the test needs one", r)
		}
		quick := make([]byte, w*h*4)
		if err := DecodeRect(kind, data, r, quick, w, h); err != nil {
			t.Fatal(err)
		}
		img, err := jpeg.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		slow := make([]byte, w*h*4)
		for y := 0; y < r.H; y++ {
			for x := 0; x < r.W; x++ {
				cr, cg, cb, _ := img.At(x, y).RGBA()
				o := ((r.Y+y)*w + r.X + x) * 4
				slow[o], slow[o+1], slow[o+2], slow[o+3] = byte(cb>>8), byte(cg>>8), byte(cr>>8), 255
			}
		}
		if !bytes.Equal(quick, slow) {
			t.Fatalf("%v: the quick way drew something else", r)
		}
	}
}

func BenchmarkDecodeRectJPEG(b *testing.B) {
	rng := rand.New(rand.NewSource(13))
	const w, h = 1920, 64
	src := make([]byte, w*h*4)
	for i := 0; i < len(src); i += 4 {
		x, y := i/4%w, i/4/w
		src[i], src[i+1], src[i+2], src[i+3] = byte(x+rng.Intn(20)), byte(y*2+rng.Intn(20)), byte(x+y+rng.Intn(20)), 255
	}
	kind, data := EncodeRect(src, w, Rect{0, 0, w, h}, 80)
	dst := make([]byte, w*h*4)
	b.SetBytes(w * h * 4)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		DecodeRect(kind, data, Rect{0, 0, w, h}, dst, w, h)
	}
}
