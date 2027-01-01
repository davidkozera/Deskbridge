//go:build linux

package main

// A jailbroken Kindle.
//
// A Kindle is a small Linux computer with an e-ink screen you touch. Its
// own system is read-only and replaced by Amazon's firmware updates; what
// is the person's is the storage that shows as a drive over USB
// (/mnt/us). So this edition:
//
//   - is kept in a folder on that drive (/mnt/us/deskbridge), which is
//     how it is installed: by copying. It never runs from there, though:
//     it runs from a copy in the Kindle's temporary folder, so that the
//     drive can be handed to a computer over USB, and the file replaced,
//     while it runs.
//
//   - is started when the Kindle starts by one small job of the kind the
//     Kindle's own system runs (/etc/upstart/deskbridge.conf), which the
//     installer writes. The job does nothing the start-up waits for, and
//     three things keep it from ever being in the way: a file named
//     disable.txt in the folder switches it off; a new version that does
//     not prove itself is swapped back for the one before; and if the
//     Kindle restarts three times within a minute of starting this, it
//     is left alone until the person asks for it again.
//
//   - reads the screen from the Kindle's framebuffer (/dev/fb0), a few
//     times a second, and sends what changed. An e-ink screen changes
//     slowly and seldom, so there is no video to encode.
//
//   - passes on taps and drags as touches of the Kindle's own touch
//     screen. There is no keyboard, and no sound.
//
//   - keeps the Kindle awake while a client is connected, or while it is
//     on a charger; otherwise the Kindle sleeps as it always does, and
//     cannot be reached until it is woken.

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"deskbridge/internal/proto"
)

const (
	kindleHome = "/mnt/us/deskbridge"     // on the drive the Kindle shows over USB
	kindleRun  = "/tmp/deskbridge-kindle" // the copy that runs
	kindleJob  = "/etc/upstart/deskbridge.conf"
)

// kindleJobText is the job that starts Deskbridge with the Kindle.
//
//go:embed kindle-upstart.conf
var kindleJobText string

// kindleDir is the folder everything is kept in. (Another may be named
// for trying this out on a machine that is not a Kindle.)
func kindleDir() string {
	if d := os.Getenv("DESKBRIDGE_KINDLE_HOME"); d != "" {
		return d
	}
	return kindleHome
}

func kindleProgram() string { return filepath.Join(kindleDir(), programName()) }
func kindleTrial() string   { return filepath.Join(kindleDir(), "trial.txt") }
func kindleStarts() string  { return filepath.Join(kindleDir(), "starts.txt") }
func kindleOff() string     { return filepath.Join(kindleDir(), "disable.txt") }

// kindleRunPath is where the running copy is put.
func kindleRunPath() string {
	if d := os.Getenv("DESKBRIDGE_KINDLE_RUN"); d != "" {
		return d
	}
	return kindleRun
}

// ---------- the screen ----------

// frameBuffer is the Kindle's screen as its memory lays it out.
type frameBuffer struct {
	f           *os.File
	id          string
	w, h        int
	bits        int  // per pixel: 8 (shades of grey), 16 or 32
	line        int  // bytes from one row to the next
	offset      int  // bytes before the first row shown
	inverted    bool // 0 is white
	redFirst    bool // of 32 bits: red comes first, not blue
	rotate      int  // as the Kindle says it has turned the picture
	greyscale   int
	virtW, virt int
	memory      int
}

