//go:build windows

package main

// Tabs nobody is looking at go to sleep.
//
// A connection behind another tab used to be kept ticking over: a couple
// of frames a second, its whole picture held in memory (33 MB for a 4K
// screen), its video decoder kept ready. Now, once it has been behind for
// a short while, its server is told to stop sending altogether (and lets
// go of its screen capture and encoder), the picture is squeezed down to
// a megabyte or two, and the decoder and whatever the server had asked to
// be kept are let go. The connection itself stays up: clicking the tab
// puts the squeezed picture back at once, and the server follows with a
// fresh, exact one.
//
// A server older than this (or a Steam Deck's, until it learns to) never
// says it can sleep; its tab carries on as before.

import (
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"deskbridge/internal/proto"
	"deskbridge/internal/recorder"
)

const (
	sleepAfter = 20 * time.Second // how long a tab is behind another before it sleeps

	idSleepTabs = 32 // More menu
	idRedraw    = 33
)

// sleepTabs is the setting: let tabs that are not in front sleep.
var sleepTabs atomic.Bool

func init() { sleepTabs.Store(true) }

// put-away picture: the remote screen in strips, each compressed the way
// screen updates are.
type strip struct {
	r    proto.Rect
	kind byte
	data []byte
}

type putAway struct {
	w, h   int
	strips []strip
	bytes  int
}

const stripRows = 64

// squeeze compresses a picture.
func squeeze(fb []byte, w, h int) *putAway {
	p := &putAway{w: w, h: h, strips: make([]strip, (h+stripRows-1)/stripRows)}
	each(len(p.strips), func(i int) {
		r := proto.Rect{X: 0, Y: i * stripRows, W: w, H: min(stripRows, h-i*stripRows)}
		kind, data := proto.EncodeRect(fb, w, r, 85|proto.WithZstd)
		p.strips[i] = strip{r, kind, data}
	})
	for _, s := range p.strips {
		p.bytes += len(s.data)
	}
	return p
}

// restore makes the picture again.
func (p *putAway) restore() []byte {
	fb := make([]byte, p.w*p.h*4)
	each(len(p.strips), func(i int) {
		s := p.strips[i]
		proto.DecodeRect(s.kind, s.data, s.r, fb, p.w, p.h)
	})
	return fb
}

// each runs fn(0..n-1) on all the processors.
func each(n int, fn func(i int)) {
	var wg sync.WaitGroup
	var next atomic.Int32
	for w := 0; w < min(runtime.NumCPU(), n); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				fn(i)
			}
		}()
	}
	wg.Wait()
}

// sleepTick runs once a second on the UI thread: any connection that has
// been behind another tab long enough is put to sleep.
func sleepTick() {
	if !sleepTabs.Load() {
		return
	}
	now := time.Now()
	// With the window minimised nobody is looking at the tab in front
	// either: its picture sleeps too (its sound carries on).
	minimised := false
	if r, _, _ := pIsIconic.Call(hMain); r != 0 {
		minimised = true
		if minimisedAt.IsZero() {
			minimisedAt = now
		}
	} else {
		minimisedAt = time.Time{}
	}
	for _, tb := range tabs {
		l := tb.l
		if l == nil || l.features.Load()&proto.FeatSleep == 0 {
			continue
		}
		behind := time.Unix(0, l.behindAt.Load())
		if tb == active {
			if !minimised {
				continue
			}
			behind = minimisedAt
		}
		l.sleepMu.Lock()
		if !l.wantSleep && now.Sub(behind) >= sleepAfter && !busy(l) {
			l.wantSleep = true
			sendSurely(l, proto.MsgSleep, []byte{1})
			recorder.Note("tab %q: asked its server to sleep (window minimised: %v)", l.name, tb == active)
		}
		l.sleepMu.Unlock()
	}
}

var (
	pIsIconic   = user32.NewProc("IsIconic")
	minimisedAt time.Time // UI thread: since when the window has been minimised
)

// wakeFront wakes the tab in front, if its picture was put to sleep while
// the window was minimised. UI thread.
func wakeFront() {
	if active != nil && active.l != nil && wakeLink(active.l) {
		pInvalidateRect.Call(hView, 0, 0)
	}
}

// busy reports that a connection is in the middle of something its
// picture is not needed for but that is better not disturbed: an update
// being sent to its server.
func busy(l *link) bool { return updating }

