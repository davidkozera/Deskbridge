package aac

import (
	"bytes"
	"os/exec"
	"testing"
)

// encode makes two seconds of AAC with ffmpeg, as a Steam Deck does.
func encode(t *testing.T, rate int) []byte {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg here")
	}
	out, err := exec.Command("ffmpeg", "-loglevel", "error", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate="+itoa(rate)+":duration=2",
		"-ac", "2", "-c:a", "aac", "-b:a", "160k", "-f", "adts", "pipe:1").Output()
	if err != nil || len(out) < 1000 {
		t.Fatalf("ffmpeg gave %d bytes: %v", len(out), err)
	}
	return out
}

func itoa(n int) string {
	s := ""
	for ; n > 0; n /= 10 {
		s = string(rune('0'+n%10)) + s
	}
	return s
}

func TestSplitWhatFFmpegMakes(t *testing.T) {
	for _, rate := range []int{48000, 44100} {
		stream := encode(t, rate)
		frames, rest := Split(stream)
		if len(rest) != 0 {
			t.Errorf("%d Hz: %d bytes left over", rate, len(rest))
		}
		if want := 2 * rate / SamplesPerFrame; len(frames) < want || len(frames) > want+4 {
			t.Errorf("%d Hz: %d frames, expected about %d", rate, len(frames), want)
		}
		total := 0
		for _, f := range frames {
			info, ok := Parse(f)
			if !ok || info.Rate != rate || info.Channels != 2 || info.Length != len(f) {
				t.Fatalf("%d Hz: a frame reads as %+v (ok %v, %d bytes)", rate, info, ok, len(f))
			}
			// The header this package would make for the same data is
			// the one ffmpeg made.
			h, ok := Header(rate, 2, len(f)-info.Header)
			if !ok || info.Header != 7 || !bytes.Equal(h[:], f[:7]) {
				t.Fatalf("%d Hz: header % x, ffmpeg's % x", rate, h, f[:7])
			}
			total += len(f)
		}
		if kbit := total * 8 / 2 / 1000; kbit > 200 {
			t.Errorf("%d Hz: %d kbit/s", rate, kbit)
		}
		// Arriving in pieces of any size, the same frames come out.
		var got [][]byte
		var pending []byte
		for i := 0; i < len(stream); i += 333 {
			pending = append(pending, stream[i:min(i+333, len(stream))]...)
			var fs [][]byte
			fs, pending = Split(pending)
			for _, f := range fs {
				got = append(got, append([]byte(nil), f...))
			}
			pending = append([]byte(nil), pending...)
		}
		if len(got) != len(frames) {
			t.Fatalf("%d Hz: in pieces, %d frames instead of %d", rate, len(got), len(frames))
		}
		for i := range got {
			if !bytes.Equal(got[i], frames[i]) {
				t.Fatalf("%d Hz: frame %d differs when the stream arrives in pieces", rate, i)
			}
		}
		// Joined part of the way through a frame, it finds the next one.
		late, _ := Split(stream[len(frames[0])/2:])
		if len(late) < len(frames)-2 {
			t.Errorf("%d Hz: joining late found %d of %d frames", rate, len(late), len(frames))
		}
	}
}

// What this package frames must be something a decoder plays: take the
// data out of ffmpeg's frames, put our own headers on, and decode it.
func TestOurHeadersDecode(t *testing.T) {
	stream := encode(t, 48000)
	frames, _ := Split(stream)
	var ours bytes.Buffer
	for _, f := range frames {
		h, _ := Header(48000, 2, len(f)-7)
		ours.Write(h[:])
		ours.Write(f[7:])
	}
	cmd := exec.Command("ffmpeg", "-loglevel", "error", "-f", "aac", "-i", "pipe:0", "-f", "s16le", "pipe:1")
	cmd.Stdin = &ours
	pcm, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if samples := len(pcm) / 4; samples < 2*48000-2048 || samples > 2*48000+4096 {
		t.Errorf("decoded %d samples, expected about %d", samples, 2*48000)
	}
}

func TestHeaderLimitsAndConfig(t *testing.T) {
	if _, ok := Header(48000, 2, 8191-7+1); ok {
		t.Error("a frame too long for its header was accepted")
	}
	if _, ok := Header(47999, 2, 100); ok {
		t.Error("an unknown rate was accepted")
	}
	if _, ok := Parse([]byte{0xFF, 0xF1, 0x4C, 0x80, 0x00, 0x1F, 0xFC}); ok {
		t.Error("a frame of no length was accepted")
	}
	if c := Config(48000, 2); !bytes.Equal(c, []byte{0x11, 0x90}) {
		t.Errorf("config for 48 kHz stereo: % x", c)
	}
	if c := Config(44100, 2); !bytes.Equal(c, []byte{0x12, 0x10}) {
		t.Errorf("config for 44.1 kHz stereo: % x", c)
	}
	if !Supported(48000, 2) || Supported(96000, 2) || Supported(48000, 6) {
		t.Error("Supported is wrong")
	}
}