// openFrameBuffer opens the screen's memory and asks how it is laid out.
// DESKBRIDGE_KINDLE_FB may name a file to read instead, as
// "file:width:height:bits:line", for trying this out elsewhere.
func openFrameBuffer() (*frameBuffer, error) {
	if seam := os.Getenv("DESKBRIDGE_KINDLE_FB"); seam != "" {
		p := strings.Split(seam, ":")
		if len(p) != 5 {
			return nil, errors.New("DESKBRIDGE_KINDLE_FB is not file:width:height:bits:line")
		}
		f, err := os.Open(p[0])
		if err != nil {
			return nil, err
		}
		fb := &frameBuffer{f: f, id: "a file"}
		fb.w, _ = strconv.Atoi(p[1])
		fb.h, _ = strconv.Atoi(p[2])
		fb.bits, _ = strconv.Atoi(p[3])
		fb.line, _ = strconv.Atoi(p[4])
		return fb, fb.check()
	}
	var f *os.File
	var err error
	for _, path := range []string{"/dev/fb0", "/dev/graphics/fb0"} {
		if f, err = os.Open(path); err == nil {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	fb := &frameBuffer{f: f}
	if err := fb.ask(); err != nil {
		f.Close()
		return nil, err
	}
	return fb, nil
}

// ask reads the layout from the Kindle.
func (fb *frameBuffer) ask() error {
	var v [40]uint32 // (the kernel's fb_var_screeninfo)
	if err := ioctlFile(fb.f, 0x4600, unsafe.Pointer(&v[0])); err != nil {
		return fmt.Errorf("the screen would not say its size: %w", err)
	}
	var fix [128]byte // (the kernel's fb_fix_screeninfo, which is laid out by the size of an address)
	if err := ioctlFile(fb.f, 0x4602, unsafe.Pointer(&fix[0])); err != nil {
		return fmt.Errorf("the screen would not say how its memory is laid out: %w", err)
	}
	long := int(unsafe.Sizeof(uintptr(0)))
	fb.id = string(bytes.TrimRight(fix[:16], "\x00"))
	fb.memory = int(binary.LittleEndian.Uint32(fix[16+long:]))
	lineAt := 16 + long + 16 + 6 + 2 // id, start, length/type/aux/visual, three steps, padding
	fb.line = int(binary.LittleEndian.Uint32(fix[lineAt:]))
	fb.w, fb.h, fb.virtW, fb.virt = int(v[0]), int(v[1]), int(v[2]), int(v[3])
	fb.bits, fb.greyscale, fb.rotate = int(v[6]), int(v[7]), int(v[34])
	fb.inverted = fb.bits == 8 && fb.greyscale == 2
	fb.redFirst = fb.bits == 32 && v[8] == 0 && v[14] != 0 // red's place, blue's place
	fb.offset = int(v[5])*fb.line + int(v[4])*fb.bits/8
	return fb.check()
}

func (fb *frameBuffer) check() error {
	if fb.bits != 8 && fb.bits != 16 && fb.bits != 32 {
		return fmt.Errorf("the screen keeps %d bits for each dot, which is a kind not known", fb.bits)
	}
	if fb.w <= 0 || fb.h <= 0 || fb.w > 8192 || fb.h > 8192 || fb.line < fb.w*fb.bits/8 {
		return fmt.Errorf("the screen says it is %dx%d with rows of %d bytes, which cannot be right", fb.w, fb.h, fb.line)
	}
	return nil
}

func (fb *frameBuffer) same(o *frameBuffer) bool {
	return fb.w == o.w && fb.h == o.h && fb.bits == o.bits && fb.line == o.line && fb.offset == o.offset && fb.rotate == o.rotate
}

// read reads the whole screen as its memory has it, into dst if that is
// large enough.
func (fb *frameBuffer) read(dst []byte) ([]byte, error) {
	n := fb.line * fb.h
	if cap(dst) < n {
		dst = make([]byte, n)
	}
	dst = dst[:n]
	if _, err := fb.f.ReadAt(dst, int64(fb.offset)); err != nil {
		return dst, err
	}
	return dst, nil
}

// convert writes rows from..to of what was read as blue, green, red and
// a spare byte for each dot.
func (fb *frameBuffer) convert(pix, raw []byte, from, to int) {
	for y := from; y < to; y++ {
		in := raw[y*fb.line:]
		out := pix[y*fb.w*4 : (y+1)*fb.w*4]
		switch fb.bits {
		case 8:
			for x := 0; x < fb.w; x++ {
				g := in[x]
				if fb.inverted {
					g = ^g
				}
				out[x*4], out[x*4+1], out[x*4+2], out[x*4+3] = g, g, g, 255
			}
		case 16:
			for x := 0; x < fb.w; x++ {
				v := uint16(in[x*2]) | uint16(in[x*2+1])<<8
				r, g, b := byte(v>>11)&31, byte(v>>5)&63, byte(v)&31
				out[x*4], out[x*4+1], out[x*4+2], out[x*4+3] = b<<3|b>>2, g<<2|g>>4, r<<3|r>>2, 255
			}
		case 32:
			for x := 0; x < fb.w; x++ {
				a, b, c := in[x*4], in[x*4+1], in[x*4+2]
				if fb.redFirst {
					a, c = c, a
				}
				out[x*4], out[x*4+1], out[x*4+2], out[x*4+3] = a, b, c, 255
			}
		}
	}
}

// changedRows lists the runs of rows that differ between two reads of the
// screen, joining runs that nearly touch.
func (fb *frameBuffer) changedRows(a, b []byte) []proto.Rect {
	var out []proto.Rect
	used := fb.w * fb.bits / 8
	for y := 0; y < fb.h; y++ {
		if bytes.Equal(a[y*fb.line:y*fb.line+used], b[y*fb.line:y*fb.line+used]) {
			continue
		}
		if n := len(out); n > 0 && y-(out[n-1].Y+out[n-1].H) < 16 {
			out[n-1].H = y + 1 - out[n-1].Y
		} else {
			out = append(out, proto.Rect{X: 0, Y: y, W: fb.w, H: 1})
		}
	}
	return out
}

// runKindle shows the Kindle's screen until nobody is watching or it
// stops answering.
func (s *screen) runKindle() {
	const how = "Screen: the Kindle's own, read a few times a second."
	fb, err := openFrameBuffer()
	if err != nil {
		s.setInput(nil)
		s.say(how, "The screen cannot be read: "+err.Error()+".")
		time.Sleep(2 * time.Second)
		return
	}
	defer fb.f.Close()
	touch, err := openTouch(fb.w, fb.h, fb.rotate, s.sayInput)
	if err != nil {
		s.sayInput("Taps cannot be passed on: " + err.Error() + ". The screen can still be watched.")
		s.setInput(nil)
	} else {
		s.sayInput("")
		s.setInput(touch)
	}
	defer s.setInput(nil)
	log.Printf("screen: the Kindle's, %dx%d, %d bits a dot (%s)", fb.w, fb.h, fb.bits, fb.id)
	s.say(how, "")
	var last, spare, lastPix []byte
	failures := 0
	asked := time.Now()
	for s.watched() {
		began := time.Now()
		if fb.id != "a file" && began.Sub(asked) > time.Second {
			// Turned on its side, the screen is another shape: start afresh.
			asked = began
			now := &frameBuffer{f: fb.f}
			if now.ask() == nil && !now.same(fb) {
				log.Print("screen: the Kindle has changed the shape of its picture")
				return
			}
		}
		raw, err := fb.read(spare)
		if err != nil {
			if failures++; failures >= 5 {
				s.say(how, "The screen cannot be read: "+err.Error()+".")
				time.Sleep(time.Second)
				return
			}
			time.Sleep(200 * time.Millisecond)
			continue
		}
		failures = 0
		var areas []proto.Rect
		known := last != nil
		if known {
			areas = fb.changedRows(last, raw)
		}
		if known && len(areas) == 0 {
			spare = raw
		} else {
			// A picture given out is never written to again: each is new.
			pix := make([]byte, fb.w*fb.h*4)
			if known {
				copy(pix, lastPix)
				for _, a := range areas {
					fb.convert(pix, raw, a.Y, a.Y+a.H)
				}
			} else {
				fb.convert(pix, raw, 0, fb.h)
			}
			last, spare, lastPix = raw, last, pix
			s.publishChange(pix, fb.w, fb.h, areas, known)
		}
		// E-ink takes a good part of a second to change: looking more
		// often than this would only catch it half way, more times.
		every := max(time.Second/time.Duration(min(max(s.fps.Load(), 1), 60)), 160*time.Millisecond)
		if d := every - time.Since(began); d > 0 {
			time.Sleep(d)
		}
	}
}

// ---------- touches ----------

// (evSyn, evKey, evAbs, absX and absY are in uinput.go and gamepad.go.)
const (
	synReport, synMTReport          = 0, 2
	btnToolFinger, btnTouch         = 0x145, 0x14a
	absSlot, absMajor               = 0x2f, 0x30
	absMTX, absMTY                  = 0x35, 0x36
	absTrackingID, absPress         = 0x39, 0x3a
	evGrab                  uintptr = 0x40044590
)

// touchKind is what a touch screen says of itself: which things it
// reports, and the range of each.
type touchKind struct {
	name                                              string
	slot, id, major, pressure, touch, finger, plainXY bool
	x0, x1, y0, y1                                    int32
	majorMax, pressureMax                             int32
}

func (k touchKind) String() string {
	var has []string
	for _, p := range []struct {
		on   bool
		name string
	}{{k.slot, "slots"}, {k.id, "touch numbers"}, {k.major, "size"}, {k.pressure, "pressure"}, {k.touch, "touching"}, {k.finger, "finger"}, {k.plainXY, "plain position"}} {
		if p.on {
			has = append(has, p.name)
		}
	}
	return fmt.Sprintf("%q, across %d..%d, down %d..%d, reports %s", k.name, k.x0, k.x1, k.y0, k.y1, strings.Join(has, ", "))
}

func ioctlFile(f *os.File, req uintptr, arg unsafe.Pointer) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), req, uintptr(arg)); e != 0 {
		return e
	}
	return nil
}

