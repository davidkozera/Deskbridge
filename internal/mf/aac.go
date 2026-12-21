//go:build windows

package mf

// Sound as AAC, with the encoder and decoder that are part of Windows
// (see internal/aac for why, and for the framing).
//
// Both are ordinary synchronous transforms: a piece goes in, and whatever
// is ready is taken out. Each lives on a thread of its own, as the video
// codecs here do.

import (
	"errors"
	"unsafe"

	"deskbridge/internal/aac"
)

var (
	pCoCreateInstance = ole32.NewProc("CoCreateInstance")

	mediaTypeAudio = fourCC("auds")
	formatPCM      = guid{0x00000001, 0x0000, 0x0010, [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71}}
	formatAAC      = guid{0x00001610, 0x0000, 0x0010, [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71}}

	mtAudioChannels  = guid{0x37e48bf5, 0x645e, 0x4c5b, [8]byte{0x89, 0xde, 0xad, 0xa9, 0xe2, 0x9b, 0x69, 0x6a}}
	mtAudioRate      = guid{0x5faeeae7, 0x0290, 0x4c31, [8]byte{0x9e, 0x8a, 0xc5, 0x34, 0xf6, 0x8d, 0x9d, 0xba}}
	mtAudioBytesRate = guid{0x1aab75c8, 0xcfef, 0x451c, [8]byte{0xab, 0x95, 0xac, 0x03, 0x4b, 0x8e, 0x17, 0x31}}
	mtAudioBlock     = guid{0x322de230, 0x9eeb, 0x43bd, [8]byte{0xab, 0x7a, 0xff, 0x41, 0x22, 0x51, 0x54, 0x1d}}
	mtAudioBits      = guid{0xf2deb57f, 0x40fa, 0x4764, [8]byte{0xaa, 0x33, 0xed, 0x4f, 0x2d, 0x1f, 0xf6, 0x69}}
	mtAACPayload     = guid{0xbfbabe79, 0x7434, 0x4d1c, [8]byte{0x94, 0xf0, 0x72, 0xa3, 0xb9, 0xe1, 0x71, 0x88}}
	mtAACProfile     = guid{0x7632f0e6, 0x9538, 0x4d61, [8]byte{0xac, 0xda, 0xea, 0x29, 0xc8, 0xc1, 0x44, 0x56}}
	mtUserData       = guid{0xb6bc765f, 0x4c3b, 0x40a4, [8]byte{0xbd, 0x51, 0x25, 0x35, 0xb6, 0x6f, 0xe0, 0x9d}}

	clsidAACEncoder = guid{0x93af0c51, 0x2275, 0x45d2, [8]byte{0xa3, 0x5b, 0xf2, 0xba, 0x21, 0xca, 0xed, 0x00}}
	clsidAACDecoder = guid{0x32d186a7, 0x218f, 0x4c75, [8]byte{0x88, 0x76, 0xdd, 0x77, 0x27, 0x3a, 0x89, 0x99}}
)

const (
	attrSetBlob  = 26
	aacProfileLC = 0x29 // "AAC Profile L2": plain AAC, stereo, up to 48 kHz
)

// createTransform makes one of Windows' own transforms by its class.
func createTransform(clsid *guid) uintptr {
	var mft uintptr
	hr, _, _ := pCoCreateInstance.Call(gp(clsid), 0, 1 /* in this process */, gp(&iidTransform), uintptr(unsafe.Pointer(&mft)))
	if !ok(uint32(hr)) {
		return 0
	}
	return mft
}

// audioType makes a media type for stereo sound at the given rate.
func audioType(subtype *guid, rate int) uintptr {
	t := newMediaType()
	if t == 0 {
		return 0
	}
	setGUID(t, &mtMajorType, &mediaTypeAudio)
	setGUID(t, &mtSubtype, subtype)
	setU32(t, &mtAudioBits, 16)
	setU32(t, &mtAudioRate, uint32(rate))
	setU32(t, &mtAudioChannels, 2)
	return t
}

// pullSound is pull for sound: the pieces are small, so the room made for
// one is too.
func pullSound(mft uintptr) (sample uintptr, result int, hr uint32) {
	var info streamInfo
	call(mft, mftGetOutputStreamInfo, 0, uintptr(unsafe.Pointer(&info)))
	ob := outputDataBuffer{}
	if info.flags&streamProvidesOwn == 0 {
		size := int(info.size)
		if size < 16<<10 {
			size = 16 << 10
		}
		if ob.sample = newSample(size, nil, 0, 0); ob.sample == 0 {
			return 0, pullFailed, 0x8007000E
		}
	}
	var status uint32
	hr = call(mft, mftProcessOutput, 0, 1, uintptr(unsafe.Pointer(&ob)), uintptr(unsafe.Pointer(&status)))
	release(ob.events)
	if ok(hr) && ob.sample != 0 {
		return ob.sample, pullGot, hr
	}
	release(ob.sample)
	switch hr {
	case hrNeedMoreInput:
		return 0, pullNeedInput, hr
	case hrStreamChange:
		return 0, pullStreamChange, hr
	}
	return 0, pullFailed, hr
}

