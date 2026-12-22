// Package ahead lets a client show scrolling before the remote computer
// has answered.
//
// Turning the wheel used to do nothing on the screen until the turn had
// crossed to the remote computer, the program there had scrolled, and the
// new picture had come back. Over the internet that is a tenth of a second
// or more of nothing, and it is what makes a remote screen feel remote.
//
// A server tells its client about scrolling as "move this part of the
// picture you have" (proto.Move). So the client can learn, by watching,
// which part of the screen moves when the wheel turns and how far for each
// click of it. Once it has seen the same answer twice it stops waiting:
// the wheel turns, and it shows that part of its picture moved by that
// much straight away, with a plain band where what has scrolled into view
// is still to come. The real picture then arrives and takes over.
//
// The guess is only ever a way of showing the picture. The picture itself
// stays exactly what the server has said, so nothing else (kept pieces,
// carrying on after a break) is touched by a wrong guess, and a wrong
// guess is undone by showing the picture as it is.
//
// What is settled as real moves arrive is taken off the guess, so the two
// never add up. And the guess is given up at once when it turns out not to
// be what happened: nothing moved in time (the end of the page), another
// part of the screen moved, or the answer came as new picture and not as a
// move.
package ahead

import (
	"math"
	"sync"
	"time"

	"deskbridge/internal/proto"
)

const (
	// MinTrip is the round trip below which there is nothing to gain:
	// the real picture is there before a guess could be seen.
	MinTrip = 30 * time.Millisecond

	wheelClick = 120  // what one click of a wheel reports
	agree      = 0.15 // two answers this close are the same answer
	minArea    = 200  // a part of the screen smaller than this each way is not guessed at
	// A guess is given up when this share of its part of the screen has
	// arrived as new picture with no move: the answer is coming another way.
	asPicture = 0.25
)

// Mode is whether guessing is done.
type Mode int

const (
	Auto   Mode = iota // when the round trip is long enough to matter
	Off                // never
	Always             // whatever the round trip (for trying it out)
)

// Guess is what to show: the picture's Area as if its contents had moved
// down by By pixels (up, if negative). The band of Area left uncovered is
// still to come.
type Guess struct {
	Area proto.Rect
	By   int
}

// Counts says how the guessing has gone, for the record.
type Counts struct {
	Guessed int // turns of the wheel shown ahead
	Settled int // of those, ones the real picture then bore out
	Undone  int // guesses given up
	Learned int // times a part of the screen and its distance were learned
}

// Scroller does it for one connection. Its methods may be called from any
// goroutine.
type Scroller struct {
	mu   sync.Mutex
	mode Mode

	// What has been learned: wheel turned over Area moves it PerUnit
	// pixels for each unit the wheel reports (120 to a click).
	area    proto.Rect
	perUnit float64
	seen    int  // answers in a row that agreed
	hold    bool // the last guess came to nothing: wait to see a real move

	// What is being watched now, to learn from: since the wheel began
	// turning, how far it has turned and how far the screen has moved.
	watching  bool
	turned    int
	moved     int
	movedArea proto.Rect
	strayed   bool // something else moved, or it was not a plain scroll

	// The guess on show.
	pending   float64 // pixels shown ahead of the picture, signed
	shown     int     // pending as last given out
	inFrame   bool    // a move for the area has come in the frame now arriving
	asPicture int     // pixels of the area that have come as picture, with no move
	guessing  bool    // a guess is on show
	borne     bool    // and some of it has been borne out by a real move

	lastWheel time.Time
	lastMove  time.Time
	counts    Counts
}

// SetMode sets whether guessing is done. Off also drops any guess on show.
func (s *Scroller) SetMode(m Mode) {
	s.mu.Lock()
	s.mode = m
	if m == Off {
		s.drop()
		s.shown = 0
	}
	s.mu.Unlock()
}

