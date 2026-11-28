//go:build linux

package main

// Desktop mode on Wayland: the screen and the keyboard and mouse through
// the desktop's portals.
//
// On Wayland a program cannot simply look at the screen or press keys. It
// asks the desktop, over D-Bus, for a "remote desktop" session with the
// screen attached; the desktop asks whoever is at the Deck; and if they
// agree it hands back a private connection to PipeWire carrying the screen
// (read by the helper program, as in Game mode) and accepts pointer and key
// events for that session. This is the same route screen sharing in a web
// browser takes.
//
// The desktop also gives a token that lets the same permission be used
// next time without asking. It is good for one use, and each start gives a
// new one, which is kept with the other settings. Whether the desktop
// honours it (and for how long) is up to the desktop; when it does not,
// the question is simply asked again on the Deck's screen.

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	portalName = "org.freedesktop.portal.Desktop"
	portalPath = "/org/freedesktop/portal/desktop"
	remoteDesk = "org.freedesktop.portal.RemoteDesktop"
	screenCast = "org.freedesktop.portal.ScreenCast"
)

var errRefused = errors.New("the request was refused")

type portal struct {
	conn    *dbus.Conn
	desktop dbus.BusObject
	session dbus.ObjectPath
	stream  uint32 // the screen's video source
	remote  *os.File

	// The screen's size as the desktop counts it, which is what pointer
	// positions are given in, and the size of the frames that arrive.
	logicalW, logicalH int
	frameW, frameH     atomic.Int32

	mu      sync.Mutex
	waiting map[dbus.ObjectPath]chan []interface{}
	closed  chan struct{}
	once    sync.Once
	token   uint32
	wheel   [2]int
}

func tokenPath() string { return filepath.Join(configDir(), "portal-token.txt") }

func busAddress() string {
	if a := os.Getenv("DBUS_SESSION_BUS_ADDRESS"); a != "" {
		return a
	}
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = "/run/user/" + strconv.Itoa(os.Getuid())
	}
	return "unix:path=" + dir + "/bus"
}

// request makes a portal call that answers later, through a Response
// signal, and waits for that answer.
func (p *portal) request(wait time.Duration, method string, options map[string]dbus.Variant, args ...interface{}) (map[string]dbus.Variant, error) {
	p.mu.Lock()
	p.token++
	token := "deskbridge" + strconv.FormatUint(uint64(p.token), 10)
	// Where the answer will come from is settled in advance, so it can be
	// listened for before asking.
	sender := strings.ReplaceAll(strings.TrimPrefix(p.conn.Names()[0], ":"), ".", "_")
	path := dbus.ObjectPath(portalPath + "/request/" + sender + "/" + token)
	answer := make(chan []interface{}, 1)
	p.waiting[path] = answer
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.waiting, path)
		p.mu.Unlock()
	}()
	options["handle_token"] = dbus.MakeVariant(token)
	var handle dbus.ObjectPath
	if err := p.desktop.Call(method, 0, append(args, options)...).Store(&handle); err != nil {
		return nil, err
	}
	if handle != path {
		// An old portal that chose its own path: listen there too.
		p.mu.Lock()
		p.waiting[handle] = answer
		p.mu.Unlock()
		defer func() {
			p.mu.Lock()
			delete(p.waiting, handle)
			p.mu.Unlock()
		}()
	}
	select {
	case body := <-answer:
		if len(body) < 2 {
			return nil, errors.New("the desktop's answer was not understood")
		}
		code, _ := body[0].(uint32)
		results, _ := body[1].(map[string]dbus.Variant)
		if code != 0 {
			return results, errRefused
		}
		return results, nil
	case <-p.closed:
		return nil, errors.New("the desktop closed the session")
	case <-time.After(wait):
		return nil, errors.New("the desktop did not answer")
	}
}

