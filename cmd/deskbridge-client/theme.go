//go:build windows

package main

// How the client looks.
//
// The colours follow Windows: its light or dark setting for apps, and its
// accent colour. (With a high-contrast theme on, they are that theme's.)
// They are read at the start and again whenever Windows says a setting
// changed, so switching Windows to dark restyles the client as it runs.
//
// The pane's buttons and switches are drawn here rather than by Windows,
// so that they can follow those colours: an "owner-drawn" button is one
// Windows asks its window to paint. The boxes and lists are Windows' own,
// told to use its dark versions when the theme is dark.

import (
	"syscall"
	"unsafe"
)

var (
	dwmapi   = syscall.NewLazyDLL("dwmapi.dll")
	uxtheme  = syscall.NewLazyDLL("uxtheme.dll")
	advapi32 = syscall.NewLazyDLL("advapi32.dll")
	ntdll    = syscall.NewLazyDLL("ntdll.dll")

	pDwmSetWindowAttribute = dwmapi.NewProc("DwmSetWindowAttribute")
	pSetWindowTheme        = uxtheme.NewProc("SetWindowTheme")
	pRegGetValue           = advapi32.NewProc("RegGetValueW")
	pRtlGetNtVersion       = ntdll.NewProc("RtlGetNtVersionNumbers")
	pGetProcAddress        = kernel32.NewProc("GetProcAddress")
	pLoadLibrary           = kernel32.NewProc("LoadLibraryW")

	pCreateSolidBrush       = gdi32.NewProc("CreateSolidBrush")
	pCreatePen              = gdi32.NewProc("CreatePen")
	pDeleteObject           = gdi32.NewProc("DeleteObject")
	pRoundRect              = gdi32.NewProc("RoundRect")
	pEllipse                = gdi32.NewProc("Ellipse")
	pSetBkColor             = gdi32.NewProc("SetBkColor")
	pCreateCompatibleDC     = gdi32.NewProc("CreateCompatibleDC")
	pCreateCompatibleBitmap = gdi32.NewProc("CreateCompatibleBitmap")
	pBitBlt                 = gdi32.NewProc("BitBlt")
	pDeleteDC               = gdi32.NewProc("DeleteDC")

	pSetWindowSubclass = comctl32.NewProc("SetWindowSubclass")
	pDefSubclassProc   = comctl32.NewProc("DefSubclassProc")
	pTrackMouseEvent   = user32.NewProc("TrackMouseEvent")
	pRedrawWindow      = user32.NewProc("RedrawWindow")
	pSystemParameters  = user32.NewProc("SystemParametersInfoW")
	pGetComboBoxInfo   = user32.NewProc("GetComboBoxInfo")
	pIsWindowEnabled   = user32.NewProc("IsWindowEnabled")
)

const (
	wmDrawItem       = 0x002B
	wmSettingChange  = 0x001A
	wmSysColorChange = 0x0015
	wmThemeChanged   = 0x031A
	wmDwmColorChange = 0x0320
	wmCtlColorEdit   = 0x0133
	wmCtlColorList   = 0x0134
	wmCtlColorStatic = 0x0138
	wmMouseLeave     = 0x02A3
	wmGetDefID       = 0x0400 // DM_GETDEFID

	bsOwnerDraw = 0xB
)

// palette is the set of colours everything is drawn with, each as Windows
// wants them (0x00BBGGRR).
type palette struct {
	dark     bool
	contrast bool // a high-contrast theme is on

	pane    uint32 // behind the pane
	surface uint32 // boxes, and the tab in front
	strip   uint32 // behind the tabs
	text    uint32
	muted   uint32 // labels and other quiet text
	faint   uint32 // switched-off things
	line    uint32 // hairlines and outlines
	button  uint32
	hover   uint32
	press   uint32

	accent      uint32
	accentHover uint32
	onAccent    uint32 // text on the accent colour

	good, busy uint32 // a tab's dot: connected, and trying
}

func rgb(r, g, b uint32) uint32 { return r | g<<8 | b<<16 }

// mix blends a towards b; t is how far, out of 100.
func mix(a, b uint32, t uint32) uint32 {
	ch := func(shift uint) uint32 {
		x, y := a>>shift&0xFF, b>>shift&0xFF
		return (x*(100-t) + y*t) / 100
	}
	return ch(0) | ch(8)<<8 | ch(16)<<16
}

