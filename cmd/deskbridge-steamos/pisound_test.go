//go:build linux

package main

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// What RetroPie's audio settings write, more or less.
const retropieSetup = `pcm.!default {
  type asym
  playback.pcm {
    type plug
    slave.pcm "output"
  }
}
pcm.output {
  type hw
  card 0
}
ctl.!default {
  type hw
  card 0
}
`

func TestTapInAndOut(t *testing.T) {
	const program = "/opt/deskbridge/deskbridge-pi"
	// A setup that sets its own default: that becomes what the tap plays
	// through, and everything else is left alone.
	with := withTap(retropieSetup, program)
	for _, want := range []string{"pcm.!deskbridge_real {", `slave.pcm "deskbridge_real"`, "ctl.!default {", "pcm.output {", program + " soundtap", "|| cat >/dev/null", tapBegin, tapEnd} {
		if !strings.Contains(with, want) {
			t.Errorf("no %q in:\n%s", want, with)
		}
	}
	if n := strings.Count(with, "pcm.!default"); n != 1 {
		t.Errorf("%d definitions of the default output, want the tap's alone", n)
	}
	// Taken out again, it is exactly as it was.
	if got := withoutTap(with); got != retropieSetup {
		t.Errorf("after taking the tap out:\n%s\nwant:\n%s", got, retropieSetup)
	}
	// Put in twice, it is in once.
	if twice := withTap(with, program); twice != with {
		t.Errorf("putting it in a second time changed things:\n%s", twice)
	}
	// No setup at all: the system's own default is what it plays through.
	fresh := withTap("", program)
	if !strings.Contains(fresh, `slave.pcm "sysdefault"`) || withoutTap(fresh) != "" {
		t.Errorf("from nothing:\n%s", fresh)
	}
	// A setup that only picks a card leaves the default to the system.
	card := "defaults.pcm.card 1\ndefaults.ctl.card 1\n"
	if w := withTap(card, program); !strings.Contains(w, `slave.pcm "sysdefault"`) || withoutTap(w) != card {
		t.Errorf("a setup that only picks a card:\n%s", w)
	}
}

// The whole of it, for real, on this machine's own sound layer: a setup
// with the tap in it (playing through nothing), sound played through the
// default output, the tap run as the real program, and the server's end
// of the socket. What arrives must be the sound in the fixed form, a
// fiftieth of a second to a piece. Needs ffmpeg (to play) and the built
// program; run by hand (DESKBRIDGE_TEST_TAP=1).
func TestTapForReal(t *testing.T) {
	if os.Getenv("DESKBRIDGE_TEST_TAP") == "" {
		t.Skip("builds the program and plays sound through this machine's sound layer: set DESKBRIDGE_TEST_TAP=1 to run")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg to play sound with")
	}
	dir := t.TempDir()
	program := filepath.Join(dir, "deskbridge-pi")
	if out, err := exec.Command("go", "build", "-ldflags", "-X main.edition=pi", "-o", program, ".").CombinedOutput(); err != nil {
		t.Skipf("the program could not be built here: %v\n%s", err, out)
	}
	sock := filepath.Join(dir, "sound.sock")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sock, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	setup := withTap("pcm.!default { type null }\n", program)
	if err := os.WriteFile(filepath.Join(dir, ".asoundrc"), []byte(setup), 0644); err != nil {
		t.Fatal(err)
	}
	// The server's end reads as the sound arrives, as the server does.
	type heard struct{ pieces, loud, wrongSize int }
	result := make(chan heard, 1)
	go func() {
		var h heard
		buf := make([]byte, 8192)
		conn.SetReadDeadline(time.Now().Add(15 * time.Second))
		for {
			n, _, err := conn.ReadFromUnix(buf)
			if err != nil {
				break
			}
			if n != 3840 {
				h.wrongSize = n
			}
			h.pieces++
			for i := 0; i+1 < n; i += 2 {
				if v := int16(uint16(buf[i]) | uint16(buf[i+1])<<8); v > 2000 || v < -2000 {
					h.loud++
				}
			}
			conn.SetReadDeadline(time.Now().Add(1500 * time.Millisecond))
		}
		result <- h
	}()
	play := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-re", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100", "-t", "1", "-f", "alsa", "default")
	play.Env = append(os.Environ(), "HOME="+dir, "DESKBRIDGE_SOUND_SOCKET="+sock)
	if out, err := play.CombinedOutput(); err != nil {
		if strings.Contains(string(out), "Unknown output format") {
			t.Skip("this ffmpeg cannot play through ALSA")
		}
		t.Fatalf("playing through the setup failed: %v\n%s", err, out)
	}
	h := <-result
	pieces, loud := h.pieces, h.loud
	if h.wrongSize != 0 {
		t.Fatalf("a piece of %d bytes, want 3840", h.wrongSize)
	}
	// A second of sound is fifty pieces (the last, not being whole, is not sent).
	if pieces < 40 || pieces > 51 {
		t.Fatalf("%d pieces arrived for a second of sound, want about fifty", pieces)
	}
	if loud < 10000 {
		t.Fatalf("what arrived is not the tone that was played (%d loud samples)", loud)
	}
	t.Logf("a second of sound played through the setup arrived as %d pieces", pieces)
}
