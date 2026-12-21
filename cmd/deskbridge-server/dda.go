//go:build windows

package main

// Fast screen capture with the Desktop Duplication API.
//
// The original capture asks Windows to copy the whole screen into memory
// thirty times a second, changed or not. Desktop Duplication instead gets
// each finished frame from the graphics card, and only when something on
// screen actually changed: quicker per frame, and nearly free when idle.
//
// A duplication is tied to the desktop it was created on (the normal one,
// or the secure one that shows the lock screen and admin prompts) and to the
// thread that created it. So each one lives on a thread of its own, which
// attaches itself to whichever desktop is showing; when the desktop or the
// display mode changes, Windows reports the duplication lost and the caller
// simply makes a new one.
//
// Windows lets a program duplicate a display only once. With several
// clients connected, each with a capturer of its own, the duplication of a
// display is therefore shared: see acquireDDA. While more than one client
// is watching a display, its duplication keeps the latest picture so that
// each of them gets every change, whichever of them happened to fetch it.

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"deskbridge/internal/proto"
)

var (
	dxgi  = syscall.NewLazyDLL("dxgi.dll")
	d3d11 = syscall.NewLazyDLL("d3d11.dll")

	pCreateDXGIFactory1 = dxgi.NewProc("CreateDXGIFactory1")
	pD3D11CreateDevice  = d3d11.NewProc("D3D11CreateDevice")

	iidDXGIFactory1   = guid{0x770aae78, 0xf26f, 0x4dba, [8]byte{0xa8, 0x29, 0x25, 0x3c, 0x83, 0xd1, 0xb3, 0x87}}
	iidDXGIOutput1    = guid{0x00cddea8, 0x939b, 0x4b83, [8]byte{0xa3, 0x40, 0xa6, 0x85, 0x22, 0x66, 0x66, 0xcc}}
	iidD3D11Texture2D = guid{0x6f15aaf2, 0xd208, 0x4e89, [8]byte{0x9a, 0xb4, 0x48, 0x95, 0x35, 0xd3, 0x4f, 0x9c}}
)

const (
	dxgiWaitTimeout = 0x887A0027

	// Method numbers in the COM interfaces used.
	factoryEnumAdapters1         = 12
	adapterEnumOutputs           = 7
	outputGetDesc                = 7
	output1DuplicateOutput       = 22
	duplAcquireNextFrame         = 8
	duplGetFrameDirtyRects       = 9
	duplGetFrameMoveRects        = 10
	duplReleaseFrame             = 14
	deviceCreateTexture2D        = 5
	textureGetDesc               = 10
	contextMap                   = 14
	contextUnmap                 = 15
	contextCopySubresourceRegion = 46
	contextCopyResource          = 47

	formatBGRA8     = 87
	formatBGRA8SRGB = 91
)

// Results of asking for a frame.
const (
	ddaFrame = iota // the buffer now holds a new picture
	ddaSame         // nothing on screen changed
	ddaLost         // the duplication is no longer valid; make a new one
)

// hcall invokes method number idx on a COM object and returns its HRESULT.
func hcall(obj uintptr, idx int, args ...uintptr) uint32 {
	vtbl := *(*unsafe.Pointer)(unsafe.Pointer(obj))
	fn := *(*uintptr)(unsafe.Add(vtbl, uintptr(idx)*unsafe.Sizeof(uintptr(0))))
	hr, _, _ := syscall.SyscallN(fn, append([]uintptr{obj}, args...)...)
	return uint32(hr)
}

func hok(hr uint32) bool { return int32(hr) >= 0 }

type outputDesc struct {
	name      [32]uint16
	left, top int32
	right     int32
	bottom    int32
	attached  int32
	rotation  uint32
	monitor   uintptr
}

type textureDesc struct {
	width, height uint32
	mipLevels     uint32
	arraySize     uint32
	format        uint32
	sampleCount   uint32
	sampleQuality uint32
	usage         uint32
	bindFlags     uint32
	cpuAccess     uint32
	misc          uint32
}

