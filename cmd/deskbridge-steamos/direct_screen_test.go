//go:build linux

package main

import (
	"bytes"
	"errors"
	"sync"
	"testing"
	"time"

	"deskbridge/internal/kms"
	"deskbridge/internal/proto"
)

// fakeLayer stands in for a display: a program drawing on it turns
// between two pieces of memory, as real ones do, and the display's memory
// is read with the very code that reads a real one (kms.ReadChanged).
type fakeLayer struct {
	mu       sync.Mutex
	w, h     int
	bufs     [2][]byte // the two pieces of memory, as a display holds pictures (XR24, rows of w*4+8 bytes)
	front    int       // which is on show
	refresh  time.Duration
	noSignal bool          // the screen will not say when it refreshes
	fullCost time.Duration // how long reading a picture at full size takes
	halfCost time.Duration // ... and at half size
	halves   int           // how many reads were at half size
	reads    int           // how many times the picture was read
	wholes   int           // of those, how many read every row
	rows     int           // rows found changed, in all
}

func newFakeLayer(w, h int) *fakeLayer {
	f := &fakeLayer{w: w, h: h, refresh: 4 * time.Millisecond}
	for i := range f.bufs {
		f.bufs[i] = make([]byte, h*(w*4+8))
	}
	return f
}

func (f *fakeLayer) pitch() int { return f.w*4 + 8 }

// draw has the program draw its next picture (the picture on show, with
// change made to it) into the memory not on show, and turn to it.
func (f *fakeLayer) draw(change func(pix []byte, pitch int)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	back := 1 - f.front
	copy(f.bufs[back], f.bufs[f.front])
	change(f.bufs[back], f.pitch())
	f.front = back
}

// scribble draws over the picture on show without turning to another.
func (f *fakeLayer) scribble(change func(pix []byte, pitch int)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f.bufs[f.front], f.pitch())
}

// truth is the picture on show as a client should have it.
func (f *fakeLayer) truth(half bool) ([]byte, int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	step, w, h := 1, f.w, f.h
	if half {
		step, w, h = 2, f.w/2, f.h/2
	}
	out := make([]byte, w*h*4)
	kms.ReadChanged(out, nil, f.bufs[f.front], w, h, f.pitch(), kms.FormatXRGB8888, step, 0, true)
	return out, w, h
}

func (f *fakeLayer) Showing() (uint32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return uint32(100 + f.front), nil
}

func (f *fakeLayer) Refreshes() (uint32, error) {
	if f.noSignal {
		return 0, errors.New("not supported")
	}
	return uint32(time.Since(fakeBegan) / f.refresh), nil
}

var fakeBegan = time.Now()

func (f *fakeLayer) WaitRefresh() error {
	if f.noSignal {
		return errors.New("not supported")
	}
	// Until the count next goes up, as a real screen's refresh is.
	since := time.Since(fakeBegan)
	time.Sleep(f.refresh - since%f.refresh)
	return nil
}

func (f *fakeLayer) Read(dst []byte, how kms.Read) ([]byte, int, int, uint32, []kms.Span, error) {
	// Reading takes time, during which the program goes on drawing: what
	// is read is the memory that was on show when the read began, as it
	// is when the read ends.
	f.mu.Lock()
	began, cost := f.front, f.fullCost
	if how.Half {
		cost = f.halfCost
		f.halves++
	}
	f.mu.Unlock()
	time.Sleep(cost)
	f.mu.Lock()
	defer f.mu.Unlock()
	shown := f.front
	f.front = began
	defer func() { f.front = shown }()
	step, w, h := 1, f.w, f.h
	if how.Half {
		step, w, h = 2, f.w/2, f.h/2
	}
	if cap(dst) < w*h*4 {
		dst = make([]byte, w*h*4)
	}
	dst = dst[:w*h*4]
	spans := kms.ReadChanged(dst, how.Prev, f.bufs[f.front], w, h, f.pitch(), kms.FormatXRGB8888, step, how.Phase, how.Full)
	f.reads++
	if how.Full || len(how.Prev) != w*h*4 {
		f.wholes++
	}
	for _, sp := range spans {
		f.rows += sp.To - sp.From
	}
	return dst, w, h, uint32(100 + f.front), spans, nil
}

type sizedInput struct {
	mu   sync.Mutex
	w, h int
}

func (*sizedInput) move(int, int)              {}
func (*sizedInput) button(int, bool, int, int) {}
func (*sizedInput) scroll(int, bool)           {}
func (*sizedInput) key(int, bool)              {}
func (*sizedInput) close()                     {}
func (i *sizedInput) setSize(w, h int) {
	i.mu.Lock()
	i.w, i.h = w, h
	i.mu.Unlock()
}

