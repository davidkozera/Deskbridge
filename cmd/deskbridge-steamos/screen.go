//go:build linux

package main

// The Deck's screen and its keyboard and mouse, whichever mode it is in.
//
// A Steam Deck has two quite different faces. In Game mode everything is
// drawn by gamescope; its picture comes through PipeWire (read by the small
// helper program, see pwgrab) and it takes input from input devices (see
// uinput.go). In Desktop mode on Wayland, the default, the desktop shares
// its screen and takes input through its portals, once someone at the Deck
// has agreed (see portal.go). In Desktop mode set to X11 there is an
// ordinary X display, which is read and driven directly (see x11.go). This
// file notices which is showing, runs the matching pair, and switches when
// the Deck does.
//
// Nothing runs while no client is connected.

import (
	"bufio"
	"bytes"
	_ "embed"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"deskbridge/internal/pace"
	"deskbridge/internal/proto"
	"deskbridge/internal/recorder"
)

//go:embed pwgrab/deskbridge-pwgrab
var pwgrabProgram []byte

// frame is one picture of the screen: blue, green, red and an unused byte
// for each pixel. Once published it is never changed.
type frame struct {
	pix  []byte
	w, h int
	gen  uint64
}

// change is what is known of how one frame differs from the one before
// it: if known, only inside areas.
type change struct {
	gen   uint64
	areas []proto.Rect
	known bool
}

// input is a way of working the keyboard and mouse.
type input interface {
	move(x, y int)
	button(b int, down bool, x, y int)
	scroll(delta int, horizontal bool)
	key(code int, down bool)
	close()
}

const (
	modeNone = iota
	modeGame
	modeDesktopX11
	modeDesktopWayland
	modeDirect // no desktop: the display is read directly (a Raspberry Pi running RetroPie; see pi.go)
)

// Frames the helper has delivered whole, and as only the parts that
// changed: for the record.
var wholeFrames, partFrames atomic.Int64

type screen struct {
	changes []change // how each of the last frames differs from the one before, oldest first
	mu      sync.Mutex
	cond    *sync.Cond
	cur     *frame
	gen     uint64
	in      input
	how     string // how the screen is being read, for the client's pane
	problem string // what is wrong with reading the screen, if anything, for the person
	noInput string // why the keyboard and mouse cannot be worked, if they cannot
	viewers int
	fps     atomic.Int32
}

var scr = func() *screen {
	s := &screen{}
	s.cond = sync.NewCond(&s.mu)
	s.fps.Store(30)
	return s
}()

func (s *screen) join() {
	s.mu.Lock()
	s.viewers++
	s.mu.Unlock()
}

func (s *screen) leave() {
	s.mu.Lock()
	s.viewers--
	s.mu.Unlock()
}

func (s *screen) watched() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.viewers > 0
}

func (s *screen) publish(pix []byte, w, h int) { s.publishChange(pix, w, h, nil, false) }

// publishChange makes a frame the current one. With known, the frame
// differs from the one before it only inside areas.
func (s *screen) publishChange(pix []byte, w, h int, areas []proto.Rect, known bool) {
	s.mu.Lock()
	s.gen++
	s.cur = &frame{pix, w, h, s.gen}
	if s.changes = append(s.changes, change{s.gen, areas, known}); len(s.changes) > 120 {
		s.changes = append(s.changes[:0], s.changes[60:]...)
	}
	s.problem = ""
	s.mu.Unlock()
	s.cond.Broadcast()
}

// changedBetween says where frame to differs from the earlier frame from,
// if that is known for every frame between the two: a client that takes
// every second frame needs both frames' changes. ok is false if it is not
// known, and then the frames have to be compared in full.
func (s *screen) changedBetween(from, to uint64) (areas []proto.Rect, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if to <= from || to-from > 60 {
		return nil, false
	}
	found := uint64(0)
	for _, c := range s.changes {
		if c.gen <= from || c.gen > to {
			continue
		}
		if !c.known {
			return nil, false
		}
		areas = append(areas, c.areas...)
		found++
	}
	if found != to-from || len(areas) > 400 {
		return nil, false
	}
	return areas, true
}

