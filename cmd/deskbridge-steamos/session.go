//go:build linux

package main

// One connected client: what it sends is acted on, and it is sent the
// screen as it changes, and sound if it wants it.
//
// The picture goes out the way the Windows server sends still pictures: the
// screen is compared with what the client already has, in 64-pixel tiles,
// and the tiles that differ are sent, sized to what the connection carries
// (see internal/pace). There is no video encoding here yet.
//
// Every client may use the keyboard and mouse; there is no taking of turns
// as on the Windows server.

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"log"
	"net"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"deskbridge/internal/direct"
	"deskbridge/internal/guard"
	"deskbridge/internal/motion"
	"deskbridge/internal/pace"
	"deskbridge/internal/proto"
	"deskbridge/internal/recorder"
	"deskbridge/internal/tilecache"
	"deskbridge/internal/update"
	"deskbridge/internal/wake"
)

const tile = 64

// versionShown is what clients are told this server's version is. The mark
// after the number tells a client that this is a Steam Deck, which takes a
// different update from a Windows PC (and keeps clients from before that
// was possible from offering it the Windows setup program).
var versionShown = proto.Version + update.SteamOSMark

type session struct {
	c       *proto.Conn
	nc      net.Conn
	remote  string
	fps     atomic.Int32
	quality atomic.Int32
	pending atomic.Int32
	link    pace.Meter
	done    atomic.Bool
	heard   atomic.Int64
	again   func(net.Conn) // serves another connection from the same client (see directFor)
	direct  atomic.Bool    // a direct connection is being arranged
	tries   atomic.Int32   // how many have been asked for
	pinged  atomic.Bool
	began   time.Time     // what video frames' capture times are counted from
	videoOn atomic.Bool   // the client wants motion sent as video
	codecs  atomic.Uint32 // which video codecs it can decode
	restart atomic.Bool   // it asked for a fresh video stream
	can     atomic.Uint32 // what it understands beyond the basics (the proto.Can values)
	asleep  atomic.Bool   // it asked not to be sent the screen for now (nobody is looking at its tab)
	refresh atomic.Bool   // it asked for the whole picture again
	tag     string        // what this connection is called in the record: c1, c2...

	watchMu  sync.Mutex
	watching bool // it counts among those the screen is being read for
	gone     bool // it has finished: it never counts again

	audio   chan []byte
	audioOn atomic.Bool

	heldMu  sync.Mutex
	keys    map[int]bool
	buttons map[int]bool
	x, y    int
}

func (s *session) closed() bool { return s.done.Load() }

// note adds a line about this connection to the record (see
// internal/recorder).
func (s *session) note(format string, args ...any) {
	recorder.Note(s.tag+" "+format, args...)
}

// watch says whether this connection wants the screen just now. The
// screen is read only while somebody does, so a connection that is asleep
// stops counting; final is for when it ends.
func (s *session) watch(on, final bool) {
	s.watchMu.Lock()
	defer s.watchMu.Unlock()
	if s.gone {
		return
	}
	s.gone = final
	if on != s.watching {
		s.watching = on
		if on {
			scr.join()
		} else {
			scr.leave()
		}
	}
}

var sessionCount atomic.Int32

func recordText() string {
	return recorder.Text("Deskbridge server (Steam Deck)", proto.Version)
}

func (s *session) close() {
	if !s.done.Swap(true) {
		s.nc.Close()
	}
}

func notice(kind byte, text string) []byte { return append([]byte{kind}, text...) }

var (
	sessMu   sync.Mutex
	sessions = map[*session]bool{}
)

const maxClients = 8

var logins guard.Guard

