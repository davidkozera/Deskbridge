package ahead

import (
	"testing"
	"time"

	"deskbridge/internal/proto"
)

// A page 1000 wide and 600 tall at (100, 80), which scrolls 100 pixels to
// a click of the wheel: wheel towards you (-120), contents up.
var page = proto.Rect{X: 100, Y: 80, W: 1000, H: 600}

// scrolled is the move a server reports when the page's contents go by
// pixels (negative: up).
func scrolled(by int) proto.Move {
	if by < 0 {
		return proto.Move{SX: page.X, SY: page.Y - by, DX: page.X, DY: page.Y, W: page.W, H: page.H + by}
	}
	return proto.Move{SX: page.X, SY: page.Y, DX: page.X, DY: page.Y + by, W: page.W, H: page.H - by}
}

const trip = 80 * time.Millisecond

type clock struct{ t time.Time }

func (c *clock) after(d time.Duration) time.Time { c.t = c.t.Add(d); return c.t }

// teach has the wheel turned twice with the server answering, as happens
// before anything is guessed.
func teach(t *testing.T, s *Scroller, c *clock) {
	t.Helper()
	for i := 0; i < 2; i++ {
		if s.Wheel(-120, 500, 300, trip, c.after(time.Second)) {
			t.Fatalf("guessed before it had learned (turn %d)", i)
		}
		s.Moved(scrolled(-100), c.after(trip))
		s.FrameEnd()
	}
	s.Tick(trip, c.after(time.Second))
	if _, on := s.Show(); on {
		t.Fatal("something on show after only learning")
	}
}

func TestLearnsThenGuesses(t *testing.T) {
	var s Scroller
	c := &clock{time.Unix(1000, 0)}
	teach(t, &s, c)

	if !s.Wheel(-120, 500, 300, trip, c.after(time.Second)) {
		t.Fatal("no guess after learning the same answer twice")
	}
	g, on := s.Show()
	if !on || g.By != -100 || g.Area != page {
		t.Fatalf("guess %+v %v, want the page up by 100", g, on)
	}
	// The real move arrives: the guess has become picture.
	if !s.Moved(scrolled(-100), c.after(trip)) {
		t.Fatal("the real move changed nothing")
	}
	if _, on := s.Show(); on {
		t.Fatal("still guessing after the picture caught up")
	}
	if n := s.Counts(); n.Guessed != 1 || n.Settled != 1 || n.Undone != 0 {
		t.Fatalf("counts %+v", n)
	}
}

// A program that scrolls smoothly answers one click with many small
// moves: the guess shrinks as they come and what is seen stays put.
func TestSmoothScrolling(t *testing.T) {
	var s Scroller
	c := &clock{time.Unix(1000, 0)}
	teach(t, &s, c)
	s.Wheel(-120, 500, 300, trip, c.after(time.Second))
	s.Wheel(-120, 500, 300, trip, c.after(20*time.Millisecond)) // and again before any answer
	if g, _ := s.Show(); g.By != -200 {
		t.Fatalf("two clicks show %d, want -200", g.By)
	}
	for i, want := range []int{-175, -150, -125, -100, -75, -50, -25, 0} {
		s.Moved(scrolled(-25), c.after(16*time.Millisecond))
		s.Drew(proto.Rect{X: page.X, Y: page.Y + page.H - 25, W: page.W, H: 25}) // what came into view
		s.FrameEnd()
		if g, _ := s.Show(); g.By != want {
			t.Fatalf("after %d small moves the guess is %d, want %d", i+1, g.By, want)
		}
	}
	if n := s.Counts(); n.Undone != 0 || n.Settled != 1 {
		t.Fatalf("counts %+v", n)
	}
}

// At the end of the page nothing moves: the guess is taken back, and no
// more are made until the page is seen to scroll again.
func TestEndOfPage(t *testing.T) {
	var s Scroller
	c := &clock{time.Unix(1000, 0)}
	teach(t, &s, c)
	s.Wheel(-120, 500, 300, trip, c.after(time.Second))
	if s.Tick(trip, c.after(100*time.Millisecond)) {
		t.Fatal("given up before there was time for an answer")
	}
	if !s.Tick(trip, c.after(400*time.Millisecond)) {
		t.Fatal("a guess nothing bore out was kept")
	}
	if _, on := s.Show(); on {
		t.Fatal("still on show")
	}
	if s.Wheel(-120, 500, 300, trip, c.after(time.Second)) {
		t.Fatal("guessed again at the end of the page")
	}
	// Back the other way: unguessed the first time, seen to move, and
	// then guessed again.
	s.Wheel(120, 500, 300, trip, c.after(time.Second))
	s.Moved(scrolled(100), c.after(trip))
	s.FrameEnd()
	if !s.Wheel(120, 500, 300, trip, c.after(time.Second)) {
		t.Fatal("no guess once the page was seen to scroll again")
	}
	if g, _ := s.Show(); g.By != 100 {
		t.Fatalf("guess %d, want 100 down", g.By)
	}
}