// wakeLink brings a connection out of sleep, for a tab coming to the
// front: its picture is put back as it was when it went to sleep, and its
// server is asked to start sending again (it begins with the whole
// picture). UI thread.
func wakeLink(l *link) bool {
	l.sleepMu.Lock()
	defer l.sleepMu.Unlock()
	if !l.wantSleep {
		return false
	}
	l.wantSleep = false
	if p := l.away; p != nil {
		began := time.Now()
		fb := p.restore()
		l.fbMu.Lock()
		if l.fb == nil {
			l.fb, l.fbW, l.fbH = fb, p.w, p.h
		}
		l.fbMu.Unlock()
		l.away = nil
		recorder.Note("tab %q: woke; picture put back in %d ms", l.name, time.Since(began).Milliseconds())
	} else {
		recorder.Note("tab %q: woke before it had gone to sleep", l.name)
	}
	l.asleep.Store(false)
	sendSurely(l, proto.MsgSleep, []byte{0})
	return true
}

// wakeAll wakes every connection: for when sleeping is switched off.
func wakeAll() {
	for _, tb := range tabs {
		if tb.l != nil {
			wakeLink(tb.l)
		}
	}
}

// fellAsleep runs on a connection's receiving goroutine when its server
// says it has stopped sending: nothing more will arrive for the picture,
// so it can be put away. If the tab has come to the front in the meantime
// the picture stays.
func fellAsleep(l *link) {
	l.sleepMu.Lock()
	defer l.sleepMu.Unlock()
	if !l.wantSleep || l.away != nil {
		return
	}
	l.fbMu.Lock()
	fb, w, h := l.fb, l.fbW, l.fbH
	l.fbMu.Unlock()
	if fb == nil || w <= 0 || h <= 0 {
		return
	}
	// Nothing draws into it now (the server has stopped, and what it sent
	// before has all been drawn), so it can be read without holding the
	// painter up.
	p := squeeze(fb, w, h)
	l.fbMu.Lock()
	l.fb = nil // the size stays, for the title and the card
	l.fbMu.Unlock()
	l.away = p
	l.asleep.Store(true)
	recorder.Note("tab %q: asleep; its %d MB picture put away in %d KB", l.name, w*h*4>>20, p.bytes>>10)
	go func() {
		time.Sleep(time.Second)
		debug.FreeOSMemory() // hand the memory back to Windows now, not when Go gets round to it
	}()
}

// sendSurely queues a message that must not be lost, waiting for room if
// the queue is full (which it is only when the connection has stalled).
func sendSurely(l *link, t byte, payload []byte) {
	select {
	case l.out <- [2][]byte{{t}, payload}:
	default:
		go func() {
			select {
			case l.out <- [2][]byte{{t}, payload}:
			case <-l.done:
			}
		}()
	}
}

// redrawPicture asks the server of the connection in front to send the
// whole picture again, from nothing: for when it has gone wrong.
func redrawPicture() {
	l := cur.Load()
	switch {
	case l == nil:
		setStatus("There is no connection in front to redraw.")
	case l.features.Load()&proto.FeatRefresh == 0:
		// An older server: a fresh video stream is the most it can be asked for.
		sendSurely(l, proto.MsgVideoRestart, nil)
		setStatus("Asked " + l.name + " to start its video afresh. (It is too old a version to redraw the whole picture on request: update it, or disconnect and connect again.)")
	default:
		sendSurely(l, proto.MsgRefresh, nil)
		recorder.Note("tab %q: the person asked for the picture to be redrawn", l.name)
		setStatus("Asked " + l.name + " to send the whole picture again.\r\n\r\nIf the picture had gone wrong, click \"Save diagnostics\" below and send the file to the author: it holds the last couple of minutes of how the connection was doing.")
	}
}

// addPictureMenu adds "Redraw the picture" and the sleeping switch to the
// More menu.
func addPictureMenu(menu uintptr) {
	const separator, checked, grayed = 0x0800, 0x0008, 0x0001
	pAppendMenu.Call(menu, separator, 0, 0)
	flags := uintptr(0)
	if cur.Load() == nil {
		flags = grayed
	}
	pAppendMenu.Call(menu, flags, idRedraw, uintptr(unsafe.Pointer(u16ptr("Redraw the picture"))))
	flags = 0
	if sleepTabs.Load() {
		flags = checked
	}
	pAppendMenu.Call(menu, flags, idSleepTabs, uintptr(unsafe.Pointer(u16ptr("Let tabs I am not looking at sleep"))))
}
