package ffenc

import (
	"bytes"
	"math"
	"os/exec"
	"runtime"
	"syscall"
	"testing"
	"time"

	"deskbridge/internal/aac"
)

// Sound fed in as it would be recorded (a fiftieth of a second at a time)
// must come out as AAC promptly and steadily, a tenth the size, and decode
// back to the same length of sound.
func TestAACAsItHappens(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("no ffmpeg here")
	}
	e, err := StartAAC(48000)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if runtime.GOOS == "linux" {
		if nice, err := syscall.Getpriority(syscall.PRIO_PROCESS, e.cmd.Process.Pid); err != nil || 20-nice != Yield {
			t.Errorf("the encoder should step back for other programs: nice %d (%v)", 20-nice, err)
		}
	}
	const seconds = 3
	var stream bytes.Buffer
	var first, worst time.Duration
	got := make(chan struct{})
	start := time.Now()
	go func() {
		last := start
		for f := range e.Frames() {
			now := time.Now()
			if stream.Len() == 0 {
				first = now.Sub(start)
			} else if gap := now.Sub(last); gap > worst {
				worst = gap
			}
			last = now
			stream.Write(f)
		}
		close(got)
	}()
	chunk := make([]byte, 3840)
	for i := 0; i < seconds*50; i++ {
		for s := 0; s < 960; s++ { // a 440 Hz tone
			v := int16(8000 * math.Sin(2*math.Pi*440*float64(i*960+s)/48000))
			chunk[s*4], chunk[s*4+1], chunk[s*4+2], chunk[s*4+3] = byte(v), byte(v>>8), byte(v), byte(v>>8)
		}
		e.Write(append([]byte(nil), chunk...))
		time.Sleep(time.Until(start.Add(time.Duration(i+1) * 20 * time.Millisecond)))
	}
	time.Sleep(300 * time.Millisecond)
	e.Close()
	<-got
	frames, rest := aac.Split(stream.Bytes())
	t.Logf("%d frames, %d KB for %d s of sound (raw: %d KB); the first after %v, never more than %v apart", len(frames), stream.Len()>>10, seconds, seconds*192, first.Round(time.Millisecond), worst.Round(time.Millisecond))
	if len(rest) != 0 {
		t.Errorf("%d bytes that are not a whole frame", len(rest))
	}
	if want := seconds * 48000 / 1024; len(frames) < want-12 || len(frames) > want+2 {
		t.Errorf("%d frames; about %d expected", len(frames), want)
	}
	if stream.Len() > seconds*192000/6 {
		t.Errorf("%d bytes is not much smaller than the %d it came from", stream.Len(), seconds*192000)
	}
	if first > 400*time.Millisecond || worst > 150*time.Millisecond {
		t.Errorf("sound is being held back: first frame after %v, a gap of %v", first, worst)
	}
	cmd := exec.Command("ffmpeg", "-loglevel", "error", "-f", "aac", "-i", "pipe:0", "-f", "s16le", "pipe:1")
	cmd.Stdin = &stream
	pcm, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	// It is a tone, not silence.
	loud := 0
	for i := 0; i+1 < len(pcm); i += 2 {
		if v := int16(uint16(pcm[i]) | uint16(pcm[i+1])<<8); v > 4000 || v < -4000 {
			loud++
		}
	}
	if loud < len(pcm)/2/4 {
		t.Errorf("what came back is not the tone that went in (%d loud samples of %d)", loud, len(pcm)/2)
	}
}

func TestAACRefusesOddRates(t *testing.T) {
	if _, err := StartAAC(96000); err == nil {
		t.Fatal("96 kHz was accepted")
	}
}