// brightness is roughly how light a colour looks, 0 to 255.
func brightness(c uint32) uint32 {
	return (299*(c&0xFF) + 587*(c>>8&0xFF) + 114*(c>>16&0xFF)) / 1000
}

func regDword(key, name string) (uint32, bool) {
	const hkcu, onlyDword = 0x80000001, 0x10
	var v, size uint32 = 0, 4
	r, _, _ := pRegGetValue.Call(hkcu, uintptr(unsafe.Pointer(u16ptr(key))), uintptr(unsafe.Pointer(u16ptr(name))),
		onlyDword, 0, uintptr(unsafe.Pointer(&v)), uintptr(unsafe.Pointer(&size)))
	return v, r == 0
}

func sysColor(i uintptr) uint32 { v, _, _ := pGetSysColor.Call(i); return uint32(v) }

func readPalette() palette {
	// A high-contrast theme's colours are the person's own choice, made so
	// that they can see the screen: use exactly those.
	hc := struct {
		size   uint32
		flags  uint32
		scheme *uint16
	}{}
	hc.size = uint32(unsafe.Sizeof(hc))
	if r, _, _ := pSystemParameters.Call(0x42, uintptr(hc.size), uintptr(unsafe.Pointer(&hc)), 0); r != 0 && hc.flags&1 != 0 {
		window, ink, pick, onPick, grey := sysColor(5), sysColor(8), sysColor(13), sysColor(14), sysColor(17)
		return palette{dark: brightness(window) < 128, contrast: true,
			pane: window, surface: window, strip: window, text: ink, muted: ink, faint: grey, line: ink,
			button: window, hover: window, press: window, accent: pick, accentHover: pick, onAccent: onPick,
			good: ink, busy: grey}
	}

	var p palette
	if v, ok := regDword(`Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`, "AppsUseLightTheme"); ok && v == 0 {
		p.dark = true
	}
	accent := rgb(0, 120, 212)
	if v, ok := regDword(`Software\Microsoft\Windows\DWM`, "AccentColor"); ok {
		accent = v & 0xFFFFFF
	}
	white, black := rgb(255, 255, 255), rgb(0, 0, 0)
	if p.dark {
		p.pane, p.surface, p.strip = rgb(32, 32, 32), rgb(45, 45, 45), rgb(22, 22, 22)
		p.text, p.muted, p.faint = rgb(255, 255, 255), rgb(176, 176, 176), rgb(112, 112, 112)
		p.line, p.button, p.hover, p.press = rgb(64, 64, 64), rgb(45, 45, 45), rgb(58, 58, 58), rgb(38, 38, 38)
		p.good, p.busy = rgb(76, 194, 108), rgb(240, 180, 70)
		// A deep accent colour is hard to see on a dark pane; Windows
		// itself uses a lighter shade of it there.
		if brightness(accent) < 140 {
			accent = mix(accent, white, 40)
		}
	} else {
		p.pane, p.surface, p.strip = rgb(243, 243, 243), rgb(255, 255, 255), rgb(226, 226, 226)
		p.text, p.muted, p.faint = rgb(27, 27, 27), rgb(96, 96, 96), rgb(160, 160, 160)
		p.line, p.button, p.hover, p.press = rgb(208, 208, 208), rgb(251, 251, 251), rgb(234, 234, 234), rgb(222, 222, 222)
		p.good, p.busy = rgb(22, 140, 60), rgb(200, 130, 10)
		if brightness(accent) > 170 {
			accent = mix(accent, black, 30)
		}
	}
	p.accent = accent
	p.onAccent = white
	p.accentHover = mix(accent, white, 14)
	if brightness(accent) > 150 {
		p.onAccent = black
		p.accentHover = mix(accent, black, 12)
	}
	return p
}

var (
	// Touched only on the UI thread.
	look    palette
	brushes = map[uint32]uintptr{}

	hFontBold, hFontTitle                     uintptr
	hFontIcon, hFontIconSmall, hFontIconLarge uintptr
)

// brush gives a solid brush of a colour, made once and kept.
func brush(c uint32) uintptr {
	if b, ok := brushes[c]; ok {
		return b
	}
	b, _, _ := pCreateSolidBrush.Call(uintptr(c))
	brushes[c] = b
	return b
}