// Reset forgets everything: for a picture of a new size, or one that has
// been away. It reports whether a guess was on show.
func (s *Scroller) Reset() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	mode, counts, was := s.mode, s.counts, s.shown != 0
	if s.pending != 0 {
		counts.Undone++
	}
	s.mode, s.counts = mode, counts
	s.area, s.perUnit, s.seen, s.hold = proto.Rect{}, 0, 0, false
	s.watching, s.turned, s.moved, s.movedArea, s.strayed = false, 0, 0, proto.Rect{}, false
	s.pending, s.shown, s.inFrame, s.asPicture, s.guessing, s.borne = 0, 0, false, 0, false, false
	s.lastWheel, s.lastMove = time.Time{}, time.Time{}
	return was
}

// Counts reports how it has gone so far.
func (s *Scroller) Counts() Counts {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counts
}

func (s *Scroller) drop() { s.pending, s.asPicture, s.guessing = 0, 0, false }

// patience is how long a guess waits for the picture to bear it out,
// counted from the last turn of the wheel or the last move seen.
func patience(trip time.Duration) time.Duration {
	return max(250*time.Millisecond, 2*trip+200*time.Millisecond)
}

func inside(r proto.Rect, x, y int) bool {
	return x >= r.X && y >= r.Y && x < r.X+r.W && y < r.Y+r.H
}

func overlap(a, b proto.Rect) int {
	w := min(a.X+a.W, b.X+b.W) - max(a.X, b.X)
	h := min(a.Y+a.H, b.Y+b.H) - max(a.Y, b.Y)
	if w <= 0 || h <= 0 {
		return 0
	}
	return w * h
}

func union(a, b proto.Rect) proto.Rect {
	if a.W <= 0 || a.H <= 0 {
		return b
	}
	if b.W <= 0 || b.H <= 0 {
		return a
	}
	x, y := min(a.X, b.X), min(a.Y, b.Y)
	return proto.Rect{X: x, Y: y, W: max(a.X+a.W, b.X+b.W) - x, H: max(a.Y+a.H, b.Y+b.H) - y}
}

// same reports whether two parts of the screen are near enough the same
// part: scrolling by different amounts moves slightly different rectangles.
func same(a, b proto.Rect) bool {
	both := overlap(a, b)
	return both > 0 && float64(both) >= 0.7*float64(max(a.W*a.H, b.W*b.H))
}

// Wheel is told of a turn of the wheel (upright scrolling only), by units
// as Windows reports them, with the pointer at x, y of the picture. trip
// is the connection's round trip. It reports whether what should be shown
// has changed.
func (s *Scroller) Wheel(units, x, y int, trip time.Duration, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if units == 0 {
		return false
	}
	s.settle(now, trip)
	if !s.watching {
		s.watching, s.turned, s.moved, s.movedArea, s.strayed = true, 0, 0, proto.Rect{}, false
	}
	s.turned += units
	s.lastWheel = now
	if s.mode == Off || (s.mode == Auto && trip < MinTrip) {
		return s.changed()
	}
	if s.seen < 2 || s.hold || !inside(s.area, x, y) {
		return s.changed()
	}
	want := s.pending + s.perUnit*float64(units)
	// No further than can be shown: most of the area must stay picture.
	limit := 0.8 * float64(s.area.H)
	want = min(max(want, -limit), limit)
	if !s.guessing {
		s.guessing, s.asPicture, s.borne = true, 0, false
	}
	s.counts.Guessed++
	s.pending = want
	return s.changed()
}

// changed notes what is now on show and reports whether it differs.
func (s *Scroller) changed() bool {
	by := int(math.Round(s.pending))
	if by == s.shown {
		return false
	}
	s.shown = by
	return true
}

