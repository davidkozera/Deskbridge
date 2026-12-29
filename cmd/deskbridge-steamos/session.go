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
	"deskbridge/internal/focus"
	"encoding/binary"
	"fmt"
	"log"
	"net"
	"os/exec"
	"runtime"
	"runtime/debug"
	"sort"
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
	"deskbridge/internal/relay"
	"deskbridge/internal/resume"
	"deskbridge/internal/tilecache"
	"deskbridge/internal/wake"
	"net/netip"
)

const tile = 64

// versionShown is what clients are told this server's version is. The mark
// after the number tells a client that this is a Steam Deck, which takes a
// different update from a Windows PC (and keeps clients from before that
// was possible from offering it the Windows setup program).
var versionShown = proto.Version + versionMark()

type session struct {
	c      *proto.Conn
	nc     net.Conn
	remote string
	// The client has asked for games at full size (proto.MsgGameSize).
	fullGames atomic.Bool
	// What the client has said of itself (proto.MsgIAm), and when it
	// connected. Guarded by sessMu.
	instance   [8]byte
	clientName string
	born       time.Time
	fps        atomic.Int32
	quality    atomic.Int32
	pending    atomic.Int32
	link       pace.Meter
	done       atomic.Bool
	heard      atomic.Int64
	again      func(net.Conn) // serves another connection from the same client (see directFor)
	direct     atomic.Bool    // a direct connection is being arranged
	tries      atomic.Int32   // how many have been asked for
	pinged     atomic.Bool
	began      time.Time                  // what video frames' capture times are counted from
	videoOn    atomic.Bool                // the client wants motion sent as video
	codecs     atomic.Uint32              // which video codecs it can decode
	restart    atomic.Bool                // it asked for a fresh video stream
	can        atomic.Uint32              // what it understands beyond the basics (the proto.Can values)
	asleep     atomic.Bool                // it asked not to be sent the screen for now (nobody is looking at its tab)
	refresh    atomic.Bool                // it asked for the whole picture again
	tag        string                     // what this connection is called in the record: c1, c2...
	far        bool                       // it comes from across the internet (through the relay, or directly): the link may be slow
	road       *direct.Stats              // on a direct connection, how its packets are faring
	token      resume.Token               // what the client comes back with if the connection drops (see internal/resume)
	ask        atomic.Pointer[resume.Ask] // it has come back, and asks to carry on from an earlier connection's picture
	bye        atomic.Bool                // it closed the connection on purpose
	settled    atomic.Bool                // its settings have arrived
	keepUp     atomic.Int32               // the most frames a second it says it can show just now; 0 for no such limit

	watchMu  sync.Mutex
	watching bool // it counts among those the screen is being read for
	gone     bool // it has finished: it never counts again

	audio   chan soundChunk
	audioOn atomic.Bool

	heldMu  sync.Mutex
	focus   focus.Tracker // where the client's person is looking: sent first (see internal/focus)
	keys    map[int]bool
	buttons map[int]bool
	x, y    int
}

func (s *session) closed() bool { return s.done.Load() }

// takesAAC reports whether this client can play sound sent as AAC.
func (s *session) takesAAC() bool { return s.can.Load()&proto.CanAAC != 0 }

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

// inputAt is when anyone at a client last typed, clicked or turned the
// wheel (UnixNano). For a moment after, the screen is read and sent at a
// quicker beat, so that what they did shows without waiting for the next
// ordinary look (see pace.Rest).
var inputAt atomic.Int64

func acted() { inputAt.Store(time.Now().UnixNano()) }

// takeParked hands over the picture kept under a token. The connection it
// belonged to may not know yet that it is over (the client can notice a
// dead link sooner than the server does, and be back first): if it is
// still going it is ended, and given a moment to put its picture by.
func takeParked(t resume.Token) *resume.Parked {
	if p := parked.Take(t); p != nil {
		return p
	}
	sessMu.Lock()
	var old *session
	for o := range sessions {
		if o.token == t {
			old = o
		}
	}
	sessMu.Unlock()
	if old != nil {
		old.close()
	} else if _, going := showing.Load(t); !going {
		return nil // no such connection, now or lately
	}
	for i := 0; i < 150; i++ {
		time.Sleep(10 * time.Millisecond)
		if p := parked.Take(t); p != nil {
			return p
		}
	}
	return nil
}

// showing holds the token of every connection whose screen loop is still
// running: one that has ended may be a moment from putting its picture by.
var showing sync.Map

