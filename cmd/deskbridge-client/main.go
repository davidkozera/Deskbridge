//go:build windows

// deskbridge-client shows and controls the desktop shared by
// deskbridge-server. One window: a collapsible settings pane on the left and
// the remote screen on the right.
package main

import (
	"deskbridge/internal/ahead"
	"deskbridge/internal/wic"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"deskbridge/internal/direct"
	"deskbridge/internal/mf"
	"deskbridge/internal/motion"
	"deskbridge/internal/proto"
	"deskbridge/internal/recorder"
	"deskbridge/internal/relay"
	"deskbridge/internal/resume"
	"deskbridge/internal/tilecache"
	"deskbridge/internal/update"
	"deskbridge/internal/wake"
	"deskbridge/internal/winclip"
)

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	gdi32    = syscall.NewLazyDLL("gdi32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	winmm    = syscall.NewLazyDLL("winmm.dll")
	comctl32 = syscall.NewLazyDLL("comctl32.dll")
	crypt32  = syscall.NewLazyDLL("crypt32.dll")

	pSetDpiCtx           = user32.NewProc("SetProcessDpiAwarenessContext")
	pGetDpiForWindow     = user32.NewProc("GetDpiForWindow")
	pRegisterClassEx     = user32.NewProc("RegisterClassExW")
	pCreateWindowEx      = user32.NewProc("CreateWindowExW")
	pDefWindowProc       = user32.NewProc("DefWindowProcW")
	pShowWindow          = user32.NewProc("ShowWindow")
	pMoveWindow          = user32.NewProc("MoveWindow")
	pEnableWindow        = user32.NewProc("EnableWindow")
	pIsWindowVisible     = user32.NewProc("IsWindowVisible")
	pGetMessage          = user32.NewProc("GetMessageW")
	pIsDialogMessage     = user32.NewProc("IsDialogMessageW")
	pTranslateMessage    = user32.NewProc("TranslateMessage")
	pDispatchMessage     = user32.NewProc("DispatchMessageW")
	pPostMessage         = user32.NewProc("PostMessageW")
	pSendMessage         = user32.NewProc("SendMessageW")
	pPostQuitMessage     = user32.NewProc("PostQuitMessage")
	pBeginPaint          = user32.NewProc("BeginPaint")
	pEndPaint            = user32.NewProc("EndPaint")
	pInvalidateRect      = user32.NewProc("InvalidateRect")
	pGetClientRect       = user32.NewProc("GetClientRect")
	pGetWindowRect       = user32.NewProc("GetWindowRect")
	pLoadCursor          = user32.NewProc("LoadCursorW")
	pLoadIcon            = user32.NewProc("LoadIconW")
	pSetCursor           = user32.NewProc("SetCursor")
	pGetCursorPos        = user32.NewProc("GetCursorPos")
	pSetCapture          = user32.NewProc("SetCapture")
	pReleaseCapture      = user32.NewProc("ReleaseCapture")
	pSetFocus            = user32.NewProc("SetFocus")
	pGetFocus            = user32.NewProc("GetFocus")
	pSetWindowsHookEx    = user32.NewProc("SetWindowsHookExW")
	pCallNextHookEx      = user32.NewProc("CallNextHookEx")
	pGetForegroundWindow = user32.NewProc("GetForegroundWindow")
	pGetAsyncKeyState    = user32.NewProc("GetAsyncKeyState")
	pSetWindowText       = user32.NewProc("SetWindowTextW")
	pGetWindowText       = user32.NewProc("GetWindowTextW")
	pGetWindowLongPtr    = user32.NewProc("GetWindowLongPtrW")
	pSetWindowLongPtr    = user32.NewProc("SetWindowLongPtrW")
	pSetWindowPos        = user32.NewProc("SetWindowPos")
	pMonitorFromWindow   = user32.NewProc("MonitorFromWindow")
	pGetMonitorInfo      = user32.NewProc("GetMonitorInfoW")
	pScreenToClient      = user32.NewProc("ScreenToClient")
	pDrawText            = user32.NewProc("DrawTextW")

	pStretchDIBits     = gdi32.NewProc("StretchDIBits")
	pSetStretchBltMode = gdi32.NewProc("SetStretchBltMode")
	pSetBrushOrgEx     = gdi32.NewProc("SetBrushOrgEx")
	pPatBlt            = gdi32.NewProc("PatBlt")
	pCreateFont        = gdi32.NewProc("CreateFontW")
	pSelectObject      = gdi32.NewProc("SelectObject")
	pSetTextColor      = gdi32.NewProc("SetTextColor")
	pSetBkMode         = gdi32.NewProc("SetBkMode")

	pGetModuleHandle = kernel32.NewProc("GetModuleHandleW")
	pCreateActCtx    = kernel32.NewProc("CreateActCtxW")
	pActivateActCtx  = kernel32.NewProc("ActivateActCtx")
	pLocalFree       = kernel32.NewProc("LocalFree")

	pInitCommonControls = comctl32.NewProc("InitCommonControls")

	pCryptProtectData   = crypt32.NewProc("CryptProtectData")
	pCryptUnprotectData = crypt32.NewProc("CryptUnprotectData")

	pWaveOutOpen          = winmm.NewProc("waveOutOpen")
	pWaveOutClose         = winmm.NewProc("waveOutClose")
	pWaveOutReset         = winmm.NewProc("waveOutReset")
	pWaveOutPrepareHeader = winmm.NewProc("waveOutPrepareHeader")
	pWaveOutWrite         = winmm.NewProc("waveOutWrite")
)

const (
	wmDestroy     = 0x0002
	wmSize        = 0x0005
	wmActivate    = 0x0006
	wmSetFocus    = 0x0007
	wmKillFocus   = 0x0008
	wmPaint       = 0x000F
	wmEraseBkgnd  = 0x0014
	wmSetCursor   = 0x0020
	wmSetFont     = 0x0030
	wmCommand     = 0x0111
	wmMouseMove   = 0x0200
	wmLButtonDown = 0x0201
	wmLButtonUp   = 0x0202
	wmRButtonDown = 0x0204
	wmRButtonUp   = 0x0205
	wmMButtonDown = 0x0207
	wmMButtonUp   = 0x0208
	wmMouseWheel  = 0x020A
	wmXButtonDown = 0x020B
	wmXButtonUp   = 0x020C
	wmMouseHWheel = 0x020E
	wmApp         = 0x8000

	wmRepaint      = wmApp + 1  // view: a frame finished
	wmFullscreen   = wmApp + 2  // main: Ctrl+Alt+Enter
	wmRemoteSize   = wmApp + 3  // main: remote resolution known/changed
	wmDisconnected = wmApp + 4  // main: wParam = link id
	wmCursor       = wmApp + 5  // view: remote cursor shape changed
	wmConnectDone  = wmApp + 6  // main: background connect finished
	wmStatus       = wmApp + 8  // main: show the text left in statusText
	wmVideoFailed  = wmApp + 9  // main: the video decoder gave up; switch video off
	wmVideoCaps    = wmApp + 10 // main: finished checking which decoders this PC has

	wsOverlappedWindow = 0x00CF0000
	wsPopup            = 0x80000000
	wsVisible          = 0x10000000
	wsMaximize         = 0x01000000
	wsChild            = 0x40000000
	wsClipChildren     = 0x02000000
	wsTabStop          = 0x00010000
	wsVScroll          = 0x00200000
	wsClipSiblings     = 0x04000000

	idConnect   = 1 // IDOK, so Enter in the pane connects
	idRemember  = 101
	idFPS       = 102
	idQuality   = 103
	idAudio     = 104
	idSleep     = 105
	idToggle    = 107
	idClipboard = 108
	idVideo     = 109
	idFast      = 110

	paneWidth   = 280 // at 96 dpi
	paneMargin  = 16
	toggleWidth = 14
)

type wndClassEx struct {
	size       uint32
	style      uint32
	wndProc    uintptr
	clsExtra   int32
	wndExtra   int32
	instance   uintptr
	icon       uintptr
	cursor     uintptr
	background uintptr
	menuName   *uint16
	className  *uint16
	iconSm     uintptr
}

type msg struct {
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      [2]int32
	private uint32
}

type rect struct{ left, top, right, bottom int32 }

type paintStruct struct {
	hdc       uintptr
	erase     int32
	rc        rect
	restore   int32
	incUpdate int32
	reserved  [32]byte
}

type bitmapInfoHeader struct {
	Size          uint32
	Width         int32
	Height        int32
	Planes        uint16
	BitCount      uint16
	Compression   uint32
	SizeImage     uint32
	XPelsPerMeter int32
	YPelsPerMeter int32
	ClrUsed       uint32
	ClrImportant  uint32
}

type monitorInfo struct {
	size    uint32
	monitor rect
	work    rect
	flags   uint32
}

type kbdllHook struct {
	vk    uint32
	scan  uint32
	flags uint32
	time  uint32
	extra uintptr
}

// link is one live connection to a server, with everything that belongs
// to it: the remote screen's picture and what the server has said about
// itself. Several can be live at once, one for each connected tab.
type link struct {
	id    uintptr
	c     *proto.Conn
	name  string         // what the connection was called when it was made
	out   chan [2][]byte // {type, payload}: input, may be dropped if stalled
	bulk  chan [2][]byte // clipboard data: never dropped, yields to input
	done  chan struct{}
	once  sync.Once
	heard atomic.Int64 // when anything last arrived from the server

	relayed     bool                   // it goes through the relay rather than straight to the server
	direct      bool                   // it is a direct connection that took over from a relayed one (see direct.go)
	viaHop      bool                   // ... which goes by way of the relay's UDP hop, not straight there
	bundled     bool                   // it goes through the relay as several connections acting as one (internal/bundle)
	hop         atomic.Pointer[[]byte] // what the server last said of the relay's UDP hop (proto.MsgHop)
	directOffer chan []byte            // the server's answer when asked for a direct connection
	relayInfo   atomic.Pointer[string] // "id\naddress": how the server says it can be reached through a relay
	relayTold   bool                   // UI thread: this client has told it which relay to use
	wakeInfo    atomic.Pointer[[]byte] // the hardware addresses the server says wake it (see wake.go)
	canWake     atomic.Bool            // it can send wake-ups for other PCs
	steamos     atomic.Bool            // the server is a Linux one (a Steam Deck or a Raspberry Pi), which takes an update of its own
	pi          atomic.Bool            // ... and of those, a Raspberry Pi
	nas         atomic.Bool            // ... or a QNAP NAS
	bato        atomic.Bool            // ... or a Raspberry Pi running Batocera
	kin         atomic.Bool            // ... or a Kindle
	gameSize    atomic.Bool            // it shows games at half size unless asked not to (proto.Feat2GameSize)
	linkKbit    atomic.Int64           // what the server measured the connection to carry, 0 if it showed no limit
	linkMs      atomic.Int32           // and its round trip, 0 until measured
	pong        atomic.Bool            // the server answers pings, so silence means the link is dead

	// The remote screen. Decoders writing disjoint areas share the read
	// lock; the painter and resizes take the write lock.
	fbMu     sync.RWMutex
	fb       []byte
	fbW, fbH int
	cursor   atomic.Uintptr // the remote pointer's shape

	displays     atomic.Pointer[displayList] // the server's latest list of displays
	modes        atomic.Pointer[modeList]    // the resolutions the shown display offers
	version      atomic.Pointer[string]      // the server's version, if it said
	replaced     atomic.Bool                 // the server said another client took our place
	status       atomic.Pointer[string]      // text for the pane, waiting to be collected
	updateResult chan []byte                 // the server's answer to an update

	// With several PCs connected to the same server, one of them has its
	// mouse and keyboard. (A server older than 1.8.0 serves one PC at a
	// time and never says, so a connection starts out in control.)
	inControl  atomic.Bool                    // this PC is the one
	clients    atomic.Pointer[[]proto.Client] // who is connected to the PC, if it has said
	controller atomic.Pointer[string]         // otherwise, the name of the PC that is
	pointer    atomic.Uint64                  // while watching, where the remote pointer is: x, y<<16, visible<<32
	clipSeq    atomic.Uint32                  // this PC's clipboard, numbered, when it stopped being in control

	peer *winclip.Peer // this connection's side of clipboard sharing; nil if unavailable

	features atomic.Uint32 // what the server says it can do (the proto.Feat values)

	// The part of the picture that has changed since it was last painted
	// (see changed.go).
	dirtyMu     sync.Mutex
	dirty       proto.Rect
	dirtyAll    bool
	ahead       ahead.Scroller               // scrolling shown before the server has answered (see scrollahead.go)
	frameMicros atomic.Int64                 // how long a video frame takes to decode and draw here, smoothed, in microseconds
	keepUpSent  int32                        // UI thread: the limit on frames a second last sent to the server (see keepUpTick)
	road        *direct.Stats                // on a direct connection, how its packets are faring
	token       atomic.Pointer[resume.Token] // what to come back with if this connection drops (see resume.go)
	frames      atomic.Uint32                // how many frames have arrived in full
	record      chan []byte                  // the server's record, when asked for (see record.go)

	// Sleeping, for a connection behind another tab (see sleep.go).
	behindAt  atomic.Int64 // when it was last in front, or was made (UnixNano)
	sleepMu   sync.Mutex
	wantSleep bool        // its server has been asked to stop sending
	away      *putAway    // its picture, squeezed, once the server has stopped
	asleep    atomic.Bool // away is set (for those who only want to know)
}