type frameInfo struct {
	lastPresentTime   int64
	lastMouseUpdate   int64
	accumulatedFrames uint32
	rectsCoalesced    int32
	protectedMasked   int32
	pointerX          int32
	pointerY          int32
	pointerVisible    int32
	metadataSize      uint32
	pointerShapeSize  uint32
}

type mappedSubresource struct {
	data       unsafe.Pointer
	rowPitch   uint32
	depthPitch uint32
}

// dda is one desktop duplication and the thread it lives on.
type dda struct {
	jobs chan func()

	users atomic.Int32 // how many capturers share it
	dead  atomic.Bool  // Windows reported it lost: everyone must let go of it

	// Used only on the duplication's own thread.
	desktop            uintptr
	device, context    uintptr
	dupl, staging      uintptr
	stagingW, stagingH uint32
	primed             bool
	left, top          int32          // which monitor
	seq                uint64         // counts the pictures delivered
	conv               *converter     // makes video-layout textures of the pictures, when asked (see gpuvideo.go)
	wantNV12           atomic.Bool    // a capturer wants those
	nv12Now            atomic.Uintptr // the one for the picture last captured
	meta               []byte         // room for what Windows says changed in a frame
	moves              []proto.Move   // what Windows said was moved in the frame just fetched (see changedAreas)
	lastInto           uintptr        // where the last frame was copied to: only that buffer is up to date
	lastStride         int            // and how long its rows are
	lastWhole          time.Time      // when a frame was last copied whole
	shared             []byte         // the latest picture, while several capturers are watching
	sharedOK           bool           // shared holds picture number seq
}

// The duplications in use, by the corner of the monitor each is of.
var (
	ddaMu   sync.Mutex
	ddaPool = map[[2]int]*dda{}
)

// acquireDDA returns the duplication of the monitor whose top-left corner
// is at (left, top), starting one if none is running. Every capturer that
// acquires one must drop it when done.
func acquireDDA(left, top int) (*dda, error) {
	ddaMu.Lock()
	defer ddaMu.Unlock()
	key := [2]int{left, top}
	if d := ddaPool[key]; d != nil && !d.dead.Load() {
		// A capturer joining one already running gets its first picture
		// the next time the display changes; until then it captures the
		// standard way (see capturer.grab).
		d.users.Add(1)
		return d, nil
	}
	d, err := newDDA(left, top)
	if err != nil {
		return nil, err
	}
	d.users.Store(1)
	ddaPool[key] = d
	return d, nil
}

// drop lets go of a duplication; the last capturer to do so ends it.
func (d *dda) drop() {
	ddaMu.Lock()
	defer ddaMu.Unlock()
	if d.users.Add(-1) > 0 {
		return
	}
	key := [2]int{int(d.left), int(d.top)}
	if ddaPool[key] == d {
		delete(ddaPool, key)
	}
	close(d.jobs)
}

// newDDA starts duplicating the monitor whose top-left corner is at
// (left, top) on whichever desktop is showing right now.
func newDDA(left, top int) (*dda, error) {
	d := &dda{jobs: make(chan func()), left: int32(left), top: int32(top)}
	ready := make(chan error, 1)
	go func() {
		runtime.LockOSThread() // never unlocked: the thread ends with this goroutine
		ready <- d.init()
		for f := range d.jobs {
			f()
		}
		d.release()
	}()
	if err := <-ready; err != nil {
		close(d.jobs)
		return nil, err
	}
	return d, nil
}