// What a client is shown is what the display shows: after any change,
// big or small, once the display has been still for a moment; reading
// the display only when it has something new, only where it changed, and
// at half size when asked. Each picture given out says truly where it
// differs from the one before.
func TestWatchDisplay(t *testing.T) {
	for _, byClock := range []bool{false, true} {
		const w, h = 640, 400
		f := newFakeLayer(w, h)
		f.noSignal = byClock
		s := &screen{}
		s.cond = sync.NewCond(&s.mu)
		s.fps.Store(60)
		s.join()
		var halfMu sync.Mutex
		half := false
		in := &sizedInput{}
		done := make(chan bool)
		go func() {
			done <- s.watchDisplay(f, in, func() (bool, bool) { halfMu.Lock(); defer halfMu.Unlock(); return half, true })
		}()
		current := func() *frame { s.mu.Lock(); defer s.mu.Unlock(); return s.cur }
		// settled waits for the client's picture to be the display's.
		settled := func(what string, isHalf bool) *frame {
			t.Helper()
			want, ww, wh := f.truth(isHalf)
			for until := time.Now().Add(3 * time.Second); time.Now().Before(until); time.Sleep(5 * time.Millisecond) {
				if c := current(); c != nil && c.w == ww && c.h == wh && bytes.Equal(c.pix, want) {
					return c
				}
			}
			c := current()
			if c == nil {
				t.Fatalf("%s: no picture at all", what)
			}
			t.Fatalf("%s: after three seconds the client's picture (%dx%d) is not the display's (%dx%d)", what, c.w, c.h, ww, wh)
			return nil
		}
		settled("at first", false)
		in.mu.Lock()
		if in.w != w || in.h != h {
			t.Fatalf("the pointer was told the picture is %dx%d", in.w, in.h)
		}
		in.mu.Unlock()

		// A still screen is not read: a look now and then, no more.
		f.mu.Lock()
		before := f.reads
		f.mu.Unlock()
		time.Sleep(700 * time.Millisecond)
		f.mu.Lock()
		if looks := f.reads - before; looks > 6 {
			t.Fatalf("a still screen was read %d times in 0.7 seconds", looks)
		}
		f.mu.Unlock()

		// Each picture given out says where it differs from the one before:
		// outside those areas it must be the same.
		var prev *frame
		checkAreas := func() {
			t.Helper()
			s.mu.Lock()
			cur, changes := s.cur, append([]change(nil), s.changes...)
			s.mu.Unlock()
			if prev == nil || cur.gen != prev.gen+1 || cur.w != prev.w {
				prev = cur
				return
			}
			var c change
			for _, x := range changes {
				if x.gen == cur.gen {
					c = x
				}
			}
			if c.known {
				inside := make([]bool, cur.h)
				for _, a := range c.areas {
					for y := a.Y; y < a.Y+a.H; y++ {
						inside[y] = true
					}
				}
				for y := 0; y < cur.h; y++ {
					if !inside[y] && !bytes.Equal(cur.pix[y*cur.w*4:(y+1)*cur.w*4], prev.pix[y*cur.w*4:(y+1)*cur.w*4]) {
						t.Fatalf("picture %d differs from the one before in row %d, outside the areas it named (%v)", cur.gen, y, c.areas)
					}
				}
			}
			prev = cur
		}

		// A game: something moving all over, a new picture every refresh.
		for i := 0; i < 60; i++ {
			f.draw(func(pix []byte, pitch int) {
				for y := 20; y < 380; y += 3 {
					for x := 0; x < w*4; x += 4 {
						pix[y*pitch+x] = byte(i*5 + x + y)
					}
				}
			})
			time.Sleep(f.refresh)
			checkAreas()
		}
		settled("after the game stopped moving", false)

		// A change of one pixel, in a row that is not the next looked at.
		f.draw(func(pix []byte, pitch int) { pix[201*pitch+300*4+1] ^= 0xFF })
		settled("after one pixel changed", false)
		checkAreas()

		// A small change with most of the screen still: only its part is read.
		f.mu.Lock()
		f.rows = 0
		f.mu.Unlock()
		for i := 0; i < 20; i++ {
			f.draw(func(pix []byte, pitch int) {
				for y := 96; y < 128; y++ {
					for x := 400; x < 800; x++ {
						pix[y*pitch+x] = byte(i * 11)
					}
				}
			})
			time.Sleep(f.refresh * 2)
			checkAreas()
		}
		settled("after a small part changed", false)
		f.mu.Lock()
		if f.rows > 20*64+2*h {
			t.Fatalf("%d rows were read as changed for twenty changes of 32 rows", f.rows)
		}
		f.mu.Unlock()

		// A program that draws over the picture on show: seen all the same.
		f.scribble(func(pix []byte, pitch int) {
			for x := 0; x < 400; x++ {
				pix[300*pitch+x] = 0xEE
			}
		})
		settled("after drawing over the picture on show", false)

		// A game starts: half size, and the pointer is told.
		halfMu.Lock()
		half = true
		halfMu.Unlock()
		c := settled("at half size", true)
		if c.w != w/2 || c.h != h/2 {
			t.Fatalf("half size is %dx%d", c.w, c.h)
		}
		in.mu.Lock()
		if in.w != w/2 || in.h != h/2 {
			t.Fatalf("at half size the pointer was told the picture is %dx%d", in.w, in.h)
		}
		in.mu.Unlock()
		prev = nil
		for i := 0; i < 30; i++ {
			f.draw(func(pix []byte, pitch int) {
				for y := 0; y < h; y += 2 {
					pix[y*pitch+(i*8)%(w*4)] = byte(i + y)
				}
			})
			time.Sleep(f.refresh)
			checkAreas()
		}
		settled("after moving at half size", true)
		// And back.
		halfMu.Lock()
		half = false
		halfMu.Unlock()
		settled("back at full size", false)

		// The client asks for fewer pictures: fewer are read.
		s.fps.Store(10)
		time.Sleep(50 * time.Millisecond)
		f.mu.Lock()
		before = f.reads
		f.mu.Unlock()
		for i := 0; i < 100; i++ {
			f.draw(func(pix []byte, pitch int) { pix[(i%h)*pitch+8] = byte(i + 1) })
			time.Sleep(f.refresh)
		}
		f.mu.Lock()
		if n := f.reads - before; n > 12 {
			t.Fatalf("%d pictures were read in about 0.45 seconds for a client that wants ten a second", n)
		}
		f.mu.Unlock()
		settled("after slowing down", false)

		s.leave()
		select {
		case shown := <-done:
			if !shown {
				t.Fatal("it says no picture was ever had")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("it did not stop when nobody was watching")
		}
		f.mu.Lock()
		t.Logf("by the clock: %v; the display was read %d times, %d of them whole", byClock, f.reads, f.wholes)
		f.mu.Unlock()
	}
	_ = proto.Rect{}
}

// A display that outruns the reading: reading at full size takes longer
// than the program takes to come back round to the memory being read.
// Allowed to, the server goes to half size, which keeps up, and back to
// full size once the screen is still; told to stay at full size, it stays
// there and still shows pictures.
func TestWatchDisplayKeepsUp(t *testing.T) {
	for _, allowed := range []bool{true, false} {
		const w, h = 640, 400
		f := newFakeLayer(w, h)
		f.fullCost, f.halfCost = 3*f.refresh, f.refresh/4
		s := &screen{}
		s.cond = sync.NewCond(&s.mu)
		s.fps.Store(60)
		s.join()
		done := make(chan bool)
		go func() { done <- s.watchDisplay(f, &sizedInput{}, func() (bool, bool) { return false, allowed }) }()
		current := func() *frame { s.mu.Lock(); defer s.mu.Unlock(); return s.cur }
		for until := time.Now().Add(2 * time.Second); current() == nil && time.Now().Before(until); {
			time.Sleep(5 * time.Millisecond)
		}
		if current() == nil {
			t.Fatal("no picture at first")
		}
		// Something moving, a new picture every refresh, for two seconds.
		first := current().gen
		for i := 0; i < 500; i++ {
			f.draw(func(pix []byte, pitch int) {
				for y := 0; y < h; y += 5 {
					pix[y*pitch+(i*4)%(w*4)] = byte(i + 1)
				}
			})
			time.Sleep(f.refresh)
		}
		given := current().gen - first
		c := current()
		f.mu.Lock()
		halves := f.halves
		f.mu.Unlock()
		if allowed {
			if c.w != w/2 || halves == 0 {
				t.Fatalf("allowed to, it did not go to half size (the picture is %dx%d)", c.w, c.h)
			}
			if given < 50 {
				t.Fatalf("at half size only %d pictures were given out in two seconds of movement", given)
			}
		} else {
			if c.w != w || halves != 0 {
				t.Fatalf("told to stay at full size, it gave a picture of %dx%d (%d reads at half size)", c.w, c.h, halves)
			}
			if given < 10 {
				t.Fatalf("at full size only %d pictures were given out in two seconds of movement: it has all but stopped", given)
			}
		}
		// Still again: the picture is the display's, at full size.
		want, _, _ := f.truth(false)
		ok := false
		for until := time.Now().Add(5 * time.Second); time.Now().Before(until) && !ok; time.Sleep(10 * time.Millisecond) {
			c := current()
			ok = c.w == w && bytes.Equal(c.pix, want)
		}
		if !ok {
			t.Fatalf("allowed %v: once still, the picture (%dx%d) is not the display's at full size", allowed, current().w, current().h)
		}
		s.leave()
		<-done
		t.Logf("allowed %v: %d pictures given out while it moved, %d reads at half size", allowed, given, halves)
	}
}
