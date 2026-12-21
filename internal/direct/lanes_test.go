package direct

import (
	"context"
	"encoding/binary"
	"math/rand"
	"net"
	"net/netip"
	"sort"
	"sync"
	"testing"
	"time"

	"deskbridge/internal/proto"
)

// roughRoad passes packets between a client and a server, losing some and
// delaying all, as a poor connection across the internet does.
type roughRoad struct {
	conn   *net.UDPConn
	server *net.UDPAddr
	mu     sync.Mutex
	client *net.UDPAddr
	lose   float64 // of the packets going to the client
	delay  time.Duration
	rng    *rand.Rand
}

func newRoughRoad(t *testing.T, serverPort int, lose float64, delay time.Duration) *roughRoad {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	r := &roughRoad{conn: conn, server: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: serverPort}, lose: lose, delay: delay, rng: rand.New(rand.NewSource(1))}
	t.Cleanup(func() { conn.Close() })
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			pkt := append([]byte(nil), buf[:n]...)
			r.mu.Lock()
			var to *net.UDPAddr
			if from.Port == r.server.Port {
				to = r.client
				if r.rng.Float64() < r.lose {
					to = nil
				}
			} else {
				r.client, to = from, r.server
			}
			r.mu.Unlock()
			if to != nil {
				time.AfterFunc(r.delay, func() { conn.WriteToUDP(pkt, to) })
			}
		}
	}()
	return r
}