func (d *dda) init() error {
	if pCreateDXGIFactory1.Find() != nil || pD3D11CreateDevice.Find() != nil {
		return errors.New("Direct3D 11 is not available")
	}
	// A new thread starts on the normal desktop; move to the one showing.
	if h, _, _ := pOpenInputDesktop.Call(0, 0, 0x10000000); h != 0 {
		if r, _, _ := pSetThreadDesktop.Call(h); r != 0 {
			d.desktop = h
		} else {
			pCloseDesktop.Call(h)
		}
	}

	var factory uintptr
	if hr, _, _ := pCreateDXGIFactory1.Call(uintptr(unsafe.Pointer(&iidDXGIFactory1)), uintptr(unsafe.Pointer(&factory))); !hok(uint32(hr)) || factory == 0 {
		return fmt.Errorf("no DXGI factory: 0x%08X", uint32(hr))
	}
	defer release(factory)

	// Find the monitor (by where its top-left corner sits on the desktop)
	// and the graphics adapter driving it.
	var adapter, output uintptr
	for a := uintptr(0); a < 16 && output == 0; a++ {
		var ad uintptr
		if !hok(hcall(factory, factoryEnumAdapters1, a, uintptr(unsafe.Pointer(&ad)))) || ad == 0 {
			break
		}
		for o := uintptr(0); o < 16; o++ {
			var out uintptr
			if !hok(hcall(ad, adapterEnumOutputs, o, uintptr(unsafe.Pointer(&out)))) || out == 0 {
				break
			}
			var desc outputDesc
			if hok(hcall(out, outputGetDesc, uintptr(unsafe.Pointer(&desc)))) && desc.attached != 0 && desc.left == d.left && desc.top == d.top {
				if desc.rotation > 1 { // 0 = unspecified, 1 = not rotated
					release(out)
					release(ad)
					return errors.New("the display is rotated")
				}
				adapter, output = ad, out
				break
			}
			release(out)
		}
		if output == 0 {
			release(ad)
		}
	}
	if output == 0 {
		return errors.New("that monitor was not found")
	}
	defer release(adapter)
	defer release(output)

	var level uint32
	// Driver type 0 ("unknown") is required when naming an adapter.
	// With video support if the adapter has it (for gpuvideo.go), without
	// if not.
	var hr uintptr
	for _, flags := range []uintptr{0x20 | 0x800 /* BGRA and video support */, 0x20} {
		d.device, d.context = 0, 0
		hr, _, _ = pD3D11CreateDevice.Call(adapter, 0, 0, flags, 0, 0, 7,
			uintptr(unsafe.Pointer(&d.device)), uintptr(unsafe.Pointer(&level)), uintptr(unsafe.Pointer(&d.context)))
		if hok(uint32(hr)) && d.device != 0 && d.context != 0 {
			break
		}
	}
	if !hok(uint32(hr)) || d.device == 0 || d.context == 0 {
		return fmt.Errorf("no Direct3D device: 0x%08X", uint32(hr))
	}
	protectDevice(d.device) // an encoder may use it from its own threads
	var output1 uintptr
	if !hok(hcall(output, 0, uintptr(unsafe.Pointer(&iidDXGIOutput1)), uintptr(unsafe.Pointer(&output1)))) || output1 == 0 {
		return errors.New("the display does not support duplication")
	}
	defer release(output1)
	if hr := hcall(output1, output1DuplicateOutput, d.device, uintptr(unsafe.Pointer(&d.dupl))); !hok(hr) || d.dupl == 0 {
		return fmt.Errorf("duplication refused: 0x%08X", hr)
	}
	return nil
}

func (d *dda) release() {
	if d.conv != nil {
		d.conv.close()
		d.conv = nil
	}
	d.nv12Now.Store(0)
	release(d.staging)
	release(d.dupl)
	release(d.context)
	release(d.device)
	d.staging, d.dupl, d.context, d.device = 0, 0, 0, 0
	if d.desktop != 0 {
		// The thread is about to end; its desktop handle can go.
		pCloseDesktop.Call(d.desktop)
		d.desktop = 0
	}
}

