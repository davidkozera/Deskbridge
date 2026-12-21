package ffenc

import (
	"errors"
	"io"
	"os/exec"
	"strconv"
	"sync"

	"deskbridge/internal/aac"
)

// AudioEncoder turns sound into AAC with an ffmpeg of its own (see
// internal/aac for why). Sound goes in as 16-bit stereo samples; frames of
// AAC, each with its ADTS header, come out of Frames as they are made.
type AudioEncoder struct {
	cmd    *exec.Cmd
	in     chan []byte
	frames chan []byte
	once   sync.Once
	done   chan struct{}
}

// StartAAC starts an encoder for stereo sound at the given rate.
func StartAAC(rate int) (*AudioEncoder, error) {
	if !aac.Supported(rate, 2) {
		return nil, errors.New("AAC is not made at that rate")
	}
	// Nothing held back at either end: sound that waits is sound out of
	// step with the picture.
	cmd := exec.Command("ffmpeg", "-loglevel", "error", "-nostdin",
		"-fflags", "nobuffer", "-probesize", "32", "-analyzeduration", "0",
		"-f", "s16le", "-ar", strconv.Itoa(rate), "-ac", "2", "-i", "pipe:0",
		"-c:a", "aac", "-b:a", strconv.Itoa(aac.BitRate), "-f", "adts", "-flush_packets", "1", "pipe:1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	yield(cmd)
	e := &AudioEncoder{cmd: cmd, in: make(chan []byte, 64), frames: make(chan []byte, 64), done: make(chan struct{})}
	go func() { // sound in
		defer stdin.Close()
		for {
			select {
			case pcm := <-e.in:
				if _, err := stdin.Write(pcm); err != nil {
					return
				}
			case <-e.done:
				return
			}
		}
	}()
	go func() { // AAC out
		defer close(e.frames)
		defer cmd.Wait()
		var pending []byte
		buf := make([]byte, 16<<10)
		for {
			n, err := stdout.Read(buf)
			if n > 0 {
				pending = append(pending, buf[:n]...)
				var whole [][]byte
				whole, pending = aac.Split(pending)
				if len(whole) > 0 {
					out := make([]byte, 0, len(whole)*400)
					for _, f := range whole {
						out = append(out, f...)
					}
					pending = append([]byte(nil), pending...)
					select {
					case e.frames <- out:
					default: // nobody is taking it: let it go rather than fall behind
					}
				}
			}
			if err != nil {
				if err != io.EOF {
					return
				}
				return
			}
		}
	}()
	return e, nil
}

// Write hands over sound to encode. It never waits: if the encoder has
// fallen far behind, the sound is dropped.
func (e *AudioEncoder) Write(pcm []byte) {
	select {
	case e.in <- pcm:
	default:
	}
}

// Frames delivers the AAC, one or more whole frames at a time. It is
// closed when the encoder stops, whether it was asked to or not.
func (e *AudioEncoder) Frames() <-chan []byte { return e.frames }

// Close stops the encoder.
func (e *AudioEncoder) Close() {
	e.once.Do(func() {
		close(e.done)
		if e.cmd.Process != nil {
			e.cmd.Process.Kill()
		}
	})
}
