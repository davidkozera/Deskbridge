//go:build linux

package kms

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"syscall"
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
func (c *Card) Close() { syscall.Close(c.fd) }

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
	gp := getPlane{planeID: plane}
	if err := ioctl(c.fd, ioctlGetPlane, unsafe.Pointer(&gp)); err != nil {
		return nil, 0, 0, 0, err
	}
	if gp.fbID == 0 {
		return nil, 0, 0, 0, errors.New("that layer is showing nothing now")
	}
	p, handle, err := c.describe(gp.fbID)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	if handle == 0 {
		return nil, 0, 0, 0, ErrNoRights
	}
	defer c.closeHandle(handle)
	if !Readable(p.Format) {
		return nil, 0, 0, 0, fmt.Errorf("the display's pixels are laid out as %q, which this cannot read", FormatName(p.Format))
	}
	if p.Modifier != modifierLinear && p.Modifier != modifierInvalid {
		return nil, 0, 0, 0, fmt.Errorf("the display's memory is arranged in a way this cannot read (modifier %#x)", p.Modifier)
	}
	bpp := 4
	if p.Format == FormatRGB565 {
		bpp = 2
	}
	size := p.Offset + (p.Height-1)*p.Pitch + p.Width*bpp
	if p.Width <= 0 || p.Height <= 0 || p.Pitch < p.Width*bpp || size <= 0 || size > maxPicture {
		return nil, 0, 0, 0, fmt.Errorf("the display describes a picture that makes no sense (%dx%d, rows of %d bytes)", p.Width, p.Height, p.Pitch)
	}
	// The memory, as something this program can look at.
	ph := primeHandle{handle: handle, flags: primeCloseOnExec}
	if err := ioctl(c.fd, ioctlPrimeHandleToFD, unsafe.Pointer(&ph)); err != nil {
		return nil, 0, 0, 0, fmt.Errorf("the picture's memory could not be reached: %w", err)
	}
	defer syscall.Close(int(ph.fd))
	mem, err := syscall.Mmap(int(ph.fd), 0, size, syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		return nil, 0, 0, 0, fmt.Errorf("the picture's memory could not be looked at: %w", err)
	}
	defer syscall.Munmap(mem)
	if need := p.Width * p.Height * 4; cap(dst) < need {
		dst = make([]byte, need)
	} else {
		dst = dst[:need]
	}
	if err := Convert(dst, mem[p.Offset:], p.Width, p.Height, p.Pitch, p.Format); err != nil {
		return nil, 0, 0, 0, err
	}
	return dst, p.Width, p.Height, gp.fbID, nil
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