func newLink(id uintptr, c *proto.Conn, name string) *link {
	l := &link{id: id, c: c, name: name, out: make(chan [2][]byte, 2048), bulk: make(chan [2][]byte, 2),
		done: make(chan struct{}), updateResult: make(chan []byte, 1), directOffer: make(chan []byte, 1), record: make(chan []byte, 1)}
	l.heard.Store(time.Now().UnixNano())
	l.behindAt.Store(time.Now().UnixNano())
	l.cursor.Store(arrow)
	l.inControl.Store(true)
	if clip != nil {
		// Clipboard data is never dropped, but waits its turn behind input.
		l.peer = clip.NewPeer(func(t byte, p []byte) error {
			select {
			case l.bulk <- [2][]byte{{t}, p}:
				return nil
			case <-l.done:
				return errors.New("disconnected")
			}
		})
	}
	return l
}

func (l *link) close() { l.once.Do(func() { close(l.done); l.c.Close() }) }

// postStatus leaves text for the pane about this connection.
func (l *link) postStatus(s string) {
	l.status.Store(&s)
	pPostMessage.Call(hMain, wmStatus, l.id, 0)
}

type connectResult struct {
	tab         uintptr // the tab the attempt was for
	l           *link
	err         string
	badPassword bool
	auto        bool // an attempt made by reconnecting
	target      target
}

var (
	inst, hMain, hView, hFont uintptr
	dpi                       = 96

	hName, hHost, hPort, hPass, hRemember, hConnect uintptr
	hFPS, hQuality, hAudio, hSleep, hClip           uintptr
	hVideo, hFast                                   uintptr
	hVersion                                        uintptr
	statusTop                                       int // where the status text starts, at 96 dpi
	hStatus, hToggle                                uintptr
	paneCtls                                        []uintptr

	cur        atomic.Pointer[link] // the connection in front; nil when that tab is not connected
	nextLinkID uintptr
	audioOn    atomic.Bool
	clipOn     atomic.Bool
	statusText atomic.Pointer[string]
	videoCaps  atomic.Uint32 // codecs this PC can decode, once known
	capsKnown  atomic.Bool

	arrow uintptr

	// Touched only on the UI thread.
	pressed    = map[uint32]kbdllHook{} // keys held on the remote PC in front
	localDown  = map[uint32]bool{}      // keys whose press was left to this PC
	swallowing = map[uint32]bool{}      // keys of our own shortcuts whose release is still to come
	keysDown   = map[uint32]bool{}      // keys physically held, wherever their presses went
	fullscreen bool
	collapsed  bool
	savedStyle uintptr
	savedRect  rect
	lastFocus  uintptr
	// localKeys is set while the pointer is on the title bar or border, or
	// the window is being moved or sized. Keys then stay on this PC, so
	// window managers that watch for Shift or Win shortcuts still see them.
	localKeys bool
)

var (
	fpsChoices     = []int{10, 15, 20, 30, 45, 60, 90, 120}
	qualityChoices = []int{50, 60, 70, 80, 85, 90, 95}
)

func u16ptr(s string) *uint16 { p, _ := syscall.UTF16PtrFromString(s); return p }
func sc(v int) int            { return v * dpi / 96 }

func setText(h uintptr, s string) {
	pSetWindowText.Call(h, uintptr(unsafe.Pointer(u16ptr(s))))
	if buttons[h] != nil { // one drawn by the client: show the new label
		pInvalidateRect.Call(h, 0, 0)
	}
}

func getText(h uintptr) string {
	var buf [512]uint16
	pGetWindowText.Call(h, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	return strings.TrimSpace(syscall.UTF16ToString(buf[:]))
}

// The pane's switches are drawn by the client (see theme.go), which also
// keeps how each is set.
func checked(h uintptr) bool { b := buttons[h]; return b != nil && b.on }
func setChecked(h uintptr, on bool) {
	if b := buttons[h]; b != nil && b.on != on {
		b.on = on
		pInvalidateRect.Call(h, 0, 0)
	}
}

func comboValue(h uintptr, choices []int) int {
	i, _, _ := pSendMessage.Call(h, 0x0147, 0, 0) // CB_GETCURSEL
	if int(i) >= 0 && int(i) < len(choices) {
		return choices[i]
	}
	return choices[len(choices)/2]
}

func setCombo(h uintptr, choices []int, value int) {
	best := 0
	for i, c := range choices {
		if c <= value {
			best = i
		}
	}
	pSendMessage.Call(h, 0x014E, uintptr(best), 0) // CB_SETCURSEL
}

// enableVisualStyles gives buttons and boxes the modern Windows look by
// borrowing the common-controls v6 manifest that ships inside shell32.dll.
// If it fails the window still works, just with the old flat look.
func enableVisualStyles() {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = `C:\Windows`
	}
	ctx := struct {
		size    uint32
		flags   uint32
		source  *uint16
		arch    uint16
		lang    uint16
		asmDir  *uint16
		resName uintptr
		appName *uint16
		module  uintptr
	}{flags: 0x8, source: u16ptr(root + `\System32\shell32.dll`), resName: 124}
	ctx.size = uint32(unsafe.Sizeof(ctx))
	h, _, _ := pCreateActCtx.Call(uintptr(unsafe.Pointer(&ctx)))
	if h != 0 && h != ^uintptr(0) {
		var cookie uintptr
		pActivateActCtx.Call(h, uintptr(unsafe.Pointer(&cookie)))
	}
	pInitCommonControls.Call()
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == wic.SelfTestArg {
		// Try Windows' JPEG codec out and say how it went (see fastjpeg.go).
		os.Exit(wic.SelfTest())
	}
	go tryFastJPEG()
	// Collect garbage sooner than Go's habit: the pictures held are large
	// and long-lived, and waiting for as much again to pile up before
	// tidying only makes the program look bigger than it is.
	debug.SetGCPercent(50)
	runtime.LockOSThread()
	pSetDpiCtx.Call(^uintptr(3))
	enableVisualStyles()
	allowDarkMenus()

	inst, _, _ = pGetModuleHandle.Call(0)
	arrow, _, _ = pLoadCursor.Call(0, 32512)
	audioOn.Store(true)
	clipOn.Store(true)

	mainClass, viewClass, tabsClass := u16ptr("DeskbridgeMain"), u16ptr("DeskbridgeView"), u16ptr("DeskbridgeTabs")
	cardClass, videoClass := u16ptr("DeskbridgeCard"), u16ptr("DeskbridgeVideo")
	appIcon, _, _ := pLoadIcon.Call(inst, 1) // the icon stamped into the .exe, if any
	wc := wndClassEx{wndProc: syscall.NewCallback(mainProc), instance: inst, cursor: arrow, icon: appIcon, iconSm: appIcon,
		className: mainClass} // its background is painted in the theme's colour (see erasePane)
	wc.size = uint32(unsafe.Sizeof(wc))
	pRegisterClassEx.Call(uintptr(unsafe.Pointer(&wc)))
	vc := wndClassEx{wndProc: syscall.NewCallback(viewProc), instance: inst, cursor: arrow, className: viewClass}
	vc.size = uint32(unsafe.Sizeof(vc))
	pRegisterClassEx.Call(uintptr(unsafe.Pointer(&vc)))
	tc := wndClassEx{wndProc: syscall.NewCallback(tabsProc), instance: inst, cursor: arrow, className: tabsClass}
	tc.size = uint32(unsafe.Sizeof(tc))
	pRegisterClassEx.Call(uintptr(unsafe.Pointer(&tc)))
	cc := wndClassEx{wndProc: syscall.NewCallback(cardProc), instance: inst, cursor: arrow, className: cardClass}
	cc.size = uint32(unsafe.Sizeof(cc))
	pRegisterClassEx.Call(uintptr(unsafe.Pointer(&cc)))
	gc := wndClassEx{wndProc: syscall.NewCallback(videoProc), instance: inst, cursor: arrow, className: videoClass}
	gc.size = uint32(unsafe.Sizeof(gc))
	pRegisterClassEx.Call(uintptr(unsafe.Pointer(&gc)))

	const cwUseDefault = 0x80000000
	const wsExControlParent = 0x00010000
	hMain, _, _ = pCreateWindowEx.Call(wsExControlParent, uintptr(unsafe.Pointer(mainClass)), uintptr(unsafe.Pointer(u16ptr("Deskbridge"))),
		wsOverlappedWindow|wsClipChildren, cwUseDefault, cwUseDefault, 1400, 900, 0, 0, inst, 0)
	if hMain == 0 {
		return
	}
	if d, _, _ := pGetDpiForWindow.Call(hMain); d != 0 {
		dpi = int(d)
	}
	h := -int32(9 * dpi / 72)
	hFont, _, _ = pCreateFont.Call(uintptr(h), 0, 0, 0, 400, 0, 0, 0, 1, 0, 0, 5, 0, uintptr(unsafe.Pointer(u16ptr("Segoe UI"))))
	makeFonts()
	look = readPalette()

	buildPane()
	// It clips around its siblings so that the Take control button, which
	// sits on top of it, is not painted over.
	hView, _, _ = pCreateWindowEx.Call(0, uintptr(unsafe.Pointer(viewClass)), 0, wsChild|wsVisible|wsClipSiblings, 0, 0, 10, 10, hMain, 0, inst, 0)
	hTake = control("BUTTON", "Another PC is in control  -  Take control", bsOwnerDraw, 0, 0, 0, 300, 30, idTake)
	adopt(hTake, btnAccent, idTake)
	paneCtls = paneCtls[:len(paneCtls)-1] // not part of the pane: it comes and goes on its own
	pShowWindow.Call(hTake, 0)
	hTabs, _, _ = pCreateWindowEx.Call(0, uintptr(unsafe.Pointer(tabsClass)), 0, wsChild, 0, 0, 10, 10, hMain, 0, inst, 0)
	makeCards(cardClass)
	makeVideoWindow(videoClass)
	hGPUWinShared.Store(hGPUWin)
	makeTips()
	applyLook()
	loadSettings()
	loadThumbs()
	barSlide = sc(tabsHeight)
	startClipboard()
	setupFileDrop()
	pSetTimer.Call(hMain, timerFrameRate, 1000, 0) // drives the frame-rate readout
	go watchForUpdates()
	go func() { // finding decoders can take a moment; do not hold up the window
		var caps uint32
		for _, c := range []byte{proto.CodecHEVC, proto.CodecH264} {
			if mf.CanDecode(c) {
				caps |= uint32(c)
			}
		}
		videoCaps.Store(caps)
		aacOK.Store(mf.CanDecodeAAC()) // and sound as AAC (see internal/aac)
		capsKnown.Store(true)
		pPostMessage.Call(hMain, wmVideoCaps, 0, 0)
	}()

	// "deskbridge-client.exe HOST [PASSWORD]" fills the boxes and connects.
	if args := os.Args[1:]; len(args) >= 1 {
		host := args[0]
		if h, p, err := net.SplitHostPort(host); err == nil {
			host = h
			setText(hPort, p)
		}
		// A saved connection can be given by its name or by its computer.
		name := host
		for _, c := range computers {
			if strings.EqualFold(c.name, host) || strings.EqualFold(c.host, host) {
				name, host = c.name, c.host
				break
			}
		}
		setText(hName, name)
		setText(hHost, host)
		if len(args) >= 2 {
			setText(hPass, args[1])
		}
	}
	// The pane starts collapsed if there is something to connect to:
	// the tabs that were open last time; or, when started with a computer
	// to connect to (or by a version from before tabs were remembered),
	// the connection in the boxes. Otherwise the pane opens so the details
	// can be entered.
	switch {
	case len(os.Args) == 1 && launchTabsKnown:
		reopenTabs()
	case typedTarget().host != "" && getText(hPass) != "":
		connectAtLaunch()
	}
	collapsed = len(tabs) > 0
	layout()
	homeRefresh()
	pShowWindow.Call(hMain, 1)
	if collapsed {
		pSetFocus.Call(hView)
	} else {
		pSetFocus.Call(hName)
	}

	// Low-level hook so Win, Alt+Tab and friends go to the remote PC while
	// the remote screen has the keyboard.
	pSetWindowsHookEx.Call(13, syscall.NewCallback(keyboardHook), inst, 0)

	var m msg
	for {
		r, _, _ := pGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		// Gives the pane Tab / Enter handling like a dialog box.
		if r, _, _ := pIsDialogMessage.Call(hMain, uintptr(unsafe.Pointer(&m))); r != 0 {
			continue
		}
		pTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		pDispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
	}
	for _, tb := range tabs {
		if tb.l != nil {
			tb.l.close()
		}
	}
	if clip != nil {
		clip.Shutdown() // take any virtual files off the clipboard before exiting
	}
}

