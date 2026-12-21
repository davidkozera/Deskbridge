//go:build windows

package main

// Motion as video.
//
// A still or mostly still screen is sent the usual way: only the areas that
// changed, with text pixel-perfect. When large parts of the screen keep
// changing for a while (a film, scrolling, dragging a window) that becomes
// heavy, so the server switches to a real video codec, using the PC's
// hardware encoder when it has one. Once the motion stops it switches back
// and redraws, crisply, just the areas the video touched.
//
// Short bursts, such as a window opening or closing, never switch: they are
// over before video would pay off, and switching costs more than it saves.
//
// Only the part of the screen that is moving becomes video (see
// internal/motion): a film playing in a window is encoded at the window's
// size, not the screen's, and everything around it goes on being sent the
// ordinary way, sharp. If the motion spreads or shrinks, so does the
// video's part, after a moment.
//
// An encoder is started in the background as soon as motion begins, so
// that the switch itself does not hold anything up, and when another is
// needed (the part changed, or the link's speed did) the one in use
// carries on until its successor is ready. It and the client's decoder
// are kept between bursts of motion: every frame reaches the client in
// order, so the two stay in step and a new burst simply continues the
// same video stream.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"deskbridge/internal/mf"
	"deskbridge/internal/motion"
	"deskbridge/internal/proto"
)

const (
	useTiles = iota
	useVideo
	leaveVideo

	tile       = 64
	leastVideo = 256 // video's part is no smaller than this each way: encoders refuse tiny pictures
)

// Encoders that failed are skipped from then on. Index: codec.
var (
	encoderSkip  [3]atomic.Int32
	encoderTotal [3]int
	encoderOnce  [3]sync.Once
)

func encodersLeft(codec byte) bool {
	encoderOnce[codec].Do(func() {
		encoderTotal[codec] = mf.EncoderCount(codec)
		log.Printf("video: %d %s encoder(s) available", encoderTotal[codec], mf.CodecName(codec))
	})
	return int(encoderSkip[codec].Load()) < encoderTotal[codec]
}

// encoderKey is everything an encoder is built for. A change in any of it
// needs a new encoder.
type encoderKey struct {
	codec              byte
	x, y               int // where on the screen its pictures are from
	w, h, fps, bitrate int
	device             uintptr // the graphics device its pictures stay on (see gpuvideo.go); 0 for the usual way
}

// part is the piece of the screen an encoder's pictures are of.
func (k encoderKey) part() proto.Rect { return proto.Rect{X: k.x, Y: k.y, W: k.w, H: k.h} }

type warmResult struct {
	key encoderKey
	enc *mf.Encoder
	err error
}

type motionVideo struct {
	s *session

	enc       *mf.Encoder
	key       encoderKey
	started   time.Time
	newStream bool
	warming   bool
	warm      chan warmResult

	pol         motion.Policy // decides when video is on, and for which part of the screen
	narrowed    bool          // a new encoder took over a smaller or different part: see redrawOutside
	lastVideo   time.Time     // when video was last sent: an encoder unused for long is let go
	fed, silent int           // pictures given to the encoder, and how many of the latest brought nothing out
	silences    int           // times in a row it had to be restarted for that

	touched map[[2]int]struct{} // screen tiles drawn by video since the last crisp redraw

	gpuDevice uintptr // set for each frame by the loop: the device video can stay on just now, or 0
	gpuFrame  uintptr // and the picture in hand as a texture there
	gpuMisses int     // pictures in a row that had no such texture

	fits       bool         // the encoder in use (if any) is for a part that lies inside the screen as it is now
	wroteAt    time.Time    // when the last frame sent began to be written, and
	wroteBytes int64        // its size: for measuring the link (see internal/pace)
	areas      []proto.Rect // changed areas not yet sent along with a frame
}

func newMotionVideo(s *session) *motionVideo {
	return &motionVideo{s: s, warm: make(chan warmResult, 1), touched: map[[2]int]struct{}{}}
}

