package tilecache

import (
	"bytes"
	"math/rand"
	"net"
	"testing"

	"deskbridge/internal/proto"
)

// Two screens shown turn and turn about (a menu opening and closing, a
// window switched to and back): from the second showing on, nothing but
// references should cross, and the client's picture must come out exactly
// right every time.
func TestBackAndForth(t *testing.T) {
	const w, h = 640, 384
	rng := rand.New(rand.NewSource(4))
	screen := func() []byte { // flat areas, so that it is sent without loss
		pix := make([]byte, w*h*4)
		for y := 0; y < h; y += 16 {
			for x := 0; x < w; x += 32 {
				c := [3]byte{byte(rng.Intn(256)), byte(rng.Intn(256)), byte(rng.Intn(256))}
				for yy := y; yy < y+16; yy++ {
					for xx := x; xx < x+32; xx++ {
						o := (yy*w + xx) * 4
						pix[o], pix[o+1], pix[o+2], pix[o+3] = c[0], c[1], c[2], 255
					}
				}
			}
		}
		return pix
	}
	a, b := screen(), screen()
	copy(b[:w*128*4], a[:w*128*4]) // the top is the same in both

	near, far := net.Pipe()
	server, client := proto.NewConn(near), proto.NewConn(far)
	defer near.Close()
	defer far.Close()

	// The client: draws what it is sent.
	fb := make([]byte, w*h*4)
	type tally struct{ plain, stored, used, missed, bytes int }
	frames := make(chan tally)
	go func() {
		var c Store
		var n tally
		draw := func(r proto.Rect, enc byte, data []byte) {
			if err := proto.DecodeRect(enc, data, r, fb, w, h); err != nil {
				t.Error(err)
			}
		}
		for {
			typ, p, err := client.Read()
			if err != nil {
				return
			}
			n.bytes += len(p) + 5
			switch typ {
			case proto.MsgRect:
				r, enc, data, _ := ParseRect(p)
				draw(r, enc, data)
				n.plain++
			case proto.MsgRectStore:
				r, enc, data, ok := c.Stored(p)
				if !ok {
					t.Error("bad store message")
				}
				draw(r, enc, data)
				n.stored++
			case proto.MsgRectUse:
				if r, enc, data, ok := c.Use(p); ok {
					draw(r, enc, data)
					n.used++
				} else {
					n.missed++
				}
			case proto.MsgCacheDrop:
				c.Drop(p)
			case proto.MsgFrameEnd:
				frames <- n
				n = tally{}
			}
		}
	}()

	s := NewSender(Room)
	sem := make(chan struct{}, 4)
	var prev []byte
	show := func(pix []byte) tally {
		rects := proto.DirtyRects(pix, prev, w, h, 64)
		out := Prepare(s, pix, w, rects, 80, sem)
		for i, r := range rects {
			if err := Send(s, server, r, out[i]); err != nil {
				t.Fatal(err)
			}
		}
		server.Send(proto.MsgFrameEnd, true)
		prev = append(prev[:0], pix...)
		n := <-frames
		if !bytes.Equal(fb, pix) {
			t.Fatal("the client's picture is not the screen")
		}
		return n
	}
	first := show(a)
	if first.stored == 0 || first.used != 0 {
		t.Fatalf("first showing: %+v", first)
	}
	toB := show(b)
	if toB.stored == 0 {
		t.Fatalf("first change to the other screen: %+v", toB)
	}
	back := show(a) // these pieces of a were first sent as part of whole rows; now only the lower part changed, cut the same way
	again := show(b)
	third := show(a)
	for name, n := range map[string]tally{"back to b": again, "back to a again": third} {
		if n.stored != 0 || n.plain != 0 || n.used == 0 || n.missed != 0 {
			t.Errorf("%s: should be references only, got %+v", name, n)
		}
		if n.bytes*20 > toB.bytes {
			t.Errorf("%s took %d bytes; the first time took %d", name, n.bytes, toB.bytes)
		}
	}
	_ = back
	// Told to forget everything, the next change is sent in full again.
	if err := Forget(s, server); err != nil {
		t.Fatal(err)
	}
	if n := show(b); n.used != 0 || n.stored == 0 {
		t.Errorf("after forgetting: %+v", n)
	}
	// With nothing kept at all, everything is plain.
	prev = nil
	out := Prepare(nil, a, w, []proto.Rect{{X: 0, Y: 0, W: w, H: 64}}, 80, sem)
	if out[0].Held() || len(out[0].Data) == 0 {
		t.Fatal("with no sender an area must simply be encoded")
	}
}
