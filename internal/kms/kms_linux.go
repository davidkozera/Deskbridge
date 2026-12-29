//go:build linux

package kms

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"
	"unsafe"
)

// The kernel's display interface, as far as it is used here. The numbers
// and the layouts are the kernel's (drm.h, drm_mode.h) and are the same
// on every kind of 64-bit processor.
const (
	ioctlSetClientCap     = 0x4010640d // DRM_IOCTL_SET_CLIENT_CAP
	ioctlGetPlaneRes      = 0xc01064b5 // DRM_IOCTL_MODE_GETPLANERESOURCES
	ioctlGetPlane         = 0xc02064b6 // DRM_IOCTL_MODE_GETPLANE
	ioctlGetFB2           = 0xc06864ce // DRM_IOCTL_MODE_GETFB2
	ioctlPrimeHandleToFD  = 0xc00c642d // DRM_IOCTL_PRIME_HANDLE_TO_FD
	ioctlGemClose         = 0x40086409 // DRM_IOCTL_GEM_CLOSE
	ioctlGetResources     = 0xc04064a0 // DRM_IOCTL_MODE_GETRESOURCES
	ioctlWaitVBlank       = 0xc018643a // DRM_IOCTL_WAIT_VBLANK
	vblankRelative        = 1          // _DRM_VBLANK_RELATIVE: so many refreshes from now
	vblankCrtcShift       = 1          // _DRM_VBLANK_HIGH_CRTC_SHIFT: where the screen's place in the list goes
	vblankCrtcMask        = 0x3e       // _DRM_VBLANK_HIGH_CRTC_MASK
	clientCapUniversal    = 2          // DRM_CLIENT_CAP_UNIVERSAL_PLANES: list every plane, not only overlays
	modifierLinear        = 0
	modifierInvalid       = 0x00ffffffffffffff
	primeCloseOnExec      = 0x80000
	maxPicture            = 8192 * 8192 * 4
	maxPlanesWorthLooking = 64
)

type setClientCap struct{ capability, value uint64 }

type getPlaneRes struct {
	planeIDPtr uint64
	count      uint32
	_          uint32
}

type getPlane struct {
	planeID, crtcID, fbID, possibleCrtcs, gammaSize, countFormats uint32
	formatPtr                                                     uint64
}

type fbCmd2 struct {
	fbID, width, height, pixelFormat, flags uint32
	handles, pitches, offsets               [4]uint32
	_                                       uint32
	modifier                                [4]uint64
}

// cardRes is struct drm_mode_card_res: the lists of what a display device
// has, of which only the screens ("CRTCs") are asked for here.
type cardRes struct {
	fbPtr, crtcPtr, connectorPtr, encoderPtr             uint64
	countFBs, countCRTCs, countConnectors, countEncoders uint32
	minWidth, maxWidth, minHeight, maxHeight             uint32
}

// waitVBlank is union drm_wait_vblank: asked with a type and a count of
// refreshes; answered with when the refresh was.
type waitVBlank struct {
	kind, sequence uint32
	signal         uint64 // (in the answer: the time's seconds)
	_              uint64 // (in the answer: its microseconds)
}

type primeHandle struct {
	handle, flags uint32
	fd            int32
}

type gemClose struct{ handle, _ uint32 }

func ioctl(fd int, req uintptr, arg unsafe.Pointer) error {
	for {
		_, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, uintptr(arg))
		if e == syscall.EINTR {
			continue
		}
		if e != 0 {
			return e
		}
		return nil
	}
}

// Plane is one of the layers a display is put together from that is
// showing something.
type Plane struct {
	ID, CRTC, FB  uint32
	Width, Height int
	Format        uint32
	Pitch         int
	Offset        int
	Modifier      uint64
	HasHandle     bool // false if the kernel would not say where its memory is: not enough rights
}

// Card is a display device, open.
type Card struct {
	Path string
	fd   int
	// The pictures' memory, kept in view between reads. A program that
	// draws turns between a few pieces of memory, over and over; each
	// stays mapped here while it keeps coming round, so that reading a
	// picture is only the copying. They are told apart by the kernel's
	// own number for each piece of memory, not by the picture's number
	// on the display, which is handed on to a new picture when an old
	// one goes.
	views map[uint64]*view
	// Where each screen comes in the device's list of screens, which is
	// how waiting for a refresh names it.
	places map[uint32]int
}

type view struct {
	mem  []byte
	used time.Time
}

const (
	viewsKept  = 6               // more than a program turns between
	viewIdle   = 3 * time.Second // one not shown for this long is let go (it holds its memory in being)
	dmaBufKind = 0x444d4142      // what the kernel calls the kind of file a picture's memory is ("DMAB")
)

