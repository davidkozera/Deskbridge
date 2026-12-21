package tilecache

import (
	"bytes"
	"math/rand"
	"testing"

	"deskbridge/internal/proto"
)

func TestSum(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	const w, h = 300, 200
	pix := make([]byte, w*h*4)
	rng.Read(pix)
	a := proto.Rect{X: 64, Y: 64, W: 128, H: 64}
	k := Sum(pix, w, a, 80)
	// The same pixels somewhere else are the same piece.
	other := make([]byte, w*h*4)
	for y := 0; y < a.H; y++ {
		copy(other[(y*w+10)*4:], pix[((a.Y+y)*w+a.X)*4:((a.Y+y)*w+a.X+a.W)*4])
	}
	if Sum(other, w, proto.Rect{X: 10, Y: 0, W: a.W, H: a.H}, 80) != k {
		t.Fatal("the same pixels in another place gave another key")
	}
	// Any difference makes it another piece.
	if Sum(pix, w, a, 60) == k {
		t.Fatal("another quality gave the same key")
	}
	if Sum(pix, w, proto.Rect{X: 64, Y: 64, W: 64, H: 128}, 80) == k {
		t.Fatal("another shape gave the same key")
	}
	pix[((a.Y+5)*w+a.X+7)*4] ^= 1
	if Sum(pix, w, a, 80) == k {
		t.Fatal("a changed pixel gave the same key")
	}
}

// The server's account of what the client holds must stay exactly true
// through any amount of storing, reusing and making room.
func TestSenderAndStoreAgree(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	s := NewSender(200000)
	var c Store
	sent := map[Key][]byte{} // what each key's data was
	for round := 0; round < 20000; round++ {
		k := Key{sum: uint64(rng.Intn(600)), w: 64, h: 64}
		if id, ok := s.Lookup(k); ok {
			got, held := c.Get(id)
			if !held || !bytes.Equal(got.Data, sent[k]) {
				t.Fatalf("round %d: the server thinks the client holds piece %d, and it does not (or holds something else)", round, id)
			}
			continue
		}
		data := make([]byte, 100+rng.Intn(9000))
		rng.Read(data[:8])
		if round%7 == 0 {
			s.Begin()
		}
		id, drop, ok := s.Store(k, len(data))
		if len(drop) > 0 && !ok {
			c.Drop(EncodeDrop(drop))
		}
		if !ok {
			continue // too small, or no room that this frame is not using
		}
		if len(drop) > 0 { // with none, the message would mean "forget everything"
			c.Drop(EncodeDrop(drop))
		}
		if !c.Put(id, Kept{W: 64, H: 64, Data: data}) {
			t.Fatalf("round %d: the client would not keep piece %d", round, id)
		}
		sent[k] = data
		used, pieces := s.Used()
		cu, cp := c.Used()
		if used != cu || pieces != cp {
			t.Fatalf("round %d: server says %d bytes in %d pieces, client holds %d in %d", round, used, pieces, cu, cp)
		}
		if used > 200000 {
			t.Fatalf("round %d: %d bytes held, over the room agreed", round, used)
		}
	}
	if s.Hits == 0 || s.Stored == 0 {
		t.Fatalf("hits %d, stored %d", s.Hits, s.Stored)
	}
	// Forgetting everything.
	s.Reset()
	c.Drop(EncodeDrop(nil))
	if u, p := c.Used(); u != 0 || p != 0 {
		t.Fatalf("after dropping everything the client still holds %d bytes", u)
	}
	if _, ok := s.Lookup(Key{sum: 1, w: 64, h: 64}); ok {
		t.Fatal("after a reset the server still thinks a piece is held")
	}
}

func TestLeastLatelyUsedGoesFirst(t *testing.T) {
	s := NewSender(4000)
	key := func(n int) Key { return Key{sum: uint64(n)} }
	for n := 0; n < 4; n++ {
		if _, drop, ok := s.Store(key(n), 1000); !ok || len(drop) != 0 {
			t.Fatalf("piece %d: ok %v, drop %v", n, ok, drop)
		}
	}
	s.Begin()
	s.Lookup(key(0)) // used again: now the freshest
	s.Begin()
	_, drop, _ := s.Store(key(4), 1000)
	if len(drop) != 1 || drop[0] != 1 {
		t.Fatalf("piece 1 should have gone to make room, not %v", drop)
	}
	if _, ok := s.Lookup(key(0)); !ok {
		t.Fatal("the piece just used was dropped")
	}
	// Too small, too large, and already held: none are stored.
	if _, _, ok := s.Store(key(9), 50); ok {
		t.Fatal("a tiny piece was stored")
	}
	if _, _, ok := s.Store(key(9), 3000); ok {
		t.Fatal("a piece of most of the room was stored")
	}
	if _, _, ok := s.Store(key(0), 1000); ok {
		t.Fatal("a piece already held was stored again")
	}
}

// A piece referred to in a frame must still be there when the frame's
// messages reach the client, however much else the frame stores.
func TestFrameKeepsWhatItUses(t *testing.T) {
	s := NewSender(4000)
	key := func(n int) Key { return Key{sum: uint64(n)} }
	s.Begin()
	first, _, _ := s.Store(key(0), 1000)
	s.Begin()
	if id, ok := s.Lookup(key(0)); !ok || id != first {
		t.Fatal("piece 0 should be held")
	}
	for n := 1; n < 20; n++ {
		_, drop, _ := s.Store(key(n), 1000)
		for _, id := range drop {
			if id == first {
				t.Fatalf("storing piece %d dropped the piece this frame refers to", n)
			}
		}
	}
	if used, _ := s.Used(); used > 4000 {
		t.Fatalf("%d bytes held, over the room", used)
	}
	s.Begin() // the next frame may drop it
	dropped := false
	for n := 20; n < 30; n++ {
		_, drop, _ := s.Store(key(n), 1000)
		for _, id := range drop {
			dropped = dropped || id == first
		}
		s.Begin()
	}
	if !dropped {
		t.Fatal("piece 0 was never dropped in later frames")
	}
}

func TestClientRefusesTooMuch(t *testing.T) {
	var c Store
	big := make([]byte, 1<<20)
	n := 0
	for id := uint32(0); id < 200; id++ {
		if !c.Put(id, Kept{Data: big}) {
			break
		}
		n++
	}
	if n != 2*Room>>20 {
		t.Fatalf("the client kept %d MB; it should stop at twice the agreed room", n)
	}
}