// openPortal asks the desktop for the screen and the keyboard and mouse.
// waiting is called if the person at the Deck is being asked.
func openPortal(waiting func()) (*portal, error) {
	conn, err := dbus.Connect(busAddress())
	if err != nil {
		return nil, fmt.Errorf("the desktop's message bus could not be reached: %w", err)
	}
	p := &portal{conn: conn, desktop: conn.Object(portalName, portalPath),
		waiting: map[dbus.ObjectPath]chan []interface{}{}, closed: make(chan struct{})}
	fail := func(err error) (*portal, error) { p.close(); return nil, err }

	signals := make(chan *dbus.Signal, 16)
	conn.Signal(signals)
	if err := conn.AddMatchSignal(dbus.WithMatchInterface("org.freedesktop.portal.Request"), dbus.WithMatchMember("Response")); err != nil {
		return fail(err)
	}
	conn.AddMatchSignal(dbus.WithMatchInterface("org.freedesktop.portal.Session"), dbus.WithMatchMember("Closed"))
	go func() {
		for sig := range signals {
			switch sig.Name {
			case "org.freedesktop.portal.Request.Response":
				p.mu.Lock()
				ch := p.waiting[sig.Path]
				p.mu.Unlock()
				if ch != nil {
					select {
					case ch <- sig.Body:
					default:
					}
				}
			case "org.freedesktop.portal.Session.Closed":
				p.mu.Lock()
				ours := sig.Path == p.session
				p.mu.Unlock()
				if ours {
					p.once.Do(func() { close(p.closed) })
				}
			}
		}
		p.once.Do(func() { close(p.closed) }) // the bus itself went away
	}()

	results, err := p.request(20*time.Second, remoteDesk+".CreateSession",
		map[string]dbus.Variant{"session_handle_token": dbus.MakeVariant("deskbridge")})
	if err != nil {
		return fail(fmt.Errorf("the desktop offers no remote desktop portal, or would not start a session: %w", err))
	}
	var session dbus.ObjectPath
	switch h := results["session_handle"].Value().(type) {
	case string:
		session = dbus.ObjectPath(h)
	case dbus.ObjectPath:
		session = h
	}
	p.mu.Lock()
	p.session = session
	p.mu.Unlock()
	if !session.IsValid() || session == "" {
		return fail(errors.New("the desktop did not name the session it started"))
	}

	// Keyboard and pointer, to be remembered for next time if allowed.
	devices := map[string]dbus.Variant{"types": dbus.MakeVariant(uint32(3)), "persist_mode": dbus.MakeVariant(uint32(2))}
	saved, _ := os.ReadFile(tokenPath())
	if t := strings.TrimSpace(string(saved)); t != "" {
		devices["restore_token"] = dbus.MakeVariant(t)
	}
	if _, err := p.request(20*time.Second, remoteDesk+".SelectDevices", devices, session); err != nil {
		// An older portal that does not know about remembering: ask plainly.
		if _, err = p.request(20*time.Second, remoteDesk+".SelectDevices",
			map[string]dbus.Variant{"types": dbus.MakeVariant(uint32(3))}, session); err != nil {
			return fail(fmt.Errorf("the desktop would not offer the keyboard and mouse: %w", err))
		}
	}
	// A whole screen, with the pointer drawn into the picture.
	if _, err := p.request(20*time.Second, screenCast+".SelectSources", map[string]dbus.Variant{
		"types": dbus.MakeVariant(uint32(1)), "multiple": dbus.MakeVariant(false), "cursor_mode": dbus.MakeVariant(uint32(2)),
	}, session); err != nil {
		return fail(fmt.Errorf("the desktop would not offer the screen: %w", err))
	}

	// This is where the person at the Deck is asked, unless the saved
	// permission still stands.
	asked := time.AfterFunc(1500*time.Millisecond, waiting)
	results, err = p.request(10*time.Minute, remoteDesk+".Start", map[string]dbus.Variant{}, session, "")
	asked.Stop()
	os.Remove(tokenPath()) // used up, whatever happened
	if errors.Is(err, errRefused) {
		return fail(errors.New("sharing was declined on the Steam Deck"))
	}
	if err != nil {
		return fail(err)
	}
	if t, ok := results["restore_token"].Value().(string); ok && t != "" {
		os.MkdirAll(configDir(), 0700)
		os.WriteFile(tokenPath(), []byte(t+"\n"), 0600)
	}
	if d, ok := results["devices"].Value().(uint32); ok && d&3 != 3 {
		log.Printf("screen: the desktop granted only some input devices (%d)", d)
	}
	streams, _ := results["streams"].Value().([][]interface{})
	if len(streams) == 0 || len(streams[0]) < 2 {
		return fail(errors.New("the desktop agreed but gave no screen"))
	}
	node, ok := streams[0][0].(uint32)
	if !ok {
		return fail(errors.New("the desktop's description of the screen was not understood"))
	}
	p.stream = node
	if props, ok := streams[0][1].(map[string]dbus.Variant); ok {
		if size, ok := props["size"].Value().([]interface{}); ok && len(size) == 2 {
			w, _ := size[0].(int32)
			h, _ := size[1].(int32)
			p.logicalW, p.logicalH = int(w), int(h)
		}
	}

	var fd dbus.UnixFD
	if err := p.desktop.Call(screenCast+".OpenPipeWireRemote", 0, session, map[string]dbus.Variant{}).Store(&fd); err != nil {
		return fail(fmt.Errorf("the desktop would not hand over the screen's video: %w", err))
	}
	p.remote = os.NewFile(uintptr(fd), "pipewire-remote")
	return p, nil
}

