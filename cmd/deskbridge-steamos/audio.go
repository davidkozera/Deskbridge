//go:build linux

package main

// Sound: whatever the Deck is playing, sent to the clients that want it.
//
// It is recorded by parec, a small program that comes with SteamOS's sound
// system, from the "monitor" of the output in use: a copy of what is going
// to the speakers. Only one recording runs however many clients listen, and
// none when nobody does.

import (
	"io"
	"log"
	"os"
	"os/exec"
	"strconv"
	"sync"
)

type soundHub struct {
	mu        sync.Mutex
	listeners map[*session]bool
	cmd       *exec.Cmd
	failed    bool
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
		case s.audio <- nil: // tells it the format first
		default:
		}
		if h.cmd == nil && !h.failed {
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
}

// start begins recording. Callers hold mu.
func (h *soundHub) start() {
	cmd := exec.Command("parec", "--format=s16le", "--rate=48000", "--channels=2", "--latency-msec=20",
		"--client-name=Deskbridge", "-d", "@DEFAULT_MONITOR@")
	cmd.Env = os.Environ()
	if os.Getenv("XDG_RUNTIME_DIR") == "" {
		cmd.Env = append(cmd.Env, "XDG_RUNTIME_DIR=/run/user/"+strconv.Itoa(os.Getuid()))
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
			h.mu.Lock()
			for s := range h.listeners {
				select {
				case s.audio <- chunk:
				default: // that client is not keeping up; skip it
				}
			}
			h.mu.Unlock()
		}
		cmd.Wait()
		h.mu.Lock()
		if h.cmd == cmd {
			h.cmd = nil
			if !got {
				log.Print("sound: recording gave nothing; sound is off until the server restarts")
				h.failed = true
			} else if len(h.listeners) > 0 {
				h.start() // the sound system restarted, as it does when the Deck changes mode
			}
		}
		h.mu.Unlock()
	}()
}
