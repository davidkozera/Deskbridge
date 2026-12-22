package focus

import (
	"testing"
	"time"

	"deskbridge/internal/proto"
)

// A screen of strips, 1920 wide and 64 tall, top to bottom.
func strips(n int) []proto.Rect {
	var r []proto.Rect
	for i := 0; i < n; i++ {
		r = append(r, proto.Rect{X: 0, Y: i * 64, W: 1920, H: 64})
	}
	return r
}

func TestOrder(t *testing.T) {
	// Nothing known: left as it was.
	r := strips(16)
	if near := Order(r, nil); near != 0 || r[0].Y != 0 || r[15].Y != 15*64 {
		t.Fatalf("with nowhere to look the order changed (near %d)", near)
	}
	// Looking at row 800: that strip first, then its neighbours outwards.
	near := Order(r, []Point{{600, 800}})
	if r[0].Y != 768 {
		t.Fatalf("first is the strip at %d, want 768", r[0].Y)
	}
	for i := 1; i < len(r); i++ {
		a, b := distance(r[i-1], Point{600, 800}), distance(r[i], Point{600, 800})
		if a > b {
			t.Fatalf("out of order at %d", i)
		}
	}
	// Strips within 160 pixels of row 800: 640..959 → those at 576 (ends 639: 161 away, no), 640, 704, 768, 832, 896, 960 (160 away, yes).
	if near != 6 {
		t.Fatalf("%d strips near, want 6", near)
	}
	// Two places: the nearer of the two counts.
	r = strips(16)
	Order(r, []Point{{600, 800}, {100, 10}})
	if !(r[0].Y == 0 || r[0].Y == 768) || !(r[1].Y == 0 || r[1].Y == 768) {
		t.Fatalf("with two places the first two are %d and %d", r[0].Y, r[1].Y)
	}
}

func TestWhereLooking(t *testing.T) {
	var f Tracker
	now := time.Unix(1000, 0)
	if len(f.Places(now)) != 0 {
		t.Fatal("places before anything happened")
	}
	f.Pointer(300, 200, now)
	if p := f.Places(now); len(p) != 1 || p[0] != (Point{300, 200}) {
		t.Fatalf("after a pointer move: %v", p)
	}
	// A pointer left alone stops counting.
	if len(f.Places(now.Add(11*time.Second))) != 0 {
		t.Fatal("a pointer left alone still counts")
	}
	// A click is where typing goes; typing keeps it alive.
	f.Click(400, 900, now)
	for i := 1; i <= 8; i++ {
		f.Key(now.Add(time.Duration(i) * time.Second))
	}
	if p := f.Places(now.Add(9 * time.Second)); len(p) != 2 || p[0] != (Point{400, 900}) {
		t.Fatalf("while typing: %v", p)
	}
	if len(f.Places(now.Add(30*time.Second))) != 0 {
		t.Fatal("somewhere typed at long ago still counts")
	}
}

// With no click to go by (the keyboard moved the caret), the small change
// that follows a key press is where the typing is.
func TestTypingLearned(t *testing.T) {
	var f Tracker
	now := time.Unix(1000, 0)
	f.Pointer(1800, 50, now)
	f.Key(now)
	// A page of changes is not a letter.
	f.Changed(strips(16), now.Add(30*time.Millisecond))
	if p := f.Places(now.Add(40 * time.Millisecond)); len(p) != 1 {
		t.Fatalf("a large change was taken for typing: %v", p)
	}
	// A letter at (500, 640) and a clock at the far corner.
	f.Changed([]proto.Rect{{X: 448, Y: 640, W: 128, H: 64}}, now.Add(50*time.Millisecond))
	p := f.Places(now.Add(60 * time.Millisecond))
	if len(p) != 2 || p[0] != (Point{512, 672}) {
		t.Fatalf("typing place %v, want the middle of the small change", p)
	}
	// The next letter, with the clock ticking too: the change nearer the
	// last typing place is the one.
	f.Key(now.Add(time.Second))
	f.Changed([]proto.Rect{{X: 1792, Y: 1024, W: 128, H: 64}, {X: 512, Y: 640, W: 128, H: 64}}, now.Add(time.Second+20*time.Millisecond))
	if p := f.Places(now.Add(time.Second + 30*time.Millisecond)); p[0].Y != 672 || p[0].X > 700 {
		t.Fatalf("typing place %v jumped to the clock", p)
	}
	// A change with no key press before it teaches nothing.
	f.Changed([]proto.Rect{{X: 0, Y: 0, W: 64, H: 64}}, now.Add(3*time.Second))
	if p := f.Places(now.Add(3 * time.Second)); p[0].Y != 672 {
		t.Fatalf("a change with no key moved the typing place: %v", p)
	}
	// What the system says about the caret is believed over watching.
	f.Caret(900, 300, now.Add(4*time.Second))
	f.Key(now.Add(4*time.Second + 10*time.Millisecond))
	f.Changed([]proto.Rect{{X: 0, Y: 0, W: 64, H: 64}}, now.Add(4*time.Second+20*time.Millisecond))
	if p := f.Places(now.Add(4*time.Second + 30*time.Millisecond)); p[0] != (Point{900, 300}) {
		t.Fatalf("typing place %v, want the caret the system reported", p)
	}
}
