//go:build linux

package main

// Just enough of the X11 protocol, spoken directly, to do three things in
// Desktop mode (when it is set to X11): read the screen, move the pointer
// and press keys. Nothing here needs a library on the Deck.
//
// Keys and pointer go through the XTEST extension, which every X server
// has: the server treats what it is told as if a real keyboard and mouse
// had done it. Key codes are Linux's own plus 8, as on every Linux X
// server.

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type x11 struct {
	mu      sync.Mutex
	nc      net.Conn
	r       *bufio.Reader
	seq     uint16
	root    uint32
	w, h    int
	bpp     int
	xtest   byte
	wheel   [2]int
	lastGeo time.Time
}

func pad4(n int) int { return (4 - n%4) % 4 }

// xauthCookie finds the key for a display in an Xauthority file.
func xauthCookie(path, display string) (name string, data []byte) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", nil
	}
	field := func() ([]byte, bool) {
		if len(raw) < 2 {
			return nil, false
		}
		n := int(binary.BigEndian.Uint16(raw))
		if len(raw) < 2+n {
			return nil, false
		}
		f := raw[2 : 2+n]
		raw = raw[2+n:]
		return f, true
	}
	for len(raw) >= 2 {
		raw = raw[2:] // family
		_, ok1 := field()
		number, ok2 := field()
		n, ok3 := field()
		d, ok4 := field()
		if !ok1 || !ok2 || !ok3 || !ok4 {
			break
		}
		if string(n) == "MIT-MAGIC-COOKIE-1" && (string(number) == display || len(number) == 0) {
			name, data = string(n), d
			if string(number) == display {
				break
			}
		}
	}
	return name, data
}

// dialX11 connects to a local display such as ":0".
func dialX11(display, xauthority string) (*x11, error) {
	num := strings.TrimPrefix(display, ":")
	if i := strings.IndexByte(num, '.'); i >= 0 {
		num = num[:i]
	}
	if _, err := strconv.Atoi(num); err != nil {
		return nil, errors.New("not a local display: " + display)
	}
	return dialX11At("/tmp/.X11-unix/X"+num, num, xauthority)
}

// dialX11At connects to the display with the given number through the
// given socket: its file, wherever that is, or (beginning with "@") its
// name that is not a file.
func dialX11At(socket, num, xauthority string) (*x11, error) {
	nc, err := net.DialTimeout("unix", socket, 3*time.Second)
	if err != nil {
		return nil, err
	}
	x := &x11{nc: nc, r: bufio.NewReaderSize(nc, 1<<20)}
	name, cookie := xauthCookie(xauthority, num)
	req := []byte{'l', 0, 11, 0, 0, 0, byte(len(name)), byte(len(name) >> 8), byte(len(cookie)), byte(len(cookie) >> 8), 0, 0}
	req = append(req, name...)
	req = append(req, make([]byte, pad4(len(name)))...)
	req = append(req, cookie...)
	req = append(req, make([]byte, pad4(len(cookie)))...)
	nc.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := nc.Write(req); err != nil {
		nc.Close()
		return nil, err
	}
	head := make([]byte, 8)
	if _, err := io.ReadFull(x.r, head); err != nil {
		nc.Close()
		return nil, err
	}
	body := make([]byte, int(binary.LittleEndian.Uint16(head[6:]))*4)
	if _, err := io.ReadFull(x.r, body); err != nil {
		nc.Close()
		return nil, err
	}
	if head[0] != 1 {
		nc.Close()
		reason := strings.TrimRight(string(body[:min(int(head[1]), len(body))]), "\x00")
		return nil, errors.New("the display refused the connection: " + reason)
	}
	if len(body) < 32 {
		nc.Close()
		return nil, errors.New("the display's greeting was cut short")
	}
	vendor := int(binary.LittleEndian.Uint16(body[16:]))
	screens, formats := int(body[20]), int(body[21])
	at := 32 + vendor + pad4(vendor)
	depthBpp := map[byte]int{}
	for i := 0; i < formats && at+8 <= len(body); i++ {
		depthBpp[body[at]] = int(body[at+1])
		at += 8
	}
	if screens < 1 || at+40 > len(body) {
		nc.Close()
		return nil, errors.New("the display has no screen")
	}
	x.root = binary.LittleEndian.Uint32(body[at:])
	x.w = int(binary.LittleEndian.Uint16(body[at+20:]))
	x.h = int(binary.LittleEndian.Uint16(body[at+22:]))
	x.bpp = depthBpp[body[at+38]]
	if x.bpp != 32 {
		nc.Close()
		return nil, fmt.Errorf("the display uses %d bits a pixel, which is not supported", x.bpp)
	}
	nc.SetDeadline(time.Time{})
	if op, err := x.extension("XTEST"); err == nil {
		x.xtest = op
	}
	return x, nil
}

// send writes one request. Callers hold mu.
func (x *x11) send(req []byte) error {
	x.seq++
	x.nc.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := x.nc.Write(req)
	return err
}

// reply reads up to the answer to the request just sent, passing over
// events and over errors about earlier requests. Callers hold mu.
func (x *x11) reply() ([]byte, error) {
	x.nc.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		var p [32]byte
		if _, err := io.ReadFull(x.r, p[:]); err != nil {
			return nil, err
		}
		seq := binary.LittleEndian.Uint16(p[2:])
		switch p[0] {
		case 0: // an error
			if seq == x.seq {
				return nil, fmt.Errorf("the display answered with error %d", p[1])
			}
		case 1:
			extra := int(binary.LittleEndian.Uint32(p[4:])) * 4
			out := make([]byte, 32+extra)
			copy(out, p[:])
			if _, err := io.ReadFull(x.r, out[32:]); err != nil {
				return nil, err
			}
			if seq == x.seq {
				return out, nil
			}
		}
	}
}