// grab waits up to waitMs for the monitor to change and, if it did, copies
// its new w×h picture into pix at (offX, offY). pix is BGRA, top row first,
// with rows stride pixels long; it may be larger than one monitor. seen is
// the caller's own note of which picture it last received, starting at 0.
// grab gets the next frame for one capturer. With partial (the capturer's
// buffer has had every frame so far from here), areas and known come back
// as from fetch.
//
// moves, when areas are known, lists what Windows said was moved from one
// place on the screen to another in this frame (a window dragged, a list
// scrolled the old way), in the order it happened. The places moved to
// are among the areas.
func (d *dda) grab(seen *uint64, pix []byte, stride, offX, offY, w, h, waitMs int, partial bool) (result int, areas []proto.Rect, known bool, moves []proto.Move) {
	if d.dead.Load() {
		return ddaLost, nil, false, nil
	}
	done := make(chan struct{})
	d.jobs <- func() {
		d.moves = d.moves[:0]
		result, areas, known = d.grabShared(seen, pix, stride, offX, offY, w, h, waitMs, partial)
		if known && result == ddaFrame {
			moves = append(moves, d.moves...)
		}
		close(done)
	}
	<-done
	return
}

// grabShared serves one capturer, allowing for others sharing the
// duplication. Duplication thread only.
func (d *dda) grabShared(seen *uint64, pix []byte, stride, offX, offY, w, h, waitMs int, partial bool) (int, []proto.Rect, bool) {
	if d.dead.Load() {
		return ddaLost, nil, false
	}
	// Once lost it is no use to anyone. Let go of the display at once, so
	// that a fresh duplication can be made even while other capturers
	// still hold this one.
	fail := func() (int, []proto.Rect, bool) {
		d.dead.Store(true)
		release(d.dupl)
		d.dupl = 0
		return ddaLost, nil, false
	}
	several := d.users.Load() > 1
	// A picture another capturer fetched that this one has not had yet.
	if d.sharedOK && *seen != d.seq {
		if len(d.shared) != w*h*4 || !copyPicture(pix, stride, offX, offY, d.shared, w, h) {
			return fail()
		}
		*seen = d.seq
		if !several {
			d.shared, d.sharedOK = nil, false // back to one watcher: no need to keep it
		}
		return ddaFrame, nil, false
	}
	if !several {
		// The only watcher: straight into its own buffer.
		d.shared, d.sharedOK = nil, false
		r, areas, known := d.fetch(pix, stride, offX, offY, w, h, waitMs, partial)
		switch r {
		case ddaFrame:
			d.seq++
			*seen = d.seq
		case ddaLost:
			return fail()
		}
		return r, areas, known
	}
	// Several watchers: into the shared picture, from which each takes it.
	if len(d.shared) != w*h*4 {
		d.shared, d.sharedOK = make([]byte, w*h*4), false
	}
	// The shared picture gets every frame, so only what changed need be
	// copied into it; each watcher then takes the whole of it.
	switch r, _, _ := d.fetch(d.shared, w, 0, 0, w, h, waitMs, true); r {
	case ddaFrame:
		d.seq++
		d.sharedOK = true
		if !copyPicture(pix, stride, offX, offY, d.shared, w, h) {
			return fail()
		}
		*seen = d.seq
		return ddaFrame, nil, false
	case ddaSame:
		return ddaSame, nil, false
	}
	return fail()
}

// copyPicture copies a w×h picture into pix at (offX, offY), where pix has
// rows stride pixels long. It reports false if it would not fit.
func copyPicture(pix []byte, stride, offX, offY int, src []byte, w, h int) bool {
	row := w * 4
	if offX < 0 || offY < 0 || offX+w > stride || len(pix) < ((offY+h-1)*stride+offX+w)*4 || len(src) < row*h {
		return false
	}
	if stride == w && offX == 0 {
		copy(pix[offY*row:], src[:row*h])
		return true
	}
	for y := 0; y < h; y++ {
		o := ((offY+y)*stride + offX) * 4
		copy(pix[o:o+row], src[y*row:(y+1)*row])
	}
	return true
}

