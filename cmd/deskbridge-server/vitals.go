//go:build windows

package main

// Keeping a record, and putting right what gets stuck.
//
// Every connection adds a line a second of vital signs to the program's
// flight recorder (internal/recorder), and a line whenever something of
// note happens. A client can ask for the record; the person there saves it
// to a file when something has looked wrong.
//
// Three things are watched and put right without being asked:
//
//   - an encoder that takes pictures and gives nothing back is replaced
//     (see motionVideo.send);
//   - a client whose acknowledgements stop arriving, though it is plainly
//     still there, is no longer waited for (see videoLoop);
//   - a connection whose screen loop has stopped turning altogether is
//     closed, so that the client reconnects and gets a fresh one. If that
//     keeps happening, the whole worker starts afresh (the service brings
//     it straight back).

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"deskbridge/internal/proto"
	"deskbridge/internal/recorder"
	"deskbridge/internal/resume"
)

var sessionCount atomic.Int32

// note adds a line about this connection to the record.
func (s *session) note(format string, args ...any) {
	recorder.Note(s.tag+" "+format, args...)
}

// vitals gathers a connection's vital signs between one line and the next.
type vitals struct {
	at                       time.Time
	sentAt                   int64
	tileFrames, videoFrames  int
	rects, held, moves       int
	first, sharp             int // frames in which what is looked at went first; areas sent at their best for being near it
	grab, compare, encode    time.Duration
	worst                    time.Duration // the longest one turn of the loop took
	quiet                    int           // lines skipped because nothing happened
	mode                     string
	lastHits, lastSavedBytes int
}

// line writes the second's line if a second has passed. Idle seconds are
// skipped, but for one line in ten to show the connection is alive.
func (v *vitals) line(s *session, now time.Time, w, h int, extra string) {
	if now.Sub(v.at) < time.Second {
		return
	}
	sent := s.c.Sent()
	busy := v.tileFrames+v.videoFrames > 0
	if busy || v.quiet >= 9 {
		rate, trip := s.link.Info()
		text := fmt.Sprintf("vitals %dx%d %s: %d tile + %d video frames, %d areas (%d held by client, %d moves), %d KB sent; capture %d ms, compare %d ms, encode %d ms, slowest turn %d ms; %d unacknowledged; link %d kbit/s %d ms; %s",
			w, h, v.mode, v.tileFrames, v.videoFrames, v.rects, v.held, v.moves, (sent-v.sentAt)>>10,
			v.grab.Milliseconds(), v.compare.Milliseconds(), v.encode.Milliseconds(), v.worst.Milliseconds(),
			s.pending.Load(), int(rate/1000), trip.Milliseconds(), recorder.Memory())
		if extra != "" {
			text += "; " + extra
		}
		if v.first+v.sharp > 0 {
			text += fmt.Sprintf("; what is being looked at went first in %d frames, %d areas near it at full quality", v.first, v.sharp)
		}
		s.note("%s", text)
		v.quiet = 0
	} else {
		v.quiet++
	}
	*v = vitals{at: now, sentAt: sent, quiet: v.quiet, mode: v.mode}
}

// Stalls of screen loops, lately: two in two minutes and the worker
// starts afresh.
var (
	stallMu sync.Mutex
	stalls  []time.Time
)

// watch keeps an eye on a connection's screen loop until the connection
// ends.
func watch(s *session) {
	const every = 5 * time.Second
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-tick.C:
		}
		if !s.beat.Stuck(6, every) {
			continue
		}
		log.Printf("%s: the screen loop has not turned for half a minute; closing the connection so that the client starts a fresh one", s.remote)
		s.note("repair: the screen loop stopped for 30 s; connection closed for the client to reconnect")
		s.close()
		stallMu.Lock()
		now := time.Now()
		stalls = append(stalls, now)
		for len(stalls) > 0 && now.Sub(stalls[0]) > 2*time.Minute {
			stalls = stalls[1:]
		}
		again := len(stalls) >= 2
		stallMu.Unlock()
		if again && workerMode {
			// Whatever is stuck is stuck for every connection. The record
			// would be lost with the process, so it goes in the log first.
			log.Print("the screen loop stopped twice in two minutes; starting the worker afresh. The record up to now:\r\n" + recordText())
			os.Exit(3)
		}
		return
	}
}

func recordText() string {
	return recorder.Text("Deskbridge server (Windows)", proto.Version)
}