func TestNotGuessed(t *testing.T) {
	c := &clock{time.Unix(1000, 0)}
	// The pointer somewhere else.
	var s Scroller
	teach(t, &s, c)
	if s.Wheel(-120, 20, 20, trip, c.after(time.Second)) {
		t.Fatal("guessed with the pointer outside what scrolls")
	}
	// A quick connection.
	s = Scroller{}
	teach(t, &s, c)
	if s.Wheel(-120, 500, 300, 5*time.Millisecond, c.after(time.Second)) {
		t.Fatal("guessed on a connection too quick to need it")
	}
	s.SetMode(Always)
	s.Moved(scrolled(-100), c.after(5*time.Millisecond))
	if !s.Wheel(-120, 500, 300, 5*time.Millisecond, c.after(time.Second)) {
		t.Fatal("not guessed when told always to")
	}
	s.SetMode(Off)
	if _, on := s.Show(); on {
		t.Fatal("on show after being switched off")
	}
	// Two different answers teach nothing.
	s = Scroller{}
	s.Wheel(-120, 500, 300, trip, c.after(time.Second))
	s.Moved(scrolled(-100), c.after(trip))
	s.Wheel(-120, 500, 300, trip, c.after(time.Second))
	s.Moved(scrolled(-40), c.after(trip))
	if s.Wheel(-120, 500, 300, trip, c.after(time.Second)) {
		t.Fatal("guessed from two answers that disagree")
	}
}

// The answer arriving as new picture, with no move, ends the guess: or the
// new picture would be shown out of place.
func TestAnswerAsPicture(t *testing.T) {
	var s Scroller
	c := &clock{time.Unix(1000, 0)}
	teach(t, &s, c)
	s.Wheel(-120, 500, 300, trip, c.after(time.Second))
	// Something small (a blinking caret) is no reason.
	if s.Drew(proto.Rect{X: 300, Y: 300, W: 4, H: 20}) {
		t.Fatal("a small change ended the guess")
	}
	s.FrameEnd()
	if !s.Drew(proto.Rect{X: page.X, Y: page.Y, W: page.W, H: 200}) {
		t.Fatal("a third of the page arriving as picture did not end the guess")
	}
	if _, on := s.Show(); on {
		t.Fatal("still on show")
	}
	// And it is not held against what was learned.
	s.FrameEnd()
	if !s.Wheel(-120, 500, 300, trip, c.after(time.Second)) {
		t.Fatal("stopped guessing after an answer that came as picture")
	}
}

// Something else moving where the guess is (a window dragged across it)
// ends it, and it must be learned afresh.
func TestSomethingElseMoved(t *testing.T) {
	var s Scroller
	c := &clock{time.Unix(1000, 0)}
	teach(t, &s, c)
	s.Wheel(-120, 500, 300, trip, c.after(time.Second))
	if !s.Moved(proto.Move{SX: 200, SY: 200, DX: 260, DY: 230, W: 400, H: 300}, c.after(trip)) {
		t.Fatal("a sideways move left the guess standing")
	}
	if _, on := s.Show(); on {
		t.Fatal("still on show")
	}
	s.FrameEnd()
	s.Tick(trip, c.after(time.Second))
	if s.Wheel(-120, 500, 300, trip, c.after(time.Second)) {
		t.Fatal("guessed again without learning afresh")
	}
}

func TestReset(t *testing.T) {
	var s Scroller
	c := &clock{time.Unix(1000, 0)}
	teach(t, &s, c)
	s.Wheel(-120, 500, 300, trip, c.after(time.Second))
	if !s.Reset() {
		t.Fatal("Reset did not say a guess was on show")
	}
	if _, on := s.Show(); on || s.Active() {
		t.Fatal("on show after Reset")
	}
	if s.Wheel(-120, 500, 300, trip, c.after(time.Second)) {
		t.Fatal("guessed after forgetting")
	}
}

// How far ahead is limited to what can be shown.
func TestLimit(t *testing.T) {
	var s Scroller
	c := &clock{time.Unix(1000, 0)}
	teach(t, &s, c)
	for i := 0; i < 20; i++ {
		s.Wheel(-120, 500, 300, trip, c.after(5*time.Millisecond))
	}
	if g, _ := s.Show(); g.By != -480 {
		t.Fatalf("twenty clicks show %d, want no more than 480 (of 600)", g.By)
	}
}

func TestParts(t *testing.T) {
	up := Guess{Area: page, By: -100}.Parts()
	if up != (Parts{SrcY: 180, DstY: 80, Rows: 500, GapY: 580, GapRows: 100}) {
		t.Fatalf("up: %+v", up)
	}
	down := Guess{Area: page, By: 100}.Parts()
	if down != (Parts{SrcY: 80, DstY: 180, Rows: 500, GapY: 80, GapRows: 100}) {
		t.Fatalf("down: %+v", down)
	}
}

func TestGround(t *testing.T) {
	const w, h = 1200, 700
	pix := make([]byte, w*h*4)
	for i := 0; i < w*h; i++ {
		pix[i*4], pix[i*4+1], pix[i*4+2] = 250, 251, 252 // paper
		if i%7 == 0 {
			pix[i*4], pix[i*4+1], pix[i*4+2] = 10, 10, 10 // ink
		}
	}
	if b, g, r := Ground(pix, w, page); b != 250 || g != 251 || r != 252 {
		t.Fatalf("ground %d %d %d, want the paper", b, g, r)
	}
}
