package motion

import (
	"testing"
	"time"

	"deskbridge/internal/proto"
)

const tile = 64

// play feeds a tracker frames for a while: every `each`, the given areas.
func play(t *Tracker, from time.Time, length, each time.Duration, rects ...proto.Rect) time.Time {
	for at := from; at.Before(from.Add(length)); at = at.Add(each) {
		t.Add(at, rects, nil)
	}
	return from.Add(length)
}

func TestVideoIsFound(t *testing.T) {
	var tr Tracker
	tr.Size(3840, 2160, tile)
	film := proto.Rect{X: 640, Y: 320, W: 1280, H: 704}
	now := play(&tr, time.Now(), time.Second, time.Second/24, film)
	box, area, _ := tr.Look(now, nil)
	if box != film || area != film.W*film.H {
		t.Fatalf("a film at %v was seen as %v (%d pixels)", film, box, area)
	}
	// It stops: within a moment nothing is moving any more.
	if _, area, _ := tr.Look(now.Add(200*time.Millisecond), nil); area != 0 {
		t.Fatalf("still %d pixels moving 200 ms after the film stopped", area)
	}
}

func TestNotVideo(t *testing.T) {
	now := time.Now()
	for name, feed := range map[string]func(*Tracker) time.Time{
		"a clock": func(tr *Tracker) time.Time {
			return play(tr, now, 5*time.Second, time.Second, proto.Rect{X: 3700, Y: 2100, W: 64, H: 64})
		},
		"a blinking cursor": func(tr *Tracker) time.Time {
			return play(tr, now, 5*time.Second, 500*time.Millisecond, proto.Rect{X: 500, Y: 500, W: 64, H: 64})
		},
		"a window opening": func(tr *Tracker) time.Time { // three frames and done
			end := play(tr, now, 50*time.Millisecond, 17*time.Millisecond, proto.Rect{X: 0, Y: 0, W: 1920, H: 1080})
			return end.Add(150 * time.Millisecond)
		},
	} {
		var tr Tracker
		tr.Size(3840, 2160, tile)
		end := feed(&tr)
		if box, area, _ := tr.Look(end, nil); area != 0 {
			t.Errorf("%s was taken for video: %v, %d pixels", name, box, area)
		}
	}
}

// Frames in which nothing changed come between a film's own: at 60 frames
// a second a 24-a-second film changes in fewer than half of them.
func TestStillFramesBetween(t *testing.T) {
	var tr Tracker
	tr.Size(1920, 1080, tile)
	film := proto.Rect{X: 0, Y: 0, W: 1280, H: 704}
	start := time.Now()
	for i := 0; i < 60; i++ {
		at := start.Add(time.Duration(i) * time.Second / 60)
		if i*24/60 != (i-1)*24/60 {
			tr.Add(at, []proto.Rect{film}, nil)
		} else {
			tr.Add(at, nil, nil)
		}
		if i > 30 {
			if _, area, _ := tr.Look(at, nil); area != film.W*film.H {
				t.Fatalf("frame %d: the film dropped out (%d pixels moving)", i, area)
			}
		}
	}
}

func TestOutsideAndSkip(t *testing.T) {
	var tr Tracker
	tr.Size(1920, 1080, tile)
	film, other := proto.Rect{X: 0, Y: 0, W: 640, H: 384}, proto.Rect{X: 1280, Y: 640, W: 128, H: 128}
	now := play(&tr, time.Now(), time.Second, 20*time.Millisecond, film, other)
	box, area, outside := tr.Look(now, &film)
	if outside != other.W*other.H || area != film.W*film.H+outside {
		t.Fatalf("area %d, outside %d", area, outside)
	}
	if want := Union(film, other); box != want {
		t.Fatalf("box %v, want %v", box, want)
	}
	// Tiles that are only waiting their turn to be sent are not motion.
	tr.Reset()
	start := now.Add(time.Second)
	for at := start; at.Before(start.Add(time.Second)); at = at.Add(20 * time.Millisecond) {
		tr.Add(at, []proto.Rect{film, other}, func(tx, ty int) bool { return tx >= 20 })
		now = at
	}
	if box, _, _ := tr.Look(now, nil); box != film {
		t.Fatalf("with the other area skipped the box should be the film, not %v", box)
	}
}

func TestRegion(t *testing.T) {
	const w, h = 3840, 2160
	for _, c := range []struct {
		box, want proto.Rect
	}{
		{proto.Rect{X: 650, Y: 330, W: 1270, H: 700}, proto.Rect{X: 640, Y: 320, W: 1280, H: 768}}, // out to the grid
		{proto.Rect{X: 64, Y: 64, W: 3600, H: 1900}, Whole(w, h)},                                  // most of the screen
		{proto.Rect{}, Whole(w, h)},
		{proto.Rect{X: 1000, Y: 1000, W: 10, H: 10}, proto.Rect{X: 832, Y: 832, W: 256, H: 256}}, // no smaller than the least
		{proto.Rect{X: 3800, Y: 2100, W: 40, H: 60}, proto.Rect{X: 3584, Y: 1856, W: 256, H: 304}},
	} {
		got := Region(c.box, w, h, tile, 256)
		if got != c.want {
			t.Errorf("Region(%v) = %v, want %v", c.box, got, c.want)
		}
		if got.W&1 != 0 || got.H&1 != 0 || got.X < 0 || got.Y < 0 || got.X+got.W > w || got.Y+got.H > h {
			t.Errorf("Region(%v) = %v does not fit", c.box, got)
		}
	}
	// A screen with an odd width: its last column is left to the ordinary way.
	if got := Region(proto.Rect{X: 1100, Y: 0, W: 266, H: 400}, 1367, 768, tile, 256); got.X+got.W != 1366 || got.W&1 != 0 {
		t.Errorf("odd screen: %v", got)
	}
	// A screen too small to be worth dividing.
	if got := Region(proto.Rect{X: 0, Y: 0, W: 64, H: 64}, 100, 100, tile, 256); got != Whole(100, 100) {
		t.Errorf("small screen: %v", got)
	}
}

func TestSplit(t *testing.T) {
	region := proto.Rect{X: 128, Y: 64, W: 256, H: 128}
	rects := []proto.Rect{
		{X: 0, Y: 0, W: 512, H: 64},      // above: all outside
		{X: 0, Y: 64, W: 512, H: 64},     // straddles left and right
		{X: 192, Y: 128, W: 64, H: 64},   // all inside
		{X: 320, Y: 128, W: 192, H: 100}, // inside, right and below
	}
	in, out := Split(rects, region)
	if Area(in)+Area(out) != Area(rects) {
		t.Fatalf("pixels lost or made: %d in + %d out != %d", Area(in), Area(out), Area(rects))
	}
	for _, r := range in {
		if !Inside(r, region) {
			t.Errorf("%v is not inside the region", r)
		}
	}
	for _, r := range out {
		if Touches(r, region) {
			t.Errorf("%v should be outside the region", r)
		}
	}
	if Area(in) != 64*256+64*64+64*64 {
		t.Errorf("inside area %d", Area(in))
	}
}
