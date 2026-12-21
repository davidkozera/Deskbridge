// Package wic encodes and decodes JPEG with the codec that is part of
// Windows (the Windows Imaging Component), which is a good deal quicker
// than the one written in Go that Deskbridge otherwise uses for the
// photograph-like parts of the screen.
//
// It is driven through COM by hand, and a mistake in that does not come
// back as an error: it crashes the program. So it is never used on trust.
// At startup the program runs a second copy of itself that does nothing
// but try this codec out (SelfTest): it encodes and decodes test pictures
// both ways against the Go codec, checks that they come out right, and
// times the two. Only if that copy finishes, reports the pictures right
// and reports this codec quicker is it switched on here (Probe); otherwise
// everything carries on with the Go codec exactly as before.
package wic

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

type guid struct {
	d1 uint32
	d2 uint16
	d3 uint16
	d4 [8]byte
}

var (
	ole32                  = syscall.NewLazyDLL("ole32.dll")
	pCoInitializeEx        = ole32.NewProc("CoInitializeEx")
	pCoCreateInstance      = ole32.NewProc("CoCreateInstance")
	pCreateStreamOnHGlobal = ole32.NewProc("CreateStreamOnHGlobal")

	clsidFactory  = guid{0xcacaf262, 0x9370, 0x4615, [8]byte{0xa1, 0x3b, 0x9f, 0x55, 0x39, 0xda, 0x4c, 0x0a}}
	iidFactory    = guid{0xec5ec8a9, 0xc395, 0x4314, [8]byte{0x9c, 0x77, 0x54, 0xd7, 0xa9, 0x35, 0xff, 0x70}}
	containerJPEG = guid{0x19e4a5aa, 0x5662, 0x4fc5, [8]byte{0xa0, 0xc0, 0x17, 0x58, 0x02, 0x8e, 0x10, 0x57}}
	format24BGR   = guid{0x6fddc324, 0x4e03, 0x4bfe, [8]byte{0xb1, 0x85, 0x3d, 0x77, 0x76, 0x8d, 0xc9, 0x0c}}
)

// Method numbers in the COM interfaces used.
const (
	factoryCreateDecoderFromStream = 4
	factoryCreateEncoder           = 8
	factoryCreateStream            = 14

	streamRead                 = 3
	streamSeek                 = 5
	wicStreamInitializeFromMem = 16

	encoderInitialize     = 3
	encoderCreateNewFrame = 10
	encoderCommit         = 11

	frameEncInitialize     = 3
	frameEncSetSize        = 4
	frameEncSetPixelFormat = 6
	frameEncWritePixels    = 10
	frameEncCommit         = 12

	bagWrite = 4

	decoderGetFrame = 13

	sourceGetSize        = 3
	sourceGetPixelFormat = 4
	sourceCopyPixels     = 7
)

func call(obj uintptr, idx int, args ...uintptr) uint32 {
	vtbl := *(*unsafe.Pointer)(unsafe.Pointer(obj))
	fn := *(*uintptr)(unsafe.Add(vtbl, uintptr(idx)*unsafe.Sizeof(uintptr(0))))
	hr, _, _ := syscall.SyscallN(fn, append([]uintptr{obj}, args...)...)
	return uint32(hr)
}

func ok(hr uint32) bool { return int32(hr) >= 0 }

func release(obj uintptr) {
	if obj != 0 {
		call(obj, 2)
	}
}

func hrErr(what string, hr uint32) error { return fmt.Errorf("%s: 0x%08X", what, hr) }

// The codec's objects are made and used on threads of their own, one
// factory to a thread.
var (
	startOnce sync.Once
	jobs      chan func(factory uintptr)
	started   bool
)

func start() bool {
	startOnce.Do(func() {
		n := min(max(runtime.NumCPU(), 1), 8)
		jobs = make(chan func(uintptr), n)
		ready := make(chan bool, n)
		for i := 0; i < n; i++ {
			go func() {
				runtime.LockOSThread() // for good: the thread ends with the program
				pCoInitializeEx.Call(0, 0)
				var factory uintptr
				hr, _, _ := pCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidFactory)), 0, 1,
					uintptr(unsafe.Pointer(&iidFactory)), uintptr(unsafe.Pointer(&factory)))
				ready <- ok(uint32(hr)) && factory != 0
				if factory == 0 {
					return
				}
				for f := range jobs {
					f(factory)
				}
			}()
		}
		started = true
		for i := 0; i < n; i++ {
			started = <-ready && started
		}
	})
	return started
}

