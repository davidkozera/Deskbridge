//go:build windows

package mf

// Showing decoded video without it ever leaving the graphics card.
//
// A picture decoded on the graphics card sits in graphics memory. The
// usual way of showing it copies it out into ordinary memory, turns it
// from the video's colour layout into the screen's on the processor, and
// has Windows scale and paint that: three passes over every pixel, by the
// processor, for every frame.
//
// Here the graphics card does all of it instead. The decoder is given a
// window (see SetScreen). Each decoded picture is handed, still in
// graphics memory, to the card's "video processor", which converts its
// colours and scales it to the window's size in one go, straight into the
// window's own buffer, and that is put on the screen. The processor does
// not touch a pixel.
//
// Everything here runs on the decoder's own thread. If any step fails the
// decoder goes back to the usual way and says so through Presented.

import (
	"sync/atomic"
	"syscall"
	"unsafe"
)

var (
	user32         = syscall.NewLazyDLL("user32.dll")
	pGetClientRect = user32.NewProc("GetClientRect")

	iidTexture2D    = guid{0x6f15aaf2, 0xd208, 0x4e89, [8]byte{0x9a, 0xb4, 0x48, 0x95, 0x35, 0xd3, 0x4f, 0x9c}}
	iidDXGIDevice   = guid{0x54ec77fa, 0x1377, 0x44e6, [8]byte{0x8c, 0x32, 0x88, 0xfd, 0x5f, 0x44, 0xc8, 0x4c}}
	iidDXGIFactory2 = guid{0x50c83a1c, 0xe072, 0x4c48, [8]byte{0x87, 0xb0, 0x36, 0x30, 0xfa, 0x36, 0xa6, 0xd0}}
	iidVideoDevice  = guid{0x10ec4d5b, 0x975a, 0x4689, [8]byte{0xb9, 0xe4, 0xd0, 0xaa, 0xc3, 0x0f, 0xe3, 0x33}}
	iidVideoContext = guid{0x61f21c45, 0x3c0e, 0x4a74, [8]byte{0x9c, 0xea, 0x67, 0x10, 0x0d, 0x9a, 0xd5, 0xe4}}
)

// Where each method sits in its interface (its "vtable index").
const (
	deviceGetImmediateContext = 40 // ID3D11Device
	textureGetDesc            = 10 // ID3D11Texture2D

	dxgiObjectGetParent  = 6 // IDXGIObject
	dxgiDeviceGetAdapter = 7 // IDXGIDevice

	factoryMakeWindowAssociation  = 8  // IDXGIFactory
	factoryCreateSwapChainForHwnd = 15 // IDXGIFactory2

	swapPresent       = 8 // IDXGISwapChain
	swapGetBuffer     = 9
	swapResizeBuffers = 13

	dxgiBufferGetResource         = 3 // IMFDXGIBuffer
	dxgiBufferGetSubresourceIndex = 4

	videoDeviceCreateProcessor  = 4 // ID3D11VideoDevice
	videoDeviceCreateInputView  = 8
	videoDeviceCreateOutputView = 9
	videoDeviceCreateEnumerator = 10

	videoCtxSetOutputTargetRect  = 13 // ID3D11VideoContext
	videoCtxSetOutputColorSpace  = 15
	videoCtxSetStreamFrameFormat = 27
	videoCtxSetStreamColorSpace  = 28
	videoCtxSetStreamSourceRect  = 30
	videoCtxSetStreamDestRect    = 31
	videoCtxSetStreamAutoMode    = 37
	videoCtxBlt                  = 53
)

type winRect struct{ left, top, right, bottom int32 }

// textureDesc is D3D11_TEXTURE2D_DESC.
type textureDesc struct {
	width, height, mipLevels, arraySize, format uint32
	sampleCount, sampleQuality                  uint32
	usage, bindFlags, cpuAccess, miscFlags      uint32
}

// processorStream is D3D11_VIDEO_PROCESSOR_STREAM.
type processorStream struct {
	enable, outputIndex, inputFrame, pastFrames, futureFrames uint32
	_                                                         uint32
	pastSurfaces, inputSurface, futureSurfaces                uintptr
	pastRight, inputRight, futureRight                        uintptr
}

// presenter puts pictures on one window.
type presenter struct {
	hwnd        uintptr
	device      uintptr // the decoder's; not ours to release
	ctx         uintptr
	videoDevice uintptr
	videoCtx    uintptr
	swap        uintptr
	bw, bh      int // the size of the window's buffers
	enum, proc  uintptr
	outView     uintptr
	inW, inH    int // the size of the pictures the processor is set up for
}

func clientSize(hwnd uintptr) (int, int) {
	var rc winRect
	pGetClientRect.Call(hwnd, uintptr(unsafe.Pointer(&rc)))
	return int(rc.right - rc.left), int(rc.bottom - rc.top)
}