func (s *screen) say(how, problem string) {
	s.mu.Lock()
	if how != "" {
		s.how = how
	}
	changed := s.problem != problem
	s.problem = problem
	s.mu.Unlock()
	if changed && problem != "" {
		log.Print("screen: ", problem)
	}
}

func (s *screen) setInput(in input) {
	s.mu.Lock()
	old := s.in
	s.in = in
	s.mu.Unlock()
	if old != nil && old != in {
		old.close()
	}
}

func (s *screen) input() input {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.in
}

// state is what a session needs to know: the newest frame if it is newer
// than the one it has, and what to tell the person.
func (s *screen) state(seen uint64, wait time.Duration) (f *frame, how, problem string) {
	deadline := time.Now().Add(wait)
	s.mu.Lock()
	defer s.mu.Unlock()
	for (s.cur == nil || s.cur.gen == seen) && time.Now().Before(deadline) {
		// sync.Cond has no timed wait: a ticker elsewhere wakes everyone
		// a few times a second (see run).
		s.cond.Wait()
	}
	if s.cur != nil && s.cur.gen != seen {
		f = s.cur
	}
	problem = s.problem
	if problem == "" {
		problem = s.noInput
	}
	return f, s.how, problem
}

// sayInput records why the keyboard and mouse cannot be worked ("" if they
// can).
func (s *screen) sayInput(why string) {
	s.mu.Lock()
	changed := s.noInput != why
	s.noInput = why
	s.mu.Unlock()
	if changed && why != "" {
		log.Print("input: ", why)
	}
}

// detect works out which mode the Deck is in, and for Desktop mode which
// display to use, from the programs that are running.
func detect() (mode int, display, xauthority string) {
	// For trying things out, and for a setup this does not recognise:
	// DESKBRIDGE_MODE=game or =x11 (with DISPLAY and XAUTHORITY) says
	// which it is.
	switch os.Getenv("DESKBRIDGE_MODE") {
	case "game":
		return modeGame, "", ""
	case "x11":
		return modeDesktopX11, os.Getenv("DISPLAY"), os.Getenv("XAUTHORITY")
	case "wayland":
		return modeDesktopWayland, "", ""
	case "direct":
		return modeDirect, "", ""
	}
	if isPi() {
		// A Pi running RetroPie has no desktop: whatever is drawing draws
		// straight to the display, and that is where it is read from.
		return modeDirect, "", ""
	}
	if isBatocera() {
		// Batocera draws through a compositor, but what is on the display
		// is read as on RetroPie, with another way kept back (see
		// batocera.go).
		return modeDirect, "", ""
	}
	if isQNAP() {
		// A NAS shows HD Station's display, if it is running (see qnap.go).
		if len(findX()) > 0 {
			return modeDesktopX11, "", ""
		}
		return modeNone, "", ""
	}
	entries, _ := os.ReadDir("/proc")
	uid := os.Getuid()
	var kwinX11, kwinWayland, plasma, gamescope string
	for _, e := range entries {
		name := e.Name()
		if name[0] < '0' || name[0] > '9' {
			continue
		}
		if info, err := e.Info(); err == nil {
			if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != uid {
				continue
			}
		}
		comm, err := os.ReadFile("/proc/" + name + "/comm")
		if err != nil {
			continue
		}
		switch strings.TrimSpace(string(comm)) {
		case "kwin_x11":
			kwinX11 = name
		case "kwin_wayland":
			kwinWayland = name
		case "plasmashell":
			plasma = name
		case "gamescope", "gamescope-wl":
			gamescope = name
		}
	}
	env := func(pid string) map[string]string {
		out := map[string]string{}
		raw, _ := os.ReadFile("/proc/" + pid + "/environ")
		for _, kv := range bytes.Split(raw, []byte{0}) {
			if k, v, ok := strings.Cut(string(kv), "="); ok {
				out[k] = v
			}
		}
		return out
	}
	switch {
	case kwinWayland != "":
		return modeDesktopWayland, "", ""
	case kwinX11 != "" || plasma != "":
		pid := kwinX11
		if pid == "" {
			pid = plasma
		}
		e := env(pid)
		if e["XDG_SESSION_TYPE"] == "wayland" || (e["DISPLAY"] == "" && e["WAYLAND_DISPLAY"] != "") {
			return modeDesktopWayland, "", ""
		}
		display = e["DISPLAY"]
		if display == "" {
			display = ":0"
		}
		xauthority = e["XAUTHORITY"]
		if xauthority == "" {
			xauthority = filepath.Join(os.Getenv("HOME"), ".Xauthority")
		}
		return modeDesktopX11, display, xauthority
	case gamescope != "":
		return modeGame, "", ""
	}
	return modeNone, "", ""
}