// fetch asks Windows for the next picture and copies it into pix.
// Duplication thread only.
// changedAreas asks Windows which parts of the frame just acquired differ
// from the one before: the areas redrawn, and the places things were
// moved to (as when a window is dragged). ok is false if it did not say,
// or said so much that copying everything is as quick.
func (d *dda) changedAreas(info *frameInfo, w, h int) (areas []proto.Rect, ok bool) {
	size := info.metadataSize
	if size == 0 || size > 1<<16 {
		return nil, false
	}
	if uint32(len(d.meta)) < size {
		d.meta = make([]byte, size)
	}
	add := func(l, t, r, b int32) {
		x0, y0 := max(int(l), 0), max(int(t), 0)
		x1, y1 := min(int(r), w), min(int(b), h)
		if x1 > x0 && y1 > y0 {
			areas = append(areas, proto.Rect{X: x0, Y: y0, W: x1 - x0, H: y1 - y0})
		}
	}
	// Moves first: each is where something came from (a point) and the
	// rectangle it now covers. Only the rectangle matters here.
	var used uint32
	if !hok(hcall(d.dupl, duplGetFrameMoveRects, uintptr(size), uintptr(unsafe.Pointer(&d.meta[0])), uintptr(unsafe.Pointer(&used)))) || used > size {
		return nil, false
	}
	type moveRect struct {
		srcX, srcY               int32
		left, top, right, bottom int32
	}
	d.moves = d.moves[:0]
	for _, m := range unsafe.Slice((*moveRect)(unsafe.Pointer(&d.meta[0])), int(used)/int(unsafe.Sizeof(moveRect{}))) {
		add(m.left, m.top, m.right, m.bottom)
		// Kept for the client to be told (see proto.Move), if it is a
		// move wholly inside the picture. One that is not is still
		// covered by its area above, and stops any after it being used:
		// they may build on it.
		mv := proto.Move{SX: int(m.srcX), SY: int(m.srcY), DX: int(m.left), DY: int(m.top), W: int(m.right - m.left), H: int(m.bottom - m.top)}
		if len(d.moves) < 32 && mv.Fits(w, h) {
			d.moves = append(d.moves, mv)
		} else {
			d.moves = append(d.moves, proto.Move{}) // a marker: nothing after this is usable
		}
	}
	used = 0
	if !hok(hcall(d.dupl, duplGetFrameDirtyRects, uintptr(size), uintptr(unsafe.Pointer(&d.meta[0])), uintptr(unsafe.Pointer(&used)))) || used > size {
		return nil, false
	}
	type dirtyRect struct{ left, top, right, bottom int32 }
	for _, r := range unsafe.Slice((*dirtyRect)(unsafe.Pointer(&d.meta[0])), int(used)/int(unsafe.Sizeof(dirtyRect{}))) {
		add(r.left, r.top, r.right, r.bottom)
	}
	total := 0
	for _, a := range areas {
		total += a.W * a.H
	}
	if len(areas) == 0 || len(areas) > 96 || total > w*h/2 {
		d.moves = d.moves[:0]
		return nil, false
	}
	return areas, true
}

