//go:build linux

package main

// A game controller held at the client, made to look like one plugged
// into this computer.
//
// The client reads its controller and sends its state whenever it changes
// (proto.MsgPad). Here that state is put onto a controller made in
// software through the kernel's uinput, the way the keyboard and mouse
// are. It describes itself as a wired Xbox 360 controller, buttons and
// sticks laid out exactly as Linux lays out a real one, so the game menu
// and the emulators treat it as the controller they know best.
//
// It exists only while a client is using a controller: it appears with
// the first state a client sends and goes when that client does, so that
// with nobody connected the computer's own controllers are first again.

import (
	"encoding/binary"
	"log"
	"sync"
	"unsafe"

	"deskbridge/internal/proto"
)

const (
	padStateSize = 12

	uiSetAbsBit = 0x40045567
	uiAbsSetup  = 0x401c5504
	evAbs       = 3

	absX, absY, absZ, absRX, absRY, absRZ = 0, 1, 2, 3, 4, 5
	absHat0X, absHat0Y                    = 0x10, 0x11

	btnA, btnB, btnX, btnY       = 0x130, 0x131, 0x133, 0x134
	btnTL, btnTR                 = 0x136, 0x137
	btnSelect, btnStart, btnMode = 0x13a, 0x13b, 0x13c
	btnThumbL, btnThumbR         = 0x13d, 0x13e
)

// padFeature is what is added to the features a client is told of.
func padFeature() byte {
	if hasPad() {
		return proto.FeatPad
	}
	return 0
}

// padButtons pairs each button as the client numbers it (XInput's bits)
// with the button a Linux Xbox controller reports.
var padButtons = []struct {
	bit  uint16
	code int
}{
	{0x1000, btnA}, {0x2000, btnB}, {0x4000, btnX}, {0x8000, btnY},
	{0x0100, btnTL}, {0x0200, btnTR},
	{0x0020, btnSelect}, {0x0010, btnStart}, {0x0400, btnMode},
	{0x0040, btnThumbL}, {0x0080, btnThumbR},
}

// padEvents turns a controller's state, and the state before it, into
// the events that take the one to the other: type, code, value triples.
// With no state before (nil), everything is said.
func padEvents(now, before []byte) []int {
	var ev []int
	b := binary.LittleEndian.Uint16(now)
	was, first := uint16(0), before == nil
	if !first {
		was = binary.LittleEndian.Uint16(before)
	}
	for _, pb := range padButtons {
		if down := b&pb.bit != 0; first || down != (was&pb.bit != 0) {
			v := 0
			if down {
				v = 1
			}
			ev = append(ev, evKey, pb.code, v)
		}
	}
	// The direction pad is two axes on Linux: left and up are -1.
	hat := func(buttons uint16, neg, pos uint16) int {
		switch {
		case buttons&neg != 0 && buttons&pos == 0:
			return -1
		case buttons&pos != 0 && buttons&neg == 0:
			return 1
		}
		return 0
	}
	if x := hat(b, 0x0004, 0x0008); first || x != hat(was, 0x0004, 0x0008) {
		ev = append(ev, evAbs, absHat0X, x)
	}
	if y := hat(b, 0x0001, 0x0002); first || y != hat(was, 0x0001, 0x0002) {
		ev = append(ev, evAbs, absHat0Y, y)
	}
	// Triggers: 0 to 255.
	for i, code := range []int{absZ, absRZ} {
		if first || now[2+i] != before[2+i] {
			ev = append(ev, evAbs, code, int(now[2+i]))
		}
	}
	// Sticks. The client's go up for positive; Linux's go down, so the
	// two up-and-down ones are turned over (and kept within range: the
	// most negative number has no positive twin).
	for i, code := range []int{absX, absY, absRX, absRY} {
		v := int(int16(binary.LittleEndian.Uint16(now[4+2*i:])))
		if first || v != int(int16(binary.LittleEndian.Uint16(before[4+2*i:]))) {
			if code == absY || code == absRY {
				v = -v
				if v > 32767 {
					v = 32767
				}
			}
			ev = append(ev, evAbs, code, v)
		}
	}
	return ev
}

// newUinputPad makes the controller.
func newUinputPad() (*uinputDevice, error) {
	keys := []int{btnA, btnB, btnX, btnY, btnTL, btnTR, btnSelect, btnStart, btnMode, btnThumbL, btnThumbR}
	// Each axis with its range, and for the sticks a little slack at
	// rest and in reading, as a real controller declares.
	axes := []struct{ code, min, max, fuzz, flat int }{
		{absX, -32768, 32767, 16, 128}, {absY, -32768, 32767, 16, 128},
		{absRX, -32768, 32767, 16, 128}, {absRY, -32768, 32767, 16, 128},
		{absZ, 0, 255, 0, 0}, {absRZ, 0, 255, 0, 0},
		{absHat0X, -1, 1, 0, 0}, {absHat0Y, -1, 1, 0, 0},
	}
	return newUinputWith("Microsoft X-Box 360 pad", 0x03, 0x045e, 0x028e, 0x0114, keys, nil, func(d *uinputDevice) error {
		if err := ioctl(d.f, uiSetEvBit, evAbs); err != nil {
			return err
		}
		for _, a := range axes {
			if err := ioctl(d.f, uiSetAbsBit, uintptr(a.code)); err != nil {
				return err
			}
			// struct uinput_abs_setup: the axis (u16, then two unused
			// bytes), and its value, least, most, fuzz, flat and
			// resolution (s32 each).
			var setup [28]byte
			binary.LittleEndian.PutUint16(setup[0:], uint16(a.code))
			binary.LittleEndian.PutUint32(setup[8:], uint32(int32(a.min)))
			binary.LittleEndian.PutUint32(setup[12:], uint32(int32(a.max)))
			binary.LittleEndian.PutUint32(setup[16:], uint32(int32(a.fuzz)))
			binary.LittleEndian.PutUint32(setup[20:], uint32(int32(a.flat)))
			if err := ioctl(d.f, uiAbsSetup, uintptr(unsafe.Pointer(&setup[0]))); err != nil {
				return err
			}
		}
		return nil
	})
}

// padHub is the one controller, and whose it is.
type padHub struct {
	mu     sync.Mutex
	dev    *uinputDevice
	owner  *session
	last   []byte
	failed bool
}

var pads padHub

// set puts a client's controller state onto the controller, making the
// controller if this is the first. One client's controller at a time:
// while one is in use, another client's is left alone.
func (h *padHub) set(s *session, state []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.failed || (h.owner != nil && h.owner != s) {
		return
	}
	if h.dev == nil {
		dev, err := newUinputPad()
		if err != nil {
			log.Print("controller: one could not be made (/dev/uinput): ", err)
			h.failed = true
			return
		}
		h.dev, h.owner, h.last = dev, s, nil
		log.Printf("%s: a game controller at the client is in use", s.remote)
		s.note("a game controller at the client is in use")
	}
	now := append([]byte(nil), state[:padStateSize]...)
	if ev := padEvents(now, h.last); len(ev) > 0 {
		h.dev.emit(ev...)
	}
	h.last = now
}

// drop takes the controller away when the client it belongs to goes.
func (h *padHub) drop(s *session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.owner != s || h.dev == nil {
		return
	}
	// Everything let go first, so nothing is left held in a game.
	if ev := padEvents(make([]byte, padStateSize), h.last); len(ev) > 0 {
		h.dev.emit(ev...)
	}
	h.dev.close()
	h.dev, h.owner, h.last = nil, nil, nil
}
