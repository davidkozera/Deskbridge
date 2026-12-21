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
	"log"
	"net"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"deskbridge/internal/direct"
	"deskbridge/internal/guard"
	"deskbridge/internal/pace"
	"deskbridge/internal/proto"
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

	audio   chan []byte
	audioOn atomic.Bool

	heldMu  sync.Mutex
	keys    map[int]bool
	buttons map[int]bool
	x, y    int
}

func (s *session) closed() bool { return s.done.Load() }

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

	sessMu.Lock()
	if len(sessions) >= maxClients {
		sessMu.Unlock()
		c.Send(proto.MsgNotice, true, notice(proto.NoticeGeneral, "This Steam Deck is already serving as many clients as it can."))
		return
	}
	sessions[s] = true
	sessMu.Unlock()
	log.Printf("%s: connected", remote)
	scr.join()
	defer func() {
		s.close()
		s.releaseHeld()
		sound.want(s, false)
		scr.leave()
		sessMu.Lock()
		delete(sessions, s)
		sessMu.Unlock()
		refreshFPS()
		log.Printf("%s: disconnected", remote)
	}()
	refreshFPS()

	c.Send(proto.MsgNotice, false, notice(proto.NoticeVersion, versionShown))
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
			s.pending.Add(-1)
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
		case proto.MsgVideoRestart:
			s.restart.Store(true)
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
		cleanAt     uint64 // prev is exactly the frame of this number; 0 if it is not exactly any
		fetched     bool   // the frame in hand is newly taken
	)
	defer vid.dropEncoder()
	sem := make(chan struct{}, runtime.NumCPU())
	for !s.closed() {
		if s.pinged.Load() && time.Since(time.Unix(0, s.heard.Load())) > 15*time.Second {
			log.Printf("%s: stopped answering; closing the connection", s.remote)
			return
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
				if vid.active && f != nil && prev != nil && f.w == pw && f.h == ph && time.Since(lastSent) >= exitAfter {
					vid.active = false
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
		var all []proto.Rect
		if areas, ok := scr.changedBetween(cleanAt, f.gen); ok && fetched && cleanAt != 0 && prev != nil {
			all = proto.DirtyRectsIn(f.pix, prev, f.w, f.h, tile, areas)
		} else {
			all = proto.DirtyRects(f.pix, prev, f.w, f.h, tile)
		}
		fetched, cleanAt = false, 0
		more = false
		// Tiles or video? (See video.go.)
		area := 0
		for _, r := range all {
			area += r.W * r.H
		}
		switch vid.decide(area, f.w, f.h, prev == nil, interval, int(min(max(s.quality.Load(), 1), 100))) {
		case useVideo:
			wrote, before := time.Now(), s.c.Sent()
			sent, err := vid.send(f.pix, f.w, all, captured)
			if err != nil {
				if s.closed() {
					return
				}
				prev = nil // start over with a full redraw the ordinary way
				continue
			}
			copy(prev, f.pix)
			cleanAt = f.gen
			lastSent = time.Now()
			if sent {
				s.link.Sent(wrote, s.c.Sent()-before)
				s.pending.Add(1)
				if s.c.Send(proto.MsgFrameEnd, true) != nil {
					return
				}
			}
			continue
		case leaveVideo:
			// Redraw crisply what the video touched, starting now.
			vid.markForRedraw(prev, f.w)
			all = proto.DirtyRects(f.pix, prev, f.w, f.h, tile)
		}
		if len(all) == 0 {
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
		type enc struct {
			kind byte
			data []byte
		}
		out := make([]enc, len(rects))
		var wg sync.WaitGroup
		for i, r := range rects {
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer func() { <-sem; wg.Done() }()
				out[i].kind, out[i].data = proto.EncodeRect(f.pix, f.w, r, quality)
			}()
		}
		wg.Wait()
		size, pixels := 0, 0
		for i, r := range rects {
			if budget > 0 && i > 0 && int64(size) >= budget*5/4 {
				rects, out = rects[:i], out[:i]
				break
			}
			size += len(out[i].data)
			pixels += r.W * r.H
		}
		perPixel = min(max(perPixel+0.3*(float64(size)/float64(max(pixels, 1))-perPixel), 0.005), 3)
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
		wrote, before := time.Now(), s.c.Sent()
		for i, r := range rects {
			hdr := make([]byte, 9)
			binary.LittleEndian.PutUint16(hdr[0:], uint16(r.X))
			binary.LittleEndian.PutUint16(hdr[2:], uint16(r.Y))
			binary.LittleEndian.PutUint16(hdr[4:], uint16(r.W))
			binary.LittleEndian.PutUint16(hdr[6:], uint16(r.H))
			hdr[8] = out[i].kind
			if s.c.Send(proto.MsgRect, false, hdr, out[i].data) != nil {
				return
			}
		}
		s.link.Sent(wrote, s.c.Sent()-before)
		s.pending.Add(1)
		lastSent = time.Now()
		if s.c.Send(proto.MsgFrameEnd, true) != nil {
			return
		}
	}
}
