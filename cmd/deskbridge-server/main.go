//go:build windows

// deskbridge-server shares the signed-in Windows desktop (screen, mouse,
// keyboard, audio) with deskbridge-client over the local network.
package main

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"deskbridge/internal/focus"
	"deskbridge/internal/wic"
	"encoding/binary"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"deskbridge/internal/aac"
	"deskbridge/internal/direct"
	"deskbridge/internal/guard"
	"deskbridge/internal/mf"
	"deskbridge/internal/motion"
	"deskbridge/internal/pace"
	"deskbridge/internal/proto"
	"deskbridge/internal/recorder"
	"deskbridge/internal/resume"
	"deskbridge/internal/tilecache"
	"deskbridge/internal/wake"
	"deskbridge/internal/winclip"
)

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	gdi32    = syscall.NewLazyDLL("gdi32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	ole32    = syscall.NewLazyDLL("ole32.dll")

	pSetDpiCtx        = user32.NewProc("SetProcessDpiAwarenessContext")
	pGetSystemMetrics = user32.NewProc("GetSystemMetrics")
	pEnumMonitors     = user32.NewProc("EnumDisplayMonitors")
	pGetMonitorInfo   = user32.NewProc("GetMonitorInfoW")
	pLockWorkStation  = user32.NewProc("LockWorkStation")
	pExitWindowsEx    = user32.NewProc("ExitWindowsEx")
	pGetDC            = user32.NewProc("GetDC")
	pReleaseDC        = user32.NewProc("ReleaseDC")
	pSendInput        = user32.NewProc("SendInput")
	pGetCursorInfo    = user32.NewProc("GetCursorInfo")
	pLoadCursor       = user32.NewProc("LoadCursorW")
	pOpenInputDesktop = user32.NewProc("OpenInputDesktop")
	pGetThreadDesktop = user32.NewProc("GetThreadDesktop")
	pSetThreadDesktop = user32.NewProc("SetThreadDesktop")
	pCloseDesktop     = user32.NewProc("CloseDesktop")
	pGetUserObjInfo   = user32.NewProc("GetUserObjectInformationW")

	pCreateCompatibleDC = gdi32.NewProc("CreateCompatibleDC")
	pCreateDIBSection   = gdi32.NewProc("CreateDIBSection")
	pSelectObject       = gdi32.NewProc("SelectObject")
	pDeleteObject       = gdi32.NewProc("DeleteObject")
	pDeleteDC           = gdi32.NewProc("DeleteDC")
	pBitBlt             = gdi32.NewProc("BitBlt")
	pGdiFlush           = gdi32.NewProc("GdiFlush")

	pSetThreadExecutionState = kernel32.NewProc("SetThreadExecutionState")
	pGetCurrentThreadId      = kernel32.NewProc("GetCurrentThreadId")

	pCoInitializeEx   = ole32.NewProc("CoInitializeEx")
	pCoCreateInstance = ole32.NewProc("CoCreateInstance")
	pCoTaskMemFree    = ole32.NewProc("CoTaskMemFree")
)

var (
	flagPort    = flag.String("port", proto.DefaultPort, "TCP port to listen on")
	flagPass    = flag.String("password", "", "password (default: generated and saved next to the exe)")
	flagQuality = flag.Int("quality", 85, "JPEG quality for photo/video areas (1-100)")
	flagFPS     = flag.Int("fps", 30, "maximum frames per second")
	flagNoAudio = flag.Bool("noaudio", false, "do not send audio")
	flagSleep   = flag.Bool("allowsleep", false, "let the PC go to sleep while the server runs")
)

const passwordFile = "deskbridge-password.txt"

// workerMode is set when the service started this process (no console).
var workerMode bool

type session struct {
	c           *proto.Conn
	began       time.Time      // what video frames' capture times are counted from
	gpuVideo    atomic.Bool    // the client asked for video made without leaving the graphics card (see gpuvideo.go)
	again       func(net.Conn) // serves another connection from the same client (see direct.go)
	directBusy  atomic.Bool    // a direct connection is being arranged
	directTries atomic.Int32   // how many have been asked for
	pending     atomic.Int32
	link        pace.Meter   // how much the connection carries, learned from acknowledgements
	fps         atomic.Int32 // these three can be changed live by the client
	quality     atomic.Int32
	audioOn     atomic.Bool
	clipOn      atomic.Bool
	videoOn     atomic.Bool   // client wants motion sent as video
	codecs      atomic.Uint32 // which video codecs the client can decode
	restart     atomic.Bool   // the client asked for a fresh video stream
	fastCapture atomic.Bool
	can         atomic.Uint32              // what the client understands beyond the basics (the proto.Can values)
	asleep      atomic.Bool                // the client asked not to be sent the screen for now (nobody is looking at its tab)
	refresh     atomic.Bool                // the client asked for the whole picture again
	beat        recorder.Stall             // the screen loop says it is alive (see vitals.go)
	tag         string                     // what this connection is called in the record: c1, c2...
	far         bool                       // it comes from across the internet (through the relay, or directly): the link may be slow
	inputAt     atomic.Int64               // when the person at the client last typed, clicked or turned the wheel (UnixNano)
	nudge       chan struct{}              // wakes the screen loop when they do (see pace.Rest)
	toldPower   atomic.Int32               // the battery limit the client was last told of (see vitals.go)
	road        *direct.Stats              // on a direct connection, how its packets are faring
	token       resume.Token               // what the client comes back with if the connection drops (see internal/resume)
	ask         atomic.Pointer[resume.Ask] // it has come back, and asks to carry on from an earlier connection's picture
	bye         atomic.Bool                // it closed the connection on purpose
	settled     atomic.Bool                // its settings have arrived
	keepUp      atomic.Int32               // the most frames a second it says it can show just now; 0 for no such limit
	monitor     atomic.Int32               // which display to show; -1 for all of them
	heard       atomic.Int64               // when anything last arrived from the client
	pinged      atomic.Bool                // the client sends pings, so silence means it is gone
	update      updateReceiver             // used only by the input goroutine
	done        chan struct{}
	once        sync.Once

	remote string // the client's address, for messages
	// What the client has said of itself (proto.MsgIAm): a number it
	// made up when it started, and its PC's name. Guarded by sessMu.
	instance   [8]byte
	clientName string
	peer       clipPeer // its side of copy and paste

	// The part of the desktop this client is shown (one display, or all
	// of them), in desktop coordinates. Its mouse positions are relative
	// to it.
	regionX, regionY, regionW, regionH atomic.Int32
	device                             atomic.Pointer[string] // the display it is shown; "" for all displays

	// What it is holding down, so it can be let go if control moves on.
	focus        focus.Tracker // where the client's person is looking: sent first (see internal/focus)
	heldMu       sync.Mutex
	heldKeys     map[uint32]keybdInput
	heldButtons  uint32
	lastX, lastY int
}

func (s *session) close() {
	s.once.Do(func() { close(s.done); s.c.Close() })
}

func (s *session) closed() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

var (
	// allowSleep starts from the -allowsleep flag; a client can change it,
	// and the choice then holds until the server restarts.
	allowSleep atomic.Bool
)

