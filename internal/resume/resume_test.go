package resume

import (
	"bytes"
	"math/rand"
	"sync/atomic"
	"testing"
	"time"

	"deskbridge/internal/proto"
)

const tile = 64

// A whole session in miniature: a server sends frames of changed tiles, the
// connection drops at some point with a frame half delivered, the client
// comes back, and after the catching up its picture must be the screen.
func TestClientCatchesUp(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	const w, h = 640, 384
	for round := 0; round < 200; round++ {
		screen := make([]byte, w*h*4)
		rng.Read(screen)
		var stamps Stamps
		stamps.Size(w, h, tile)
		prev := make([]byte, len(screen))   // the server's idea of the client's picture
		client := make([]byte, len(screen)) // the client's picture
		type frame struct {
			rects []proto.Rect
			pix   [][]byte
		}
		send := func(n uint32) frame {
			var f frame
			for _, r := range proto.DirtyRects(screen, prev, w, h, tile) {
				row := make([]byte, 0, r.W*r.H*4)
				for y := r.Y; y < r.Y+r.H; y++ {
					o := (y*w + r.X) * 4
					row = append(row, screen[o:o+r.W*4]...)
					copy(prev[o:o+r.W*4], screen[o:o+r.W*4])
				}
				stamps.Mark(r, n)
				f.rects, f.pix = append(f.rects, r), append(f.pix, row)
			}
			return f
		}
		apply := func(f frame, upTo int) {
			for i, r := range f.rects[:upTo] {
				for y := 0; y < r.H; y++ {
					copy(client[((r.Y+y)*w+r.X)*4:], f.pix[i][y*r.W*4:(y+1)*r.W*4])
				}
			}
		}
		change := func() {
			for n := 1 + rng.Intn(4); n > 0; n-- {
				x, y := rng.Intn(w), rng.Intn(h)
				screen[(y*w+x)*4] ^= byte(1 + rng.Intn(255))
			}
		}
		// The first frame is everything. Then some frames arrive whole...
		frames := uint32(1)
		first := send(1)
		apply(first, len(first.rects))
		got := uint32(1)
		for n := rng.Intn(5); n > 0; n-- {
			change()
			frames++
			f := send(frames)
			apply(f, len(f.rects))
			got = frames
		}
		// ...then the connection drops: some frames are sent and never
		// arrive, and one of them arrives in part.
		for n := rng.Intn(4); n > 0; n-- {
			change()
			frames++
			f := send(frames)
			if n == 1 && len(f.rects) > 0 {
				apply(f, rng.Intn(len(f.rects)+1)) // part of it; the client does not count it
			}
		}
		// The screen moves on while the client is away.
		for n := rng.Intn(3); n > 0; n-- {
			change()
		}
		// It comes back.
		stamps.Spoil(prev, got)
		again := send(frames + 1)
		apply(again, len(again.rects))
		if !bytes.Equal(client, screen) {
			t.Fatalf("round %d: after catching up from frame %d of %d the client's picture is not the screen", round, got, frames)
		}
	}
}

func TestSpoilOnlyWhatIsLater(t *testing.T) {
	var s Stamps
	s.Size(640, 384, tile)
	s.MarkAll(1)
	s.Mark(proto.Rect{X: 64, Y: 64, W: 128, H: 64}, 5)
	s.Mark(proto.Rect{X: 300, Y: 300, W: 10, H: 10}, 7)
	pix := make([]byte, 640*384*4)
	if n, all := s.Spoil(pix, 6); n != 1 || all != 60 {
		t.Fatalf("after frame 6 one tile of 60 should need sending, not %d of %d", n, all)
	}
	pix = make([]byte, len(pix))
	if n, _ := s.Spoil(pix, 4); n != 3 {
		t.Fatalf("after frame 4 three tiles should need sending, not %d", n)
	}
	if n, _ := s.Spoil(pix, 0); n != 60 {
		t.Fatalf("a client that received nothing needs everything, not %d tiles", n)
	}
	// A new size forgets everything.
	s.Size(128, 128, tile)
	if n, all := s.Spoil(make([]byte, 128*128*4), 0); n != 0 || all != 4 {
		t.Fatalf("after a change of size: %d of %d", n, all)
	}
}

func TestLot(t *testing.T) {
	var freed atomic.Int32
	l := &Lot{Keep: 2, For: 80 * time.Millisecond, Freed: func() { freed.Add(1) }}
	a, b, c := &Parked{Token: NewToken()}, &Parked{Token: NewToken()}, &Parked{Token: NewToken()}
	if a.Token == b.Token {
		t.Fatal("two tokens alike")
	}
	l.Park(a)
	l.Park(b)
	l.Park(c) // a makes way
	time.Sleep(10 * time.Millisecond)
	if l.Take(a.Token) != nil || l.Waiting() != 2 || freed.Load() != 1 {
		t.Fatalf("the oldest should have made way: waiting %d, freed %d", l.Waiting(), freed.Load())
	}
	if l.Take(b.Token) != b || l.Take(b.Token) != nil {
		t.Fatal("a parked picture can be taken, once")
	}
	time.Sleep(150 * time.Millisecond)
	if l.Waiting() != 0 || l.Take(c.Token) != nil {
		t.Fatal("a picture nobody came for should have been let go")
	}
	if freed.Load() != 2 {
		t.Fatalf("freed %d times; b was taken, so only a and c count", freed.Load())
	}
}

func TestAskAndFits(t *testing.T) {
	a := Ask{Token: NewToken(), Frame: 0x01020304}
	if got, ok := DecodeAsk(a.Encode()); !ok || got != a {
		t.Fatalf("round trip gave %+v", got)
	}
	if _, ok := DecodeAsk(make([]byte, 19)); ok {
		t.Fatal("a short request was accepted")
	}
	p := &Parked{X: 10, Y: 20, W: 64, H: 64, Pix: make([]byte, 64*64*4), Frames: 9}
	if !p.Fits(9, 10, 20, 64, 64) || p.Fits(10, 10, 20, 64, 64) || p.Fits(3, 0, 20, 64, 64) || p.Fits(3, 10, 20, 128, 64) {
		t.Fatal("Fits is wrong about frame count, place or size")
	}
	var none *Parked
	if none.Fits(0, 0, 0, 0, 0) {
		t.Fatal("nothing parked fits nothing")
	}
}