// drawn waits until whatever is drawing into a picture's memory has
// finished, or a fiftieth of a second at most. A program hands its
// picture to the display as soon as it has asked the graphics hardware to
// draw it, which may be before the drawing is done; the display itself
// waits for it, and so must anyone else who reads the memory, or they
// read a picture half drawn. The kernel says when through the memory's
// file: it becomes "readable" once nothing is still writing to it.
func drawn(fd int) {
	fds := struct {
		fd      int32
		events  int16
		revents int16
	}{int32(fd), 1 /* POLLIN */, 0}
	wait := syscall.Timespec{Nsec: int64(20 * time.Millisecond)}
	syscall.Syscall6(syscall.SYS_PPOLL, uintptr(unsafe.Pointer(&fds)), 1, uintptr(unsafe.Pointer(&wait)), 0, 0, 0)
}

// memoryNumber is the kernel's number for the piece of memory behind a
// file handed over for a picture, and whether there is one to be had:
// kernels that number each piece say so by the kind of file it is.
func memoryNumber(fd int) (uint64, bool) {
	var fs syscall.Statfs_t
	if err := syscall.Fstatfs(fd, &fs); err != nil || uint32(fs.Type) != dmaBufKind {
		return 0, false
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil || st.Ino == 0 {
		return 0, false
	}
	return st.Ino, true
}

// forget lets go of the views not used lately, and of the oldest if
// there are too many.
func (c *Card) forget(now time.Time) {
	for len(c.views) > 0 {
		var oldest uint64
		var at time.Time
		for k, v := range c.views {
			if at.IsZero() || v.used.Before(at) {
				oldest, at = k, v.used
			}
		}
		if len(c.views) <= viewsKept && now.Sub(at) < viewIdle {
			return
		}
		syscall.Munmap(c.views[oldest].mem)
		delete(c.views, oldest)
	}
}

// place finds where a screen comes in the device's list of screens.
func (c *Card) place(crtc uint32) (int, error) {
	if i, ok := c.places[crtc]; ok {
		return i, nil
	}
	var res cardRes
	if err := ioctl(c.fd, ioctlGetResources, unsafe.Pointer(&res)); err != nil {
		return 0, err
	}
	if res.countCRTCs == 0 || res.countCRTCs > 32 {
		return 0, errors.New("the display lists no screens")
	}
	ids := make([]uint32, res.countCRTCs)
	res = cardRes{crtcPtr: uint64(uintptr(unsafe.Pointer(&ids[0]))), countCRTCs: uint32(len(ids))}
	if err := ioctl(c.fd, ioctlGetResources, unsafe.Pointer(&res)); err != nil {
		return 0, err
	}
	c.places = map[uint32]int{}
	for i, id := range ids[:min(len(ids), int(res.countCRTCs))] {
		c.places[id] = i
	}
	if i, ok := c.places[crtc]; ok {
		return i, nil
	}
	return 0, errors.New("that screen is not in the display's list")
}

// WaitRefresh waits for a screen's next refresh: the moment the display
// starts showing a picture, and so the moment a newly drawn one first
// appears. The kernel gives up by itself after a few seconds if the
// screen is not refreshing (switched off, say), and that is an error.
func (c *Card) WaitRefresh(crtc uint32) error {
	i, err := c.place(crtc)
	if err != nil {
		return err
	}
	v := waitVBlank{kind: vblankRelative | uint32(i<<vblankCrtcShift)&vblankCrtcMask, sequence: 1}
	return ioctl(c.fd, ioctlWaitVBlank, unsafe.Pointer(&v))
}

// Refreshes says how many times a screen has refreshed, as a count that
// goes up by one each time: for telling how many refreshes went by
// between two moments.
func (c *Card) Refreshes(crtc uint32) (uint32, error) {
	i, err := c.place(crtc)
	if err != nil {
		return 0, err
	}
	// (Asked to wait for no refreshes at all, the kernel answers at once
	// with the count as it stands.)
	v := waitVBlank{kind: vblankRelative | uint32(i<<vblankCrtcShift)&vblankCrtcMask, sequence: 0}
	if err := ioctl(c.fd, ioctlWaitVBlank, unsafe.Pointer(&v)); err != nil {
		return 0, err
	}
	return v.sequence, nil
}

// Showing says which picture a layer is showing now: the number that
// changes when the program drawing turns to its next picture. It costs
// almost nothing, where Grab copies the whole picture.
func (c *Card) Showing(plane uint32) (uint32, error) {
	gp := getPlane{planeID: plane}
	if err := ioctl(c.fd, ioctlGetPlane, unsafe.Pointer(&gp)); err != nil {
		return 0, err
	}
	return gp.fbID, nil
}

// Open opens a display device, such as /dev/dri/card1.
func Open(path string) (*Card, error) {
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	c := &Card{Path: path, fd: fd}
	// Every layer, including the main one: without this only overlays
	// are listed. A device that is no display at all refuses.
	if err := ioctl(fd, ioctlSetClientCap, unsafe.Pointer(&setClientCap{clientCapUniversal, 1})); err != nil {
		syscall.Close(fd)
		return nil, fmt.Errorf("not a display device: %w", err)
	}
	return c, nil
}

// Close closes the device.
func (c *Card) Close() {
	for k, v := range c.views {
		syscall.Munmap(v.mem)
		delete(c.views, k)
	}
	syscall.Close(c.fd)
}

// Planes lists the layers that are showing something, the largest first.
func (c *Card) Planes() ([]Plane, error) {
	var res getPlaneRes
	if err := ioctl(c.fd, ioctlGetPlaneRes, unsafe.Pointer(&res)); err != nil {
		return nil, err
	}
	if res.count == 0 {
		return nil, nil
	}
	ids := make([]uint32, min(int(res.count), maxPlanesWorthLooking))
	res.planeIDPtr, res.count = uint64(uintptr(unsafe.Pointer(&ids[0]))), uint32(len(ids))
	if err := ioctl(c.fd, ioctlGetPlaneRes, unsafe.Pointer(&res)); err != nil {
		return nil, err
	}
	ids = ids[:min(len(ids), int(res.count))]
	var out []Plane
	for _, id := range ids {
		gp := getPlane{planeID: id}
		if err := ioctl(c.fd, ioctlGetPlane, unsafe.Pointer(&gp)); err != nil || gp.fbID == 0 || gp.crtcID == 0 {
			continue
		}
		p, handle, err := c.describe(gp.fbID)
		if err != nil {
			continue
		}
		if handle != 0 {
			c.closeHandle(handle)
		}
		p.ID, p.CRTC = id, gp.crtcID
		out = append(out, p)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Width*out[i].Height > out[j].Width*out[j].Height })
	return out, nil
}

