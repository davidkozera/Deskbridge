//go:build linux

package main

// Motion as video (the Steam Deck's version of the Windows server's
// video.go, which explains the idea).
//
// A still or mostly still screen is sent as the areas that changed. When
// large parts of it keep changing (a game, a film) the server switches to
// real video, encoded by the Deck's graphics hardware where that works and
// by its processor where it does not; when the motion stops it switches
// back and redraws, crisply, what the video touched.
//
// The encoding is done by ffmpeg, which SteamOS has (see internal/ffenc).
// Which ways of encoding work on this machine is found out once, in the
// background, when the server starts.

import (
	"encoding/binary"
	"log"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"deskbridge/internal/ffenc"
	"deskbridge/internal/motion"
	"deskbridge/internal/proto"
)

const (
	useTiles = iota
	useVideo
	leaveVideo

	exitAfter  = 300 * time.Millisecond // a screen gone quite still for this long ends video (see videoLoop)
	leastVideo = 256                    // video's part is no smaller than this each way
)

var (
	encodersReady atomic.Bool // the ways of encoding have been tried
	encoderKinds  []ffenc.Kind

	failedMu sync.Mutex
	failed   = map[string]bool{} // ways that stopped working since
)

// findEncoders tries the ways of encoding, once, in the background.
func findEncoders() {
	go func() {
		kinds, note := ffenc.Working()
		encoderKinds = kinds
		encodersReady.Store(true)
		if len(kinds) == 0 {
			log.Printf("video: motion will be sent as changed areas only: no way of encoding video works here (%s)", note)
			return
		}
		for _, k := range kinds {
			log.Printf("video: can encode %s on %s", ffenc.CodecName(k.Codec), k)
		}
		if note != "" {
			log.Printf("video: not usable: %s", note)
		}
	}()
}

func kindID(k ffenc.Kind) string { return ffenc.CodecName(k.Codec) + " " + k.Name }

// encoderKey is everything an encoder is started for.
type encoderKey struct {
	kind               string
	x, y               int // where on the screen its pictures are from
	w, h, fps, bitrate int
}

// part is the piece of the screen an encoder's pictures are of.
func (k encoderKey) part() proto.Rect { return proto.Rect{X: k.x, Y: k.y, W: k.w, H: k.h} }

type motionVideo struct {
	s        *session
	pol      motion.Policy // decides when video is on, and for which part of the screen (as on the Windows server)
	narrowed bool          // a new encoder took over a different part: see redrawOutside

	enc       *ffenc.Encoder
	key       encoderKey
	newStream bool
	stamps    []uint32 // when each picture given to the encoder was captured, the first at index stampsFrom
	stampsAt  int

	touched map[[2]int]struct{} // screen tiles drawn by video since the last crisp redraw
	areas   []proto.Rect        // changed areas not yet sent along with a frame
}

func newMotionVideo(s *session) *motionVideo {
	return &motionVideo{s: s, touched: map[[2]int]struct{}{}}
}

func (m *motionVideo) dropEncoder() {
	if m.enc != nil {
		m.enc.Close()
		m.enc = nil
	}
}

// want says which encoder the client's settings call for, if any: the
// first way that works whose codec the client can decode.
func (m *motionVideo) want(part proto.Rect, interval time.Duration, quality int) (ffenc.Kind, encoderKey, bool) {
	w, h := part.W, part.H
	if !m.s.videoOn.Load() || !encodersReady.Load() || w < 64 || h < 64 {
		return ffenc.Kind{}, encoderKey{}, false
	}
	mask := byte(m.s.codecs.Load())
	failedMu.Lock()
	defer failedMu.Unlock()
	for _, kind := range encoderKinds {
		if mask&kind.Codec == 0 || failed[kindID(kind)] {
			continue
		}
		k := encoderKey{kind: kindID(kind), x: part.X, y: part.Y, w: w &^ 1, h: h &^ 1, fps: int(time.Second / max(interval, time.Millisecond))}
		// Bits per pixel from the client's quality setting, as on Windows.
		bpp := min(max(0.04+float64(quality-50)/45*0.14, 0.03), 0.20)
		rate := float64(k.fps)
		if rate > 60 {
			rate = 60 * math.Sqrt(rate/60)
		}
		k.bitrate = int(min(max(float64(k.w*k.h)*rate*bpp, 1.5e6), 40e6))
		// A link slower than that gets what it can carry.
		if ceiling := m.s.link.VideoCap(time.Now()); ceiling > 0 {
			k.bitrate = min(k.bitrate, ceiling)
		}
		return kind, k, true
	}
	return ffenc.Kind{}, encoderKey{}, false
}

// ready makes sure the wanted encoder is running.
func (m *motionVideo) ready(kind ffenc.Kind, key encoderKey) bool {
	if m.enc != nil && m.key != key {
		if m.key.part() != key.part() {
			m.narrowed = true // what the old one drew outside the new one's part needs redrawing
		}
		m.dropEncoder()
	}
	if m.enc == nil {
		enc, err := ffenc.Start(kind, key.w, key.h, key.fps, key.bitrate)
		if err != nil {
			m.giveUpOn(key.kind, err)
			return false
		}
		m.enc, m.key, m.newStream = enc, key, true
		m.stamps, m.stampsAt = nil, 0
		log.Printf("%s: video: %s on %s, %d by %d at %d,%d, %d fps, %.1f Mbit/s", m.s.remote, ffenc.CodecName(kind.Codec), kind, key.w, key.h, key.x, key.y, key.fps, float64(key.bitrate)/1e6)
		m.s.note("video: encoder started: %s on %s, %dx%d at %d,%d, %d fps, %.1f Mbit/s", ffenc.CodecName(kind.Codec), kind, key.w, key.h, key.x, key.y, key.fps, float64(key.bitrate)/1e6)
		m.s.c.Send(proto.MsgNotice, false, notice(proto.NoticeVideo, "Motion is being sent as "+ffenc.CodecName(kind.Codec)+" video, encoded by: the "+deviceName()+"'s "+kindWords(kind)+"."))
	}
	return true
}