func newPresenter(device, hwnd uintptr) *presenter {
	p := &presenter{hwnd: hwnd, device: device}
	fail := func() *presenter { p.close(); return nil }
	if !ok(call(device, 0, gp(&iidVideoDevice), uintptr(unsafe.Pointer(&p.videoDevice)))) || p.videoDevice == 0 {
		return fail()
	}
	call(device, deviceGetImmediateContext, uintptr(unsafe.Pointer(&p.ctx)))
	if p.ctx == 0 || !ok(call(p.ctx, 0, gp(&iidVideoContext), uintptr(unsafe.Pointer(&p.videoCtx)))) || p.videoCtx == 0 {
		return fail()
	}
	// The window's buffers ("swap chain") come from the graphics system's
	// factory, reached through the device.
	var dxgiDevice, adapter, factory uintptr
	defer func() { release(dxgiDevice); release(adapter); release(factory) }()
	if !ok(call(device, 0, gp(&iidDXGIDevice), uintptr(unsafe.Pointer(&dxgiDevice)))) || dxgiDevice == 0 ||
		!ok(call(dxgiDevice, dxgiDeviceGetAdapter, uintptr(unsafe.Pointer(&adapter)))) || adapter == 0 ||
		!ok(call(adapter, dxgiObjectGetParent, gp(&iidDXGIFactory2), uintptr(unsafe.Pointer(&factory)))) || factory == 0 {
		return fail()
	}
	w, h := clientSize(hwnd)
	w, h = max(w, 8), max(h, 8)
	// DXGI_SWAP_CHAIN_DESC1: two buffers that are flipped between, the
	// way Windows composes windows now; the picture stretched if the
	// window is resized before the buffers are.
	desc := struct {
		width, height, format, stereo uint32
		sampleCount, sampleQuality    uint32
		usage, bufferCount            uint32
		scaling, swapEffect           uint32
		alphaMode, flags              uint32
	}{width: uint32(w), height: uint32(h), format: 87 /* B8G8R8A8 */, sampleCount: 1,
		usage: 0x20 /* render target */, bufferCount: 2, scaling: 0 /* stretch */}
	for _, effect := range []uint32{4 /* flip, discard */, 3 /* flip, sequential */} {
		desc.swapEffect = effect
		if ok(call(factory, factoryCreateSwapChainForHwnd, device, hwnd, uintptr(unsafe.Pointer(&desc)), 0, 0, uintptr(unsafe.Pointer(&p.swap)))) && p.swap != 0 {
			break
		}
		p.swap = 0
	}
	if p.swap == 0 {
		return fail()
	}
	call(factory, factoryMakeWindowAssociation, hwnd, 2) // Alt+Enter is not ours to act on
	p.bw, p.bh = w, h
	return p
}

func (p *presenter) dropProcessor() {
	release(p.outView)
	release(p.proc)
	release(p.enum)
	p.outView, p.proc, p.enum = 0, 0, 0
}

func (p *presenter) close() {
	p.dropProcessor()
	release(p.swap)
	release(p.videoCtx)
	release(p.ctx)
	release(p.videoDevice)
	p.swap, p.videoCtx, p.ctx, p.videoDevice = 0, 0, 0, 0
}

