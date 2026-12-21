// Package playout decides when to show each frame of video so that it
// plays evenly and in step with the sound.
//
// The server stamps each video frame with the moment it was captured, on
// its own clock. Frames then cross the network, which delays each by a
// different amount, so showing them as they arrive plays them unevenly;
// and it shows them well before the sound that goes with them is heard,
// because sound waits in the sound card's queue. So each frame is held
// until a fixed time after its capture: the same wait for every frame,
// which restores the spacing they were captured with, and long enough to
// match the sound.
//
// The two clocks are not synchronised, and need not be. What is tracked is
// the smallest difference seen between a frame's arrival here and its
// stamp there: that is the difference for a frame the network did not hold
// up at all. Every other frame is timed from it.
package playout

import "time"

// Clock turns frames' capture stamps into times to show them. Not safe for
// use from several goroutines at once.
type Clock struct {
	have   bool
	base   time.Duration // smallest (arrival - stamp) seen, both measured from epoch
	epoch  time.Time     // local time the first frame arrived
	stamp0 uint32        // that frame's stamp
	last   uint32        // the latest stamp
	at     time.Time     // when the latest frame arrived
	shown  time.Time     // the time given for the latest frame
	jitter time.Duration // how much later than the best frames tend to arrive
}

// Reset forgets everything: the next frame starts afresh.
func (c *Clock) Reset() { *c = Clock{} }

// Jitter is how much later than the quickest frames arrive, typically.
func (c *Clock) Jitter() time.Duration { return c.jitter }

// ShowAt takes a frame's stamp (milliseconds on the server's clock), the
// time it arrived, and how long after capture frames should be shown
// (beyond the network's own best time), and gives the time to show it.
// That is never before it arrived, and never before the frame ahead of it.
func (c *Clock) ShowAt(stamp uint32, arrived time.Time, delay time.Duration) time.Time {
	// A stream that starts over, or a gap of seconds, begins a new timing.
	if c.have {
		step := int64(int32(stamp - c.last)) // allows for the stamp wrapping round
		if step < -500 || step > 5000 || arrived.Sub(c.at) > 5*time.Second {
			c.Reset()
		}
	}
	if !c.have {
		c.have, c.epoch, c.stamp0, c.base, c.jitter = true, arrived, stamp, 0, 0
		c.last, c.at = stamp, arrived
		c.shown = arrived.Add(delay)
		return c.shown
	}
	sent := time.Duration(int64(int32(stamp-c.stamp0))) * time.Millisecond // since the first frame, there
	diff := arrived.Sub(c.epoch) - sent                                    // how much longer this one took than the first
	// The best case drifts: the two clocks run at slightly different
	// speeds, and the route can change. Let it creep up slowly (a
	// millisecond for each second), and come down at once.
	c.base += arrived.Sub(c.at) / 1000
	if diff < c.base {
		c.base = diff
	}
	late := diff - c.base
	c.jitter += (late - c.jitter) / 16
	c.last, c.at = stamp, arrived

	show := c.epoch.Add(sent + c.base + delay)
	if show.Before(arrived) {
		show = arrived // it took longer than the whole allowance: show it now
	}
	if show.Before(c.shown) {
		show = c.shown // never out of order
	}
	c.shown = show
	return show
}
