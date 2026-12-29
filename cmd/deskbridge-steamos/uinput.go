//go:build linux

package main

// A keyboard and a mouse made in software, through the kernel's uinput.
//
// Used in Game mode. There the screen belongs to gamescope, which takes
// keys and mouse movement only from input devices, as if they were plugged
// in; these are such devices. SteamOS lets the signed-in user create them
// (Steam does the same for its controllers).
//
// gamescope moves its pointer by however far a mouse says it moved, with
// no acceleration, and stops it at the edges of the screen. A mouse cannot
// say "go to this point", so to put the pointer somewhere it is first run
// into the top left corner, where its position is certain, and then moved
// out from there.

import (
	"encoding/binary"
	"errors"
	"os"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	uiSetEvBit   = 0x40045564
	uiSetKeyBit  = 0x40045565
	uiSetRelBit  = 0x40045566
	uiDevSetup   = 0x405c5503
	uiDevCreate  = 0x5501
	uiDevDestroy = 0x5502

	evSyn, evKey, evRel = 0, 1, 2
	relX, relY          = 0, 1
	relHWheel, relWheel = 6, 8
	relWheelHi          = 11
	relHWheelHi         = 12
	btnLeft             = 0x110
)

type uinputDevice struct{ f *os.File }

func ioctl(f *os.File, req, arg uintptr) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), req, arg); e != 0 {
		return e
	}
	return nil
}

func newUinput(name string, product uint16, keys []int, rels []int) (*uinputDevice, error) {
	return newUinputWith(name, 0x06 /* BUS_VIRTUAL */, 0x1209, product, 1, keys, rels, nil)
}

// newUinputWith makes a device that says it is of the given make (bus,
// vendor, product, version). more, if given, declares anything further
// the device has before it is created.
func newUinputWith(name string, bus, vendor, product, version uint16, keys []int, rels []int, more func(*uinputDevice) error) (*uinputDevice, error) {
	f, err := os.OpenFile("/dev/uinput", os.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*uinputDevice, error) { f.Close(); return nil, err }
	if err := ioctl(f, uiSetEvBit, evKey); err != nil {
		return fail(err)
	}
	for _, k := range keys {
		if err := ioctl(f, uiSetKeyBit, uintptr(k)); err != nil {
			return fail(err)
		}
	}
	if len(rels) > 0 {
		if err := ioctl(f, uiSetEvBit, evRel); err != nil {
			return fail(err)
		}
		for _, r := range rels {
			if err := ioctl(f, uiSetRelBit, uintptr(r)); err != nil {
				return fail(err)
			}
		}
	}
	// struct uinput_setup: bus, vendor, product, version (u16 each), a
	// name of 80 bytes, and a u32.
	if more != nil {
		if err := more(&uinputDevice{f}); err != nil {
			return fail(err)
		}
	}
	var setup [92]byte
	binary.LittleEndian.PutUint16(setup[0:], bus)
	binary.LittleEndian.PutUint16(setup[2:], vendor)
	binary.LittleEndian.PutUint16(setup[4:], product)
	binary.LittleEndian.PutUint16(setup[6:], version)
	copy(setup[8:8+79], name)
	if err := ioctl(f, uiDevSetup, uintptr(unsafe.Pointer(&setup[0]))); err != nil {
		return fail(err)
	}
	if err := ioctl(f, uiDevCreate, 0); err != nil {
		return fail(err)
	}
	return &uinputDevice{f}, nil
}

// emit sends events, given as type, code, value triples, and marks the end
// of the group.
func (d *uinputDevice) emit(events ...int) {
	buf := make([]byte, 0, (len(events)/3+1)*24)
	add := func(typ, code, value int) {
		var e [24]byte // struct input_event: a 16-byte time, then type, code, value
		binary.LittleEndian.PutUint16(e[16:], uint16(typ))
		binary.LittleEndian.PutUint16(e[18:], uint16(code))
		binary.LittleEndian.PutUint32(e[20:], uint32(int32(value)))
		buf = append(buf, e[:]...)
	}
	for i := 0; i+2 < len(events); i += 3 {
		add(events[i], events[i+1], events[i+2])
	}
	add(evSyn, 0, 0)
	d.f.Write(buf)
}

func (d *uinputDevice) close() {
	ioctl(d.f, uiDevDestroy, 0)
	d.f.Close()
}

// uinputInput is the input method for Game mode.
type uinputInput struct {
	mu       sync.Mutex
	keyboard *uinputDevice
	mouse    *uinputDevice
	made     time.Time
	x, y     int       // where the pointer is believed to be
	homed    time.Time // when it was last run into the corner
	buttons  int       // how many buttons are held
	wheel    [2]int    // wheel movement not yet amounting to a notch
	// pointing: the mouse is one that says where it is on a screen of
	// this size, not how far it moved (see newUinputPointing).
	pointing bool
	w, h     int
}

// pointRange is the range of each axis of a pointer that says where it
// is: the whole screen, whatever its size.
const pointRange = 65535

