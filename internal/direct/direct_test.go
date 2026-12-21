package direct

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"deskbridge/internal/proto"
)

// fakeSTUN answers binding requests on this machine, saying what address
// each came from, as a real STUN server does.
func fakeSTUN(t *testing.T, xor bool) string {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n < 20 || binary.BigEndian.Uint16(buf) != 0x0001 {
				continue
			}
			resp := make([]byte, 20, 48)
			binary.BigEndian.PutUint16(resp, 0x0101)
			copy(resp[4:], buf[4:20])
			// An attribute to be skipped first, of a length that needs padding.
			resp = append(resp, 0x80, 0x22, 0x00, 0x05, 't', 'e', 's', 't', '!', 0, 0, 0)
			ip := from.IP.To4()
			if xor {
				attr := []byte{0x00, 0x20, 0x00, 0x08, 0x00, 0x01, 0, 0, 0, 0, 0, 0}
				binary.BigEndian.PutUint16(attr[6:], uint16(from.Port)^uint16(stunCookie>>16))
				binary.BigEndian.PutUint32(attr[8:], binary.BigEndian.Uint32(ip)^stunCookie)
				resp = append(resp, attr...)
			} else {
				attr := []byte{0x00, 0x01, 0x00, 0x08, 0x00, 0x01, 0, 0, ip[0], ip[1], ip[2], ip[3]}
				binary.BigEndian.PutUint16(attr[6:], uint16(from.Port))
				resp = append(resp, attr...)
			}
			binary.BigEndian.PutUint16(resp[2:], uint16(len(resp)-20))
			conn.WriteToUDP(resp, from)
		}
	}()
	return conn.LocalAddr().String()
}

func TestSTUN(t *testing.T) {
	for _, xor := range []bool{true, false} {
		server := fakeSTUN(t, xor)
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		// A server that never answers comes first: the next must be tried.
		dead, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		got, err := Public(context.Background(), conn, []string{dead.LocalAddr().String(), server})
		dead.Close()
		if err != nil {
			t.Fatal(err)
		}
		if want := conn.LocalAddr().(*net.UDPAddr).AddrPort(); got != want {
			t.Fatalf("xor=%v: got %v, want %v", xor, got, want)
		}
		conn.Close()
	}
	// Rubbish must not be taken for an answer, nor crash.
	id := []byte("123456789012")
	for _, b := range [][]byte{nil, {1, 1}, bytes.Repeat([]byte{0xFF}, 64), append([]byte{1, 1, 0, 40, 0x21, 0x12, 0xA4, 0x42}, append(id, 0, 0x20, 0, 200, 0, 1)...)} {
		if _, ok := parseBinding(b, id); ok {
			t.Fatalf("accepted % x", b)
		}
	}
}

func TestAddrsAndOffer(t *testing.T) {
	in := []netip.AddrPort{netip.MustParseAddrPort("203.0.113.9:40000"), netip.MustParseAddrPort("192.168.1.20:51000")}
	if out := DecodeAddrs(EncodeAddrs(in)); len(out) != 2 || out[0] != in[0] || out[1] != in[1] {
		t.Fatal(out)
	}
	bad := EncodeAddrs([]netip.AddrPort{netip.MustParseAddrPort("0.0.0.0:5"), netip.MustParseAddrPort("224.0.0.1:5"), netip.MustParseAddrPort("255.255.255.255:9")})
	if out := DecodeAddrs(bad); len(out) != 0 {
		t.Fatal("unusable addresses accepted:", out)
	}
	if DecodeAddrs([]byte{1, 2, 3}) != nil || DecodeAddrs(make([]byte, 6*(MaxAddrs+1))) != nil {
		t.Fatal("a malformed list was accepted")
	}
	o := Offer{Addrs: in}
	rand.Read(o.Cert[:])
	rand.Read(o.Token[:])
	got, err := DecodeOffer(o.Encode())
	if err != nil || got.Cert != o.Cert || got.Token != o.Token || len(got.Addrs) != 2 || got.Addrs[1] != in[1] {
		t.Fatal(err, got)
	}
	for _, b := range [][]byte{nil, {1}, o.Encode()[:65], append([]byte{2}, o.Encode()[1:]...)} {
		if _, err := DecodeOffer(b); err == nil {
			t.Fatal("a bad offer was accepted")
		}
	}
}

