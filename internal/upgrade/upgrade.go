// Package upgrade finds a client that is connected through the relay a
// better connection to the same server, if there is one to be had.
//
// A connection made through the relay starts as one stream of web
// traffic: it works from anywhere, and it is the worst of the ways two
// PCs can be joined. Once it is up, the client uses it to arrange a
// better one, in this order of preference:
//
//  1. Straight between the two (internal/direct), where their routers
//     allow it. No relay in the way at all.
//  2. By way of the relay's UDP hop (internal/hop), where they do not
//     and the relay has one. The long way round, but the same kind of
//     connection as the first: each kind of traffic goes its own way,
//     and one lost packet does not hold everything else up.
//  3. Through the relay as before, but as several connections acting as
//     one (internal/bundle): sound and the small urgent things no longer
//     wait behind the picture.
//
// Whichever is made, the password is proved on it as on any connection,
// and the caller changes over to it and lets the first one go. If none
// can be made, the first carries on as it is.
//
// A connection the person has set to use the relay always skips the
// first: it goes by the hop or as a bundle, and never straight.
package upgrade

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"time"

	"deskbridge/internal/bundle"
	"deskbridge/internal/direct"
	"deskbridge/internal/proto"
	"deskbridge/internal/relay"
)

// Kind is which of the better connections was made.
type Kind int

const (
	Direct Kind = iota + 1 // straight between the two
	Hop                    // by way of the relay's UDP hop
	Bundle                 // through the relay, as several connections acting as one
)

func (k Kind) String() string {
	switch k {
	case Direct:
		return "direct"
	case Hop:
		return "by way of the relay's UDP hop"
	case Bundle:
		return "through the relay, with lanes"
	}
	return "none"
}

// Ask is what is needed to look for a better connection.
type Ask struct {
	// The connection through the relay that is up now: how to send on
	// it, where the server's offers arrive (the payloads of
	// proto.MsgDirectOffer), and what the server last said of the hop
	// (the payload of proto.MsgHop, or nil).
	Send  func(typ byte, payload []byte) error
	Offer <-chan []byte
	Hop   func() []byte
	// Features is what the server said it can do (proto.FeatHop and so on).
	Features byte

	Password []byte // the password's key (proto.DeriveKey)

	// The relay, and the server's place at it.
	RelayAddress, RelayKey, RelayID string

	// RelayOnly: never straight between the two.
	RelayOnly bool

	// Note, if set, is told what happened, for the record.
	Note func(format string, args ...any)
}

func (a *Ask) note(format string, args ...any) {
	if a.Note != nil {
		a.Note(format, args...)
	}
}

// Made is a better connection, password proved and lanes joined, ready to
// be used in place of the first.
type Made struct {
	Conn  *proto.Conn
	Kind  Kind
	Road  *direct.Stats // how its packets are doing, for the kinds that can say
	Lanes int
}

