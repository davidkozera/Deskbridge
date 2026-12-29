//go:build linux

package main

// Sound: whatever the Deck is playing, sent to the clients that want it.
//
// It is recorded by parec, a small program that comes with SteamOS's sound
// system, from the "monitor" of the output in use: a copy of what is going
// to the speakers. Only one recording runs however many clients listen, and
// none when nobody does.
//
// A client that can play AAC is sent that, a tenth the size (see
// internal/aac). One ffmpeg encodes it for all of them, started when the
// first such client listens. If it cannot be started, or stops, they are
// sent the sound as recorded, as other clients are.

import (
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"deskbridge/internal/ffenc"
	"deskbridge/internal/recorder"
)

// soundChunk is a piece of sound for a client: as recorded, or (with aac)
// as whole frames of AAC. With no data it stands for "say the format".
type soundChunk struct {
	aac  bool
	data []byte
}

type soundHub struct {
	mu        sync.Mutex
	listeners map[*session]bool
	cmd       *exec.Cmd
	failed    bool
	enc       *ffenc.AudioEncoder // makes AAC, while a client that takes it is listening
	noAAC     bool                // it could not be made: everyone gets the sound as recorded
}

var sound = &soundHub{listeners: map[*session]bool{}}

func (h *soundHub) want(s *session, on bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if on == h.listeners[s] {
		return
	}
	if on {
		h.listeners[s] = true
		s.audioOn.Store(true)
		select {
		case s.audio <- soundChunk{}: // tells it the format first
		default:
		}
		// (On a Raspberry Pi the sound arrives by itself, from the tap
		// in the Pi's sound setup: see pisound.go.)
		if h.cmd == nil && !h.failed && !isPi() {
			h.start()
		}
		return
	}
	delete(h.listeners, s)
	s.audioOn.Store(false)
	if len(h.listeners) == 0 && h.cmd != nil {
		h.cmd.Process.Kill()
		h.cmd = nil
	}
	if len(h.listeners) == 0 && h.enc != nil {
		h.enc.Close()
		h.enc = nil
	}
}

// encoder returns the AAC encoder if any listener takes AAC, starting it
// if need be. Callers hold mu.
func (h *soundHub) encoder() *ffenc.AudioEncoder {
	if h.noAAC {
		return nil
	}
	wanted := false
	for s := range h.listeners {
		wanted = wanted || s.takesAAC()
	}
	if !wanted {
		return nil // (one already running is left: a client's settings may be about to say it does)
	}
	if h.enc == nil {
		enc, err := ffenc.StartAAC(48000)
		if err != nil {
			log.Print("sound: AAC could not be made (", err, "); sending sound as recorded")
			recorder.Note("sound: AAC could not be made (%v); sending sound as recorded", err)
			h.noAAC = true
			return nil
		}
		h.enc = enc
		recorder.Note("sound: making AAC")
		go h.deliver(enc)
	}
	return h.enc
}

// deliver passes the encoder's frames to the clients that take AAC, until
// the encoder stops.
func (h *soundHub) deliver(enc *ffenc.AudioEncoder) {
	n := 0
	for frames := range enc.Frames() {
		n++
		h.mu.Lock()
		for s := range h.listeners {
			if s.takesAAC() {
				select {
				case s.audio <- soundChunk{true, frames}:
				default:
				}
			}
		}
		h.mu.Unlock()
	}
	h.mu.Lock()
	if h.enc == enc { // it stopped by itself
		h.enc = nil
		if n == 0 {
			log.Print("sound: the AAC encoder gave nothing; sending sound as recorded")
			recorder.Note("sound: the AAC encoder gave nothing; sending sound as recorded")
			h.noAAC = true
		}
	}
	h.mu.Unlock()
}

// start begins recording. Callers hold mu.
// spread gives a fiftieth of a second of sound, as recorded, to everyone
// listening.
func (h *soundHub) spread(chunk []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.listeners) == 0 {
		return
	}
	enc := h.encoder()
	if enc != nil {
		enc.Write(chunk)
	}
	for s := range h.listeners {
		if enc != nil && s.takesAAC() {
			continue // its sound comes from the encoder (see deliver)
		}
		select {
		case s.audio <- soundChunk{false, chunk}:
		default: // that client is not keeping up; skip it
		}
	}
}

// later has recording tried again in a while, if anyone is still
// listening: on a NAS the sound system being recorded from may not be
// running yet, and may start at any time. Callers hold mu.
func (h *soundHub) later() {
	time.AfterFunc(15*time.Second, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.cmd == nil && !h.failed && len(h.listeners) > 0 {
			h.start()
		}
	})
}

func (h *soundHub) start() {
	cmd := exec.Command("parec", "--format=s16le", "--rate=48000", "--channels=2", "--latency-msec=20",
		"--client-name=Deskbridge", "-d", "@DEFAULT_MONITOR@")
	cmd.Env = os.Environ()
	if os.Getenv("XDG_RUNTIME_DIR") == "" {
		cmd.Env = append(cmd.Env, "XDG_RUNTIME_DIR=/run/user/"+strconv.Itoa(os.Getuid()))
	}
	if isQNAP() {
		// On a NAS the sound is HD Station's, recorded with HD Station's
		// own recorder (see qnap.go).
		var err error
		if cmd, err = hdRecorder(); err != nil {
			log.Print("sound: none: ", err)
			h.later()
			return
		}
	}
	if isBatocera() {
		// On Batocera, whichever of its recorders is there and works
		// (see batocera.go).
		var err error
		if cmd, err = batoceraRecorder(); err != nil {
			log.Print("sound: none: ", err)
			h.failed = true
			return
		}
		log.Print("sound: recording with ", filepath.Base(cmd.Path))
	}
	out, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		log.Print("sound: could not start recording (parec): ", err)
		h.failed = true
		return
	}
	h.cmd = cmd
	go func() {
		got := false
		for {
			chunk := make([]byte, 3840) // a fiftieth of a second
			if _, err := io.ReadFull(out, chunk); err != nil {
				break
			}
			got = true
			h.spread(chunk)
		}
		cmd.Wait()
		h.mu.Lock()
		if h.cmd == cmd {
			h.cmd = nil
			if !got && isBatocera() {
				// That recorder gave nothing: the next one gets its turn.
				batoceraRecorderAt.Add(1)
				h.later()
			} else if !got && isQNAP() {
				h.later()
			} else if !got {
				log.Print("sound: recording gave nothing; sound is off until the server restarts")
				h.failed = true
			} else if len(h.listeners) > 0 {
				h.start() // the sound system restarted, as it does when the Deck changes mode
			}
		}
		h.mu.Unlock()
	}()
}
