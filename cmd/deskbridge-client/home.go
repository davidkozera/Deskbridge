//go:build windows

package main

// The home screen: what the right-hand side shows while no connection is
// open. Each saved connection has a card with a small picture of its
// screen as it was last seen, its name, and whether its PC is answering
// just now. Clicking a card connects.
//
// The pictures are kept beside the settings file, one for each saved
// connection, encrypted for this Windows account like the remembered
// passwords. Whether a PC is answering comes from the same check that
// finds out which servers need updating (see fleet.go), so only saved
// connections with a remembered password can say.

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"
)

const (
	wmHome = wmApp + 24 // main: something the home screen shows has changed

	timerHome = 8 // while the home screen is on show: ask the saved PCs again

	thumbW, thumbH = 320, 180 // the most a kept picture measures

	cardW        = 240 // a card, at 96 dpi (its height is cardH)
	cardGap      = 18
	cardPictureH = 135
	homeMargin   = 36
	homeHeadH    = 64
)

// thumb is a small picture of a remote screen: 4 bytes a pixel, blue first,
// top row first.
type thumb struct {
	w, h int
	pix  []byte
}

var (
	thumbMu sync.Mutex
	thumbs  = map[string]*thumb{} // by connection name, lower case

	// Touched only on the UI thread.
	homeHot     = -1 // the card the pointer is over
	homeScroll  int  // how far the cards are scrolled, in pixels
	homeChecked time.Time
	thumbTick   int
)

// homeShown reports whether the home screen ("Your PCs") is what the
// view shows: it is whenever the Home tab is in front, which is whenever
// no connection's tab is (see goHome).
func homeShown() bool { return active == nil && !fullscreen }

// cardH is how tall a card is, at 96 dpi: with a line more while a relay
// code is set, for whether its PC is ready for the relay.
func cardH() int {
	if relayAddress != "" {
		return 224
	}
	return 204
}

// goHome brings the Home tab to the front, leaving every connection
// open behind it.
func goHome() {
	if fullscreen {
		toggleFullscreen() // (the home screen is not shown full screen)
	}
	if active != nil {
		activate(nil, false)
	}
	homeHot = -1
	homeRefresh()
	transferChanged()
	pInvalidateRect.Call(hView, 0, 0)
}

func thumbPath(name string) string {
	path := settingsPath()
	if path == "" {
		return ""
	}
	sum := sha1.Sum([]byte(strings.ToLower(name)))
	return filepath.Join(filepath.Dir(path), "previews", hex.EncodeToString(sum[:8])+".bin")
}

// snapshot makes a small picture of a connection's remote screen as it is
// now; nil if there is none yet.
func snapshot(l *link) *thumb {
	l.fbMu.RLock()
	defer l.fbMu.RUnlock()
	fb, w, h := l.fb, l.fbW, l.fbH
	if fb == nil || w < 16 || h < 16 || len(fb) < w*h*4 {
		return nil
	}
	tw, th := thumbW, thumbW*h/w
	if th > thumbH {
		tw, th = thumbH*w/h, thumbH
	}
	tw, th = max(tw, 1), max(th, 1)
	t := &thumb{w: tw, h: th, pix: make([]byte, tw*th*4)}
	// Each pixel is the average of a few spread over the area it stands
	// for, which keeps text from turning to speckle.
	const n = 3
	for y := 0; y < th; y++ {
		for x := 0; x < tw; x++ {
			var b, g, r int
			for sy := 0; sy < n; sy++ {
				py := min((y*n+sy)*h/(th*n), h-1)
				for sx := 0; sx < n; sx++ {
					px := min((x*n+sx)*w/(tw*n), w-1)
					at := (py*w + px) * 4
					b, g, r = b+int(fb[at]), g+int(fb[at+1]), r+int(fb[at+2])
				}
			}
			o := (y*tw + x) * 4
			t.pix[o], t.pix[o+1], t.pix[o+2], t.pix[o+3] = byte(b/(n*n)), byte(g/(n*n)), byte(r/(n*n)), 255
		}
	}
	return t
}