// ---------- settings pane ----------

func control(class, text string, style, exStyle uintptr, x, y, w, h, id int) uintptr {
	hw, _, _ := pCreateWindowEx.Call(exStyle, uintptr(unsafe.Pointer(u16ptr(class))), uintptr(unsafe.Pointer(u16ptr(text))),
		style|wsChild|wsVisible, uintptr(sc(x)), uintptr(sc(y)), uintptr(sc(w)), uintptr(sc(h)), hMain, uintptr(id), inst, 0)
	pSendMessage.Call(hw, wmSetFont, hFont, 1)
	paneCtls = append(paneCtls, hw)
	return hw
}

func buildPane() {
	const (
		esAutoHScroll, esPassword, esNumber = 0x80, 0x20, 0x2000
		cbsDropDownList                     = 0x3
		clientEdge                          = 0x200
		m, w                                = paneMargin, paneWidth - 2*paneMargin
		gap                                 = 8
	)
	y := 14
	text := func(s string, x, wide, ink int) uintptr {
		h := control("STATIC", s, 0, 0, x, y, wide, 18, 0)
		statics[h] = ink
		return h
	}
	// A section starts with its name; all but the first have a hairline
	// above them.
	section := func(name string) {
		if len(rules) > 0 || y > 14 {
			y += 4
			rules = append(rules, y)
			y += 12
		}
		h := control("STATIC", name, 0, 0, m, y, w, 22, 0)
		pSendMessage.Call(h, wmSetFont, hFontBold, 1)
		statics[h] = inkText
		y += 28
	}
	label := func(s string) {
		text(s, m, w, inkMuted)
		y += 20
	}
	box := func(class string, style uintptr, x, wide, tall, id int) uintptr {
		ex := uintptr(0)
		if class == "EDIT" {
			ex = clientEdge
		}
		h := control(class, "", style|wsTabStop, ex, x, y, wide, tall, id)
		themed = append(themed, h)
		return h
	}
	push := func(s string, kind, x, wide, tall, id int) uintptr {
		h := control("BUTTON", s, bsOwnerDraw|wsTabStop, 0, x, y, wide, tall, id)
		adopt(h, kind, id)
		return h
	}
	toggle := func(id int, s string) uintptr {
		h := push(s, btnSwitch, m, w, 24, id)
		y += 28
		return h
	}

	section("Connection")
	label("Connection name")
	// Type a name for a new one, or pick a saved one from the list.
	hName = box("COMBOBOX", 0x2|0x40|wsVScroll, m, w, 240, idName)
	y += 34
	const portW = 70
	text("Computer (name or IP)", m, w-portW-gap, inkMuted)
	text("Port", m+w-portW, portW, inkMuted)
	y += 20
	hHost = box("EDIT", esAutoHScroll, m, w-portW-gap, 25, 0)
	hPort = box("EDIT", esNumber|esAutoHScroll, m+w-portW, portW, 25, 0)
	y += 35
	label("Password")
	hPass = box("EDIT", esPassword|esAutoHScroll, m, w, 25, 0)
	y += 33
	hRemember = toggle(idRemember, "Remember password")
	y += 4
	// Connect is the one that matters, so it stands out.
	hConnect = push("Connect", btnAccent, m, w, 34, idConnect)
	y += 34 + gap
	// Save keeps what is in the boxes (and is how a connection is renamed);
	// Forget removes the one named.
	// More holds exporting the list to a file and importing it.
	const third = (w - 2*gap) / 3
	hSave = push("Save", btnPlain, m, third, 28, idSave)
	hForget = push("Forget", btnPlain, m+third+gap, third, 28, idForget)
	hMore = push("More", btnMenu, m+2*(third+gap), w-2*(third+gap), 28, idMore)
	pEnableWindow.Call(hForget, 0)
	y += 28 + gap

	section("Picture")
	label("Remote display")
	hMonitor = box("COMBOBOX", cbsDropDownList|wsVScroll, m, w, 240, idMonitor)
	pEnableWindow.Call(hMonitor, 0)
	y += 34
	label("Remote resolution")
	hRes = box("COMBOBOX", cbsDropDownList|wsVScroll, m, w, 320, idResolution)
	y += 34
	// Frames per second and picture quality share a row.
	const half = (w - gap) / 2
	text("Frames per second", m, half, inkMuted)
	text("Picture quality", m+half+gap, half, inkMuted)
	y += 20
	pair := func(id, x int, choices []int, suffix string) uintptr {
		h := box("COMBOBOX", cbsDropDownList|wsVScroll, x, half, 240, id)
		for _, c := range choices {
			pSendMessage.Call(h, 0x0143, 0, uintptr(unsafe.Pointer(u16ptr(strconv.Itoa(c)+suffix)))) // CB_ADDSTRING
		}
		return h
	}
	hFPS = pair(idFPS, m, fpsChoices, "")
	hQuality = pair(idQuality, m+half+gap, qualityChoices, " %")
	y += 36
	hVideo = toggle(idVideo, "Use H.265 video for motion")
	hFast = toggle(idFast, "Fast screen capture")

	section("Remote PC")
	hAudio = toggle(idAudio, "Play sound from the remote PC")
	hClip = toggle(idClipboard, "Share copy and paste")
	hSleep = toggle(idSleep, "Let the remote PC go to sleep")
	y += 10
	// "Full screen" and "Send to remote PC" are the two icons at the end
	// of the strip of tabs, which is there whenever a connection is.
	statusTop = y
	hStatus = control("STATIC", "Not connected.", 0, 0, m, y, w, 200, 0)
	statics[hStatus] = inkText
	// Pinned to the bottom of the pane by layout(): the Update button,
	// which shows only when a newer version is available (see update.go)
	// and so is kept out of the list of controls that follow the pane; and
	// under it this client's version and the connected server's.
	hUpdate = push("Update", btnAccent, m, w, 32, idUpdate)
	paneCtls = paneCtls[:len(paneCtls)-1]
	pShowWindow.Call(hUpdate, 0)
	// Between them, always there: look now for a newer version.
	hCheck = push("Check for updates", btnPlain, m, w, 28, idCheck)
	// Above it: save the flight recorder to a file (see record.go).
	hDiag = push("Save diagnostics", btnPlain, m, w, 28, idDiag)
	hVersion = control("STATIC", "", 0, 0, m, y+204, w, versionLineH(), 0)
	statics[hVersion] = inkMuted
	refreshVersionLine()

	// The collapse strip is not part of the pane: it stays visible.
	hToggle, _, _ = pCreateWindowEx.Call(0, uintptr(unsafe.Pointer(u16ptr("BUTTON"))), uintptr(unsafe.Pointer(u16ptr("<"))),
		wsChild|wsVisible|bsOwnerDraw, 0, 0, 10, 10, hMain, idToggle, inst, 0)
	adopt(hToggle, btnStrip, idToggle)

	setText(hPort, proto.DefaultPort)
	showResolutions()
	setCombo(hFPS, fpsChoices, 30)
	setCombo(hQuality, qualityChoices, 85)
	setChecked(hAudio, true)
	setChecked(hClip, true)
	setChecked(hVideo, true)
	setChecked(hFast, true)
}

// layout places the pane, the collapse strip and the remote view.
func layout() {
	if hView == 0 {
		return
	}
	var rc rect
	pGetClientRect.Call(hMain, uintptr(unsafe.Pointer(&rc)))
	cw, ch := int(rc.right), int(rc.bottom)
	showPane := !collapsed && !fullscreen
	show := uintptr(0)
	if showPane {
		show = 8 // SW_SHOWNA
	}
	focus, _, _ := pGetFocus.Call()
	for _, c := range paneCtls {
		pShowWindow.Call(c, show)
		if !showPane && c == focus {
			pSetFocus.Call(hView)
		}
	}
	if showPane && updateOffered {
		pShowWindow.Call(hUpdate, 8)
	} else {
		if focus == hUpdate {
			pSetFocus.Call(hView)
		}
		pShowWindow.Call(hUpdate, 0)
	}
	x := 0
	if showPane {
		x = sc(paneWidth)
	}
	if fullscreen {
		pShowWindow.Call(hToggle, 0)
	} else {
		if showPane {
			setText(hToggle, "<")
		} else {
			setText(hToggle, ">")
		}
		pMoveWindow.Call(hToggle, uintptr(x), 0, uintptr(sc(toggleWidth)), uintptr(ch), 1)
		pShowWindow.Call(hToggle, 8)
		x += sc(toggleWidth)
	}
	// The strip of tabs runs along the top of the remote screen whenever a
	// connection is open. In full screen it takes no room: it floats over
	// the top of the picture as a toolbar, and only while called for (see
	// showBar).
	y, takeY := 0, sc(8)
	switch {
	case !fullscreen: // (always: the Home tab is there even with nothing open)
		y = sc(tabsHeight)
		takeY += y
		shapeStrip(max(cw-x, 0), y)
		pMoveWindow.Call(hTabs, uintptr(x), 0, uintptr(max(cw-x, 0)), uintptr(y), 1)
		pShowWindow.Call(hTabs, 8)
	case len(tabs) > 0:
		placeBar()
		takeY += sc(tabsHeight) // clear of where the toolbar appears
	default:
		pShowWindow.Call(hTabs, 0)
	}
	pMoveWindow.Call(hView, uintptr(x), uintptr(y), uintptr(max(cw-x, 0)), uintptr(max(ch-y, 0)), 1)
	// The Take control button sits at the top of the remote screen, in
	// the middle, whenever another PC has control of it.
	bw := min(sc(300), max(cw-x-sc(16), sc(120)))
	pMoveWindow.Call(hTake, uintptr(x+max(cw-x-bw, 0)/2), uintptr(takeY), uintptr(bw), uintptr(sc(30)), 1)
	showTakeControl()

	// The version line sits at the bottom of the pane, with the Update
	// button above it when there is one; the status text takes whatever
	// height is left above them.
	const m, w = paneMargin, paneWidth - 2*paneMargin
	lowest := sc(statusTop + 24 + 28 + 8 + 28 + 6)
	if updateOffered {
		lowest += sc(32 + 18)
	}
	versionY := max(ch-sc(versionLineH()+10), lowest)
	checkY := versionY - sc(28+8)
	pMoveWindow.Call(hCheck, uintptr(sc(m)), uintptr(checkY), uintptr(sc(w)), uintptr(sc(28)), 1)
	diagY := checkY - sc(28+6)
	pMoveWindow.Call(hDiag, uintptr(sc(m)), uintptr(diagY), uintptr(sc(w)), uintptr(sc(28)), 1)
	statusEnd := diagY - sc(8)
	if updateOffered {
		statusEnd = diagY - sc(32+8)
		pMoveWindow.Call(hUpdate, uintptr(sc(m)), uintptr(statusEnd), uintptr(sc(w)), uintptr(sc(32)), 1)
		statusEnd -= sc(8)
	}
	pMoveWindow.Call(hVersion, uintptr(sc(m)), uintptr(versionY), uintptr(sc(w)), uintptr(sc(versionLineH())), 1)
	pMoveWindow.Call(hStatus, uintptr(sc(m)), uintptr(sc(statusTop)), uintptr(sc(w)), uintptr(max(statusEnd-sc(statusTop), sc(16))), 1)
	placeTips()
	placeCards(x, y, cw, ch)
	placeVideo()
}

// versionLineH is how tall the lines at the bottom of the pane are: one
// for the client and one for the server, and with a relay in use one for
// the relay.
func versionLineH() int {
	if relayAddress != "" {
		return 54
	}
	return 36
}

// versionLinesNow is how many lines were last laid out for, so that the
// pane is laid out again when a relay is taken up or given up.
var versionLinesNow int

// refreshVersionLine fills in the line at the bottom of the pane.
func refreshVersionLine() {
	server := "not connected"
	if l := cur.Load(); l != nil {
		server = "version not reported" // servers older than 1.1.0 do not say
		if v := l.version.Load(); v != nil {
			server = *v
			if l.kin.Load() {
				server += " (Kindle)"
			} else if l.bato.Load() {
				server += " (Batocera)"
			} else if l.nas.Load() {
				server += " (QNAP)"
			} else if l.pi.Load() {
				server += " (Raspberry Pi)"
			} else if l.steamos.Load() {
				server += " (Steam Deck)"
			}
		}
	}
	// A line each, so that long version names (1.11.0-alpha.2) fit. How
	// the connection is doing is on the card under the signal bars.
	line := "Client " + proto.Version + "\r\nServer " + server
	if relayAddress != "" {
		// The internet relay, below the server (see relayupdate.go for
		// how its version is learned).
		line += "\r\nRelay " + relayVersionShown()
	}
	setText(hVersion, line)
	if h := versionLineH(); h != versionLinesNow {
		versionLinesNow = h
		if hVersion != 0 && hMain != 0 {
			layout() // room for the relay's line, or the room given back
		}
	}
}

