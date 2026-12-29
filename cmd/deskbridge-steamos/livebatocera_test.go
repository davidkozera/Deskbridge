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

// The Batocera edition, as far as it can be run on a machine that is not
// a Raspberry Pi running Batocera (the script that runs this installs it
// the way its own installer does, into a stand-in for Batocera's folders,
// with stand-ins for Batocera's screenshot tool and sound recorder, and
// no display to read directly): it says it is a Batocera, offers to be a
// controller, falls back to the screenshot tool for its picture, and
// sends on what the recorder gives.
func TestLiveBatocera(t *testing.T) {
	if os.Getenv("DESKBRIDGE_TEST_ADDR") == "" || os.Getenv("DESKBRIDGE_TEST_BATOCERA") == "" {
		t.Skip("no Batocera edition running to test against")
	}
	a := dialStandIn(t)
	defer a.nc.Close()
	a.c.Send(proto.MsgSettings, true, []byte{30, 80, 1, 0, 0, 0, 0, 0, 0, 0}) // (the third byte: sound wanted)
	version, sound, pad := "", 0, false
	said := ""
	deadline := time.Now().Add(25 * time.Second)
	for (version == "" || a.frames == 0 || sound < 20*3840 || !pad) && time.Now().Before(deadline) {
		select {
		case m := <-a.in:
			if m.err != nil {
				t.Fatal(m.err)
			}
			switch m.typ {
			case proto.MsgNotice:
				if len(m.p) > 1 && m.p[0] == proto.NoticeVersion {
					version = string(m.p[1:])
				} else if len(m.p) > 1 {
					said += string(m.p[1:]) + " | "
				}
			case proto.MsgFeatures:
				pad = len(m.p) >= 1 && m.p[0]&proto.FeatPad != 0
				if len(m.p) < 2 || m.p[1]&proto.Feat2GameSize == 0 {
					t.Fatalf("it does not say that the size of games can be asked for (%v)", m.p)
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
	if !strings.HasSuffix(version, update.BatoceraMark) {
		t.Fatalf("it says its version is %q, without the mark of a Batocera", version)
	}
	if !pad {
		t.Fatal("it does not offer to be a controller")
	}
	if a.frames == 0 {
		t.Fatalf("no picture (it said: %s)", said)
	}
	if sound < 20*3840 {
		t.Fatalf("only %d bytes of sound arrived", sound)
	}
	// A controller's state and a pointer move are taken without harm
	// (there is nothing here to make the devices with).
	a.c.Send(proto.MsgGameSize, true, []byte{1}) // (the script looks for this in the server's log)
	a.c.Send(proto.MsgPad, true, make([]byte, 12))
	a.c.Send(proto.MsgMouseMove, true, []byte{10, 0, 10, 0})
	a.c.Send(proto.MsgPing, true)
	for until := time.Now().Add(3 * time.Second); time.Now().Before(until); {
		if m := <-a.in; m.err != nil {
			t.Fatal("the connection was lost after a controller's state: ", m.err)
		} else if m.typ == proto.MsgPong {
			break
		}
	}
	t.Logf("it says it is %q, offers a controller, got its picture from the screenshot tool, and sent on %d KB of sound", version, sound>>10)
}

func TestPPM(t *testing.T) {
	pix, w, h, err := ppm([]byte("P6\n# a comment\n2 1\n255\n\x01\x02\x03\x04\x05\x06"))
	if err != nil || w != 2 || h != 1 || string(pix) != "\x03\x02\x01\xff\x06\x05\x04\xff" {
		t.Fatalf("%v %d %d %v", err, w, h, pix)
	}
	for _, bad := range []string{"", "P5\n2 1\n255\nabcdef", "P6\n2 1\n255\nabc", "P6\n0 1\n255\n", "P6\n2 1\n65535\nabcdefabcdef"} {
		if _, _, _, err := ppm([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