// run keeps the screen going for as long as the server runs.
func (s *screen) run() {
	go func() { // lets waiting sessions notice time passing
		for range time.Tick(250 * time.Millisecond) {
			s.cond.Broadcast()
		}
	}()
	for {
		if !s.watched() {
			s.setInput(nil)
			time.Sleep(300 * time.Millisecond)
			continue
		}
		switch mode, display, xauthority := detect(); mode {
		case modeGame:
			s.runGame()
		case modeDesktopX11:
			if isQNAP() {
				s.runHD()
			} else {
				s.runX11(display, xauthority)
			}
		case modeDesktopWayland:
			s.runWayland()
		case modeDirect:
			if isBatocera() {
				s.runBatocera()
			} else {
				s.runDirect()
			}
		default:
			s.setInput(nil)
			if isQNAP() {
				s.say("Screen: none found.", noHDStation())
			} else {
				s.say("Screen: none found.", "The Steam Deck is between modes, or showing something this server does not know. Waiting.")
			}
			time.Sleep(2 * time.Second)
		}
	}
}

// stillIn reports whether the Deck is still in the given mode with someone
// watching.
func (s *screen) stillIn(mode int) bool {
	if !s.watched() {
		return false
	}
	m, _, _ := detect()
	return m == mode
}

// ---------- Desktop mode, X11 ----------

func (s *screen) runX11(display, xauthority string) {
	x, err := dialX11(display, xauthority)
	if err != nil {
		s.say("Screen: Desktop mode (X11).", "Could not open the Desktop mode display "+display+": "+err.Error()+".")
		time.Sleep(2 * time.Second)
		return
	}
	log.Printf("screen: Desktop mode, display %s, %dx%d", display, x.w, x.h)
	s.watchX11(x, "Screen: Desktop mode (X11).", "The Desktop mode display")
}

// watchX11 shows an X display, already connected to, until nobody is
// watching, the computer is doing something else, or the display goes.
func (s *screen) watchX11(x *x11, how, name string) {
	defer x.close()
	s.say(how, "")
	if x.xtest == 0 {
		s.sayInput(name + " lacks the XTEST extension, so the keyboard and mouse cannot be worked. The screen can still be watched.")
	} else {
		s.sayInput("")
	}
	s.setInput(x)
	defer s.setInput(nil)
	var last, pix []byte
	w, h := x.w, x.h
	checked := time.Now()
	for {
		start := time.Now()
		if start.Sub(checked) > time.Second {
			checked = start
			if !s.stillIn(modeDesktopX11) {
				return
			}
			if nw, nh, err := x.size(); err != nil {
				return
			} else if nw != w || nh != h {
				w, h, last, pix = nw, nh, nil, nil
			}
		}
		// The screen is read into the same piece of memory every time,
		// and a new piece is taken only when what was read differs from
		// the last picture given out (which whoever was given it may
		// still be looking at). A screen that is not changing then costs
		// no memory at all, where it used to cost a whole picture's worth
		// for every look.
		if len(pix) != w*h*4 {
			pix = make([]byte, w*h*4)
		}
		if err := x.grab(pix, w, h); err != nil {
			// Usually the display changing size under the request, or
			// the session ending.
			log.Print("screen: ", err)
			time.Sleep(500 * time.Millisecond)
			if _, _, err := x.size(); err != nil {
				return
			}
			checked = time.Time{}
			continue
		}
		if last == nil || !bytes.Equal(pix, last) {
			last, pix = pix, nil
			s.publish(last, w, h)
		}
		interval := time.Second / time.Duration(min(max(s.fps.Load(), 1), 60))
		if d := pace.Rest(interval, time.Since(start), time.Since(time.Unix(0, inputAt.Load()))); d > 0 {
			time.Sleep(d)
		}
	}
}

