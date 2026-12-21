package direct

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"time"
)

// STUN (RFC 8489), as much of it as is needed: one question, "what address
// did this packet come from?", and its answer.

const stunCookie = 0x2112A442

// Public asks STUN servers, one after another, what address conn has as
// seen from the internet, and returns the first answer. Each server gets
// about a second, and all of them no longer than ctx allows.
func Public(ctx context.Context, conn *net.UDPConn, servers []string) (netip.AddrPort, error) {
	var last error = errors.New("no STUN server to ask")
	for _, server := range servers {
		if ctx.Err() != nil {
			return netip.AddrPort{}, ctx.Err()
		}
		addr, err := net.ResolveUDPAddr("udp4", server)
		if err != nil {
			last = err
			continue
		}
		got, err := ask(ctx, conn, addr)
		if err == nil {
			return got, nil
		}
		last = err
	}
	return netip.AddrPort{}, last
}

func ask(ctx context.Context, conn *net.UDPConn, server *net.UDPAddr) (netip.AddrPort, error) {
	// A binding request: type 0x0001, no attributes, a random ID.
	req := make([]byte, 20)
	binary.BigEndian.PutUint16(req[0:], 0x0001)
	binary.BigEndian.PutUint32(req[4:], stunCookie)
	if _, err := rand.Read(req[8:]); err != nil {
		return netip.AddrPort{}, err
	}
	deadline := time.Now().Add(1200 * time.Millisecond)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	buf := make([]byte, 1500)
	// Asked twice, in case the first packet is lost.
	for try := 0; try < 2; try++ {
		if _, err := conn.WriteToUDP(req, server); err != nil {
			return netip.AddrPort{}, err
		}
		conn.SetReadDeadline(time.Now().Add(time.Until(deadline) / time.Duration(2-try)))
		for {
			n, from, err := conn.ReadFromUDP(buf)
			if err != nil {
				break // out of time for this try
			}
			if !from.IP.Equal(server.IP) || from.Port != server.Port {
				continue
			}
			if got, ok := parseBinding(buf[:n], req[8:20]); ok {
				return got, nil
			}
		}
	}
	return netip.AddrPort{}, errors.New("the STUN server did not answer")
}

// parseBinding reads the address out of a binding response to the request
// with the given ID.
func parseBinding(b, id []byte) (netip.AddrPort, bool) {
	if len(b) < 20 || binary.BigEndian.Uint16(b) != 0x0101 || binary.BigEndian.Uint32(b[4:]) != stunCookie || string(b[8:20]) != string(id) {
		return netip.AddrPort{}, false
	}
	size := int(binary.BigEndian.Uint16(b[2:]))
	if size > len(b)-20 {
		return netip.AddrPort{}, false
	}
	attrs := b[20 : 20+size]
	var plain netip.AddrPort
	for len(attrs) >= 4 {
		kind, n := binary.BigEndian.Uint16(attrs), int(binary.BigEndian.Uint16(attrs[2:]))
		if n > len(attrs)-4 {
			break
		}
		v := attrs[4 : 4+n]
		switch {
		case kind == 0x0020 && n >= 8 && v[1] == 1: // XOR-MAPPED-ADDRESS, IPv4
			port := binary.BigEndian.Uint16(v[2:]) ^ uint16(stunCookie>>16)
			var ip [4]byte
			binary.BigEndian.PutUint32(ip[:], binary.BigEndian.Uint32(v[4:])^stunCookie)
			return netip.AddrPortFrom(netip.AddrFrom4(ip), port), port != 0
		case kind == 0x0001 && n >= 8 && v[1] == 1: // MAPPED-ADDRESS, from an older server
			plain = netip.AddrPortFrom(netip.AddrFrom4([4]byte(v[4:8])), binary.BigEndian.Uint16(v[2:]))
		}
		step := 4 + (n+3)&^3 // attributes are padded to four bytes
		if step > len(attrs) {
			break
		}
		attrs = attrs[step:]
	}
	return plain, plain.IsValid() && plain.Port() != 0
}
