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
)

// lipSync is added to the wait, in milliseconds: the settings file's
// "lipsync=" line, for a PC whose sound comes out sooner or later than
// reckoned. More shows the picture later.
var lipSync atomic.Int32

// soundDelay is how long sound is taking from arriving here to being
// heard, in milliseconds; 0 while none is playing. Written by whichever
// connection's sound is being played.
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
		video.mu.Lock()
		video.handle(frame)
		video.mu.Unlock()
		if cur.Load() == l { // only the connection in front is on show
			framesShown.Add(1)
			shownTotal.Add(1)
			pPostMessage.Call(hView, wmRepaint, 0, 0)
		}
	}, videoWait)
}
