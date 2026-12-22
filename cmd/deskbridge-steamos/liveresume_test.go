//go:build linux

package main

import (
	"crypto/tls"
	"deskbridge/internal/ahead"
	"encoding/binary"
	"net"
	"os"
	"testing"
	"time"

	"deskbridge/internal/proto"
	"deskbridge/internal/resume"
	"deskbridge/internal/tilecache"
)

// standIn is a client for the live tests: it keeps the picture it is sent.
type standIn struct {
	t         *testing.T
	nc        net.Conn
	tc        *tls.Conn
	c         *proto.Conn
	fb        []byte
	w, h      int
	kept      tilecache.Store
	token     resume.Token
	hasToken  bool
	frames    uint32 // frames received in full
	areas     int
	resumed   int // -1 until the server answers a request to resume, then its answer
	lastFrame time.Time
	previews  int // previews shown
	previewAt int // how many areas had been drawn when the first came (-1: none has)
	previewKB int
	in        chan liveMsg // what arrives, read by a goroutine of its own

	// For TestLiveFocus: a link of so many bits a second is played (each
	// frame is acknowledged only when it would have arrived), and where
	// each frame's areas lie is kept.
	slow       float64
	frameBytes int
	now        []proto.Rect   // the areas of the frame arriving
	log        [][]proto.Rect // the areas of each frame that had any, while logging
	logAt      []time.Time
	logging    bool
	record     string

	// For TestLiveAhead: told of moves and areas as a client's is.
	ahead     *ahead.Scroller
	moveAreas map[proto.Rect]int // the parts of the screen the moves covered, and how often
}

type liveMsg struct {
	typ byte
	p   []byte
	err error
}

// read turns the connection into a channel of messages. (Reading with a
// time limit instead would lose whatever part of a message had arrived
// when the time ran out.)
func readInto(c *proto.Conn) chan liveMsg {
	in := make(chan liveMsg, 256)
	go func() {
		for {
			typ, p, err := c.Read()
			in <- liveMsg{typ, p, err}
			if err != nil {
				return
			}
		}
	}()
	return in
}

func dialStandIn(t *testing.T) *standIn {
	nc, err := net.Dial("tcp", os.Getenv("DESKBRIDGE_TEST_ADDR"))
	if err != nil {
		t.Fatal(err)
	}
	tc, err := proto.ClientHandshake(nc, proto.DeriveKey(os.Getenv("DESKBRIDGE_TEST_PASSWORD")))
	if err != nil {
		t.Fatal("handshake:", err)
	}
	s := &standIn{t: t, nc: nc, tc: tc, c: proto.NewConn(tc), resumed: -1}
	s.in = readInto(s.c)
	return s
}

func (s *standIn) draw(r proto.Rect, enc byte, data []byte) {
	if err := proto.DecodeRect(enc, data, r, s.fb, s.w, s.h); err != nil {
		s.t.Fatalf("drawing %v: %v", r, err)
	}
	s.areas++
	s.now = append(s.now, r)
	if s.ahead != nil {
		s.ahead.Drew(r)
	}
}

// pump handles what arrives until done says so or the time is up. With
// stopAfter above zero it returns as soon as that many areas have been
// drawn, wherever in a frame that is.
func (s *standIn) pump(limit time.Duration, stopAfter int, done func() bool) {
	deadline := time.Now().Add(limit)
	start := s.areas
	for time.Now().Before(deadline) && !done() {
		if stopAfter > 0 && s.areas-start >= stopAfter {
			return
		}
		var m liveMsg
		select {
		case m = <-s.in:
		case <-time.After(100 * time.Millisecond):
			continue
		}
		if m.err != nil {
			s.t.Fatal("the connection ended:", m.err)
		}
		typ, p := m.typ, m.p
		s.frameBytes += len(p) + 5
		switch typ {
		case proto.MsgRecord:
			s.record = string(p)
		case proto.MsgSize:
			s.w, s.h = int(binary.LittleEndian.Uint32(p)), int(binary.LittleEndian.Uint32(p[4:]))
			if len(s.fb) != s.w*s.h*4 {
				s.fb = make([]byte, s.w*s.h*4)
			}
		case proto.MsgRect:
			r, enc, data, _ := tilecache.ParseRect(p)
			s.draw(r, enc, data)
		case proto.MsgRectStore:
			r, enc, data, _ := s.kept.Stored(p)
			s.draw(r, enc, data)
		case proto.MsgRectUse:
			r, enc, data, ok := s.kept.Use(p)
			if !ok {
				s.t.Fatal("a kept piece was missing")
			}
			s.draw(r, enc, data)
		case proto.MsgCacheDrop:
			s.kept.Drop(p)
		case proto.MsgMove:
			m, _ := proto.DecodeMove(p)
			if !proto.ApplyMove(s.fb, s.w, s.h, m) {
				s.t.Fatalf("a move that cannot be carried out: %+v", m)
			}
			if s.ahead != nil {
				s.ahead.Moved(m, time.Now())
				if s.moveAreas == nil {
					s.moveAreas = map[proto.Rect]int{}
				}
				s.moveAreas[proto.Rect{X: m.SX, Y: min(m.SY, m.DY), W: m.W, H: m.H + max(m.SY-m.DY, m.DY-m.SY)}]++
			}
		case proto.MsgFrameEnd:
			s.frames++
			if s.slow > 0 {
				time.Sleep(time.Duration(float64(s.frameBytes) * 8 / s.slow * float64(time.Second)))
			}
			s.lastFrame = time.Now()
			if s.logging && len(s.now) > 0 {
				s.log, s.logAt = append(s.log, s.now), append(s.logAt, s.lastFrame)
			}
			s.now, s.frameBytes = nil, 0
			if s.ahead != nil {
				s.ahead.FrameEnd()
			}
			s.c.Send(proto.MsgAck, true)
		case proto.MsgSession:
			copy(s.token[:], p)
			s.hasToken = len(p) == 16
		case proto.MsgResumed:
			s.resumed = int(p[0])
		case proto.MsgPreview:
			if s.fb == nil {
				s.t.Fatal("a preview before the picture's size")
			}
			if err := proto.DecodePreview(p, s.fb, s.w, s.h); err != nil {
				s.t.Fatal("the preview could not be shown:", err)
			}
			if s.previews == 0 {
				s.previewAt, s.previewKB = s.areas, len(p)>>10
			}
			s.previews++
		}
	}
}