// framesShown counts frames as they arrive; once a second the UI thread
// turns the count into the rate shown at the bottom of the pane.
var (
	framesShown atomic.Int32
	measuredFPS = -1 // UI thread only; -1 until the first measurement
	barsLevel   = -1 // UI thread only; how many signal bars the strip shows
)

func setStatus(s string) { setText(hStatus, s) }

// settingsPayload is a connection's settings as sent to its server. A
// connection that is not in front is asked for much less: a couple of
// frames a second to keep its picture current, no sound and no video.
func settingsPayload(o options, front bool) []byte {
	b := []byte{byte(o.fps), byte(o.quality), 0, 0, 0, 0, 0, 0, 0, proto.CanMove | proto.CanCache | proto.CanResume | proto.CanPreview | proto.CanZstd}
	if gpuEncode.Load() {
		b[8] = 1 // experimental: keep video on the server's graphics card
	}
	if aacOK.Load() && !aacBroken.Load() && !rawSound.Load() {
		b[9] |= proto.CanAAC // sound may come compressed
	}
	if !gpuDraw.Load() {
		// Video may cover just the part of the screen that is moving.
		// (Not while the graphics card draws video itself: its window
		// is laid over the whole picture.)
		b[9] |= proto.CanPlaceVideo
	}
	if !front {
		b[0] = backgroundFPS
	}
	if o.audio && front {
		b[2] = 1
	}
	if o.sleep {
		b[3] = 1
	}
	if o.clip {
		b[4] = 1
	}
	if o.video && front {
		b[5] = 1
	}
	b[6] = byte(videoCaps.Load())
	if o.fast {
		b[7] = 1
	}
	return b
}

const backgroundFPS = 2

// applySettings runs when one of the pane's settings is changed. The
// change belongs to the tab in front (and is sent to its server) and to
// that connection's saved entry; with no tab open, to the saved connection
// named in the boxes.
func applySettings() {
	o := readOptions()
	audioOn.Store(o.audio)
	clipOn.Store(o.clip)
	soundShown()
	if active != nil {
		active.opts = o
		if active.l != nil {
			sendSettings(active.l)
		}
	}
	if i := currentProfile(); i >= 0 {
		computers[i].opts, computers[i].hasOpts = o, true
	}
	saveSettings()
}

// resendSettings sends every connected server its settings again.
func resendSettings() {
	for _, tb := range tabs {
		if tb.l != nil {
			sendSettings(tb.l)
		}
	}
}

// ---------- saved settings ----------

func settingsPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "Deskbridge", "client.txt")
}

type dataBlob struct {
	size uint32
	data *byte
}

// dpapi encrypts or decrypts with a key tied to this Windows account, so a
// remembered password is not left on disk in the clear.
func dpapi(proc *syscall.LazyProc, in []byte) []byte {
	if len(in) == 0 {
		return nil
	}
	src := dataBlob{uint32(len(in)), &in[0]}
	var dst dataBlob
	if r, _, _ := proc.Call(uintptr(unsafe.Pointer(&src)), 0, 0, 0, 0, 0, uintptr(unsafe.Pointer(&dst))); r == 0 || dst.data == nil {
		return nil
	}
	out := append([]byte(nil), unsafe.Slice(dst.data, dst.size)...)
	pLocalFree.Call(uintptr(unsafe.Pointer(dst.data)))
	return out
}

func saveSettings() {
	path := settingsPath()
	if path == "" {
		return
	}
	b := func(v bool) string {
		if v {
			return "1"
		}
		return "0"
	}
	lines := []string{
		"name=" + cleanName(getText(hName)),
		"host=" + getText(hHost),
		"port=" + getText(hPort),
		"fps=" + strconv.Itoa(comboValue(hFPS, fpsChoices)),
		"quality=" + strconv.Itoa(comboValue(hQuality, qualityChoices)),
		"audio=" + b(checked(hAudio)),
		"sleep=" + b(checked(hSleep)),
		"clipboard=" + b(checked(hClip)),
		"video=" + b(checked(hVideo)),
		"fastcapture=" + b(checked(hFast)),
		"remember=" + b(checked(hRemember)),
		"channel=" + update.ChannelKey(int(releaseChannel.Load())),
		"barpinned=" + b(barPinned),
		"lipsync=" + strconv.Itoa(int(lipSync.Load())),
		"gpudraw=" + b(gpuDraw.Load()),
		"gpuencode=" + b(gpuEncode.Load()),
		"sleeptabs=" + b(sleepTabs.Load()),
		"rawsound=" + b(rawSound.Load()),
		"scrollahead=" + strconv.Itoa(int(scrollAhead.Load())),
		"baroffset=" + strconv.Itoa(barOffset*96/dpi),
	}
	if relayAddress != "" {
		if enc := dpapi(pCryptProtectData, []byte(relayKey)); enc != nil {
			lines = append(lines, "relay="+relayAddress, "relaykey="+hex.EncodeToString(enc))
		}
	}
	// The tabs to open again next time, and the one in front.
	var open []string
	for _, tb := range tabs {
		if !tb.stopped() {
			open = append(open, tb.target.name)
		}
	}
	front := ""
	if active != nil {
		front = active.target.name
	}
	lines = append(lines, "open="+strings.Join(open, "|"), "front="+front)
	if checked(hRemember) {
		if enc := dpapi(pCryptProtectData, []byte(getText(hPass))); enc != nil {
			lines = append(lines, "password="+hex.EncodeToString(enc))
		}
	}
	lines = append(lines, computerLines()...)
	os.MkdirAll(filepath.Dir(path), 0700)
	os.WriteFile(path, []byte(strings.Join(lines, "\r\n")+"\r\n"), 0600)
}

func loadSettings() {
	var lastPassword []byte
	savedRelay, savedRelayKey := "", ""
	defer func() {
		if savedRelay != "" && len(savedRelayKey) >= relay.MinKey {
			relayAddress, relayKey = savedRelay, savedRelayKey
		}
	}()
	oldDisplay := noPreference // from before each connection kept its own
	data, err := os.ReadFile(settingsPath())
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(data), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		n, _ := strconv.Atoi(v)
		switch k {
		case "name":
			setText(hName, v)
		case "host":
			setText(hHost, v)
		case "port":
			if n > 0 && n < 65536 {
				setText(hPort, v)
			}
		case "fps":
			setCombo(hFPS, fpsChoices, n)
		case "quality":
			setCombo(hQuality, qualityChoices, n)
		case "audio":
			setChecked(hAudio, v == "1")
		case "sleep":
			setChecked(hSleep, v == "1")
		case "clipboard":
			setChecked(hClip, v == "1")
		case "video":
			setChecked(hVideo, v == "1")
		case "fastcapture":
			setChecked(hFast, v == "1")
		case "display":
			if n >= -1 && n < 16 && v != "" {
				oldDisplay = n
			}
		case "remember":
			setChecked(hRemember, v == "1")
		case "channel":
			releaseChannel.Store(int32(update.ChannelFromKey(v)))
		case "gpudraw":
			gpuDraw.Store(v == "1")
		case "gpuencode":
			gpuEncode.Store(v == "1")
		case "sleeptabs":
			sleepTabs.Store(v != "0")
		case "rawsound":
			rawSound.Store(v == "1")
		case "scrollahead":
			if n >= 0 && n <= 2 {
				scrollAhead.Store(int32(n))
			}
		case "lipsync":
			if n >= -200 && n <= 300 {
				lipSync.Store(int32(n))
			}
		case "barpinned":
			barPinned = v == "1"
		case "baroffset":
			if n > -8000 && n < 8000 {
				barOffset = sc(n)
			}
		case "relay":
			if relay.CheckAddress(v) == nil {
				savedRelay = v
			}
		case "relaykey":
			if enc, err := hex.DecodeString(v); err == nil {
				savedRelayKey = string(dpapi(pCryptUnprotectData, enc))
			}
		case "open":
			launchTabsKnown = true
			if v != "" {
				launchTabs = strings.Split(v, "|")
			}
		case "front":
			launchFront = v
		case "password":
			if enc, err := hex.DecodeString(v); err == nil {
				lastPassword = enc
				if pw := dpapi(pCryptUnprotectData, enc); pw != nil {
					setText(hPass, string(pw))
				}
			}
		case "computer": // saved before connections had names
			before := len(computers)
			parseComputer(v)
			if len(computers) > before {
				computers[before].display = oldDisplay
			}
		case "connection":
			parseConnection(v)
		}
	}
	// Settings from before there was a list held one computer: start the
	// list with it.
	if host := getText(hHost); host != "" && len(computers) == 0 {
		computers = append(computers, computer{name: host, host: host, port: getText(hPort), password: lastPassword, display: oldDisplay})
	}
	if getText(hName) == "" {
		setText(hName, getText(hHost))
	}
	fillComputers()
	if i := findComputer(cleanName(getText(hName))); i >= 0 {
		pickedName = computers[i].name
		loadProfile(i)
	}
	audioOn.Store(checked(hAudio))
	clipOn.Store(checked(hClip))
}

// ---------- connecting ----------

func openPane() {
	if collapsed {
		collapsed = false
		layout()
	}
}

// ---------- network ----------

func queue(t byte, payload []byte) {
	l := cur.Load()
	if l == nil {
		return
	}
	select {
	case l.out <- [2][]byte{{t}, payload}:
	default: // connection stalled; drop rather than freeze the UI
	}
}

func sender(l *link) {
	for {
		var m [2][]byte
		select {
		case m = <-l.out: // input always goes ahead of clipboard data
		default:
			select {
			case m = <-l.out:
			case m = <-l.bulk:
			case <-l.done:
				return
			}
		}
		if l.c.Send(m[0][0], true, m[1]) != nil {
			return
		}
	}
}

// ---------- video for motion ----------

// videoNote explains, when it matters, why H.265 is not what is being used.
func videoNote() string {
	if !checked(hVideo) || !capsKnown.Load() {
		return ""
	}
	caps := byte(videoCaps.Load())
	switch {
	case caps&proto.CodecHEVC != 0:
		return ""
	case caps&proto.CodecH264 != 0:
		return "\r\n\r\nThis PC has no H.265 decoder, so motion uses H.264 instead. For H.265, install \"HEVC Video Extensions\" from the Microsoft Store and restart Deskbridge."
	}
	return "\r\n\r\nThis PC has no video decoder Deskbridge can use, so motion is sent the standard way."
}

// gpuBroken is set if decoding on the graphics card failed, so the rest of
// this run uses the software decoder.
var gpuBroken atomic.Bool

// Sound as AAC: whether this PC can decode it (found out at startup), and
// whether decoding it has failed since, in which case servers are asked to
// send sound as recorded for the rest of this run.
var aacOK, aacBroken atomic.Bool

// rawSound is the settings file's "rawsound=1": always ask for sound as
// recorded, for a PC on which AAC sounds wrong.
var rawSound atomic.Bool

// videoSink decodes the video the server sends during motion and draws it
// into the framebuffer. Its frames are decoded by the receiver goroutine or,
// when they carry capture times, by the presenter (see smooth.go); mu is
// held by whichever is using it.
type videoSink struct {
	mu        sync.Mutex
	dec       *mf.Decoder
	codec     byte
	w, h      int
	x, y      int    // where on the picture the video goes (0,0 unless it covers only part)
	unshown   int    // frames given to the decoder since it last produced a picture
	gone      bool   // the connection has closed: decode nothing more
	onCard    bool   // its pictures are being shown by the graphics card (see gpuview.go)
	failed    bool   // ignore video until the server starts a new stream
	announced bool   // said which decoder is in use
	notice    string // what the server said about its encoder
	capture   string // what the server said about its screen capture
	decoded   string // how video is being decoded here, once known
	l         *link  // the connection whose picture this draws into
	host      string
	restart   func() // asks the server for a new stream
	// The changed areas that came with the last few frames. Only those are
	// redrawn from video, so the rest of the screen stays pixel-perfect. A
	// few frames' worth are kept because a decoder may hand pictures back a
	// frame or two late.
	recent [3][]proto.Rect
}

// report is the pane's summary of how the picture is being produced.
func (v *videoSink) report() string {
	s := "Connected to " + v.host + "."
	if v.capture != "" {
		s += "\r\n\r\n" + v.capture
	}
	if v.decoded != "" {
		s += "\r\n\r\n" + v.decoded
	}
	if !v.l.inControl.Load() {
		return s + "\r\n\r\n" + watchingNote(v.l)
	}
	return s + "\r\n\r\nClick the remote screen to type there; click in this pane to type here."
}

func (v *videoSink) close() {
	if v.dec != nil {
		v.dec.Close()
		v.dec = nil
	}
}