// want says which encoder the current settings call for, if any, to make
// video of the given part of the screen: H.265 if the client can decode it
// and this PC can encode it, otherwise H.264.
func (m *motionVideo) want(part proto.Rect, interval time.Duration, quality int) (encoderKey, bool) {
	if !m.s.videoOn.Load() || part.W < 64 || part.H < 64 {
		return encoderKey{}, false
	}
	mask := byte(m.s.codecs.Load())
	for _, c := range []byte{proto.CodecHEVC, proto.CodecH264} {
		if mask&c == 0 || !encodersLeft(c) {
			continue
		}
		k := encoderKey{codec: c, x: part.X, y: part.Y, w: part.W &^ 1, h: part.H &^ 1, fps: int(time.Second / max(interval, time.Millisecond))}
		if !gpuVideoBroken.Load() {
			k.device = m.gpuDevice
		}
		// Bits per pixel from the client's quality setting: about 0.04 at
		// 50, 0.15 at 85.
		bpp := min(max(0.04+float64(quality-50)/45*0.14, 0.03), 0.20)
		// Above 60 frames a second each frame differs less from the last, so
		// the bit rate grows more slowly than the frame rate.
		rate := float64(k.fps)
		if rate > 60 {
			rate = 60 * math.Sqrt(rate/60)
		}
		// However little that comes to, no less than 2 Mbit/s (1 for a
		// small part of the screen).
		least := 2e6
		if k.w*k.h < 1000000 {
			least = 1e6
		}
		k.bitrate = int(min(max(float64(k.w*k.h)*rate*bpp, least), 80e6))
		// A link slower than that gets what it can carry.
		if ceiling := m.s.link.VideoCap(time.Now()); ceiling > 0 {
			k.bitrate = min(k.bitrate, ceiling)
		}
		return k, true
	}
	return encoderKey{}, false
}

// partial reports whether video may cover only part of the screen: the
// client must know how to place it, and the picture must be coming through
// memory (video kept on the graphics card is made of whole pictures).
func (m *motionVideo) partial() bool {
	return m.s.can.Load()&proto.CanPlaceVideo != 0 && (m.gpuDevice == 0 || gpuVideoBroken.Load())
}

func (m *motionVideo) dropEncoder() {
	if m.enc != nil {
		m.enc.Close()
		m.enc = nil
	}
	m.fed, m.silent = 0, 0
}

func (m *motionVideo) close() {
	m.dropEncoder()
	if m.warming { // let the one being started finish, then discard it
		go func() {
			if r := <-m.warm; r.enc != nil {
				r.enc.Close()
			}
		}()
	}
}

// ready makes sure the wanted encoder exists, starting it in the background
// if not, and reports whether there is one to use right now: the wanted
// one, or the one from before, which carries on while its successor is
// being started so that the video does not stop for the change. It never
// waits.
func (m *motionVideo) ready(key encoderKey) bool {
	select {
	case r := <-m.warm:
		m.warming = false
		switch {
		case r.err != nil && r.key.device != 0:
			// Not the encoder's fault, as far as is known: it is the
			// experimental way of feeding it that is given up.
			log.Printf("video: keeping the picture on the graphics card did not work (%v); making video the usual way", r.err)
			m.s.note("video: graphics-card path failed to start: %v", r.err)
			gpuVideoBroken.Store(true)
		case r.err != nil:
			log.Printf("video: %s encoder unusable, trying the next one: %v", mf.CodecName(r.key.codec), r.err)
			m.s.note("video: %s encoder unusable: %v", mf.CodecName(r.key.codec), r.err)
			encoderSkip[r.key.codec].Add(1)
		case r.key != key:
			r.enc.Close() // what is wanted changed while it was starting
		default:
			was := m.enc != nil
			if was && m.key.part() != r.key.part() {
				m.narrowed = true // what the old one drew outside the new one's part needs redrawing
			}
			m.dropEncoder()
			m.enc, m.key, m.started, m.newStream = r.enc, r.key, time.Now(), true
			m.lastVideo, m.fits = m.started, true
			log.Printf("video: ready: %v, %d by %d at %d,%d, %d fps, %.1f Mbit/s", r.enc, key.w, key.h, key.x, key.y, key.fps, float64(key.bitrate)/1e6)
			m.s.note("video: encoder ready: %v, %dx%d at %d,%d, %d fps, %.1f Mbit/s", r.enc, key.w, key.h, key.x, key.y, key.fps, float64(key.bitrate)/1e6)
			m.s.c.Send(proto.MsgNotice, false, append([]byte{proto.NoticeVideo}, fmt.Sprintf("Motion is being sent as %s video, encoded by: %v.", mf.CodecName(key.codec), r.enc)...))
		}
	default:
	}
	if m.enc != nil && m.key != key && (m.key.codec != key.codec || m.key.device != key.device || !m.fits) {
		m.dropEncoder() // it cannot stand in for the one wanted
	}
	if (m.enc == nil || m.key != key) && !m.warming {
		m.warming = true
		skip := int(encoderSkip[key.codec].Load())
		go func() {
			enc, err := mf.NewEncoderOn(key.device, key.codec, key.w, key.h, key.fps, key.bitrate, skip)
			m.warm <- warmResult{key, enc, err}
		}()
	}
	return m.enc != nil
}