// ---------- Game mode, PipeWire ----------

// helperPath puts the helper program on disk, since it has to be run as a
// program of its own.
func helperPath() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir = filepath.Join(dir, "deskbridge")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "deskbridge-pwgrab")
	if have, err := os.ReadFile(path); err == nil && bytes.Equal(have, pwgrabProgram) {
		return path, nil
	}
	tmp := path + ".new"
	if err := os.WriteFile(tmp, pwgrabProgram, 0700); err != nil {
		return "", err
	}
	return path, os.Rename(tmp, path)
}

func (s *screen) runGame() {
	const how = "Screen: Game mode (PipeWire)."
	in, err := newUinputInput()
	if err != nil {
		s.sayInput("The keyboard and mouse cannot be worked in Game mode: " + err.Error() + ". The screen can still be watched.")
		s.setInput(nil)
	} else {
		s.sayInput("")
		s.setInput(in)
	}
	defer s.setInput(nil)
	log.Print("screen: Game mode, reading gamescope through PipeWire")
	var nudge func()
	if in != nil {
		// gamescope only sends a picture when it draws one. A one-pixel
		// twitch of the pointer makes it draw.
		nudge = func() {
			in.mu.Lock()
			in.settle()
			in.mouse.emit(evRel, relX, 1)
			in.mouse.emit(evRel, relX, -1)
			in.mu.Unlock()
		}
	}
	s.runHelper(modeGame, how, []string{"--target", "gamescope"}, nil, nudge, nil, nil,
		"If Steam is recording or streaming the game, stop that and reconnect: gamescope gives its picture to one reader in one form at a time.")
}