func fillRect(hdc uintptr, l, t, r, b int, c uint32) {
	area := rect{int32(l), int32(t), int32(r), int32(b)}
	pFillRect.Call(hdc, uintptr(unsafe.Pointer(&area)), brush(c))
}

// roundRect draws a box with rounded corners, filled, with an outline one
// pixel wide. radius is the corners', in pixels.
func roundRect(hdc uintptr, l, t, r, b, radius int, fill, outline uint32) {
	pen, _, _ := pCreatePen.Call(0, 1, uintptr(outline))
	oldPen, _, _ := pSelectObject.Call(hdc, pen)
	oldBrush, _, _ := pSelectObject.Call(hdc, brush(fill))
	pRoundRect.Call(hdc, uintptr(l), uintptr(t), uintptr(r), uintptr(b), uintptr(2*radius), uintptr(2*radius))
	pSelectObject.Call(hdc, oldBrush)
	pSelectObject.Call(hdc, oldPen)
	pDeleteObject.Call(pen)
}

// disc draws a filled circle.
func disc(hdc uintptr, cx, cy, radius int, c uint32) {
	pen, _, _ := pCreatePen.Call(0, 1, uintptr(c))
	oldPen, _, _ := pSelectObject.Call(hdc, pen)
	oldBrush, _, _ := pSelectObject.Call(hdc, brush(c))
	pEllipse.Call(hdc, uintptr(cx-radius), uintptr(cy-radius), uintptr(cx+radius+1), uintptr(cy+radius+1))
	pSelectObject.Call(hdc, oldBrush)
	pSelectObject.Call(hdc, oldPen)
	pDeleteObject.Call(pen)
}

const (
	dtCentre, dtVCentre, dtSingle, dtNoPrefix, dtEllipsis = 0x1, 0x4, 0x20, 0x800, 0x8000
)

func drawText(hdc uintptr, s string, l, t, r, b int, c uint32, flags uintptr) {
	area := rect{int32(l), int32(t), int32(r), int32(b)}
	pSetTextColor.Call(hdc, uintptr(c))
	pDrawText.Call(hdc, uintptr(unsafe.Pointer(u16ptr(s))), ^uintptr(0), uintptr(unsafe.Pointer(&area)), flags)
}

// glyph draws one of Windows' own icons, which come as a font, centred in
// a box.
func glyph(hdc uintptr, font uintptr, icon string, l, t, r, b int, c uint32) {
	old, _, _ := pSelectObject.Call(hdc, font)
	drawText(hdc, icon, l, t, r, b, c, dtCentre|dtVCentre|dtSingle|dtNoPrefix)
	pSelectObject.Call(hdc, old)
}

// Icons from "Segoe MDL2 Assets", which Windows 10 and 11 both have.
const (
	iconChevronLeft  = ""
	iconChevronRight = ""
	iconChevronDown  = ""
	iconClose        = ""
	iconSendGlyph    = ""
	iconPinGlyph     = "\uE718"
	iconPinnedGlyph  = "\uE840"
	iconScreen       = "\uE7F4"
	iconGlobe        = "\uE774"
	iconHome         = "\uE80F"
	iconSpeaker      = "\uE767"
	iconSpeakerOff   = "\uE74F"
	iconFullScreen   = ""
	iconBackToWindow = ""
)

func makeFonts() {
	font := func(points, weight int, face string) uintptr {
		h := -int32(points * dpi / 72)
		f, _, _ := pCreateFont.Call(uintptr(h), 0, 0, 0, uintptr(weight), 0, 0, 0, 1, 0, 0, 5, 0, uintptr(unsafe.Pointer(u16ptr(face))))
		return f
	}
	hFontBold = font(10, 600, "Segoe UI")
	hFontIcon = font(10, 400, "Segoe MDL2 Assets")
	hFontIconSmall = font(7, 400, "Segoe MDL2 Assets")
	hFontIconLarge = font(30, 400, "Segoe MDL2 Assets")
	hFontTitle = font(16, 600, "Segoe UI")
}

// ---------- the dark versions of Windows' own parts ----------

func windowsBuild() uint32 {
	var major, minor, build uint32
	pRtlGetNtVersion.Call(uintptr(unsafe.Pointer(&major)), uintptr(unsafe.Pointer(&minor)), uintptr(unsafe.Pointer(&build)))
	return build & 0x0FFFFFFF
}