func do(f func(factory uintptr)) {
	done := make(chan struct{})
	jobs <- func(factory uintptr) { f(factory); close(done) }
	<-done
}

type propBag2 struct {
	dwType uint32
	vt     uint16
	cfType uint16
	dwHint uint32
	_      uint32
	name   *uint16
	clsid  guid
}

type variant struct {
	vt         uint16
	r1, r2, r3 uint16
	val        [16]byte
}

// Encode makes a JPEG of a w×h picture given as three bytes a pixel (blue,
// green, red), rows one after another, at a quality from 1 to 100.
func Encode(bgr []byte, w, h, quality int) (out []byte, err error) {
	if w <= 0 || h <= 0 || len(bgr) < w*h*3 {
		return nil, errors.New("wic: bad picture")
	}
	if !start() {
		return nil, errors.New("wic: not available")
	}
	do(func(factory uintptr) { out, err = encode(factory, bgr, w, h, quality) })
	runtime.KeepAlive(bgr)
	return
}

func encode(factory uintptr, bgr []byte, w, h, quality int) ([]byte, error) {
	var stream, encoder, frame, bag uintptr
	defer func() { release(bag); release(frame); release(encoder); release(stream) }()
	if hr, _, _ := pCreateStreamOnHGlobal.Call(0, 1, uintptr(unsafe.Pointer(&stream))); !ok(uint32(hr)) || stream == 0 {
		return nil, hrErr("wic: stream", uint32(hr))
	}
	if hr := call(factory, factoryCreateEncoder, uintptr(unsafe.Pointer(&containerJPEG)), 0, uintptr(unsafe.Pointer(&encoder))); !ok(hr) || encoder == 0 {
		return nil, hrErr("wic: encoder", hr)
	}
	if hr := call(encoder, encoderInitialize, stream, 2 /* no cache */); !ok(hr) {
		return nil, hrErr("wic: encoder start", hr)
	}
	if hr := call(encoder, encoderCreateNewFrame, uintptr(unsafe.Pointer(&frame)), uintptr(unsafe.Pointer(&bag))); !ok(hr) || frame == 0 {
		return nil, hrErr("wic: frame", hr)
	}
	if bag != 0 {
		name, _ := syscall.UTF16PtrFromString("ImageQuality")
		option := propBag2{name: name}
		value := variant{vt: 4 /* a 32-bit float */}
		*(*float32)(unsafe.Pointer(&value.val[0])) = float32(min(max(quality, 1), 100)) / 100
		if hr := call(bag, bagWrite, 1, uintptr(unsafe.Pointer(&option)), uintptr(unsafe.Pointer(&value))); !ok(hr) {
			return nil, hrErr("wic: quality", hr)
		}
	}
	if hr := call(frame, frameEncInitialize, bag); !ok(hr) {
		return nil, hrErr("wic: frame start", hr)
	}
	if hr := call(frame, frameEncSetSize, uintptr(w), uintptr(h)); !ok(hr) {
		return nil, hrErr("wic: size", hr)
	}
	format := format24BGR
	if hr := call(frame, frameEncSetPixelFormat, uintptr(unsafe.Pointer(&format))); !ok(hr) || format != format24BGR {
		return nil, hrErr("wic: pixel format", hr)
	}
	if hr := call(frame, frameEncWritePixels, uintptr(h), uintptr(w*3), uintptr(w*h*3), uintptr(unsafe.Pointer(&bgr[0]))); !ok(hr) {
		return nil, hrErr("wic: pixels", hr)
	}
	if hr := call(frame, frameEncCommit); !ok(hr) {
		return nil, hrErr("wic: frame end", hr)
	}
	if hr := call(encoder, encoderCommit); !ok(hr) {
		return nil, hrErr("wic: encoder end", hr)
	}
	// How much was written: go to the end, note where that is, go back.
	var size uint64
	if hr := call(stream, streamSeek, 0, 2 /* from the end */, uintptr(unsafe.Pointer(&size))); !ok(hr) || size == 0 || size > 64<<20 {
		return nil, hrErr("wic: length", hr)
	}
	if hr := call(stream, streamSeek, 0, 0 /* from the start */, 0); !ok(hr) {
		return nil, hrErr("wic: rewind", hr)
	}
	out := make([]byte, size)
	var got uint32
	if hr := call(stream, streamRead, uintptr(unsafe.Pointer(&out[0])), uintptr(size), uintptr(unsafe.Pointer(&got))); !ok(hr) || uint64(got) != size {
		return nil, hrErr("wic: read", hr)
	}
	return out, nil
}