// newUinputPointing makes the keyboard, and a pointer that says where it
// is, as a drawing tablet or a virtual machine's mouse does. Under a
// compositor that is the only kind that can be put somewhere exactly: a
// mouse that says how far it moved has its movement stretched by the
// compositor's own idea of pointer speed.
func newUinputPointing(w, h int) (*uinputInput, error) {
	var keys []int
	for k := 1; k <= 248; k++ {
		keys = append(keys, k)
	}
	kb, err := newUinput("Deskbridge keyboard", 0xDB01, keys, nil)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return nil, errors.New("this user is not allowed to create input devices (/dev/uinput)")
		}
		return nil, errors.New("input devices could not be created (/dev/uinput): " + err.Error())
	}
	mouse, err := newUinputWith("Deskbridge pointer", 0x03, 0xDB00, 0xDB03, 1,
		[]int{btnLeft, btnLeft + 1, btnLeft + 2, btnLeft + 3, btnLeft + 4},
		[]int{relWheel, relHWheel, relWheelHi, relHWheelHi},
		func(d *uinputDevice) error {
			if err := ioctl(d.f, uiSetEvBit, evAbs); err != nil {
				return err
			}
			for _, axis := range []int{absX, absY} {
				if err := ioctl(d.f, uiSetAbsBit, uintptr(axis)); err != nil {
					return err
				}
				// struct uinput_abs_setup, as for the controller's axes
				// (gamepad.go): the axis, then its value, least and most.
				var setup [28]byte
				binary.LittleEndian.PutUint16(setup[0:], uint16(axis))
				binary.LittleEndian.PutUint32(setup[12:], pointRange)
				if err := ioctl(d.f, uiAbsSetup, uintptr(unsafe.Pointer(&setup[0]))); err != nil {
					return err
				}
			}
			return nil
		})
	if err != nil {
		kb.close()
		return nil, errors.New("a pointer device could not be created (/dev/uinput): " + err.Error())
	}
	return &uinputInput{keyboard: kb, mouse: mouse, made: time.Now(), pointing: true, w: max(w, 2), h: max(h, 2)}, nil
}

func newUinputInput() (*uinputInput, error) {
	var keys []int
	for k := 1; k <= 248; k++ {
		keys = append(keys, k)
	}
	kb, err := newUinput("Deskbridge keyboard", 0xDB01, keys, nil)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return nil, errors.New("this user is not allowed to create input devices (/dev/uinput)")
		}
		return nil, errors.New("input devices could not be created (/dev/uinput): " + err.Error())
	}
	mouse, err := newUinput("Deskbridge mouse", 0xDB02,
		[]int{btnLeft, btnLeft + 1, btnLeft + 2, btnLeft + 3, btnLeft + 4},
		[]int{relX, relY, relWheel, relHWheel, relWheelHi, relHWheelHi})
	if err != nil {
		kb.close()
		return nil, errors.New("a mouse device could not be created (/dev/uinput): " + err.Error())
	}
	return &uinputInput{keyboard: kb, mouse: mouse, made: time.Now()}, nil
}

// settle waits out the moment a new device takes to be noticed.
func (u *uinputInput) settle() {
	if d := time.Second - time.Since(u.made); d > 0 {
		time.Sleep(d)
	}
}

// setSize says how big the picture the client sees is, for a pointer that
// says where it is: positions arrive as places in that picture.
func (u *uinputInput) setSize(w, h int) {
	u.mu.Lock()
	u.w, u.h = max(w, 2), max(h, 2)
	u.mu.Unlock()
}

func (u *uinputInput) home() {
	u.mouse.emit(evRel, relX, -20000, evRel, relY, -20000)
	u.x, u.y = 0, 0
	u.homed = time.Now()
}

func (u *uinputInput) move(x, y int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.settle()
	u.moveLocked(x, y, false)
}

func (u *uinputInput) moveLocked(x, y int, exact bool) {
	if u.pointing {
		x, y = min(max(x, 0), u.w-1), min(max(y, 0), u.h-1)
		u.mouse.emit(evAbs, absX, x*pointRange/(u.w-1), evAbs, absY, y*pointRange/(u.h-1))
		u.x, u.y = x, y
		return
	}
	// Start from the corner the first time, and again before a click if
	// it has been a while, in case the pointer was moved by something
	// else (a game, the Deck's own trackpads). Never while a button is
	// held: that would drag whatever is held.
	if u.homed.IsZero() || (exact && u.buttons == 0 && time.Since(u.homed) > 3*time.Second) {
		u.home()
	}
	if dx, dy := x-u.x, y-u.y; dx != 0 || dy != 0 {
		u.mouse.emit(evRel, relX, dx, evRel, relY, dy)
	}
	u.x, u.y = max(x, 0), max(y, 0)
}

func (u *uinputInput) button(b int, down bool, x, y int) {
	if b < 0 || b > 4 {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.settle()
	u.moveLocked(x, y, down)
	v := 0
	if down {
		v = 1
		u.buttons++
	} else if u.buttons > 0 {
		u.buttons--
	}
	// Left, right, middle, back, forward: in Linux's order.
	u.mouse.emit(evKey, btnLeft+[]int{0, 1, 2, 3, 4}[b], v)
}

func (u *uinputInput) scroll(delta int, horizontal bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.settle()
	i, code, hi := 0, relWheel, relWheelHi
	if horizontal {
		i, code, hi = 1, relHWheel, relHWheelHi
	}
	u.wheel[i] += delta
	notches := u.wheel[i] / 120
	u.wheel[i] -= notches * 120
	if notches != 0 {
		u.mouse.emit(evRel, code, notches, evRel, hi, delta)
	} else {
		u.mouse.emit(evRel, hi, delta)
	}
}

func (u *uinputInput) key(code int, down bool) {
	if code < 1 || code > 248 {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.settle()
	v := 0
	if down {
		v = 1
	}
	u.keyboard.emit(evKey, code, v)
}

func (u *uinputInput) close() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.keyboard.close()
	u.mouse.close()
}
