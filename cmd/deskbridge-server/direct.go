//go:build windows

package main

// A direct connection for a client that came through the relay (see
// internal/direct). The client asks, giving its addresses; this PC opens
// a door for it, says where, and waits a short while for it to come
// through. What comes through is served as any connection is, password
// check and all; the client then lets its relayed connection go.

import (
	"context"
	"log"
	"net/netip"
	"time"

	"deskbridge/internal/direct"
	"deskbridge/internal/proto"
	"deskbridge/internal/relay"
)

// A client that asks with MsgDirectHop can also come by way of the relay's
// UDP hop (see internal/hop), for when the two cannot reach each other:
// the door is then made known to the hop as well, and the client told
// where the hop is. Such a client may ask for the hop alone.
func directFor(s *session, p []byte, viaHop bool) {
	// One at a time, and only a few for one connection: each opens a
	// socket and asks a STUN server.
	if !s.directBusy.CompareAndSwap(false, true) {
		return
	}
	defer s.directBusy.Store(false)
	refuse := func(why string, err error) {
		log.Printf("%s: no direct connection: %s: %v", s.remote, why, err)
		s.c.Send(proto.MsgDirectOffer, true, nil)
	}
	only := false
	if viaHop {
		if len(p) == 0 {
			s.c.Send(proto.MsgDirectOffer, true, nil)
			return
		}
		only, p = p[0]&1 != 0, p[1:]
	}
	client := direct.DecodeAddrs(p)
	if (len(client) == 0 && !only) || s.directTries.Add(1) > 6 {
		s.c.Send(proto.MsgDirectOffer, true, nil)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	find, done := context.WithTimeout(ctx, 4*time.Second)
	h, err := direct.NewHost(find)
	done()
	if err != nil {
		refuse("could not open a socket", err)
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
	// Stop waiting if the client goes away meanwhile.
	go func() {
		select {
		case <-s.done:
			cancel()
		case <-ctx.Done():
		}
	}()
	conn, err := h.Accept(ctx)
	if err != nil {
		// Usual when a router on the way does not allow it: the relay
		// goes on being used.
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
