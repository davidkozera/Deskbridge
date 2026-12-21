package proto

import (
	"encoding/binary"
)

// Moving part of the picture.
//
// When a page is scrolled, most of what changes on the screen is the same
// pixels as before, a little higher or lower. Sending those again is the
// dearest way to say so. A Move tells the client to shift a rectangle of
// the picture it already has; after that only what is really new (the
// strip that scrolled into view, a header that stayed put) is sent.
//
// A move need not be exact. The sender applies it to its own copy of what
// the client has and then compares as usual, so anything the move got
// wrong is simply sent afterwards. What matters is only that both ends
// apply the same moves in the same order.

// Move says that the W×H rectangle at (SX, SY) now belongs at (DX, DY).
type Move struct{ SX, SY, DX, DY, W, H int }

// Fits reports whether both of its rectangles lie inside a w×h picture.
func (m Move) Fits(w, h int) bool {
	return m.W > 0 && m.H > 0 && m.SX >= 0 && m.SY >= 0 && m.DX >= 0 && m.DY >= 0 &&
		m.SX+m.W <= w && m.DX+m.W <= w && m.SY+m.H <= h && m.DY+m.H <= h
}

// To is the rectangle it fills.
func (m Move) To() Rect { return Rect{m.DX, m.DY, m.W, m.H} }

// Encode is its form in MsgMove.
func (m Move) Encode() []byte {
	b := make([]byte, 0, 12)
	for _, v := range []int{m.SX, m.SY, m.DX, m.DY, m.W, m.H} {
		b = binary.LittleEndian.AppendUint16(b, uint16(v))
	}
	return b
}

// DecodeMove reads what Encode wrote.
func DecodeMove(p []byte) (Move, bool) {
	if len(p) < 12 {
		return Move{}, false
	}
	v := func(i int) int { return int(binary.LittleEndian.Uint16(p[2*i:])) }
	return Move{v(0), v(1), v(2), v(3), v(4), v(5)}, true
}

// ApplyMove carries out a move on a picture w pixels wide (BGRA, rows one
// after another). The two rectangles may overlap. It reports false, having
// done nothing, if the move does not fit the picture.
func ApplyMove(pix []byte, w, h int, m Move) bool {
	if !m.Fits(w, h) || len(pix) < w*h*4 {
		return false
	}
	if m.SX == m.DX && m.SY == m.DY {
		return true
	}
	n := m.W * 4
	row := func(y int) {
		s, d := ((m.SY+y)*w+m.SX)*4, ((m.DY+y)*w+m.DX)*4
		copy(pix[d:d+n], pix[s:s+n]) // copy allows for the two overlapping
	}
	if m.DY <= m.SY {
		for y := 0; y < m.H; y++ {
			row(y)
		}
	} else {
		for y := m.H - 1; y >= 0; y-- { // moving down: last row first, so no row is read after it was overwritten
			row(y)
		}
	}
	return true
}

// Scroll looks for scrolling: for the largest part of what changed
// between two pictures being what was there before, moved up or down.
// The zero value is ready to use; keeping one saves it making its notes
// afresh each time.
type Scroll struct {
	was, now [scrollStrips][]uint64 // a number for each row of each strip, before and after
}

const (
	scrollStrips = 8   // upright strips of the changed part that are looked at
	scrollStripW = 32  // how wide each is, in pixels
	scrollMin    = 128 // the least height and width worth the trouble
)

func rowSum(b []byte) uint64 {
	h := uint64(14695981039346656037)
	for len(b) >= 8 {
		h = (h ^ binary.LittleEndian.Uint64(b)) * 1099511628211
		h ^= h >> 29
		b = b[8:]
	}
	return h
}