// AACEncoder turns 16-bit stereo sound into AAC.
type AACEncoder struct {
	w    *worker
	mft  uintptr
	rate int
	at   int64 // how much sound has gone in, in 100 ns units
}

// NewAACEncoder starts an encoder for stereo sound at the given rate
// (48000 or 44100).
func NewAACEncoder(rate int) (*AACEncoder, error) {
	if !aac.Supported(rate, 2) {
		return nil, errors.New("AAC is not made at that rate")
	}
	e := &AACEncoder{w: newWorker(), rate: rate}
	var err error
	e.w.do(func() { err = e.setup() })
	if err != nil {
		e.Close()
		return nil, err
	}
	return e, nil
}

func (e *AACEncoder) setup() error {
	if e.mft = createTransform(&clsidAACEncoder); e.mft == 0 {
		return errors.New("Windows' AAC encoder is not available")
	}
	in := audioType(&formatPCM, e.rate)
	defer release(in)
	setU32(in, &mtAudioBlock, 4)
	setU32(in, &mtAudioBytesRate, uint32(e.rate*4))
	out := audioType(&formatAAC, e.rate)
	defer release(out)
	setU32(out, &mtAudioBytesRate, aac.BitRate/8)
	setU32(out, &mtAACPayload, 0) // bare frames, one to a sample; the headers are put on here
	setU32(out, &mtAACProfile, aacProfileLC)
	if hr := call(e.mft, mftSetInputType, 0, in, 0); !ok(hr) {
		return hrErr("AAC encoder: input type", hr)
	}
	if hr := call(e.mft, mftSetOutputType, 0, out, 0); !ok(hr) {
		return hrErr("AAC encoder: output type", hr)
	}
	call(e.mft, mftProcessMessage, msgBeginStreaming, 0)
	call(e.mft, mftProcessMessage, msgStartOfStream, 0)
	return nil
}

// Encode takes more sound (16-bit stereo, any whole number of samples)
// and returns whatever AAC is ready: none, or one or more frames, each
// with its ADTS header.
func (e *AACEncoder) Encode(pcm []byte) (frames []byte, err error) {
	pcm = pcm[:len(pcm)&^3]
	if len(pcm) == 0 {
		return nil, nil
	}
	e.w.do(func() { frames, err = e.encode(pcm) })
	return
}

func (e *AACEncoder) encode(pcm []byte) ([]byte, error) {
	if e.mft == 0 {
		return nil, errors.New("the AAC encoder is closed")
	}
	length := int64(len(pcm)/4) * 10000000 / int64(e.rate)
	var out []byte
	var fault error
	take := func() bool { // everything that is ready; false if something went wrong
		for {
			sample, result, hr := pullSound(e.mft)
			switch result {
			case pullGot:
				withSampleData(sample, func(data []byte) {
					if h, fits := aac.Header(e.rate, 2, len(data)); fits {
						out = append(append(out, h[:]...), data...)
					}
				})
				release(sample)
			case pullNeedInput:
				return true
			default:
				fault = hrErr("AAC encoder: output", hr)
				return false
			}
		}
	}
	sample := newSample(len(pcm), func(dst []byte) { copy(dst, pcm) }, e.at, length)
	if sample == 0 {
		return nil, errors.New("AAC encoder: out of memory")
	}
	defer release(sample)
	e.at += length
	hr := call(e.mft, mftProcessInput, 0, sample, 0)
	if hr == hrNotAccepting {
		// It wants what it has made taken away first.
		if !take() {
			return out, fault
		}
		hr = call(e.mft, mftProcessInput, 0, sample, 0)
	}
	if !ok(hr) {
		return out, hrErr("AAC encoder: input", hr)
	}
	take()
	return out, fault
}

// Close lets the encoder go.
func (e *AACEncoder) Close() {
	if e.w == nil {
		return
	}
	e.w.do(func() {
		release(e.mft)
		e.mft = 0
	})
	e.w.stop()
	e.w = nil
}

// AACDecoder turns AAC back into 16-bit stereo sound.
type AACDecoder struct {
	w    *worker
	mft  uintptr
	rate int
	at   int64
}