// Moved is told of a move the server has made in the picture, as it is
// applied. It reports whether what should be shown has changed.
func (s *Scroller) Moved(m proto.Move, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	by := m.DY - m.SY
	plain := m.DX == m.SX && by != 0 && m.W >= minArea && m.H+abs(by) >= minArea
	part := union(m.To(), proto.Rect{X: m.SX, Y: m.SY, W: m.W, H: m.H})
	if s.watching {
		if !plain || (s.movedArea.W > 0 && overlap(s.movedArea, part) == 0) {
			s.strayed = true // not a plain scroll, or two parts of the screen moved
		} else {
			s.moved += by
			s.movedArea = union(s.movedArea, part)
		}
	}
	if !plain {
		if s.pending != 0 && overlap(part, s.area) > 0 {
			s.undo() // something moved there that was no scroll
			return s.changed()
		}
		return false
	}
	if s.pending == 0 {
		if s.hold && same(part, s.area) {
			s.hold = false // it scrolls again
		}
		return false
	}
	if !same(part, s.area) {
		if overlap(part, s.area) > 0 {
			s.undo() // another part of the screen is what moved
			return s.changed()
		}
		return false
	}
	// Part of the guess, or all of it, has become picture.
	s.lastMove, s.inFrame, s.borne, s.asPicture = now, true, true, 0
	left := s.pending - float64(by)
	if left*s.pending <= 0 || math.Abs(left) < 1 {
		// All of it (or more: then the picture simply shows more).
		s.drop()
		s.counts.Settled++
	} else {
		s.pending = left
	}
	return s.changed()
}

// Drew is told of an area of new picture drawn, other than by a move. A
// guess whose answer is arriving as picture and not as a move is given up.
// It reports whether what should be shown has changed.
func (s *Scroller) Drew(r proto.Rect) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == 0 || s.inFrame {
		return false // (new picture that comes with a move is what scrolled into view)
	}
	s.asPicture += overlap(r, s.area)
	if float64(s.asPicture) < asPicture*float64(s.area.W*s.area.H) {
		return false
	}
	// Not counted against what was learned: the page may well have
	// scrolled as guessed. But there is no telling, so the picture as it
	// is must be shown.
	s.drop()
	s.counts.Undone++
	return s.changed()
}

// FrameEnd is told that a frame has wholly arrived.
func (s *Scroller) FrameEnd() {
	s.mu.Lock()
	s.inFrame = false
	s.mu.Unlock()
}

// Covered is told that video now covers part of the screen: nothing is
// guessed where a film is showing.
func (s *Scroller) Covered(part proto.Rect) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == 0 || overlap(part, s.area) == 0 {
		return false
	}
	s.drop()
	s.counts.Undone++
	return s.changed()
}

// undo gives a guess up as wrong.
func (s *Scroller) undo() {
	s.drop()
	s.counts.Undone++
	s.seen = 0
}

// Tick is called now and then while a guess is on show (and may be called
// at any time). It reports whether what should be shown has changed.
func (s *Scroller) Tick(trip time.Duration, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settle(now, trip)
	return s.changed()
}

// settle gives up a guess nothing has borne out in time, and learns from
// what has been watched once the wheel and the screen have come to rest.
func (s *Scroller) settle(now time.Time, trip time.Duration) {
	wait := patience(trip)
	last := s.lastWheel
	if s.lastMove.After(last) {
		last = s.lastMove
	}
	if now.Sub(last) < wait {
		return
	}
	if s.pending != 0 {
		// Nothing more is coming. If nothing came at all, this is very
		// likely the end of the page: wait to see it scroll again
		// before guessing again.
		if !s.borne {
			s.hold = true
		}
		s.drop()
		s.counts.Undone++
	}
	if !s.watching {
		return
	}
	s.watching = false
	if s.strayed || s.moved == 0 || s.turned == 0 || s.movedArea.W < minArea || s.movedArea.H < minArea {
		return // nothing to learn from (and nothing unlearned by it)
	}
	per := float64(s.moved) / float64(s.turned)
	if math.Abs(per)*wheelClick < 4 || math.Abs(per)*wheelClick > float64(s.movedArea.H) {
		return
	}
	if s.seen > 0 && same(s.movedArea, s.area) && math.Abs(per-s.perUnit) <= agree*math.Abs(s.perUnit) {
		s.seen++
		// The same answer, near enough: keep the middle of the two, and
		// the larger part of the screen (a longer scroll shows more of it).
		s.perUnit = (s.perUnit + per) / 2
		s.area = union(s.area, s.movedArea)
	} else {
		s.area, s.perUnit, s.seen = s.movedArea, per, 1
	}
	s.hold = false
	s.counts.Learned++
}