func (s *standIn) still() bool {
	return s.frames > 0 && time.Since(s.lastFrame) > 1200*time.Millisecond
}

func differing(a, b []byte) int {
	n := 0
	for i := 0; i+3 < len(a) && i+3 < len(b); i += 4 {
		for k := 0; k < 3; k++ {
			if d := int(a[i+k]) - int(b[i+k]); d > 48 || d < -48 {
				n++
				break
			}
		}
	}
	return n
}

// TestLiveResume drops a connection without warning while the screen is
// scrolling, part of the way through a frame, and comes back for the
// picture. When the screen has gone still, the picture that was carried
// across the break must be the one the server sends afresh. Then it does
// the same on the still screen, where coming back should cost next to
// nothing.
func TestLiveResume(t *testing.T) {
	if os.Getenv("DESKBRIDGE_TEST_ADDR") == "" || os.Getenv("DESKBRIDGE_TEST_NEW") == "" {
		t.Skip("no server showing the right things to test against")
	}
	settings := []byte{30, 80, 0, 0, 0, 0, 0, 0, 0, proto.CanMove | proto.CanCache | proto.CanResume | proto.CanZstd}
	never := func() bool { return false }

	a := dialStandIn(t)
	a.c.Send(proto.MsgSettings, true, settings)
	a.pump(4500*time.Millisecond, 0, never) // into the scrolling
	a.pump(2*time.Second, 3, never)         // and a few areas further: very likely the middle of a frame
	if !a.hasToken {
		t.Fatal("the server gave no token to come back with")
	}
	a.nc.Close() // no goodbye
	t.Logf("dropped after %d whole frames, %d areas", a.frames, a.areas)

	// Back again, with the same picture.
	b := dialStandIn(t)
	defer b.nc.Close()
	b.fb, b.w, b.h = a.fb, a.w, a.h
	b.c.Send(proto.MsgResume, false, resume.Ask{Token: a.token, Frame: a.frames}.Encode())
	b.c.Send(proto.MsgSettings, true, settings)
	b.pump(3*time.Second, 0, func() bool { return b.resumed >= 0 })
	if b.resumed != 1 {
		t.Fatalf("the server did not let the client carry on (answer %d)", b.resumed)
	}
	b.pump(9*time.Second, 0, never) // the rest of the show
	b.pump(4*time.Second, 0, b.still)
	carried := append([]byte(nil), b.fb...)
	before := b.frames
	b.c.Send(proto.MsgRefresh, true)
	for i := range b.fb {
		b.fb[i] = 0x7F
	}
	b.pump(3*time.Second, 0, func() bool { return b.frames > before && b.still() })
	if wrong := differing(b.fb, carried); wrong > b.w*b.h/1000 {
		t.Errorf("the picture carried across the break differs from a fresh one in %d of %d pixels", wrong, b.w*b.h)
	} else {
		t.Logf("carried across the break and sent afresh agree (%d pixels apart)", wrong)
	}
	whole := b.c.Received() // (a measure of a whole picture, near enough: the refresh was the last thing)

	// Now on a still screen: drop and come back. Nothing has changed, so
	// next to nothing should need sending.
	fresh := append([]byte(nil), b.fb...)
	gotWhole := b.c.Received()
	_ = whole
	b.nc.Close()
	c := dialStandIn(t)
	defer c.nc.Close()
	c.fb, c.w, c.h = fresh, b.w, b.h
	c.c.Send(proto.MsgResume, false, resume.Ask{Token: b.token, Frame: b.frames}.Encode())
	c.c.Send(proto.MsgSettings, true, settings)
	c.pump(3*time.Second, 0, func() bool { return c.resumed >= 0 })
	c.pump(2*time.Second, 0, never)
	if c.resumed != 1 {
		t.Fatalf("the second return was not allowed (answer %d)", c.resumed)
	}
	t.Logf("coming back to a still screen took %d bytes and %d areas (the connection before received %d KB in all)", c.c.Received(), c.areas, gotWhole>>10)
	if c.areas > 4 || c.c.Received() > 20000 {
		t.Errorf("coming back to a still screen should send next to nothing, not %d areas in %d bytes", c.areas, c.c.Received())
	}

	// A token that is not known, or used twice, gets the whole picture.
	d := dialStandIn(t)
	defer d.nc.Close()
	d.c.Send(proto.MsgResume, false, resume.Ask{Token: b.token, Frame: b.frames}.Encode())
	d.c.Send(proto.MsgSettings, true, settings)
	d.pump(3*time.Second, 0, func() bool { return d.resumed >= 0 && d.frames > 0 })
	if d.resumed != 0 || d.areas < 5 {
		t.Errorf("a token already used should get the whole picture: answer %d, %d areas", d.resumed, d.areas)
	}
}