// keepThumb takes a connection's picture for the home screen and saves it.
// Only saved connections have a card, so only theirs are kept.
func keepThumb(l *link, name string) {
	if l == nil || findComputer(name) < 0 {
		return
	}
	t := snapshot(l)
	if t == nil {
		return
	}
	// A screen that is all one colour (asleep, or not drawn yet) says
	// less than the picture already kept.
	plain := true
	for i := 4; i < len(t.pix); i += 4 * 7 {
		if t.pix[i] != t.pix[0] || t.pix[i+1] != t.pix[1] || t.pix[i+2] != t.pix[2] {
			plain = false
			break
		}
	}
	key := strings.ToLower(name)
	thumbMu.Lock()
	_, have := thumbs[key]
	if !plain || !have {
		thumbs[key] = t
	}
	thumbMu.Unlock()
	if plain {
		return
	}
	path := thumbPath(name)
	if path == "" {
		return
	}
	img := image.NewRGBA(image.Rect(0, 0, t.w, t.h))
	for i := 0; i+3 < len(t.pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = t.pix[i+2], t.pix[i+1], t.pix[i], 255
	}
	var buf bytes.Buffer
	if jpeg.Encode(&buf, img, &jpeg.Options{Quality: 82}) != nil {
		return
	}
	if enc := dpapi(pCryptProtectData, buf.Bytes()); enc != nil {
		os.MkdirAll(filepath.Dir(path), 0700)
		os.WriteFile(path, enc, 0600)
	}
}

// loadThumbs reads the kept pictures, in the background.
func loadThumbs() {
	var names []string
	for _, c := range computers {
		names = append(names, c.name)
	}
	go func() {
		for _, name := range names {
			path := thumbPath(name)
			if path == "" {
				return
			}
			enc, err := os.ReadFile(path)
			if err != nil || len(enc) > 4<<20 {
				continue
			}
			img, err := jpeg.Decode(bytes.NewReader(dpapi(pCryptUnprotectData, enc)))
			if err != nil {
				continue
			}
			b := img.Bounds()
			if b.Dx() < 1 || b.Dy() < 1 || b.Dx() > 2*thumbW || b.Dy() > 2*thumbH {
				continue
			}
			t := &thumb{w: b.Dx(), h: b.Dy(), pix: make([]byte, b.Dx()*b.Dy()*4)}
			for y := 0; y < t.h; y++ {
				for x := 0; x < t.w; x++ {
					r, g, bl, _ := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
					o := (y*t.w + x) * 4
					t.pix[o], t.pix[o+1], t.pix[o+2], t.pix[o+3] = byte(bl>>8), byte(g>>8), byte(r>>8), 255
				}
			}
			key := strings.ToLower(name)
			thumbMu.Lock()
			if thumbs[key] == nil { // one taken since is newer
				thumbs[key] = t
			}
			thumbMu.Unlock()
		}
		pPostMessage.Call(hMain, wmHome, 0, 0)
	}()
}

// forgetThumb removes a connection's picture, with the connection.
func forgetThumb(name string) {
	thumbMu.Lock()
	delete(thumbs, strings.ToLower(name))
	thumbMu.Unlock()
	if path := thumbPath(name); path != "" {
		os.Remove(path)
	}
}

// thumbsTick runs once a second: now and then it takes the picture of
// each connected PC afresh.
func thumbsTick() {
	if thumbTick++; thumbTick%30 != 5 {
		return
	}
	for _, tb := range tabs {
		if tb.l != nil {
			keepThumb(tb.l, tb.target.name)
		}
	}
}

// homeRefresh has the saved PCs asked whether they are there, if that was
// not done a moment ago, and keeps asking while the home screen is up.
func homeRefresh() {
	if !homeShown() {
		pKillTimer.Call(hMain, timerHome)
		return
	}
	pSetTimer.Call(hMain, timerHome, 60000, 0)
	if time.Since(homeChecked) > 20*time.Second {
		homeChecked = time.Now()
		checkServers()
	}
}

// cardState is what a card says about its PC: a word or two, and the
// colour of its dot.
func cardState(c computer) (string, uint32) {
	if len(c.password) == 0 {
		return "Password not saved", look.faint
	}
	list := savedServers.Load()
	if list != nil {
		key := savedServer{host: c.host, port: c.port}.key()
		for _, o := range *list {
			if o.key() != key {
				continue
			}
			switch o.state {
			case serverAnswered:
				if o.version != "" {
					return "Online  ·  " + o.version, look.good
				}
				return "Online", look.good
			case serverOld:
				return "Online", look.good
			case serverBadPassword:
				return "Password not accepted", look.busy
			default:
				return "Not answering", look.faint
			}
		}
	}
	if checking.Load() {
		return "Checking...", look.faint
	}
	return "", look.faint
}

// homeGrid is where the cards go in a view cw pixels wide: how many to a
// row, and where the first one starts.
func homeGrid(cw int) (cols, left, top int) {
	cols = max((cw-2*sc(homeMargin)+sc(cardGap))/sc(cardW+cardGap), 1)
	cols = min(cols, max(len(computers), 1), 5)
	used := cols*sc(cardW) + (cols-1)*sc(cardGap)
	return cols, max((cw-used)/2, sc(12)), sc(homeHeadH) - homeScroll
}

