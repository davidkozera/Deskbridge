//go:build windows

package main

// Showing video evenly and in step with the sound (see internal/playout).
//
// While the server is sending motion as video it stamps each frame with
// when it was captured. Such frames are not shown as they arrive: they
// wait in a short queue, and a goroutine of their own (the presenter)
// shows each at its time. The wait is as long as sound takes to get from
// arriving here to being heard, so that the two meet; it is a tenth of a
// second or so, and applies only while video is playing. Everything else
// (ordinary screen updates, typing, the pointer) is shown at once as
// before, and a server too old to stamp its frames has them shown at once
// too.

import (
	"sync/atomic"
	"time"

	"deskbridge/internal/playout"
	"deskbridge/internal/proto"
	"deskbridge/internal/recorder"
)

// lipSync is added to the wait, in milliseconds: the settings file's
// "lipsync=" line, for a PC whose sound comes out sooner or later than
// reckoned. More shows the picture later.
var lipSync atomic.Int32

// soundDelay is how long sound is taking from arriving here to being
// heard, in milliseconds; 0 while none is playing. Written by whichever
// connection's sound is being played.
// aacDelayMs is how much longer sound takes when it travels as AAC: the
// encoder and decoder each hold on to about a frame of it.
const aacDelayMs = 45

var (
	soundDelay   atomic.Int32
	soundHeardAt atomic.Int64 // when sound last arrived (UnixNano)
)

// videoWait is how long after its capture (beyond the network's own time)
// a video frame should be shown just now.
func videoWait(jitter time.Duration) time.Duration {
	// Enough to smooth out the network's unevenness...
	wait := 50*time.Millisecond + 2*jitter
	// ...and no less than the sound takes, while sound is playing: its
	// queue, and about 40 ms more in the sound card's own.
	if time.Since(time.Unix(0, soundHeardAt.Load())) < time.Second {
		if sound := time.Duration(soundDelay.Load()+40) * time.Millisecond; sound > wait {
			wait = sound
		}
	}
	wait += time.Duration(lipSync.Load()) * time.Millisecond
	return min(max(wait, 0), 400*time.Millisecond)
}

// newPresenter starts the queue that shows a connection's stamped video
// frames, each at its time.
func newPresenter(l *link, video *videoSink) *playout.Queue {
	return playout.NewQueue(func(frame []byte) {
		began := time.Now()
		video.mu.Lock()
		video.handle(frame)
		video.mu.Unlock()
		proto.Release(frame) // decoded: its memory can be used for a later message
		// How long a frame takes to decode and draw, smoothed: what the
		// autopilot goes by (see keepUpTick).
		// (Not counting the odd frame that takes far longer than the
		// rest: the first of a stream waits for its decoder to start.)
		if took := time.Since(began).Microseconds(); took < 100000 {
			l.frameMicros.Store(l.frameMicros.Load() + (took-l.frameMicros.Load())/16)
		}
		if cur.Load() == l { // only the connection in front is on show
			framesShown.Add(1)
			shownTotal.Add(1)
			pPostMessage.Call(hView, wmRepaint, 0, 0)
		}
	}, videoWait)
}

// UI thread only: how many video frames had arrived at the last tick, and
// for how many ticks that has not changed.
var (
	keepUpSeen int64
	keepUpIdle int
)

// keepUpTick runs once a second on the UI thread. If this PC is taking so
// long over each video frame that it cannot show as many a second as were
// asked for, the server is told how many it can manage, and sends no more
// than that: fewer frames shown on time are better than more shown late.
// When it can keep up again the server is told that too.
func keepUpTick() {
	tb := active
	if tb == nil || tb.l == nil {
		return
	}
	l := tb.l
	// With no video arriving there is nothing to keep up with, and what
	// was measured before says nothing about the next video.
	if n := videoTotal.Load(); n != keepUpSeen {
		keepUpSeen, keepUpIdle = n, 0
	} else if keepUpIdle++; keepUpIdle >= 5 {
		l.frameMicros.Store(0)
	}
	asked := tb.opts.fps
	can := 0 // no limit
	if per := l.frameMicros.Load(); per > 0 {
		// Leaving a fifth of the time spare.
		if most := int(800000 / per); most < asked*9/10 {
			can = min(max(most, 5), 120)
		}
	}
	// Told only when it changes by enough to matter, so that the video
	// stream is not started afresh for every wobble.
	if was := int(l.keepUpSent); can != was && (can == 0 || was == 0 || can*10 < was*8 || can*10 > was*13) {
		l.keepUpSent = int32(can)
		sendSurely(l, proto.MsgKeepUp, []byte{byte(can)})
		if can > 0 {
			recorder.Note("autopilot: tab %q: a video frame takes %d ms to decode and draw here; asked its server for no more than %d frames a second", l.name, l.frameMicros.Load()/1000, can)
		} else {
			recorder.Note("autopilot: tab %q: this PC can keep up again; the limit on frames is lifted", l.name)
		}
	}
}