// Better looks for the best connection to be had, in the order above.
// It returns nil if none could be made (and says why through Note).
func Better(ctx context.Context, a Ask) *Made {
	canHop := a.Features&proto.FeatHop != 0 && a.RelayKey != ""
	if !a.RelayOnly || canHop {
		m, err := Straighter(ctx, a, canHop)
		if m != nil {
			return m
		}
		if err != nil {
			a.note("no connection straight there or by the relay's UDP hop: %v", err)
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	if a.Features&proto.FeatBundle != 0 && a.RelayID != "" && a.RelayAddress != "" {
		m, err := Bundled(ctx, a)
		if m != nil {
			return m
		}
		a.note("no lanes through the relay: %v", err)
	}
	return nil
}

// Straighter tries for a connection straight to the server and, with
// viaHop, by way of the relay's UDP hop as well (alone, if the Ask is
// RelayOnly).
func Straighter(ctx context.Context, a Ask, viaHop bool) (*Made, error) {
	only := a.RelayOnly
	if only && !viaHop {
		return nil, errors.New("set to use the relay always, and the server has no hop to offer")
	}
	// A socket and where it can be reached. (Asking the public servers
	// what its address is from outside is no use to a connection that
	// will only go by the hop, so that is not waited for.)
	find, done := context.WithTimeout(ctx, 4*time.Second)
	if only {
		done()
	}
	sock, err := direct.Open(find)
	done()
	if err != nil {
		return nil, err
	}
	if len(sock.Addrs) == 0 && !only {
		sock.Conn.Close()
		return nil, errors.New("this PC is not on a network")
	}
	// Anything left from an earlier asking is not this one's answer.
	select {
	case <-a.Offer:
	default:
	}
	if viaHop {
		flags := byte(0)
		addrs := direct.EncodeAddrs(sock.Addrs)
		if only {
			flags, addrs = 1, nil
		}
		err = a.Send(proto.MsgDirectHop, append([]byte{flags}, addrs...))
	} else {
		err = a.Send(proto.MsgDirect, direct.EncodeAddrs(sock.Addrs))
	}
	if err != nil {
		sock.Conn.Close()
		return nil, err
	}
	// A server older than this, or one that cannot, never answers or
	// answers with nothing.
	var offer direct.Offer
	select {
	case raw := <-a.Offer:
		if offer, err = direct.DecodeOffer(raw); err != nil {
			sock.Conn.Close()
			return nil, errors.New("the server could not arrange it")
		}
	case <-time.After(12 * time.Second):
		sock.Conn.Close()
		return nil, errors.New("the server did not answer")
	case <-ctx.Done():
		sock.Conn.Close()
		return nil, ctx.Err()
	}
	var hp *direct.Hop
	if viaHop && a.Hop != nil {
		// (The server says where the hop is just before its offer.)
		if at := direct.DecodeAddrs(a.Hop()); len(at) == 1 {
			hp = &direct.Hop{Addr: at[0], Key: []byte(a.RelayKey)}
		}
	}
	if only && hp == nil {
		sock.Conn.Close()
		return nil, errors.New("the relay has no UDP hop")
	}
	dial, done := context.WithTimeout(ctx, 10*time.Second)
	conn, err := direct.DialVia(dial, sock, offer, hp, only) // closes the socket itself if it fails
	done()
	if err != nil {
		return nil, err
	}
	// Lanes beside the main stream, for a server that takes them up:
	// opened now, joined once the password has been given.
	var lanes map[byte]io.ReadWriteCloser
	if a.Features&proto.FeatLanes != 0 {
		if lanes, err = direct.OpenLanes(conn); err != nil {
			conn.Close()
			return nil, fmt.Errorf("it would not open lanes: %w", err)
		}
	}
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	tc, err := proto.ClientHandshake(conn, a.Password)
	if err != nil {
		conn.Close()
		return nil, err
	}
	conn.SetDeadline(time.Time{})
	pc := proto.NewConn(tc)
	if lanes != nil {
		if err := direct.JoinLanes(pc, lanes, 5*time.Second); err != nil {
			pc.Close()
			conn.Close()
			return nil, err
		}
	}
	m := &Made{Conn: pc, Kind: Direct, Lanes: len(pc.Lanes())}
	if v, ok := conn.(interface{ ViaHop() bool }); ok && v.ViaHop() {
		m.Kind = Hop
	}
	if st, ok := conn.(interface{ Stats() *direct.Stats }); ok {
		m.Road = st.Stats()
	}
	a.note("a connection %v is ready, with %d lanes beside the main stream", m.Kind, m.Lanes)
	return m, nil
}

// SideLanes are the lanes a bundle is given.
var SideLanes = []byte{proto.LaneSound, proto.LaneLight, proto.LaneBulk}

// Bundled makes a connection through the relay that is several acting as
// one, so that it has lanes.
func Bundled(ctx context.Context, a Ask) (*Made, error) {
	connect := func() (net.Conn, error) {
		one, done := context.WithTimeout(ctx, 15*time.Second)
		defer done() // only bounds the attempt; an open connection outlives it
		return relay.Connect(one, a.RelayAddress, a.RelayKey, a.RelayID)
	}
	b, err := bundle.Open(connect, a.Password, SideLanes)
	if err != nil {
		return nil, err
	}
	opened, err := direct.OpenLanes(b)
	if err != nil {
		b.Close()
		return nil, err
	}
	pc := proto.NewConn(b.Conn)
	if err := direct.JoinLanes(pc, opened, 8*time.Second); err != nil {
		pc.Close()
		return nil, err
	}
	m := &Made{Conn: pc, Kind: Bundle, Lanes: len(pc.Lanes())}
	if m.Lanes == 0 {
		// The server took none up: no better than what there is.
		pc.Close()
		return nil, errors.New("the server took up none of the lanes")
	}
	a.note("a connection %v is ready: %d lanes beside the main stream", m.Kind, m.Lanes)
	return m, nil
}

// HopAddr reads the payload of proto.MsgHop, for showing.
func HopAddr(p []byte) (netip.AddrPort, bool) {
	if at := direct.DecodeAddrs(p); len(at) == 1 {
		return at[0], true
	}
	return netip.AddrPort{}, false
}