// fail gives up on video for this connection and has the option unticked.
func (v *videoSink) fail(err error) {
	v.failed = true
	v.close()
	s := "Video for motion was switched off because decoding failed (" + err.Error() + "). The picture continues the standard way."
	v.l.status.Store(&s)
	pPostMessage.Call(hMain, wmVideoFailed, v.l.id, 0)
}

func (v *videoSink) handle(p []byte) {
	if len(p) < 8 || v.gone {
		return
	}
	flags, codec := p[0], p[1]
	w, h := int(binary.LittleEndian.Uint16(p[2:])), int(binary.LittleEndian.Uint16(p[4:]))
	n := int(binary.LittleEndian.Uint16(p[6:]))
	// Video that covers only part of the picture says where it goes.
	at, x, y := 8, 0, 0
	if flags&4 != 0 {
		if len(p) < 12 {
			return
		}
		x, y, at = int(binary.LittleEndian.Uint16(p[8:])), int(binary.LittleEndian.Uint16(p[10:])), 12
		if x&1 != 0 || y&1 != 0 {
			return
		}
	}
	if len(p) < at+8*n+1 {
		return
	}
	if flags&2 != 0 {
		v.recent = [3][]proto.Rect{} // areas of the stream before are no part of this one
	}
	if n > 0 {
		areas := make([]proto.Rect, n)
		for i := range areas {
			q := p[at+8*i:]
			areas[i] = proto.Rect{X: int(binary.LittleEndian.Uint16(q)), Y: int(binary.LittleEndian.Uint16(q[2:])),
				W: int(binary.LittleEndian.Uint16(q[4:])), H: int(binary.LittleEndian.Uint16(q[6:]))}
		}
		v.recent[0], v.recent[1], v.recent[2] = areas, v.recent[0], v.recent[1]
	}
	frame := p[at+8*n:]
	if flags&2 != 0 {
		v.failed = false // the server started a fresh stream: try again
	}
	v.x, v.y = x, y
	if v.failed || w < 2 || h < 2 {
		return
	}
	if v.dec == nil || flags&2 != 0 || codec != v.codec || w != v.w || h != v.h {
		v.close()
		dec, err := mf.NewDecoder(codec, w, h, !gpuBroken.Load())
		if err != nil {
			v.fail(err)
			return
		}
		v.dec, v.codec, v.w, v.h, v.announced, v.unshown = dec, codec, w, h, false, 0
		recorder.Note("tab %q: video decoder started: %s, %dx%d at %d,%d, on the graphics card: %v", v.l.name, dec.Name, w, h, x, y, dec.OnGPU())
	}
	var areas []proto.Rect
	for _, a := range v.recent {
		areas = append(areas, a...)
	}
	if v.onCard {
		// The frames the graphics card showed were not copied into the
		// picture kept here. If this one has to be, all of it is.
		areas = []proto.Rect{{X: x, Y: y, W: w, H: h}}
	}
	v.dec.SetScreen(screenFor(v.l))
	shown := false
	err := v.dec.Decode(frame, func(y, uv []byte, stride int) {
		shown = true
		l := v.l
		l.fbMu.RLock()
		if l.fb != nil && l.fbW >= v.x+w && l.fbH >= v.y+h {
			proto.NV12RectsToBGRAAt(l.fb, l.fbW, y, uv, stride, w, h, v.x, v.y, areas)
		}
		l.fbMu.RUnlock()
		l.touch(proto.Rect{X: v.x, Y: v.y, W: w, H: h})
	})
	if err != nil {
		if v.dec.AskedGPU() && v.restart != nil {
			// The graphics card's decoder let us down. Fall back to the
			// software decoder; that needs a stream that starts afresh.
			gpuBroken.Store(true)
			recorder.Note("repair: tab %q: decoding on the graphics card failed (%v); using the software decoder from now on", v.l.name, err)
			v.failed = true
			v.close()
			v.restart()
			return
		}
		recorder.Note("tab %q: video decoding failed: %v", v.l.name, err)
		v.fail(err)
		return
	}
	// A decoder that takes frame after frame and shows nothing has stuck
	// (a few at the start of a stream are normal). Start again with a
	// fresh stream from the server.
	if shown || v.dec.Presented() {
		v.unshown = 0
	} else if v.unshown++; v.unshown >= 120 && v.restart != nil {
		recorder.Note("repair: tab %q: the video decoder took %d frames and showed nothing; asked for a fresh stream", v.l.name, v.unshown)
		v.failed = true
		v.close()
		v.restart()
		return
	}
	// Shown by the graphics card itself, or copied out and drawn here?
	if err == nil && v.dec != nil {
		if card := v.dec.Presented(); card != v.onCard && (card || shown) {
			v.onCard = card
			on := uintptr(0)
			if card {
				on = 1
			}
			pPostMessage.Call(hMain, wmVideoShow, v.l.id, on)
		}
		shown = shown || v.dec.Presented()
	}
	if shown && !v.announced {
		v.announced = true
		if v.notice == "" {
			v.notice = "Motion is being sent as " + mf.CodecName(codec) + " video."
		}
		where := "in software (not on the graphics card)"
		if v.dec.OnGPU() {
			where = "on the graphics card"
			if v.dec.Presented() {
				where = "and drawn on the graphics card"
			}
		}
		v.decoded = v.notice + " Decoded here " + where + " by: " + v.dec.Name + "."
		v.l.postStatus(v.report())
	}
}

// ---------- clipboard ----------

var clip *winclip.Sync

func postStatus(s string) {
	statusText.Store(&s)
	pPostMessage.Call(hMain, wmStatus, 0, 0)
}

func startClipboard() {
	// Earlier versions kept pasted files here; nothing does any more.
	os.RemoveAll(filepath.Join(os.TempDir(), "Deskbridge", "Clipboard"))
	// Copy and paste is shared with the connection in front, and only
	// while this PC is the one in control of it.
	sharing := func() bool {
		l := cur.Load()
		return clipOn.Load() && (l == nil || l.inControl.Load())
	}
	c := &winclip.Sync{Enabled: sharing, Status: postStatus, Shown: dropShown, Offered: filesOffered, Sending: fileSending}
	if c.Start() {
		clip = c
	}
}

