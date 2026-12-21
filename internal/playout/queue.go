package playout

import (
	"sync"
	"sync/atomic"
	"time"
)

// Queue holds frames until their time and then shows them, in order, from
// a goroutine of its own.
//
// Add and Flush are for one goroutine (the one receiving frames). Show is
// called on the queue's goroutine, once for each frame added, unless the
// queue is closed first.
type Queue struct {
	// Show puts a frame on the screen.
	Show func(payload []byte)
	// Wait says how long after capture (beyond the network's own time)
	// frames should be shown just now, given how unevenly they have been
	// arriving.
	Wait func(jitter time.Duration) time.Duration

	clock  Clock
	frames chan timed
	queued sync.WaitGroup // frames added and not yet shown
	count  atomic.Int32   // how many that is
	hurry  atomic.Bool    // show what is waiting at once
	wake   chan struct{}  // cuts a wait short when hurry is set
	stop   chan struct{}
	once   sync.Once
}

type timed struct {
	payload []byte
	showAt  time.Time
}

// behindBy is how many frames may be waiting before the queue stops
// keeping time and catches up: a picture that is late is worse than one
// that is uneven.
const behindBy = 30

// NewQueue starts a queue.
func NewQueue(show func(payload []byte), wait func(jitter time.Duration) time.Duration) *Queue {
	q := &Queue{Show: show, Wait: wait, frames: make(chan timed, 3*behindBy), wake: make(chan struct{}, 1), stop: make(chan struct{})}
	go q.run()
	return q
}

// Add queues a frame that was captured at stamp (milliseconds on the
// sender's clock) and has just arrived.
func (q *Queue) Add(stamp uint32, payload []byte) {
	now := time.Now()
	showAt := q.clock.ShowAt(stamp, now, q.Wait(q.clock.Jitter()))
	q.queued.Add(1)
	q.count.Add(1)
	select {
	case q.frames <- timed{payload, showAt}:
		if len(q.frames) > behindBy {
			select { // too far behind to go on waiting for the frame in hand
			case q.wake <- struct{}{}:
			default:
			}
		}
	case <-q.stop:
		q.done()
	}
}

func (q *Queue) done() {
	q.count.Add(-1)
	q.queued.Done()
}

// Waiting is how many frames have been added and not yet shown.
func (q *Queue) Waiting() int { return int(q.count.Load()) }

// Flush has everything waiting shown at once and returns when it has
// been, so that whatever is drawn next lands on top of it and not under
// it. The next frame added starts its timing afresh.
func (q *Queue) Flush() {
	if q.count.Load() == 0 {
		return // nothing waiting, which is the usual case
	}
	q.hurry.Store(true)
	select {
	case q.wake <- struct{}{}:
	default:
	}
	waited := make(chan struct{})
	go func() { q.queued.Wait(); close(waited) }()
	select {
	case <-waited:
	case <-q.stop:
	}
	q.hurry.Store(false)
	select { // if the queue was not waiting, the nudge was not used
	case <-q.wake:
	default:
	}
	q.clock.Reset()
}

// Close stops the queue. Frames still waiting are dropped. Show may be
// running as Close returns, but is not called again after that.
func (q *Queue) Close() { q.once.Do(func() { close(q.stop) }) }

func (q *Queue) run() {
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		var f timed
		select {
		case f = <-q.frames:
		case <-q.stop:
			return
		}
		if wait := time.Until(f.showAt); wait > 0 && len(q.frames) <= behindBy && !q.hurry.Load() {
			if !timer.Stop() {
				select { // left over from a wait that was cut short
				case <-timer.C:
				default:
				}
			}
			timer.Reset(wait)
			select {
			case <-timer.C:
			case <-q.wake:
			case <-q.stop:
				q.done()
				return
			}
		}
		select {
		case <-q.stop:
			q.done()
			return
		default:
		}
		q.Show(f.payload)
		q.done()
	}
}