// ioctlValue is ioctlFile for a request that takes a number.
func ioctlValue(f *os.File, req, v uintptr) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), req, v); e != 0 {
		return e
	}
	return nil
}

// askTouch asks an input device what it reports. ok is false if it is not
// a touch screen.
func askTouch(f *os.File) (k touchKind, ok bool) {
	var abs [8]byte
	if ioctlFile(f, 0x80084523, unsafe.Pointer(&abs[0])) != nil { // which positions it reports
		return k, false
	}
	has := func(code int) bool { return abs[code/8]&(1<<(code%8)) != 0 }
	if !has(absMTX) || !has(absMTY) {
		return k, false
	}
	var keys [96]byte
	ioctlFile(f, 0x80604521, unsafe.Pointer(&keys[0])) // which buttons
	key := func(code int) bool { return keys[code/8]&(1<<(code%8)) != 0 }
	var name [80]byte
	ioctlFile(f, 0x80504506, unsafe.Pointer(&name[0]))
	k.name = string(bytes.TrimRight(name[:], "\x00"))
	k.slot, k.id, k.major, k.pressure, k.plainXY = has(absSlot), has(absTrackingID), has(absMajor), has(absPress), has(absX) && has(absY)
	k.touch, k.finger = key(btnTouch), key(btnToolFinger)
	rng := func(code int) (lo, hi int32) {
		var info [6]int32 // value, least, most, and three more
		ioctlFile(f, 0x80184540+uintptr(code), unsafe.Pointer(&info[0]))
		return info[1], info[2]
	}
	k.x0, k.x1 = rng(absMTX)
	k.y0, k.y1 = rng(absMTY)
	_, k.majorMax = rng(absMajor)
	_, k.pressureMax = rng(absPress)
	return k, k.x1 > k.x0 && k.y1 > k.y0
}

// findTouch opens the Kindle's touch screen: the input device that
// reports where fingers are. It says which it chose, and what stood in
// the way of any it could not open.
func findTouch() (*os.File, string, touchKind, error) {
	names, _ := filepath.Glob("/dev/input/event*")
	var why error
	for _, n := range names {
		f, err := os.OpenFile(n, os.O_RDWR, 0)
		if err != nil {
			log.Printf("input: %s could not be opened: %v", n, err)
			why = err
			continue
		}
		if k, ok := askTouch(f); ok {
			return f, n, k, nil
		}
		f.Close()
	}
	if why != nil {
		return nil, "", touchKind{}, fmt.Errorf("no touch screen was found among %d input devices (%v)", len(names), why)
	}
	return nil, "", touchKind{}, fmt.Errorf("no touch screen was found among %d input devices", len(names))
}

// kindleTouch passes on a client's pointer as touches of the Kindle's
// touch screen: the left button down is a finger down. The touches are
// written into the touch screen's own device, so whatever reads it takes
// them for the glass: the Kindle's own screens, and equally an app that
// keeps the touch screen to itself, since what is written into a device
// goes to whoever is keeping it.
type kindleTouch struct {
	mu      sync.Mutex
	f       *os.File  // the touch screen (nil when out is a stand-in)
	out     io.Writer // where touches are written
	path    string
	kind    touchKind
	w, h    int  // the picture's size, by which the pointer is placed
	turned  int  // 0: the picture is the touch screen's way up; 1 or 3: on its side, one way or the other
	down    bool // a finger is down
	x, y    int
	number  int32
	taps    int // how many there have been: the first few are put in the log
	failed  bool
	tell    func(why string)
	scratch []byte
}

// openTouch finds the touch screen and readies it for a picture of the
// size given.
func openTouch(w, h, rotate int, tell func(string)) (*kindleTouch, error) {
	f, path, kind, err := findTouch()
	if err != nil {
		return nil, err
	}
	t := &kindleTouch{f: f, out: f, path: path, kind: kind, w: w, h: h, tell: tell}
	// The touch screen always answers the same way up. If the picture is
	// wide and the touch screen tall (or the other way about), the Kindle
	// has turned the picture on its side.
	if (w > h) != (kind.x1-kind.x0 > kind.y1-kind.y0) {
		t.turned = 1
		if rotate == 3 || rotate == 0 {
			t.turned = 3
		}
		log.Printf("input: the picture is on its side (the Kindle says turn %d): taps are placed by a best guess", rotate)
	}
	log.Printf("input: taps are written to %s, the touch screen %v", path, kind)
	return t, nil
}