func main() {
	if len(os.Args) > 1 {
		for _, a := range os.Args[2:] {
			quiet = quiet || a == "quiet"
		}
		switch os.Args[1] {
		case "install", "uninstall":
			if os.Args[1] == "install" {
				install()
			} else {
				uninstall()
			}
			if quiet && !installOK {
				os.Exit(1)
			}
			return
		case "service":
			runService()
			return
		case wic.SelfTestArg:
			// Try Windows' JPEG codec out and say how it went (see fastjpeg.go).
			os.Exit(wic.SelfTest())
		case "cliphelper":
			runClipHelper(os.Args[2:])
			return
		case "worker":
			workerMode = true
			os.Args = append(os.Args[:1], os.Args[2:]...)
			logToFile()
		}
	}
	flag.Parse()
	// Collect garbage sooner than Go's habit, so that less memory is held
	// between one tidying and the next.
	debug.SetGCPercent(50)
	go tryFastJPEG()
	runtime.LockOSThread()
	pSetDpiCtx.Call(^uintptr(3)) // per-monitor v2: capture and inject in real pixels

	password := *flagPass
	if password == "" {
		password = loadOrCreatePassword()
	}
	key := proto.DeriveKey(password)
	cfg, err := proto.NewServerTLS()
	if err != nil {
		fatal(err)
	}
	ln, err := net.Listen("tcp", ":"+*flagPort)
	if err != nil {
		fatal(err)
	}
	allowSleep.Store(*flagSleep)
	go powerLoop()
	startClipboard()
	startRelay(func(nc net.Conn) { serve(nc, cfg, key) })
	if workerMode {
		go armWake()
		log.Printf("worker %s listening on port %s", proto.Version, *flagPort)
		for {
			nc, err := ln.Accept()
			if err != nil {
				fatal(err)
			}
			go serve(nc, cfg, key)
		}
	}

	host, _ := os.Hostname()
	fmt.Println("Deskbridge server", proto.Version, "is running.")
	fmt.Println()
	fmt.Println("  Connect to:", host)
	for _, ip := range localIPs() {
		fmt.Println("          or:", ip)
	}
	fmt.Println("  Port:      ", *flagPort)
	fmt.Println("  Password:  ", password)
	fmt.Println()
	fmt.Println("Leave this window open. Close it to stop sharing.")
	fmt.Println()

	for {
		nc, err := ln.Accept()
		if err != nil {
			fatal(err)
		}
		go serve(nc, cfg, key)
	}
}

// powerLoop keeps the PC from idling to sleep so it stays reachable, and
// keeps the display on only while someone is connected.
func powerLoop() {
	runtime.LockOSThread()
	last := uintptr(0)
	for {
		want := uintptr(0x80000000) // ES_CONTINUOUS alone: no requirements
		if !allowSleep.Load() {
			want |= 0x1 // ES_SYSTEM_REQUIRED
			if connected() {
				want |= 0x2 // ES_DISPLAY_REQUIRED
			}
		}
		if want != last {
			pSetThreadExecutionState.Call(want)
			last = want
		}
		readPower()
		time.Sleep(time.Second)
	}
}

func fatal(err error) {
	if workerMode {
		log.Print("fatal: ", err)
		os.Exit(1)
	}
	fmt.Println("Error:", err)
	fmt.Println("Press Enter to exit.")
	fmt.Scanln()
	os.Exit(1)
}

func loadOrCreatePassword() string {
	exe, _ := os.Executable()
	return loadOrCreatePasswordAt(filepath.Join(filepath.Dir(exe), passwordFile))
}

func loadOrCreatePasswordAt(path string) string {
	if b, err := os.ReadFile(path); err == nil {
		if p := strings.TrimSpace(string(b)); p != "" {
			return p
		}
	}
	const alphabet = "abcdefghjkmnpqrstuvwxyz23456789"
	raw := make([]byte, 12)
	rand.Read(raw)
	var sb strings.Builder
	for i, b := range raw {
		if i > 0 && i%4 == 0 {
			sb.WriteByte('-')
		}
		sb.WriteByte(alphabet[int(b)%len(alphabet)])
	}
	if err := os.WriteFile(path, []byte(sb.String()+"\r\n"), 0600); err != nil {
		fmt.Println("Note: could not save the password file, so a new password will be made next time:", err)
	}
	return sb.String()
}

func localIPs() []string {
	var out []string
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() {
			out = append(out, n.IP.String())
		}
	}
	return out
}

var logins guard.Guard

func serve(nc net.Conn, cfg *tls.Config, key []byte) {
	remote := nc.RemoteAddr().String()
	if tc, ok := nc.(*net.TCPConn); ok {
		tc.SetNoDelay(true)
	}
	// The password check, with guessing limited (see internal/guard).
	tc, role, err := logins.Handshake(nc, cfg, key)
	if err != nil {
		nc.Close()
		return
	}
	// A client's connection through the relay may be several acting as
	// one (see internal/bundle): an extra one is kept for its main one,
	// and the main one gathers those kept for it.
	var lanesFrom net.Conn = nc
	switch role {
	case proto.RoleLane:
		bundles.Park(tc)
		tc.Close()
		return
	case proto.RoleBundle:
		taken, err := bundles.Claim(tc)
		if err != nil {
			tc.Close()
			return
		}
		lanesFrom = taken
	}
	if role == proto.RoleMaintenance {
		serveMaintenance(tc, remote)
		return
	}
	s := &session{c: proto.NewConn(tc), done: make(chan struct{}), remote: hostOf(remote), began: time.Now()}
	s.tag = fmt.Sprintf("c%d", sessionCount.Add(1))
	s.nudge = make(chan struct{}, 1)
	s.token = resume.NewToken()
	// A direct connection across the internet can carry lanes (see
	// proto's lanes.go): take up the ones the client opened, before
	// anything else is sent.
	if _, relayed := nc.(farConn); relayed {
		s.far = true
	}
	if direct.HasLanes(lanesFrom) {
		s.far = true
		ids := direct.TakeLanes(s.c, lanesFrom)
		if st, ok := nc.(interface{ Stats() *direct.Stats }); ok {
			s.road = st.Stats()
		}
		how := "a direct connection"
		if role == proto.RoleBundle {
			how = "a connection through the relay"
		} else if v, ok := nc.(interface{ ViaHop() bool }); ok && v.ViaHop() {
			how = "a connection by way of the relay's UDP hop"
		}
		s.note("%s, with %d lanes beside the main stream", how, len(ids))
	}
	s.again = func(nc net.Conn) { serve(nc, cfg, key) }
	s.fps.Store(int32(*flagFPS))
	s.quality.Store(int32(*flagQuality))
	s.audioOn.Store(true)
	s.clipOn.Store(true)
	s.fastCapture.Store(true)
	s.peer = clipAttach(s)
	// It joins whoever is connected already (see control.go) and is told
	// whether it is in control before anything else is sent.
	addSession(s)
	log.Printf("%s: connected", remote)
	s.note("connected")
	s.c.Send(proto.MsgFeatures, false, []byte{proto.FeatSleep | proto.FeatRefresh | proto.FeatRecord | proto.FeatResume | proto.FeatLanes | proto.FeatHop | proto.FeatBundle,
		proto.Feat2Clients})
	s.c.Send(proto.MsgSession, false, s.token[:])
	s.c.Send(proto.MsgRelayInfo, true, relayInfo())
	s.c.Send(proto.MsgWakeInfo, true, wake.Encode(wake.LocalAddresses()))

	go videoLoop(s)
	go watch(s)
	if !*flagNoAudio {
		go audioLoop(s)
	}
	inputLoop(s, s.peer)
	s.close()
	s.peer.Close()
	removeSession(s)
	restoreResolutionsLater()
	log.Printf("%s: disconnected", remote)
	s.note("disconnected")
	releaseMemory() // its pictures of the screen, tens of megabytes, go back to Windows now
}

