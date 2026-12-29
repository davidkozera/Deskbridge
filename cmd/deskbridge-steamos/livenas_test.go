//go:build linux

package main

import (
	"os"
	"strings"
	"testing"
	"time"

	"deskbridge/internal/proto"
	"deskbridge/internal/update"
)

// The QNAP edition, as far as it can be run on a machine that is not a
// NAS (the script that runs this starts an X display in memory, locked
// with a key as HD Station's may be, and stand-ins for HD Station's sound
// system and recorder): started as App Center starts it, it finds the
// display among the running programs and gets onto it with the key the
// display was started with, says it is a QNAP, shows the screen, moves
// the pointer, and sends on what the recorder gives.
func TestLiveNAS(t *testing.T) {
	if os.Getenv("DESKBRIDGE_TEST_ADDR") == "" || os.Getenv("DESKBRIDGE_TEST_NAS") == "" {
		t.Skip("no QNAP edition running to test against")
	}
	a := dialStandIn(t)
	defer a.nc.Close()
	a.c.Send(proto.MsgSettings, true, []byte{30, 80, 1, 0, 0, 0, 0, 0, 0, 0}) // (the third byte: sound wanted)
	version, sound := "", 0
	deadline := time.Now().Add(8 * time.Second)
	read := func(until func() bool) {
		for !until() && time.Now().Before(deadline) {
			select {
			case m := <-a.in:
				if m.err != nil {
					t.Fatal(m.err)
				}
				switch m.typ {
				case proto.MsgNotice:
					if len(m.p) > 1 && m.p[0] == proto.NoticeVersion {
						version = string(m.p[1:])
					}
				case proto.MsgFeatures:
					if len(m.p) >= 2 && m.p[1]&proto.Feat2GameSize != 0 {
						t.Fatal("a NAS says the size of games can be asked for")
					}
				case proto.MsgAudio:
					sound += len(m.p)
				case proto.MsgFrameEnd:
					a.frames++
					a.c.Send(proto.MsgAck, true)
				}
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	read(func() bool { return version != "" && a.frames > 0 && sound >= 20*3840 })
	if !strings.HasSuffix(version, update.QNAPMark) {
		t.Fatalf("it says its version is %q, without the mark of a QNAP", version)
	}
	if a.frames == 0 {
		t.Fatal("no picture")
	}
	if sound < 20*3840 {
		t.Fatalf("only %d bytes of sound arrived", sound)
	}
	// The pointer goes where the client puts it: asked of the display
	// itself, on a connection of this test's own.
	x, err := dialX11At("/tmp/.X11-unix/X"+os.Getenv("DESKBRIDGE_TEST_DISPLAY"), os.Getenv("DESKBRIDGE_TEST_DISPLAY"), os.Getenv("DESKBRIDGE_TEST_XAUTH"))
	if err != nil {
		t.Fatal("the test could not open the display itself: ", err)
	}
	defer x.close()
	for _, to := range [][2]int{{321, 123}, {40, 400}} {
		a.c.Send(proto.MsgMouseMove, true, []byte{byte(to[0]), byte(to[0] >> 8), byte(to[1]), byte(to[1] >> 8)})
		px, py := -1, -1
		for until := time.Now().Add(3 * time.Second); time.Now().Before(until) && (px != to[0] || py != to[1]); {
			time.Sleep(50 * time.Millisecond)
			px, py, _ = x.pointer()
		}
		if px != to[0] || py != to[1] {
			t.Fatalf("the pointer is at %d,%d, not the %d,%d the client put it at", px, py, to[0], to[1])
		}
	}
	t.Logf("it says it is %q, showed the locked display's screen, moved its pointer, and sent on %d KB of sound", version, sound>>10)
}
