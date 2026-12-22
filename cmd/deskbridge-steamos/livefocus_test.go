//go:build linux

package main

import (
	"encoding/binary"
	"os"
	"strings"
	"testing"
	"time"

	"deskbridge/internal/proto"
)

// TestLiveFocus plays a slow link to a server whose whole screen changes
// every few seconds, so that each change crosses in pieces. With the
// pointer near the foot of the screen the pieces must start there, not at
// the top; with it moved to the top they must start there. And when the
// screen has gone still, the picture built from pieces sent in that order
// must be the one the server sends afresh.
func TestLiveFocus(t *testing.T) {
	if os.Getenv("DESKBRIDGE_TEST_ADDR") == "" || os.Getenv("DESKBRIDGE_TEST_FOCUS") == "" {
		t.Skip("no server showing the right things to test against")
	}
	a := dialStandIn(t)
	defer a.nc.Close()
	a.c.Send(proto.MsgSettings, true, []byte{30, 80, 0, 0, 0, 0, 0, 0, 0, proto.CanZstd})
	a.slow = 3e6
	never := func() bool { return false }
	point := func(x, y int) {
		p := binary.LittleEndian.AppendUint16(nil, uint16(x))
		a.c.Send(proto.MsgMouseMove, true, binary.LittleEndian.AppendUint16(p, uint16(y)))
	}
	// watch follows the screen for a while with the pointer kept at y,
	// and reports, for each change that crossed in pieces, how far from
	// the pointer its first piece's areas lay at the furthest, and how
	// many pieces it took.
	type burst struct{ far, pieces int }
	watch := func(y int, d time.Duration) []burst {
		a.log, a.logAt, a.logging = nil, nil, true
		for end := time.Now().Add(d); time.Now().Before(end); {
			point(640, y)
			a.pump(500*time.Millisecond, 0, never)
		}
		a.logging = false
		var out []burst
		for i := range a.log {
			if i > 0 && a.logAt[i].Sub(a.logAt[i-1]) < 700*time.Millisecond {
				out[len(out)-1].pieces++
				continue
			}
			far := 0
			for _, r := range a.log[i] {
				d := 0
				if y < r.Y {
					d = r.Y - y
				} else if y >= r.Y+r.H {
					d = y - (r.Y + r.H - 1)
				}
				far = max(far, d)
			}
			out = append(out, burst{far, 1})
		}
		return out
	}
	// The empty screen first (small: the server learns the round trip),
	// then the first changes, by which it finds the link slow.
	a.pump(9*time.Second, 0, never)
	check := func(y int, got []burst) {
		inPieces, good := 0, 0
		for _, b := range got {
			if b.pieces < 3 {
				continue // (a change caught half way, or one small enough to cross at once)
			}
			inPieces++
			if b.far <= 250 {
				good++
			}
		}
		t.Logf("pointer at row %d: %d changes crossed in pieces; %d began at the pointer (%v)", y, inPieces, good, got)
		if inPieces < 2 {
			t.Errorf("pointer at row %d: only %d changes crossed in pieces: the link was not slow enough to test with", y, inPieces)
		} else if good < inPieces-1 { // (one may have begun before the pointer got there)
			t.Errorf("pointer at row %d: only %d of %d changes began near the pointer", y, good, inPieces)
		}
	}
	check(650, watch(650, 13*time.Second))
	check(60, watch(60, 13*time.Second))

	// The screen goes still: what was built must be what is there.
	a.slow = 0
	a.pump(20*time.Second, 0, a.still)
	if !a.still() {
		t.Fatal("the screen never went still")
	}
	built := append([]byte(nil), a.fb...)
	before := a.frames
	a.c.Send(proto.MsgRefresh, true)
	for i := range a.fb {
		a.fb[i] = 0x7F
	}
	a.pump(5*time.Second, 0, func() bool { return a.frames > before && a.still() })
	if wrong := differing(a.fb, built); wrong > a.w*a.h/1000 {
		t.Errorf("the picture built from pieces sent nearest-first differs from the one sent afresh in %d of %d pixels", wrong, a.w*a.h)
	} else {
		t.Logf("built up nearest-first and sent afresh agree (%d of %d pixels apart)", wrong, a.w*a.h)
	}
	a.c.Send(proto.MsgRecordGet, true)
	a.pump(3*time.Second, 0, func() bool { return a.record != "" })
	first, sharp := 0, 0
	for _, line := range strings.Split(a.record, "\n") {
		if i := strings.Index(line, "what is being looked at went first in "); i >= 0 {
			first++
			if !strings.Contains(line[i:], ", 0 areas near it") {
				sharp++
			}
		}
	}
	t.Logf("the record: %d seconds in which what was looked at went first, %d with areas near it sent at full quality", first, sharp)
	if first == 0 || sharp == 0 {
		t.Error("the record does not show it")
		lines := strings.Split(strings.TrimSpace(a.record), "\n")
		for _, line := range lines[max(0, len(lines)-12):] {
			t.Log(line)
		}
	}
}