// CanDecodeAAC reports whether this PC can play sound sent as AAC.
func CanDecodeAAC() bool {
	d, err := NewAACDecoder(48000)
	if err != nil {
		return false
	}
	d.Close()
	return true
}

// NewAACDecoder starts a decoder for stereo AAC at the given rate.
func NewAACDecoder(rate int) (*AACDecoder, error) {
	if !aac.Supported(rate, 2) {
		return nil, errors.New("AAC is not played at that rate")
	}
	d := &AACDecoder{w: newWorker(), rate: rate}
	var err error
	d.w.do(func() { err = d.setup() })
	if err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

func (d *AACDecoder) setup() error {
	if d.mft = createTransform(&clsidAACDecoder); d.mft == 0 {
		return errors.New("Windows' AAC decoder is not available")
	}
	in := audioType(&formatAAC, d.rate)
	defer release(in)
	setU32(in, &mtAACPayload, 1) // each frame comes with its ADTS header
	setU32(in, &mtAACProfile, aacProfileLC)
	// What Windows calls the user data: the tail of its HEAACWAVEINFO
	// (payload type, profile, and three fields left at zero: twelve bytes)
	// and then the two bytes that describe the sound.
	user := append([]byte{1, 0, aacProfileLC, 0, 0, 0, 0, 0, 0, 0, 0, 0}, aac.Config(d.rate, 2)...)
	call(in, attrSetBlob, gp(&mtUserData), uintptr(unsafe.Pointer(&user[0])), uintptr(len(user)))
	if hr := call(d.mft, mftSetInputType, 0, in, 0); !ok(hr) {
		return hrErr("AAC decoder: input type", hr)
	}
	if !d.chooseOutput() {
		return errors.New("AAC decoder: it offers no 16-bit stereo output")
	}
	call(d.mft, mftProcessMessage, msgBeginStreaming, 0)
	call(d.mft, mftProcessMessage, msgStartOfStream, 0)
	return nil
}

// chooseOutput picks 16-bit stereo at the stream's rate from what the
// decoder offers.
func (d *AACDecoder) chooseOutput() bool {
	for i := 0; i < 32; i++ {
		var t uintptr
		if !ok(call(d.mft, mftGetOutputAvailableType, 0, uintptr(i), uintptr(unsafe.Pointer(&t)))) || t == 0 {
			return false
		}
		var sub guid
		call(t, attrGetGUID, gp(&mtSubtype), uintptr(unsafe.Pointer(&sub)))
		bits, _ := getU32(t, &mtAudioBits)
		channels, _ := getU32(t, &mtAudioChannels)
		rate, _ := getU32(t, &mtAudioRate)
		if sub != formatPCM || bits != 16 || channels != 2 || int(rate) != d.rate {
			release(t)
			continue
		}
		hr := call(d.mft, mftSetOutputType, 0, t, 0)
		release(t)
		return ok(hr)
	}
	return false
}

// Decode takes one or more frames of AAC, each with its ADTS header, and
// returns the sound that is ready (the first frames of a stream give
// none: a decoder needs a little run-up).
func (d *AACDecoder) Decode(frames []byte) (pcm []byte, err error) {
	d.w.do(func() { pcm, err = d.decode(frames) })
	return
}

func (d *AACDecoder) decode(stream []byte) ([]byte, error) {
	if d.mft == 0 {
		return nil, errors.New("the AAC decoder is closed")
	}
	frames, _ := aac.Split(stream)
	var out []byte
	const length = int64(aac.SamplesPerFrame) * 10000000
	for _, f := range frames {
		sample := newSample(len(f), func(dst []byte) { copy(dst, f) }, d.at, length/int64(d.rate))
		if sample == 0 {
			return out, errors.New("AAC decoder: out of memory")
		}
		d.at += length / int64(d.rate)
		hr := call(d.mft, mftProcessInput, 0, sample, 0)
		release(sample)
		if !ok(hr) && hr != hrNotAccepting {
			return out, hrErr("AAC decoder: input", hr)
		}
		for tries := 0; ; tries++ {
			got, result, hr := pullSound(d.mft)
			if result == pullGot {
				withSampleData(got, func(data []byte) { out = append(out, data...) })
				release(got)
				continue
			}
			if result == pullNeedInput {
				break
			}
			if result == pullStreamChange && tries < 4 && d.chooseOutput() {
				continue // it settled what it will produce; ask again
			}
			return out, hrErr("AAC decoder: output", hr)
		}
	}
	return out, nil
}

// Close lets the decoder go.
func (d *AACDecoder) Close() {
	if d.w == nil {
		return
	}
	d.w.do(func() {
		release(d.mft)
		d.mft = 0
	})
	d.w.stop()
	d.w = nil
}