// runHelper runs the screen-reading helper and publishes the frames it
// sends, until the Deck leaves the mode, nobody is watching, the helper
// stops, or gone (if given) is closed. nudge, if given, is called once if no
// picture has come after a moment. sized, if given, is told each frame's
// size.
func (s *screen) runHelper(mode int, how string, args []string, pass *os.File, nudge func(), sized func(w, h int), gone <-chan struct{}, advice string) {
	path, err := helperPath()
	if err != nil {
		s.say(how, "The screen-reading helper could not be put in place: "+err.Error()+".")
		time.Sleep(3 * time.Second)
		return
	}
	fps := int(min(max(s.fps.Load(), 1), 60))
	cmd := exec.Command(path, append(args, "--fps", strconv.Itoa(fps))...)
	cmd.Env = os.Environ()
	if os.Getenv("XDG_RUNTIME_DIR") == "" {
		cmd.Env = append(cmd.Env, "XDG_RUNTIME_DIR=/run/user/"+strconv.Itoa(os.Getuid()))
	}
	if pass != nil {
		cmd.ExtraFiles = []*os.File{pass} // it becomes the helper's file number 3
	}
	out, _ := cmd.StdoutPipe()
	errs, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		s.say(how, "The screen-reading helper could not be started: "+err.Error()+".")
		time.Sleep(3 * time.Second)
		return
	}
	s.say(how, "")

	var lastLine atomic.Pointer[string]
	go func() {
		lines := bufio.NewScanner(errs)
		for lines.Scan() {
			line := lines.Text()
			log.Print("pwgrab: ", line)
			lastLine.Store(&line)
		}
	}()

	var frames atomic.Int64
	done := make(chan struct{})
	go func() { // stop the helper when it is no longer wanted, and nudge a still screen
		started := time.Now()
		nudged := false
		for {
			select {
			case <-done:
				return
			case <-gone:
				cmd.Process.Signal(syscall.SIGTERM)
				return
			case <-time.After(time.Second):
			}
			if !s.stillIn(mode) || int(min(max(s.fps.Load(), 1), 60)) != fps {
				cmd.Process.Signal(syscall.SIGTERM)
				return
			}
			if frames.Load() == 0 {
				if !nudged && nudge != nil && time.Since(started) > 2*time.Second {
					nudged = true
					nudge()
				}
				if time.Since(started) > 8*time.Second {
					why := "no reason was given"
					if l := lastLine.Load(); l != nil {
						why = "last heard from the helper: " + *l
					}
					s.say(how, "The picture is not arriving ("+why+"). "+advice)
				}
			}
		}
	}()

	r := bufio.NewReaderSize(out, 1<<20)
	var head [24]byte
	var last []byte // the frame before, which a frame of only the changed parts is laid over
	saidParts := false
	for {
		if _, err := io.ReadFull(r, head[:]); err != nil {
			break
		}
		if string(head[:4]) != "DBGF" {
			log.Print("screen: the helper sent something unexpected")
			break
		}
		w, h := int(binary.LittleEndian.Uint32(head[4:])), int(binary.LittleEndian.Uint32(head[8:]))
		if w < 1 || h < 1 || w > 16384 || h > 16384 {
			break
		}
		pix := make([]byte, w*h*4)
		// Either the whole frame follows, or only the parts of it that
		// changed (see the helper's own notes on what it writes).
		var areas []proto.Rect
		parts := int(binary.LittleEndian.Uint32(head[20:]))
		if parts == 0 {
			wholeFrames.Add(1)
			if _, err := io.ReadFull(r, pix); err != nil {
				break
			}
		} else {
			if !saidParts {
				saidParts = true
				log.Print("screen: the source says which parts of the picture change; only those are fetched")
				recorder.Note("screen: the source says which parts of the picture change; only those are fetched")
			}
			partFrames.Add(1)
			if parts > 32 || len(last) != len(pix) {
				log.Print("screen: the helper sent part of a frame with no frame to add it to")
				break
			}
			var list [32 * 16]byte
			if _, err := io.ReadFull(r, list[:parts*16]); err != nil {
				break
			}
			bad := false
			for i := 0; i < parts; i++ {
				q := list[i*16:]
				a := proto.Rect{X: int(binary.LittleEndian.Uint32(q)), Y: int(binary.LittleEndian.Uint32(q[4:])),
					W: int(binary.LittleEndian.Uint32(q[8:])), H: int(binary.LittleEndian.Uint32(q[12:]))}
				if a.W < 1 || a.H < 1 || a.X < 0 || a.Y < 0 || a.X > w-a.W || a.Y > h-a.H {
					bad = true
					break
				}
				areas = append(areas, a)
			}
			if bad {
				log.Print("screen: the helper sent a part that does not fit the frame")
				break
			}
			copy(pix, last)
			failed := false
			for _, a := range areas {
				for y := a.Y; y < a.Y+a.H && !failed; y++ {
					o := (y*w + a.X) * 4
					_, err := io.ReadFull(r, pix[o:o+a.W*4])
					failed = err != nil
				}
			}
			if failed {
				break
			}
		}
		last = pix
		if frames.Add(1) == 1 {
			log.Printf("screen: picture arriving, %dx%d", w, h)
			recorder.Note("screen: picture arriving, %dx%d, %s", w, h, how)
		}
		if sized != nil {
			sized(w, h)
		}
		s.publishChange(pix, w, h, areas, parts > 0)
	}
	close(done)
	cmd.Process.Kill()
	err = cmd.Wait()
	recorder.Note("screen: the helper that reads the picture stopped after %d frames", frames.Load())
	if frames.Load() == 0 && s.stillIn(mode) {
		why := "it stopped without saying why"
		if l := lastLine.Load(); l != nil {
			why = *l
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 127 {
			why = "it could not be run; the PipeWire library may be missing"
		}
		s.say(how, "The picture could not be read: "+why+".")
		time.Sleep(3 * time.Second)
	}
}