// uxOrdinal finds one of the functions uxtheme.dll has only by number.
// Windows gives them no names, but its own programs and many others use
// them, and they are how a program's menus come to follow the dark theme.
func uxOrdinal(n uintptr) uintptr {
	h, _, _ := pLoadLibrary.Call(uintptr(unsafe.Pointer(u16ptr("uxtheme.dll"))))
	if h == 0 {
		return 0
	}
	p, _, _ := pGetProcAddress.Call(h, n)
	return p
}

var allowDarkForWindow uintptr

// allowDarkMenus lets pop-up menus, and the boxes' dark styles, follow
// Windows' theme. Only on the versions of Windows known to have it.
func allowDarkMenus() {
	if windowsBuild() < 17763 { // Windows 10, version 1809
		return
	}
	if p := uxOrdinal(135); p != 0 { // "follow the system": dark when it is
		syscall.SyscallN(p, 1)
	}
	allowDarkForWindow = uxOrdinal(133)
	if p := uxOrdinal(136); p != 0 { // menus pick the change up
		syscall.SyscallN(p)
	}
}

// themed are Windows' own controls in the pane: boxes and lists.
var themed []uintptr

// applyLook puts the palette's colours on everything Windows draws for
// us: the title bar, and the boxes and lists.
func applyLook() {
	on := int32(0)
	if look.dark && !look.contrast {
		on = 1
	}
	// The title bar. The setting's number changed between versions of
	// Windows 10; the one that does not apply is ignored.
	pDwmSetWindowAttribute.Call(hMain, 20, uintptr(unsafe.Pointer(&on)), 4)
	pDwmSetWindowAttribute.Call(hMain, 19, uintptr(unsafe.Pointer(&on)), 4)

	set := func(h uintptr, name string) {
		if h == 0 {
			return
		}
		if allowDarkForWindow != 0 {
			syscall.SyscallN(allowDarkForWindow, h, uintptr(on))
		}
		if on == 0 {
			pSetWindowTheme.Call(h, 0, 0) // back to the usual look
			return
		}
		pSetWindowTheme.Call(h, uintptr(unsafe.Pointer(u16ptr(name))), 0)
	}
	for _, h := range themed {
		set(h, "DarkMode_CFD")
		// A list's drop-down part is a window of its own.
		info := struct {
			size              uint32
			item, button      rect
			state             uint32
			combo, edit, list uintptr
		}{}
		info.size = uint32(unsafe.Sizeof(info))
		if r, _, _ := pGetComboBoxInfo.Call(h, uintptr(unsafe.Pointer(&info))); r != 0 {
			set(info.list, "DarkMode_Explorer")
		}
	}
	set(hTip, "DarkMode_Explorer")
}

// lookChanged runs when Windows says a setting changed: if it was the
// theme or the accent colour, everything is redrawn in the new colours.
func lookChanged() {
	p := readPalette()
	if p == look {
		return
	}
	look = p
	for c, b := range brushes {
		pDeleteObject.Call(b)
		delete(brushes, c)
	}
	applyLook()
	const invalidate, erase, allChildren, frame = 0x1, 0x4, 0x80, 0x400
	pRedrawWindow.Call(hMain, 0, 0, invalidate|erase|allChildren|frame)
}

// ---------- the pane's text ----------

const (
	inkText  = iota + 1 // headings and the status
	inkMuted            // labels
)

// statics is the pane's text and what colour each piece is.
var statics = map[uintptr]int{}

// rules are the hairlines between the pane's sections: how far down the
// pane each is, at 96 dpi.
var rules []int

// colourControl answers Windows asking what colours to draw one of the
// pane's own controls in. ok is false for one that is not ours to say.
func colourControl(message, hdc, h uintptr) (r uintptr, ok bool) {
	switch message {
	case wmCtlColorStatic:
		ink, ours := statics[h]
		if !ours {
			return 0, false
		}
		c := look.muted
		if ink == inkText {
			c = look.text
		}
		pSetTextColor.Call(hdc, uintptr(c))
		pSetBkColor.Call(hdc, uintptr(look.pane))
		return brush(look.pane), true
	case wmCtlColorEdit, wmCtlColorList:
		pSetTextColor.Call(hdc, uintptr(look.text))
		pSetBkColor.Call(hdc, uintptr(look.surface))
		return brush(look.surface), true
	}
	return 0, false
}

