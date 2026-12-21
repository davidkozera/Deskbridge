// Package aac handles the framing of AAC sound as Deskbridge sends it.
//
// Sound used to cross as it was recorded: 16-bit samples, about 1.5
// megabits a second whenever anything was playing. That is more than the
// picture needs for ordinary desktop work. It now goes as AAC, the
// compression most music and film sound uses, at about a tenth of that.
// Windows encodes and decodes it itself (see internal/mf); a Steam Deck
// encodes it with ffmpeg.
//
// Each frame of AAC (1024 samples, about a fiftieth of a second) travels
// with a seven-byte ADTS header in front, which says how long the frame
// is and what it holds, so a decoder needs nothing else to play it. This
// package makes and reads those headers. It does no compressing itself.
package aac

// SamplesPerFrame is how many samples of each channel one frame holds.
const SamplesPerFrame = 1024

// BitRate is what the encoders are asked for, in bits a second: enough
// for stereo music to sound right.
const BitRate = 160000

var rates = []int{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000}

func rateIndex(rate int) int {
	for i, r := range rates {
		if r == rate {
			return i
		}
	}
	return -1
}

// Supported reports whether sound of this kind is sent as AAC: the
// encoders on both kinds of server take stereo at these two rates.
func Supported(rate, channels int) bool {
	return channels == 2 && (rate == 48000 || rate == 44100)
}

// Header makes the ADTS header for one frame of AAC-LC whose data is n
// bytes long. ok is false for a rate or size that has no header.
func Header(rate, channels, n int) (h [7]byte, ok bool) {
	idx, total := rateIndex(rate), n+7
	if idx < 0 || channels < 1 || channels > 7 || n <= 0 || total >= 1<<13 {
		return h, false
	}
	h[0] = 0xFF
	h[1] = 0xF1 // MPEG-4, no checksum
	h[2] = 1<<6 | byte(idx)<<2 | byte(channels>>2)
	h[3] = byte(channels&3)<<6 | byte(total>>11)
	h[4] = byte(total >> 3)
	h[5] = byte(total&7)<<5 | 0x1F
	h[6] = 0xFC
	return h, true
}

// Frame is what one ADTS header says of the frame it begins.
type Frame struct {
	Rate, Channels int
	Length         int // of the whole frame, header included
	Header         int // of the header: 7, or 9 with a checksum
}

// Parse reads the header at the start of b. ok is false if there is none.
func Parse(b []byte) (f Frame, ok bool) {
	if len(b) < 7 || b[0] != 0xFF || b[1]&0xF6 != 0xF0 {
		return f, false
	}
	idx := int(b[2] >> 2 & 15)
	if idx >= len(rates) {
		return f, false
	}
	f.Rate = rates[idx]
	f.Channels = int(b[2]&1)<<2 | int(b[3]>>6)
	f.Length = int(b[3]&3)<<11 | int(b[4])<<3 | int(b[5]>>5)
	f.Header = 7
	if b[1]&1 == 0 {
		f.Header = 9
	}
	if f.Length <= f.Header {
		return f, false
	}
	return f, true
}

// Split cuts a stream of ADTS frames into its frames. Whatever is left at
// the end (part of a frame still arriving) comes back as rest. Bytes that
// are not the start of a frame are skipped, so a stream joined part of
// the way through finds its feet.
func Split(b []byte) (frames [][]byte, rest []byte) {
	for len(b) >= 7 {
		f, ok := Parse(b)
		if !ok {
			b = b[1:]
			continue
		}
		if len(b) < f.Length {
			break
		}
		frames = append(frames, b[:f.Length])
		b = b[f.Length:]
	}
	return frames, b
}

// Config is the two bytes ("AudioSpecificConfig") that describe AAC-LC
// sound of this kind to a decoder that wants telling apart from the
// headers.
func Config(rate, channels int) []byte {
	idx := rateIndex(rate)
	if idx < 0 {
		return nil
	}
	return []byte{2<<3 | byte(idx>>1), byte(idx&1)<<7 | byte(channels)<<3}
}