// serveMaintenance answers a client that only wants to know this server's
// version and, if it is behind, hand it an update. Nothing is shown or
// controlled, and whoever is using the PC remotely is left alone (until an
// update restarts the server, which they then ride out by reconnecting).
func serveMaintenance(tc *tls.Conn, remote string) {
	s := &session{c: proto.NewConn(tc), done: make(chan struct{})}
	defer s.close()
	log.Printf("%s: maintenance connection", remote)
	s.c.Send(proto.MsgNotice, true, append([]byte{proto.NoticeVersion}, proto.Version...))
	for {
		tc.SetReadDeadline(time.Now().Add(2 * time.Minute))
		t, p, err := s.c.Read()
		if err != nil {
			return
		}
		switch t {
		case proto.MsgPing:
			s.c.Send(proto.MsgPong, true)
		case proto.MsgWake:
			// A client that is not connected to this PC otherwise, asking
			// it to wake another on its network (the client asks every
			// saved server it can reach), and to say that it did.
			if macs := wake.Decode(p); macs != nil {
				networks, err := wake.Send(macs)
				if err != nil {
					networks = 0
					log.Printf("%s: a wake-up could not be sent: %v", remote, err)
				} else {
					log.Printf("%s: sent a wake-up for %s", remote, wake.Format(macs))
				}
				s.c.Send(proto.MsgWakeSent, true, []byte{byte(min(networks, 255))})
			}
		case proto.MsgUpdateBegin, proto.MsgUpdateData, proto.MsgUpdateEnd:
			s.update.handle(s, t, p)
		}
	}
}

// ---------- clipboard ----------
//
// Run by hand, the server shares the clipboard itself. As a service it
// cannot: its worker runs as SYSTEM, and the clipboard (above all, files
// pasted into File Explorer) has to be handled by a program running as the
// signed-in person. So the worker starts a small helper as that person and
// passes clipboard messages between it and the client. See cliphelper.go.

var clip *winclip.Sync // nil in worker mode or if unavailable

type clipPeer interface {
	Remote(t byte, p []byte)
	Close()
}

type noClip struct{}

func (noClip) Remote(byte, []byte) {}
func (noClip) Close()              {}

// clipEnabled reports whether the client in control has sharing on.
func clipEnabled() bool {
	s := control.Load()
	return s != nil && !s.closed() && s.clipOn.Load()
}

func startClipboard() {
	if workerMode {
		// Earlier versions kept pasted files here; nothing does any more.
		if pd := os.Getenv("ProgramData"); pd != "" {
			os.RemoveAll(filepath.Join(pd, "Deskbridge", "Clipboard"))
		}
		startClipRelay()
		return
	}
	c := &winclip.Sync{Enabled: clipEnabled, Status: func(msg string) { log.Print("clipboard: ", msg) }}
	if !c.Start() {
		log.Print("clipboard sharing unavailable: could not create the clipboard window")
		return
	}
	clip = c
}

// clipAttach makes a new session's side of copy and paste. Sharing is
// with one client at a time, the one in control: see clipControl.
func clipAttach(s *session) clipPeer {
	switch {
	case workerMode:
		return relayPeer{s}
	case clip != nil:
		return clip.NewPeer(func(t byte, p []byte) error { return s.c.Send(t, true, p) })
	}
	return noClip{}
}

// ---------- desktop tracking ----------

// Windows shows the sign-in screen, the lock screen and admin approval
// prompts on a separate "secure" desktop. A thread only captures and injects
// into the desktop it is attached to, so each thread that does either follows
// the desktop that is currently receiving input. Opening the secure desktop
// needs SYSTEM rights, which the service worker has; when run by hand the
// open simply fails and the thread stays on the normal desktop.
type deskState struct {
	handle    uintptr // desktop we switched to, 0 while still on the original
	name      string
	failUntil time.Time
}

func desktopName(h uintptr) string {
	var buf [256]uint16
	var n uint32
	pGetUserObjInfo.Call(h, 2, uintptr(unsafe.Pointer(&buf[0])), unsafe.Sizeof(buf), uintptr(unsafe.Pointer(&n)))
	return syscall.UTF16ToString(buf[:])
}

func newDeskState() *deskState {
	tid, _, _ := pGetCurrentThreadId.Call()
	h, _, _ := pGetThreadDesktop.Call(tid)
	return &deskState{name: desktopName(h)}
}

// sync attaches the calling (locked) thread to the input desktop if that
// has changed. before runs just ahead of a switch, to drop anything tied to
// the old desktop.
func (d *deskState) sync(before func()) bool {
	if time.Now().Before(d.failUntil) {
		return false
	}
	h, _, _ := pOpenInputDesktop.Call(0, 0, 0x10000000) // GENERIC_ALL
	if h == 0 {
		return false
	}
	name := desktopName(h)
	if name == d.name {
		pCloseDesktop.Call(h)
		return false
	}
	if before != nil {
		before()
	}
	if r, _, _ := pSetThreadDesktop.Call(h); r == 0 {
		pCloseDesktop.Call(h)
		d.failUntil = time.Now().Add(time.Second) // do not retry on every frame
		return false
	}
	if d.handle != 0 {
		pCloseDesktop.Call(d.handle)
	}
	d.handle, d.name = h, name
	return true
}

// ---------- input ----------

type mouseInput struct {
	typ       uint32
	_         uint32
	dx, dy    int32
	mouseData uint32
	flags     uint32
	time      uint32
	_         uint32
	extra     uintptr
}

type keybdInput struct {
	typ   uint32
	_     uint32
	vk    uint16
	scan  uint16
	flags uint32
	time  uint32
	_     uint32
	extra uintptr
	_     [8]byte
}

const (
	mouseMove        = 0x0001
	mouseAbsolute    = 0x8000
	mouseVirtualDesk = 0x4000 // positions span every display, not just the main one
)

// sendMouse moves the pointer to (x, y) on the part of the desktop a client
// is shown, with the given button or wheel event.
func sendMouse(s *session, x, y int, flags, data uint32) {
	rw, rh := int(s.regionW.Load()), int(s.regionH.Load())
	// The whole desktop, across every display: positions are given as
	// fractions of it. Its corner is negative when a display sits left of or
	// above the main one.
	metric := func(i uintptr) int { v, _, _ := pGetSystemMetrics.Call(i); return int(int32(v)) }
	vx, vy, vw, vh := metric(76), metric(77), metric(78), metric(79)
	if rw < 1 || rh < 1 || vw < 2 || vh < 2 {
		return
	}
	px := int(s.regionX.Load()) + min(max(x, 0), rw-1)
	py := int(s.regionY.Load()) + min(max(y, 0), rh-1)
	in := mouseInput{
		typ:       0,
		dx:        int32((px - vx) * 65535 / (vw - 1)),
		dy:        int32((py - vy) * 65535 / (vh - 1)),
		mouseData: data,
		flags:     flags | mouseMove | mouseAbsolute | mouseVirtualDesk,
	}
	pSendInput.Call(1, uintptr(unsafe.Pointer(&in)), unsafe.Sizeof(in))
}