// place turns a place in the picture into one on the touch screen.
func (t *kindleTouch) place(x, y int) (int32, int32) {
	fx := float64(min(max(x, 0), t.w-1)) / float64(max(t.w-1, 1))
	fy := float64(min(max(y, 0), t.h-1)) / float64(max(t.h-1, 1))
	switch t.turned {
	case 1:
		fx, fy = 1-fy, fx
	case 3:
		fx, fy = fy, 1-fx
	}
	k := t.kind
	return k.x0 + int32(fx*float64(k.x1-k.x0)+0.5), k.y0 + int32(fy*float64(k.y1-k.y0)+0.5)
}

// write sends a list of (kind, code, value) to the touch screen as one
// report.
func (t *kindleTouch) write(events ...[3]int32) {
	head := int(unsafe.Sizeof(syscall.Timeval{}))
	b := t.scratch[:0]
	for _, e := range append(events, [3]int32{evSyn, synReport, 0}) {
		at := len(b)
		b = append(b, make([]byte, head+8)...)
		binary.LittleEndian.PutUint16(b[at+head:], uint16(e[0]))
		binary.LittleEndian.PutUint16(b[at+head+2:], uint16(e[1]))
		binary.LittleEndian.PutUint32(b[at+head+4:], uint32(e[2]))
	}
	t.scratch = b
	n, err := t.out.Write(b)
	if err == nil && n != len(b) {
		err = fmt.Errorf("only %d of %d bytes were taken", n, len(b))
	}
	if err != nil {
		if !t.failed {
			log.Printf("input: %s did not take a touch: %v", t.path, err)
			t.tell("Taps cannot be passed on: the Kindle's touch screen did not take them (" + err.Error() + ").")
		}
		t.failed = true
	} else if t.failed {
		t.failed = false
		t.tell("")
	}
}

// touch says where the finger is: put down if first is set.
func (t *kindleTouch) touch(first bool) {
	k := t.kind
	tx, ty := t.place(t.x, t.y)
	var ev [][3]int32
	if k.slot {
		ev = append(ev, [3]int32{evAbs, absSlot, 0})
	}
	if first && k.id {
		t.number = t.number%30000 + 1
		ev = append(ev, [3]int32{evAbs, absTrackingID, t.number})
	}
	ev = append(ev, [3]int32{evAbs, absMTX, tx}, [3]int32{evAbs, absMTY, ty})
	if first && k.major {
		ev = append(ev, [3]int32{evAbs, absMajor, max(min(k.majorMax/8, 8), 1)})
	}
	if first && k.pressure {
		ev = append(ev, [3]int32{evAbs, absPress, max(k.pressureMax/4, 1)})
	}
	if first && k.touch {
		ev = append(ev, [3]int32{evKey, btnTouch, 1})
	}
	if first && k.finger {
		ev = append(ev, [3]int32{evKey, btnToolFinger, 1})
	}
	if k.plainXY {
		ev = append(ev, [3]int32{evAbs, absX, tx}, [3]int32{evAbs, absY, ty})
	}
	if !k.id {
		ev = append(ev, [3]int32{evSyn, synMTReport, 0}) // (the older way: each finger's report is closed)
	}
	t.write(ev...)
}

// lift takes the finger off.
func (t *kindleTouch) lift() {
	k := t.kind
	var ev [][3]int32
	if k.slot {
		ev = append(ev, [3]int32{evAbs, absSlot, 0})
	}
	if k.pressure {
		ev = append(ev, [3]int32{evAbs, absPress, 0})
	}
	if k.major {
		ev = append(ev, [3]int32{evAbs, absMajor, 0})
	}
	if k.id {
		ev = append(ev, [3]int32{evAbs, absTrackingID, -1})
	}
	if k.touch {
		ev = append(ev, [3]int32{evKey, btnTouch, 0})
	}
	if k.finger {
		ev = append(ev, [3]int32{evKey, btnToolFinger, 0})
	}
	if !k.id {
		ev = append(ev, [3]int32{evSyn, synMTReport, 0})
	}
	t.write(ev...)
}

func (t *kindleTouch) move(x, y int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if x == t.x && y == t.y {
		return
	}
	t.x, t.y = x, y
	if t.down {
		t.touch(false)
	}
}

func (t *kindleTouch) button(b int, down bool, x, y int) {
	if b != 0 {
		return // a finger is the left button; there is nothing else to press
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.x, t.y = x, y
	switch {
	case down && !t.down:
		t.down = true
		if t.taps++; t.taps <= 5 {
			tx, ty := t.place(x, y)
			log.Printf("input: tap %d at %d,%d of the %dx%d picture: written to %s as %d,%d", t.taps, x, y, t.w, t.h, t.path, tx, ty)
		}
		t.touch(true)
	case !down && t.down:
		t.down = false
		t.lift()
	}
}

func (t *kindleTouch) scroll(int, bool) {}
func (t *kindleTouch) key(int, bool)    {}

func (t *kindleTouch) close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.down {
		t.lift()
	}
	t.down = false
	if t.f != nil {
		t.f.Close()
		t.f = nil
	}
}

// ---------- staying awake ----------

