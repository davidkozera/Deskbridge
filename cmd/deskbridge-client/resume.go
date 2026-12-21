//go:build windows

package main

// Carrying on after the connection drops (see internal/resume).
//
// When a connection is lost the tab keeps the picture it had, and goes on
// showing it (with a note that it is reconnecting) instead of going black.
// The new connection starts from that picture: the server is told how far
// the old one got and sends only what the client missed and what has
// changed since. A server that no longer has its side of it (it restarted,
// or too long has passed) simply sends everything, as before.

import (
	"time"
	"unsafe"

	"deskbridge/internal/proto"
	"deskbridge/internal/recorder"
	"deskbridge/internal/resume"
)

// heldPicture is what a tab keeps of a connection that was lost.
type heldPicture struct {
	fb    []byte
	w, h  int
	token resume.Token
	frame uint32 // the last frame that arrived in full
	at    time.Time
}

// heldFor is how long it is worth keeping: a little longer than a server
// keeps its side.
const heldFor = 2 * time.Minute

// holdPicture takes a lost connection's picture into its tab's keeping.
// UI thread; the connection's receiving goroutine has finished.
func holdPicture(tb *tab, l *link) {
	tb.held = nil
	tok := l.token.Load()
	if tok == nil || l.asleep.Load() {
		return
	}
	l.fbMu.Lock()
	fb, w, h := l.fb, l.fbW, l.fbH
	l.fbMu.Unlock()
	if fb == nil || w <= 0 || h <= 0 {
		return
	}
	tb.held = &heldPicture{fb: fb, w: w, h: h, token: *tok, frame: l.frames.Load(), at: time.Now()}
}

// resumeOn starts a new connection from the picture its tab kept, if it
// kept one: the picture goes up at once, and the server is asked to carry
// on from it. Before the connection's goroutines start.
func resumeOn(tb *tab, l *link) {
	held := tb.held
	tb.held = nil
	if held == nil || time.Since(held.at) > heldFor {
		return
	}
	l.fb, l.fbW, l.fbH = held.fb, held.w, held.h
	// The display first, so that the server's first picture is of the
	// one this picture is of; then the request, ahead of the settings.
	if tb.wantedDisplay != noPreference {
		l.out <- [2][]byte{{proto.MsgSelectMonitor}, {byte(int8(tb.wantedDisplay))}}
	}
	l.out <- [2][]byte{{proto.MsgResume}, resume.Ask{Token: held.token, Frame: held.frame}.Encode()}
	recorder.Note("tab %q: asked to carry on from the picture it had (frame %d, lost %d s ago)", tb.target.name, held.frame, int(time.Since(held.at).Seconds()))
}

// goodbye closes a connection on purpose: the server is told, so that it
// does not keep the picture for a return that is not coming.
func goodbye(l *link) {
	go func() {
		l.c.Send(proto.MsgBye, true)
		l.close()
	}()
}

// paintHeld draws the picture a reconnecting tab kept, with its note over
// it, in the given place of the view.
func paintHeld(hdc uintptr, held *heldPicture, dx, dy, dw, dh int, note string, rc *rect) {
	bi := bitmapInfoHeader{Size: 40, Width: int32(held.w), Height: -int32(held.h), Planes: 1, BitCount: 32}
	pSetStretchBltMode.Call(hdc, 4) // HALFTONE
	pSetBrushOrgEx.Call(hdc, 0, 0, 0)
	pStretchDIBits.Call(hdc, uintptr(dx), uintptr(dy), uintptr(dw), uintptr(dh),
		0, 0, uintptr(held.w), uintptr(held.h),
		uintptr(unsafe.Pointer(&held.fb[0])), uintptr(unsafe.Pointer(&bi)), 0, 0x00CC0020)
	if note == "" {
		return
	}
	// The note on a dark band across the middle, so that it reads over
	// any picture.
	const blackness = 0x42
	band := rect{rc.left, (rc.top+rc.bottom)/2 - int32(sc(22)), rc.right, (rc.top+rc.bottom)/2 + int32(sc(22))}
	pPatBlt.Call(hdc, uintptr(band.left), uintptr(band.top), uintptr(band.right-band.left), uintptr(band.bottom-band.top), blackness)
	old, _, _ := pSelectObject.Call(hdc, hFont)
	pSetBkMode.Call(hdc, 1)
	pSetTextColor.Call(hdc, 0x00E0E0E0)
	pDrawText.Call(hdc, uintptr(unsafe.Pointer(u16ptr(note))), ^uintptr(0), uintptr(unsafe.Pointer(&band)), 0x25) // centred, single line
	pSelectObject.Call(hdc, old)
}