func cardRect(i, cw int) (l, t, r, b int) {
	cols, left, top := homeGrid(cw)
	l = left + (i%cols)*sc(cardW+cardGap)
	t = top + (i/cols)*sc(cardH()+cardGap)
	return l, t, l + sc(cardW), t + sc(cardH())
}

// cardAt is the card at a place in the view, or -1.
func cardAt(x, y int) int {
	var rc rect
	pGetClientRect.Call(hView, uintptr(unsafe.Pointer(&rc)))
	for i := range computers {
		if l, t, r, b := cardRect(i, int(rc.right)); x >= l && x < r && y >= t && y < b {
			return i
		}
	}
	return -1
}

// homeMouse handles the pointer over the home screen. It reports whether
// the message was dealt with.
func homeMouse(message, wParam, lParam uintptr) bool {
	if !homeShown() {
		return false
	}
	x, y := int(int16(lParam)), int(int16(lParam>>16))
	switch message {
	case wmMouseMove:
		if at := cardAt(x, y); at != homeHot {
			homeHot = at
			pInvalidateRect.Call(hView, 0, 0)
		}
	case wmLButtonDown:
		if at := cardAt(x, y); at >= 0 {
			connectSaved(at)
		}
	case wmRButtonUp:
		if at := cardAt(x, y); at >= 0 {
			var pt [2]int32
			pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
			styleMenu(computers[at].name, nil, pt[0], pt[1])
		}
	case wmMouseWheel:
		var rc rect
		pGetClientRect.Call(hView, uintptr(unsafe.Pointer(&rc)))
		cols, _, _ := homeGrid(int(rc.right))
		rows := (len(computers) + cols - 1) / cols
		most := max(sc(homeHeadH)+rows*sc(cardH()+cardGap)+sc(12)-int(rc.bottom), 0)
		homeScroll = min(max(homeScroll-int(int16(wParam>>16))*sc(60)/120, 0), most)
		homeHot = -1
		pInvalidateRect.Call(hView, 0, 0)
	}
	return true
}

// connectSaved connects to a saved connection, as picking it in the pane
// and clicking Connect does.
func connectSaved(i int) {
	if i < 0 || i >= len(computers) {
		return
	}
	name := computers[i].name
	pSendMessage.Call(hName, 0x014E, uintptr(i), 0) // CB_SETCURSEL
	computerPicked()
	setText(hName, name)
	homeHot = -1
	if getText(hPass) == "" {
		openPane()
		setStatus("Enter the password for " + name + ", then click Connect.")
		pSetFocus.Call(hPass)
		refreshConnectButton()
		return
	}
	startConnect()
	refreshConnectButton()
}

