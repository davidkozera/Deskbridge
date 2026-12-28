// Package hop is the relay's UDP hop: a place on the internet that passes
// UDP packets between a client and a server that cannot reach each other
// directly.
//
// The relay proper (internal/relay) carries a session as web traffic,
// which gets through anywhere but is the worst thing to carry live
// picture and sound in: everything arrives in order or not at all, so one
// lost packet holds up all that follows it. A direct connection
// (internal/direct) does much better, because it runs over UDP, where
// each kind of traffic can go its own way; but it needs the two routers
// to let each other's packets in, and some will not. The hop is for
// those: both ends send their UDP packets out to it, which any router
// allows, and it hands each one's packets to the other. The connection
// the two make through it is the very one they would make directly, so
// it is as private (the hop sees only what a router between them would:
// encrypted packets) and behaves as well, bar the longer way round.
//
// Who may use it. Each end announces itself with a short "hello" naming
// the session and which end it is, signed with the relay key (which
// every server and client of a relay holds). The hop notes where each
// hello came from; once it has both ends of a session, whatever arrives
// from the one address is sent on to the other. It never answers a
// hello, and it drops anything from an address it does not know, so it
// cannot be made to send anything to anyone who has not shown the key,
// nor more than it was sent. (The one thing it does answer is its relay
// asking, with the key, which version it is: see control.go.) A hello carries the time it was made and is
// taken only if newer than the last from that end, so one caught on its
// way cannot be played back later to take a session's place.
package hop

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultPort is the UDP port a hop listens on unless told another.
const DefaultPort = 47700

const (
	helloSize = 8 + 16 + 1 + 8 + 32

	// MaxSessions is how many sessions a hop passes packets for at once.
	MaxSessions = 300

	idle     = 45 * time.Second // a session neither end has spoken on for this long is forgotten
	fresh    = 2 * time.Minute  // a hello made longer ago than this (or further ahead) is not taken
	sweepGap = 10 * time.Second
)

// A hello's first eight bytes. The first is nothing a QUIC packet starts
// with, so a hello can never be taken for part of a connection, nor part
// of a connection for a hello.
var magic = [8]byte{0x00, 'D', 'B', 'h', 'o', 'p', '1', 0x00}

// Session names a session at the hop. The two ends agree on it between
// themselves (over the connection they already have).
type Session [16]byte

// Ends of a session.
const (
	Client = 0
	Server = 1
)

// Hello makes the packet an end sends the hop to say where it is. now is
// its clock; key the relay key.
func Hello(key []byte, session Session, end byte, now time.Time) []byte {
	b := make([]byte, 0, helloSize)
	b = append(b, magic[:]...)
	b = append(b, session[:]...)
	b = append(b, end)
	b = binary.BigEndian.AppendUint64(b, uint64(now.UnixMilli()))
	mac := hmac.New(sha256.New, key)
	mac.Write(b)
	return mac.Sum(b)
}