func lipcGet(service, prop string) string {
	out, err := exec.Command("lipc-get-prop", service, prop).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func lipcSet(service, prop, value string) {
	if out, err := exec.Command("lipc-set-prop", service, prop, value).CombinedOutput(); err != nil {
		log.Printf("the Kindle would not be told %s %s=%s: %v %s", service, prop, value, err, strings.TrimSpace(string(out)))
	}
}

// kindleCharging reports whether the Kindle is on a charger.
func kindleCharging() bool {
	if lipcGet("com.lab126.powerd", "isCharging") == "1" {
		return true
	}
	// A full battery on a charger may not count as charging.
	files, _ := filepath.Glob("/sys/class/power_supply/*/online")
	for _, f := range files {
		if strings.Contains(f, "bat") {
			continue
		}
		if b, err := os.ReadFile(f); err == nil && strings.TrimSpace(string(b)) == "1" {
			return true
		}
	}
	return false
}

// running reports whether a program of that name is running.
func running(name string) bool {
	for _, pid := range pids() {
		if procName(pid) == name {
			return true
		}
	}
	return false
}

// keepAwake keeps the Kindle from going to sleep while a client is
// connected or it is on a charger, and lets it sleep otherwise. It only
// ever undoes what it did itself, and not while the Homelab app, which
// keeps the Kindle awake for its own reasons, is open.
func keepAwake() {
	keeping, clientsBefore, charging := false, 0, false
	var told, asked time.Time
	for {
		sessMu.Lock()
		clients := len(sessions)
		sessMu.Unlock()
		if time.Since(asked) >= 5*time.Second {
			charging, asked = kindleCharging(), time.Now()
		}
		want := clients > 0 || charging
		switch {
		case want && (!keeping || time.Since(told) > time.Minute):
			// Said again every minute: another program may have said
			// otherwise meanwhile.
			lipcSet("com.lab126.powerd", "preventScreenSaver", "1")
			if !keeping {
				log.Printf("power: keeping the Kindle awake (clients: %d, on a charger: %v)", clients, charging)
			}
			keeping, told = true, time.Now()
		case !want && keeping:
			keeping = false
			if running("homelab-kindle") {
				log.Print("power: no client and no charger; the Homelab app is open and decides whether the Kindle sleeps")
			} else {
				lipcSet("com.lab126.powerd", "preventScreenSaver", "0")
				log.Print("power: no client and no charger: the Kindle may sleep")
			}
		}
		if clients > 0 && clientsBefore == 0 {
			// Someone has come to look: wake the screen if it was dozing.
			if s := lipcGet("com.lab126.powerd", "state"); s != "" && s != "active" {
				lipcSet("com.lab126.powerd", "wakeUp", "1")
			}
		}
		clientsBefore = clients
		time.Sleep(time.Second)
	}
}

// ---------- being reachable ----------

// A Kindle turns away everything that comes to it from the network
// unless a rule says otherwise. kindleDoor adds the rule that lets
// clients reach this server's port (or takes it away again). The rules
// are the Kindle's to rebuild when it likes, so the server looks every
// minute that its own is still there.
func kindleDoor(open bool) {
	rule := []string{"INPUT", "-p", "tcp", "--dport", proto.DefaultPort, "-j", "ACCEPT"}
	there := exec.Command("iptables", append([]string{"-C"}, rule...)...).Run() == nil
	switch {
	case open && !there:
		if out, err := exec.Command("iptables", append([]string{"-I"}, rule...)...).CombinedOutput(); err != nil {
			log.Printf("network: the Kindle's firewall could not be told to let clients in (%v %s). If no client can connect, that is why.", err, strings.TrimSpace(string(out)))
		} else {
			log.Print("network: told the Kindle's firewall to let clients reach port ", proto.DefaultPort)
		}
	case !open && there:
		exec.Command("iptables", append([]string{"-D"}, rule...)...).Run()
	}
}

// ---------- starting, stopping, and going back ----------

// appendLog is a log file opened only for as long as each line takes to
// write, so that the drive it is on can be handed to a computer over USB
// while the server runs.
type appendLog string

func (a appendLog) Write(p []byte) (int, error) {
	f, err := os.OpenFile(string(a), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return len(p), nil // (the drive is away: the line is lost, nothing more)
	}
	defer f.Close()
	return f.Write(p)
}

func kindleStarting() {
	go keepAwake()
	go func() {
		for {
			kindleDoor(true)
			time.Sleep(time.Minute)
		}
	}()
	go func() {
		// A minute without trouble: this version has proved itself, and
		// starting it did not upset the Kindle.
		time.Sleep(time.Minute)
		if raw, err := os.ReadFile(kindleTrial()); err == nil {
			log.Printf("update: version %s has run for a minute and is kept", strings.TrimSpace(string(raw)))
			os.Remove(kindleTrial())
		}
		os.Remove(kindleStarts())
	}()
}

// sameFiles reports whether two files hold the same.
func sameFiles(a, b string) bool {
	sum := func(path string) ([]byte, bool) {
		f, err := os.Open(path)
		if err != nil {
			return nil, false
		}
		defer f.Close()
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			return nil, false
		}
		return h.Sum(nil), true
	}
	x, ok1 := sum(a)
	y, ok2 := sum(b)
	return ok1 && ok2 && bytes.Equal(x, y)
}

// kindleCopy puts a fresh copy of the program kept on the drive where it
// runs from. The Kindle's temporary folder is memory, and not much of
// it: if this program is itself such a copy (the installer and the
// start-up job run from one), that copy is given the second name instead
// of being made twice.
func kindleCopy() error {
	run := kindleRunPath()
	self, selfErr := selfPath()
	if _, err := os.Stat(kindleProgram()); err != nil {
		if selfErr == nil && self == run {
			return nil // (the drive is away, but the copy is this one)
		}
		return err
	}
	if selfErr == nil && self != run && filepath.Dir(self) == filepath.Dir(run) && sameFiles(self, kindleProgram()) {
		os.Remove(run)
		if os.Link(self, run) == nil {
			return nil
		}
	}
	if sameFiles(run, kindleProgram()) {
		return nil
	}
	in, err := os.Open(kindleProgram())
	if err != nil {
		return err
	}
	defer in.Close()
	os.Remove(run) // (room for the new one first; nothing is running from it, or it would not be replaced)
	out, err := os.OpenFile(run, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		return err
	}
	if _, err = io.Copy(out, in); err == nil {
		err = out.Close()
	} else {
		out.Close()
	}
	if err != nil {
		os.Remove(run)
		return fmt.Errorf("no room for a copy to run from (%w)", err)
	}
	return os.Chmod(run, 0755)
}

