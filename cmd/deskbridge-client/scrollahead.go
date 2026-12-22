//go:build windows

package main

// Scrolling shown before the remote PC has answered (see internal/ahead,
// which decides what to show; this file tells it what happens and draws
// what it says).

import (
	"sync/atomic"
	"time"
	"unsafe"

	"deskbridge/internal/ahead"
	"deskbridge/internal/motion"
	"deskbridge/internal/proto"
)

// scrollAhead is the settings file's "scrollahead": 1 (the default) when
// the connection is slow enough for it to show, 0 never, 2 always.
var scrollAhead atomic.Int32

func init() { scrollAhead.Store(1) }

var (
	pSaveDC            = gdi32.NewProc("SaveDC")
	pRestoreDC         = gdi32.NewProc("RestoreDC")
	pExcludeClipRect   = gdi32.NewProc("ExcludeClipRect")
	pIntersectClipRect = gdi32.NewProc("IntersectClipRect")
)

const timerAhead = 77 // on the view, while a guess is on show: is it still good?

// Where the pointer last was on the remote screen. UI thread.
var pointerX, pointerY int

func aheadMode() ahead.Mode {
	switch {
	case scrollAhead.Load() == 0 || gpuDraw.Load():
		// (Not while the graphics card draws video itself: its window
		// lies over the picture.)
		return ahead.Off
	case scrollAhead.Load() == 2:
		return ahead.Always
	}
	return ahead.Auto
}

// aheadWheel is told of each turn of the wheel sent to the remote PC. UI
// thread.
func aheadWheel(units int) {
	l := cur.Load()
	if l == nil {
		return
	}
	// With Ctrl, Shift or Alt held the wheel does something else (zooms,
	// scrolls sideways): nothing is guessed, and nothing learned.
	for _, vk := range []uint32{0x10, 0x11, 0x12, 0xA0, 0xA1, 0xA2, 0xA3, 0xA4, 0xA5} {
		if keysDown[vk] {
			return
		}
	}
	l.ahead.SetMode(aheadMode())
	if l.ahead.Wheel(units, pointerX, pointerY, time.Duration(l.linkMs.Load())*time.Millisecond, time.Now()) {
		aheadRepaint(l)
	}
	if l.ahead.Active() {
		pSetTimer.Call(hView, timerAhead, 40, 0)
	}
}

// aheadTick runs on the timer while a guess is on show. UI thread.
func aheadTick() {
	l := cur.Load()
	if l == nil {
		pKillTimer.Call(hView, timerAhead)
		return
	}
	if l.ahead.Tick(time.Duration(l.linkMs.Load())*time.Millisecond, time.Now()) {
		aheadRepaint(l)
	}
	if !l.ahead.Active() {
		pKillTimer.Call(hView, timerAhead)
	}
}

// aheadTouch notes that the part of the picture guessed at must be
// painted again. Any goroutine; whoever calls sees to the painting (the
// receiver's frames end with one).
func aheadTouch(l *link) {
	l.touch(l.ahead.Area())
}

func aheadRepaint(l *link) {
	aheadTouch(l)
	if cur.Load() == l {
		pPostMessage.Call(hView, wmRepaint, 0, 0)
	}
}

// aheadWiden makes sure that when anything in the part of the picture
// guessed at is to be painted, all of that part is: what is drawn there
// is shown moved, so a change in one place shows in another.
func aheadWiden(l *link, r proto.Rect) proto.Rect {
	if g, on := l.ahead.Show(); on && motion.Touches(r, g.Area) {
		return motion.Union(r, g.Area)
	}
	return r
}

// paintAhead draws the picture with a guess on show: everything outside
// the guessed part as it is, and that part moved, with a plain band where
// what has scrolled into view is still to come. It reports false, having
// drawn nothing, if there is no guess to show. The caller holds l.fbMu.
func paintAhead(hdc uintptr, l *link, fb []byte, fbW, fbH, dx, dy, dw, dh int, bi *bitmapInfoHeader) bool {
	// (A guess left standing on a tab that was not in front is looked at
	// again first.)
	l.ahead.Tick(time.Duration(l.linkMs.Load())*time.Millisecond, time.Now())
	g, on := l.ahead.Show()
	a := g.Area
	if !on || a.X < 0 || a.Y < 0 || a.W <= 0 || a.H <= 0 || a.X+a.W > fbW || a.Y+a.H > fbH {
		return false
	}
	p := g.Parts()
	if p.Rows <= 0 || p.SrcY < a.Y || p.SrcY+p.Rows > a.Y+a.H {
		return false
	}
	col := func(x int) uintptr { return uintptr(dx + x*dw/fbW) }
	row := func(y int) uintptr { return uintptr(dy + y*dh/fbH) }
	left, top, right, bottom := col(a.X), row(a.Y), col(a.X+a.W), row(a.Y+a.H)
	if right <= left || bottom <= top {
		return false
	}
	const copyBits = 0x00CC0020
	// All but the guessed part, as ever.
	pSaveDC.Call(hdc)
	pExcludeClipRect.Call(hdc, left, top, right, bottom)
	pStretchDIBits.Call(hdc, uintptr(dx), uintptr(dy), uintptr(dw), uintptr(dh),
		0, 0, uintptr(fbW), uintptr(fbH),
		uintptr(unsafe.Pointer(&fb[0])), uintptr(unsafe.Pointer(bi)), 0, copyBits)
	pRestoreDC.Call(hdc, ^uintptr(0))
	// The guessed part, and nothing outside it.
	pSaveDC.Call(hdc)
	pIntersectClipRect.Call(hdc, left, top, right, bottom)
	if p.GapRows > 0 {
		b, gr, r := ahead.Ground(fb, fbW, a)
		brush, _, _ := pCreateSolidBrush.Call(uintptr(r) | uintptr(gr)<<8 | uintptr(b)<<16)
		band := rect{left: int32(left), top: int32(row(p.GapY)), right: int32(right), bottom: int32(row(p.GapY + p.GapRows))}
		pFillRect.Call(hdc, uintptr(unsafe.Pointer(&band)), brush)
		pDeleteObject.Call(brush)
	}
	// The rows that stay in view, drawn where they have moved to. They
	// are given to Windows as a picture of their own, beginning at their
	// first row, so that there is no doubt which rows are meant.
	part := *bi
	part.Height = -int32(p.Rows)
	pStretchDIBits.Call(hdc, left, row(p.DstY), right-left, row(p.DstY+p.Rows)-row(p.DstY),
		uintptr(a.X), 0, uintptr(a.W), uintptr(p.Rows),
		uintptr(unsafe.Pointer(&fb[p.SrcY*fbW*4])), uintptr(unsafe.Pointer(&part)), 0, copyBits)
	pRestoreDC.Call(hdc, ^uintptr(0))
	return true
}