func serve(nc net.Conn, cfg *tls.Config, key []byte) {
	defer nc.Close()
	remote := nc.RemoteAddr().String()
	if tc, ok := nc.(*net.TCPConn); ok {
		tc.SetNoDelay(true)
		tc.SetKeepAlive(true)
		tc.SetKeepAlivePeriod(15 * time.Second)
	}
	// The password check, with guessing limited (see internal/guard).
	tc, role, err := logins.Handshake(nc, cfg, key)
	if err != nil {
		return
	}
	c := proto.NewConn(tc)
	if role == proto.RoleMaintenance {
		serveMaintenance(c, tc, remote)
		return
	}
	s := &session{c: c, nc: tc, remote: remote, audio: make(chan []byte, 64), keys: map[int]bool{}, buttons: map[int]bool{}}
	s.fps.Store(30)
	s.quality.Store(75)
	s.heard.Store(time.Now().UnixNano())
	s.again = func(nc net.Conn) { serve(nc, cfg, key) }
	s.began = time.Now()
	s.tag = fmt.Sprintf("c%d", sessionCount.Add(1))

	sessMu.Lock()
	if len(sessions) >= maxClients {
		sessMu.Unlock()
		c.Send(proto.MsgNotice, true, notice(proto.NoticeGeneral, "This Steam Deck is already serving as many clients as it can."))
		return
	}
	sessions[s] = true
	sessMu.Unlock()
	log.Printf("%s: connected", remote)
	s.note("connected")
	s.watch(true, false)
	defer func() {
		s.close()
		s.releaseHeld()
		sound.want(s, false)
		s.watch(false, true)
		s.note("disconnected")
		go func() { // its pictures of the screen go back to the system now
			time.Sleep(2 * time.Second)
			debug.FreeOSMemory()
		}()
		sessMu.Lock()
		delete(sessions, s)
		sessMu.Unlock()
		refreshFPS()
		log.Printf("%s: disconnected", remote)
	}()
	refreshFPS()

	c.Send(proto.MsgNotice, false, notice(proto.NoticeVersion, versionShown))
	c.Send(proto.MsgFeatures, false, []byte{proto.FeatSleep | proto.FeatRefresh | proto.FeatRecord})
	c.Send(proto.MsgRelayInfo, true, relayInfo())
	// No addresses: a Steam Deck cannot be woken over the network. Saying
	// so all the same tells the client that it can wake other PCs.
	c.Send(proto.MsgWakeInfo, true, nil)
	go s.videoLoop()
	go s.audioLoop()
	s.inputLoop()
}

