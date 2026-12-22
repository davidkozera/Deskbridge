//go:build linux

package main

import (
	"os"
	"testing"
	"time"

	"deskbridge/internal/ahead"
	"deskbridge/internal/proto"
)

// TestLiveAhead puts the client's scroll-ahead (internal/ahead) in front
// of a real server sending a real scrolling screen. The screen scrolls by
// itself at a steady pace, and the test turns its wheel at a steady pace
// to match, as though the one caused the other: what matters is that the
// moves a server really sends (their shapes, the strips that come with
// them, how they fall into frames) are ones the scroller learns from,
// guesses by, and finds borne out, without taking guesses back.
func TestLiveAhead(t *testing.T) {
	if os.Getenv("DESKBRIDGE_TEST_ADDR") == "" || os.Getenv("DESKBRIDGE_TEST_AHEAD") == "" {
		t.Skip("no server showing the right things to test against")
	}
	a := dialStandIn(t)
	defer a.nc.Close()
	a.ahead = &ahead.Scroller{}
	a.ahead.SetMode(ahead.Always)
	a.c.Send(proto.MsgSettings, true, []byte{30, 80, 0, 0, 0, 0, 0, 0, 0, proto.CanMove | proto.CanCache | proto.CanZstd})
	never := func() bool { return false }
	a.pump(3*time.Second, 0, never) // until the scrolling is under way
	const trip = 60 * time.Millisecond
	// Three seconds of turning, a second's rest (in which what was seen
	// is learned from), and so on.
	shown := 0
	for round := 0; round < 4; round++ {
		for end := time.Now().Add(3 * time.Second); time.Now().Before(end); {
			if a.ahead.Wheel(-120, a.w/2, a.h/2, trip, time.Now()) {
				shown++
			}
			a.pump(100*time.Millisecond, 0, never)
			a.ahead.Tick(trip, time.Now())
		}
		// (The screen scrolls on; with the wheel at rest those moves
		// are nobody's, and it is as well to see they do no harm.)
		for end := time.Now().Add(1200 * time.Millisecond); time.Now().Before(end); {
			a.pump(100*time.Millisecond, 0, never)
			a.ahead.Tick(trip, time.Now())
		}
		n := a.ahead.Counts()
		t.Logf("round %d: learned %d times; %d turns shown ahead, %d guesses borne out, %d taken back; scrolls %+v", round+1, n.Learned, n.Guessed, n.Settled, n.Undone, a.ahead.Area())
	}
	t.Logf("the moves covered %d different parts of the screen: %v", len(a.moveAreas), a.moveAreas)
	n := a.ahead.Counts()
	if n.Learned < 2 {
		t.Errorf("learned only %d times from %d rounds of scrolling", n.Learned, 4)
	}
	// (The wheel here leads the screen without a pause, so a guess is
	// seldom wholly caught up with: one that is, in a round, is enough.)
	if n.Guessed < 20 || n.Settled < 1 {
		t.Errorf("%d turns shown ahead and %d guesses borne out: too few", n.Guessed, n.Settled)
	}
	if n.Undone > 1 {
		t.Errorf("%d guesses taken back, where every one was of a screen that did scroll", n.Undone)
	}
}
