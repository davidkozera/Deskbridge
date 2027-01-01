//go:build windows

package main

// Two small cards that float over the remote screen.
//
// The connection card opens under the signal bars in the strip of tabs and
// says how the connection in front is doing: how it reaches its PC, the
// speed and round trip the server has measured, and the frames arriving.
//
// The transfer card sits in the bottom right-hand corner while files from
// this PC are crossing to the remote one, with how far they have got, how
// fast, and an x to stop them. (Files coming the other way are copied by
// File Explorer here, which shows its own progress.)

import (
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"
)

const (
	wmTransfer = wmApp + 25 // main: files went on offer, or the first piece of one was sent

	timerTransfer = 9 // while the transfer card is up: bring it up to date

	qualityW, qualityH = 264, 188 // the cards, at 96 dpi
	trayW, trayH       = 320, 96
)

var (
	pCreateRoundRectRgn = gdi32.NewProc("CreateRoundRectRgn")
	pSetWindowRgn       = user32.NewProc("SetWindowRgn")

	// Touched only on the UI thread.
	hLinkCard, hTray uintptr
	cardPlaces       = map[uintptr][4]int{} // where each card on show is
	qualityShown     bool
	trayHot          bool // the pointer is on the tray's x
	trayTracking     bool
)

func makeCards(class *uint16) {
	make := func() uintptr {
		h, _, _ := pCreateWindowEx.Call(0, uintptr(unsafe.Pointer(class)), 0, wsChild|wsClipSiblings, 0, 0, 10, 10, hMain, 0, inst, 0)
		return h
	}
	hLinkCard, hTray = make(), make()
}

// placeCard puts a card at a place in the main window, rounds its
// corners, and shows or hides it.
func placeCard(h uintptr, x, y, w, ht int, show bool) {
	if !show {
		delete(cardPlaces, h)
		pShowWindow.Call(h, 0)
		return
	}
	place := [4]int{x, y, w, ht}
	if cardPlaces[h] == place {
		return // already there
	}
	cardPlaces[h] = place
	pMoveWindow.Call(h, uintptr(x), uintptr(y), uintptr(w), uintptr(ht), 1)
	rgn, _, _ := pCreateRoundRectRgn.Call(0, 0, uintptr(w+1), uintptr(ht+1), uintptr(sc(16)), uintptr(sc(16)))
	pSetWindowRgn.Call(h, rgn, 1) // the window keeps the shape; it is not ours to delete
	const hwndTop, noMove, noSize, noActivate, showWindow = 0, 0x2, 0x1, 0x10, 0x40
	pSetWindowPos.Call(h, hwndTop, 0, 0, 0, 0, noMove|noSize|noActivate|showWindow)
}

// placeCards runs at the end of layout: (vx, vy) to (cw, ch) is the remote
// view.
func placeCards(vx, vy, cw, ch int) {
	// The connection card: under the signal bars, kept on the screen.
	show := qualityShown && cur.Load() != nil
	if !show {
		qualityShown = false
	}
	var rc rect
	pGetWindowRect.Call(hTabs, uintptr(unsafe.Pointer(&rc)))
	at := [2]int32{rc.left, rc.bottom}
	pScreenToClient.Call(hMain, uintptr(unsafe.Pointer(&at)))
	g := stripGeometry()
	x := int(at[0]) + g.soundX - sc(qualityW)
	x = min(max(x, vx+sc(8)), max(cw-sc(qualityW)-sc(8), 0))
	placeCard(hLinkCard, x, int(at[1])+sc(6), sc(qualityW), sc(qualityH), show)

	placeCard(hTray, cw-sc(trayW)-sc(16), ch-sc(trayH)-sc(16), sc(trayW), sc(trayH), trayUp())
}

func toggleQuality() {
	qualityShown = !qualityShown && cur.Load() != nil
	layout()
	pInvalidateRect.Call(hLinkCard, 0, 0)
	pInvalidateRect.Call(hTabs, 0, 0)
}

func hideQuality() {
	if qualityShown {
		qualityShown = false
		layout()
		pInvalidateRect.Call(hTabs, 0, 0)
	}
}

