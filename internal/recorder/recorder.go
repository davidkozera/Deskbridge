// Package recorder keeps a short running record of how a Deskbridge
// program has been doing, for looking at after something went wrong.
//
// Like an aircraft's flight recorder it is always on, costs next to
// nothing and remembers only the last few minutes: a line every second
// or so of vital signs (frames, sizes, timings, memory) and a line for
// each thing of note (video starting or stopping, a part restarted, the
// connection changing). When something looks wrong the person saves the
// record to a file; nothing is ever sent anywhere by itself.
//
// Nothing secret goes in it: no passwords, keys or relay codes, and no
// network addresses.
package recorder

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"time"
)

type entry struct {
	at     time.Time
	text   string
	repeat int
}

// Recorder holds the most recent lines.
type Recorder struct {
	mu    sync.Mutex
	ring  []entry
	next  int
	full  bool
	began time.Time
}

// New makes a recorder that remembers the last n lines.
func New(n int) *Recorder {
	return &Recorder{ring: make([]entry, max(n, 16)), began: time.Now()}
}

// Default is the program's recorder: about two minutes of vital signs
// for a few connections, and what happened between them.
var Default = New(1200)

// Note adds a line.
func (r *Recorder) Note(format string, args ...any) {
	text := format
	if len(args) > 0 {
		text = fmt.Sprintf(format, args...)
	}
	text = strings.Join(strings.Fields(text), " ") // one line, whatever was in it
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	// The same thing again and again is one line with a count.
	if last := r.last(); last != nil && last.text == text && now.Sub(last.at) < time.Minute {
		last.repeat++
		return
	}
	r.ring[r.next] = entry{at: now, text: text}
	if r.next++; r.next == len(r.ring) {
		r.next, r.full = 0, true
	}
}

func (r *Recorder) last() *entry {
	if r.next == 0 && !r.full {
		return nil
	}
	return &r.ring[(r.next-1+len(r.ring))%len(r.ring)]
}

// Note adds a line to the program's recorder.
func Note(format string, args ...any) { Default.Note(format, args...) }

// Text is the whole record, oldest line first, under a heading that says
// which program wrote it. Lines end with CR LF so that it opens properly
// in Notepad.
func (r *Recorder) Text(program, version string) string {
	var b strings.Builder
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	now := time.Now()
	fmt.Fprintf(&b, "== %s %s, %s/%s, %d processors\r\n", program, version, runtime.GOOS, runtime.GOARCH, runtime.NumCPU())
	fmt.Fprintf(&b, "== written %s, running for %s\r\n", now.Format("2006-01-02 15:04:05 -0700"), now.Sub(r.began).Round(time.Second))
	fmt.Fprintf(&b, "== memory: %d MB in use, %d MB held from the system, %d tasks\r\n", m.HeapAlloc>>20, m.Sys>>20, runtime.NumGoroutine())
	r.mu.Lock()
	defer r.mu.Unlock()
	start, n := 0, r.next
	if r.full {
		start, n = r.next, len(r.ring)
	}
	for i := 0; i < n; i++ {
		e := r.ring[(start+i)%len(r.ring)]
		b.WriteString(e.at.Format("15:04:05.000"))
		b.WriteString("  ")
		b.WriteString(e.text)
		if e.repeat > 0 {
			fmt.Fprintf(&b, "  (and %d more times)", e.repeat)
		}
		b.WriteString("\r\n")
	}
	return b.String()
}

// Text is the program's record.
func Text(program, version string) string { return Default.Text(program, version) }

// Memory is a short account of the program's memory, for a line of
// vital signs.
func Memory() string {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return fmt.Sprintf("mem %d/%d MB", m.HeapAlloc>>20, m.Sys>>20)
}

// Stall watches something that should keep happening and says when it
// has stopped. The thing calls Beat each time round; Stuck is asked now
// and then (every few seconds) and reports true once it has been asked
// `after` times running without a beat between. Counting askings and not
// seconds means a PC that slept, or was too busy to ask, raises no alarm.
type Stall struct {
	mu     sync.Mutex
	beats  uint64
	seen   uint64
	missed int
	asked  time.Time
}

// Beat says the watched thing is alive.
func (s *Stall) Beat() {
	s.mu.Lock()
	s.beats++
	s.mu.Unlock()
}

// Stuck reports whether there has been no beat for `after` askings in a
// row. An asking that comes much later than every is not counted: the
// asker was held up too, so it proves nothing.
func (s *Stall) Stuck(after int, every time.Duration) bool {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	late := !s.asked.IsZero() && now.Sub(s.asked) > 3*every
	s.asked = now
	if s.beats != s.seen || late {
		s.seen, s.missed = s.beats, 0
		return false
	}
	s.missed++
	return s.missed >= after
}