// Show is what to show now, if anything but the picture as it is.
func (s *Scroller) Show() (Guess, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shown == 0 {
		return Guess{}, false
	}
	return Guess{Area: s.area, By: s.shown}, true
}

// Area is the part of the screen last learned to scroll (empty if none).
func (s *Scroller) Area() proto.Rect {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.area
}

// Active reports whether a guess is on show (and Tick is wanted).
func (s *Scroller) Active() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pending != 0 || s.shown != 0
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// Parts works out how to draw a guess: the rows of the picture to take
// (from row SrcY, Rows of them), where they go (to row DstY), and the band
// left with nothing to show (from row GapY, GapRows of them). All are
// within the guess's area, which gives the columns.
type Parts struct{ SrcY, DstY, Rows, GapY, GapRows int }

// Parts of a guess.
func (g Guess) Parts() Parts {
	by := g.By
	if by > g.Area.H {
		by = g.Area.H
	}
	if by < -g.Area.H {
		by = -g.Area.H
	}
	if by >= 0 { // contents move down: the band is at the top
		return Parts{SrcY: g.Area.Y, DstY: g.Area.Y + by, Rows: g.Area.H - by, GapY: g.Area.Y, GapRows: by}
	}
	return Parts{SrcY: g.Area.Y - by, DstY: g.Area.Y, Rows: g.Area.H + by, GapY: g.Area.Y + g.Area.H + by, GapRows: -by}
}

// Ground picks the colour to fill the band with: the commonest colour in
// the area of the picture (BGRA, w pixels wide), which for a page of text
// is its paper. It returns blue, green and red.
func Ground(pix []byte, w int, area proto.Rect) (b, g, r byte) {
	if area.W <= 0 || area.H <= 0 || w <= 0 {
		return
	}
	count := map[uint32]int{}
	best, most := uint32(0), 0
	for j := 0; j < 24; j++ {
		y := area.Y + (2*j+1)*area.H/48
		for i := 0; i < 32; i++ {
			x := area.X + (2*i+1)*area.W/64
			o := (y*w + x) * 4
			if o < 0 || o+3 >= len(pix) {
				continue
			}
			c := uint32(pix[o]) | uint32(pix[o+1])<<8 | uint32(pix[o+2])<<16
			count[c]++
			if count[c] > most {
				best, most = c, count[c]
			}
		}
	}
	return byte(best), byte(best >> 8), byte(best >> 16)
}

// Render gives the picture (BGRA, w pixels wide) as it is shown with a
// guess: a copy with the guess's area moved and its band filled. Clients
// draw this straight to their windows in their own way; this is the same
// thing done plainly, to say exactly what is meant and to test against.
func Render(pix []byte, w int, g Guess) []byte {
	out := append([]byte(nil), pix...)
	a, p := g.Area, g.Parts()
	b, gr, r := Ground(pix, w, a)
	for y := p.GapY; y < p.GapY+p.GapRows; y++ {
		for x := a.X; x < a.X+a.W; x++ {
			o := (y*w + x) * 4
			out[o], out[o+1], out[o+2] = b, gr, r
		}
	}
	for i := 0; i < p.Rows; i++ {
		src := ((p.SrcY+i)*w + a.X) * 4
		dst := ((p.DstY+i)*w + a.X) * 4
		copy(out[dst:dst+a.W*4], pix[src:src+a.W*4])
	}
	return out
}