// kindleStart starts the server in the background from a fresh copy.
func kindleStart() error {
	if runningCopy() != 0 {
		return nil
	}
	if err := kindleCopy(); err != nil {
		return err
	}
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer null.Close()
	cmd := exec.Command(kindleRunPath(), "run")
	cmd.Dir = "/"
	cmd.Stdin, cmd.Stdout, cmd.Stderr = null, null, null
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	os.WriteFile(qnapPidFile, []byte(strconv.Itoa(cmd.Process.Pid)+"\n"), 0644)
	cmd.Process.Release()
	return nil
}

// kindleGoBack puts back the version before, if a new one was on trial
// and never proved itself. It reports which version was given up.
func kindleGoBack() (gaveUp string, went bool) {
	raw, err := os.ReadFile(kindleTrial())
	if err != nil {
		return "", false
	}
	os.Remove(kindleTrial())
	prev := kindleProgram() + ".prev"
	if _, err := os.Stat(prev); err != nil {
		return "", false
	}
	if err := os.Rename(prev, kindleProgram()); err != nil {
		return "", false
	}
	return strings.TrimSpace(string(raw)), true
}

// kindleBoot is what the Kindle's start-up job runs. It never asks
// anything of the Kindle that could hold its start-up back, and leaves
// well alone if starting Deskbridge looks to be upsetting it.
func kindleBoot() {
	note := appendLog(filepath.Join(kindleDir(), "log.txt"))
	say := func(format string, a ...any) {
		fmt.Fprintf(note, time.Now().Format("2006/01/02 15:04:05 ")+format+"\n", a...)
	}
	if _, err := os.Stat(kindleOff()); err == nil {
		say("start-up: disable.txt is in the folder: not starting")
		return
	}
	if gaveUp, went := kindleGoBack(); went {
		say("start-up: version %s was put in and the Kindle restarted before it had run a minute: gone back to the version before", gaveUp)
	}
	n := 0
	if raw, err := os.ReadFile(kindleStarts()); err == nil {
		n, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
	}
	if n >= 3 {
		say("start-up: the Kindle has restarted three times within a minute of Deskbridge starting, so Deskbridge is leaving it alone. Tap Deskbridge in the library to start it again.")
		return
	}
	os.WriteFile(kindleStarts(), []byte(strconv.Itoa(n+1)+"\n"), 0644)
	if err := kindleStart(); err != nil {
		say("start-up: could not start: %v", err)
	}
}

