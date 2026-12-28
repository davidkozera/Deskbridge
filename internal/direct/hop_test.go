package direct

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"deskbridge/internal/hop"
)

const relayKey = "0123456789abcdef-test-key"

// aHop starts a hop on this machine.
func aHop(t *testing.T) (*hop.Hop, Hop) {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	h := hop.New(c, relayKey)
	go h.Serve()
	return h, Hop{Addr: c.LocalAddr().(*net.UDPAddr).AddrPort(), Key: []byte(relayKey)}
}

// through connects client to server by way of the hop, with the server's
// own addresses in the offer replaced by ones that do not answer (as when
// neither router lets the other in), or with only the hop tried.
func through(t *testing.T, only bool) (client, server net.Conn, counts func() hop.Counts) {
	t.Helper()
	hp, way := aHop(t)
	h, sock, offer := pair(t)
	h.Via(way)
	if !only {
		// An address nothing answers at: the way straight there is shut.
		dead, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { dead.Close() })
		offer.Addrs = []netip.AddrPort{dead.LocalAddr().(*net.UDPAddr).AddrPort()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	type accepted struct {
		c   net.Conn
		err error
	}
	got := make(chan accepted, 1)
	go func() { c, err := h.Accept(ctx); got <- accepted{c, err} }()
	began := time.Now()
	c, err := DialVia(ctx, sock, offer, &way, only)
	if err != nil {
		t.Fatal("dial by way of the hop:", err)
	}
	t.Cleanup(func() { c.Close() })
	a := <-got
	if a.err != nil {
		t.Fatal("accept:", a.err)
	}
	t.Cleanup(func() { a.c.Close() })
	t.Logf("connected by way of the hop in %v", time.Since(began).Round(time.Millisecond))
	if !c.(*Conn).ViaHop() || !a.c.(*Conn).ViaHop() {
		t.Fatalf("the ends say: client by the hop %v, server by the hop %v", c.(*Conn).ViaHop(), a.c.(*Conn).ViaHop())
	}
	return c, a.c, hp.Counts
}

// Everything a direct connection does, it does by way of the hop: a large
// transfer one way with small messages the other, unchanged and in order.
func TestThroughHop(t *testing.T) {
	for _, only := range []bool{false, true} {
		client, server, counts := through(t, only)
		big := make([]byte, 8<<20)
		rand.Read(big)
		go server.Write(big)
		go func() {
			for i := 0; i < 200; i++ {
				client.Write([]byte{byte(i)})
			}
		}()
		in := make([]byte, len(big))
		client.SetReadDeadline(time.Now().Add(20 * time.Second))
		if _, err := io.ReadFull(client, in); err != nil {
			t.Fatal("reading the large transfer:", err)
		}
		if !bytes.Equal(in, big) {
			t.Fatal("the large transfer arrived changed")
		}
		small := make([]byte, 200)
		server.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadFull(server, small); err != nil {
			t.Fatal(err)
		}
		for i, b := range small {
			if b != byte(i) {
				t.Fatal("small messages arrived out of order")
			}
		}
		n := counts()
		if n.Bytes < int64(len(big)) || n.Sessions != 1 {
			t.Fatalf("the hop's own count: %+v", n)
		}
		t.Logf("only the hop tried: %v; the hop passed %d packets, %d MB", only, n.Passed, n.Bytes>>20)
	}
}

// With the way straight there open, it is the one taken, and the hop is
// left alone.
func TestHopNotNeeded(t *testing.T) {
	hp, way := aHop(t)
	h, sock, offer := pair(t)
	h.Via(way)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	got := make(chan net.Conn, 1)
	go func() { c, _ := h.Accept(ctx); got <- c }()
	c, err := DialVia(ctx, sock, offer, &way, false)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s := <-got
	if s == nil {
		t.Fatal("accept failed")
	}
	defer s.Close()
	if c.(*Conn).ViaHop() || s.(*Conn).ViaHop() {
		t.Fatal("went by way of the hop with the straight way open")
	}
	c.Write(make([]byte, 100000))
	s.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(s, make([]byte, 100000)); err != nil {
		t.Fatal(err)
	}
	if n := hp.Counts(); n.Passed > 4 {
		t.Fatalf("the hop passed %d packets of a connection that did not need it", n.Passed)
	}
}

// Someone without the relay key cannot get a connection through the hop,
// even knowing everything in the offer.
func TestHopNeedsTheKey(t *testing.T) {
	_, way := aHop(t)
	h, sock, offer := pair(t)
	h.Via(way)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	go h.Accept(ctx)
	wrong := Hop{Addr: way.Addr, Key: []byte("some-other-key-entirely")}
	if c, err := DialVia(ctx, sock, offer, &wrong, true); err == nil {
		c.Close()
		t.Fatal("got through the hop without the relay key")
	}
}