// erasePane paints what is behind the pane's controls.
func erasePane(hdc uintptr) {
	var rc rect
	pGetClientRect.Call(hMain, uintptr(unsafe.Pointer(&rc)))
	fillRect(hdc, 0, 0, int(rc.right), int(rc.bottom), look.pane)
	if collapsed || fullscreen {
		return
	}
	for _, y := range rules {
		fillRect(hdc, sc(paneMargin), sc(y), sc(paneWidth-paneMargin), sc(y)+1, look.line)
	}
}

// ---------- buttons and switches ----------

const (
	btnPlain  = iota + 1
	btnAccent // the one that matters: Connect, Update
	btnMenu   // opens a menu: drawn with a small arrow
	btnSwitch // on or off
	btnStrip  // the strip that folds the pane away
)

// button is one of the controls drawn here.
type button struct {
	kind int
	id   int
	on   bool // a switch's setting
}

var (
	// Touched only on the UI thread.
	buttons   = map[uintptr]*button{}
	hotButton uintptr // the one the pointer is over
	subclass  = syscall.NewCallback(buttonProc)
)

// adopt takes over the drawing of a button made with the bsOwnerDraw
// style.
func adopt(h uintptr, kind, id int) {
	buttons[h] = &button{kind: kind, id: id}
	pSetWindowSubclass.Call(h, subclass, 1, 0)
}

// buttonProc sees a button's messages before the button does. It is what
// makes them light up under the pointer, and keeps the keyboard working
// as it did with Windows' own buttons.
func buttonProc(h, message, wParam, lParam, _, _ uintptr) uintptr {
	b := buttons[h]
	switch message {
	case wmMouseMove:
		if hotButton != h {
			old := hotButton
			hotButton = h
			if old != 0 {
				pInvalidateRect.Call(old, 0, 0)
			}
			pInvalidateRect.Call(h, 0, 0)
			track := struct {
				size  uint32
				flags uint32
				hwnd  uintptr
				hover uint32
			}{flags: 2 /* TME_LEAVE */, hwnd: h}
			track.size = uint32(unsafe.Sizeof(track))
			pTrackMouseEvent.Call(uintptr(unsafe.Pointer(&track)))
		}
	case wmMouseLeave:
		if hotButton == h {
			hotButton = 0
			pInvalidateRect.Call(h, 0, 0)
		}
	case wmEraseBkgnd:
		return 1 // all of it is painted when it is drawn
	case 0x0203: // a second click soon after the first is a click all the same
		message = wmLButtonDown
	case 0x0087: // WM_GETDLGCODE: Enter on a button presses that button
		if m := (*msg)(unsafe.Pointer(lParam)); lParam != 0 && m.message == 0x0100 && m.wParam == 0x0D {
			r, _, _ := pDefSubclassProc.Call(h, message, wParam, lParam)
			return r | 0x4 // DLGC_WANTMESSAGE
		}
	case 0x0100: // WM_KEYDOWN
		if wParam == 0x0D && b != nil {
			pPostMessage.Call(hMain, wmCommand, uintptr(b.id), h)
			return 0
		}
	}
	r, _, _ := pDefSubclassProc.Call(h, message, wParam, lParam)
	return r
}

// buttonClicked runs first for every click the pane hears of: a switch
// changes over before anything asks how it is set.
func buttonClicked(h uintptr) {
	if b := buttons[h]; b != nil && b.kind == btnSwitch {
		b.on = !b.on
		pInvalidateRect.Call(h, 0, 0)
	}
}

// drawItem is Windows asking for a button to be painted.
type drawItem struct {
	ctlType, ctlID, itemID, itemAction, itemState uint32
	hwnd                                          uintptr
	hdc                                           uintptr
	rc                                            rect
	data                                          uintptr
}

