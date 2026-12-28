package hop

import (
	"bytes"
	"context"
	"net"
	"strings"
	"testing"
	"time"
)

const key = "0123456789abcdef-test-key"

func socket(t *testing.T) *net.UDPConn {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// hears reports what arrives at a socket within a short while, if anything.
func hears(c *net.UDPConn, wait time.Duration) []byte {
	buf := make([]byte, 2048)
	c.SetReadDeadline(time.Now().Add(wait))
	n, _, err := c.ReadFrom(buf)
	if err != nil {
		return nil
	}
	return buf[:n]
}

func TestHop(t *testing.T) {
	hc := socket(t)
	h := New(hc, key)
	go h.Serve()
	at := hc.LocalAddr()
	client, server, stranger := socket(t), socket(t), socket(t)
	id := Session{1, 2, 3}
	quic := []byte{0x40, 'p', 'a', 'c', 'k', 'e', 't'} // (a connection's packets never begin with a nought)

	// Before any hello, nothing is passed and nothing is answered.
	client.WriteTo(quic, at)
	if got := hears(server, 100*time.Millisecond); got != nil {
		t.Fatal("passed a packet for nobody")
	}
	// One end alone: still nothing, and no answer to the hello.
	client.WriteTo(Hello([]byte(key), id, Client, time.Now()), at)
	client.WriteTo(quic, at)
	if hears(server, 100*time.Millisecond) != nil || hears(client, 50*time.Millisecond) != nil {
		t.Fatal("passed or answered with one end known")
	}
	// Both ends: each one's packets reach the other.
	server.WriteTo(Hello([]byte(key), id, Server, time.Now()), at)
	time.Sleep(50 * time.Millisecond)
	client.WriteTo(quic, at)
	if got := hears(server, time.Second); !bytes.Equal(got, quic) {
		t.Fatalf("server heard %q", got)
	}
	back := []byte{0xC0, 'b', 'a', 'c', 'k'}
	server.WriteTo(back, at)
	if got := hears(client, time.Second); !bytes.Equal(got, back) {
		t.Fatalf("client heard %q", got)
	}
	// A stranger's packets go nowhere, with or without a hello of its
	// own making.
	stranger.WriteTo(quic, at)
	stranger.WriteTo(Hello([]byte("some-other-key-entirely"), id, Client, time.Now()), at)
	stranger.WriteTo(quic, at)
	if hears(server, 150*time.Millisecond) != nil || hears(client, 50*time.Millisecond) != nil {
		t.Fatal("a stranger got a packet through")
	}
	// A hello caught earlier and played back from elsewhere does not
	// take the client's place.
	old := Hello([]byte(key), id, Client, time.Now().Add(-time.Second))
	client.WriteTo(Hello([]byte(key), id, Client, time.Now()), at)
	time.Sleep(30 * time.Millisecond)
	stranger.WriteTo(old, at)
	time.Sleep(30 * time.Millisecond)
	server.WriteTo(back, at)
	if got := hears(client, time.Second); !bytes.Equal(got, back) {
		t.Fatal("a played-back hello took the session")
	}
	if hears(stranger, 50*time.Millisecond) != nil {
		t.Fatal("the stranger was sent the session's packets")
	}
	// An end that moves (a new socket, as after its router changes its
	// door) says hello from there and carries on; the old place is cut off.
	moved := socket(t)
	moved.WriteTo(Hello([]byte(key), id, Client, time.Now()), at)
	time.Sleep(50 * time.Millisecond)
	server.WriteTo(back, at)
	if got := hears(moved, time.Second); !bytes.Equal(got, back) {
		t.Fatal("the end that moved was not followed")
	}
	client.WriteTo(quic, at)
	if hears(server, 150*time.Millisecond) != nil {
		t.Fatal("the place the end moved from can still send")
	}
	// A hello far from the hop's own time is not taken.
	other := Session{9}
	a, b := socket(t), socket(t)
	a.WriteTo(Hello([]byte(key), other, Client, time.Now().Add(-10*time.Minute)), at)
	b.WriteTo(Hello([]byte(key), other, Server, time.Now()), at)
	time.Sleep(50 * time.Millisecond)
	b.WriteTo(back, at)
	if hears(a, 150*time.Millisecond) != nil {
		t.Fatal("a stale hello was taken")
	}

	n := h.Counts()
	if n.Passed != 4 || n.Dropped < 4 {
		t.Errorf("counts %+v", n)
	}
	// Forgotten once nobody has spoken for a while.
	h.forget(time.Now().Add(idle + time.Second))
	if n := h.Counts(); n.Sessions != 0 {
		t.Errorf("%d sessions kept after going quiet", n.Sessions)
	}
	server.WriteTo(back, at)
	if hears(moved, 150*time.Millisecond) != nil {
		t.Fatal("a forgotten session still passes packets")
	}
}

func TestHelloShape(t *testing.T) {
	b := Hello([]byte(key), Session{7}, Server, time.Now())
	if !IsHello(b) || IsHello(b[1:]) || IsHello([]byte{0x40, 1, 2}) {
		t.Fatal("IsHello")
	}
	if _, end, _, ok := parse([]byte(key), b); !ok || end != Server {
		t.Fatal("parse")
	}
	b[30] ^= 1
	if _, _, _, ok := parse([]byte(key), b); ok {
		t.Fatal("an altered hello was accepted")
	}
}

// The relay can ask a hop its version and tell it to update; nobody
// without the key can do either, and the answer is shorter than the
// question.
func TestControl(t *testing.T) {
	hc := socket(t)
	h := New(hc, key)
	h.Version = "1.14.0-alpha.18"
	told := make(chan string, 4)
	h.OnUpdate = func(v string) { told <- v }
	go h.Serve()
	at := hc.LocalAddr().String()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if v, err := Ask(ctx, at, key); err != nil || v != "1.14.0-alpha.18" {
		t.Fatalf("asked its version: %q, %v", v, err)
	}
	short, done := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer done()
	if v, err := Ask(short, at, "some-other-key-entirely"); err == nil {
		t.Fatalf("answered someone without the key: %q", v)
	}
	if len(answer([]byte(key), strings.Repeat("v", 200), 1)) >= controlSize {
		t.Fatal("an answer as long as the question")
	}

	if err := Tell(at, key, "1.14.0-alpha.19"); err != nil {
		t.Fatal(err)
	}
	select {
	case v := <-told:
		if v != "1.14.0-alpha.19" {
			t.Fatalf("told to move to %q", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("not told")
	}
	select {
	case <-told:
		t.Fatal("acted twice on what was said three times")
	case <-time.After(300 * time.Millisecond):
	}
	Tell(at, "some-other-key-entirely", "9.9.9")
	select {
	case v := <-told:
		t.Fatalf("someone without the key told it to move to %q", v)
	case <-time.After(300 * time.Millisecond):
	}
}
