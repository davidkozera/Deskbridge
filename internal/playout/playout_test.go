package playout

import (
	"math/rand"
	"testing"
	"time"
)

// Frames captured evenly and delayed unevenly by the network must come
// out evenly again, each a fixed time after its capture.
func TestEvenOut(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	start := time.Unix(1000, 0)
	const frame = 16667 * time.Microsecond
	const netBest = 30 * time.Millisecond
	delay := 100 * time.Millisecond
	var c Clock
	var prev time.Time
	worst := time.Duration(0)
	for i := 0; i < 600; i++ {
		captured := time.Duration(i) * frame
		hold := time.Duration(rng.Intn(40)) * time.Millisecond // up to 40 ms of jitter
		if i%50 == 0 {
			hold = 0 // now and then one gets through unhindered
		}
		arrived := start.Add(captured + netBest + hold)
		show := c.ShowAt(uint32(5000+captured/time.Millisecond), arrived, delay)
		if show.Before(arrived) {
			t.Fatalf("frame %d shown before it arrived", i)
		}
		if i > 100 { // once the best case has been seen
			gap := show.Sub(prev)
			if off := gap - frame; off > 2*time.Millisecond || off < -2*time.Millisecond {
				if off < 0 {
					off = -off
				}
				worst = max(worst, off)
			}
			// A fixed time after capture: the network's best, plus the delay.
			want := start.Add(captured + netBest + delay)
			if d := show.Sub(want); d > 3*time.Millisecond || d < -3*time.Millisecond {
				t.Fatalf("frame %d shown %v from where it belongs", i, d)
			}
		}
		prev = show
	}
	if worst > 0 {
		t.Fatalf("frames came out unevenly: off by up to %v", worst)
	}
	if j := c.Jitter(); j < 5*time.Millisecond || j > 40*time.Millisecond {
		t.Fatalf("jitter estimate %v is not near the 20 ms average", j)
	}
}

// A frame held up longer than the allowance is shown at once, and those
// after it are not shown before it.
func TestLateAndOrder(t *testing.T) {
	start := time.Unix(2000, 0)
	var c Clock
	delay := 50 * time.Millisecond
	c.ShowAt(0, start, delay)
	c.ShowAt(33, start.Add(33*time.Millisecond), delay)
	late := start.Add(66*time.Millisecond + 300*time.Millisecond)
	if got := c.ShowAt(66, late, delay); !got.Equal(late) {
		t.Fatalf("a late frame should show on arrival: %v", got.Sub(late))
	}
	next := c.ShowAt(100, late.Add(time.Millisecond), delay)
	if next.Before(late) {
		t.Fatal("a frame was timed before the one ahead of it")
	}
}

// A new stream (stamps starting over) or a long silence starts the timing
// afresh, not from the old stream's clock.
func TestRestart(t *testing.T) {
	start := time.Unix(3000, 0)
	var c Clock
	delay := 80 * time.Millisecond
	c.ShowAt(900000, start, delay)
	c.ShowAt(900033, start.Add(33*time.Millisecond), delay)
	again := start.Add(2 * time.Second)
	if got := c.ShowAt(10, again, delay); got.Sub(again) != delay {
		t.Fatalf("after a restart the first frame waits the delay: %v", got.Sub(again))
	}
	quiet := again.Add(20 * time.Second)
	if got := c.ShowAt(20010, quiet, delay); got.Sub(quiet) != delay {
		t.Fatalf("after a long silence too: %v", got.Sub(quiet))
	}
}

// The server's clock running a little fast or slow must not build up into
// frames shown ever later or ever earlier.
func TestDrift(t *testing.T) {
	start := time.Unix(4000, 0)
	var c Clock
	delay := 100 * time.Millisecond
	const frame = 33 * time.Millisecond
	for i := 0; i < 20000; i++ { // eleven minutes
		captured := time.Duration(i) * frame
		// The server's clock gains 100 parts in a million on this one.
		local := captured + captured/10000
		arrived := start.Add(local + 20*time.Millisecond)
		show := c.ShowAt(uint32(captured/time.Millisecond), arrived, delay)
		if wait := show.Sub(arrived); i > 100 && (wait < 90*time.Millisecond || wait > 110*time.Millisecond) {
			t.Fatalf("frame %d waits %v, not about %v", i, wait, delay)
		}
	}
}