// ---------- how good the connection is ----------

// qualityLevel is how many of the four bars a connection earns, going by
// what its server has measured: the round trip, and the speed if the
// connection turned out slower than a local network.
func qualityLevel(l *link) int {
	if l == nil {
		return 0
	}
	level := 4
	switch ms := int(l.linkMs.Load()); {
	case ms > 180:
		level = 1
	case ms > 90:
		level = 2
	case ms > 40:
		level = 3
	}
	switch k := l.linkKbit.Load(); {
	case k <= 0:
	case k < 3000:
		level = min(level, 1)
	case k < 8000:
		level = min(level, 2)
	case k < 20000:
		level = min(level, 3)
	}
	return level
}

var qualityWords = [...]string{"Not connected", "Poor", "Fair", "Good", "Excellent"}

// drawBars draws the four signal bars in a box, the first level of them
// lit.
func drawBars(hdc uintptr, l, t, r, b, level int, lit, unlit uint32) {
	bw, gap := sc(3), sc(2)
	total := 4*bw + 3*gap
	x, base := l+(r-l-total)/2, t+(b-t)/2+sc(7)
	for i := 0; i < 4; i++ {
		c := unlit
		if i < level {
			c = lit
		}
		fillRect(hdc, x, base-sc(4+3*i), x+bw, base, c)
		x += bw + gap
	}
}

func speedText(kbit int64) string {
	switch {
	case kbit <= 0:
		return "As fast as a local network"
	case kbit >= 10000:
		return strconv.FormatInt(kbit/1000, 10) + " Mbit/s"
	}
	return strconv.FormatFloat(float64(kbit)/1000, 'f', 1, 64) + " Mbit/s"
}

func paintQuality(hdc uintptr, w, h int) {
	fillRect(hdc, 0, 0, w, h, look.surface)
	roundRectOutline(hdc, 0, 0, w, h, sc(8), look.line)
	l := cur.Load()
	if l == nil {
		return
	}
	level := qualityLevel(l)
	m := sc(16)
	drawBars(hdc, m, sc(12), m+sc(20), sc(40), level, look.accent, look.line)
	pSelectObject.Call(hdc, hFontBold)
	drawText(hdc, qualityWords[level]+" connection", m+sc(28), sc(12), w-m, sc(40), look.text, dtSingle|dtVCentre|dtNoPrefix)
	pSelectObject.Call(hdc, hFont)
	fillRect(hdc, m, sc(46), w-m, sc(46)+1, look.line)

	route := "Local network"
	switch {
	case l.bundled:
		route = "Internet (relay, with lanes)"
	case l.relayed:
		route = "Internet (relay)"
	case l.viaHop:
		route = "Internet (relay, UDP)"
	case l.direct:
		route = "Internet (direct)"
	}
	trip := "Measuring..."
	if ms := l.linkMs.Load(); ms > 0 {
		trip = strconv.Itoa(int(ms)) + " ms"
	}
	frames := "Measuring..."
	if measuredFPS >= 0 {
		frames = strconv.Itoa(measuredFPS) + " a second"
		if active != nil {
			frames += " (up to " + strconv.Itoa(active.opts.fps) + ")"
		}
	}
	screen := "Waiting..."
	l.fbMu.RLock()
	if l.fbW > 0 {
		screen = strconv.Itoa(l.fbW) + " x " + strconv.Itoa(l.fbH)
	}
	l.fbMu.RUnlock()
	rows := [][2]string{
		{"Route", route},
		{"Speed", speedText(l.linkKbit.Load())},
		{"Round trip", trip},
		{"Frames", frames},
		{"Remote screen", screen},
	}
	y := sc(54)
	for _, row := range rows {
		drawText(hdc, row[0], m, y, m+sc(96), y+sc(24), look.muted, dtSingle|dtVCentre|dtNoPrefix)
		drawText(hdc, row[1], m+sc(96), y, w-m, y+sc(24), look.text, dtSingle|dtVCentre|dtNoPrefix|dtEllipsis)
		y += sc(25)
	}
}

// ---------- files on their way to the remote PC ----------