// notify tells the desktop about an input event. Nothing is waited for.
func (p *portal) notify(method string, args ...interface{}) {
	p.mu.Lock()
	session := p.session
	p.mu.Unlock()
	all := append([]interface{}{session, map[string]dbus.Variant{}}, args...)
	p.desktop.Call(remoteDesk+"."+method, dbus.FlagNoReplyExpected, all...)
}

// The input methods.

func (p *portal) move(x, y int) {
	// Positions are in the desktop's own measure of the screen, which is
	// not the picture's size when the desktop is scaled.
	fx, fy := float64(x), float64(y)
	if fw, fh := int(p.frameW.Load()), int(p.frameH.Load()); fw > 0 && fh > 0 && p.logicalW > 0 && p.logicalH > 0 {
		fx = fx * float64(p.logicalW) / float64(fw)
		fy = fy * float64(p.logicalH) / float64(fh)
	}
	p.notify("NotifyPointerMotionAbsolute", p.stream, fx, fy)
}

func (p *portal) button(b int, down bool, x, y int) {
	if b < 0 || b > 4 {
		return
	}
	p.move(x, y)
	state := uint32(0)
	if down {
		state = 1
	}
	p.notify("NotifyPointerButton", int32(btnLeft+b), state) // left, right, middle, back, forward
}

func (p *portal) scroll(delta int, horizontal bool) {
	p.mu.Lock()
	i := 0
	if horizontal {
		i = 1
	}
	p.wheel[i] += delta
	notches := p.wheel[i] / 120
	p.wheel[i] -= notches * 120
	p.mu.Unlock()
	if notches == 0 {
		return
	}
	if horizontal {
		p.notify("NotifyPointerAxisDiscrete", uint32(1), int32(notches))
	} else {
		// The client counts a turn away from the hand as positive; the
		// desktop counts it as negative.
		p.notify("NotifyPointerAxisDiscrete", uint32(0), int32(-notches))
	}
}

func (p *portal) key(code int, down bool) {
	if code < 1 || code > 248 {
		return
	}
	state := uint32(0)
	if down {
		state = 1
	}
	p.notify("NotifyKeyboardKeycode", int32(code), state)
}

func (p *portal) close() {
	p.mu.Lock()
	session := p.session
	p.mu.Unlock()
	if session != "" {
		p.conn.Object(portalName, session).Call("org.freedesktop.portal.Session.Close", dbus.FlagNoReplyExpected)
	}
	if p.remote != nil {
		p.remote.Close()
	}
	p.conn.Close()
}

// runWayland shows Desktop mode on Wayland until the Deck leaves it.
func (s *screen) runWayland() {
	const how = "Screen: Desktop mode (Wayland)."
	s.setInput(nil)
	p, err := openPortal(func() {
		s.say(how, "Waiting for someone at the Steam Deck to allow it: a question about sharing the screen and input is showing there. Choose the screen and allow it.")
	})
	if err != nil {
		s.say(how, "Desktop mode's screen could not be shared: "+err.Error()+". Trying again shortly. (Setting Desktop mode to X11 avoids the question; see the README.)")
		log.Print("screen: portal: ", err)
		for i := 0; i < 15 && s.stillIn(modeDesktopWayland); i++ {
			time.Sleep(time.Second)
		}
		return
	}
	log.Printf("screen: Desktop mode on Wayland, sharing agreed, video source %d, screen %dx%d", p.stream, p.logicalW, p.logicalH)
	s.sayInput("")
	s.setInput(p)
	defer s.setInput(nil)
	s.runHelper(modeDesktopWayland, how, []string{"--fd", "3", "--node", strconv.FormatUint(uint64(p.stream), 10)}, p.remote, nil,
		func(w, h int) { p.frameW.Store(int32(w)); p.frameH.Store(int32(h)) }, p.closed,
		"The desktop agreed to share the screen but no picture has come.")
}