func (x *x11) extension(name string) (byte, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	n := len(name)
	req := make([]byte, 8+n+pad4(n))
	req[0] = 98
	binary.LittleEndian.PutUint16(req[2:], uint16(len(req)/4))
	binary.LittleEndian.PutUint16(req[4:], uint16(n))
	copy(req[8:], name)
	if err := x.send(req); err != nil {
		return 0, err
	}
	r, err := x.reply()
	if err != nil {
		return 0, err
	}
	if r[8] == 0 {
		return 0, errors.New("the display lacks " + name)
	}
	return r[9], nil
}

// size asks how big the screen is now (it changes when a monitor is
// plugged in or the resolution is changed).
func (x *x11) size() (int, int, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	req := make([]byte, 8)
	req[0] = 14
	binary.LittleEndian.PutUint16(req[2:], 2)
	binary.LittleEndian.PutUint32(req[4:], x.root)
	if err := x.send(req); err != nil {
		return 0, 0, err
	}
	r, err := x.reply()
	if err != nil {
		return 0, 0, err
	}
	x.w, x.h = int(binary.LittleEndian.Uint16(r[16:])), int(binary.LittleEndian.Uint16(r[18:]))
	return x.w, x.h, nil
}

// grab reads the whole screen into pix (blue, green, red, unused), which
// must hold w*h*4 bytes.
func (x *x11) grab(pix []byte, w, h int) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	req := make([]byte, 20)
	req[0], req[1] = 73, 2 // GetImage, as whole pixels
	binary.LittleEndian.PutUint16(req[2:], 5)
	binary.LittleEndian.PutUint32(req[4:], x.root)
	binary.LittleEndian.PutUint16(req[12:], uint16(w))
	binary.LittleEndian.PutUint16(req[14:], uint16(h))
	binary.LittleEndian.PutUint32(req[16:], 0xFFFFFFFF)
	if err := x.send(req); err != nil {
		return err
	}
	x.nc.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		var p [32]byte
		if _, err := io.ReadFull(x.r, p[:]); err != nil {
			return err
		}
		seq := binary.LittleEndian.Uint16(p[2:])
		switch p[0] {
		case 0:
			if seq == x.seq {
				return fmt.Errorf("the display would not give the screen (error %d)", p[1])
			}
		case 1:
			extra := int(binary.LittleEndian.Uint32(p[4:])) * 4
			if seq != x.seq {
				if _, err := io.CopyN(io.Discard, x.r, int64(extra)); err != nil {
					return err
				}
				continue
			}
			if extra < len(pix) {
				io.CopyN(io.Discard, x.r, int64(extra))
				return errors.New("the display sent less of the screen than asked for")
			}
			if _, err := io.ReadFull(x.r, pix); err != nil {
				return err
			}
			_, err := io.CopyN(io.Discard, x.r, int64(extra-len(pix)))
			return err
		}
	}
}

// fake has the display act as if a key, button or pointer movement had
// happened (XTEST FakeInput).
func (x *x11) fake(kind, detail byte, px, py int) {
	if x.xtest == 0 {
		return
	}
	req := make([]byte, 36)
	req[0], req[1] = x.xtest, 2
	binary.LittleEndian.PutUint16(req[2:], 9)
	req[4], req[5] = kind, detail
	if kind == 6 { // motion: to a point on the root window
		binary.LittleEndian.PutUint32(req[12:], x.root)
		binary.LittleEndian.PutUint16(req[24:], uint16(int16(px)))
		binary.LittleEndian.PutUint16(req[26:], uint16(int16(py)))
	}
	x.send(req)
}

// pointer asks where the pointer is.
func (x *x11) pointer() (int, int, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	req := make([]byte, 8)
	req[0] = 38
	binary.LittleEndian.PutUint16(req[2:], 2)
	binary.LittleEndian.PutUint32(req[4:], x.root)
	if err := x.send(req); err != nil {
		return 0, 0, err
	}
	r, err := x.reply()
	if err != nil {
		return 0, 0, err
	}
	return int(int16(binary.LittleEndian.Uint16(r[16:]))), int(int16(binary.LittleEndian.Uint16(r[18:]))), nil
}

// The input methods, for Desktop mode.

func (x *x11) move(px, py int) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.fake(6, 0, px, py)
}

func (x *x11) button(b int, down bool, px, py int) {
	if b < 0 || b > 4 {
		return
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	x.fake(6, 0, px, py)
	kind := byte(5)
	if down {
		kind = 4
	}
	x.fake(kind, []byte{1, 3, 2, 8, 9}[b], 0, 0) // left, right, middle, back, forward
}

func (x *x11) scroll(delta int, horizontal bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	i, up, down := 0, byte(4), byte(5)
	if horizontal {
		i, up, down = 1, 7, 6 // a positive amount is to the right
	}
	x.wheel[i] += delta
	for ; x.wheel[i] >= 120; x.wheel[i] -= 120 {
		x.fake(4, up, 0, 0)
		x.fake(5, up, 0, 0)
	}
	for ; x.wheel[i] <= -120; x.wheel[i] += 120 {
		x.fake(4, down, 0, 0)
		x.fake(5, down, 0, 0)
	}
}

func (x *x11) key(code int, down bool) {
	if code < 1 || code > 247 {
		return
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	kind := byte(3)
	if down {
		kind = 2
	}
	x.fake(kind, byte(code+8), 0, 0)
}

func (x *x11) close() { x.nc.Close() }
