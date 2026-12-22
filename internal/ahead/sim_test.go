package ahead

import (
	"bytes"
	"testing"
	"time"

	"deskbridge/internal/proto"
)

// A remote screen with a page that scrolls, a server that reports the
// scrolling as moves after a delay, and a client that shows it ahead:
// what the client shows the moment the wheel turns must be what the
// remote screen will show, wherever the two overlap.
func TestShownAheadIsWhatComes(t *testing.T) {
	const w, h = 500, 400
	view := proto.Rect{X: 50, Y: 40, W: 400, H: 300}
	// The remote screen with the page scrolled to a given row.
	screen := func(at int) []byte {
		pix := make([]byte, w*h*4)
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				o := (y*w + x) * 4
				pix[o], pix[o+1], pix[o+2], pix[o+3] = 40, 40, 40, 255 // the window's frame
				if x >= view.X && x < view.X+view.W && y >= view.Y && y < view.Y+view.H {
					row := at + y - view.Y // every row of the page is its own
					pix[o], pix[o+1], pix[o+2] = 255, 255, 255
					if (x+row*7)%11 == 0 {
						pix[o], pix[o+1], pix[o+2] = byte(row), byte(row>>8), byte(x)
					}
				}
			}
		}
		return pix
	}
	// What a server sends for the page going from one row to another,
	// carried out on the client's picture.
	answer := func(s *Scroller, fb []byte, from, to int, now time.Time) {
		by := from - to // contents move up as the page goes down
		var m proto.Move
		if by < 0 {
			m = proto.Move{SX: view.X, SY: view.Y - by, DX: view.X, DY: view.Y, W: view.W, H: view.H + by}
		} else {
			m = proto.Move{SX: view.X, SY: view.Y, DX: view.X, DY: view.Y + by, W: view.W, H: view.H - by}
		}
		if !proto.ApplyMove(fb, w, h, m) {
			t.Fatalf("move %+v would not apply", m)
		}
		s.Moved(m, now)
		// And the rows that came into view.
		strip := proto.Rect{X: view.X, Y: view.Y + view.H + by, W: view.W, H: -by}
		if by > 0 {
			strip = proto.Rect{X: view.X, Y: view.Y, W: view.W, H: by}
		}
		real := screen(to)
		for y := strip.Y; y < strip.Y+strip.H; y++ {
			copy(fb[(y*w+strip.X)*4:(y*w+strip.X+strip.W)*4], real[(y*w+strip.X)*4:])
		}
		s.Drew(strip)
		s.FrameEnd()
		if !bytes.Equal(fb, real) {
			t.Fatalf("the test's own server did not produce the screen at row %d", to)
		}
	}
	shown := func(s *Scroller, fb []byte) []byte {
		if g, on := s.Show(); on {
			return Render(fb, w, g)
		}
		return fb
	}
	// Rows of the scrolling part in which two pictures differ.
	differ := func(a, b []byte, y0, y1 int) int {
		n := 0
		for y := y0; y < y1; y++ {
			if !bytes.Equal(a[(y*w)*4:(y*w+w)*4], b[(y*w)*4:(y*w+w)*4]) {
				n++
			}
		}
		return n
	}

	var s Scroller
	now := time.Unix(1000, 0)
	at := 500
	fb := screen(at)
	const click = 60 // rows of page to a click of the wheel
	// Learning: twice down, with the answers.
	for i := 0; i < 2; i++ {
		now = now.Add(time.Second)
		s.Wheel(-120, 200, 200, trip, now)
		now = now.Add(trip)
		answer(&s, fb, at, at+click, now)
		at += click
	}
	for _, units := range []int{-120, -240, 120, 360, -120} {
		now = now.Add(time.Second)
		if !s.Wheel(units, 200, 200, trip, now) {
			t.Fatalf("a turn of %d was not shown ahead", units)
		}
		to := at - units/120*click
		want := screen(to)
		got := shown(&s, fb)
		// Everything but the band still to come is already right.
		g, _ := s.Show()
		p := g.Parts()
		if n := differ(got, want, p.DstY, p.DstY+p.Rows); n != 0 {
			t.Fatalf("turn %d: %d rows shown ahead are not what comes", units, n)
		}
		if n := differ(got, want, 0, view.Y) + differ(got, want, view.Y+view.H, h); n != 0 {
			t.Fatalf("turn %d: %d rows outside the page were disturbed", units, n)
		}
		if p.GapRows != abs(units)/120*click {
			t.Fatalf("turn %d: a band of %d rows, want %d", units, p.GapRows, abs(units)/120*click)
		}
		// The answer comes in two halves (as from a program that
		// scrolls smoothly): what is seen stays right throughout.
		mid := (at + to) / 2
		now = now.Add(trip)
		answer(&s, fb, at, mid, now)
		got = shown(&s, fb)
		if g, on := s.Show(); on {
			p := g.Parts()
			if n := differ(got, want, p.DstY, p.DstY+p.Rows); n != 0 {
				t.Fatalf("turn %d: half answered, %d rows are wrong", units, n)
			}
		} else {
			t.Fatalf("turn %d: the guess went with only half of it answered", units)
		}
		now = now.Add(16 * time.Millisecond)
		answer(&s, fb, mid, to, now)
		if _, on := s.Show(); on {
			t.Fatalf("turn %d: still guessing with all of it answered", units)
		}
		if !bytes.Equal(shown(&s, fb), want) {
			t.Fatalf("turn %d: the picture at rest is not the remote screen", units)
		}
		at = to
	}
	if n := s.Counts(); n.Undone != 0 {
		t.Fatalf("%d guesses taken back in a run where every one was right", n.Undone)
	}
}