func kindWords(k ffenc.Kind) string {
	if k.Hardware {
		return "graphics hardware"
	}
	return "processor"
}

// giveUpOn stops using a way of encoding that has let us down; the next
// that works is used from then on.
func (m *motionVideo) giveUpOn(kind string, err error) {
	log.Printf("%s: video: %s stopped working, trying the next way: %v", m.s.remote, kind, err)
	m.s.note("video: %s stopped working, trying the next way: %v", kind, err)
	failedMu.Lock()
	failed[kind] = true
	failedMu.Unlock()
	m.dropEncoder()
	m.pol.Active = false
}

// partial reports whether video may cover only part of the screen: the
// client must know how to place it.
func (m *motionVideo) partial() bool { return m.s.can.Load()&proto.CanPlaceVideo != 0 }

// decide looks at what changed on the w×h screen in this frame and says
// how it should be sent: the ordinary way, or with the moving part as
// video (m.key.part() then says which part). fresh means a full redraw is
// due anyway.
//
// When video starts and ends, and which part of the screen it covers, is
// decided by internal/motion, as on the Windows server; this sees to the
// encoder it asks for. An encoder here takes a moment to start, and there
// is only ever one: when the part changes, the old one is stopped and the
// new one started in its place.
func (m *motionVideo) decide(rects []proto.Rect, w, h int, fresh bool, interval time.Duration, quality int) int {
	if m.s.restart.Swap(false) {
		m.dropEncoder() // the next video frame starts a new stream the client can pick up
	}
	m.pol.Size(w, h, tile)
	if fresh {
		if m.pol.Active {
			m.s.note("video: off (the whole picture is being redrawn)")
		}
		m.pol.Fresh()
		m.narrowed = false
		clear(m.touched)
		m.areas = nil
		if p := m.key.part(); m.enc != nil && (p.X+p.W > w || p.Y+p.H > h) {
			m.dropEncoder() // the screen changed size under it
		}
		return useTiles
	}
	if !m.s.videoOn.Load() || !encodersReady.Load() {
		m.dropEncoder() // switched off: the client may drop its decoder, so start afresh next time
		if m.pol.Stop() == motion.Leave {
			return leaveVideo
		}
		return useTiles
	}
	o := motion.Options{Tile: tile, Least: leastVideo, Partial: m.partial(), Limited: m.s.link.Limited(), Note: m.s.note}
	switch m.pol.Step(time.Now(), rects, nil, w, h, o, func(part proto.Rect) (proto.Rect, bool) {
		kind, key, wanted := m.want(part, interval, quality)
		if !wanted {
			m.dropEncoder()
			return proto.Rect{}, false
		}
		if !m.ready(kind, key) {
			return proto.Rect{}, false
		}
		return m.key.part(), true
	}) {
	case motion.Video:
		return useVideo
	case motion.Leave:
		return leaveVideo
	}
	return useTiles
}

// send encodes the video's part of the picture and sends what the encoder
// gives out, with the areas that changed (all inside that part) so that
// the client redraws only those, and with when the picture was captured
// so that the client can show frames evenly and in step with the sound.
// It reports whether anything was sent.
func (m *motionVideo) send(pix []byte, pixW int, rects []proto.Rect, captured time.Time) (bool, error) {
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
	m.stamps = append(m.stamps, uint32(captured.Sub(m.s.began)/time.Millisecond))
	// Its part of the picture starts k.y rows down and k.x pixels in.
	pkts, err := m.enc.Encode(pix[(k.y*pixW+k.x)*4:], pixW)
	if err != nil {
		m.giveUpOn(k.kind, err)
		return false, err
	}
	codec := m.enc.Kind.Codec
	for _, p := range pkts {
		hdr := make([]byte, 8, 12+8*len(m.areas))
		if p.Key {
			hdr[0] |= 1
		}
		if m.newStream {
			hdr[0] |= 2
			m.newStream = false
		}
		hdr[1] = codec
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
		// The frame is of the picture p.Picture: stamp it with when that
		// one was captured, and forget the ones before it.
		if i := p.Picture - m.stampsAt; i >= 0 && i < len(m.stamps) {
			stamp := binary.LittleEndian.AppendUint32(nil, m.stamps[i])
			m.stamps, m.stampsAt = m.stamps[i+1:], p.Picture+1
			if err := m.s.c.Send(proto.MsgStamp, false, stamp); err != nil {
				return false, err
			}
		}
		if err := m.s.c.Send(proto.MsgVideo, false, hdr, p.Data); err != nil {
			return false, err
		}
	}
	return len(pkts) > 0, nil
}

// owing reports whether the encoder holds a frame it has not given out
// (some versions of ffmpeg give each out only as the next picture goes
// in): if the screen has gone still, the same picture again fetches it.
func (m *motionVideo) owing() bool { return m.pol.Active && m.enc != nil && m.enc.Behind() > 0 }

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

// markForRedraw makes the ordinary method resend, pixel-perfect, every
// tile that video drew: it spoils one byte of each such tile in the
// remembered frame so the next comparison finds it changed.
func (m *motionVideo) markForRedraw(prev []byte, w int) {
	for t := range m.touched {
		if o := (t[1]*tile*w + t[0]*tile) * 4; o < len(prev) {
			prev[o] ^= 0xFF
		}
	}
	clear(m.touched)
	m.areas = nil
}