const (
	xferNone    = iota
	xferWaiting // dropped; the remote PC has not started taking them
	xferSending
	xferDone
	xferStopped
	xferCancelled
)

// xfer is the files on offer to the remote PC and how far they have got.
// The clipboard's goroutines write it; the UI reads it.
var xfer struct {
	sync.Mutex
	id       uint32
	state    int
	dropped  bool // they were dropped on the remote screen, not copied
	to       string
	files    int
	bytes    int64
	sent     int64
	got      map[uint32]int64 // how far into each file has been sent
	sizes    map[uint32]int64
	name     string // the file being sent
	active   time.Time
	ended    time.Time
	markAt   time.Time // for working out the speed
	markSent int64
	speed    float64 // bytes a second
}

// filesOffered is called by clipboard sharing when files from this PC go
// on offer to the remote one.
func filesOffered(id uint32, files int, bytes int64) {
	xfer.Lock()
	dropped := xfer.dropped && xfer.state == xferWaiting && xfer.id == 0
	xfer.id, xfer.files, xfer.bytes, xfer.sent = id, files, bytes, 0
	xfer.got, xfer.sizes = map[uint32]int64{}, map[uint32]int64{}
	xfer.name, xfer.speed, xfer.active = "", 0, time.Now()
	xfer.dropped = dropped
	if dropped {
		xfer.state = xferWaiting
	} else {
		xfer.state = xferNone // copied: nothing to show until it is pasted there
	}
	xfer.Unlock()
	pPostMessage.Call(hMain, wmTransfer, 0, 0)
}

// fileSending is called as each piece of a file has been sent.
func fileSending(id, index uint32, rel string, end, size int64) {
	xfer.Lock()
	if id != xfer.id || xfer.got == nil {
		xfer.Unlock()
		return
	}
	now := time.Now()
	wake := xfer.state != xferSending
	if wake {
		if xfer.state == xferDone || xfer.state == xferStopped || xfer.state == xferCancelled {
			// Pasted a second time: count from the start again.
			xfer.got, xfer.sent = map[uint32]int64{}, 0
		}
		xfer.state, xfer.markAt, xfer.markSent, xfer.speed = xferSending, now, xfer.sent, 0
	}
	if end > xfer.got[index] {
		xfer.sent += end - xfer.got[index]
		xfer.got[index] = end
	}
	xfer.sizes[index] = size
	if i := strings.LastIndexByte(rel, '/'); i >= 0 {
		rel = rel[i+1:]
	}
	xfer.name, xfer.active = rel, now
	xfer.Unlock()
	if wake {
		pPostMessage.Call(hMain, wmTransfer, 0, 0)
	}
}

// transferDropped notes that the files about to go on offer were dropped
// on the remote screen, so the card shows from the start.
func transferDropped(to string, files int) {
	xfer.Lock()
	xfer.id, xfer.state, xfer.dropped, xfer.to = 0, xferWaiting, true, to
	xfer.files, xfer.bytes, xfer.sent, xfer.name = files, 0, 0, ""
	xfer.got, xfer.active = nil, time.Now()
	xfer.Unlock()
	transferChanged()
}

func trayUp() bool {
	xfer.Lock()
	defer xfer.Unlock()
	return xfer.state != xferNone && len(tabs) > 0
}

// transferChanged shows or hides the card and keeps it ticking while it
// is up.
func transferChanged() {
	xfer.Lock()
	if xfer.to == "" || xfer.state == xferSending && !xfer.dropped {
		if l := cur.Load(); l != nil {
			xfer.to = l.name
		}
	}
	xfer.Unlock()
	if trayUp() {
		pSetTimer.Call(hMain, timerTransfer, 250, 0)
	} else {
		pKillTimer.Call(hMain, timerTransfer)
	}
	layout()
	pInvalidateRect.Call(hTray, 0, 0)
}

