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
	"time"

	"deskbridge/internal/direct"
	"deskbridge/internal/proto"
)

func directFor(s *session, p []byte) {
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
	client := direct.DecodeAddrs(p)
	if len(client) == 0 || s.directTries.Add(1) > 4 {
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
	h.Punch(ctx, client)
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
	log.Printf("%s: connected directly from %s", s.remote, conn.RemoteAddr())
	cancel()
	s.again(conn) // until that connection ends
}