func receiver(l *link) {
	defer pPostMessage.Call(hMain, wmDisconnected, l.id, 0)
	type job struct {
		enc  byte
		data []byte
		r    proto.Rect
		done []byte // the message the data came in, if nothing else will look at it: handed back once drawn (see proto.Release)
	}
	jobs := make(chan job, 256)
	var wg sync.WaitGroup
	for i := 0; i < runtime.NumCPU(); i++ {
		go func() {
			for j := range jobs {
				l.fbMu.RLock()
				if l.fb != nil {
					proto.DecodeRect(j.enc, j.data, j.r, l.fb, l.fbW, l.fbH)
				}
				l.fbMu.RUnlock()
				proto.Release(j.done)
				wg.Done()
			}
		}()
	}
	defer close(jobs)
	var audio player
	defer audio.close()
	soundRate := 48000       // what MsgAudioFmt last said
	var unaac *mf.AACDecoder // decodes sound sent as AAC, once some has come
	defer func() {
		if unaac != nil {
			unaac.Close()
		}
	}()
	video := videoSink{l: l, host: l.name, restart: func() {
		select {
		case l.bulk <- [2][]byte{{proto.MsgVideoRestart}, nil}:
		case <-l.done:
		}
	}}
	defer func() {
		video.mu.Lock()
		video.gone = true
		video.close()
		video.mu.Unlock()
	}()
	// Video frames that say when they were captured are shown by the
	// presenter, each at its time.
	show := newPresenter(l, &video)
	defer show.Close()
	stamp, stamped := uint32(0), false // the capture time that came ahead of the next video frame
	timedFrames := 0                   // how many frames since the last end-of-frame went to the presenter
	tilesSince := false                // ordinary screen updates have arrived, over the video's part of the picture, since the last end-of-frame
	var videoPart proto.Rect           // the part of the picture the video last sent covers; empty before any has come
	var kept tilecache.Store           // pieces of picture the server said to keep, for it to refer to (see internal/tilecache)
	var missedAt time.Time             // when a piece referred to was last found missing
	// draw queues one area of ordinary screen update. Video still waiting
	// its turn goes under it, not over it, if the two overlap; where they
	// do not, the video keeps its timing.
	draw := func(r proto.Rect, enc byte, data, done []byte) {
		if videoPart.W == 0 || motion.Touches(r, videoPart) {
			show.Flush()
			tilesSince = true
		}
		l.touch(r)
		if l.ahead.Drew(r) {
			aheadTouch(l) // the answer to a guess is coming as picture: show the picture
		}
		areasTotal.Add(1)
		wg.Add(1)
		jobs <- job{enc, data, r, done}
	}
	peer := l.peer
	if peer != nil {
		defer peer.Close()
	}

	for {
		t, p, err := l.c.Read()
		if err != nil {
			return
		}
		l.heard.Store(time.Now().UnixNano())
		switch t {
		case proto.MsgSize:
			if len(p) < 8 {
				return
			}
			w, h := int(binary.LittleEndian.Uint32(p)), int(binary.LittleEndian.Uint32(p[4:]))
			if w <= 0 || h <= 0 || w > 65535 || h > 65535 {
				return
			}
			wg.Wait()
			show.Flush()
			l.fbMu.Lock()
			// A picture of this size already here (carried over from the
			// connection this one replaced) stays up until the new one
			// is drawn over it.
			if l.fb == nil || l.fbW != w || l.fbH != h {
				l.fb, l.fbW, l.fbH = make([]byte, w*h*4), w, h
			}
			l.fbMu.Unlock()
			l.ahead.Reset()
			l.touchAll()
			pPostMessage.Call(hMain, wmRemoteSize, l.id, 0)
		case proto.MsgRect:
			if len(p) < 9 {
				return
			}
			r, enc, data, _ := tilecache.ParseRect(p)
			draw(r, enc, data, p) // drawn once and never again: its memory can be used for a later message
		case proto.MsgRectStore:
			// An area to draw and to keep, for the server to refer to
			// when the same pixels are wanted again.
			r, enc, data, ok := kept.Stored(p)
			if !ok {
				return
			}
			draw(r, enc, data, nil) // kept, so not handed back
		case proto.MsgRectUse:
			// An area this PC was sent before and kept.
			r, enc, data, ok := kept.Use(p)
			if !ok {
				// It should be here and is not. The picture cannot be
				// trusted now: ask for all of it again (not more than
				// once in a while, should that not cure it).
				if time.Since(missedAt) > 5*time.Second {
					missedAt = time.Now()
					recorder.Note("repair: tab %q: a kept piece of picture was missing; asked for the whole picture again", l.name)
					sendSurely(l, proto.MsgRefresh, nil)
				}
				continue
			}
			reusedTotal.Add(1)
			draw(r, enc, data, nil)
		case proto.MsgCacheDrop:
			kept.Drop(p)
		case proto.MsgMove:
			// Part of the picture belongs somewhere else in it now (the
			// page was scrolled, a window dragged). Everything sent
			// before must be in place first.
			m, ok := proto.DecodeMove(p)
			if !ok {
				return
			}
			wg.Wait()
			show.Flush()
			l.fbMu.Lock()
			if l.fb != nil {
				proto.ApplyMove(l.fb, l.fbW, l.fbH, m)
			}
			l.fbMu.Unlock()
			l.touch(m.To())
			if l.ahead.Moved(m, time.Now()) {
				aheadTouch(l) // some of what was shown ahead is picture now
			}
			movesTotal.Add(1)
		case proto.MsgPreview:
			// A small, soft picture of the whole screen, ahead of the
			// exact one on a connection that may be slow: stretched over
			// everything, so that all of it is there to look at while
			// the exact picture arrives (see proto's preview.go).
			wg.Wait()
			show.Flush()
			l.fbMu.Lock()
			var err error
			if l.fb != nil {
				err = proto.DecodePreview(p, l.fb, l.fbW, l.fbH)
			}
			l.fbMu.Unlock()
			if err != nil {
				recorder.Note("tab %q: a preview could not be shown: %v", l.name, err)
			} else {
				recorder.Note("tab %q: a preview (%d KB) shown ahead of the whole picture", l.name, len(p)>>10)
				l.ahead.Reset()
				l.touchAll()
				if cur.Load() == l {
					pPostMessage.Call(hView, wmRepaint, 0, 0)
				}
			}
			proto.Release(p)
		case proto.MsgFeatures:
			if len(p) >= 1 {
				l.features.Store(uint32(p[0]))
			}
			if len(p) >= 2 && p[1]&proto.Feat2Clients != 0 {
				sayWhoIAm(l) // and it will say who is connected
			}
			if len(p) >= 2 && p[1]&proto.Feat2GameSize != 0 {
				l.gameSize.Store(true)
				pPostMessage.Call(hMain, wmGameSize, l.id, 0) // told what this connection is set to (see gamesize.go)
			}
		case proto.MsgClients:
			if list, ok := proto.DecodeClients(p); ok {
				l.clients.Store(&list)
				pPostMessage.Call(hMain, wmClients, l.id, 0)
			}
		case proto.MsgSession:
			if len(p) == 16 {
				var t resume.Token
				copy(t[:], p)
				l.token.Store(&t)
			}
		case proto.MsgResumed:
			if len(p) >= 1 && p[0] == 1 {
				recorder.Note("tab %q: carried on from the picture it had; only what changed is being sent", l.name)
			} else {
				recorder.Note("tab %q: the server no longer had its side of the picture; all of it is being sent", l.name)
			}
		case proto.MsgRecord:
			select {
			case l.record <- p:
			default:
			}
		case proto.MsgAsleep:
			if len(p) < 1 {
				continue
			}
			if p[0] == 0 {
				recorder.Note("tab %q: its server is sending again", l.name)
				continue
			}
			// The server has stopped sending and let its encoder go:
			// the decoder and everything kept for it can go too, and
			// the picture be put away (see sleep.go).
			wg.Wait()
			show.Flush()
			video.mu.Lock()
			video.close()
			video.mu.Unlock()
			kept.Drop(nil)
			videoPart = proto.Rect{}
			l.ahead.Reset()
			fellAsleep(l)
		case proto.MsgPong:
			l.pong.Store(true)
		case proto.MsgControl:
			if len(p) >= 1 && len(p) <= 200 {
				name := string(p[1:])
				l.controller.Store(&name)
				l.inControl.Store(p[0] == 1)
				pPostMessage.Call(hMain, wmControl, l.id, 0)
			}
		case proto.MsgLinkInfo:
			if len(p) >= 6 {
				l.linkKbit.Store(int64(binary.LittleEndian.Uint32(p)))
				l.linkMs.Store(int32(binary.LittleEndian.Uint16(p[4:])))
			}
		case proto.MsgHop:
			at := append([]byte(nil), p...)
			l.hop.Store(&at)
		case proto.MsgDirectOffer:
			select {
			case l.directOffer <- append([]byte(nil), p...):
			default:
			}
		case proto.MsgWakeInfo:
			if len(p) <= 6*wake.MaxAddresses {
				info := append([]byte(nil), p...)
				l.wakeInfo.Store(&info)
				l.canWake.Store(true)
				pPostMessage.Call(hMain, wmWakeInfo, l.id, 0)
			}
		case proto.MsgRelayInfo:
			if len(p) <= 400 {
				info := string(p)
				l.relayInfo.Store(&info)
				pPostMessage.Call(hMain, wmRelayInfo, l.id, 0)
			}
		case proto.MsgPointer:
			if len(p) >= 5 {
				l.pointer.Store(uint64(binary.LittleEndian.Uint16(p)) | uint64(binary.LittleEndian.Uint16(p[2:]))<<16 | uint64(p[4]&1)<<32)
				l.touchAll() // the pointer drawn over the picture has moved
				if cur.Load() == l && !l.inControl.Load() {
					pPostMessage.Call(hView, wmRepaint, 0, 0)
				}
			}
		case proto.MsgMonitors:
			if d := parseDisplays(p); d != nil {
				l.displays.Store(d)
				pPostMessage.Call(hMain, wmMonitors, l.id, 0)
			}
		case proto.MsgModes:
			if m := parseModes(p); m != nil {
				l.modes.Store(m)
				pPostMessage.Call(hMain, wmModes, l.id, 0)
			}
		case proto.MsgUpdateResult:
			select {
			case l.updateResult <- append([]byte(nil), p...):
			default:
			}
		case proto.MsgNotice:
			if len(p) < 2 || len(p) > 600 {
				continue
			}
			video.mu.Lock()
			switch p[0] {
			case proto.NoticeVideo:
				video.notice = string(p[1:])
			case proto.NoticeVersion:
				// A Steam Deck marks its version, as it takes a
				// different update (see update.go).
				v, deck := strings.CutSuffix(string(p[1:]), update.SteamOSMark)
				pi := false
				if !deck {
					v, pi = strings.CutSuffix(v, update.PiMark) // a Raspberry Pi marks its version too
				}
				nas := false
				if !deck && !pi {
					v, nas = strings.CutSuffix(v, update.QNAPMark) // and so does a QNAP NAS
				}
				bato := false
				if !deck && !pi && !nas {
					v, bato = strings.CutSuffix(v, update.BatoceraMark) // and a Raspberry Pi running Batocera
				}
				kin := false
				if !deck && !pi && !nas && !bato {
					v, kin = strings.CutSuffix(v, update.KindleMark) // and a Kindle
				}
				l.steamos.Store(deck || pi || nas || bato || kin)
				l.kin.Store(kin)
				l.pi.Store(pi)
				l.nas.Store(nas)
				l.bato.Store(bato)
				l.version.Store(&v)
				pPostMessage.Call(hMain, wmUpdateInfo, 0, 0)
			case proto.NoticeReplaced:
				l.replaced.Store(true)
			case proto.NoticeGeneral:
				l.postStatus(string(p[1:]))
			case proto.NoticeCapture:
				video.capture = string(p[1:])
				l.postStatus(video.report())
			}
			video.mu.Unlock()
		case proto.MsgStamp:
			if len(p) >= 4 {
				stamp, stamped = binary.LittleEndian.Uint32(p), true
			}
		case proto.MsgVideo:
			wg.Wait() // anything drawn before this frame must land first
			videoTotal.Add(1)
			if len(p) >= 12 {
				// The part of the picture it covers: all of it, unless
				// it says where it goes.
				part := proto.Rect{W: 1 << 16, H: 1 << 16}
				if p[0]&4 != 0 {
					part = proto.Rect{X: int(binary.LittleEndian.Uint16(p[8:])), Y: int(binary.LittleEndian.Uint16(p[10:])),
						W: int(binary.LittleEndian.Uint16(p[2:])), H: int(binary.LittleEndian.Uint16(p[4:]))}
				}
				if p[0]&2 != 0 && part != videoPart {
					// A new stream for another part of the picture. Frames
					// of the old one still waiting are shown now, so that
					// the redrawing of what only they covered, which
					// follows, lands on top of them.
					show.Flush()
				}
				videoPart = part
				if l.ahead.Covered(part) {
					aheadTouch(l)
				}
			}
			queuedNow.Store(int32(show.Waiting()))
			if stamped {
				stamped = false
				show.Add(stamp, p)
				timedFrames++
				continue
			}
			show.Flush()
			video.mu.Lock()
			video.handle(p)
			video.mu.Unlock()
			proto.Release(p)
		case proto.MsgFrameEnd:
			wg.Wait()
			l.ahead.FrameEnd()
			l.frames.Add(1)
			// A frame the presenter has is counted and put on the screen
			// by it, at its time. It is acknowledged now all the same:
			// the server needs to know what has arrived, not what has
			// been looked at.
			if timedFrames == 0 && cur.Load() == l { // only the connection in front is on show
				framesShown.Add(1)
				shownTotal.Add(1)
				pPostMessage.Call(hView, wmRepaint, 0, 0)
			}
			// The server is back to ordinary screen updates, and this
			// one redrew what the video had covered: the graphics card's
			// window over the picture has served its turn.
			if timedFrames == 0 && tilesSince {
				video.mu.Lock()
				wasOnCard := video.onCard
				video.onCard = false
				video.mu.Unlock()
				if wasOnCard {
					pPostMessage.Call(hMain, wmVideoShow, l.id, 0)
				}
			}
			timedFrames, tilesSince = 0, false
			select { // must not be dropped: the server waits for it
			case l.out <- [2][]byte{{proto.MsgAck}, nil}:
			case <-l.done:
				return
			}
		case proto.MsgCursor:
			if len(p) >= 2 {
				if h, _, _ := pLoadCursor.Call(0, uintptr(binary.LittleEndian.Uint16(p))); h != 0 {
					l.cursor.Store(h)
					if cur.Load() == l {
						pPostMessage.Call(hView, wmCursor, 0, 0)
					}
				}
			}
		case proto.MsgAudioFmt:
			if len(p) >= 4 {
				soundRate = int(binary.LittleEndian.Uint32(p))
				audio.open(uint32(soundRate))
			}
		case proto.MsgAudioAAC:
			if !audioOn.Load() || cur.Load() != l || aacBroken.Load() {
				continue // one PC's sound at a time
			}
			if unaac == nil {
				d, err := mf.NewAACDecoder(soundRate)
				if err != nil {
					recorder.Note("repair: tab %q: sound as AAC cannot be played here (%v); asked for it as recorded", l.name, err)
					aacBroken.Store(true)
					pPostMessage.Call(hMain, wmVideoCaps, 0, 0) // has every server told
					continue
				}
				unaac = d
				recorder.Note("tab %q: sound is arriving as AAC", l.name)
			}
			pcm, err := unaac.Decode(p)
			if err != nil {
				recorder.Note("repair: tab %q: decoding sound failed (%v); asked for it as recorded", l.name, err)
				aacBroken.Store(true)
				unaac.Close()
				unaac = nil
				pPostMessage.Call(hMain, wmVideoCaps, 0, 0)
				continue
			}
			if len(pcm) > 0 {
				audio.play(pcm)
				// As for sound that arrives as recorded (below), with the
				// time the encoder and decoder themselves take on top.
				ms := int32(audio.waiting()) + aacDelayMs
				soundDelay.Store(soundDelay.Load() + (ms-soundDelay.Load())/8)
				soundHeardAt.Store(time.Now().UnixNano())
			}
		case proto.MsgAudio:
			if audioOn.Load() && cur.Load() == l { // one PC's sound at a time
				audio.play(p) // (which copies it)
				// How long this sound will wait to be heard: video is
				// held back as long, to keep the two together.
				ms := int32(audio.waiting())
				soundDelay.Store(soundDelay.Load() + (ms-soundDelay.Load())/8)
				soundHeardAt.Store(time.Now().UnixNano())
			}
			proto.Release(p)
		default:
			if peer != nil && proto.IsClipMsg(t) {
				peer.Remote(t, p)
			}
		}
	}
}

// ---------- main window ----------