// decide looks at what changed on the w×h screen in this frame and says
// how it should be sent: the ordinary way, or with the moving part as
// video (m.key.part() then says which part). fresh means a full redraw is
// due anyway; waiting says which tiles are only changed because they have
// not been sent yet, which is not motion.
//
// When video starts and ends, and which part of the screen it covers, is
// decided by internal/motion; this sees to the encoders it asks for.
func (m *motionVideo) decide(rects []proto.Rect, waiting func(tx, ty int) bool, w, h int, fresh bool, interval time.Duration, quality int) int {
	if m.s.restart.Swap(false) {
		m.dropEncoder() // the next video frame starts a new stream the client can pick up
	}
	now := time.Now()
	m.pol.Size(w, h, tile)
	if p := m.key.part(); m.enc != nil {
		m.fits = p.X+p.W <= w && p.Y+p.H <= h
	}
	if fresh {
		// Everything is about to be redrawn the ordinary way.
		if m.pol.Active {
			m.s.note("video: off (the whole picture is being redrawn)")
		}
		m.pol.Fresh()
		m.narrowed = false
		clear(m.touched)
		m.areas = nil
		if m.enc != nil && !m.fits {
			m.dropEncoder() // the screen changed size under it
		}
		return useTiles
	}
	if !m.s.videoOn.Load() {
		m.dropEncoder() // switched off: the client may drop its decoder, so start afresh next time
		if m.pol.Stop() == motion.Leave {
			return leaveVideo
		}
		return useTiles
	}
	o := motion.Options{Tile: tile, Least: leastVideo, Partial: m.partial(), Limited: m.s.link.Limited(), Note: m.s.note}
	switch m.pol.Step(now, rects, waiting, w, h, o, func(part proto.Rect) (proto.Rect, bool) {
		key, wanted := m.want(part, interval, quality)
		if !wanted {
			m.dropEncoder()
			return proto.Rect{}, false
		}
		if !m.ready(key) {
			return proto.Rect{}, false
		}
		return m.key.part(), true
	}) {
	case motion.Video:
		return useVideo
	case motion.Leave:
		return leaveVideo
	}
	// An encoder nothing has needed for a couple of minutes is let go,
	// with the memory it holds. The next video starts afresh.
	if m.enc != nil && !m.warming && !m.pol.Heavy() && now.Sub(m.lastVideo) > 2*time.Minute {
		m.dropEncoder()
		m.s.note("video: encoder let go after two minutes unused")
	}
	return useTiles
}

