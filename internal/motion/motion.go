// Package motion finds the part of the screen that is playing video.
//
// When something keeps moving (a film in a browser, a game in a window)
// it is worth sending as video, but only the part that moves: the rest of
// the screen is better left as it is, sharp. The Tracker here watches
// which tiles of the screen change, how often and how lately, and says
// which rectangle holds the ones that change like video does: many times
// a second, and still doing so now. A clock, a blinking cursor or a window
// opening do not qualify.
package motion

import (
	"time"

	"deskbridge/internal/proto"
)

const (
	window  = 250 * time.Millisecond // changes are counted over this long, and the stretch before it
	needed  = 4                      // changes in those two stretches that make a tile count as moving...
	recency = 130 * time.Millisecond // ...if the last of them was no longer ago than this
)

// Tracker is told what changed in each frame and says where motion is.
// The zero value is ready once Size has been called.
type Tracker struct {
	w, h, tile, cols, rows int
	cur, old               []uint8 // changes to each tile in this stretch and the one before
	last                   []int64 // when each last changed, in milliseconds from start
	start, turned          time.Time
}

// Size sets the screen's size and the size of a tile, forgetting
// everything if they are not what they were.
func (t *Tracker) Size(w, h, tile int) {
	if w == t.w && h == t.h && tile == t.tile && t.cur != nil {
		return
	}
	t.w, t.h, t.tile = w, h, tile
	t.cols, t.rows = (w+tile-1)/tile, (h+tile-1)/tile
	n := t.cols * t.rows
	t.cur, t.old, t.last = make([]uint8, n), make([]uint8, n), make([]int64, n)
	t.start, t.turned = time.Time{}, time.Time{}
}

// Reset forgets what has been seen.
func (t *Tracker) Reset() {
	clear(t.cur)
	clear(t.old)
	clear(t.last)
	t.turned = time.Time{}
}

// Add notes the areas that changed in the frame taken at now. skip, if
// given, says which tiles (by column and row) to leave out.
func (t *Tracker) Add(now time.Time, rects []proto.Rect, skip func(tx, ty int) bool) {
	if t.cur == nil {
		return
	}
	if t.start.IsZero() {
		t.start = now.Add(-time.Hour) // so that "never" is long ago
	}
	t.turn(now)
	ms := int64(now.Sub(t.start) / time.Millisecond)
	for _, r := range rects {
		if r.W <= 0 || r.H <= 0 {
			continue
		}
		for ty := max(r.Y, 0) / t.tile; ty <= (r.Y+r.H-1)/t.tile && ty < t.rows; ty++ {
			for tx := max(r.X, 0) / t.tile; tx <= (r.X+r.W-1)/t.tile && tx < t.cols; tx++ {
				if skip != nil && skip(tx, ty) {
					continue
				}
				i := ty*t.cols + tx
				if t.cur[i] < 250 {
					t.cur[i]++
				}
				t.last[i] = ms
			}
		}
	}
}

// turn moves on to the next stretch of time when the present one is over.
func (t *Tracker) turn(now time.Time) {
	switch since := now.Sub(t.turned); {
	case t.turned.IsZero() || since >= 2*window:
		clear(t.cur) // nothing was added for so long that neither stretch counts
		clear(t.old)
		t.turned = now
	case since >= window:
		t.cur, t.old = t.old, t.cur
		clear(t.cur)
		t.turned = now
	}
}