func mainProc(h, message, wParam, lParam uintptr) uintptr {
	if updateMessage(message, wParam) {
		return 0
	}
	switch message {
	case wmMonitors: // wParam: the connection whose list of displays arrived
		if tb := tabOfLink(wParam); tb != nil {
			requestDisplay(tb)
			if tb == active {
				showDisplays()
			}
		}
		return 0
	case wmModes: // wParam: the connection whose resolutions arrived
		if tb := tabOfLink(wParam); tb != nil {
			modesArrived(tb)
		}
		return 0
	case wmNewConnection:
		newConnection()
		refreshConnectButton()
		return 0
	case wmNameChanged:
		refreshConnectButton()
		return 0
	case wmSwitchTab:
		stepTab(wParam == 1)
		return 0
	case wmDropShown:
		dropConfirmed(uint32(wParam), lParam == 1)
		return 0
	case wmRelayInfo: // wParam: the connection whose server said how it is reached through the relay
		if tb := tabOfLink(wParam); tb != nil {
			relayInfoArrived(tb)
		}
		return 0
	case wmGameSize: // wParam: a connection whose server shows games at half size unless asked
		if tb := tabOfLink(wParam); tb != nil {
			sendGameSize(tb)
		}
		return 0
	case wmWakeLater:
		wakeLaterDue()
		return 0
	case wmWakeReport:
		wakeReported()
		return 0
	case wmWakeInfo: // wParam: the connection whose server said how it is woken
		if tb := tabOfLink(wParam); tb != nil {
			wakeInfoArrived(tb)
		}
		return 0
	case wmDirect:
		directReady()
		return 0
	case wmVideoShow:
		videoOnCard(wParam, lParam != 0)
		return 0
	case wmRecord:
		recordCollected()
		return 0
	case wmClients: // (the badge on its tab, and what pointing at it says)
		pInvalidateRect.Call(hTabs, 0, 0)
		placeTips()
		return 0
	case wmHome:
		if homeShown() {
			pInvalidateRect.Call(hView, 0, 0)
		}
		return 0
	case wmTransfer:
		transferChanged()
		return 0
	case wmControl: // wParam: the connection whose state of control changed
		if tb := tabOfLink(wParam); tb != nil {
			controlChanged(tb)
		}
		return 0
	}
	switch message {
	case wmSize:
		layout()
		if wParam != 1 { // not being minimised: if the picture was put to sleep while it was, wake it
			wakeFront()
		}
		return 0
	case wmEraseBkgnd:
		erasePane(wParam)
		return 1
	case wmDrawItem:
		if drawButton((*drawItem)(unsafe.Pointer(lParam))) {
			return 1
		}
	case wmCtlColorStatic, wmCtlColorEdit, wmCtlColorList:
		if r, ok := colourControl(message, wParam, lParam); ok {
			return r
		}
	case wmSettingChange, wmSysColorChange, wmThemeChanged, wmDwmColorChange:
		lookChanged()
	case wmGetDefID: // Enter in one of the pane's boxes connects
		return 0x534B<<16 | idConnect
	case wmCommand:
		id, code := int(wParam&0xFFFF), int(wParam>>16&0xFFFF)
		if code == 0 {
			buttonClicked(lParam)
		}
		switch {
		case id == idConnect && code == 0:
			connectClicked()
		case id == idName && code == 1: // CBN_SELCHANGE: a saved connection was picked
			computerPicked()
			// The list puts the name in the box after telling us; relabel
			// the Connect button once it has.
			pPostMessage.Call(hMain, wmNameChanged, 0, 0)
		case id == idName && code == 5: // CBN_EDITCHANGE: typing
			forgettable := uintptr(0)
			if findComputer(cleanName(getText(hName))) >= 0 {
				forgettable = 1
			}
			pEnableWindow.Call(hForget, forgettable)
			refreshConnectButton()
		case id == idResolution && code == 1: // CBN_SELCHANGE
			resolutionPicked()
		case id == idForget && code == 0:
			forgetComputer()
		case id == idSave && code == 0:
			saveConnection()
		case id == idMore && code == 0:
			moreMenu()
		case id == idTake && code == 0:
			takeControlClicked()
		case (id == idFPS || id == idQuality) && code == 1, // CBN_SELCHANGE
			(id == idAudio || id == idSleep || id == idRemember || id == idClipboard || id == idVideo || id == idFast) && code == 0:
			applySettings()
		case id == idUpdate && code == 0:
			startUpdate()
		case id == idCheck && code == 0:
			checkForUpdates()
		case id == idDiag && code == 0:
			saveDiagnostics()
		case id == idMonitor && code == 1: // CBN_SELCHANGE
			displayPicked()
		case id == idToggle && code == 0:
			collapsed = !collapsed
			layout()
			if cur.Load() != nil {
				pSetFocus.Call(hView)
			}
		}
		return 0
	case 0x00A0, 0x0231: // WM_NCMOUSEMOVE, WM_ENTERSIZEMOVE
		if !localKeys {
			localKeys = true
			releaseKeys()
		}
	case wmActivate:
		if wParam&0xFFFF == 0 {
			lastFocus, _, _ = pGetFocus.Call()
			releaseKeys()
			clear(keysDown) // their releases may go unseen while another window is in front
		}
	case wmSetFocus:
		// A plain window does not hand focus back to a child by itself.
		target := lastFocus
		if v, _, _ := pIsWindowVisible.Call(target); target == 0 || target == h || v == 0 {
			target = hName
			if cur.Load() != nil || collapsed {
				target = hView
			}
		}
		pSetFocus.Call(target)
		return 0
	case wmFullscreen:
		if cur.Load() != nil {
			toggleFullscreen()
		}
		return 0
	case wmRemoteSize:
		if l := cur.Load(); l != nil && l.id == wParam {
			refreshTitle()
			pInvalidateRect.Call(hView, 0, 0)
		}
		return 0
	case wmConnectDone:
		onConnectDone()
		return 0
	case wmVideoCaps:
		resendSettings() // tell the servers what we can decode
		if cur.Load() != nil {
			if note := videoNote(); note != "" {
				setStatus(strings.TrimSpace(note))
			}
		}
		return 0
	case wmVideoFailed: // wParam: the connection whose decoder gave up
		if tb := tabOfLink(wParam); tb != nil {
			if tb.opts.video {
				tb.opts.video = false
				if tb == active {
					setChecked(hVideo, false)
				}
				if i := findComputer(tb.target.name); i >= 0 && computers[i].hasOpts {
					computers[i].opts.video = false
				}
				sendSettings(tb.l)
				saveSettings()
			}
			if s := tb.l.status.Swap(nil); s != nil {
				setTabStatus(tb, *s)
			}
		}
		return 0
	case wmStatus:
		if wParam == 0 { // not about one connection: clipboard sharing, say
			if s := statusText.Swap(nil); s != nil && cur.Load() != nil {
				setStatus(*s)
			}
			return 0
		}
		if tb := tabOfLink(wParam); tb != nil {
			if s := tb.l.status.Swap(nil); s != nil {
				text := *s
				if strings.HasPrefix(text, "Connected to ") {
					text += videoNote() // e.g. that this PC lacks an H.265 decoder
				}
				setTabStatus(tb, text)
			}
		}
		return 0
	case wmDisconnected:
		onDisconnected(wParam)
		return 0
	case 0x0113: // WM_TIMER
		if wParam >= timerReconnectBase {
			reconnectTimer(wParam)
			return 0
		}
		if wParam == timerDropHint || wParam == timerDropPaste {
			dropTimer(wParam)
			return 0
		}
		if wParam == timerBarShow || wParam == timerBarHide || wParam == timerBarSlide {
			barTimer(wParam)
			return 0
		}
		if wParam == timerHome {
			homeRefresh()
			return 0
		}
		if wParam == timerTransfer {
			transferTick()
			return 0
		}
		thumbsTick()
		sleepTick()  // tabs that have been behind long enough go to sleep
		keepUpTick() // tell the server if this PC cannot show frames as fast as they come
		recordTick() // the second's line in the flight recorder
		if videoShown && cur.Load() == nil {
			hideVideo() // its connection has gone
		}
		// Otherwise the once-a-second tick behind the frame-rate readout.
		n := int(framesShown.Swap(0))
		if cur.Load() == nil {
			n = -1
		}
		measuredFPS = n
		// The signal bars, and the card under them if it is open, follow
		// what the server measures.
		if l := cur.Load(); l != nil {
			if level := qualityLevel(l); level != barsLevel {
				barsLevel = level
				pInvalidateRect.Call(hTabs, 0, 0)
			}
			if qualityShown {
				pInvalidateRect.Call(hLinkCard, 0, 0)
			}
		}
		return 0
	case wmDestroy:
		for _, tb := range tabs {
			keepThumb(tb.l, tb.target.name)
		}
		saveSettings()
		pPostQuitMessage.Call(0)
		return 0
	}
	r, _, _ := pDefWindowProc.Call(h, message, wParam, lParam)
	return r
}

func toggleFullscreen() {
	hideQuality()
	barReset() // the toolbar belongs to the mode being left
	h := hMain
	const gwlStyle = ^uintptr(15) // -16
	const swpFrameChanged, swpNoZOrder = 0x0020, 0x0004
	if !fullscreen {
		mon, _, _ := pMonitorFromWindow.Call(h, 2)
		mi := monitorInfo{size: 40}
		if r, _, _ := pGetMonitorInfo.Call(mon, uintptr(unsafe.Pointer(&mi))); r == 0 {
			return
		}
		savedStyle, _, _ = pGetWindowLongPtr.Call(h, gwlStyle)
		if savedStyle&wsMaximize != 0 {
			pShowWindow.Call(h, 9) // restore first so the normal size is what gets saved
		}
		pGetWindowRect.Call(h, uintptr(unsafe.Pointer(&savedRect)))
		fullscreen = true
		pSetWindowLongPtr.Call(h, gwlStyle, wsPopup|wsVisible|wsClipChildren)
		m := mi.monitor
		pSetWindowPos.Call(h, 0, uintptr(m.left), uintptr(m.top), uintptr(m.right-m.left), uintptr(m.bottom-m.top), swpFrameChanged|swpNoZOrder)
	} else {
		fullscreen = false
		pSetWindowLongPtr.Call(h, gwlStyle, (savedStyle|wsVisible)&^wsMaximize)
		r := savedRect
		pSetWindowPos.Call(h, 0, uintptr(r.left), uintptr(r.top), uintptr(r.right-r.left), uintptr(r.bottom-r.top), swpFrameChanged|swpNoZOrder)
		if savedStyle&wsMaximize != 0 {
			pShowWindow.Call(h, 3)
		}
	}
	barSlide = sc(tabsHeight)
	layout()
	pSetFocus.Call(hView)
	if fullscreen && barPinned {
		showBar(true)
	}
}

// ---------- remote view ----------

// destRect is where the remote screen is drawn inside the view: as large as
// fits, same aspect ratio, centred.
func destRect() (dx, dy, dw, dh, rw, rh int) {
	var rc rect
	pGetClientRect.Call(hView, uintptr(unsafe.Pointer(&rc)))
	cw, ch := int(rc.right), int(rc.bottom)
	if l := cur.Load(); l != nil {
		l.fbMu.RLock()
		rw, rh = l.fbW, l.fbH
		l.fbMu.RUnlock()
	} else if active != nil && active.held != nil {
		rw, rh = active.held.w, active.held.h // a reconnecting tab goes on showing the picture it had
	}
	if rw == 0 || rh == 0 || cw == 0 || ch == 0 {
		return 0, 0, 0, 0, rw, rh
	}
	dw, dh = cw, cw*rh/rw
	if dh > ch {
		dw, dh = ch*rw/rh, ch
	}
	return (cw - dw) / 2, (ch - dh) / 2, dw, dh, rw, rh
}

func remotePoint(lParam uintptr) (x, y int, ok bool) {
	return remoteAt(int(int16(lParam)), int(int16(lParam>>16)))
}

// remoteAt turns a position in the view into one on the remote screen.
func remoteAt(cx, cy int) (x, y int, ok bool) {
	dx, dy, dw, dh, rw, rh := destRect()
	if dw == 0 || dh == 0 {
		return 0, 0, false
	}
	x = min(max((cx-dx)*rw/dw, 0), rw-1)
	y = min(max((cy-dy)*rh/dh, 0), rh-1)
	return x, y, true
}

func xy(x, y int) []byte {
	b := binary.LittleEndian.AppendUint16(nil, uint16(x))
	return binary.LittleEndian.AppendUint16(b, uint16(y))
}

func viewProc(h, message, wParam, lParam uintptr) uintptr {
	button := func(b byte, down bool) uintptr {
		if down {
			pSetFocus.Call(h)
		}
		if x, y, ok := remotePoint(lParam); ok {
			d := byte(0)
			if down {
				d = 1
				pSetCapture.Call(h)
			} else {
				pReleaseCapture.Call()
			}
			queue(proto.MsgMouseBtn, append([]byte{b, d}, xy(x, y)...))
		}
		return 0
	}
	switch message {
	case wmMouseMove, wmLButtonDown, wmRButtonUp, wmMouseWheel:
		if homeMouse(message, wParam, lParam) {
			return 0
		}
		if message == wmLButtonDown {
			hideQuality()
		}
	}
	switch message {
	case wmPaint:
		paint(h)
		return 0
	case wmEraseBkgnd:
		return 1
	case wmSize:
		// The picture is scaled to fit, so a new size means all of it
		// must be drawn again. Left to itself Windows keeps what is on
		// screen and asks only for the newly uncovered part, which leaves
		// two scales side by side until the next frame happens to arrive.
		pInvalidateRect.Call(h, 0, 0)
		return 0
	case wmKillFocus:
		releaseKeys()
		return 0
	case wmMouseMove:
		localKeys = false
		if fullscreen {
			barPointer(int(int16(lParam)), int(int16(lParam>>16)))
		}
		if x, y, ok := remotePoint(lParam); ok {
			pointerX, pointerY = x, y
			queue(proto.MsgMouseMove, xy(x, y))
		}
		return 0
	case 0x0113: // WM_TIMER
		if wParam == timerAhead {
			aheadTick()
			return 0
		}
	case wmLButtonDown:
		return button(0, true)
	case wmLButtonUp:
		return button(0, false)
	case wmRButtonDown:
		return button(1, true)
	case wmRButtonUp:
		return button(1, false)
	case wmMButtonDown:
		return button(2, true)
	case wmMButtonUp:
		return button(2, false)
	case wmXButtonDown, wmXButtonUp:
		b := byte(3)
		if (wParam>>16)&0xFFFF == 2 {
			b = 4
		}
		button(b, message == wmXButtonDown)
		return 1
	case wmMouseWheel, wmMouseHWheel:
		p := binary.LittleEndian.AppendUint16(nil, uint16(wParam>>16))
		if message == wmMouseHWheel {
			p = append(p, 1)
		} else {
			p = append(p, 0)
		}
		queue(proto.MsgWheel, p)
		if message == wmMouseWheel {
			aheadWheel(int(int16(wParam >> 16))) // shown at once, where it can be (see scrollahead.go)
		}
		return 0
	case wmSetCursor:
		if l := cur.Load(); lParam&0xFFFF == 1 && l != nil { // HTCLIENT
			pSetCursor.Call(l.cursor.Load())
			return 1
		}
	case wmCursor:
		var pt [2]int32
		pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
		pScreenToClient.Call(h, uintptr(unsafe.Pointer(&pt)))
		var rc rect
		pGetClientRect.Call(h, uintptr(unsafe.Pointer(&rc)))
		if fg, _, _ := pGetForegroundWindow.Call(); fg == hMain && pt[0] >= 0 && pt[1] >= 0 && pt[0] < rc.right && pt[1] < rc.bottom {
			if l := cur.Load(); l != nil {
				pSetCursor.Call(l.cursor.Load())
			}
		}
		return 0
	case wmRepaint:
		repaintChanged(h) // only the part of the picture that changed (see changed.go)
		return 0
	}
	r, _, _ := pDefWindowProc.Call(h, message, wParam, lParam)
	return r
}