// send encodes the video's part of the captured picture and sends what
// the encoder produced, together with the areas that changed (all inside
// that part) so the client redraws only those. It reports whether anything
// was sent. captured is when the picture was taken off the screen; it goes
// ahead of the frame, so that the client can show frames as evenly as they
// were captured and in step with the sound.
func (m *motionVideo) send(pix []byte, pixW int, rects []proto.Rect, captured time.Time) (bool, error) {
	if m.enc == nil {
		m.pol.Active = false
		return false, errors.New("no encoder")
	}
	k := m.key
	for _, r := range rects {
		for y := r.Y; y < r.Y+r.H; y += tile {
			for x := r.X; x < r.X+r.W; x += tile {
				m.touched[[2]int{x / tile, y / tile}] = struct{}{}
			}
		}
	}
	if m.areas = append(m.areas, rects...); len(m.areas) > 2000 {
		m.areas = []proto.Rect{k.part()}
	}

	var pkts []mf.Packet
	var err error
	if k.device != 0 && m.gpuFrame == 0 && m.gpuMisses < 5 {
		// No texture for this picture: usual for one or two as the
		// capture changes over. Leave it out; the next carries on.
		m.gpuMisses++
		return false, nil
	}
	if k.device != 0 {
		m.gpuMisses = 0
		// The picture is already on the graphics card in the layout the
		// encoder wants (see gpuvideo.go): hand over that.
		if pkts, err = m.enc.EncodeTexture(m.gpuFrame, time.Since(m.started)); err != nil {
			log.Printf("video: keeping the picture on the graphics card stopped working (%v); making video the usual way", err)
			gpuVideoBroken.Store(true)
			m.dropEncoder()
			m.pol.Active = false
			return false, err
		}
	} else {
		// Its part of the picture starts k.y rows down and k.x pixels in.
		from := pix[(k.y*pixW+k.x)*4:]
		pkts, err = m.enc.Encode(func(dst []byte) { proto.BGRAToNV12(dst, from, pixW, k.w, k.h) }, time.Since(m.started))
	}
	if err != nil {
		log.Printf("video: %s stopped working, trying the next encoder: %v", m.enc.Name, err)
		m.s.note("video: encoder %s stopped working: %v", m.enc.Name, err)
		encoderSkip[k.codec].Add(1)
		m.dropEncoder()
		m.pol.Active = false
		return false, err
	}
	// An encoder that takes pictures and gives nothing back has stuck.
	// (A few at the start are normal: some hold on to the first ones.)
	// Start another; if that does the same, move on to the next kind.
	if m.fed++; len(pkts) > 0 {
		m.silent, m.silences = 0, 0
	} else if m.silent++; m.silent >= max(3*k.fps/2, 30) {
		m.silences++
		log.Printf("video: %s took %d pictures and produced nothing; restarting it", m.enc.Name, m.silent)
		m.s.note("repair: encoder %s produced nothing for %d pictures; restarted (time %d)", m.enc.Name, m.silent, m.silences)
		if m.silences >= 2 {
			encoderSkip[k.codec].Add(1)
			m.silences = 0
		}
		m.dropEncoder()
		m.pol.Active = false
		return false, errors.New("the encoder produced nothing")
	}
	m.wroteAt, m.wroteBytes = time.Now(), 0
	m.lastVideo = m.wroteAt
	for _, p := range pkts {
		hdr := make([]byte, 8, 12+8*len(m.areas))
		if p.Key {
			hdr[0] |= 1
		}
		if m.newStream {
			hdr[0] |= 2
			m.newStream = false
		}
		hdr[1] = k.codec
		binary.LittleEndian.PutUint16(hdr[2:], uint16(k.w))
		binary.LittleEndian.PutUint16(hdr[4:], uint16(k.h))
		binary.LittleEndian.PutUint16(hdr[6:], uint16(len(m.areas)))
		if m.partial() {
			// Where on the picture this video belongs.
			hdr[0] |= 4
			hdr = binary.LittleEndian.AppendUint16(hdr, uint16(k.x))
			hdr = binary.LittleEndian.AppendUint16(hdr, uint16(k.y))
		}
		for _, r := range m.areas {
			for _, v := range []int{r.X, r.Y, r.W, r.H} {
				hdr = binary.LittleEndian.AppendUint16(hdr, uint16(v))
			}
		}
		m.areas = m.areas[:0] // sent with the first frame; later ones add nothing
		m.wroteBytes += int64(len(hdr) + len(p.Data) + 5 + 9)
		stamp := binary.LittleEndian.AppendUint32(nil, uint32(captured.Sub(m.s.began)/time.Millisecond))
		if err := m.s.c.Send(proto.MsgStamp, false, stamp); err != nil {
			return false, err
		}
		if err := m.s.c.Send(proto.MsgVideo, false, hdr, p.Data); err != nil {
			return false, err
		}
	}
	return len(pkts) > 0, nil
}

// redrawOutside is for when a new encoder has taken over with a different
// part of the screen: whatever the old one drew outside the new part is
// marked, as markForRedraw does, to be sent again the ordinary way. It
// reports whether anything was.
func (m *motionVideo) redrawOutside(prev []byte, w int) bool {
	if !m.narrowed {
		return false
	}
	m.narrowed = false
	part, any := m.key.part(), false
	for t := range m.touched {
		if motion.Touches(proto.Rect{X: t[0] * tile, Y: t[1] * tile, W: tile, H: tile}, part) {
			continue
		}
		if o := (t[1]*tile*w + t[0]*tile) * 4; o < len(prev) {
			prev[o] ^= 0xFF
			any = true
		}
		delete(m.touched, t)
	}
	return any
}

// markForRedraw makes the ordinary method resend, pixel-perfect, every tile
// that video drew: it spoils one byte of each such tile in the remembered
// frame so the next comparison finds it changed.
func (m *motionVideo) markForRedraw(prev []byte, w int) {
	for t := range m.touched {
		if o := (t[1]*tile*w + t[0]*tile) * 4; o < len(prev) {
			prev[o] ^= 0xFF
		}
	}
	clear(m.touched)
	m.areas = nil
}