// kindleReplace puts a new version in place of this one, keeping this
// one to go back to, and marks the new one as on trial.
func kindleReplace(program []byte) error {
	next := kindleRunPath() + ".next"
	if err := os.WriteFile(next, program, 0755); err != nil {
		os.Remove(next)
		return err
	}
	// It must at least run here and say what it is.
	cmd := exec.Command(next, "version")
	cmd.WaitDelay = 2 * time.Second
	done := make(chan struct{})
	var said []byte
	var runErr error
	go func() { said, runErr = cmd.Output(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		if cmd.Process != nil {
			cmd.Process.Kill()
		}
		<-done
		runErr = errors.New("it did not answer")
	}
	version := strings.TrimSpace(string(said))
	if runErr != nil || version == "" || len(version) > 40 {
		os.Remove(next)
		return fmt.Errorf("the new version does not run on this Kindle (%v)", runErr)
	}
	main := kindleProgram()
	if err := os.WriteFile(main+".new", program, 0755); err != nil {
		os.Remove(main + ".new")
		os.Remove(next)
		return err
	}
	os.Remove(main + ".prev")
	if err := os.Rename(main, main+".prev"); err != nil && !os.IsNotExist(err) {
		os.Remove(main + ".new")
		os.Remove(next)
		return err
	}
	if err := os.Rename(main+".new", main); err != nil {
		os.Rename(main+".prev", main)
		os.Remove(next)
		return err
	}
	os.WriteFile(kindleTrial(), []byte(version+"\n"), 0644)
	exec.Command("sync").Run()
	return nil
}

// kindleRestart starts the version kindleReplace put in, in place of
// this one. If it cannot be started, this one carries on and the new one
// is taken out again.
func kindleRestart() {
	run := kindleRunPath()
	err := os.Rename(run+".next", run)
	if err == nil {
		err = syscall.Exec(run, []string{run, "run"}, os.Environ())
	}
	log.Print("update: the new version could not be started: ", err, ". Carrying on with this one.")
	kindleGoBack()
	kindleCopy()
	installing.Store(false)
}

// ---------- installing, and what to tell the person ----------

// rootWritable makes the Kindle's own system writable, or read-only
// again.
func rootWritable(yes bool) {
	word := "ro"
	if yes {
		word = "rw"
	}
	if exec.Command("mntroot", word).Run() != nil {
		exec.Command("mount", "-o", "remount,"+word, "/").Run()
	}
}

// kindleSetJob writes the start-up job, or takes it away. It reports
// what stood in the way, if anything did.
func kindleSetJob(on bool) error {
	have, err := os.ReadFile(kindleJob)
	if on && err == nil && string(have) == kindleJobText {
		return nil
	}
	if !on && os.IsNotExist(err) {
		return nil
	}
	if _, err := os.Stat(filepath.Dir(kindleJob)); err != nil {
		return errors.New("this Kindle has no " + filepath.Dir(kindleJob) + ", where such jobs are kept")
	}
	rootWritable(true)
	defer rootWritable(false)
	if !on {
		err = os.Remove(kindleJob)
	} else if err = os.WriteFile(kindleJob+".new", []byte(kindleJobText), 0644); err == nil {
		err = os.Rename(kindleJob+".new", kindleJob)
	}
	exec.Command("sync").Run()
	if err != nil {
		os.Remove(kindleJob + ".new")
		return fmt.Errorf("the Kindle's own system could not be written to (%v)", err)
	}
	return nil
}

// kindleShow puts lines on the Kindle's screen, over whatever is there,
// and says them to whoever ran this.
func kindleShow(lines []string) {
	for i, l := range lines {
		fmt.Println(l)
		if len(l) > 56 {
			l = l[:56]
		}
		l += strings.Repeat(" ", 56-len(l))
		if exec.Command("eips", "2", strconv.Itoa(6+i), l).Run() != nil {
			for _, p := range []string{"fbink", "/mnt/us/libkh/bin/fbink", "/var/local/kmc/bin/fbink", "/mnt/us/koreader/fbink"} {
				if exec.Command(p, "-q", "-x", "2", "-y", strconv.Itoa(6+i), l).Run() == nil {
					break
				}
			}
		}
	}
}

// kindleInstall is what tapping Deskbridge in the Kindle's library runs:
// it sets Deskbridge to start with the Kindle, starts it now, and shows
// what a client needs. With disable.txt in the folder it does the
// opposite: stops it and takes the start-up job away.
func kindleInstall() {
	if os.Getuid() != 0 {
		kindleShow([]string{"Deskbridge: this needs to run as the Kindle's", "administrator, and was not given that. Nothing done."})
		os.Exit(1)
	}
	if _, err := os.Stat(kindleProgram()); err != nil {
		kindleShow([]string{"Deskbridge: the folder 'deskbridge' with the file", "'" + programName() + "' must be at the top of", "the Kindle's drive. Nothing done."})
		os.Exit(1)
	}
	if _, err := os.Stat(kindleOff()); err == nil {
		qnapStop()
		kindleDoor(false)
		lines := []string{"", "Deskbridge is OFF (disable.txt is in its folder).", "It is stopped and will not start with the Kindle."}
		if err := kindleSetJob(false); err != nil {
			lines = append(lines, "Its start-up job could not be removed:", err.Error(), "It does nothing while disable.txt is there.")
		}
		kindleShow(append(lines, "To switch it on: delete disable.txt, tap this again.", ""))
		return
	}
	os.Remove(kindleStarts())
	os.Remove(kindleTrial())
	jobErr := kindleSetJob(true)
	qnapStop()
	startErr := kindleStart()
	time.Sleep(3 * time.Second)
	lines := []string{"", "Deskbridge " + proto.Version}
	switch {
	case startErr != nil:
		lines = append(lines, "COULD NOT START: "+startErr.Error())
	case runningCopy() == 0:
		lines = append(lines, "STARTED BUT STOPPED AGAIN. See deskbridge/log.txt")
	default:
		lines = append(lines, "is running.")
	}
	lines = append(lines, "Address:  "+strings.Join(addresses(), ", ")+"  port "+proto.DefaultPort)
	if pw := readPassword(); pw != "" {
		lines = append(lines, "Password: "+pw)
	}
	if jobErr != nil {
		lines = append(lines, "Starts with the Kindle: NO.", jobErr.Error(), "Tap this after each restart to start it.")
	} else {
		lines = append(lines, "Starts with the Kindle: yes.")
	}
	lines = append(lines, "(Also in deskbridge/status.txt on the drive.)", "")
	kindleShow(lines)
	os.WriteFile(filepath.Join(kindleDir(), "status.txt"), []byte(strings.Join(lines, "\r\n")+"\r\n"), 0600)
}

func kindleStatus() {
	fmt.Println("Deskbridge", proto.Version, "for", systemName())
	if pid := runningCopy(); pid != 0 {
		fmt.Println("Service: running (program", strconv.Itoa(pid)+").")
	} else {
		fmt.Println("Service: not running. Tap Deskbridge in the Kindle's library.")
	}
	if have, err := os.ReadFile(kindleJob); err == nil && string(have) == kindleJobText {
		fmt.Println("Starts with the Kindle: yes.")
	} else {
		fmt.Println("Starts with the Kindle: no.")
	}
	if pw := readPassword(); pw != "" {
		fmt.Println("Password:", pw)
	}
	fmt.Println("Addresses:", strings.Join(addresses(), ", "), "  port", proto.DefaultPort)
}

// kindleProbe says everything about this Kindle that bears on showing
// its screen and passing on taps, into probe.txt in the folder on the
// drive. It holds no password and no address.
func kindleProbe() {
	file := filepath.Join(kindleDir(), "probe.txt")
	var out io.Writer = os.Stdout
	if f, err := os.Create(file); err == nil {
		defer f.Close()
		out = io.MultiWriter(os.Stdout, f)
	}
	say := func(format string, a ...any) { fmt.Fprintf(out, format+"\r\n", a...) }
	sh := func(name, script string) {
		cmd := exec.Command("sh", "-c", script)
		cmd.WaitDelay = 2 * time.Second
		done := make(chan []byte, 1)
		go func() { o, _ := cmd.CombinedOutput(); done <- o }()
		select {
		case o := <-done:
			say("%s: %s", name, strings.Join(strings.Fields(strings.ReplaceAll(string(o), "\n", " / ")), " "))
		case <-time.After(6 * time.Second):
			if cmd.Process != nil {
				cmd.Process.Kill()
			}
			say("%s: did not answer", name)
		}
	}
	say("Deskbridge %s for %s: what this Kindle says.", proto.Version, systemName())
	sh("Kernel", "uname -rm")
	sh("Firmware", "cat /etc/prettyversion.txt 2>/dev/null | head -c 200")
	sh("Running as", "id -u")
	sh("Has", "for t in eips fbink lipc-set-prop lipc-get-prop mntroot initctl setsid; do which $t 2>/dev/null || echo no-$t; done")
	sh("The system's storage", "grep -E ' (/|/mnt/us|/tmp|/var/local) ' /proc/mounts | cut -c1-110")
	sh("Room", "df -k /tmp /mnt/us /var/local 2>/dev/null | tail -n +2 | awk '{print $6\": \"$4\" KB free\"}'")
	sh("Start-up jobs folder", "ls -d /etc/upstart 2>&1; ls /etc/upstart 2>/dev/null | wc -l")
	if have, err := os.ReadFile(kindleJob); err == nil {
		say("Deskbridge's start-up job: there (%v)", map[bool]string{true: "as this version writes it", false: "but not as this version writes it"}[string(have) == kindleJobText])
	} else {
		say("Deskbridge's start-up job: not there")
	}
	sh("Firewall", "iptables -L INPUT -n 2>&1 | head -1; echo rules: $(iptables -S INPUT 2>/dev/null | wc -l); iptables -C INPUT -p tcp --dport "+proto.DefaultPort+" -j ACCEPT 2>/dev/null && echo Deskbridge is let in || echo Deskbridge is not let in")
	sh("Programs", "ps 2>/dev/null | grep -E 'homelab-kindle|deskbridge|awesome|Xorg|cvm|KPPMainApp|koreader' | grep -v grep | awk '{print $NF}' | sort | uniq -c | head -12")
	sh("Power", "echo state=$(lipc-get-prop com.lab126.powerd state) charging=$(lipc-get-prop com.lab126.powerd isCharging) keptAwake=$(lipc-get-prop com.lab126.powerd preventScreenSaver)")
	say("On a charger, as Deskbridge reads it: %v", kindleCharging())
	// The screen.
	if fb, err := openFrameBuffer(); err != nil {
		say("Screen: %v", err)
	} else {
		say("Screen: %q, %dx%d (memory %dx%d, %d bytes), %d bits a dot, greyscale %d, rows of %d bytes, starting at %d, turned %d", fb.id, fb.w, fb.h, fb.virtW, fb.virt, fb.memory, fb.bits, fb.greyscale, fb.line, fb.offset, fb.rotate)
		began := time.Now()
		raw, err := fb.read(nil)
		if err != nil {
			say("Screen: could not be read: %v", err)
		} else {
			took := time.Since(began)
			pix := make([]byte, fb.w*fb.h*4)
			began = time.Now()
			fb.convert(pix, raw, 0, fb.h)
			say("Screen: read in %v, made ready in %v.", took.Round(time.Millisecond/10), time.Since(began).Round(time.Millisecond/10))
			img := image.NewGray(image.Rect(0, 0, fb.w, fb.h))
			for i := 0; i < fb.w*fb.h; i++ {
				img.Pix[i] = pix[i*4+1]
			}
			name := filepath.Join(kindleDir(), "deskbridge-screen.png")
			if f, err := os.Create(name); err == nil {
				err = png.Encode(f, img)
				f.Close()
				say("Screen: saved as deskbridge-screen.png (%v): it should be what the Kindle showed when this ran.", err)
			}
		}
		fb.f.Close()
	}
	// Input devices.
	names, _ := filepath.Glob("/dev/input/event*")
	for _, n := range names {
		f, err := os.OpenFile(n, os.O_RDWR, 0)
		if err != nil {
			say("Input %s: %v", n, err)
			continue
		}
		if k, ok := askTouch(f); ok {
			err := ioctlValue(f, evGrab, 1)
			if err == nil {
				ioctlValue(f, evGrab, 0)
			}
			say("Input %s: a touch screen: %v. Kept by another program: %v", n, k, errors.Is(err, syscall.EBUSY))
			kindleShow([]string{"", "Deskbridge probe: TAP THE SCREEN ONCE NOW", "(anywhere; you have eight seconds)", ""})
			say("Input %s: what a tap looks like (kind code value):%s", n, watchTouch(f, 8*time.Second))
		} else {
			var name [80]byte
			ioctlFile(f, 0x80504506, unsafe.Pointer(&name[0]))
			say("Input %s: %q, not a touch screen", n, string(bytes.TrimRight(name[:], "\x00")))
		}
		f.Close()
	}
	if _, err := os.Stat("/dev/uinput"); err == nil {
		say("Input: devices can be made here (/dev/uinput).")
	} else {
		say("Input: no /dev/uinput.")
	}
	if raw, err := os.ReadFile(filepath.Join(kindleDir(), "log.txt")); err == nil {
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		say("The end of the log:")
		for _, l := range lines[max(len(lines)-25, 0):] {
			if !strings.Contains(l, "listening on") { // (that line holds addresses)
				say("  %s", strings.TrimSpace(l))
			}
		}
	}
	kindleShow([]string{"", "Deskbridge probe: done. Connect the Kindle to a", "computer and send deskbridge/probe.txt", "and deskbridge/deskbridge-screen.png", ""})
}

// watchTouch reads what the touch screen reports for a while: up to
// sixty things.
func watchTouch(f *os.File, d time.Duration) string {
	head := int(unsafe.Sizeof(syscall.Timeval{}))
	var sb strings.Builder
	seen := 0
	end := time.Now().Add(d)
	syscall.SetNonblock(int(f.Fd()), true)
	b := make([]byte, (head+8)*32)
	for time.Now().Before(end) && seen < 60 {
		n, err := syscall.Read(int(f.Fd()), b)
		if err != nil || n <= 0 {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		for at := 0; at+head+8 <= n && seen < 60; at += head + 8 {
			kind := binary.LittleEndian.Uint16(b[at+head:])
			code := binary.LittleEndian.Uint16(b[at+head+2:])
			val := int32(binary.LittleEndian.Uint32(b[at+head+4:]))
			fmt.Fprintf(&sb, " %d %#x %d;", kind, code, val)
			seen++
		}
	}
	if seen == 0 {
		return " nothing was seen"
	}
	return sb.String()
}
