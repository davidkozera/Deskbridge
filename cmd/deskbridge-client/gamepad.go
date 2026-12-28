//go:build windows

package main

// A game controller at this PC, for a server that can use one.
//
// Some servers (a Raspberry Pi running games) say they can make a game
// controller held here work as one plugged into them (proto.FeatPad).
// While the tab in front is connected to such a server and this window
// is the one in use, the first Xbox controller Windows knows of is read
// a little over a hundred times a second, and its state is sent whenever
// it changes. When the window stops being the one in use, or another tab
// comes to the front, the server is sent a controller at rest, so that
// nothing stays held down in a game.
//
// Windows reads Xbox controllers (and those that present themselves as
// one) through XInput, which is what is used here; nothing is read from
// the controller unless such a server is in front.

import (
	"bytes"
	"syscall"
	"time"
	"unsafe"

	"deskbridge/internal/proto"
)

var pXInputGetState = func() *syscall.LazyProc {
	// (The newer of the two, where it is there.)
	for _, name := range []string{"xinput1_4.dll", "xinput9_1_0.dll"} {
		dll := syscall.NewLazyDLL(name)
		if dll.Load() == nil {
			if p := dll.NewProc("XInputGetState"); p.Find() == nil {
				return p
			}
		}
	}
	return nil
}()

// xinputState is XInput's XINPUT_STATE: a count that changes when
// anything does, then the buttons, the two triggers and the two sticks.
// Everything after the count is exactly what proto.MsgPad carries.
type xinputState struct {
	packet uint32
	pad    [12]byte
}

func init() {
	if pXInputGetState != nil {
		go watchGamepad()
	}
}

func watchGamepad() {
	var (
		slot     = -1      // which controller is being read; -1 while none is known
		looked   time.Time // when the controllers were last looked for
		sentTo   *link     // the server last sent a state
		sent     []byte    // and what it was
		rest     = make([]byte, 12)
		lastSeen uint32
	)
	send := func(l *link, state []byte) {
		select {
		case l.out <- [2][]byte{{proto.MsgPad}, append([]byte(nil), state...)}:
		default: // its sending is backed up: this state is skipped, the next will say where things are
			return
		}
		sentTo, sent = l, append(sent[:0], state...)
	}
	for {
		time.Sleep(8 * time.Millisecond)
		l := cur.Load()
		use := l != nil && l.features.Load()&proto.FeatPad != 0
		if use {
			fg, _, _ := pGetForegroundWindow.Call()
			use = fg == hMain && hMain != 0
		}
		if !use {
			// Away from it: whatever was held is let go at the server.
			if sentTo != nil && !bytes.Equal(sent, rest) {
				send(sentTo, rest)
			}
			if sentTo != nil && bytes.Equal(sent, rest) {
				sentTo = nil
			}
			time.Sleep(40 * time.Millisecond)
			continue
		}
		var st xinputState
		if slot < 0 {
			// Asking after a controller that is not there is slow, so
			// the four places are only gone round every two seconds.
			if time.Since(looked) < 2*time.Second {
				continue
			}
			looked = time.Now()
			for i := 0; i < 4 && slot < 0; i++ {
				if r, _, _ := pXInputGetState.Call(uintptr(i), uintptr(unsafe.Pointer(&st))); r == 0 {
					slot = i
				}
			}
			if slot < 0 {
				continue
			}
			lastSeen = st.packet - 1
		} else if r, _, _ := pXInputGetState.Call(uintptr(slot), uintptr(unsafe.Pointer(&st))); r != 0 {
			slot = -1 // unplugged, or switched off
			if sentTo != nil && !bytes.Equal(sent, rest) {
				send(sentTo, rest)
			}
			continue
		}
		if l != sentTo {
			// Another server has come to the front: the last one is
			// left with a controller at rest, and this one is told
			// where things stand.
			if sentTo != nil && !bytes.Equal(sent, rest) {
				send(sentTo, rest)
			}
			send(l, st.pad[:])
			lastSeen = st.packet
			continue
		}
		if st.packet != lastSeen && !bytes.Equal(st.pad[:], sent) {
			send(l, st.pad[:])
		}
		lastSeen = st.packet
	}
}