func inputLoop(s *session, peer clipPeer) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	desk := newDeskState()
	desk.sync(nil)
	lastSync := time.Now()
	// Whatever it still holds down when it goes is let go, on this thread.
	defer s.releaseHeld()
	// Nudge the pointer so a sleeping display wakes up for the new viewer.
	for _, dx := range []int32{1, -1} {
		in := mouseInput{dx: dx, flags: mouseMove}
		pSendInput.Call(1, uintptr(unsafe.Pointer(&in)), unsafe.Sizeof(in))
	}
	lastX, lastY := 0, 0
	for {
		t, p, err := s.c.Read()
		if err != nil {
			return
		}
		if proto.IsClipMsg(t) {
			peer.Remote(t, p)
			continue
		}
		s.heard.Store(time.Now().UnixNano())
		if t == proto.MsgPing {
			s.pinged.Store(true)
			s.c.Send(proto.MsgPong, true)
			continue
		}
		if t != proto.MsgAck && time.Since(lastSync) > 100*time.Millisecond {
			desk.sync(nil)
			lastSync = time.Now()
		}
		switch t {
		case proto.MsgAck:
			if s.pending.Load() > 0 { // (it is put back to none if acknowledgements go missing: see videoLoop)
				s.pending.Add(-1)
			}
			s.link.Acked(time.Now())
		case proto.MsgSettings:
			if len(p) < 4 {
				continue
			}
			s.fps.Store(int32(p[0]))
			s.quality.Store(int32(p[1]))
			s.audioOn.Store(p[2] != 0)
			allowSleep.Store(p[3] != 0)
			if len(p) >= 8 {
				s.fastCapture.Store(p[7] != 0)
			}
			s.gpuVideo.Store(len(p) >= 9 && p[8] != 0)
			if len(p) >= 10 {
				s.can.Store(uint32(p[9]))
			} else {
				s.can.Store(0)
			}
			s.settled.Store(true)
			if len(p) >= 7 {
				s.videoOn.Store(p[5] != 0)
				s.codecs.Store(uint32(p[6]))
			}
			if len(p) >= 5 {
				s.clipOn.Store(p[4] != 0)
				if workerMode && inControl(s) {
					clipRelayResume()
				}
			}
		case proto.MsgSelectMonitor:
			if len(p) >= 1 {
				s.monitor.Store(int32(int8(p[0])))
			}
		case proto.MsgSetResolution:
			if len(p) >= 4 {
				// The resolution is the PC's own, shared by everyone
				// watching, so only the client in control may change it.
				if !inControl(s) {
					tell(s, "The resolution was not changed: another PC is in control of this one. Take control first.")
					continue
				}
				go changeResolution(s, int(binary.LittleEndian.Uint16(p)), int(binary.LittleEndian.Uint16(p[2:])))
			}
		case proto.MsgTakeControl:
			takeControl(s)
		case proto.MsgWake:
			wakeFor(s, p)
		case proto.MsgDirect:
			go directFor(s, p, false)
		case proto.MsgDirectHop:
			go directFor(s, p, true)
		case proto.MsgRelaySet:
			// From a client that has given this PC's password, so it may
			// decide how this PC can be reached.
			address, key, _ := strings.Cut(string(p), "\n")
			if len(p) > 600 {
				address, key = "?", ""
			}
			if err := setRelay(strings.TrimSpace(address), strings.TrimSpace(key)); err != nil {
				s.c.Send(proto.MsgNotice, true, append([]byte{proto.NoticeGeneral}, "Internet access was not set up on the remote PC: "+err.Error()+"."...))
			}
			s.c.Send(proto.MsgRelayInfo, true, relayInfo())
		case proto.MsgAction:
			if len(p) >= 1 {
				takeControl(s)
				doAction(s, p[0])
			}
		case proto.MsgUpdateBegin, proto.MsgUpdateData, proto.MsgUpdateEnd:
			s.update.handle(s, t, p)
		case proto.MsgVideoRestart:
			s.restart.Store(true)
			s.note("the client asked for a fresh video stream")
		case proto.MsgSleep:
			if len(p) >= 1 {
				s.asleep.Store(p[0] != 0)
			}
		case proto.MsgResume:
			if a, ok := resume.DecodeAsk(p); ok {
				s.ask.Store(&a)
			}
		case proto.MsgBye:
			s.bye.Store(true)
		case proto.MsgKeepUp:
			if len(p) >= 1 {
				s.keepUp.Store(int32(p[0]))
				if p[0] > 0 {
					s.note("the client says it can show no more than %d frames a second just now", p[0])
				} else {
					s.note("the client says it can keep up again")
				}
			}
		case proto.MsgRefresh:
			s.refresh.Store(true)
			s.note("the client asked for the whole picture again")
		case proto.MsgIAm:
			// Which client this is, for telling every client who is
			// connected (see announceClients).
			if len(p) >= 8 && len(p) <= 8+200 {
				sessMu.Lock()
				copy(s.instance[:], p[:8])
				s.clientName = proto.CleanName(p[8:])
				sessMu.Unlock()
				announceClients()
			}
		case proto.MsgRecordGet:
			go sendRecord(s)
		case proto.MsgMouseMove:
			if len(p) < 4 {
				continue
			}
			lastX, lastY = int(binary.LittleEndian.Uint16(p)), int(binary.LittleEndian.Uint16(p[2:]))
			s.focus.Pointer(lastX, lastY, time.Now())
			// Moving the pointer does not take control: a client that is
			// only looking must not pull it away from the one working.
			if inControl(s) {
				sendMouse(s, lastX, lastY, 0, 0)
				s.heldMu.Lock()
				dragging := s.heldButtons != 0
				s.heldMu.Unlock()
				if dragging {
					s.acted() // the screen is following the pointer
				}
			}
		case proto.MsgMouseBtn:
			if len(p) < 6 || p[0] > 4 {
				continue
			}
			lastX, lastY = int(binary.LittleEndian.Uint16(p[2:])), int(binary.LittleEndian.Uint16(p[4:]))
			down := 0
			if p[1] != 0 {
				down = 1
				takeControl(s) // a click takes control
			}
			if !inControl(s) {
				continue // the release of a press made before control moved on
			}
			s.acted()
			if down == 1 {
				s.focus.Click(lastX, lastY, time.Now())
			}
			s.buttonChange(p[0], down == 1, lastX, lastY)
			sendMouse(s, lastX, lastY, buttonFlags[p[0]][down], buttonData(p[0]))
		case proto.MsgWheel:
			if len(p) < 3 {
				continue
			}
			takeControl(s) // so does scrolling
			s.acted()
			delta := int32(int16(binary.LittleEndian.Uint16(p)))
			flags := uint32(0x0800)
			if p[2] != 0 {
				flags = 0x1000
			}
			sendMouse(s, lastX, lastY, flags, uint32(delta))
		case proto.MsgKey:
			if len(p) < 5 {
				continue
			}
			up := p[4]&2 != 0
			if !up {
				takeControl(s) // and so does typing
			} else if !inControl(s) {
				continue
			}
			s.acted()
			in := keybdInput{typ: 1}
			vk, scan := binary.LittleEndian.Uint16(p), binary.LittleEndian.Uint16(p[2:])
			if scan != 0 {
				in.scan = scan
				in.flags = 0x0008 // KEYEVENTF_SCANCODE
			} else {
				in.vk = vk
			}
			if p[4]&1 != 0 {
				in.flags |= 0x0001 // KEYEVENTF_EXTENDEDKEY
			}
			id := uint32(vk) | uint32(scan)<<16
			if up {
				in.flags |= 0x0002 // KEYEVENTF_KEYUP
				s.keyUp(id)
			} else {
				release := in
				release.flags |= 0x0002
				s.keyDown(id, release)
				s.focus.Key(time.Now())
			}
			pSendInput.Call(1, uintptr(unsafe.Pointer(&in)), unsafe.Sizeof(in))
		}
	}
}

// ---------- screen ----------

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

type cursorInfo struct {
	size   uint32
	flags  uint32
	handle uintptr
	x, y   int32
}

var cursorIDs = []uint16{32512, 32513, 32514, 32515, 32516, 32642, 32643, 32644, 32645, 32646, 32648, 32649, 32650, 32651}