// parse checks a hello and takes it apart.
func parse(key, b []byte) (session Session, end byte, made int64, ok bool) {
	if len(b) != helloSize || [8]byte(b[:8]) != magic || b[24] > Server {
		return
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(b[:helloSize-32])
	if !hmac.Equal(mac.Sum(nil), b[helloSize-32:]) {
		return
	}
	copy(session[:], b[8:24])
	return session, b[24], int64(binary.BigEndian.Uint64(b[25:33])), true
}

// IsHello reports whether a packet is a hello, by its first bytes (it
// does not check the signature).
func IsHello(b []byte) bool { return len(b) == helloSize && [8]byte(b[:8]) == magic }

type session struct {
	ends  [2]netip.AddrPort
	made  [2]int64 // the time in the newest hello from each end
	heard time.Time
}

// Counts says what a hop has done, for its log.
type Counts struct {
	Sessions int   // being passed between now
	Passed   int64 // packets passed on
	Bytes    int64 // and their bytes
	Dropped  int64 // packets from nobody it knows, or with a bad hello
}

// Hop passes packets. Make one with New and call Serve.
type Hop struct {
	key  []byte
	conn net.PacketConn

	mu       sync.Mutex
	sessions map[Session]*session
	peers    map[netip.AddrPort]peer // who to send an address's packets on to

	passed, bytes, dropped atomic.Int64

	// Version is what the hop says when the relay asks which version it
	// is, and OnUpdate, if set, is called when the relay tells it to
	// update (with the version to move to, or nothing for the newest):
	// see control.go. Set both before Serve.
	Version  string
	OnUpdate func(version string)
	lastTold int64
}

type peer struct {
	to      netip.AddrPort
	session Session
}

// New makes a hop on a UDP socket, for those holding key.
func New(conn net.PacketConn, key string) *Hop {
	return &Hop{key: []byte(key), conn: conn, sessions: map[Session]*session{}, peers: map[netip.AddrPort]peer{}}
}

// Counts reports what the hop has done so far.
func (h *Hop) Counts() Counts {
	h.mu.Lock()
	n := len(h.sessions)
	h.mu.Unlock()
	return Counts{Sessions: n, Passed: h.passed.Load(), Bytes: h.bytes.Load(), Dropped: h.dropped.Load()}
}

func addrPort(a net.Addr) (netip.AddrPort, bool) {
	u, ok := a.(*net.UDPAddr)
	if !ok {
		return netip.AddrPort{}, false
	}
	ap := u.AddrPort()
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), ap.IsValid()
}

// Serve passes packets until the socket is closed.
func (h *Hop) Serve() error {
	go h.sweep()
	buf := make([]byte, 64<<10)
	for {
		n, from, err := h.conn.ReadFrom(buf)
		if err != nil {
			return err
		}
		src, ok := addrPort(from)
		if !ok || n == 0 {
			continue
		}
		pkt := buf[:n]
		if pkt[0] == magic[0] {
			// Not part of any connection: a hello, something from the
			// relay about the hop itself, or nothing of ours.
			if !h.hello(pkt, src) && !h.handleControl(pkt, from) {
				h.dropped.Add(1)
			}
			continue
		}
		h.mu.Lock()
		p, known := h.peers[src]
		if known {
			if s := h.sessions[p.session]; s != nil {
				s.heard = time.Now()
			}
		}
		h.mu.Unlock()
		if !known || !p.to.IsValid() {
			h.dropped.Add(1)
			continue
		}
		if _, err := h.conn.WriteTo(pkt, net.UDPAddrFromAddrPort(p.to)); err == nil {
			h.passed.Add(1)
			h.bytes.Add(int64(n))
		}
	}
}

// hello notes where an end of a session is.
func (h *Hop) hello(pkt []byte, src netip.AddrPort) bool {
	id, end, made, ok := parse(h.key, pkt)
	if !ok {
		return false
	}
	now := time.Now()
	if age := now.UnixMilli() - made; age > fresh.Milliseconds() || age < -fresh.Milliseconds() {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sessions[id]
	if s == nil {
		if len(h.sessions) >= MaxSessions {
			return false
		}
		s = &session{}
		h.sessions[id] = s
	}
	if made < s.made[end] {
		return false // older than one already taken: played back, or late
	}
	s.made[end], s.heard = made, now
	if old := s.ends[end]; old != src {
		// A new end, or one that has moved (its router gave it a new
		// door): what came from the old place is no longer passed on.
		if old.IsValid() {
			delete(h.peers, old)
		}
		s.ends[end] = src
	}
	// Each end's packets go to the other, once the other is known.
	for e := range s.ends {
		if s.ends[e].IsValid() {
			h.peers[s.ends[e]] = peer{to: s.ends[1-e], session: id}
		}
	}
	return true
}

// sweep forgets sessions nobody has spoken on for a while.
func (h *Hop) sweep() {
	for {
		time.Sleep(sweepGap)
		h.forget(time.Now())
	}
}

func (h *Hop) forget(now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, s := range h.sessions {
		if now.Sub(s.heard) > idle {
			for _, e := range s.ends {
				if e.IsValid() {
					delete(h.peers, e)
				}
			}
			delete(h.sessions, id)
		}
	}
}
