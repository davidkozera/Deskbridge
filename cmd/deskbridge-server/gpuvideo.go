//go:build windows

package main

// Video without the picture leaving the graphics card. Experimental: only
// for a client that asks for it (its More menu), and given up for good,
// until the server restarts, the first time anything about it fails.
//
// The usual way to make video of the screen: copy the captured picture
// out of graphics memory, turn its colours into the layout video uses on
// the processor, and copy that back to the graphics card's encoder. The
// colour conversion alone works every core for every frame of a large
// screen.
//
// Here, as each picture is captured, the graphics card's "video
// processor" converts it into a second texture in the video layout
// (NV12), and the encoder is handed that texture where it is. The picture
// is still copied out as well, since the rest of the server compares
// pictures in ordinary memory to know what changed; it is the conversion,
// and the copy back to the encoder, that are saved.
//
// It applies when one client is watching one monitor through fast screen
// capture. Otherwise, and whenever it fails, video is made the usual way.

import (
	"sync/atomic"
	"unsafe"
)

var gpuVideoBroken atomic.Bool // it failed once: not tried again

var (
	iidVideoDevice  = guid{0x10ec4d5b, 0x975a, 0x4689, [8]byte{0xb9, 0xe4, 0xd0, 0xaa, 0xc3, 0x0f, 0xe3, 0x33}}
	iidVideoContext = guid{0x61f21c45, 0x3c0e, 0x4a74, [8]byte{0x9c, 0xea, 0x67, 0x10, 0x0d, 0x9a, 0xd5, 0xe4}}
	iidMultithread  = guid{0x9b7e4e00, 0x342c, 0x4106, [8]byte{0xa1, 0x9f, 0x4f, 0x27, 0x04, 0xf6, 0x89, 0xf0}}
)

// Where each method sits in its interface.
const (
	contextFlush = 111 // ID3D11DeviceContext

	videoDeviceCreateProcessor  = 4 // ID3D11VideoDevice
	videoDeviceCreateInputView  = 8
	videoDeviceCreateOutputView = 9
	videoDeviceCreateEnumerator = 10

	videoCtxSetOutputColorSpace  = 15 // ID3D11VideoContext
	videoCtxSetStreamFrameFormat = 27
	videoCtxSetStreamColorSpace  = 28
	videoCtxSetStreamSourceRect  = 30
	videoCtxSetStreamDestRect    = 31
	videoCtxSetStreamAutoMode    = 37
	videoCtxBlt                  = 53

	formatNV12 = 103 // DXGI_FORMAT_NV12
	nv12Ring   = 4   // how many textures are taken in turn
)

// converter turns captured pictures into NV12 textures, on a duplication's
// own thread and device.
type converter struct {
	w, h        int // the size of the pictures out: even
	videoDevice uintptr
	videoCtx    uintptr
	enum, proc  uintptr
	tex         [nv12Ring]uintptr
	view        [nv12Ring]uintptr
	next        int
}

func (c *converter) close() {
	for i := range c.tex {
		release(c.view[i])
		release(c.tex[i])
		c.view[i], c.tex[i] = 0, 0
	}
	release(c.proc)
	release(c.enum)
	release(c.videoCtx)
	release(c.videoDevice)
	c.proc, c.enum, c.videoCtx, c.videoDevice = 0, 0, 0, 0
}

// protectDevice lets a device be used from several threads at once: the
// duplication's, and the encoder's own.
func protectDevice(device uintptr) {
	var mt uintptr
	if hok(hcall(device, 0, uintptr(unsafe.Pointer(&iidMultithread)), uintptr(unsafe.Pointer(&mt)))) && mt != 0 {
		hcall(mt, 5, 1) // SetMultithreadProtected(TRUE)
		release(mt)
	}
}