func paint(h uintptr) {
	began := time.Now()
	defer func() { paintNanos.Add(int64(time.Since(began))) }()
	var ps paintStruct
	hdc, _, _ := pBeginPaint.Call(h, uintptr(unsafe.Pointer(&ps)))
	defer pEndPaint.Call(h, uintptr(unsafe.Pointer(&ps)))
	var rc rect
	pGetClientRect.Call(h, uintptr(unsafe.Pointer(&rc)))
	cw, ch := int(rc.right), int(rc.bottom)
	if homeShown() {
		paintHome(hdc, cw, ch)
		return
	}
	dx, dy, dw, dh, _, _ := destRect()
	const blackness = 0x42
	if dw == 0 || dh == 0 {
		pPatBlt.Call(hdc, 0, 0, uintptr(cw), uintptr(ch), blackness)
		text := "Not connected"
		if cur.Load() != nil {
			text = "Waiting for the remote screen..."
		} else if active != nil && active.viewNote != "" {
			text = active.viewNote
		}
		old, _, _ := pSelectObject.Call(hdc, hFont)
		pSetBkMode.Call(hdc, 1)
		pSetTextColor.Call(hdc, 0x00909090)
		pDrawText.Call(hdc, uintptr(unsafe.Pointer(u16ptr(text))), ^uintptr(0), uintptr(unsafe.Pointer(&rc)), 0x25) // centred, single line
		pSelectObject.Call(hdc, old)
		return
	}
	if dx > 0 {
		pPatBlt.Call(hdc, 0, 0, uintptr(dx), uintptr(ch), blackness)
		pPatBlt.Call(hdc, uintptr(dx+dw), 0, uintptr(cw-dx-dw), uintptr(ch), blackness)
	}
	if dy > 0 {
		pPatBlt.Call(hdc, 0, 0, uintptr(cw), uintptr(dy), blackness)
		pPatBlt.Call(hdc, 0, uintptr(dy+dh), uintptr(cw), uintptr(ch-dy-dh), blackness)
	}
	l := cur.Load()
	if l == nil {
		if active != nil && active.held != nil {
			paintHeld(hdc, active.held, dx, dy, dw, dh, active.viewNote, &rc)
		}
		return
	}
	l.fbMu.Lock()
	defer l.fbMu.Unlock()
	fb, fbW, fbH := l.fb, l.fbW, l.fbH
	if fb == nil {
		return
	}
	bi := bitmapInfoHeader{Size: 40, Width: int32(fbW), Height: -int32(fbH), Planes: 1, BitCount: 32}
	if dw == fbW && dh == fbH {
		pSetStretchBltMode.Call(hdc, 3) // COLORONCOLOR
	} else {
		pSetStretchBltMode.Call(hdc, 4) // HALFTONE: smooth scaling
		pSetBrushOrgEx.Call(hdc, 0, 0, 0)
	}
	// (With scrolling shown ahead of the remote PC's answer, the part of
	// the picture that scrolls is drawn moved: see scrollahead.go.)
	if !paintAhead(hdc, l, fb, fbW, fbH, dx, dy, dw, dh, &bi) {
		pStretchDIBits.Call(hdc, uintptr(dx), uintptr(dy), uintptr(dw), uintptr(dh),
			0, 0, uintptr(fbW), uintptr(fbH),
			uintptr(unsafe.Pointer(&fb[0])), uintptr(unsafe.Pointer(&bi)), 0, 0x00CC0020)
	}
	// While another PC is in control, the picture alone does not show
	// where its pointer is: draw it.
	if at := l.pointer.Load(); !l.inControl.Load() && at>>32&1 != 0 {
		px, py := int(at&0xFFFF), int(at>>16&0xFFFF)
		pDrawIconEx.Call(hdc, uintptr(dx+px*dw/fbW), uintptr(dy+py*dh/fbH), l.cursor.Load(), 0, 0, 0, 0, 3) // DI_NORMAL
	}
}

// ---------- keyboard ----------

func sendKey(k kbdllHook, up bool) {
	// Windows reports a few keys to keyboard hooks with scan-code details
	// that do not replay correctly on the other side:
	//  - Right Shift and Num Lock arrive flagged "extended" although their
	//    real scan codes are not; replayed that way they are ignored.
	//  - Pause shares Num Lock's scan code, so it is sent by key code.
	scan, extended := uint16(k.scan), k.flags&0x01 != 0
	switch k.vk {
	case 0xA1, 0x90: // VK_RSHIFT, VK_NUMLOCK
		extended = false
	case 0x13: // VK_PAUSE
		scan, extended = 0, false
	}
	p := binary.LittleEndian.AppendUint16(nil, uint16(k.vk))
	p = binary.LittleEndian.AppendUint16(p, scan)
	var f byte
	if extended {
		f |= 1
	}
	if up {
		f |= 2
	}
	queue(proto.MsgKey, append(p, f))
}

// releaseKeys lifts every key the remote PC thinks is held, so nothing gets
// stuck down when the remote view loses the keyboard.
func releaseKeys() {
	for id, k := range pressed {
		sendKey(k, true)
		delete(pressed, id)
	}
}

// keyboardHook forwards keys only while connected, this window is in front,
// the remote view (not the settings pane) has the keyboard, and the pointer
// is not on the window frame.
func keyboardHook(nCode, wParam, lParam uintptr) uintptr {
	if int32(nCode) != 0 {
		r, _, _ := pCallNextHookEx.Call(0, nCode, wParam, lParam)
		return r
	}
	k := *(*kbdllHook)(unsafe.Pointer(lParam))
	up := k.flags&0x80 != 0
	id := k.vk | (k.flags&1)<<16
	if up {
		delete(keysDown, k.vk)
	} else {
		keysDown[k.vk] = true
	}

	// A key belongs to whichever PC saw it go down. If this PC saw the
	// press (say Shift held while dragging the window), it must also see
	// the release, even if the remote view has the keyboard by then;
	// otherwise the key stays stuck down here.
	if localDown[id] && !up {
		// Still physically held (auto-repeat), or a stale entry?
		if st, _, _ := pGetAsyncKeyState.Call(uintptr(k.vk)); st&0x8000 == 0 {
			delete(localDown, id)
		}
	}
	forward := false
	if hView != 0 && cur.Load() != nil && !localKeys && !localDown[id] {
		fg, _, _ := pGetForegroundWindow.Call()
		focus, _, _ := pGetFocus.Call()
		forward = fg == hMain && focus == hView
	}
	if _, remote := pressed[id]; up && !remote && !swallowing[k.vk] {
		forward = false // a release we never sent the press for
	}
	if !forward {
		if up {
			delete(localDown, id)
		} else {
			localDown[id] = true
		}
		r, _, _ := pCallNextHookEx.Call(0, nCode, wParam, lParam)
		return r
	}

	const vkReturn, vkEnd, vkLCtrl, vkRCtrl, vkLAlt, vkRAlt = 0x0D, 0x23, 0xA2, 0xA3, 0xA4, 0xA5
	// Whether any of these keys is down. Switching tabs lifts the keys
	// held on the PC being left, so this goes by the keyboard itself: then
	// Ctrl+Alt can stay down while stepping through several tabs.
	held := func(vks ...uint32) bool {
		for _, v := range vks {
			if keysDown[v] {
				return true
			}
		}
		return false
	}
	// Our own shortcuts, all with Ctrl+Alt held. The key's press and
	// release are both kept from the remote PC.
	const vkPageUp, vkPageDown = 0x21, 0x22
	if k.vk == vkEnd || k.vk == vkReturn || k.vk == vkPageUp || k.vk == vkPageDown {
		if !up && held(vkLCtrl, vkRCtrl) && held(vkLAlt, vkRAlt) {
			if !swallowing[k.vk] {
				swallowing[k.vk] = true
				switch k.vk {
				case vkEnd:
					// Stands in for Ctrl+Alt+Del, which Windows always
					// keeps for this PC.
					queue(proto.MsgAction, []byte{proto.ActionCtrlAltDel})
				case vkReturn:
					pPostMessage.Call(hMain, wmFullscreen, 0, 0)
				case vkPageDown:
					pPostMessage.Call(hMain, wmSwitchTab, 1, 0) // the next tab
				case vkPageUp:
					pPostMessage.Call(hMain, wmSwitchTab, 0, 0) // the previous tab
				}
			}
			return 1
		}
		if up && swallowing[k.vk] {
			delete(swallowing, k.vk)
			return 1
		}
	}
	if up {
		delete(pressed, id)
	} else {
		pressed[id] = k
	}
	sendKey(k, up)
	return 1
}

// ---------- audio ----------

type waveFormatEx struct {
	FormatTag      uint16
	Channels       uint16
	SamplesPerSec  uint32
	AvgBytesPerSec uint32
	BlockAlign     uint16
	BitsPerSample  uint16
	Size           uint16
}

type waveHdr struct {
	data          *byte
	bufferLength  uint32
	bytesRecorded uint32
	user          uintptr
	flags         uint32
	loops         uint32
	next          uintptr
	reserved      uintptr
}

const (
	audioBufs    = 24
	audioBufSize = 9600 // 50 ms at 48 kHz stereo 16-bit
)

// player feeds PCM to the default output device through a small ring of
// buffers. If the ring is full the network is ahead of playback and the
// packet is dropped, which keeps the delay bounded.
type player struct {
	rate   uint32
	handle uintptr
	hdrs   []waveHdr
	data   []byte
	queued []bool
}

func (p *player) close() {
	if p.handle != 0 {
		pWaveOutReset.Call(p.handle)
		pWaveOutClose.Call(p.handle)
		p.handle = 0
	}
}

func (p *player) open(rate uint32) {
	p.close()
	wf := waveFormatEx{FormatTag: 1, Channels: 2, SamplesPerSec: rate, AvgBytesPerSec: rate * 4, BlockAlign: 4, BitsPerSample: 16}
	var h uintptr
	// WAVE_MAPPER = (UINT)-1
	if r, _, _ := pWaveOutOpen.Call(uintptr(unsafe.Pointer(&h)), 0xFFFFFFFF, uintptr(unsafe.Pointer(&wf)), 0, 0, 0); r != 0 {
		return
	}
	p.handle, p.rate = h, rate
	p.hdrs = make([]waveHdr, audioBufs)
	p.data = make([]byte, audioBufs*audioBufSize)
	p.queued = make([]bool, audioBufs)
	for i := range p.hdrs {
		p.hdrs[i].data = &p.data[i*audioBufSize]
		p.hdrs[i].bufferLength = audioBufSize
		pWaveOutPrepareHeader.Call(h, uintptr(unsafe.Pointer(&p.hdrs[i])), unsafe.Sizeof(p.hdrs[i]))
	}
}

// free returns an idle buffer index, or -1, and how many are still playing.
func (p *player) free() (idx, busy int) {
	idx = -1
	for i := range p.hdrs {
		if p.queued[i] && atomic.LoadUint32(&p.hdrs[i].flags)&1 != 0 { // WHDR_DONE
			p.queued[i] = false
		}
		if p.queued[i] {
			busy++
		} else if idx < 0 {
			idx = i
		}
	}
	return idx, busy
}

// waiting is how much sound is queued and not yet played, in milliseconds.
func (p *player) waiting() int {
	if p.handle == 0 || p.rate == 0 {
		return 0
	}
	bytes := 0
	for i := range p.hdrs {
		if p.queued[i] && atomic.LoadUint32(&p.hdrs[i].flags)&1 == 0 { // not WHDR_DONE
			bytes += int(p.hdrs[i].bufferLength)
		}
	}
	return bytes * 1000 / (int(p.rate) * 4)
}

func (p *player) write(i int, pcm []byte) {
	copy(p.data[i*audioBufSize:(i+1)*audioBufSize], pcm)
	p.hdrs[i].bufferLength = uint32(len(pcm))
	p.queued[i] = true
	if r, _, _ := pWaveOutWrite.Call(p.handle, uintptr(unsafe.Pointer(&p.hdrs[i])), unsafe.Sizeof(p.hdrs[i])); r != 0 {
		p.queued[i] = false
	}
}

func (p *player) play(pcm []byte) {
	if p.handle == 0 {
		return
	}
	pcm = pcm[:len(pcm)&^3]
	if _, busy := p.free(); busy == 0 {
		// Starting from silence: lead with 50 ms of quiet so ordinary
		// network jitter does not cause crackles.
		if i, _ := p.free(); i >= 0 {
			p.write(i, make([]byte, audioBufSize))
		}
	} else if busy > audioBufs-8 {
		return
	}
	for len(pcm) > 0 {
		i, _ := p.free()
		if i < 0 {
			return
		}
		n := min(len(pcm), audioBufSize)
		p.write(i, pcm[:n])
		pcm = pcm[n:]
	}
}
