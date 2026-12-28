package bundle

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http/httptest"
	"testing"
	"time"

	"deskbridge/internal/direct"
	"deskbridge/internal/proto"
	"deskbridge/internal/relay"
)

// A bundle made through a real relay, taken up by a server the way the
// real ones do it: a connection with three lanes beside the main stream,
// over which every kind of message gets across, both ways.
func TestBundleThroughRelay(t *testing.T) {
	const relayKey = "0123456789abcdef-test-key"
	web := httptest.NewServer(relay.NewServer(relayKey))
	defer web.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	password := proto.DeriveKey("correct horse")
	cfg, err := proto.NewServerTLS()
	if err != nil {
		t.Fatal(err)
	}
	var lot Lot
	type made struct {
		pc    *proto.Conn
		lanes []byte
	}
	sessions := make(chan made, 2)
	serve := func(nc net.Conn) {
		defer nc.Close()
		tc, role, err := proto.ServerHandshake(nc, cfg, password)
		if err != nil {
			return
		}
		var conn net.Conn = tc
		switch role {
		case proto.RoleLane:
			lot.Park(tc)
			return
		case proto.RoleBundle:
			taken, err := lot.Claim(tc)
			if err != nil {
				return
			}
			conn = taken
		}
		pc := proto.NewConn(tc)
		var ids []byte
		if direct.HasLanes(conn) {
			ids = direct.TakeLanes(pc, conn)
		}
		sessions <- made{pc, ids}
		<-ctx.Done()
	}
	id := relay.NewID()
	up := make(chan bool, 4)
	go relay.Listen(ctx, web.URL, relayKey, id, func(nc net.Conn) { serve(nc) }, func(connected bool, _ string) { up <- connected })
	if !<-up {
		t.Fatal("the server end did not reach the relay")
	}

	connect := func() (net.Conn, error) { return relay.Connect(ctx, web.URL, relayKey, id) }
	began := time.Now()
	b, err := Open(connect, password, []byte{proto.LaneSound, proto.LaneLight, proto.LaneBulk})
	if err != nil {
		t.Fatal("opening the bundle:", err)
	}
	defer b.Close()
	if !direct.HasLanes(b) {
		t.Fatal("a bundle should count as a connection that carries lanes")
	}
	opened, err := direct.OpenLanes(b)
	if err != nil {
		t.Fatal(err)
	}
	client := proto.NewConn(b.Conn)
	if err := direct.JoinLanes(client, opened, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	t.Logf("a bundle of four connections through the relay was ready in %v", time.Since(began).Round(time.Millisecond))
	var server made
	select {
	case server = <-sessions:
	case <-time.After(5 * time.Second):
		t.Fatal("the server never had the session")
	}
	if len(server.lanes) != 3 || len(client.Lanes()) != 3 {
		t.Fatalf("lanes: the server took up %v, the client has %v", server.lanes, client.Lanes())
	}
	if lot.Waiting() != 0 {
		t.Fatalf("%d lanes left waiting", lot.Waiting())
	}

	// One of each kind each way, the picture's large.
	picture := bytes.Repeat([]byte{7, 8, 9}, 200000)
	go func() {
		server.pc.Send(proto.MsgRect, true, picture)
		server.pc.Send(proto.MsgAudio, true, []byte("sound"))
		server.pc.Send(proto.MsgPong, true, []byte("pong"))
		server.pc.Send(proto.MsgCursor, true, []byte("cursor"))
	}()
	want := map[byte]string{proto.MsgRect: string(picture), proto.MsgAudio: "sound", proto.MsgPong: "pong", proto.MsgCursor: "cursor"}
	for len(want) > 0 {
		typ, p, err := readWithin(client, 5*time.Second)
		if err != nil {
			t.Fatalf("client reading (still wanting %d kinds): %v", len(want), err)
		}
		if want[typ] != string(p) {
			t.Fatalf("message of type %d arrived wrong", typ)
		}
		delete(want, typ)
	}
	go func() {
		client.Send(proto.MsgPing, true, []byte("ping"))
		client.Send(proto.MsgKey, true, []byte("key!"))
	}()
	back := map[byte]string{proto.MsgPing: "ping", proto.MsgKey: "key!"}
	for len(back) > 0 {
		typ, p, err := readWithin(server.pc, 5*time.Second)
		if err != nil || back[typ] != string(p) {
			t.Fatalf("server reading type %d: %q, %v", typ, p, err)
		}
		delete(back, typ)
	}

	// Closing the client's end ends it at the server's.
	client.Close()
	if _, _, err := readWithin(server.pc, 5*time.Second); err == nil {
		t.Fatal("the server did not see the bundle close")
	}
}

func readWithin(c *proto.Conn, d time.Duration) (byte, []byte, error) {
	type got struct {
		t   byte
		p   []byte
		err error
	}
	ch := make(chan got, 1)
	go func() { t, p, err := c.Read(); ch <- got{t, p, err} }()
	select {
	case g := <-ch:
		return g.t, g.p, g.err
	case <-time.After(d):
		return 0, nil, context.DeadlineExceeded
	}
}

// A lane nobody comes for is not kept, and neither is one that does not
// say what it is; and a main connection with no lanes waiting is still a
// connection.
func TestUnclaimed(t *testing.T) {
	var lot Lot
	a, b := net.Pipe()
	done := make(chan struct{})
	go func() { lot.Park(b); close(done) }()
	// Says nothing: given up on after the short wait... which is ten
	// seconds, so close it from this end instead.
	a.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a lane whose connection closed was kept")
	}
	// A lane number that is not a lane.
	a, b = net.Pipe()
	done = make(chan struct{})
	go func() { lot.Park(b); close(done) }()
	a.Write(append(make([]byte, 16), 9))
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a lane with a number that is none was kept")
	}
	if lot.Waiting() != 0 {
		t.Fatal("something left waiting")
	}
	// A main connection alone.
	a, b = net.Pipe()
	go a.Write(make([]byte, 16))
	taken, err := lot.Claim(b)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := taken.AcceptLane(context.Background()); err == nil {
		t.Fatal("a lane from nowhere")
	}
}