func videoLoop(s *session) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer s.close()

	cursors := map[uintptr]uint16{}
	for _, id := range cursorIDs {
		if h, _, _ := pLoadCursor.Call(0, uintptr(id)); h != 0 {
			cursors[h] = id
		}
	}
	lastCursor := uint16(0)
	lastPointer := [3]int{-1, -1, -1} // the pointer position last sent: x, y, visible

	var c capturer
	defer c.free()
	desk := newDeskState()
	var prev []byte
	vid := newMotionVideo(s)
	defer vid.close()
	recheck := false // compare with the last frame even if the screen has not changed
	// For a link slower than a local network (see internal/pace): tiles
	// knowingly left unsent, to follow in the next frames; how many bytes a
	// pixel of tiles has been coming to; what the client was last told.
	owed := map[[2]int]struct{}{}
	perPixel := 0.25
	var toldLink []byte
	var toldLinkAt time.Time
	toldFast := false       // which capture method the client was last told about
	var toldMonitors []byte // the display list the client was last sent
	s.c.Send(proto.MsgNotice, false, append([]byte{proto.NoticeVersion}, proto.Version...))
	s.c.Send(proto.MsgNotice, false, append([]byte{proto.NoticeCapture}, "Screen capture: standard."...))
	sem := make(chan struct{}, runtime.NumCPU())
	u16 := func(v int) []byte { return binary.LittleEndian.AppendUint16(nil, uint16(v)) }
	// What the client has been told to keep, to be referred to instead of
	// sent again (see internal/tilecache); nil for a client that keeps
	// nothing. And the finder of scrolling (see proto.Scroll).
	var cache *tilecache.Sender
	var scroll proto.Scroll
	waiting := func(tx, ty int) bool { _, is := owed[[2]int{tx, ty}]; return is }
	signs := vitals{at: time.Now(), mode: "tiles"} // for the record (see vitals.go)
	slept := false                                 // the client has been told this connection is asleep
	var blockedSince time.Time                     // since when frames have been waiting for an acknowledgement
	rest := time.NewTimer(time.Hour)               // the wait between one look at the screen and the next
	rest.Stop()
	defer rest.Stop()
	frames := uint32(0)      // how many frames the client has been sent
	var stamps resume.Stamps // which of them last changed each tile (see internal/resume)
	// If the connection drops, what the client was showing is kept a
	// while: a client that comes back is then sent only what it missed.
	showing.Store(s.token, true)
	defer func() {
		if prev != nil && !slept && !s.bye.Load() && s.can.Load()&proto.CanResume != 0 && len(prev) == c.w*c.h*4 {
			vid.markForRedraw(prev, c.w) // what video drew is not exact: it goes again
			parked.Park(&resume.Parked{Token: s.token, Pix: prev, X: c.x, Y: c.y, W: c.w, H: c.h, Stamps: stamps, Frames: frames})
			s.note("its picture is kept for a while in case the client comes back")
		}
		showing.Delete(s.token)
	}()
	// A client says straight away how it wants things (and, if it is
	// coming back, that it is): give that a moment to arrive before the
	// first picture is made.
	for i := 0; i < 40 && !s.settled.Load() && !s.closed(); i++ {
		time.Sleep(10 * time.Millisecond)
	}

	for !s.closed() {
		s.beat.Beat()
		// A client that pings and then falls silent has gone away (asleep,
		// unplugged, off the network) without the connection noticing.
		if s.pinged.Load() && time.Since(time.Unix(0, s.heard.Load())) > 15*time.Second {
			log.Print("client stopped answering; closing the connection")
			s.note("the client stopped answering; connection closed")
			return
		}
		// Nobody is looking at this connection's tab: send nothing, and
		// hold nothing. The screen capture, the encoder and the copy of
		// the client's picture all go, and what the client was keeping is
		// forgotten at both ends. When it wakes it gets the whole picture
		// afresh.
		if s.asleep.Load() {
			if !slept {
				slept = true
				c.free()
				prev, recheck = nil, false
				clear(owed)
				vid.dropEncoder()
				tilecache.Forget(cache, s.c)
				s.c.Send(proto.MsgAsleep, true, []byte{1})
				s.note("asleep: screen capture and encoder let go")
				releaseMemory()
			}
			time.Sleep(100 * time.Millisecond)
			continue
		}
		if slept {
			slept = false
			s.c.Send(proto.MsgAsleep, false, []byte{0})
			s.note("awake")
		}
		if s.refresh.Swap(false) {
			// The client wants everything again, from nothing.
			prev, recheck = nil, false
			clear(owed)
			s.restart.Store(true)
			tilecache.Forget(cache, s.c)
		}
		if keeps := s.can.Load()&proto.CanCache != 0; keeps != (cache != nil) {
			if keeps {
				cache = tilecache.NewSender(tilecache.Room)
			} else {
				cache = nil
			}
		}
		// As many frames a second as the client asked for, unless it has
		// said it cannot show that many just now, or this PC is running
		// on its battery (see vitals.go).
		rate := min(max(s.fps.Load(), 1), 120)
		if can := s.keepUp.Load(); can > 0 {
			rate = min(rate, max(can, 5))
		}
		if limit := batteryLimit(s); limit > 0 {
			rate = min(rate, limit)
		}
		interval := time.Second / time.Duration(rate)
		// Two frames on their way at once, or a few more when the round
		// trip is long.
		if s.pending.Load() >= s.link.Window(interval) {
			// A client that is plainly still there (it is being heard
			// from) and has acknowledged nothing for half a minute never
			// will: wait no longer, or the picture would stand still for
			// good.
			if blockedSince.IsZero() {
				blockedSince = time.Now()
			} else if time.Since(blockedSince) > 30*time.Second && time.Since(time.Unix(0, s.heard.Load())) < 5*time.Second {
				log.Printf("%s: no acknowledgement for 30 s from a client that is still there; carrying on without", s.remote)
				s.note("repair: no acknowledgement for 30 s though the client is there; carried on without")
				s.pending.Store(0)
				blockedSince = time.Time{}
			}
			time.Sleep(2 * time.Millisecond)
			continue
		}
		blockedSince = time.Time{}
		start := time.Now()
		quality := int(min(max(s.quality.Load(), 1), 100))
		if start.Sub(toldLinkAt) >= 2*time.Second {
			toldLinkAt = start
			rate, roundTrip := s.link.Info()
			info := binary.LittleEndian.AppendUint32(nil, uint32(rate/1000))
			info = binary.LittleEndian.AppendUint16(info, uint16(min(roundTrip/time.Millisecond, 60000)))
			if !bytes.Equal(info, toldLink) {
				toldLink = info
				s.c.Send(proto.MsgLinkInfo, false, info)
			}
		}
		desk.sync(c.free) // freeing forces a fresh capture surface and a full frame
		choice := int(s.monitor.Load())
		if desk.name != "" && !strings.EqualFold(desk.name, "Default") {
			// The lock screen or an admin prompt is showing. Those can be on
			// a display other than the one being watched, and cannot be
			// answered unseen, so show every display until it is gone.
			choice = -1
		}
		changed, ok := c.ensure(choice)
		if sig := c.describe(); ok && !bytes.Equal(sig, toldMonitors) {
			toldMonitors = sig
			s.c.Send(proto.MsgMonitors, false, sig)
		}
		same := false
		if ok {
			same, ok = c.grab(s.fastCapture.Load(), int(min(interval, 40*time.Millisecond)/time.Millisecond))
		}
		captured := time.Now() // when this picture came off the screen
		signs.grab += captured.Sub(start)
		// Experimental: video made without the picture leaving the
		// graphics card, for a client that asks (see gpuvideo.go).
		vid.gpuDevice = c.gpuDevice(s.gpuVideo.Load() && s.videoOn.Load())
		vid.gpuFrame = c.gpuFrame()
		if ok && c.fast != toldFast {
			toldFast = c.fast
			note := "Screen capture: standard."
			if c.fast {
				note = "Screen capture: fast."
			}
			s.note("%s", note)
			s.c.Send(proto.MsgNotice, false, append([]byte{proto.NoticeCapture}, note...))
		}
		if !ok {
			// On a secure desktop we cannot open (not running as the
			// service), or mid display change.
			s.note("the screen could not be captured (a secure desktop, or the displays are changing)")
			time.Sleep(250 * time.Millisecond)
			continue
		}
		if changed {
			prev = nil
			s.note("showing %d by %d at %d,%d", c.w, c.h, c.x, c.y)
			s.regionX.Store(int32(c.x))
			s.regionY.Store(int32(c.y))
			s.regionW.Store(int32(c.w))
			s.regionH.Store(int32(c.h))
			sz := binary.LittleEndian.AppendUint32(nil, uint32(c.w))
			sz = binary.LittleEndian.AppendUint32(sz, uint32(c.h))
			if s.c.Send(proto.MsgSize, false, sz) != nil {
				return
			}
			// Which display this is, and the resolutions it could be set to.
			device := ""
			if c.selected >= 0 && len(c.parts) == 1 {
				device = c.parts[0].device
			}
			s.device.Store(&device)
			s.c.Send(proto.MsgModes, false, describeModes(device, c.w, c.h))
			stamps = resume.Stamps{}
			stamps.Size(c.w, c.h, tile)
			// A client that has come back still has its picture. If what
			// it was showing was kept, carry on from that: mark what it
			// missed, and the comparison below sends that and whatever
			// has changed since, and nothing else.
			if ask := s.ask.Swap(nil); ask != nil {
				if p := takeParked(ask.Token); p.Fits(ask.Frame, c.x, c.y, c.w, c.h) {
					missed, all := p.Stamps.Spoil(p.Pix, ask.Frame)
					prev, recheck = p.Pix, true // (a recheck also keeps anything from being moved about in a picture not yet put right)
					s.c.Send(proto.MsgResumed, true, []byte{1})
					s.note("resumed: the client has frame %d of %d; %d of %d tiles to send again", ask.Frame, p.Frames, missed, all)
				} else {
					s.c.Send(proto.MsgResumed, true, []byte{0})
					why := "its picture was no longer kept"
					if p != nil {
						why = fmt.Sprintf("what was kept does not fit: kept %dx%d at %d,%d up to frame %d; now %dx%d at %d,%d, and the client says it has frame %d",
							p.W, p.H, p.X, p.Y, p.Frames, c.w, c.h, c.x, c.y, ask.Frame)
					}
					log.Printf("%s: came back, but %s; sending the whole picture", s.remote, why)
					s.note("the client came back, but %s: sending it all", why)
				}
			}
		}

		ci := cursorInfo{size: uint32(unsafe.Sizeof(cursorInfo{}))}
		if r, _, _ := pGetCursorInfo.Call(uintptr(unsafe.Pointer(&ci))); r != 0 {
			id, known := cursors[ci.handle]
			if !known {
				id = 32512
			}
			if id != lastCursor {
				lastCursor = id
				if s.c.Send(proto.MsgCursor, true, u16(int(id))) != nil {
					return
				}
			}
			// A client that is not the one in control cannot tell where
			// the pointer is from the picture, which leaves it out: say.
			if !inControl(s) {
				px, py := int(ci.x)-c.x, int(ci.y)-c.y
				at := [3]int{px, py, 0}
				if ci.flags&1 != 0 && px >= 0 && py >= 0 && px < c.w && py < c.h { // CURSOR_SHOWING, and on the part shown
					at[2] = 1
				} else {
					at[0], at[1] = 0, 0
				}
				if at != lastPointer {
					lastPointer = at
					if s.c.Send(proto.MsgPointer, true, u16(at[0]), u16(at[1]), []byte{byte(at[2])}) != nil {
						return
					}
				}
			} else {
				lastPointer = [3]int{-1, -1, -1} // send afresh if control moves on
			}
		}

		// prev is exactly what the client is showing when nothing is
		// waiting to be sent and video has drawn nothing: only then can
		// part of the picture be moved at both ends alike.
		exact := prev != nil && !recheck && len(owed) == 0 && !vid.pol.Active && len(vid.touched) == 0
		canMove := s.can.Load()&proto.CanMove != 0
		var moves []proto.Move
		var rects []proto.Rect
		comparing := time.Now()
		if !same || prev == nil || recheck {
			// What Windows said was moved (a window dragged) is moved in
			// the copy of the client's picture, and the client told to do
			// the same; the comparison that follows then finds only what
			// is really new.
			if exact && canMove && c.areasKnown && !same {
				for _, m := range c.moves {
					if !proto.ApplyMove(prev, c.w, c.h, m) {
						break
					}
					moves = append(moves, m)
				}
			}
			// Fast capture already knows when nothing changed; otherwise
			// compare with the last frame sent.
			if c.areasKnown && !same && !recheck && prev != nil {
				// Fast capture said where the changes are: look only there.
				rects = proto.DirtyRectsIn(c.pix, prev, c.w, c.h, 64, c.areas)
			} else {
				rects = proto.DirtyRects(c.pix, prev, c.w, c.h, 64)
			}
			recheck = false
			// A large change may be scrolling, which Windows seldom
			// reports as a move: look for it (see proto.Scroll).
			if exact && canMove && len(moves) == 0 && motion.Area(rects) >= scrollWorth {
				if m, found := scroll.Find(c.pix, prev, c.w, c.h, rects); found && proto.ApplyMove(prev, c.w, c.h, m) {
					moves = append(moves, m)
					rects = proto.DirtyRectsIn(c.pix, prev, c.w, c.h, 64, append(rects, m.To()))
				}
			}
		}
		signs.compare += time.Since(comparing)
		// Where the client's person is looking, for sending that first on
		// a slow link (see internal/focus): where Windows says the typing
		// caret is, or else the small change that follows a key press.
		if s.link.Limited() {
			if x, y, ok := caretAt(s); ok {
				s.focus.Caret(x, y, comparing)
			}
		}
		s.focus.Changed(rects, comparing)
		how := vid.decide(rects, waiting, c.w, c.h, prev == nil, interval, quality)
		if how == leaveVideo {
			for t := range vid.touched {
				owed[t] = struct{}{}
			}
			vid.markForRedraw(prev, c.w) // the next pass redraws, crisply, what video drew
			recheck = true               // even if the screen itself does not change again
			signs.mode = "tiles"
			continue
		}
		// One frame for the client is made of, in this order: what to
		// move, the video's picture (if video is on and its part of the
		// screen changed), and the areas that changed anywhere else.
		before := s.c.Sent()
		var firstWrite time.Time // when the first of it began to be written: for measuring the link (see internal/pace)
		sentAny := false
		for _, m := range moves {
			if firstWrite.IsZero() {
				firstWrite = time.Now()
			}
			if s.c.Send(proto.MsgMove, false, m.Encode()) != nil {
				return
			}
			stamps.Mark(m.To(), frames+1) // this frame changes where it moved things to
			sentAny = true
		}
		signs.moves += len(moves)
		if how == useVideo {
			part := vid.key.part()
			signs.mode = fmt.Sprintf("video %dx%d at %d,%d", part.W, part.H, part.X, part.Y)
			if vid.redrawOutside(prev, c.w) {
				recheck = true // what the last encoder drew outside this one's part
			}
			var inside []proto.Rect
			inside, rects = motion.Split(rects, part)
			if len(inside) > 0 {
				encoding := time.Now()
				sent, err := vid.send(c.pix, c.w, inside, captured)
				signs.encode += time.Since(encoding)
				if err != nil {
					if s.closed() {
						return
					}
					prev = nil
					continue
				}
				for _, r := range inside {
					for y := r.Y; y < r.Y+r.H; y++ {
						o := (y*c.w + r.X) * 4
						copy(prev[o:o+r.W*4], c.pix[o:o+r.W*4])
					}
				}
				if sent {
					if firstWrite.IsZero() {
						firstWrite = vid.wroteAt
					}
					sentAny = true
					signs.videoFrames++
				}
			}
		} else {
			signs.mode = "tiles"
		}
		clear(owed)
		if len(rects) > 0 {
			// On a slow link a large change goes in pieces, each small
			// enough to cross in about a tenth of a second, what is being
			// looked at first. The rest stays marked as changed and follows in
			// the next frames, so the picture keeps moving and the pointer
			// and keyboard stay responsive, where one huge frame would
			// hold everything up until it had arrived.
			// The pieces go in order of nearness to where the client's
			// person is looking (the pointer, the typing), and what is
			// near goes at the quality asked for whatever the link.
			all := rects
			budget := s.link.Budget()
			near := 0
			if budget > 0 {
				near = focus.Order(all, s.focus.Places(time.Now()))
			}
			if budget > 0 {
				n, guess := 0, 0.0
				for n < len(rects) && (n == 0 || guess < float64(budget)) {
					guess += float64(rects[n].W*rects[n].H) * perPixel
					n++
				}
				rects = rects[:n]
			}
			if prev == nil {
				// A whole picture is about to cross. On a connection that
				// is slow, or may be, a small soft one goes first so that
				// the client has all of it to look at meanwhile (see
				// proto's preview.go).
				if s.can.Load()&proto.CanPreview != 0 && (budget > 0 || s.far) {
					scale := 4
					if budget > 0 && budget < 40<<10 {
						scale = 8
					}
					small := proto.EncodePreview(c.pix, c.w, c.h, scale, 60)
					if firstWrite.IsZero() {
						firstWrite = time.Now()
					}
					if s.c.Send(proto.MsgPreview, true, small) != nil {
						return
					}
					s.note("a preview first: %d KB at 1/%d size, ahead of the whole picture", len(small)>>10, scale)
				}
			}
			tileQuality, bestQuality := s.link.Quality(quality), quality
			if s.can.Load()&proto.CanZstd != 0 {
				tileQuality |= proto.WithZstd // text and flat areas the quicker, smaller way
				bestQuality |= proto.WithZstd
			}
			// Encoded several at a time; what the client already holds is
			// not encoded at all.
			encoding := time.Now()
			var out []tilecache.Out
			if near = min(near, len(rects)); near > 0 && bestQuality != tileQuality {
				out = append(tilecache.Prepare(cache, c.pix, c.w, rects[:near], bestQuality, sem),
					tilecache.Prepare(cache, c.pix, c.w, rects[near:], tileQuality, sem)...)
				signs.sharp += near
			} else {
				out = tilecache.Prepare(cache, c.pix, c.w, rects, tileQuality, sem)
			}
			if near > 0 && len(rects) < len(all) {
				signs.first++ // a frame in which what is being looked at went ahead of the rest
			}
			signs.encode += time.Since(encoding)
			size, encoded, pixels := 0, 0, 0
			for i, r := range rects {
				if budget > 0 && i > 0 && int64(size) >= budget*5/4 {
					rects, out = rects[:i], out[:i] // the guess was too low
					break
				}
				size += out[i].Size()
				if !out[i].Held() {
					encoded += len(out[i].Data)
					pixels += r.W * r.H
				}
			}
			if pixels > 0 {
				perPixel = min(max(perPixel+0.3*(float64(encoded)/float64(pixels)-perPixel), 0.005), 3)
			}
			if prev == nil {
				// All of it counts as sent, then what was held back is
				// marked as still to send.
				prev = make([]byte, len(c.pix))
				copy(prev, c.pix)
				for _, r := range all[len(rects):] {
					for x := r.X; x < r.X+r.W; x += tile {
						prev[(r.Y*c.w+x)*4] ^= 0xFF
					}
				}
			} else {
				for _, r := range rects {
					for y := r.Y; y < r.Y+r.H; y++ {
						o := (y*c.w + r.X) * 4
						copy(prev[o:o+r.W*4], c.pix[o:o+r.W*4])
					}
				}
			}
			if len(rects) < len(all) {
				for _, r := range all[len(rects):] {
					for x := r.X; x < r.X+r.W; x += tile {
						owed[[2]int{x / tile, r.Y / tile}] = struct{}{}
					}
				}
				recheck = true // even if the screen itself does not change again
			}
			if firstWrite.IsZero() {
				firstWrite = time.Now()
			}
			for i, r := range rects {
				stamps.Mark(r, frames+1)
				if tilecache.Send(cache, s.c, r, out[i]) != nil {
					return
				}
				if out[i].Held() {
					signs.held++
				}
			}
			signs.rects += len(rects)
			signs.tileFrames++
			sentAny = true
		}
		if sentAny {
			s.link.Sent(firstWrite, s.c.Sent()-before)
			s.pending.Add(1)
			frames++
			if s.c.Send(proto.MsgFrameEnd, true) != nil {
				return
			}
		}
		now := time.Now()
		signs.worst = max(signs.worst, now.Sub(start))
		if now.Sub(signs.at) >= time.Second {
			extra := ""
			if cache != nil {
				bytes, pieces := cache.Used()
				extra = fmt.Sprintf("client keeps %d KB in %d pieces, %d reused so far saving %d KB", bytes>>10, pieces, cache.Hits, cache.Saved>>10)
			}
			if s.road != nil {
				sent, lost, trip, window := s.road.Read()
				extra += fmt.Sprintf("; direct path: %d packets sent, %d lost so far, round trip %d ms, %d KB allowed on the way", sent, lost, trip.Milliseconds(), window>>10)
			}
			signs.line(s, now, c.w, c.h, extra)
		}
		// The beat as asked, quickened for a moment after the person at
		// the client does something (see pace.Rest).
		pause := pace.Rest(interval, time.Since(start), time.Since(time.Unix(0, s.inputAt.Load())))
		if how == useVideo {
			pause = interval - time.Since(start) // video keeps its own time
		}
		if how == useVideo && c.fast && !same {
			// Video keeps time with what is playing on the screen. Fast
			// capture hands over each picture as Windows presents it, so
			// rest for most of a frame's time counted from this picture,
			// then wait for the next one to be presented: frames are then
			// taken in step with the video's own, where a fixed timer
			// drifts against them and so repeats one now and then and
			// skips another.
			pause = interval*85/100 - time.Since(captured)
		}
		if pause > 0 {
			rest.Reset(pause)
			select {
			case <-rest.C:
			case <-s.nudge:
				// They did something: look now, not at the end of the
				// beat. (Fast capture then waits for the screen to be
				// redrawn; the standard way has to give it a moment.)
				rest.Stop()
				if d := pace.Quickest - time.Since(start); d > 0 {
					time.Sleep(d)
				}
				if !c.fast {
					time.Sleep(5 * time.Millisecond)
				}
			}
		}
	}
}