// sendRecord answers a client that asked for the record.
func sendRecord(s *session) {
	text := recordText()
	if len(text) > 4<<20 {
		text = text[len(text)-4<<20:]
	}
	s.c.Send(proto.MsgRecord, true, []byte(strings.ToValidUTF8(text, "?")))
}

// releaseMemory hands back to Windows what the program is holding and no
// longer using. Go does so by itself only slowly; after a connection ends
// or goes to sleep there are tens of megabytes of screen pictures to give
// back at once.
func releaseMemory() {
	go func() {
		time.Sleep(2 * time.Second) // let what is being torn down finish
		debug.FreeOSMemory()
	}()
}

// showing holds the token of every connection whose screen loop is still
// running: one that has ended may be a moment from putting its picture by.
var showing sync.Map

// parked holds the pictures of connections that dropped, for a minute or
// two, in case their clients come back (see internal/resume).
var parked = &resume.Lot{Freed: debug.FreeOSMemory}

// takeParked hands over the picture kept under a token. The connection it
// belonged to may not know yet that it is over (the client can notice a
// dead link sooner than the server does, and be back first): if it is
// still going it is ended, and given a moment to put its picture by.
func takeParked(t resume.Token) *resume.Parked {
	if p := parked.Take(t); p != nil {
		return p
	}
	sessMu.Lock()
	var old *session
	for _, o := range sessions {
		if o.token == t {
			old = o
		}
	}
	sessMu.Unlock()
	if old != nil {
		old.close()
	} else if _, going := showing.Load(t); !going {
		return nil // no such connection, now or lately
	}
	for i := 0; i < 150; i++ {
		time.Sleep(10 * time.Millisecond)
		if p := parked.Take(t); p != nil {
			return p
		}
	}
	return nil
}

// Running on the battery.
//
// A laptop serving its screen at sixty frames a second empties its battery
// quickly. While this PC is on its battery, frames are limited to thirty
// a second; with Windows' battery saver on, to fifteen. The client is told
// when that starts and stops. A file called nobatterysaving.txt beside
// the server switches this off.

var (
	pGetSystemPowerStatus = kernel32.NewProc("GetSystemPowerStatus")

	powerLimit    atomic.Int32 // the most frames a second just now for the sake of the battery; 0 for no limit
	powerChecked  time.Time    // used only by powerLoop's thread
	batterySaving = sync.OnceValue(func() bool {
		exe, _ := os.Executable()
		_, err := os.Stat(filepath.Join(filepath.Dir(exe), "nobatterysaving.txt"))
		return err != nil
	})
)

// readPower looks, every few seconds, at whether the PC is on its battery.
// Called from powerLoop.
func readPower() {
	if time.Since(powerChecked) < 5*time.Second {
		return
	}
	powerChecked = time.Now()
	var st struct {
		acLine, batteryFlag, percent, saver byte
		lifeTime, fullLifeTime              uint32
	}
	limit := int32(0)
	if r, _, _ := pGetSystemPowerStatus.Call(uintptr(unsafe.Pointer(&st))); r != 0 && batterySaving() {
		switch {
		case st.acLine == 0 && st.saver == 1: // on the battery, and Windows is saving it
			limit = 15
		case st.acLine == 0: // on the battery
			limit = 30
		}
	}
	if old := powerLimit.Swap(limit); old != limit {
		recorder.Note("power: frames limited to %d a second for the battery (0: no limit)", limit)
	}
}

// batteryLimit is the most frames a second a connection should be sent
// for the battery's sake, or 0. The client is told when it changes.
func batteryLimit(s *session) int32 {
	limit := powerLimit.Load()
	if s.toldPower.Swap(limit) != limit {
		switch {
		case limit == 0:
			tell(s, "The remote PC is plugged in again: frames are no longer limited.")
		case limit <= 15:
			tell(s, "The remote PC is on its battery with battery saver on: it is sending no more than 15 frames a second to make the battery last.")
		default:
			tell(s, "The remote PC is running on its battery: it is sending no more than 30 frames a second to make the battery last. (A file called nobatterysaving.txt beside the server on that PC switches this off.)")
		}
	}
	return limit
}

// acted notes that the person at the client has just done something, and
// has the screen looked at straight away.
func (s *session) acted() {
	s.inputAt.Store(time.Now().UnixNano())
	select {
	case s.nudge <- struct{}{}:
	default:
	}
}