// pair makes a Host and a client socket on this machine, with the offer
// pointing at the Host's socket here.
func pair(t *testing.T) (*Host, *Socket, Offer) {
	old := Servers
	Servers = []string{fakeSTUN(t, true)}
	t.Cleanup(func() { Servers = old })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h, err := NewHost(ctx)
	if err != nil {
		t.Skip("no network to make a host on:", err)
	}
	t.Cleanup(h.Close)
	sock, err := Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	offer, err := DecodeOffer(h.Offer.Encode())
	if err != nil {
		t.Fatal(err)
	}
	port := uint16(h.sock.Conn.LocalAddr().(*net.UDPAddr).Port)
	// A dead address first, as when the address seen from the internet
	// does not work from inside the same network; then the one that works.
	offer.Addrs = []netip.AddrPort{netip.MustParseAddrPort("127.0.0.1:9"), netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), port)}
	clientPort := uint16(sock.Conn.LocalAddr().(*net.UDPAddr).Port)
	h.Punch(ctx, []netip.AddrPort{netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), clientPort)})
	return h, sock, offer
}

// The whole of it on one machine: the offer, the punching packets (which
// must not upset the QUIC connection being made on the same socket), the
// connection, and a good deal of data each way.
func TestConnect(t *testing.T) {
	h, sock, offer := pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	type accepted struct {
		c   net.Conn
		err error
	}
	got := make(chan accepted, 1)
	go func() { c, err := h.Accept(ctx); got <- accepted{c, err} }()
	client, err := Dial(ctx, sock, offer)
	if err != nil {
		t.Fatal("dial:", err)
	}
	defer client.Close()
	a := <-got
	if a.err != nil {
		t.Fatal("accept:", a.err)
	}
	server := a.c
	defer server.Close()

	// Server to client: 12 MB, as video would go. Client to server: small
	// messages meanwhile, as keys and acknowledgements would.
	big := make([]byte, 12<<20)
	rand.Read(big)
	go func() { server.Write(big) }()
	go func() {
		for i := 0; i < 200; i++ {
			client.Write([]byte{byte(i)})
		}
	}()
	in := make([]byte, len(big))
	client.SetReadDeadline(time.Now().Add(15 * time.Second))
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
	// Closing one end is seen at the other.
	client.Close()
	server.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := server.Read(make([]byte, 1)); err == nil {
		t.Fatal("the server did not see the client close")
	}
}

// Someone who does not have the token is not let in, and does not use up
// the Host: the real client still gets in afterwards.
func TestWrongToken(t *testing.T) {
	h, sock, offer := pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	got := make(chan net.Conn, 1)
	go func() { c, _ := h.Accept(ctx); got <- c }()

	stranger, err := Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	bad := offer
	bad.Token[0] ^= 1
	if c, err := Dial(ctx, stranger, bad); err == nil {
		// QUIC connects; it is the token that is refused, which shows as
		// the connection being closed on it.
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := c.Read(make([]byte, 1)); err == nil {
			t.Fatal("a wrong token was let in")
		}
		c.Close()
	}
	client, err := Dial(ctx, sock, offer)
	if err != nil {
		t.Fatal("the real client could not connect after a stranger tried:", err)
	}
	defer client.Close()
	select {
	case c := <-got:
		if c == nil {
			t.Fatal("accept failed")
		}
		c.Close()
	case <-time.After(10 * time.Second):
		t.Fatal("the real client was not accepted")
	}
}

// A client will not connect to something that is not the server that made
// the offer.
func TestWrongCertificate(t *testing.T) {
	_, sock, offer := pair(t)
	offer.Cert[5] ^= 0x40
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if c, err := Dial(ctx, sock, offer); err == nil {
		c.Close()
		t.Fatal("connected to a server with the wrong certificate")
	}
}

// If the client never comes, Accept gives up when its time is up and the
// Host is closed.
func TestNobodyComes(t *testing.T) {
	h, _, _ := pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if c, err := h.Accept(ctx); err == nil {
		c.Close()
		t.Fatal("accepted nobody")
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("giving up took %v", took)
	}
}

// The ordinary Deskbridge handshake (TLS and the password proof) must run
// over a direct connection exactly as over any other.
func TestDeskbridgeHandshake(t *testing.T) {
	h, sock, offer := pair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg, err := proto.NewServerTLS()
	if err != nil {
		t.Fatal(err)
	}
	key := proto.DeriveKey("correct horse")
	result := make(chan error, 1)
	go func() {
		c, err := h.Accept(ctx)
		if err != nil {
			result <- err
			return
		}
		tc, _, err := proto.ServerHandshake(c, cfg, key)
		if err != nil {
			result <- err
			return
		}
		pc := proto.NewConn(tc)
		result <- pc.Send(proto.MsgNotice, true, []byte("hello over the direct path"))
	}()
	conn, err := Dial(ctx, sock, offer)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	tc, err := proto.ClientHandshake(conn, key)
	if err != nil {
		t.Fatal("handshake:", err)
	}
	kind, payload, err := proto.NewConn(tc).Read()
	if err != nil || kind != proto.MsgNotice || string(payload) != "hello over the direct path" {
		t.Fatal(err, kind, string(payload))
	}
	if err := <-result; err != nil {
		t.Fatal("server:", err)
	}
}
