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
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"deskbridge/internal/proto"
	"deskbridge/internal/recorder"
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