// directFor arranges a direct connection for a client that came through
// the relay (see internal/direct): it opens a door for the client, says
// where, and waits a short while for it to come through. What comes
// through is served as any connection is, password check and all.
func (s *session) directFor(p []byte) {
	if !s.direct.CompareAndSwap(false, true) {
		return
	}
	defer s.direct.Store(false)
	client := direct.DecodeAddrs(p)
	if len(client) == 0 || s.tries.Add(1) > 4 {
		s.c.Send(proto.MsgDirectOffer, true, nil)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	find, done := context.WithTimeout(ctx, 4*time.Second)
	h, err := direct.NewHost(find)
	done()
	if err != nil {
		log.Printf("%s: no direct connection: %v", s.remote, err)
		s.c.Send(proto.MsgDirectOffer, true, nil)
		return
	}
	h.Punch(ctx, client)
	if s.c.Send(proto.MsgDirectOffer, true, h.Offer.Encode()) != nil {
		h.Close()
		return
	}
	conn, err := h.Accept(ctx)
	if err != nil {
		log.Printf("%s: the client did not get through directly (%v); staying on the relay", s.remote, err)
		return
	}
	log.Printf("%s: connected directly from %s", s.remote, conn.RemoteAddr())
	cancel()
	s.again(conn) // until that connection ends
}

// serveMaintenance answers a client that only wants to know the version,
// or to send an update, which this server cannot take.
func serveMaintenance(c *proto.Conn, nc net.Conn, remote string) {
	c.Send(proto.MsgNotice, true, notice(proto.NoticeVersion, versionShown))
	up := &updateReceiver{c: c, who: remote}
	for {
		nc.SetReadDeadline(time.Now().Add(2 * time.Minute))
		t, p, err := c.Read()
		if err != nil {
			return
		}
		if t == proto.MsgPing {
			c.Send(proto.MsgPong, true)
		} else {
			up.handle(t, p)
		}
	}
}

// refreshFPS sets how often the screen is read to the most any client asks.
func refreshFPS() {
	sessMu.Lock()
	most := int32(1)
	for s := range sessions {
		most = max(most, s.fps.Load())
	}
	sessMu.Unlock()
	scr.fps.Store(min(most, 60))
}

func (s *session) releaseHeld() {
	in := scr.input()
	s.heldMu.Lock()
	defer s.heldMu.Unlock()
	if in != nil {
		for k := range s.keys {
			in.key(k, false)
		}
		for b := range s.buttons {
			in.button(b, false, s.x, s.y)
		}
	}
	clear(s.keys)
	clear(s.buttons)
}

func (s *session) inputLoop() {
	up := &updateReceiver{c: s.c, who: s.remote}
	for {
		t, p, err := s.c.Read()
		if err != nil {
			return
		}
		s.heard.Store(time.Now().UnixNano())
		if up.handle(t, p) {
			continue
		}
		in := scr.input()
		switch t {
		case proto.MsgAck:
			if s.pending.Load() > 0 {
				s.pending.Add(-1)
			}
			s.link.Acked(time.Now())
		case proto.MsgPing:
			s.pinged.Store(true)
			s.c.Send(proto.MsgPong, true)
		case proto.MsgSettings:
			if len(p) < 4 {
				continue
			}
			s.fps.Store(int32(p[0]))
			s.quality.Store(int32(p[1]))
			refreshFPS()
			sound.want(s, p[2] != 0)
			if len(p) >= 7 {
				s.videoOn.Store(p[5] != 0)
				s.codecs.Store(uint32(p[6]))
			}
			if len(p) >= 10 {
				s.can.Store(uint32(p[9]))
			} else {
				s.can.Store(0)
			}
		case proto.MsgVideoRestart:
			s.restart.Store(true)
			s.note("the client asked for a fresh video stream")
		case proto.MsgSleep:
			if len(p) >= 1 {
				s.asleep.Store(p[0] != 0)
			}
		case proto.MsgRefresh:
			s.refresh.Store(true)
			s.note("the client asked for the whole picture again")
		case proto.MsgRecordGet:
			go s.c.Send(proto.MsgRecord, true, []byte(strings.ToValidUTF8(recordText(), "?")))
		case proto.MsgMouseMove:
			if len(p) < 4 || in == nil {
				continue
			}
			x, y := int(binary.LittleEndian.Uint16(p)), int(binary.LittleEndian.Uint16(p[2:]))
			s.heldMu.Lock()
			s.x, s.y = x, y
			s.heldMu.Unlock()
			in.move(x, y)
		case proto.MsgMouseBtn:
			if len(p) < 6 || in == nil {
				continue
			}
			b, down := int(p[0]), p[1] != 0
			x, y := int(binary.LittleEndian.Uint16(p[2:])), int(binary.LittleEndian.Uint16(p[4:]))
			s.heldMu.Lock()
			s.x, s.y = x, y
			if down {
				s.buttons[b] = true
			} else {
				delete(s.buttons, b)
			}
			s.heldMu.Unlock()
			in.button(b, down, x, y)
		case proto.MsgWheel:
			if len(p) < 3 || in == nil {
				continue
			}
			in.scroll(int(int16(binary.LittleEndian.Uint16(p))), p[2] != 0)
		case proto.MsgKey:
			if len(p) < 5 || in == nil {
				continue
			}
			code := linuxKey(binary.LittleEndian.Uint16(p), binary.LittleEndian.Uint16(p[2:]), p[4]&1 != 0)
			if code == 0 {
				continue
			}
			down := p[4]&2 == 0
			s.heldMu.Lock()
			if down {
				s.keys[code] = true
			} else {
				delete(s.keys, code)
			}
			s.heldMu.Unlock()
			in.key(code, down)
		case proto.MsgAction:
			if len(p) < 1 {
				continue
			}
			switch p[0] {
			case proto.ActionRestart:
				log.Printf("%s: asked for a restart", s.remote)
				go exec.Command("systemctl", "reboot").Run()
			case proto.ActionShutDown:
				log.Printf("%s: asked for a shutdown", s.remote)
				go exec.Command("systemctl", "poweroff").Run()
			default:
				s.c.Send(proto.MsgNotice, true, notice(proto.NoticeGeneral, "That shortcut belongs to Windows; a Steam Deck has no equivalent. Restart and Shut down work."))
			}
		case proto.MsgDirect:
			go s.directFor(p)
		case proto.MsgWake:
			// A PC on this network is asleep and the client cannot reach
			// it to wake it; this one can.
			if macs := wake.Decode(p); macs != nil {
				go func() {
					if _, err := wake.Send(macs); err != nil {
						log.Printf("%s: a wake-up could not be sent: %v", s.remote, err)
						s.c.Send(proto.MsgNotice, true, notice(proto.NoticeGeneral, "The Steam Deck could not send the wake-up: "+err.Error()+"."))
						return
					}
					log.Printf("%s: sent a wake-up for %s", s.remote, wake.Format(macs))
				}()
			}
		case proto.MsgRelaySet:
			address, key, _ := strings.Cut(string(p), "\n")
			if len(p) > 600 {
				address, key = "?", ""
			}
			if err := setRelay(strings.TrimSpace(address), strings.TrimSpace(key)); err != nil {
				s.c.Send(proto.MsgNotice, true, notice(proto.NoticeGeneral, "Internet access was not set up on the Steam Deck: "+err.Error()+"."))
			}
			s.c.Send(proto.MsgRelayInfo, true, relayInfo())
		}
	}
}

func (s *session) audioLoop() {
	for !s.closed() {
		var chunk []byte
		select {
		case chunk = <-s.audio:
		case <-time.After(time.Second):
			continue
		}
		if chunk == nil {
			if s.c.Send(proto.MsgAudioFmt, true, binary.LittleEndian.AppendUint32(nil, 48000)) != nil {
				return
			}
			continue
		}
		if s.audioOn.Load() && s.c.Send(proto.MsgAudio, true, chunk) != nil {
			return
		}
	}
}

func (s *session) videoLoop() {
	defer s.close()
	var (
		prev        []byte
		pw, ph      int
		f           *frame
		seen        uint64
		more        bool // part of the last frame is still to send
		toldHow     string
		toldProblem string
		toldLink    []byte
		toldLinkAt  time.Time
		lastSent    time.Time
		perPixel    = 0.25
		captured    time.Time // when the frame in hand came off the screen
		vid         = newMotionVideo(s)
		cleanAt     uint64            // prev is exactly the frame of this number; 0 if it is not exactly any
		fetched     bool              // the frame in hand is newly taken
		cache       *tilecache.Sender // what the client has been told to keep (see internal/tilecache); nil if it keeps nothing
		scroll      proto.Scroll      // finds scrolling (see proto.Scroll)
		slept       bool              // the client has been told this connection is asleep
		signs       = vitals{at: time.Now(), sentAt: 0}
	)
	defer vid.dropEncoder()
	sem := make(chan struct{}, runtime.NumCPU())
	for !s.closed() {
		if s.pinged.Load() && time.Since(time.Unix(0, s.heard.Load())) > 15*time.Second {
			log.Printf("%s: stopped answering; closing the connection", s.remote)
			s.note("the client stopped answering; connection closed")
			return
		}
		// Nobody is looking at this connection's tab: send nothing and
		// hold nothing (see the Windows server's videoLoop, which this
		// follows). If no other client is watching either, the screen
		// stops being read.
		if s.asleep.Load() {
			if !slept {
				slept = true
				prev, f, more, cleanAt, seen = nil, nil, false, 0, 0
				vid.dropEncoder()
				vid.pol.Active = false
				tilecache.Forget(cache, s.c)
				s.watch(false, false)
				s.c.Send(proto.MsgAsleep, true, []byte{1})
				s.note("asleep")
				go func() { time.Sleep(time.Second); debug.FreeOSMemory() }()
			}
			time.Sleep(100 * time.Millisecond)
			continue
		}
		if slept {
			slept = false
			s.watch(true, false)
			s.c.Send(proto.MsgAsleep, false, []byte{0})
			s.note("awake")
		}
		if s.refresh.Swap(false) {
			// The client wants everything again, from nothing. (The
			// frame in hand is gone over again for it.)
			prev, cleanAt = nil, 0
			more = f != nil
			s.restart.Store(true)
			tilecache.Forget(cache, s.c)
		}
		if keeps := s.can.Load()&proto.CanCache != 0; keeps != (cache != nil) {
			if keeps {
				cache = tilecache.NewSender(tilecache.Room)
			} else {
				cache = nil
			}
		}
		if now := time.Now(); now.Sub(signs.at) >= time.Second {
			signs.line(s, now, pw, ph, vid.pol.Active, cache)
		}
		interval := time.Second / time.Duration(min(max(s.fps.Load(), 1), 60))
		if !more {
			wait := 250 * time.Millisecond
			if vid.owing() {
				wait = 2 * interval
			}
			next, how, problem := scr.state(seen, wait)
			if how != toldHow {
				toldHow = how
				s.c.Send(proto.MsgNotice, false, notice(proto.NoticeCapture, how))
			}
			if problem != toldProblem {
				toldProblem = problem
				if problem != "" {
					s.c.Send(proto.MsgNotice, true, notice(proto.NoticeGeneral, problem))
				}
			}
			if now := time.Now(); now.Sub(toldLinkAt) >= 2*time.Second {
				toldLinkAt = now
				rate, roundTrip := s.link.Info()
				info := binary.LittleEndian.AppendUint32(nil, uint32(rate/1000))
				info = binary.LittleEndian.AppendUint16(info, uint16(min(roundTrip/time.Millisecond, 60000)))
				if string(info) != string(toldLink) {
					toldLink = info
					s.c.Send(proto.MsgLinkInfo, true, info)
				}
			}
			if next == nil {
				// The screen has gone still with a frame of video yet to
				// come out of the encoder: the same picture again
				// fetches it.
				if vid.owing() && f != nil && prev != nil && f.w == pw && f.h == ph {
					if sent, err := vid.send(f.pix, f.w, nil, captured); err != nil {
						prev = nil
					} else if sent {
						s.pending.Add(1)
						if s.c.Send(proto.MsgFrameEnd, true) != nil {
							return
						}
					}
				}
				// The motion has stopped altogether: back to the ordinary
				// way, redrawing crisply what the video touched. (The
				// frame in hand is gone over again for that.)
				if vid.pol.Active && f != nil && prev != nil && f.w == pw && f.h == ph && time.Since(lastSent) >= exitAfter {
					vid.pol.Active = false
					vid.markForRedraw(prev, f.w)
					more = true
				}
				continue
			}
			f, seen, captured, fetched = next, next.gen, time.Now(), true
		}
		// No faster than the client asked, and no more on their way at
		// once than the connection suits.
		if d := interval - time.Since(lastSent); d > 0 {
			time.Sleep(d)
		}
		for s.pending.Load() >= s.link.Window(interval) && !s.closed() {
			time.Sleep(2 * time.Millisecond)
		}
		if s.closed() {
			return
		}
		if prev == nil || f.w != pw || f.h != ph {
			prev, pw, ph = nil, f.w, f.h
			size := binary.LittleEndian.AppendUint32(nil, uint32(f.w))
			size = binary.LittleEndian.AppendUint32(size, uint32(f.h))
			if s.c.Send(proto.MsgSize, false, size) != nil {
				return
			}
		}
		// Where the screen capture said what changed between the frame
		// the client has and this one, only those places are compared.
		turn := time.Now()
		var all []proto.Rect
		if areas, ok := scr.changedBetween(cleanAt, f.gen); ok && fetched && cleanAt != 0 && prev != nil {
			all = proto.DirtyRectsIn(f.pix, prev, f.w, f.h, tile, areas)
		} else {
			all = proto.DirtyRects(f.pix, prev, f.w, f.h, tile)
		}
		// prev is exactly what the client is showing when nothing was left
		// over to send and video has drawn nothing: only then can part of
		// the picture be moved at both ends alike. A large change may be
		// scrolling: if so, the client is told to move what it has, and
		// only what is really new is sent (see proto.Scroll).
		var moves []proto.Move
		if prev != nil && !more && !vid.pol.Active && len(vid.touched) == 0 && s.can.Load()&proto.CanMove != 0 && motion.Area(all) >= 150000 {
			if m, found := scroll.Find(f.pix, prev, f.w, f.h, all); found && proto.ApplyMove(prev, f.w, f.h, m) {
				moves = append(moves, m)
				all = proto.DirtyRectsIn(f.pix, prev, f.w, f.h, tile, append(all, m.To()))
			}
		}
		signs.compare += time.Since(turn)
		fetched, cleanAt = false, 0
		more = false
		wroteMoves, beforeMoves := time.Now(), s.c.Sent()
		for _, m := range moves {
			if s.c.Send(proto.MsgMove, false, m.Encode()) != nil {
				return
			}
		}
		signs.moves += len(moves)
		// Tiles or video? (See video.go.) With video, only the part of
		// the screen that is moving goes as video; what changed outside
		// it follows the ordinary way in the same frame.
		var wrote time.Time // when the first of this frame began to be written: for measuring the link
		before := beforeMoves
		if len(moves) > 0 {
			wrote = wroteMoves
		}
		videoSent := false
		switch vid.decide(all, f.w, f.h, prev == nil, interval, int(min(max(s.quality.Load(), 1), 100))) {
		case useVideo:
			if vid.redrawOutside(prev, f.w) {
				// The encoder before drew outside this one's part: that
				// is redrawn the ordinary way, starting now.
				all = proto.DirtyRects(f.pix, prev, f.w, f.h, tile)
			}
			var inside []proto.Rect
			inside, all = motion.Split(all, vid.key.part())
			if len(inside) > 0 {
				encoding := time.Now()
				sent, err := vid.send(f.pix, f.w, inside, captured)
				signs.encode += time.Since(encoding)
				if err != nil {
					if s.closed() {
						return
					}
					prev = nil // start over with a full redraw the ordinary way
					continue
				}
				for _, r := range inside {
					for y := r.Y; y < r.Y+r.H; y++ {
						o := (y*f.w + r.X) * 4
						copy(prev[o:o+r.W*4], f.pix[o:o+r.W*4])
					}
				}
				if sent {
					videoSent = true
					signs.videoFrames++
					if wrote.IsZero() {
						wrote = encoding
					}
				}
			}
		case leaveVideo:
			// Redraw crisply what the video touched, starting now.
			vid.markForRedraw(prev, f.w)
			all = proto.DirtyRects(f.pix, prev, f.w, f.h, tile)
		}
		if len(all) == 0 && len(moves) == 0 && !videoSent {
			cleanAt = f.gen // nothing differs: prev is this frame
			continue
		}
		// On a slow connection a large change goes in pieces (see the
		// Windows server's videoLoop, which this follows).
		rects := all
		budget := s.link.Budget()
		if budget > 0 {
			n, guess := 0, 0.0
			for n < len(rects) && (n == 0 || guess < float64(budget)) {
				guess += float64(rects[n].W*rects[n].H) * perPixel
				n++
			}
			rects = rects[:n]
		}
		quality := s.link.Quality(int(min(max(s.quality.Load(), 1), 100)))
		// Encoded several at a time; what the client already holds is not
		// encoded at all.
		encoding := time.Now()
		out := tilecache.Prepare(cache, f.pix, f.w, rects, quality, sem)
		signs.encode += time.Since(encoding)
		size, encoded, pixels := 0, 0, 0
		for i, r := range rects {
			if budget > 0 && i > 0 && int64(size) >= budget*5/4 {
				rects, out = rects[:i], out[:i]
				break
			}
			size += out[i].Size()
			if !out[i].Held() {
				encoded += len(out[i].Data)
				pixels += r.W * r.H
			}
		}
		if pixels > 0 {
			perPixel = min(max(perPixel+0.3*(float64(encoded)/float64(pixels)-perPixel), 0.005), 3)
		}
		if prev == nil {
			prev = make([]byte, len(f.pix))
			copy(prev, f.pix)
			for _, r := range all[len(rects):] {
				for x := r.X; x < r.X+r.W; x += tile {
					prev[(r.Y*f.w+x)*4] ^= 0xFF // still to send
				}
			}
		} else {
			for _, r := range rects {
				for y := r.Y; y < r.Y+r.H; y++ {
					o := (y*f.w + r.X) * 4
					copy(prev[o:o+r.W*4], f.pix[o:o+r.W*4])
				}
			}
		}
		more = len(rects) < len(all)
		if !more {
			cleanAt = f.gen // everything that differed has been taken into prev
		}
		if wrote.IsZero() {
			wrote = time.Now()
		}
		for i, r := range rects {
			if tilecache.Send(cache, s.c, r, out[i]) != nil {
				return
			}
			if out[i].Held() {
				signs.held++
			}
		}
		signs.rects += len(rects)
		if len(rects) > 0 {
			signs.tileFrames++
		}
		s.link.Sent(wrote, s.c.Sent()-before)
		s.pending.Add(1)
		lastSent = time.Now()
		if s.c.Send(proto.MsgFrameEnd, true) != nil {
			return
		}
	}
}

// vitals gathers a connection's vital signs between one line of the record
// and the next.
type vitals struct {
	at                      time.Time
	sentAt                  int64
	whole, part             int64
	tileFrames, videoFrames int
	rects, held, moves      int
	compare, encode         time.Duration
	quiet                   int
}

// line writes the second's line. Idle seconds are skipped, but for one in
// ten to show the connection is alive.
func (v *vitals) line(s *session, now time.Time, w, h int, video bool, cache *tilecache.Sender) {
	sent, whole, part := s.c.Sent(), wholeFrames.Load(), partFrames.Load()
	if v.tileFrames+v.videoFrames > 0 || v.quiet >= 9 {
		mode := "tiles"
		if video {
			mode = "video"
		}
		rate, trip := s.link.Info()
		text := fmt.Sprintf("vitals %dx%d %s: %d tile + %d video frames, %d areas (%d held by client, %d moves), %d KB sent; screen helper gave %d whole + %d part frames; compare %d ms, encode %d ms; %d unacknowledged; link %d kbit/s %d ms; %s",
			w, h, mode, v.tileFrames, v.videoFrames, v.rects, v.held, v.moves, (sent-v.sentAt)>>10, whole-v.whole, part-v.part,
			v.compare.Milliseconds(), v.encode.Milliseconds(), s.pending.Load(), int(rate/1000), trip.Milliseconds(), recorder.Memory())
		if cache != nil {
			bytes, pieces := cache.Used()
			text += fmt.Sprintf("; client keeps %d KB in %d pieces, %d reused so far saving %d KB", bytes>>10, pieces, cache.Hits, cache.Saved>>10)
		}
		s.note("%s", text)
		v.quiet = 0
	} else {
		v.quiet++
	}
	*v = vitals{at: now, sentAt: sent, whole: whole, part: part, quiet: v.quiet}
}