// transferTick moves the card on: works out the speed, notices the end,
// and takes the card down a little after it.
func transferTick() {
	now := time.Now()
	xfer.Lock()
	switch xfer.state {
	case xferSending:
		if since := now.Sub(xfer.markAt); since >= time.Second {
			rate := float64(xfer.sent-xfer.markSent) / since.Seconds()
			if xfer.speed == 0 {
				xfer.speed = rate
			} else {
				xfer.speed = (xfer.speed + rate) / 2
			}
			xfer.markAt, xfer.markSent = now, xfer.sent
		}
		switch {
		case xfer.bytes > 0 && xfer.sent >= xfer.bytes:
			xfer.state, xfer.ended = xferDone, now
		case now.Sub(xfer.active) > 10*time.Second:
			// Nothing asked for in a while: stopped on the remote PC.
			xfer.state, xfer.ended = xferStopped, now
		}
	case xferWaiting:
		if now.Sub(xfer.active) > 40*time.Second {
			xfer.state = xferNone
		}
	case xferDone, xferStopped, xferCancelled:
		if now.Sub(xfer.ended) > 4*time.Second {
			xfer.state = xferNone
		}
	}
	gone := xfer.state == xferNone
	xfer.Unlock()
	if gone {
		transferChanged()
		return
	}
	pInvalidateRect.Call(hTray, 0, 0)
}

func cancelTransfer() {
	xfer.Lock()
	live := xfer.state == xferWaiting || xfer.state == xferSending
	if live {
		xfer.state, xfer.ended = xferCancelled, time.Now()
	}
	xfer.Unlock()
	if !live {
		return
	}
	if clip != nil {
		clip.CancelOffer()
	}
	pendingDrop.id = 0
	pKillTimer.Call(hMain, timerDropHint)
	pKillTimer.Call(hMain, timerDropPaste)
	setStatus("Stopped sending the files to the remote PC.")
	pInvalidateRect.Call(hTray, 0, 0)
}

// amount writes a number of bytes the way File Explorer does.
func amount(n int64) string {
	switch {
	case n >= 1<<30:
		return strconv.FormatFloat(float64(n)/(1<<30), 'f', 2, 64) + " GB"
	case n >= 10<<20:
		return strconv.FormatInt(n>>20, 10) + " MB"
	case n >= 1<<20:
		return strconv.FormatFloat(float64(n)/(1<<20), 'f', 1, 64) + " MB"
	case n >= 1<<10:
		return strconv.FormatInt(n>>10, 10) + " KB"
	}
	return strconv.FormatInt(n, 10) + " bytes"
}

// trayClose is where the tray's x is.
func trayClose(w int) (l, t, r, b int) { return w - sc(36), sc(8), w - sc(10), sc(34) }

func paintTray(hdc uintptr, w, h int) {
	fillRect(hdc, 0, 0, w, h, look.surface)
	roundRectOutline(hdc, 0, 0, w, h, sc(8), look.line)
	xfer.Lock()
	state, to, files, bytes, sent, name, speed := xfer.state, xfer.to, xfer.files, xfer.bytes, xfer.sent, xfer.name, xfer.speed
	done := 0
	for i, got := range xfer.got {
		if got >= xfer.sizes[i] {
			done++
		}
	}
	xfer.Unlock()
	m := sc(16)
	title, detail := "", ""
	switch state {
	case xferWaiting:
		title, detail = "Sending "+items(files)+" to "+to, "Getting them ready..."
	case xferSending:
		title = "Sending to " + to
		detail = amount(sent) + " of " + amount(bytes)
		if files > 1 {
			detail = strconv.Itoa(min(done+1, files)) + " of " + strconv.Itoa(files) + "  ·  " + detail
		}
		if speed > 0 {
			detail += "  ·  " + amount(int64(speed)) + "/s"
		}
	case xferDone:
		title, detail = "Sent to "+to, items(files)+", "+amount(bytes)
	case xferStopped:
		title, detail = "Stopped on "+to, amount(sent)+" of "+amount(bytes)+" was sent"
	case xferCancelled:
		title, detail = "Stopped", "The files were not all sent."
	default:
		return
	}
	pSelectObject.Call(hdc, hFontBold)
	drawText(hdc, title, m, sc(10), w-sc(40), sc(32), look.text, dtSingle|dtVCentre|dtNoPrefix|dtEllipsis)
	pSelectObject.Call(hdc, hFont)
	if state == xferWaiting || state == xferSending {
		cl, ct, cr, cb := trayClose(w)
		ink := look.muted
		if trayHot {
			roundRect(hdc, cl, ct, cr, cb, sc(4), look.hover, look.hover)
			ink = look.text
		}
		glyph(hdc, hFontIconSmall, iconClose, cl, ct, cr, cb, ink)
	}
	if state == xferSending && name != "" {
		drawText(hdc, name, m, sc(32), w-m, sc(52), look.muted, dtSingle|dtVCentre|dtNoPrefix|dtEllipsis)
	}
	// The bar.
	bl, bt, br, bb := m, sc(56), w-m, sc(62)
	roundRect(hdc, bl, bt, br, bb, sc(3), look.line, look.line)
	part := 0
	switch {
	case state == xferDone:
		part = br - bl
	case bytes > 0:
		part = int(int64(br-bl) * min(sent, bytes) / bytes)
	}
	if part > sc(6) {
		c := look.accent
		if state == xferStopped || state == xferCancelled {
			c = look.faint
		}
		roundRect(hdc, bl, bt, bl+part, bb, sc(3), c, c)
	}
	drawText(hdc, detail, m, sc(66), w-m, sc(88), look.muted, dtSingle|dtVCentre|dtNoPrefix|dtEllipsis)
}