func newConverter(device, context uintptr, w, h int) *converter {
	c := &converter{w: w &^ 1, h: h &^ 1}
	fail := func() *converter { c.close(); return nil }
	if c.w < 64 || c.h < 64 ||
		!hok(hcall(device, 0, uintptr(unsafe.Pointer(&iidVideoDevice)), uintptr(unsafe.Pointer(&c.videoDevice)))) || c.videoDevice == 0 ||
		!hok(hcall(context, 0, uintptr(unsafe.Pointer(&iidVideoContext)), uintptr(unsafe.Pointer(&c.videoCtx)))) || c.videoCtx == 0 {
		return fail()
	}
	// D3D11_VIDEO_PROCESSOR_CONTENT_DESC: whole frames in and out, the
	// same size, tuned for speed.
	content := [10]uint32{0, 60, 1, uint32(c.w), uint32(c.h), 60, 1, uint32(c.w), uint32(c.h), 1}
	if !hok(hcall(c.videoDevice, videoDeviceCreateEnumerator, uintptr(unsafe.Pointer(&content)), uintptr(unsafe.Pointer(&c.enum)))) || c.enum == 0 ||
		!hok(hcall(c.videoDevice, videoDeviceCreateProcessor, c.enum, 0, uintptr(unsafe.Pointer(&c.proc)))) || c.proc == 0 {
		return fail()
	}
	hcall(c.videoCtx, videoCtxSetStreamFrameFormat, c.proc, 0, 0) // whole frames, not interlaced
	hcall(c.videoCtx, videoCtxSetStreamAutoMode, c.proc, 0, 0)    // none of the card's own "enhancements"
	// In: the screen's full-range RGB. Out: BT.709 in the 16 to 235
	// range, which is what the encoder and the client are told to expect.
	in, out := uint32(0), uint32(1<<2|1<<4)
	hcall(c.videoCtx, videoCtxSetStreamColorSpace, c.proc, 0, uintptr(unsafe.Pointer(&in)))
	hcall(c.videoCtx, videoCtxSetOutputColorSpace, c.proc, uintptr(unsafe.Pointer(&out)))
	area := [4]int32{0, 0, int32(c.w), int32(c.h)}
	hcall(c.videoCtx, videoCtxSetStreamSourceRect, c.proc, 0, 1, uintptr(unsafe.Pointer(&area)))
	hcall(c.videoCtx, videoCtxSetStreamDestRect, c.proc, 0, 1, uintptr(unsafe.Pointer(&area)))
	for i := range c.tex {
		td := textureDesc{width: uint32(c.w), height: uint32(c.h), mipLevels: 1, arraySize: 1, format: formatNV12,
			sampleCount: 1, bindFlags: 0x20 | 0x8 /* something to draw into, and to read */}
		if !hok(hcall(device, deviceCreateTexture2D, uintptr(unsafe.Pointer(&td)), 0, uintptr(unsafe.Pointer(&c.tex[i])))) || c.tex[i] == 0 {
			return fail()
		}
		viewDesc := [4]uint32{1 /* a 2D texture */, 0, 0, 0}
		if !hok(hcall(c.videoDevice, videoDeviceCreateOutputView, c.tex[i], c.enum, uintptr(unsafe.Pointer(&viewDesc)), uintptr(unsafe.Pointer(&c.view[i])))) || c.view[i] == 0 {
			return fail()
		}
	}
	return c
}

// convert turns a captured picture (a BGRA texture) into the next NV12
// texture and returns that; 0 if it could not.
func (c *converter) convert(context, picture uintptr) uintptr {
	inDesc := [4]uint32{0, 1 /* a 2D texture */, 0, 0}
	var inView uintptr
	if !hok(hcall(c.videoDevice, videoDeviceCreateInputView, picture, c.enum, uintptr(unsafe.Pointer(&inDesc)), uintptr(unsafe.Pointer(&inView)))) || inView == 0 {
		return 0
	}
	defer release(inView)
	// D3D11_VIDEO_PROCESSOR_STREAM
	stream := struct {
		enable, outputIndex, inputFrame, pastFrames, futureFrames uint32
		_                                                         uint32
		pastSurfaces, inputSurface, futureSurfaces                uintptr
		pastRight, inputRight, futureRight                        uintptr
	}{enable: 1, inputSurface: inView}
	i := c.next
	c.next = (c.next + 1) % nv12Ring
	if !hok(hcall(c.videoCtx, videoCtxBlt, c.proc, c.view[i], 0, 1, uintptr(unsafe.Pointer(&stream)))) {
		return 0
	}
	// Sent on its way now, so that it is done by the time the encoder,
	// working on the same device from its own thread, comes to read it.
	hcall(context, contextFlush)
	return c.tex[i]
}

// ---------- the duplication's side (runs on its thread, within fetch) ----------

// toNV12 converts the picture just captured, if a capturer has asked for
// that, and notes the texture for it to collect.
func (d *dda) toNV12(picture uintptr, w, h int) {
	if !d.wantNV12.Load() || gpuVideoBroken.Load() {
		d.nv12Now.Store(0)
		return
	}
	if d.conv != nil && (d.conv.w != w&^1 || d.conv.h != h&^1) {
		d.conv.close()
		d.conv = nil
	}
	if d.conv == nil {
		if d.conv = newConverter(d.device, d.context, w, h); d.conv == nil {
			gpuVideoBroken.Store(true)
			d.nv12Now.Store(0)
			return
		}
	}
	t := d.conv.convert(d.context, picture)
	if t == 0 {
		gpuVideoBroken.Store(true)
	}
	d.nv12Now.Store(t)
}

// ---------- the capturer's side ----------

// gpuDevice says which graphics device video can be made on without the
// picture leaving it, if the client wants that and it applies just now: 0
// if not. Asking is also what starts and stops the pictures being
// converted as they are captured.
func (c *capturer) gpuDevice(wanted bool) uintptr {
	if len(c.dups) != 1 || c.dups[0] == nil {
		return 0
	}
	d := c.dups[0]
	on := wanted && c.live && !gpuVideoBroken.Load() && d.users.Load() == 1 && !d.dead.Load() && c.w >= 64 && c.h >= 64
	d.wantNV12.Store(on)
	if !on {
		return 0
	}
	return d.device
}

// gpuFrame is the picture last captured, as an NV12 texture on gpuDevice;
// 0 if there is none.
func (c *capturer) gpuFrame() uintptr {
	if len(c.dups) != 1 || c.dups[0] == nil {
		return 0
	}
	return c.dups[0].nv12Now.Load()
}