// Look says where the motion is at now: the rectangle that holds every
// moving tile, and how many pixels of moving tiles there are. If within
// is given, outside is how many of those pixels lie outside it.
func (t *Tracker) Look(now time.Time, within *proto.Rect) (box proto.Rect, area, outside int) {
	if t.cur == nil || t.start.IsZero() {
		return
	}
	t.turn(now)
	ms := int64(now.Sub(t.start) / time.Millisecond)
	x0, y0, x1, y1 := t.w, t.h, 0, 0
	for ty := 0; ty < t.rows; ty++ {
		for tx := 0; tx < t.cols; tx++ {
			i := ty*t.cols + tx
			if int(t.cur[i])+int(t.old[i]) < needed || ms-t.last[i] > int64(recency/time.Millisecond) {
				continue
			}
			px, py := tx*t.tile, ty*t.tile
			pw, ph := min(t.tile, t.w-px), min(t.tile, t.h-py)
			area += pw * ph
			x0, y0, x1, y1 = min(x0, px), min(y0, py), max(x1, px+pw), max(y1, py+ph)
			if within != nil && (px < within.X || py < within.Y || px+pw > within.X+within.W || py+ph > within.Y+within.H) {
				outside += pw * ph
			}
		}
	}
	if area > 0 {
		box = proto.Rect{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
	}
	return
}

// Whole is the region that is all of a w×h screen (less an odd last
// column or row, which video cannot carry).
func Whole(w, h int) proto.Rect { return proto.Rect{W: w &^ 1, H: h &^ 1} }

// Region turns the rectangle where motion is into the part of a w×h
// screen to send as video: on the tile grid, no smaller than least pixels
// each way, with even sides. When that is most of the screen it is all of
// it, since a video of nearly everything costs as much.
func Region(box proto.Rect, w, h, tile, least int) proto.Rect {
	whole := Whole(w, h)
	if box.W <= 0 || box.H <= 0 || w < 2*tile || h < 2*tile {
		return whole
	}
	x0, y0 := max(box.X, 0)/tile*tile, max(box.Y, 0)/tile*tile
	x1, y1 := min((box.X+box.W+tile-1)/tile*tile, whole.W), min((box.Y+box.H+tile-1)/tile*tile, whole.H)
	// Widen to the least size, keeping to the grid and to the screen.
	grow := func(a, b, limit int) (int, int) {
		for b-a < least && (a > 0 || b < limit) {
			if a > 0 {
				a -= tile
			}
			if b-a < least && b < limit {
				b = min(b+tile, limit)
			}
		}
		return a, b
	}
	x0, x1 = grow(x0, x1, whole.W)
	y0, y1 = grow(y0, y1, whole.H)
	r := proto.Rect{X: x0, Y: y0, W: (x1 - x0) &^ 1, H: (y1 - y0) &^ 1}
	if r.W < 2 || r.H < 2 || r.W*r.H*10 >= whole.W*whole.H*7 {
		return whole
	}
	return r
}

// Union is the smallest rectangle holding both.
func Union(a, b proto.Rect) proto.Rect {
	if a.W <= 0 || a.H <= 0 {
		return b
	}
	if b.W <= 0 || b.H <= 0 {
		return a
	}
	x0, y0 := min(a.X, b.X), min(a.Y, b.Y)
	x1, y1 := max(a.X+a.W, b.X+b.W), max(a.Y+a.H, b.Y+b.H)
	return proto.Rect{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
}

// Inside reports whether a lies wholly inside b.
func Inside(a, b proto.Rect) bool {
	return a.X >= b.X && a.Y >= b.Y && a.X+a.W <= b.X+b.W && a.Y+a.H <= b.Y+b.H
}

// Touches reports whether the two share any pixel.
func Touches(a, b proto.Rect) bool {
	return a.X < b.X+b.W && b.X < a.X+a.W && a.Y < b.Y+b.H && b.Y < a.Y+a.H
}

// Split divides changed areas between video and the ordinary way: in is
// what of them lies inside region, out is the rest, cut into rectangles.
func Split(rects []proto.Rect, region proto.Rect) (in, out []proto.Rect) {
	for _, r := range rects {
		if !Touches(r, region) {
			out = append(out, r)
			continue
		}
		x0, y0 := max(r.X, region.X), max(r.Y, region.Y)
		x1, y1 := min(r.X+r.W, region.X+region.W), min(r.Y+r.H, region.Y+region.H)
		in = append(in, proto.Rect{X: x0, Y: y0, W: x1 - x0, H: y1 - y0})
		if y0 > r.Y { // above
			out = append(out, proto.Rect{X: r.X, Y: r.Y, W: r.W, H: y0 - r.Y})
		}
		if y1 < r.Y+r.H { // below
			out = append(out, proto.Rect{X: r.X, Y: y1, W: r.W, H: r.Y + r.H - y1})
		}
		if x0 > r.X { // to the left
			out = append(out, proto.Rect{X: r.X, Y: y0, W: x0 - r.X, H: y1 - y0})
		}
		if x1 < r.X+r.W { // to the right
			out = append(out, proto.Rect{X: x1, Y: y0, W: r.X + r.W - x1, H: y1 - y0})
		}
	}
	return
}

// Area is how many pixels the rectangles cover, taking them not to overlap.
func Area(rects []proto.Rect) int {
	n := 0
	for _, r := range rects {
		n += r.W * r.H
	}
	return n
}
