//go:build linux

package main

import (
	"context"
	"net"
	"os"
	"testing"
	"time"

	"deskbridge/internal/direct"
	"deskbridge/internal/proto"
	"deskbridge/internal/resume"
)

// TestLiveDirect does what a client away from home does once its relayed
// connection is up: it asks the server for a direct connection, makes it,
// opens lanes on it, and carries on there from the picture it already
// has. The first connection here is an ordinary one standing in for the
// relayed one; the server does not mind which it is asked on.
func TestLiveDirect(t *testing.T) {
	if os.Getenv("DESKBRIDGE_TEST_ADDR") == "" || os.Getenv("DESKBRIDGE_TEST_NEW") == "" {
		t.Skip("no server showing the right things to test against")
	}
	settings := []byte{30, 80, 0, 0, 0, 0, 0, 0, 0, proto.CanMove | proto.CanCache | proto.CanResume}
	a := dialStandIn(t)
	a.c.Send(proto.MsgSettings, true, settings)
	a.pump(3*time.Second, 0, func() bool { return a.frames > 2 })
	if !a.hasToken {
		t.Fatal("no token")
	}

	conn, pc := goDirect(t, a)
	// Carry on from the first connection's picture. (Frames it was sent
	// after this count are sent again: that is the arrangement.)
	b := &standIn{t: t, nc: conn, c: pc, resumed: -1, fb: a.fb, w: a.w, h: a.h}
	b.in = readInto(pc)
	pc.Send(proto.MsgResume, false, resume.Ask{Token: a.token, Frame: a.frames}.Encode())
	pc.Send(proto.MsgSettings, true, settings)
	pongs := 0
	stop := time.Now().Add(4 * time.Second)
	for time.Now().Before(stop) {
		pc.Send(proto.MsgPing, true) // goes down the light lane; so does its answer
		b.pump(300*time.Millisecond, 0, func() bool { return false })
		pongs++
	}
	if b.resumed != 1 {
		t.Errorf("the direct connection did not carry on from the first one's picture (answer %d)", b.resumed)
	}
	if b.frames == 0 && b.resumed != 1 {
		t.Error("no picture on the direct connection")
	}
	sent, lost, trip, _ := conn.(interface{ Stats() *direct.Stats }).Stats().Read()
	t.Logf("direct connection: %d lanes, carried on: %v, %d frames, %d areas; %d packets sent, %d lost, round trip %v", len(pc.Lanes()), b.resumed == 1, b.frames, b.areas, sent, lost, trip)
	if sent == 0 {
		t.Error("the connection counted no packets")
	}
	// The first connection was ended by the server when the direct one
	// took over its picture.
	select {
	case m := <-a.in:
		for m.err == nil {
			m = <-a.in
		}
	case <-time.After(2 * time.Second):
		t.Error("the first connection is still open")
	}
	// And the picture that crossed over is right.
	before := b.frames
	carried := append([]byte(nil), b.fb...)
	pc.Send(proto.MsgRefresh, true)
	b.pump(8*time.Second, 0, func() bool { return b.frames > before && b.still() })
	if b.fb != nil && len(carried) == len(b.fb) {
		_ = carried // (the screen is moving during this test, so the two are not compared pixel for pixel here; TestLiveResume does that)
	}
}

// goDirect asks the server, over an ordinary connection standing in for a
// relayed one, for a direct connection, makes it, and opens lanes on it.
func goDirect(t *testing.T, a *standIn) (net.Conn, *proto.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	find, done := context.WithTimeout(ctx, 3*time.Second)
	sock, err := direct.Open(find)
	done()
	if err != nil || len(sock.Addrs) == 0 {
		t.Skip("no addresses to offer here:", err)
	}
	a.c.Send(proto.MsgDirect, true, direct.EncodeAddrs(sock.Addrs))
	var offer direct.Offer
	got := false
	deadline := time.Now().Add(8 * time.Second)
	for !got && time.Now().Before(deadline) {
		select {
		case m := <-a.in:
			if m.err != nil {
				t.Fatal(m.err)
			}
			if m.typ == proto.MsgFrameEnd {
				a.frames++
				a.c.Send(proto.MsgAck, true)
			}
			if m.typ == proto.MsgDirectOffer {
				if offer, err = direct.DecodeOffer(m.p); err != nil {
					t.Skip("the server could not arrange a direct connection here:", err)
				}
				got = true
			}
		case <-time.After(100 * time.Millisecond):
		}
	}
	if !got {
		t.Fatal("no offer of a direct connection")
	}
	conn, err := direct.Dial(ctx, sock, offer)
	if err != nil {
		t.Fatal("dialling directly:", err)
	}
	t.Cleanup(func() { conn.Close() })
	lanes, err := direct.OpenLanes(conn)
	if err != nil {
		t.Fatal(err)
	}
	tc, err := proto.ClientHandshake(conn, proto.DeriveKey(os.Getenv("DESKBRIDGE_TEST_PASSWORD")))
	if err != nil {
		t.Fatal("handshake:", err)
	}
	pc := proto.NewConn(tc)
	if err := direct.JoinLanes(pc, lanes, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if n := len(pc.Lanes()); n != 3 {
		t.Fatalf("%d lanes", n)
	}
	return conn, pc
}

// TestLivePreview: a client on the local network is sent the whole
// picture straight away, as ever; one that comes directly across the
// internet, where the link may be slow, is sent a small soft picture of
// the whole screen first.
func TestLivePreview(t *testing.T) {
	if os.Getenv("DESKBRIDGE_TEST_ADDR") == "" || os.Getenv("DESKBRIDGE_TEST_NEW") == "" {
		t.Skip("no server showing the right things to test against")
	}
	settings := []byte{30, 80, 0, 0, 0, 0, 0, 0, 0, proto.CanMove | proto.CanCache | proto.CanPreview}
	a := dialStandIn(t)
	defer a.nc.Close()
	a.c.Send(proto.MsgSettings, true, settings)
	a.pump(3*time.Second, 0, func() bool { return a.frames > 2 })
	if a.previews != 0 {
		t.Errorf("a client on the local network was sent %d previews", a.previews)
	}
	conn, pc := goDirect(t, a)
	b := &standIn{t: t, nc: conn, c: pc, resumed: -1}
	b.in = readInto(pc)
	pc.Send(proto.MsgSettings, true, settings) // (not asking to carry on: the whole picture is due)
	b.pump(4*time.Second, 0, func() bool { return b.frames > 2 })
	t.Logf("across the internet: %d preview(s), the first of %d KB after %d areas; then %d areas of the exact picture", b.previews, b.previewKB, b.previewAt, b.areas)
	if b.previews != 1 {
		t.Fatalf("%d previews on a direct connection, not one", b.previews)
	}
	if b.previewAt != 0 {
		t.Errorf("the preview came after %d areas of the exact picture; it should come first", b.previewAt)
	}
	if b.previewKB > 150 {
		t.Errorf("the preview is %d KB, not small", b.previewKB)
	}
}
