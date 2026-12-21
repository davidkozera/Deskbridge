//go:build linux

package main

import (
	"os"
	"testing"
	"time"

	"deskbridge/internal/proto"
)

// TestLiveEager checks that the beat quickens while the person at the
// client is doing something: asked for ten frames a second of a screen
// that never stops changing, the server sends about ten; while keys are
// being pressed it sends several times that.
func TestLiveEager(t *testing.T) {
	if os.Getenv("DESKBRIDGE_TEST_ADDR") == "" || os.Getenv("DESKBRIDGE_TEST_NEW") == "" {
		t.Skip("no server showing the right things to test against")
	}
	a := dialStandIn(t)
	defer a.nc.Close()
	a.c.Send(proto.MsgSettings, true, []byte{10, 80, 0, 0, 0, 0, 0, 0, 0, proto.CanMove | proto.CanCache})
	never := func() bool { return false }
	a.pump(2800*time.Millisecond, 0, never) // until the scrolling is under way
	before := a.frames
	a.pump(1500*time.Millisecond, 0, never)
	calm := float64(a.frames-before) / 1.5
	before = a.frames
	stop := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(stop) {
		// Shift down and up: a key that changes nothing on the screen.
		a.c.Send(proto.MsgKey, true, []byte{0x10, 0, 0x2A, 0, 0})
		a.c.Send(proto.MsgKey, true, []byte{0x10, 0, 0x2A, 0, 2})
		a.pump(50*time.Millisecond, 0, never)
	}
	busy := float64(a.frames-before) / 1.5
	t.Logf("asked for 10 frames a second: %.1f a second with nothing being done, %.1f while keys were being pressed", calm, busy)
	if calm > 13 {
		t.Errorf("%.1f frames a second with nothing being done; 10 were asked for", calm)
	}
	if busy < calm*1.5 {
		t.Errorf("the beat did not quicken while keys were being pressed: %.1f against %.1f", busy, calm)
	}
}