// slowly passes TCP connections on to a relay, letting what comes back
// from it through at only so many bytes a second for each connection: a
// slow link between the client and the relay.
func slowly(t *testing.T, to string, perSecond int) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				up, err := net.Dial("tcp", to)
				if err != nil {
					return
				}
				defer up.Close()
				go io.Copy(up, c)
				buf := make([]byte, perSecond/50)
				for {
					n, err := up.Read(buf)
					if n > 0 {
						if _, werr := c.Write(buf[:n]); werr != nil {
							return
						}
						time.Sleep(time.Duration(n) * time.Second / time.Duration(perSecond))
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}()
	return "http://" + ln.Addr().String()
}

// What lanes through the relay are for. On a slow link, a screenful of
// picture is followed by something small and urgent. On the one
// connection the small thing arrives when the picture has; with a bundle
// it arrives at once.
func TestSmallThingsDoNotWaitThroughRelay(t *testing.T) {
	const relayKey = "0123456789abcdef-test-key"
	web := httptest.NewServer(relay.NewServer(relayKey))
	defer web.Close()
	slow := slowly(t, web.Listener.Addr().String(), 400<<10) // 400 KB a second to the client
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	password := proto.DeriveKey("correct horse")
	cfg, err := proto.NewServerTLS()
	if err != nil {
		t.Fatal(err)
	}
	var lot Lot
	sessions := make(chan *proto.Conn, 2)
	serve := func(nc net.Conn) {
		defer nc.Close()
		tc, role, err := proto.ServerHandshake(nc, cfg, password)
		if err != nil {
			return
		}
		var conn net.Conn = tc
		switch role {
		case proto.RoleLane:
			lot.Park(tc)
			return
		case proto.RoleBundle:
			taken, err := lot.Claim(tc)
			if err != nil {
				return
			}
			conn = taken
		}
		pc := proto.NewConn(tc)
		if direct.HasLanes(conn) {
			direct.TakeLanes(pc, conn)
		}
		sessions <- pc
		<-ctx.Done()
	}
	id := relay.NewID()
	up := make(chan bool, 4)
	go relay.Listen(ctx, web.URL, relayKey, id, func(nc net.Conn) { serve(nc) }, func(connected bool, _ string) { up <- connected })
	if !<-up {
		t.Fatal("the server end did not reach the relay")
	}
	connect := func() (net.Conn, error) { return relay.Connect(ctx, slow, relayKey, id) }

	// How long the small thing takes to arrive behind 1.2 MB of picture.
	picture := make([]byte, 1200<<10)
	for i := range picture {
		picture[i] = byte(i * 7)
	}
	wait := func(client, server *proto.Conn) time.Duration {
		began := time.Now()
		go func() {
			server.Send(proto.MsgRect, true, picture)
			server.Send(proto.MsgPong, true, []byte("now"))
		}()
		small := time.Duration(0)
		for gotPicture := false; small == 0 || !gotPicture; {
			typ, _, err := readWithin(client, 20*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			switch typ {
			case proto.MsgPong:
				small = time.Since(began)
			case proto.MsgRect:
				gotPicture = true
			}
		}
		return small
	}

	// The one connection, as it has been.
	nc, err := connect()
	if err != nil {
		t.Fatal(err)
	}
	tc, err := proto.ClientHandshake(nc, password)
	if err != nil {
		t.Fatal(err)
	}
	plain := proto.NewConn(tc)
	defer plain.Close()
	alone := wait(plain, <-sessions)

	// And a bundle.
	b, err := Open(connect, password, []byte{proto.LaneSound, proto.LaneLight, proto.LaneBulk})
	if err != nil {
		t.Fatal(err)
	}
	opened, err := direct.OpenLanes(b)
	if err != nil {
		t.Fatal(err)
	}
	client := proto.NewConn(b.Conn)
	defer client.Close()
	if err := direct.JoinLanes(client, opened, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	bundled := wait(client, <-sessions)

	t.Logf("behind 1.2 MB of picture on a 400 KB/s link, something small arrived after %v on the one connection, %v with lanes",
		alone.Round(10*time.Millisecond), bundled.Round(10*time.Millisecond))
	if alone < 2*time.Second {
		t.Errorf("on the one connection it arrived in %v: the link was not slow, and this shows nothing", alone)
	}
	if bundled > alone/4 {
		t.Errorf("with lanes it took %v, against %v without", bundled, alone)
	}
}