// Decode draws a JPEG that should be w×h into bgr, three bytes a pixel
// (blue, green, red). It fails, having perhaps drawn part, if the JPEG is
// not a colour picture of that size.
func Decode(data []byte, bgr []byte, w, h int) (err error) {
	if w <= 0 || h <= 0 || len(bgr) < w*h*3 || len(data) < 4 {
		return errors.New("wic: bad picture")
	}
	if !start() {
		return errors.New("wic: not available")
	}
	do(func(factory uintptr) { err = decode(factory, data, bgr, w, h) })
	runtime.KeepAlive(data)
	runtime.KeepAlive(bgr)
	return
}

func decode(factory uintptr, data []byte, bgr []byte, w, h int) error {
	var stream, decoder, frame uintptr
	defer func() { release(frame); release(decoder); release(stream) }()
	if hr := call(factory, factoryCreateStream, uintptr(unsafe.Pointer(&stream))); !ok(hr) || stream == 0 {
		return hrErr("wic: stream", hr)
	}
	if hr := call(stream, wicStreamInitializeFromMem, uintptr(unsafe.Pointer(&data[0])), uintptr(len(data))); !ok(hr) {
		return hrErr("wic: stream start", hr)
	}
	if hr := call(factory, factoryCreateDecoderFromStream, stream, 0, 0 /* read what is asked for */, uintptr(unsafe.Pointer(&decoder))); !ok(hr) || decoder == 0 {
		return hrErr("wic: decoder", hr)
	}
	if hr := call(decoder, decoderGetFrame, 0, uintptr(unsafe.Pointer(&frame))); !ok(hr) || frame == 0 {
		return hrErr("wic: frame", hr)
	}
	var gw, gh uint32
	if hr := call(frame, sourceGetSize, uintptr(unsafe.Pointer(&gw)), uintptr(unsafe.Pointer(&gh))); !ok(hr) || int(gw) != w || int(gh) != h {
		return hrErr("wic: not the size expected", hr)
	}
	var format guid
	if hr := call(frame, sourceGetPixelFormat, uintptr(unsafe.Pointer(&format))); !ok(hr) || format != format24BGR {
		return hrErr("wic: not a colour picture of the usual kind", hr)
	}
	if hr := call(frame, sourceCopyPixels, 0, uintptr(w*3), uintptr(w*h*3), uintptr(unsafe.Pointer(&bgr[0]))); !ok(hr) {
		return hrErr("wic: pixels", hr)
	}
	return nil
}

// ---------- trying it out ----------

// SelfTestArg is the word that, given to the program as its only
// argument, makes it run SelfTest and exit with what that returns.
const SelfTestArg = "wic-selftest"