func drawButton(d *drawItem) bool {
	b := buttons[d.hwnd]
	if b == nil {
		return false
	}
	const selected, disabled, focus, noFocusRect = 0x1, 0x4, 0x10, 0x200
	hdc := d.hdc
	l, t, r, bt := int(d.rc.left), int(d.rc.top), int(d.rc.right), int(d.rc.bottom)
	down := d.itemState&selected != 0
	off := d.itemState&disabled != 0
	focused := d.itemState&focus != 0 && d.itemState&noFocusRect == 0
	hot := hotButton == d.hwnd && !off

	var buf [256]uint16
	pGetWindowText.Call(d.hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	label := syscall.UTF16ToString(buf[:])

	old, _, _ := pSelectObject.Call(hdc, hFont)
	defer pSelectObject.Call(hdc, old)
	pSetBkMode.Call(hdc, 1) // transparent

	switch b.kind {
	case btnStrip:
		bg := look.pane
		if hot {
			bg = look.hover
		}
		fillRect(hdc, l, t, r, bt, bg)
		fillRect(hdc, l, t, l+1, bt, look.line)
		icon := iconChevronLeft
		if label == ">" {
			icon = iconChevronRight
		}
		ink := look.muted
		if hot {
			ink = look.text
		}
		glyph(hdc, hFontIconSmall, icon, l, t, r, bt, ink)

	case btnSwitch:
		fillRect(hdc, l, t, r, bt, look.pane)
		ink := look.text
		if off {
			ink = look.faint
		}
		// The switch is at the right-hand end, its label to the left.
		w, h := sc(36), sc(18)
		sl, st := r-w-sc(1), t+(bt-t-h)/2
		drawText(hdc, label, l, t, sl-sc(8), bt, ink, dtVCentre|dtSingle|dtNoPrefix|dtEllipsis)
		knob := h/2 - sc(4)
		if focused {
			roundRectOutline(hdc, sl-sc(3), st-sc(3), sl+w+sc(3), st+h+sc(3), h/2+sc(3), look.text)
		}
		switch {
		case b.on:
			fill := look.accent
			if hot {
				fill = look.accentHover
			}
			if off {
				fill = look.faint
			}
			roundRect(hdc, sl, st, sl+w, st+h, h/2, fill, fill)
			disc(hdc, sl+w-h/2-1, st+h/2, knob, look.onAccent)
		default:
			fill, edge := look.pane, look.muted
			if hot {
				fill = look.hover
			}
			if off {
				edge = look.faint
			}
			roundRect(hdc, sl, st, sl+w, st+h, h/2, fill, edge)
			disc(hdc, sl+h/2, st+h/2, knob, edge)
		}

	default: // the push buttons
		fill, edge, ink := look.button, look.line, look.text
		switch {
		case b.kind == btnAccent && off:
			fill, edge, ink = look.hover, look.hover, look.faint
		case b.kind == btnAccent:
			fill, ink = look.accent, look.onAccent
			if hot || down {
				fill = look.accentHover
			}
			edge = fill
		case off:
			ink = look.faint
		case down:
			fill = look.press
		case hot:
			fill = look.hover
		}
		fillRect(hdc, l, t, r, bt, look.pane) // behind the rounded corners
		roundRect(hdc, l, t, r, bt, sc(5), fill, edge)
		if focused {
			ring := look.text
			if b.kind == btnAccent {
				ring = look.onAccent
			}
			roundRectOutline(hdc, l+sc(2), t+sc(2), r-sc(2), bt-sc(2), sc(3), ring)
		}
		if b.kind == btnAccent {
			pSelectObject.Call(hdc, hFontBold)
		}
		if b.kind == btnMenu {
			// The label, then a small arrow after it.
			drawText(hdc, label, l, t, r-sc(14), bt, ink, dtCentre|dtVCentre|dtSingle|dtNoPrefix)
			glyph(hdc, hFontIconSmall, iconChevronDown, r-sc(24), t+sc(1), r-sc(6), bt, ink)
		} else {
			drawText(hdc, label, l+sc(6), t, r-sc(6), bt, ink, dtCentre|dtVCentre|dtSingle|dtNoPrefix|dtEllipsis)
		}
	}
	return true
}

// roundRectOutline draws only the outline of a rounded box.
func roundRectOutline(hdc uintptr, l, t, r, b, radius int, c uint32) {
	pen, _, _ := pCreatePen.Call(0, 1, uintptr(c))
	hollow, _, _ := pGetStockObject.Call(5) // NULL_BRUSH
	oldPen, _, _ := pSelectObject.Call(hdc, pen)
	oldBrush, _, _ := pSelectObject.Call(hdc, hollow)
	pRoundRect.Call(hdc, uintptr(l), uintptr(t), uintptr(r), uintptr(b), uintptr(2*radius), uintptr(2*radius))
	pSelectObject.Call(hdc, oldBrush)
	pSelectObject.Call(hdc, oldPen)
	pDeleteObject.Call(pen)
}

var pGetStockObject = gdi32.NewProc("GetStockObject")

// ---------- tooltips ----------

var (
	hTip    uintptr
	tipText = map[string]*uint16{} // kept, because the tooltips hold on to them
	tipsNow [5 + tabTips]struct {
		area rect
		text string
	}
)

// tabTips is how many tabs can have a tooltip over their badge (the
// first so many along the strip).
const tabTips = 24

// toolInfo describes one area a tooltip belongs to.
type toolInfo struct {
	size     uint32
	flags    uint32
	hwnd     uintptr
	id       uintptr
	rc       rect
	inst     uintptr
	text     *uint16
	lParam   uintptr
	reserved uintptr
}

func makeTips() {
	const topmost, popup, alwaysTip, noPrefix = 0x8, 0x80000000, 0x1, 0x2
	hTip, _, _ = pCreateWindowEx.Call(topmost, uintptr(unsafe.Pointer(u16ptr("tooltips_class32"))), 0,
		popup|alwaysTip|noPrefix, 0, 0, 0, 0, hMain, 0, inst, 0)
	// A widest width, which is also what lets a tooltip run to several
	// lines (the list of who is connected does).
	pSendMessage.Call(hTip, 0x0418, 0, uintptr(sc(420))) // TTM_SETMAXTIPWIDTH
}

// placeTips keeps the tooltips of the strip's icons over the icons, and
// saying the right thing.
func placeTips() {
	if hTip == 0 || hTabs == 0 {
		return
	}
	const addTool, newRect, updateText, subclassed = 0x0432, 0x0434, 0x0439, 0x10
	g := stripGeometry()
	var rc rect
	pGetClientRect.Call(hTabs, uintptr(unsafe.Pointer(&rc)))
	span := func(from, to int) rect { return rect{int32(from), 0, int32(to), rc.bottom} }
	full, pin := "Full screen (Ctrl+Alt+Enter)", "Keep this toolbar on show"
	if fullscreen {
		full = "Exit full screen (Ctrl+Alt+Enter)"
	}
	if barPinned {
		pin = "Let this toolbar hide again"
	}
	sound := "Sound from the remote PC is on. Click to turn it off"
	if !checked(hAudio) {
		sound = "Sound from the remote PC is off. Click to turn it on"
	}
	want := [5 + tabTips]struct {
		area rect
		text string
	}{
		{span(g.barsX, g.soundX), "Connection quality"},
		{span(g.soundX, g.sendX), sound},
		{span(g.sendX, g.fullX), "Send to remote PC"},
		{span(g.fullX, g.pinX), full},
		{span(g.pinX, g.width), pin}, // no width at all unless in full screen
	}
	// Over each tab's badge: who is connected to that PC. A tab with no
	// badge keeps its tooltip, with no area to show it over.
	for i := 0; i < tabTips; i++ {
		want[5+i].text = "-"
		if from, to, ok := badgeSpan(i, g); ok {
			want[5+i].area, want[5+i].text = span(from, to), badgeTip(tabs[i])
		}
	}
	for i, t := range want {
		was := tipsNow[i]
		if t == was {
			continue
		}
		text := tipText[t.text]
		if text == nil {
			text = u16ptr(t.text)
			tipText[t.text] = text
		}
		ti := toolInfo{flags: subclassed, hwnd: hTabs, id: uintptr(i + 1), rc: t.area, text: text}
		ti.size = uint32(unsafe.Sizeof(ti))
		switch {
		case was.text == "":
			pSendMessage.Call(hTip, addTool, 0, uintptr(unsafe.Pointer(&ti)))
		default:
			if t.area != was.area {
				pSendMessage.Call(hTip, newRect, 0, uintptr(unsafe.Pointer(&ti)))
			}
			if t.text != was.text {
				pSendMessage.Call(hTip, updateText, 0, uintptr(unsafe.Pointer(&ti)))
			}
		}
		tipsNow[i] = t
	}
}