// scrollWorth is how many pixels must have changed before scrolling is
// looked for: below it, sending the change costs less than looking.
const scrollWorth = 150000

// ---------- audio (WASAPI loopback) ----------

type guid struct {
	d1 uint32
	d2 uint16
	d3 uint16
	d4 [8]byte
}

var (
	clsidMMDeviceEnumerator = guid{0xBCDE0395, 0xE52F, 0x467C, [8]byte{0x8E, 0x3D, 0xC4, 0x57, 0x92, 0x91, 0x69, 0x2E}}
	iidIMMDeviceEnumerator  = guid{0xA95664D2, 0x9614, 0x4F35, [8]byte{0xA7, 0x46, 0xDE, 0x8D, 0xB6, 0x36, 0x17, 0xE6}}
	iidIAudioClient         = guid{0x1CB9AD4C, 0xDBFA, 0x4C32, [8]byte{0xB1, 0x78, 0xC2, 0xF5, 0x68, 0xA7, 0x03, 0xB2}}
	iidIAudioCaptureClient  = guid{0xC8ADBD64, 0xE71E, 0x48A0, [8]byte{0xA4, 0xDE, 0x18, 0x5C, 0x39, 0x5C, 0xD3, 0x17}}
)

type waveFormatEx struct {
	FormatTag      uint16
	Channels       uint16
	SamplesPerSec  uint32
	AvgBytesPerSec uint32
	BlockAlign     uint16
	BitsPerSample  uint16
	Size           uint16
}