// describe asks about a picture on show. The handle returned, if not
// nought, is the caller's to close.
func (c *Card) describe(fb uint32) (Plane, uint32, error) {
	cmd := fbCmd2{fbID: fb}
	if err := ioctl(c.fd, ioctlGetFB2, unsafe.Pointer(&cmd)); err != nil {
		return Plane{}, 0, err
	}
	// Any handles beyond the first (pictures kept as several pieces of
	// memory, as films are) are not used: let them go at once.
	for i := 1; i < 4; i++ {
		if h := cmd.handles[i]; h != 0 && h != cmd.handles[0] {
			c.closeHandle(h)
		}
	}
	return Plane{FB: fb, Width: int(cmd.width), Height: int(cmd.height), Format: cmd.pixelFormat,
		Pitch: int(cmd.pitches[0]), Offset: int(cmd.offsets[0]), Modifier: cmd.modifier[0], HasHandle: cmd.handles[0] != 0}, cmd.handles[0], nil
}

func (c *Card) closeHandle(h uint32) {
	ioctl(c.fd, ioctlGemClose, unsafe.Pointer(&gemClose{handle: h}))
}

// ErrNoRights means the kernel would not say where a picture's memory is:
// the program is not running as the system administrator.
var ErrNoRights = errors.New("the kernel would not hand over the picture: this needs to run as the system administrator (root)")

// Grab copies the picture a layer is showing now into dst (resized if
// need be) as blue, green, red and 255 for each pixel, and returns it
// with its size and which picture it was (a number that changes when the
// program drawing turns to its next picture).
func (c *Card) Grab(plane uint32, dst []byte) (pix []byte, w, h int, fb uint32, err error) {
	pix, w, h, fb, _, err = c.GrabChanged(plane, dst, Read{Full: true})
	return
}

// Read says how a picture is to be read.
type Read struct {
	Half  bool   // every second pixel of every second row: a picture half as wide and half as high, for a quarter of the reading
	Prev  []byte // the picture read before, if what changed since is wanted and unchanged parts need not be read again
	Phase int    // moves on by one with each read (see ReadChanged)
	Full  bool   // read every row, whatever Prev says
}

// GrabChanged is Grab with a say in how: at half size, and reading only
// what has changed since the picture before. It also returns the runs of
// rows that differ from that picture (all of them, if there was none).
func (c *Card) GrabChanged(plane uint32, dst []byte, how Read) (pix []byte, w, h int, fb uint32, changed []Span, err error) {
	pix, w, h, fb, changed, err = c.grab(plane, dst, how)
	return
}

