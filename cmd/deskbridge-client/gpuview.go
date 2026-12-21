//go:build windows

package main

// Drawing video with the graphics card (see internal/mf/present.go).
//
// Experimental, and off unless switched on in the More menu.
//
// While it is on and motion is arriving as video decoded on the graphics
// card, the pictures are not copied out and painted the usual way. A
// window of their own is laid exactly over the picture's place in the
// remote view, and the graphics card converts, scales and shows each
// frame there itself. Everything else (ordinary screen updates, the home
// screen, notes) is drawn the usual way underneath; the video's window
// goes away as soon as the server returns to those.
//
// The window is never clicked: the pointer and keys go through it to the
// view beneath, as if it were not there.

import (
	"sync/atomic"
	"unsafe"
)

const (
	wmVideoShow = wmApp + 29 // main: a connection's video went onto, or came off, the graphics card's window; wParam its id, lParam 1 or 0

	idGPUDraw   = 30 // More menu
	idGPUEncode = 31
)

var (
	pUpdateWindow   = user32.NewProc("UpdateWindow")
	pClientToScreen = user32.NewProc("ClientToScreen")

	gpuDraw   atomic.Bool // the setting: draw video with this PC's graphics card
	gpuEncode atomic.Bool // the setting: ask servers to keep video on their graphics card (see settingsPayload)

	// Touched only on the UI thread.
	hGPUWin    uintptr // the window video is shown on
	videoShown bool
)

func makeVideoWindow(class *uint16) {
	hGPUWin, _, _ = pCreateWindowEx.Call(0, uintptr(unsafe.Pointer(class)), 0, wsChild|wsClipSiblings, 0, 0, 16, 16, hMain, 0, inst, 0)
	// Just above the view, under everything else that floats over it (the
	// toolbar, the cards): to the bottom, and then the view under it.
	const hwndBottom, noMove, noSize, noActivate = 1, 0x2, 0x1, 0x10
	pSetWindowPos.Call(hGPUWin, hwndBottom, 0, 0, 0, 0, noMove|noSize|noActivate)
	pSetWindowPos.Call(hView, hwndBottom, 0, 0, 0, 0, noMove|noSize|noActivate)
}

func videoProc(h, message, wParam, lParam uintptr) uintptr {
	switch message {
	case 0x0084: // WM_NCHITTEST: not here; ask the window underneath
		return ^uintptr(0) // HTTRANSPARENT
	case wmEraseBkgnd:
		return 1
	case wmPaint:
		// The graphics card draws this window. Only tell Windows it
		// need not ask again.
		var ps paintStruct
		pBeginPaint.Call(h, uintptr(unsafe.Pointer(&ps)))
		pEndPaint.Call(h, uintptr(unsafe.Pointer(&ps)))
		return 0
	}
	r, _, _ := pDefWindowProc.Call(h, message, wParam, lParam)
	return r
}

// placeVideo keeps the video's window exactly over the picture.
func placeVideo() {
	if !videoShown || hGPUWin == 0 {
		return
	}
	dx, dy, dw, dh, _, _ := destRect()
	if dw <= 0 || dh <= 0 {
		return
	}
	at := [2]int32{int32(dx), int32(dy)}
	pClientToScreen.Call(hView, uintptr(unsafe.Pointer(&at)))
	pScreenToClient.Call(hMain, uintptr(unsafe.Pointer(&at)))
	pMoveWindow.Call(hGPUWin, uintptr(at[0]), uintptr(at[1]), uintptr(dw), uintptr(dh), 0)
}

// videoOnCard runs when a connection's video starts or stops being shown
// by the graphics card.
func videoOnCard(link uintptr, on bool) {
	l := cur.Load()
	if on && (l == nil || l.id != link || !gpuDraw.Load() || homeShown()) {
		return // not the connection in front (any more)
	}
	if !on && l != nil && l.id != link {
		return
	}
	if on {
		if !videoShown {
			videoShown = true
			placeVideo()
			pShowWindow.Call(hGPUWin, 8) // SW_SHOWNA
		}
		return
	}
	hideVideo()
}

// hideVideo takes the video's window away, having first had the view
// underneath painted, so that what is uncovered is up to date.
func hideVideo() {
	if !videoShown {
		return
	}
	videoShown = false
	pUpdateWindow.Call(hView)
	pShowWindow.Call(hGPUWin, 0)
}

// screenFor is the window a connection's decoder may show its pictures on
// just now, or 0. Any goroutine.
func screenFor(l *link) uintptr {
	if gpuDraw.Load() && cur.Load() == l {
		return hGPUWinShared.Load()
	}
	return 0
}

var hGPUWinShared atomic.Uintptr // hGPUWin, for other goroutines

// addExperimentalMenu adds the two switches to the More menu.
func addExperimentalMenu(menu uintptr) {
	const separator, checked = 0x0800, 0x0008
	flag := func(on bool) uintptr {
		if on {
			return checked
		}
		return 0
	}
	pAppendMenu.Call(menu, separator, 0, 0)
	pAppendMenu.Call(menu, flag(gpuDraw.Load()), idGPUDraw, uintptr(unsafe.Pointer(u16ptr("Experimental: draw video with this PC's graphics card"))))
	pAppendMenu.Call(menu, flag(gpuEncode.Load()), idGPUEncode, uintptr(unsafe.Pointer(u16ptr("Experimental: keep video on the remote PC's graphics card"))))
}

func experimentalPicked(id int) {
	switch id {
	case idGPUDraw:
		gpuDraw.Store(!gpuDraw.Load())
		resendSettings() // whether video may cover only part of the picture goes with it
		if !gpuDraw.Load() {
			hideVideo()
			setStatus("Video is drawn the usual way again.")
		} else {
			setStatus("Experimental: video decoded on this PC's graphics card will be drawn by it too, from the next time video starts.\r\n\r\n" +
				"If the picture goes wrong while video plays (black, frozen, the wrong colours or size), switch this off again in the More menu and tell the author what you saw.")
		}
	case idGPUEncode:
		gpuEncode.Store(!gpuEncode.Load())
		resendSettings()
		if gpuEncode.Load() {
			setStatus("Experimental: remote PCs (Windows, 1.14.0 or newer) are asked to turn the screen into video without it leaving their graphics card.\r\n\r\n" +
				"If the picture goes wrong while video plays, or the connection drops when it starts, switch this off again in the More menu and tell the author what you saw.")
		} else {
			setStatus("Remote PCs make video the usual way again.")
		}
	}
	saveSettings()
}