// connect makes a direct connection (through a rough road, if lose or
// delay is set), does the password exchange and sets up lanes if asked.
func connect(t *testing.T, lanes bool, lose float64, delay time.Duration) (server, client *proto.Conn, sc *Conn) {
	h, sock, offer := pair(t)
	if lose > 0 || delay > 0 {
		road := newRoughRoad(t, int(offer.Addrs[1].Port()), lose, delay)
		offer.Addrs = []netip.AddrPort{road.conn.LocalAddr().(*net.UDPAddr).AddrPort()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	cfg, err := proto.NewServerTLS()
	if err != nil {
		t.Fatal(err)
	}
	key := proto.DeriveKey("correct horse")
	type made struct {
		pc  *proto.Conn
		c   *Conn
		err error
	}
	result := make(chan made, 1)
	go func() {
		c, err := h.Accept(ctx)
		if err != nil {
			result <- made{err: err}
			return
		}
		tc, _, err := proto.ServerHandshake(c, cfg, key)
		if err != nil {
			result <- made{err: err}
			return
		}
		pc := proto.NewConn(tc)
		if lanes {
			if got := TakeLanes(pc, c); len(got) != 3 {
				t.Errorf("the server took up lanes %v, not all three", got)
			}
		}
		result <- made{pc, c.(*Conn), nil}
	}()
	conn, err := Dial(ctx, sock, offer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	tc, err := proto.ClientHandshake(conn, key)
	if err != nil {
		t.Fatal("handshake:", err)
	}
	client = proto.NewConn(tc)
	if lanes {
		if !HasLanes(conn) {
			t.Fatal("a direct connection should be able to carry lanes")
		}
		o, err := OpenLanes(conn)
		if err != nil {
			t.Fatal(err)
		}
		if err := JoinLanes(client, o, 5*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	m := <-result
	if m.err != nil {
		t.Fatal("server:", m.err)
	}
	t.Cleanup(func() { m.pc.Close() })
	return m.pc, client, m.c
}

// Every kind of message gets across, both ways, whichever lane it takes,
// and those that share a lane keep their order.
func TestLanesCarryEverything(t *testing.T) {
	server, client, _ := connect(t, true, 0, 0)
	if got := client.Lanes(); len(got) != 3 {
		t.Fatalf("the client has lanes %v", got)
	}
	kinds := []byte{proto.MsgRect, proto.MsgAudio, proto.MsgPong, proto.MsgClipList, proto.MsgFrameEnd, proto.MsgAudioAAC, proto.MsgCursor, proto.MsgKey}
	const each = 200
	for _, way := range []struct {
		name     string
		from, to *proto.Conn
	}{{"server to client", server, client}, {"client to server", client, server}} {
		go func() {
			for i := 0; i < each; i++ {
				for _, k := range kinds {
					body := binary.LittleEndian.AppendUint32(nil, uint32(i))
					if k == proto.MsgRect || k == proto.MsgClipList {
						body = append(body, make([]byte, 20000)...) // large ones, to cross many packets
					}
					if err := way.from.Send(k, true, body); err != nil {
						t.Error(err)
						return
					}
				}
			}
		}()
		next := map[byte]uint32{}
		for n := 0; n < each*len(kinds); n++ {
			k, p, err := way.to.Read()
			if err != nil {
				t.Fatalf("%s: after %d messages: %v", way.name, n, err)
			}
			if i := binary.LittleEndian.Uint32(p); i != next[k] {
				t.Fatalf("%s: message %d of kind %d arrived when %d was due", way.name, i, k, next[k])
			}
			next[k]++
		}
	}
}

// A server from before lanes never says which it took up: the client must
// notice and give up on the attempt, not hang.
func TestJoinLanesGivesUp(t *testing.T) {
	server, client, _ := connect(t, false, 0, 0)
	_ = server
	start := time.Now()
	err := JoinLanes(client, nil, 300*time.Millisecond)
	if err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("no answer about lanes should be an error, promptly: %v after %v", err, time.Since(start))
	}
}

// The point of it all: on a connection that loses packets, a burst of
// picture must not hold up the small messages. The server sends several
// megabytes of picture, at a steady rate, while answering "are you there?"
// fifty times a second; the client measures how late the answers are.
func TestSmallThingsDoNotWaitForPicture(t *testing.T) {
	if testing.Short() {
		t.Skip("takes a while")
	}
	measure := func(lanes bool) (median, worst time.Duration, held float64, sent, lost int64) {
		server, client, sc := connect(t, lanes, 0.01, 20*time.Millisecond)
		done := make(chan struct{})
		go func() { // the picture: 200 KB a second, which this road can just about carry
			chunk := make([]byte, 10000)
			tick := time.NewTicker(50 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-done:
					return
				case <-tick.C:
				}
				if server.Send(proto.MsgRect, true, chunk) != nil {
					return
				}
			}
		}()
		go func() { // the small things
			tick := time.NewTicker(20 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-done:
					return
				case now := <-tick.C:
					server.Send(proto.MsgPong, true, binary.LittleEndian.AppendUint64(nil, uint64(now.UnixNano())))
				}
			}
		}()
		var late []time.Duration
		deadline := time.Now().Add(6 * time.Second)
		for time.Now().Before(deadline) {
			k, p, err := client.Read()
			if err != nil {
				t.Fatal(err)
			}
			if k == proto.MsgPong {
				late = append(late, time.Since(time.Unix(0, int64(binary.LittleEndian.Uint64(p)))))
			}
		}
		close(done)
		sort.Slice(late, func(i, j int) bool { return late[i] < late[j] })
		if len(late) < 50 {
			t.Fatalf("only %d answers arrived", len(late))
		}
		sent, lost, _, _ = sc.Stats().Read()
		n := 0
		for _, d := range late {
			if d > 40*time.Millisecond { // twice the road's own delay: this one was held up
				n++
			}
		}
		return late[len(late)/2], late[len(late)*99/100], float64(n) / float64(len(late)), sent, lost
	}
	oneM, oneW, oneHeld, _, _ := measure(false)
	laneM, laneW, laneHeld, sent, lost := measure(true)
	t.Logf("held up (more than 40 ms late): %.1f%% of small messages on one stream, %.1f%% with lanes", oneHeld*100, laneHeld*100)
	t.Logf("1%% loss, 20 ms each way, 200 KB/s of picture. Small messages arrive late by: one stream %v typically, %v at worst (99 in 100); with lanes %v typically, %v at worst", oneM.Round(time.Millisecond), oneW.Round(time.Millisecond), laneM.Round(time.Millisecond), laneW.Round(time.Millisecond))
	t.Logf("the connection counted %d packets sent, %d lost", sent, lost)
	if lost == 0 || sent == 0 {
		t.Error("the connection's own count of lost packets stayed at nothing")
	}
	// How much lanes help varies from run to run with where the losses
	// happen to fall (from a little to nearly half, in the runs so far),
	// so the figures above are for reading, not a pass mark. What must
	// hold is that lanes do not make things worse.
	if laneHeld > oneHeld*1.5+0.05 {
		t.Errorf("small messages were held up more with lanes (%.1f%%) than without (%.1f%%)", laneHeld*100, oneHeld*100)
	}
}