// show puts one decoded picture on the window: the top-left w by h of
// layer sub of the texture (decoders keep their pictures as the layers of
// one texture, and pad them at the right and bottom).
func (p *presenter) show(tex uintptr, sub uint32, w, h int) bool {
	cw, ch := clientSize(p.hwnd)
	if cw < 8 || ch < 8 {
		return true // too small to see: nothing to do, and nothing wrong
	}
	if cw != p.bw || ch != p.bh {
		// The window changed size: its buffers must be remade to match,
		// which needs everything pointing into them let go first.
		p.dropProcessor()
		if !ok(call(p.swap, swapResizeBuffers, 0, uintptr(cw), uintptr(ch), 0, 0)) {
			return false
		}
		p.bw, p.bh = cw, ch
	}
	var td textureDesc
	call(tex, textureGetDesc, uintptr(unsafe.Pointer(&td)))
	if int(td.width) < w || int(td.height) < h || td.width == 0 {
		return false
	}
	if p.proc == 0 || p.inW != int(td.width) || p.inH != int(td.height) {
		p.dropProcessor()
		// D3D11_VIDEO_PROCESSOR_CONTENT_DESC: whole frames in, whole
		// frames out, at whatever rate they come.
		content := struct {
			frameFormat            uint32
			inRateNum, inRateDen   uint32
			inWidth, inHeight      uint32
			outRateNum, outRateDen uint32
			outWidth, outHeight    uint32
			usage                  uint32
		}{0, 60, 1, td.width, td.height, 60, 1, uint32(p.bw), uint32(p.bh), 0}
		if !ok(call(p.videoDevice, videoDeviceCreateEnumerator, uintptr(unsafe.Pointer(&content)), uintptr(unsafe.Pointer(&p.enum)))) || p.enum == 0 ||
			!ok(call(p.videoDevice, videoDeviceCreateProcessor, p.enum, 0, uintptr(unsafe.Pointer(&p.proc)))) || p.proc == 0 {
			p.dropProcessor()
			return false
		}
		p.inW, p.inH = int(td.width), int(td.height)
		call(p.videoCtx, videoCtxSetStreamFrameFormat, p.proc, 0, 0) // whole frames, not interlaced
		call(p.videoCtx, videoCtxSetStreamAutoMode, p.proc, 0, 0)    // none of the card's own "enhancements"
		// The video's colours are BT.709 in the 16 to 235 range (as the
		// server made them); the screen's are full-range RGB.
		in, out := uint32(1<<2|1<<4), uint32(0)
		call(p.videoCtx, videoCtxSetStreamColorSpace, p.proc, 0, uintptr(unsafe.Pointer(&in)))
		call(p.videoCtx, videoCtxSetOutputColorSpace, p.proc, uintptr(unsafe.Pointer(&out)))
	}
	if p.outView == 0 {
		var back uintptr
		if !ok(call(p.swap, swapGetBuffer, 0, gp(&iidTexture2D), uintptr(unsafe.Pointer(&back)))) || back == 0 {
			return false
		}
		viewDesc := [4]uint32{1 /* a 2D texture */, 0, 0, 0}
		hr := call(p.videoDevice, videoDeviceCreateOutputView, back, p.enum, uintptr(unsafe.Pointer(&viewDesc)), uintptr(unsafe.Pointer(&p.outView)))
		release(back)
		if !ok(hr) || p.outView == 0 {
			p.outView = 0
			return false
		}
	}
	inDesc := [4]uint32{0, 1 /* a 2D texture */, 0, sub}
	var inView uintptr
	if !ok(call(p.videoDevice, videoDeviceCreateInputView, tex, p.enum, uintptr(unsafe.Pointer(&inDesc)), uintptr(unsafe.Pointer(&inView)))) || inView == 0 {
		return false
	}
	defer release(inView)
	src, dst := winRect{0, 0, int32(w), int32(h)}, winRect{0, 0, int32(p.bw), int32(p.bh)}
	call(p.videoCtx, videoCtxSetStreamSourceRect, p.proc, 0, 1, uintptr(unsafe.Pointer(&src)))
	call(p.videoCtx, videoCtxSetStreamDestRect, p.proc, 0, 1, uintptr(unsafe.Pointer(&dst)))
	call(p.videoCtx, videoCtxSetOutputTargetRect, p.proc, 1, uintptr(unsafe.Pointer(&dst)))
	stream := processorStream{enable: 1, inputSurface: inView}
	if !ok(call(p.videoCtx, videoCtxBlt, p.proc, p.outView, 0, 1, uintptr(unsafe.Pointer(&stream)))) {
		return false
	}
	// On the screen at the next refresh, without waiting here for it.
	return ok(call(p.swap, swapPresent, 0, 0))
}

// ---------- the decoder's side ----------

// screenState is what a Decoder keeps for showing its pictures on a window.
type screenState struct {
	want      atomic.Uintptr // the window to show on; 0 for none
	p         *presenter
	fails     int
	presented bool
}

// SetScreen gives the decoder a window to show its pictures on straight
// from graphics memory, or takes it away (0). It can be called from any
// goroutine and takes effect with the next picture. It does nothing for a
// decoder that is not decoding on the graphics card.
func (d *Decoder) SetScreen(hwnd uintptr) { d.screen.want.Store(hwnd) }

// Presented reports whether the last call to Decode put its picture on
// the window given to SetScreen, in which case show was not called for it.
func (d *Decoder) Presented() bool { return d.screen.presented }

func (d *Decoder) dropPresenter() {
	if d.screen.p != nil {
		d.screen.p.close()
		d.screen.p = nil
	}
}

// present tries to show a decoded picture on the window. It reports
// whether it did; if not, the picture is to be shown the usual way.
func (d *Decoder) present(sample uintptr) bool {
	hwnd := d.screen.want.Load()
	if hwnd == 0 || d.device == 0 || d.screen.fails >= 30 {
		d.dropPresenter() // a window handed back must be free for another decoder to use
		return false
	}
	shown := false
	var buf, dxgi, tex uintptr
	if ok(call(sample, 40, 0, uintptr(unsafe.Pointer(&buf)))) && buf != 0 { // GetBufferByIndex
		if ok(call(buf, 0, gp(&iidDXGIBuffer), uintptr(unsafe.Pointer(&dxgi)))) && dxgi != 0 {
			var sub uint32
			if ok(call(dxgi, dxgiBufferGetResource, gp(&iidTexture2D), uintptr(unsafe.Pointer(&tex)))) && tex != 0 &&
				ok(call(dxgi, dxgiBufferGetSubresourceIndex, uintptr(unsafe.Pointer(&sub)))) {
				if d.screen.p != nil && d.screen.p.hwnd != hwnd {
					d.dropPresenter()
				}
				if d.screen.p == nil {
					d.screen.p = newPresenter(d.device, hwnd)
				}
				if d.screen.p != nil {
					if shown = d.screen.p.show(tex, sub, d.width, d.height); !shown {
						d.dropPresenter() // start afresh next time
					}
				}
			}
			release(tex)
			release(dxgi)
		}
		release(buf)
	}
	if shown {
		d.screen.fails = 0
	} else {
		d.screen.fails++
	}
	return shown
}