// vcall invokes method number idx on a COM object.
func vcall(obj uintptr, idx int, args ...uintptr) error {
	vtbl := *(*unsafe.Pointer)(unsafe.Pointer(obj))
	fn := *(*uintptr)(unsafe.Add(vtbl, uintptr(idx)*unsafe.Sizeof(uintptr(0))))
	hr, _, _ := syscall.SyscallN(fn, append([]uintptr{obj}, args...)...)
	if int32(hr) < 0 {
		return fmt.Errorf("HRESULT 0x%08X", uint32(hr))
	}
	return nil
}

func release(obj uintptr) {
	if obj != 0 {
		vcall(obj, 2)
	}
}

func audioLoop(s *session) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pCoInitializeEx.Call(0, 0) // multithreaded apartment
	logged := false
	for !s.closed() {
		err := captureAudio(s)
		if s.closed() {
			return
		}
		if err != nil && !logged {
			log.Printf("audio unavailable, will keep retrying: %v", err)
			logged = true
		}
		time.Sleep(2 * time.Second)
	}
}

// aacBroken is set if Windows' AAC encoder could not be started or failed:
// sound is then sent as recorded for the rest of this run.
var aacBroken atomic.Bool

func captureAudio(s *session) error {
	var enum, dev, client, capt uintptr
	defer func() { release(capt); release(client); release(dev); release(enum) }()

	hr, _, _ := pCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)), 0, 23,
		uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)), uintptr(unsafe.Pointer(&enum)))
	if int32(hr) < 0 {
		return fmt.Errorf("create device enumerator: 0x%08X", uint32(hr))
	}
	// GetDefaultAudioEndpoint(eRender, eConsole)
	if err := vcall(enum, 4, 0, 0, uintptr(unsafe.Pointer(&dev))); err != nil {
		return fmt.Errorf("no default playback device: %w", err)
	}
	activate := func() error {
		release(client)
		client = 0
		return vcall(dev, 3, uintptr(unsafe.Pointer(&iidIAudioClient)), 23, 0, uintptr(unsafe.Pointer(&client)))
	}
	if err := activate(); err != nil {
		return fmt.Errorf("activate audio client: %w", err)
	}

	const loopback, autoConvert, srcQuality = 0x00020000, 0x80000000, 0x08000000
	const bufferDuration = 2000000 // 200 ms in 100 ns units
	rate, channels, bits, isFloat := 48000, 2, 16, false

	// First choice: let Windows convert to 48 kHz 16-bit stereo for us.
	want := waveFormatEx{FormatTag: 1, Channels: 2, SamplesPerSec: 48000, AvgBytesPerSec: 192000, BlockAlign: 4, BitsPerSample: 16}
	err := vcall(client, 3, 0, loopback|autoConvert|srcQuality, bufferDuration, 0, uintptr(unsafe.Pointer(&want)), 0)
	if err != nil {
		// Fallback: capture in the device's own format and convert here.
		if err := activate(); err != nil {
			return err
		}
		var mix *waveFormatEx
		if err := vcall(client, 8, uintptr(unsafe.Pointer(&mix))); err != nil {
			return fmt.Errorf("get mix format: %w", err)
		}
		rate, channels, bits = int(mix.SamplesPerSec), int(mix.Channels), int(mix.BitsPerSample)
		tag := uint32(mix.FormatTag)
		if mix.FormatTag == 0xFFFE && mix.Size >= 22 {
			tag = *(*uint32)(unsafe.Add(unsafe.Pointer(mix), 24)) // SubFormat.Data1
		}
		isFloat = tag == 3
		err = vcall(client, 3, 0, loopback, bufferDuration, 0, uintptr(unsafe.Pointer(mix)), 0)
		pCoTaskMemFree.Call(uintptr(unsafe.Pointer(mix)))
		if err != nil {
			return fmt.Errorf("initialize loopback capture: %w", err)
		}
		if channels < 1 || (bits != 16 && bits != 24 && bits != 32) {
			return fmt.Errorf("unsupported device format (%d channels, %d bits)", channels, bits)
		}
	}
	if err := vcall(client, 14, uintptr(unsafe.Pointer(&iidIAudioCaptureClient)), uintptr(unsafe.Pointer(&capt))); err != nil {
		return fmt.Errorf("get capture service: %w", err)
	}
	if err := vcall(client, 10); err != nil {
		return fmt.Errorf("start capture: %w", err)
	}
	defer vcall(client, 11)

	if s.c.Send(proto.MsgAudioFmt, true, binary.LittleEndian.AppendUint32(nil, uint32(rate))) != nil {
		return nil
	}
	frameBytes := channels * bits / 8
	var out []byte
	var enc *mf.AACEncoder
	defer func() {
		if enc != nil {
			enc.Close()
		}
	}()
	for !s.closed() {
		time.Sleep(10 * time.Millisecond)
		out = out[:0]
		for {
			var n uint32
			if err := vcall(capt, 5, uintptr(unsafe.Pointer(&n))); err != nil {
				return err
			}
			if n == 0 {
				break
			}
			var data unsafe.Pointer
			var frames, flags uint32
			if err := vcall(capt, 3, uintptr(unsafe.Pointer(&data)), uintptr(unsafe.Pointer(&frames)), uintptr(unsafe.Pointer(&flags)), 0, 0); err != nil {
				return err
			}
			if flags&2 != 0 || data == nil { // AUDCLNT_BUFFERFLAGS_SILENT
				out = append(out, make([]byte, int(frames)*4)...)
			} else {
				out = proto.ToStereo16(out, unsafe.Slice((*byte)(data), int(frames)*frameBytes), int(frames), channels, bits, isFloat)
			}
			if err := vcall(capt, 4, uintptr(frames)); err != nil {
				return err
			}
		}
		if len(out) == 0 || !s.audioOn.Load() {
			continue
		}
		// As AAC, a tenth the size, for a client that can play it (see
		// internal/aac); as recorded otherwise, or if the encoder fails.
		if wantAAC := s.can.Load()&proto.CanAAC != 0 && aac.Supported(rate, 2) && !aacBroken.Load(); wantAAC != (enc != nil) {
			if enc != nil {
				enc.Close()
				enc = nil
				s.note("sound: being sent as recorded")
			} else if e, err := mf.NewAACEncoder(rate); err != nil {
				log.Printf("sound: AAC cannot be made here (%v); sending sound as recorded", err)
				s.note("sound: AAC cannot be made here (%v); sending it as recorded", err)
				aacBroken.Store(true)
			} else {
				enc = e
				s.note("sound: being sent as AAC, %d kbit/s", aac.BitRate/1000)
			}
		}
		if enc != nil {
			frames, err := enc.Encode(out)
			if err != nil {
				log.Printf("sound: the AAC encoder stopped working (%v); sending sound as recorded", err)
				s.note("repair: the AAC encoder stopped working (%v); sound is sent as recorded from now on", err)
				aacBroken.Store(true)
				continue
			}
			if len(frames) > 0 && s.c.Send(proto.MsgAudioAAC, true, frames) != nil {
				return nil
			}
			continue
		}
		if s.c.Send(proto.MsgAudio, true, out) != nil {
			return nil
		}
	}
	return nil
}
