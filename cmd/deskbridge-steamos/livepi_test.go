//go:build linux

package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"deskbridge/internal/proto"
	"deskbridge/internal/update"
)

// The Raspberry Pi edition, as far as it can be run on a machine that is
// not one (the script that runs this has it read an X display in place of
// the Pi's own): it says it is a Pi, says it can take a game controller,
// takes one's states without falling over where no controller can be
// made, and sends on the sound its tap is given.
func TestLivePi(t *testing.T) {
	if os.Getenv("DESKBRIDGE_TEST_ADDR") == "" || os.Getenv("DESKBRIDGE_TEST_PI") == "" {
		t.Skip("no Raspberry Pi edition running to test against")
	}
	a := dialStandIn(t)
	defer a.nc.Close()
	a.c.Send(proto.MsgSettings, true, []byte{30, 80, 1, 0, 0, 0, 0, 0, 0, 0}) // (the third byte: sound wanted)
	version, features, sound := "", byte(0), 0
	deadline := time.Now().Add(6 * time.Second)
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
					features = m.p[0]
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
	read(func() bool { return version != "" && features != 0 && a.frames > 0 })
	if !strings.HasSuffix(version, update.PiMark) {
		t.Fatalf("it says its version is %q, without the mark of a Raspberry Pi", version)
	}
	if features&proto.FeatPad == 0 {
		t.Fatal("it does not say it can take a game controller")
	}
	if a.frames == 0 {
		t.Fatal("no picture")
	}
	// A controller's states: A pressed, then let go.
	a.c.Send(proto.MsgPad, true, padState(0x1000, 0, 0, 1000, -1000, 0, 0))
	a.c.Send(proto.MsgPad, true, padState(0, 0, 0, 0, 0, 0, 0))
	// Sound: a second of tone given to the tap, as the Pi's sound setup
	// would give it.
	tap := exec.Command(os.Getenv("DESKBRIDGE_TEST_PI"), "soundtap")
	tap.Env = append(os.Environ(), "DESKBRIDGE_SOUND_SOCKET="+os.Getenv("DESKBRIDGE_TEST_SOUND"))
	in, err := tap.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := tap.Start(); err != nil {
		t.Fatal(err)
	}
	piece := make([]byte, 3840)
	for i := 0; i+1 < len(piece); i += 2 {
		piece[i], piece[i+1] = byte(i*37), byte(i/5)
	}
	for i := 0; i < 50; i++ {
		in.Write(piece)
		time.Sleep(20 * time.Millisecond)
	}
	in.Close()
	tap.Wait()
	deadline = time.Now().Add(3 * time.Second)
	read(func() bool { return sound >= 40*3840 })
	if sound < 40*3840 {
		t.Fatalf("%d bytes of sound reached the client of the %d given to the tap", sound, 50*3840)
	}
	// And it is still there after the controller's states.
	before := a.frames
	a.c.Send(proto.MsgRefresh, true)
	deadline = time.Now().Add(4 * time.Second)
	read(func() bool { return a.frames > before })
	if a.frames == before {
		t.Fatal("the server stopped answering")
	}
	t.Logf("it says it is %q, takes a controller, and sent on %d KB of the sound its tap was given", version, sound>>10)
}