// parked holds the pictures of connections that dropped, for a minute or
// two, in case their clients come back (see internal/resume).
var parked = &resume.Lot{Freed: debug.FreeOSMemory}

func recordText() string {
	return recorder.Text("Deskbridge server ("+deviceName()+")", proto.Version)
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
	// A client's connection through the relay may be several acting as
	// one (see internal/bundle): an extra one is kept for its main one,
	// and the main one gathers those kept for it.
	var lanesFrom net.Conn = nc
	switch role {
	case proto.RoleLane:
		bundles.Park(tc)
		return
	case proto.RoleBundle:
		taken, err := bundles.Claim(tc)
		if err != nil {
			return
		}
		lanesFrom = taken
	}
	c := proto.NewConn(tc)
	if role == proto.RoleMaintenance {
		serveMaintenance(c, tc, remote)
		return
	}
	s := &session{c: c, nc: tc, remote: remote, audio: make(chan soundChunk, 64), keys: map[int]bool{}, buttons: map[int]bool{}}
	s.fps.Store(30)
	s.quality.Store(75)
	s.heard.Store(time.Now().UnixNano())
	s.again = func(nc net.Conn) { serve(nc, cfg, key) }
	s.began = time.Now()
	s.tag = fmt.Sprintf("c%d", sessionCount.Add(1))
	s.token = resume.NewToken()
	// A direct connection across the internet can carry lanes (see
	// proto's lanes.go): take up the ones the client opened, before
	// anything else is sent.
	if _, relayed := nc.(farConn); relayed {
		s.far = true
	}
	if direct.HasLanes(lanesFrom) {
		s.far = true
		ids := direct.TakeLanes(c, lanesFrom)
		if st, ok := nc.(interface{ Stats() *direct.Stats }); ok {
			s.road = st.Stats()
		}
		how := "a direct connection"
		if role == proto.RoleBundle {
			how = "a connection through the relay"
		} else if v, ok := nc.(interface{ ViaHop() bool }); ok && v.ViaHop() {
			how = "a connection by way of the relay's UDP hop"
		}
		s.note("%s, with %d lanes beside the main stream", how, len(ids))
	}

	sessMu.Lock()
	if len(sessions) >= maxClients {
		sessMu.Unlock()
		c.Send(proto.MsgNotice, true, notice(proto.NoticeGeneral, "This Steam Deck is already serving as many clients as it can."))
		return
	}
	s.born = time.Now()
	sessions[s] = true
	sessMu.Unlock()
	announceClients()
	log.Printf("%s: connected", remote)
	s.note("connected")
	s.watch(true, false)
	defer func() {
		s.close()
		s.releaseHeld()
		sound.want(s, false)
		pads.drop(s)
		s.watch(false, true)
		s.note("disconnected")
		go func() { // its pictures of the screen go back to the system now
			time.Sleep(2 * time.Second)
			debug.FreeOSMemory()
		}()
		sessMu.Lock()
		delete(sessions, s)
		sessMu.Unlock()
		announceClients()
		refreshFPS()
		log.Printf("%s: disconnected", remote)
	}()
	refreshFPS()

	c.Send(proto.MsgNotice, false, notice(proto.NoticeVersion, versionShown))
	c.Send(proto.MsgFeatures, false, []byte{proto.FeatSleep | proto.FeatRefresh | proto.FeatRecord | proto.FeatResume | proto.FeatLanes | proto.FeatHop | proto.FeatBundle | padFeature(),
		proto.Feat2Clients | gameSizeFeature()})
	c.Send(proto.MsgSession, false, s.token[:])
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
//
// A client that asks with MsgDirectHop can also come by way of the relay's
// UDP hop (see internal/hop), for when the two cannot reach each other:
// the door is then made known to the hop as well, and the client told
// where the hop is. Such a client may ask for the hop alone.
func (s *session) directFor(p []byte, viaHop bool) {
	if !s.direct.CompareAndSwap(false, true) {
		return
	}
	defer s.direct.Store(false)
	only := false
	if viaHop {
		if len(p) == 0 {
			s.c.Send(proto.MsgDirectOffer, true, nil)
			return
		}
		only, p = p[0]&1 != 0, p[1:]
	}
	client := direct.DecodeAddrs(p)
	if (len(client) == 0 && !only) || s.tries.Add(1) > 6 {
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
	hopped := false
	if viaHop {
		relayMu.Lock()
		key := relayNow.key
		relayMu.Unlock()
		look, done := context.WithTimeout(ctx, 3*time.Second)
		hp, ok := direct.HopAt(look, relay.UDP(), key)
		done()
		if ok {
			h.Via(hp)
			s.c.Send(proto.MsgHop, false, direct.EncodeAddrs([]netip.AddrPort{hp.Addr}))
			hopped = true
		}
	}
	if only && !hopped {
		h.Close()
		s.c.Send(proto.MsgDirectOffer, true, nil)
		return
	}
	if !only {
		h.Punch(ctx, client)
	}
	if s.c.Send(proto.MsgDirectOffer, true, h.Offer.Encode()) != nil {
		h.Close()
		return
	}
	conn, err := h.Accept(ctx)
	if err != nil {
		log.Printf("%s: the client did not get through directly (%v); staying on the relay", s.remote, err)
		return
	}
	if v, ok := conn.(interface{ ViaHop() bool }); ok && v.ViaHop() {
		log.Printf("%s: connected by way of the relay's UDP hop", s.remote)
	} else {
		log.Printf("%s: connected directly from %s", s.remote, conn.RemoteAddr())
	}
	cancel()
	s.again(conn) // until that connection ends
}

// serveMaintenance answers a client that only wants to know the version,
// to send an update, or to have another computer woken.
func serveMaintenance(c *proto.Conn, nc net.Conn, remote string) {
	c.Send(proto.MsgNotice, true, notice(proto.NoticeVersion, versionShown))
	up := &updateReceiver{c: c, who: remote}
	for {
		nc.SetReadDeadline(time.Now().Add(2 * time.Minute))
		t, p, err := c.Read()
		if err != nil {
			return
		}
		switch t {
		case proto.MsgPing:
			c.Send(proto.MsgPong, true)
		case proto.MsgWake:
			// A client that is not connected to this computer otherwise,
			// asking it to wake another on its network (the client asks
			// every saved server it can reach), and to say that it did.
			if macs := wake.Decode(p); macs != nil {
				networks, err := wake.Send(macs)
				if err != nil {
					networks = 0
					log.Printf("%s: a wake-up could not be sent: %v", remote, err)
				} else {
					log.Printf("%s: sent a wake-up for %s", remote, wake.Format(macs))
				}
				c.Send(proto.MsgWakeSent, true, []byte{byte(min(networks, 255))})
			}
		default:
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
			s.settled.Store(true)
		case proto.MsgResume:
			if a, ok := resume.DecodeAsk(p); ok {
				s.ask.Store(&a)
			}
		case proto.MsgBye:
			s.bye.Store(true)
		case proto.MsgKeepUp:
			if len(p) >= 1 {
				s.keepUp.Store(int32(p[0]))
				s.note("the client says the most frames a second it can show just now is %d (0: as many as it asked for)", p[0])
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
		case proto.MsgGameSize:
			if len(p) >= 1 {
				s.fullGames.Store(p[0] != 0)
				log.Printf("%s: wants games at full size: %v", s.remote, p[0] != 0)
			}
		case proto.MsgIAm:
			// Which client this is, for telling every client who is
			// connected (see announceClients).
			if len(p) >= 8 && len(p) <= 8+200 {
				sessMu.Lock()
				copy(s.instance[:], p[:8])
				s.clientName = proto.CleanName(p[8:])
				sessMu.Unlock()
				announceClients()
			}
		case proto.MsgRecordGet:
			go s.c.Send(proto.MsgRecord, true, []byte(strings.ToValidUTF8(recordText(), "?")))
		case proto.MsgMouseMove:
			if len(p) < 4 {
				continue
			}
			x, y := int(binary.LittleEndian.Uint16(p)), int(binary.LittleEndian.Uint16(p[2:]))
			s.focus.Pointer(x, y, time.Now())
			if in == nil {
				continue
			}
			s.heldMu.Lock()
			s.x, s.y = x, y
			dragging := len(s.buttons) > 0
			s.heldMu.Unlock()
			in.move(x, y)
			if dragging {
				acted() // the screen is following the pointer
			}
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
			if down {
				s.focus.Click(x, y, time.Now())
			}
			acted()
		case proto.MsgWheel:
			if len(p) < 3 || in == nil {
				continue
			}
			in.scroll(int(int16(binary.LittleEndian.Uint16(p))), p[2] != 0)
			acted()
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
			if down {
				s.focus.Key(time.Now())
			}
			acted()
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
		case proto.MsgPad:
			// A game controller held at the client (see gamepad.go).
			if hasPad() && len(p) >= padStateSize {
				pads.set(s, p)
			}
		case proto.MsgDirect:
			go s.directFor(p, false)
		case proto.MsgDirectHop:
			go s.directFor(p, true)
		case proto.MsgWake:
			// A PC on this network is asleep and the client cannot reach
			// it to wake it; this one can.
			if macs := wake.Decode(p); macs != nil {
				go func() {
					if _, err := wake.Send(macs); err != nil {
						log.Printf("%s: a wake-up could not be sent: %v", s.remote, err)
						s.c.Send(proto.MsgNotice, true, notice(proto.NoticeGeneral, "The "+deviceName()+" could not send the wake-up: "+err.Error()+"."))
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
	told := ""
	for !s.closed() {
		var chunk soundChunk
		select {
		case chunk = <-s.audio:
		case <-time.After(time.Second):
			continue
		}
		if chunk.data == nil {
			if s.c.Send(proto.MsgAudioFmt, true, binary.LittleEndian.AppendUint32(nil, 48000)) != nil {
				return
			}
			continue
		}
		if !s.audioOn.Load() {
			continue
		}
		t, how := byte(proto.MsgAudio), "as recorded"
		if chunk.aac {
			t, how = proto.MsgAudioAAC, "as AAC"
		}
		if how != told {
			told = how
			s.note("sound: being sent %s", how)
		}
		if s.c.Send(t, true, chunk.data) != nil {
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
		frames      uint32        // how many frames the client has been sent
		stamps      resume.Stamps // which of them last changed each tile (see internal/resume)
	)
	defer vid.dropEncoder()
	// If the connection drops, what the client was showing is kept a
	// while: a client that comes back is then sent only what it missed.
	showing.Store(s.token, true)
	defer func() {
		if prev != nil && !slept && !s.bye.Load() && s.can.Load()&proto.CanResume != 0 {
			vid.markForRedraw(prev, pw) // what video drew is not exact: it goes again
			parked.Park(&resume.Parked{Token: s.token, Pix: prev, W: pw, H: ph, Stamps: stamps, Frames: frames})
			s.note("its picture is kept for a while in case the client comes back")
		}
		showing.Delete(s.token)
	}()
	// A client says straight away how it wants things (and, if it is
	// coming back, that it is): give that a moment to arrive before the
	// first picture is made.
	for i := 0; i < 40 && !s.settled.Load() && !s.closed(); i++ {
		time.Sleep(10 * time.Millisecond)
	}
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
		// As many frames a second as the client asked for, unless it has
		// said it cannot show that many just now.
		rate := min(max(s.fps.Load(), 1), 60)
		if can := s.keepUp.Load(); can > 0 {
			rate = min(rate, max(can, 5))
		}
		interval := time.Second / time.Duration(rate)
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
						frames++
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
		// (Sooner for a moment after someone does something: see pace.Rest.)
		if d := pace.Rest(interval, time.Since(lastSent), time.Since(time.Unix(0, inputAt.Load()))); d > 0 {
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
			stamps = resume.Stamps{}
			stamps.Size(f.w, f.h, tile)
			// A client that has come back still has its picture. If what
			// it was showing was kept, carry on from that: mark what it
			// missed, and the comparison below sends that and whatever
			// has changed since, and nothing else.
			if ask := s.ask.Swap(nil); ask != nil {
				if p := takeParked(ask.Token); p.Fits(ask.Frame, 0, 0, f.w, f.h) {
					missed, all := p.Stamps.Spoil(p.Pix, ask.Frame)
					prev = p.Pix
					more = true // (so that nothing is moved about in a picture not yet put right)
					s.c.Send(proto.MsgResumed, true, []byte{1})
					s.note("resumed: the client has frame %d of %d; %d of %d tiles to send again", ask.Frame, p.Frames, missed, all)
				} else {
					s.c.Send(proto.MsgResumed, true, []byte{0})
					why := "its picture was no longer kept"
					if p != nil {
						why = fmt.Sprintf("what was kept does not fit: kept %dx%d up to frame %d; now %dx%d, and the client says it has frame %d", p.W, p.H, p.Frames, f.w, f.h, ask.Frame)
					}
					log.Printf("%s: came back, but %s; sending the whole picture", s.remote, why)
					s.note("the client came back, but %s: sending it all", why)
				}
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
		s.focus.Changed(all, turn) // (the small change after a key press is where the typing is)
		fetched, cleanAt = false, 0
		more = false
		wroteMoves, beforeMoves := time.Now(), s.c.Sent()
		for _, m := range moves {
			if s.c.Send(proto.MsgMove, false, m.Encode()) != nil {
				return
			}
		}
		signs.moves += len(moves)
		for _, m := range moves {
			stamps.Mark(m.To(), frames+1) // this frame changes where it moved things to
		}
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
		// The pieces go in order of nearness to where the client's person
		// is looking (the pointer, the typing), and what is near goes at
		// the quality asked for whatever the link: see internal/focus.
		budget := s.link.Budget()
		near := 0
		if budget > 0 {
			near = focus.Order(all, s.focus.Places(time.Now()))
		}
		rects := all
		if budget > 0 {
			n, guess := 0, 0.0
			for n < len(rects) && (n == 0 || guess < float64(budget)) {
				guess += float64(rects[n].W*rects[n].H) * perPixel
				n++
			}
			rects = rects[:n]
		}
		if prev == nil {
			// A whole picture is about to cross. On a connection that is
			// slow, or may be, a small soft one goes first (see proto's
			// preview.go).
			if s.can.Load()&proto.CanPreview != 0 && (budget > 0 || s.far) {
				scale := 4
				if budget > 0 && budget < 40<<10 {
					scale = 8
				}
				small := proto.EncodePreview(f.pix, f.w, f.h, scale, 60)
				if wrote.IsZero() {
					wrote = time.Now()
				}
				if s.c.Send(proto.MsgPreview, true, small) != nil {
					return
				}
				s.note("a preview first: %d KB at 1/%d size, ahead of the whole picture", len(small)>>10, scale)
			}
		}
		asked := int(min(max(s.quality.Load(), 1), 100))
		quality := s.link.Quality(asked)
		if s.can.Load()&proto.CanZstd != 0 {
			quality |= proto.WithZstd // text and flat areas the quicker, smaller way
			asked |= proto.WithZstd
		}
		// Encoded several at a time; what the client already holds is not
		// encoded at all.
		encoding := time.Now()
		var out []tilecache.Out
		if near = min(near, len(rects)); near > 0 && asked != quality {
			out = append(tilecache.Prepare(cache, f.pix, f.w, rects[:near], asked, sem),
				tilecache.Prepare(cache, f.pix, f.w, rects[near:], quality, sem)...)
			signs.sharp += near
		} else {
			out = tilecache.Prepare(cache, f.pix, f.w, rects, quality, sem)
		}
		if near > 0 && len(rects) < len(all) {
			signs.first++ // a frame in which what is being looked at went ahead of the rest
		}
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
		for _, r := range rects {
			stamps.Mark(r, frames+1)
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
		frames++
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
	first, sharp            int // frames in which what is looked at went first; areas sent at their best for being near it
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
		if v.first+v.sharp > 0 {
			text += fmt.Sprintf("; what is being looked at went first in %d frames, %d areas near it at full quality", v.first, v.sharp)
		}
		if s.road != nil {
			sent, lost, trip, window := s.road.Read()
			text += fmt.Sprintf("; direct path: %d packets sent, %d lost so far, round trip %d ms, %d KB allowed on the way", sent, lost, trip.Milliseconds(), window>>10)
		}
		s.note("%s", text)
		v.quiet = 0
	} else {
		v.quiet++
	}
	*v = vitals{at: now, sentAt: sent, whole: whole, part: part, quiet: v.quiet}
}

// announceClients tells every client that can take it who is connected
// (proto.MsgClients): each client by the name it gave, once however many
// connections it has, in the order they connected. (Here every client
// can work the keyboard and mouse, so none is marked as the one in
// control.)
func announceClients() {
	sessMu.Lock()
	list := make([]*session, 0, len(sessions))
	for o := range sessions {
		list = append(list, o)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].born.Before(list[j].born) })
	all := make([]proto.Party, len(list))
	for i, o := range list {
		address := o.remote
		if host, _, err := net.SplitHostPort(address); err == nil {
			address = host
		}
		all[i] = proto.Party{Instance: o.instance, Name: o.clientName, Address: address}
	}
	sessMu.Unlock()
	var none [8]byte
	for i, o := range list {
		if o.instance != none { // (a client that has said who it is can take being told)
			o.c.Send(proto.MsgClients, true, proto.EncodeClients(proto.ClientsFor(all, i)))
		}
	}
}