// SelfTest tries the Windows codec out against the Go one, both ways, on
// pictures of several sizes, and times the two. It prints one line: "ok"
// and the timings, or what was wrong. It returns 0 only if every picture
// came out right. (If the codec is being driven wrongly, this is where the
// program crashes: which is why it is run as a program of its own.)
func SelfTest() int {
	fail := func(format string, args ...any) int {
		fmt.Printf("failed: "+format+"\n", args...)
		return 1
	}
	for _, size := range [][2]int{{160, 96}, {77, 31}, {1920, 64}, {64, 64}} {
		w, h := size[0], size[1]
		pic := testPicture(w, h)
		for _, quality := range []int{60, 85} {
			// Its JPEG, read by Go, must be the picture.
			made, err := Encode(pic, w, h, quality)
			if err != nil {
				return fail("encoding %dx%d: %v", w, h, err)
			}
			back, err := goDecode(made, w, h)
			if err != nil {
				return fail("its JPEG of %dx%d could not be read: %v", w, h, err)
			}
			if mean, worst := apart(back, pic); mean > writeTolerance {
				return fail("its JPEG of %dx%d at quality %d is not the picture (off by %.1f on average, %d at worst)", w, h, quality, mean, worst)
			}
			// Go's JPEG, read by it, must be what Go reads.
			ours := goEncode(pic, w, h, quality)
			want, err := goDecode(ours, w, h)
			if err != nil {
				return fail("Go could not read its own JPEG: %v", err)
			}
			got := make([]byte, w*h*3)
			if err := Decode(ours, got, w, h); err != nil {
				return fail("decoding %dx%d: %v", w, h, err)
			}
			if mean, worst := apart(got, want); mean > readTolerance || worst > 128 {
				return fail("it reads a JPEG of %dx%d differently from Go (off by %.1f on average, %d at worst)", w, h, mean, worst)
			}
			// And a size other than the JPEG's must be refused.
			if Decode(ours, make([]byte, (w+1)*h*3), w+1, h) == nil {
				return fail("it accepted a JPEG of the wrong size")
			}
		}
	}
	// The quality asked for must be heeded: better is bigger.
	small, _ := Encode(testPicture(160, 96), 160, 96, 30)
	big, _ := Encode(testPicture(160, 96), 160, 96, 90)
	if len(small) == 0 || len(big) <= len(small) {
		return fail("it takes no notice of the quality asked for (%d bytes at 30, %d at 90)", len(small), len(big))
	}
	// How long each takes over a strip of a screen, the best of several goes.
	const w, h = 1920, 64
	pic := testPicture(w, h)
	jpg := goEncode(pic, w, h, 80)
	buf := make([]byte, w*h*3)
	best := func(f func()) int64 {
		quickest := int64(1 << 62)
		for i := 0; i < 7; i++ {
			began := time.Now()
			f()
			quickest = min(quickest, time.Since(began).Microseconds())
		}
		return max(quickest, 1)
	}
	enc := best(func() { Encode(pic, w, h, 80) })
	goEnc := best(func() { goEncode(pic, w, h, 80) })
	dec := best(func() { Decode(jpg, buf, w, h) })
	goDec := best(func() { goDecode(jpg, w, h) })
	fmt.Printf("ok enc=%d goenc=%d dec=%d godec=%d\n", enc, goEnc, dec, goDec)
	return 0
}

// Result is what trying the codec out found.
type Result struct {
	Encode, Decode bool   // it is right, and quicker than Go, at each
	Note           string // for the record: the timings, or why not
}

// Probe runs SelfTest in a copy of this program and reports what it
// found. Nothing here touches the codec in this process unless that copy
// finished and said the pictures were right.
func Probe() Result {
	exe, err := os.Executable()
	if err != nil {
		return Result{Note: "Windows' JPEG codec was not tried: " + err.Error()}
	}
	cmd := exec.Command(exe, SelfTestArg)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000 /* no console window */}
	var out bytes.Buffer
	cmd.Stdout = &out
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		return Result{Note: "Windows' JPEG codec was not tried: " + err.Error()}
	}
	go func() { done <- cmd.Wait() }()
	select {
	case err = <-done:
	case <-time.After(20 * time.Second):
		cmd.Process.Kill()
		return Result{Note: "Windows' JPEG codec is not used: trying it out took too long"}
	}
	line := strings.TrimSpace(out.String())
	if err != nil || !strings.HasPrefix(line, "ok ") {
		if line == "" {
			line = fmt.Sprint(err)
		}
		return Result{Note: "Windows' JPEG codec is not used: trying it out " + line}
	}
	var enc, goEnc, dec, goDec int64
	if n, _ := fmt.Sscanf(line, "ok enc=%d goenc=%d dec=%d godec=%d", &enc, &goEnc, &dec, &goDec); n != 4 {
		return Result{Note: "Windows' JPEG codec is not used: its trial said " + line}
	}
	// Used only where it is clearly the quicker.
	r := Result{Encode: enc*5 < goEnc*4, Decode: dec*5 < goDec*4}
	if (r.Encode || r.Decode) && !start() {
		return Result{Note: "Windows' JPEG codec is not used: it would not start here"}
	}
	r.Note = fmt.Sprintf("Windows' JPEG codec tried out: a strip of screen takes it %d µs to encode (Go: %d) and %d µs to decode (Go: %d); used for encoding: %v, for decoding: %v",
		enc, goEnc, dec, goDec, r.Encode, r.Decode)
	return r
}