// Find returns the move that best explains the difference between prev
// and cur (both w×h BGRA), given the areas where they differ, or false if
// scrolling does not explain most of it.
func (s *Scroll) Find(cur, prev []byte, w, h int, rects []Rect) (Move, bool) {
	if len(rects) == 0 || len(cur) < w*h*4 || len(prev) < w*h*4 {
		return Move{}, false
	}
	// The part that changed.
	x0, y0, x1, y1 := w, h, 0, 0
	for _, r := range rects {
		x0, y0 = min(x0, r.X), min(y0, r.Y)
		x1, y1 = max(x1, r.X+r.W), max(y1, r.Y+r.H)
	}
	x0, y0, x1, y1 = max(x0, 0), max(y0, 0), min(x1, w), min(y1, h)
	bw, bh := x1-x0, y1-y0
	if bw < scrollMin || bh < scrollMin {
		return Move{}, false
	}
	// A number for each row of each strip, in both pictures.
	stripAt := func(i int) int { return x0 + (bw-scrollStripW)*i/(scrollStrips-1) }
	for i := 0; i < scrollStrips; i++ {
		if cap(s.was[i]) < bh {
			s.was[i], s.now[i] = make([]uint64, bh), make([]uint64, bh)
		}
		s.was[i], s.now[i] = s.was[i][:bh], s.now[i][:bh]
		x := stripAt(i)
		for y := 0; y < bh; y++ {
			o := ((y0+y)*w + x) * 4
			s.was[i][y] = rowSum(prev[o : o+scrollStripW*4])
			s.now[i][y] = rowSum(cur[o : o+scrollStripW*4])
		}
	}
	// Which shift do the rows vote for? A few dozen rows of each strip
	// are asked where they came from; a row that could have come from
	// many places (blank ones, mostly) has no say.
	votes := map[int]int{}
	asked := 0
	const probes = 24
	for i := 0; i < scrollStrips; i++ {
		was, now := s.was[i], s.now[i]
		for p := 0; p < probes; p++ {
			y := (2*p + 1) * bh / (2 * probes)
			if now[y] == was[y] {
				continue // this row did not change here
			}
			// Up to a few places it could have come from all get a say
			// (lists and tables repeat themselves); the true shift is the
			// one that rows agree on.
			var from [4]int
			found := 0
			for py, v := range was {
				if v == now[y] {
					if found == len(from) {
						found++
						break
					}
					from[found] = py
					found++
				}
			}
			if found >= 1 && found <= len(from) {
				for _, py := range from[:found] {
					if py != y {
						votes[y-py]++
					}
				}
				asked++
			}
		}
	}
	dy, most := 0, 0
	for d, n := range votes {
		if n > most || (n == most && abs(d) < abs(dy)) {
			dy, most = d, n
		}
	}
	if dy == 0 || most < 6 || most*2 < asked || abs(dy) > bh-64 {
		return Move{}, false
	}
	// Which strips moved that way, row by row? The widest run of strips
	// side by side that did is the part that scrolled.
	ya, yb := max(0, dy), min(bh, bh+dy) // rows whose source lies inside the changed part too
	match := func(i, y int) bool { return s.now[i][y] == s.was[i][y-dy] }
	var moved [scrollStrips]bool
	for i := 0; i < scrollStrips; i++ {
		n := 0
		for y := ya; y < yb; y++ {
			if match(i, y) {
				n++
			}
		}
		moved[i] = n*10 >= (yb-ya)*6
	}
	first, last, run := -1, -1, 0
	for i := 0; i <= scrollStrips; i++ {
		if i < scrollStrips && moved[i] {
			run++
			continue
		}
		if run > last-first+1 || first < 0 && run > 0 {
			first, last = i-run, i-1
		}
		run = 0
	}
	if first < 0 || last-first < 1 {
		return Move{}, false
	}
	// From the first row that moved to the last.
	all := func(y int) bool {
		for i := first; i <= last; i++ {
			if !match(i, y) {
				return false
			}
		}
		return true
	}
	for ya < yb && !all(ya) {
		ya++
	}
	for yb > ya && !all(yb-1) {
		yb--
	}
	good := 0
	for y := ya; y < yb; y++ {
		if all(y) {
			good++
		}
	}
	if yb-ya < 64 || good*10 < (yb-ya)*7 {
		return Move{}, false
	}
	// Sideways, it reaches as far as the strips that moved do: to the
	// edge of the changed part if the outermost strip is one of them,
	// otherwise half way to the next strip.
	left, right := x0, x1
	if first > 0 {
		left = (stripAt(first-1) + scrollStripW + stripAt(first)) / 2
	}
	if last < scrollStrips-1 {
		right = (stripAt(last) + scrollStripW + stripAt(last+1)) / 2
	}
	m := Move{SX: left, SY: y0 + ya - dy, DX: left, DY: y0 + ya, W: right - left, H: yb - ya}
	if m.W < scrollMin || !m.Fits(w, h) {
		return Move{}, false
	}
	return m, true
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
