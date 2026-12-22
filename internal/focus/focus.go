// Package focus works out where on the screen the person at the other end
// is looking, so that a server can send that part first and at its best.
//
// On a slow connection a large change crosses in pieces, a frame's worth
// at a time. The pieces used to go in the order they lie on the screen,
// top to bottom: so a letter typed near the foot of the screen, while a
// page above it was still arriving, waited for all of that. Looking is
// not top to bottom. It is where the pointer is, and where the typing is
// going. So what has changed is put in order of nearness to those places:
// that goes first, at the picture quality asked for, and the rest of the
// screen catches up behind it.
//
// Where the pointer is, the server is told. Where the typing is going it
// is told only sometimes (Windows knows where some programs' carets are),
// so it is also learned by watching: the small change that follows a key
// press is where the typing went.
package focus

import (
	"sort"
	"sync"
	"time"

	"deskbridge/internal/proto"
)

const (
	// Near is how close to a place being looked at an area must be, in
	// pixels, to be sent at the quality asked for whatever the link.
	Near = 160

	pointerFor = 10 * time.Second       // a pointer left alone this long is no longer where the eyes are
	typingFor  = 5 * time.Second        // nor is a place last typed at this long ago
	afterKey   = 400 * time.Millisecond // a change this soon after a key press may be the typing
	smallArea  = 120000                 // and is, if no more than this many pixels changed
)

// Point is a place on the screen.
type Point struct{ X, Y int }

// Tracker keeps note of where one connection's person is looking. Its
// methods may be called from any goroutine.
type Tracker struct {
	mu        sync.Mutex
	pointer   Point
	pointerAt time.Time
	typing    Point
	typingAt  time.Time
	keyAt     time.Time
	told      bool // the typing place was told, not learned
}

// Pointer notes where the pointer was put.
func (t *Tracker) Pointer(x, y int, now time.Time) {
	t.mu.Lock()
	t.pointer, t.pointerAt = Point{x, y}, now
	t.mu.Unlock()
}

// Click notes a press of a mouse button: where typing will go next, as
// likely as not.
func (t *Tracker) Click(x, y int, now time.Time) {
	t.mu.Lock()
	t.pointer, t.pointerAt = Point{x, y}, now
	t.typing, t.typingAt, t.told = Point{x, y}, now, false
	t.mu.Unlock()
}

// Key notes a key press.
func (t *Tracker) Key(now time.Time) {
	t.mu.Lock()
	t.keyAt = now
	if !t.typingAt.IsZero() {
		t.typingAt = now // still typing there, wherever it is
	}
	t.mu.Unlock()
}

// Caret notes where the system says the typing caret is.
func (t *Tracker) Caret(x, y int, now time.Time) {
	t.mu.Lock()
	t.typing, t.typingAt, t.told = Point{x, y}, now, true
	t.mu.Unlock()
}

// Changed is shown what has changed on the screen, each time the screen
// is compared: the small change that follows a key press is taken for
// where the typing is.
func (t *Tracker) Changed(rects []proto.Rect, now time.Time) {
	if len(rects) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.keyAt.IsZero() || now.Sub(t.keyAt) > afterKey || (t.told && now.Sub(t.typingAt) < time.Second) {
		return
	}
	total := 0
	for _, r := range rects {
		total += r.W * r.H
	}
	if total > smallArea {
		return // a page turned, a window opened: not a letter appearing
	}
	// Of several small changes (a clock ticking over as well, say), the
	// one nearest where the typing was, or failing that the pointer.
	from, known := t.typing, !t.typingAt.IsZero()
	if !known {
		from, known = t.pointer, !t.pointerAt.IsZero()
	}
	best, bestD := rects[0], int64(-1)
	for _, r := range rects {
		d := int64(0)
		if known {
			d = distance(r, from)
		}
		if bestD < 0 || d < bestD {
			best, bestD = r, d
		}
	}
	// The change is as wide as the tiles the screen is compared in, so
	// its middle is only near the letter; the height is truer. That is
	// near enough: what matters is which part of the screen.
	p := Point{best.X + best.W/2, best.Y + best.H/2}
	if known && inside(best, from) {
		p.X = from.X // the place already known lies in it: keep it across
	}
	t.typing, t.typingAt, t.told = p, now, false
	t.keyAt = time.Time{}
}

func inside(r proto.Rect, p Point) bool {
	return p.X >= r.X && p.Y >= r.Y && p.X < r.X+r.W && p.Y < r.Y+r.H
}

// distance is how far a place is from an area, squared; nothing if inside.
func distance(r proto.Rect, p Point) int64 {
	dx, dy := 0, 0
	if p.X < r.X {
		dx = r.X - p.X
	} else if p.X >= r.X+r.W {
		dx = p.X - (r.X + r.W - 1)
	}
	if p.Y < r.Y {
		dy = r.Y - p.Y
	} else if p.Y >= r.Y+r.H {
		dy = p.Y - (r.Y + r.H - 1)
	}
	return int64(dx)*int64(dx) + int64(dy)*int64(dy)
}

// Places are where the person is looking now: none, one or two of them.
func (t *Tracker) Places(now time.Time) []Point {
	t.mu.Lock()
	defer t.mu.Unlock()
	var at []Point
	if !t.typingAt.IsZero() && now.Sub(t.typingAt) <= typingFor {
		at = append(at, t.typing)
	}
	if !t.pointerAt.IsZero() && now.Sub(t.pointerAt) <= pointerFor {
		at = append(at, t.pointer)
	}
	return at
}

// Order puts areas in the order to send them: nearest to any of the
// places first, and otherwise as they were. It reports how many of them,
// at the front, are near enough to be sent at their best.
func Order(rects []proto.Rect, at []Point) (near int) {
	if len(at) == 0 || len(rects) == 0 {
		return 0
	}
	type placed struct {
		r proto.Rect
		d int64
	}
	all := make([]placed, len(rects))
	for i, r := range rects {
		d := distance(r, at[0])
		for _, p := range at[1:] {
			d = min(d, distance(r, p))
		}
		all[i] = placed{r, d}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].d < all[j].d })
	for i, p := range all {
		rects[i] = p.r
		if p.d <= Near*Near {
			near = i + 1
		}
	}
	return near
}