// ---------- the cards' window ----------

func cardProc(h, message, wParam, lParam uintptr) uintptr {
	x, y := int(int16(lParam)), int(int16(lParam>>16))
	switch message {
	case wmEraseBkgnd:
		return 1
	case wmPaint:
		var ps paintStruct
		screen, _, _ := pBeginPaint.Call(h, uintptr(unsafe.Pointer(&ps)))
		var rc rect
		pGetClientRect.Call(h, uintptr(unsafe.Pointer(&rc)))
		w, ht := int(rc.right), int(rc.bottom)
		// Drawn out of sight first, so that the moving numbers do not
		// flicker.
		hdc, _, _ := pCreateCompatibleDC.Call(screen)
		bitmap, _, _ := pCreateCompatibleBitmap.Call(screen, uintptr(max(w, 1)), uintptr(max(ht, 1)))
		if hdc != 0 && bitmap != 0 {
			oldBitmap, _, _ := pSelectObject.Call(hdc, bitmap)
			old, _, _ := pSelectObject.Call(hdc, hFont)
			pSetBkMode.Call(hdc, 1)
			if h == hLinkCard {
				paintQuality(hdc, w, ht)
			} else {
				paintTray(hdc, w, ht)
			}
			pBitBlt.Call(screen, 0, 0, uintptr(w), uintptr(ht), hdc, 0, 0, 0x00CC0020) // SRCCOPY
			pSelectObject.Call(hdc, old)
			pSelectObject.Call(hdc, oldBitmap)
		}
		pDeleteObject.Call(bitmap)
		pDeleteDC.Call(hdc)
		pEndPaint.Call(h, uintptr(unsafe.Pointer(&ps)))
		return 0
	case wmMouseMove:
		if h == hTray {
			var rc rect
			pGetClientRect.Call(h, uintptr(unsafe.Pointer(&rc)))
			l, t, r, b := trayClose(int(rc.right))
			if hot := x >= l && x < r && y >= t && y < b; hot != trayHot {
				trayHot = hot
				pInvalidateRect.Call(h, 0, 0)
			}
			if !trayTracking {
				trayTracking = true
				track := struct {
					size  uint32
					flags uint32
					hwnd  uintptr
					hover uint32
				}{flags: 2 /* TME_LEAVE */, hwnd: h}
				track.size = uint32(unsafe.Sizeof(track))
				pTrackMouseEvent.Call(uintptr(unsafe.Pointer(&track)))
			}
		}
		return 0
	case wmMouseLeave:
		if h == hTray {
			trayTracking = false
			if trayHot {
				trayHot = false
				pInvalidateRect.Call(h, 0, 0)
			}
		}
		return 0
	case wmLButtonDown:
		if h == hTray && trayHot {
			cancelTransfer()
		}
		return 0
	}
	r, _, _ := pDefWindowProc.Call(h, message, wParam, lParam)
	return r
}