// fetch gets the next frame into pix, a buffer with rows stride pixels
// long, at (offX, offY).
//
// With partial, and if this same buffer was given the frame before, only
// what changed since then is copied; areas then lists those parts (in the
// picture's own coordinates) and known is true, meaning nothing outside
// them differs from the last frame. That makes the cost of a frame follow
// how much of the screen changed and not how large the screen is. Every
// few seconds the whole frame is copied regardless, so that if Windows
// ever under-reported a change it could not stay wrong on the screen.
func (d *dda) fetch(pix []byte, stride, offX, offY, w, h, waitMs int, partial bool) (result int, areas []proto.Rect, known bool) {
	var info frameInfo
	var resource uintptr
	hr := hcall(d.dupl, duplAcquireNextFrame, uintptr(waitMs), uintptr(unsafe.Pointer(&info)), uintptr(unsafe.Pointer(&resource)))
	if hr == dxgiWaitTimeout {
		return ddaSame, nil, false
	}
	if !hok(hr) || resource == 0 {
		return ddaLost, nil, false // desktop switched, display mode changed, or similar
	}
	defer hcall(d.dupl, duplReleaseFrame)
	defer release(resource)
	if info.lastPresentTime == 0 && d.primed {
		return ddaSame, nil, false // only the mouse pointer moved
	}

	var tex uintptr
	if !hok(hcall(resource, 0, uintptr(unsafe.Pointer(&iidD3D11Texture2D)), uintptr(unsafe.Pointer(&tex)))) || tex == 0 {
		return ddaLost, nil, false
	}
	defer release(tex)
	var desc textureDesc
	hcall(tex, textureGetDesc, uintptr(unsafe.Pointer(&desc)))
	if int(desc.width) != w || int(desc.height) != h || (desc.format != formatBGRA8 && desc.format != formatBGRA8SRGB) {
		return ddaLost, nil, false // not the picture we expect; let the caller sort it out
	}
	pitchOK := func(pitch int) bool {
		return pitch >= w*4 && offX >= 0 && offY >= 0 && offX+w <= stride && len(pix) >= ((offY+h-1)*stride+offX+w)*4
	}
	if len(pix) == 0 || !pitchOK(w*4) {
		return ddaLost, nil, false
	}

	// The frame is in graphics memory. Copy it to a texture the processor
	// can read, then into pix.
	if d.staging == 0 || d.stagingW != desc.width || d.stagingH != desc.height {
		release(d.staging)
		d.staging = 0
		sd := textureDesc{width: desc.width, height: desc.height, mipLevels: 1, arraySize: 1, format: desc.format,
			sampleCount: 1, usage: 3 /* staging */, cpuAccess: 0x20000 /* read */}
		if !hok(hcall(d.device, deviceCreateTexture2D, uintptr(unsafe.Pointer(&sd)), 0, uintptr(unsafe.Pointer(&d.staging)))) || d.staging == 0 {
			d.staging = 0
			return ddaLost, nil, false
		}
		d.stagingW, d.stagingH = desc.width, desc.height
		d.lastInto = 0 // the new texture holds nothing yet
	}
	into := uintptr(unsafe.Pointer(&pix[0])) + uintptr((offY*stride+offX)*4)
	now := time.Now()
	if partial && d.primed && d.lastInto == into && d.lastStride == stride && now.Sub(d.lastWhole) < 3*time.Second {
		areas, known = d.changedAreas(&info, w, h)
	}
	d.toNV12(tex, w, h) // for video made without leaving graphics memory, if wanted
	if known {
		for _, a := range areas {
			box := [6]uint32{uint32(a.X), uint32(a.Y), 0, uint32(a.X + a.W), uint32(a.Y + a.H), 1}
			hcall(d.context, contextCopySubresourceRegion, d.staging, 0, uintptr(a.X), uintptr(a.Y), 0, tex, 0, uintptr(unsafe.Pointer(&box)))
		}
	} else {
		hcall(d.context, contextCopyResource, d.staging, tex)
		areas = nil
	}
	var m mappedSubresource
	if !hok(hcall(d.context, contextMap, d.staging, 0, 1 /* read */, 0, uintptr(unsafe.Pointer(&m)))) || m.data == nil {
		d.lastInto = 0
		return ddaLost, nil, false
	}
	pitch, row := int(m.rowPitch), w*4
	if !pitchOK(pitch) {
		hcall(d.context, contextUnmap, d.staging, 0)
		d.lastInto = 0
		return ddaLost, nil, false
	}
	src := unsafe.Slice((*byte)(m.data), pitch*(h-1)+row)
	switch {
	case known:
		for _, a := range areas {
			for y := a.Y; y < a.Y+a.H; y++ {
				o := ((offY+y)*stride + offX + a.X) * 4
				copy(pix[o:o+a.W*4], src[y*pitch+a.X*4:y*pitch+(a.X+a.W)*4])
			}
		}
	case pitch == row && stride == w && offX == 0:
		copy(pix[offY*row:], src)
	default:
		for y := 0; y < h; y++ {
			o := ((offY+y)*stride + offX) * 4
			copy(pix[o:o+row], src[y*pitch:y*pitch+row])
		}
	}
	hcall(d.context, contextUnmap, d.staging, 0)
	if !known {
		d.lastWhole = now
	}
	d.primed, d.lastInto, d.lastStride = true, into, stride
	return ddaFrame, areas, known
}