// paintHome draws the home screen into the view.
func paintHome(screen uintptr, cw, ch int) {
	if cw <= 0 || ch <= 0 {
		return
	}
	hdc, _, _ := pCreateCompatibleDC.Call(screen)
	bitmap, _, _ := pCreateCompatibleBitmap.Call(screen, uintptr(cw), uintptr(ch))
	if hdc == 0 || bitmap == 0 {
		pDeleteObject.Call(bitmap)
		pDeleteDC.Call(hdc)
		return
	}
	oldBitmap, _, _ := pSelectObject.Call(hdc, bitmap)
	old, _, _ := pSelectObject.Call(hdc, hFont)
	defer func() {
		pBitBlt.Call(screen, 0, 0, uintptr(cw), uintptr(ch), hdc, 0, 0, 0x00CC0020) // SRCCOPY
		pSelectObject.Call(hdc, old)
		pSelectObject.Call(hdc, oldBitmap)
		pDeleteObject.Call(bitmap)
		pDeleteDC.Call(hdc)
	}()
	pSetBkMode.Call(hdc, 1) // transparent
	fillRect(hdc, 0, 0, cw, ch, look.strip)

	if len(computers) == 0 {
		// Nothing saved yet: say how to begin.
		mid := ch / 2
		glyph(hdc, hFontIconLarge, iconScreen, 0, mid-sc(90), cw, mid-sc(30), look.faint)
		pSelectObject.Call(hdc, hFontTitle)
		drawText(hdc, "Add your first PC", 0, mid-sc(22), cw, mid+sc(10), look.text, dtCentre|dtSingle|dtNoPrefix)
		pSelectObject.Call(hdc, hFont)
		drawText(hdc, "Enter its name or IP address and its password on the left, then click Connect.",
			sc(24), mid+sc(16), cw-sc(24), mid+sc(60), look.muted, dtCentre|dtNoPrefix|0x10) // word-wrapped
		return
	}

	for i, c := range computers {
		l, t, r, b := cardRect(i, cw)
		if b < 0 || t > ch {
			continue
		}
		hot := i == homeHot
		edge := look.line
		if hot {
			edge = look.accent
		}
		roundRect(hdc, l, t, r, b, sc(8), look.surface, edge)
		// The picture, or a stand-in until there is one.
		pl, pt, pr, pb := l+sc(8), t+sc(8), r-sc(8), t+sc(8)+sc(cardPictureH)-sc(8)
		fillRect(hdc, pl, pt, pr, pb, look.strip)
		thumbMu.Lock()
		th := thumbs[strings.ToLower(c.name)]
		thumbMu.Unlock()
		if th != nil {
			// As large as fits, keeping its shape.
			dw, dh := pr-pl, (pr-pl)*th.h/th.w
			if dh > pb-pt {
				dw, dh = (pb-pt)*th.w/th.h, pb-pt
			}
			bi := bitmapInfoHeader{Size: 40, Width: int32(th.w), Height: -int32(th.h), Planes: 1, BitCount: 32}
			pSetStretchBltMode.Call(hdc, 4) // HALFTONE
			pSetBrushOrgEx.Call(hdc, 0, 0, 0)
			pStretchDIBits.Call(hdc, uintptr(pl+(pr-pl-dw)/2), uintptr(pt+(pb-pt-dh)/2), uintptr(dw), uintptr(dh),
				0, 0, uintptr(th.w), uintptr(th.h),
				uintptr(unsafe.Pointer(&th.pix[0])), uintptr(unsafe.Pointer(&bi)), 0, 0x00CC0020)
		} else {
			glyph(hdc, hFontIconLarge, iconScreen, pl, pt, pr, pb, look.faint)
		}
		// Its name, where it is, and how it is; with its colour and icon,
		// if it has been given them.
		ty := t + sc(cardPictureH) + sc(6)
		colourIndex, iconIndex := styleOf(c.name, nil)
		tint, tinted := shade(colourIndex)
		if tinted {
			fillRect(hdc, pl, pb+sc(3), pr, pb+sc(6), tint)
		}
		nameL := l + sc(12)
		if g := tabIcons[iconIndex].glyph; g != "" {
			iconInk := look.text
			if tinted {
				iconInk = tint
			}
			glyph(hdc, hFontIcon, g, nameL-sc(2), ty, nameL+sc(18), ty+sc(22), iconInk)
			nameL += sc(24)
		}
		pSelectObject.Call(hdc, hFontBold)
		drawText(hdc, c.name, nameL, ty, r-sc(12), ty+sc(22), look.text, dtSingle|dtVCentre|dtNoPrefix|dtEllipsis)
		pSelectObject.Call(hdc, hFont)
		state, dot := cardState(c)
		where := c.host
		if strings.EqualFold(c.host, c.name) {
			where = ""
		}
		if state == "" {
			state, where = where, ""
		}
		if state != "" {
			disc(hdc, l+sc(17), ty+sc(34), sc(4), dot)
			drawText(hdc, state, l+sc(28), ty+sc(24), r-sc(12), ty+sc(44), look.muted, dtSingle|dtVCentre|dtNoPrefix|dtEllipsis)
		}
		// Whether it can be reached through the internet relay, on a
		// line of its own below that (only when this client has a relay
		// code: without one, no PC can).
		if relayAddress != "" {
			words, ink := "Relay not set up", look.muted
			if relayReady(c) {
				words, ink = "Relay ready", look.good
			}
			glyph(hdc, hFontIconSmall, iconGlobe, l+sc(8), ty+sc(44), l+sc(26), ty+sc(64), ink)
			drawText(hdc, words, l+sc(28), ty+sc(44), r-sc(12), ty+sc(64), ink, dtSingle|dtVCentre|dtNoPrefix|dtEllipsis)
		}
		if where != "" && hot {
			// On the card pointed at, the address shows in the corner of
			// its picture.
			tw := min(sc(8)*len(where)+sc(16), pr-pl-sc(8))
			roundRect(hdc, pl+sc(6), pb-sc(26), pl+sc(6)+tw, pb-sc(6), sc(4), look.surface, look.surface)
			drawText(hdc, where, pl+sc(12), pb-sc(26), pl+tw, pb-sc(6), look.text, dtSingle|dtVCentre|dtNoPrefix|dtEllipsis)
		}
	}
	// The heading stays put above the cards as they scroll.
	fillRect(hdc, 0, 0, cw, sc(homeHeadH)-sc(8), look.strip)
	_, left, _ := homeGrid(cw)
	pSelectObject.Call(hdc, hFontTitle)
	drawText(hdc, "Your PCs", left, sc(18), cw-sc(12), sc(homeHeadH)-sc(10), look.text, dtSingle|dtVCentre|dtNoPrefix)
	pSelectObject.Call(hdc, hFont)
}