func (c *Card) grab(plane uint32, dst []byte, how Read) (pix []byte, w, h int, fb uint32, changed []Span, err error) {
	fail := func(e error) ([]byte, int, int, uint32, []Span, error) { return nil, 0, 0, 0, nil, e }
	gp := getPlane{planeID: plane}
	if err := ioctl(c.fd, ioctlGetPlane, unsafe.Pointer(&gp)); err != nil {
		return fail(err)
	}
	if gp.fbID == 0 {
		return fail(errors.New("that layer is showing nothing now"))
	}
	p, handle, err := c.describe(gp.fbID)
	if err != nil {
		return fail(err)
	}
	if handle == 0 {
		return fail(ErrNoRights)
	}
	defer c.closeHandle(handle)
	if !Readable(p.Format) {
		return fail(fmt.Errorf("the display's pixels are laid out as %q, which this cannot read", FormatName(p.Format)))
	}
	if p.Modifier != modifierLinear && p.Modifier != modifierInvalid {
		return fail(fmt.Errorf("the display's memory is arranged in a way this cannot read (modifier %#x)", p.Modifier))
	}
	bpp := 4
	if p.Format == FormatRGB565 {
		bpp = 2
	}
	size := p.Offset + (p.Height-1)*p.Pitch + p.Width*bpp
	if p.Width <= 0 || p.Height <= 0 || p.Pitch < p.Width*bpp || size <= 0 || size > maxPicture {
		return fail(fmt.Errorf("the display describes a picture that makes no sense (%dx%d, rows of %d bytes)", p.Width, p.Height, p.Pitch))
	}
	// The memory, as something this program can look at.
	ph := primeHandle{handle: handle, flags: primeCloseOnExec}
	if err := ioctl(c.fd, ioctlPrimeHandleToFD, unsafe.Pointer(&ph)); err != nil {
		return fail(fmt.Errorf("the picture's memory could not be reached: %w", err))
	}
	defer syscall.Close(int(ph.fd)) // (a view of the memory outlives the file it was made from)
	drawn(int(ph.fd))
	now := time.Now()
	var mem []byte
	number, numbered := memoryNumber(int(ph.fd))
	if v := c.views[number]; numbered && v != nil && len(v.mem) >= size {
		mem, v.used = v.mem, now
	} else {
		mem, err = syscall.Mmap(int(ph.fd), 0, size, syscall.PROT_READ, syscall.MAP_SHARED)
		if err != nil {
			return fail(fmt.Errorf("the picture's memory could not be looked at: %w", err))
		}
		if numbered {
			if c.views == nil {
				c.views = map[uint64]*view{}
			}
			if old := c.views[number]; old != nil {
				syscall.Munmap(old.mem)
			}
			c.views[number] = &view{mem: mem, used: now}
		} else {
			defer syscall.Munmap(mem)
		}
	}
	c.forget(now)
	step := 1
	w, h = p.Width, p.Height
	if how.Half && p.Width >= 640 && p.Height >= 360 {
		step, w, h = 2, p.Width/2, p.Height/2
	}
	if !Fits(len(mem)-p.Offset, w, h, p.Pitch, p.Format, step) {
		return fail(fmt.Errorf("the display's picture does not fit its own memory (%dx%d, rows of %d bytes, %d bytes)", p.Width, p.Height, p.Pitch, len(mem)))
	}
	if need := w * h * 4; cap(dst) < need {
		dst = make([]byte, need)
	} else {
		dst = dst[:need]
	}
	if len(how.Prev) > 0 && &how.Prev[0] == &dst[0] {
		how.Prev = nil // (the same memory cannot be both)
	}
	changed = ReadChanged(dst, how.Prev, mem[p.Offset:], w, h, p.Pitch, p.Format, step, how.Phase, how.Full)
	return dst, w, h, gp.fbID, changed, nil
}

// Cards lists the display devices there are.
func Cards() []string {
	paths, _ := filepath.Glob("/dev/dri/card*")
	sort.Strings(paths)
	return paths
}

// Find opens the display device that is showing something and says which
// layer to read: the largest one on show. With several screens lit it is
// the first found.
func Find() (*Card, Plane, error) {
	cards := Cards()
	if len(cards) == 0 {
		return nil, Plane{}, errors.New("this computer has no display device (/dev/dri is empty)")
	}
	var why error
	for _, path := range cards {
		c, err := Open(path)
		if err != nil {
			if os.IsPermission(err) {
				why = ErrNoRights
			}
			continue
		}
		planes, err := c.Planes()
		if err == nil && len(planes) > 0 {
			return c, planes[0], nil
		}
		c.Close()
	}
	if why == nil {
		why = errors.New("no screen is showing anything (is a monitor connected and switched on?)")
	}
	return nil, Plane{}, why
}
