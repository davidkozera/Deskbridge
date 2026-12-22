//go:build windows

package main

// Painting only what changed.
//
// Every update to the remote picture used to have the whole of it
// repainted: scaled to the window and put on the screen, on the one
// thread that also answers the mouse and keyboard. For a single character
// typed on a large remote screen that is a great deal of painting for a
// few pixels. Now each connection keeps note of which part of its picture
// has changed since it was last painted, and only that part of the window
// is declared in need of painting. Windows then confines the drawing to
// it: the same call draws the same pixels, but only those inside.
//
// Whatever else needs the whole view painted (a new size, another tab, a
// note over the picture) still asks for all of it, as before.

import (
	"sync/atomic"
	"unsafe"

	"deskbridge/internal/motion"
	"deskbridge/internal/proto"
)

// paintNanos is how long painting the view has taken in all, for the
// record: the difference from one second to the next is that second's.
var paintNanos atomic.Int64

// touch notes that area r of the picture has changed. Any goroutine.
func (l *link) touch(r proto.Rect) {
	if r.W <= 0 || r.H <= 0 {
		return
	}
	l.dirtyMu.Lock()
	if !l.dirtyAll {
		l.dirty = motion.Union(l.dirty, r)
	}
	l.dirtyMu.Unlock()
}

// touchAll notes that all of it may have.
func (l *link) touchAll() {
	l.dirtyMu.Lock()
	l.dirtyAll, l.dirty = true, proto.Rect{}
	l.dirtyMu.Unlock()
}

// changed takes the note of what has changed, leaving it clean.
func (l *link) changed() (r proto.Rect, all bool) {
	l.dirtyMu.Lock()
	r, all = l.dirty, l.dirtyAll
	l.dirty, l.dirtyAll = proto.Rect{}, false
	l.dirtyMu.Unlock()
	return
}

// repaintChanged has the changed part of the picture in front painted.
// UI thread, when a frame has finished.
func repaintChanged(h uintptr) {
	l := cur.Load()
	if l == nil {
		pInvalidateRect.Call(h, 0, 0)
		return
	}
	r, all := l.changed()
	dx, dy, dw, dh, rw, rh := destRect()
	if all || rw <= 0 || rh <= 0 || dw <= 0 || dh <= 0 {
		pInvalidateRect.Call(h, 0, 0)
		return
	}
	if r.W <= 0 || r.H <= 0 {
		return // nothing the view shows has changed
	}
	r = aheadWiden(l, r) // (scrolling shown ahead draws things moved: see scrollahead.go)
	// Where that part of the picture falls in the window, and a little
	// more all round: scaling blends each pixel with its neighbours, so
	// a change reaches slightly past its own edges.
	margin := int32(2 + dw/rw)
	rc := rect{
		left:   int32(dx+r.X*dw/rw) - margin,
		top:    int32(dy+r.Y*dh/rh) - margin,
		right:  int32(dx+((r.X+r.W)*dw+rw-1)/rw) + margin,
		bottom: int32(dy+((r.Y+r.H)*dh+rh-1)/rh) + margin,
	}
	pInvalidateRect.Call(h, uintptr(unsafe.Pointer(&rc)), 0)
}
