//go:build linux

package main

import (
	"context"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"testing"
	"time"

	"deskbridge/internal/proto"
	"deskbridge/internal/relay"
	"deskbridge/internal/resume"
	"deskbridge/internal/upgrade"
)

// The tests here have a client reach a real server through a real relay
// (the relay program itself, with its UDP hop, started by the script that
// runs them) and then look for a better connection each of the ways there
// are (see internal/upgrade); and have the relay stopped and started
// again, as its host does when it updates it.

func relayEnv(t *testing.T) (address, key, id, password string) {
	address, key, id = os.Getenv("DESKBRIDGE_TEST_RELAY"), os.Getenv("DESKBRIDGE_TEST_RELAY_KEY"), os.Getenv("DESKBRIDGE_TEST_RELAY_ID")
	if address == "" || key == "" || id == "" {
		t.Skip("no relay to test through")
	}
	return address, key, id, os.Getenv("DESKBRIDGE_TEST_PASSWORD")
}

// throughRelay connects a stand-in client to the server through the relay.
func throughRelay(t *testing.T) *standIn {
	t.Helper()
	address, key, id, password := relayEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	nc, err := relay.Connect(ctx, address, key, id)
	if err != nil {
		t.Fatal("through the relay:", err)
	}
	tc, err := proto.ClientHandshake(nc, proto.DeriveKey(password))
	if err != nil {
		t.Fatal("handshake through the relay:", err)
	}
	s := &standIn{t: t, nc: nc, tc: tc, c: proto.NewConn(tc), resumed: -1}
	s.in = readInto(s.c)
	return s
}

// better has a relayed stand-in look for a better connection, keeping its
// relayed connection answered meanwhile as a client's would be.
func better(t *testing.T, a *standIn, features byte, relayOnly bool) (*upgrade.Made, []string) {
	t.Helper()
	address, key, id, password := relayEnv(t)
	offers := make(chan []byte, 1)
	var mu sync.Mutex
	var hop []byte
	var notes []string
	stop := make(chan struct{})
	pumped := make(chan struct{})
	go func() { // the relayed connection's messages, while the asking goes on
		defer close(pumped)
		for {
			select {
			case <-stop:
				return
			case m := <-a.in:
				if m.err != nil {
					return
				}
				switch m.typ {
				case proto.MsgFrameEnd:
					a.frames++
					a.c.Send(proto.MsgAck, true)
				case proto.MsgHop:
					mu.Lock()
					hop = append([]byte(nil), m.p...)
					mu.Unlock()
				case proto.MsgDirectOffer:
					select {
					case offers <- append([]byte(nil), m.p...):
					default:
					}
				}
			}
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	made := upgrade.Better(ctx, upgrade.Ask{
		Send:  func(typ byte, p []byte) error { return a.c.Send(typ, true, p) },
		Offer: offers,
		Hop: func() []byte {
			mu.Lock()
			defer mu.Unlock()
			return hop
		},
		Features: features, Password: proto.DeriveKey(password),
		RelayAddress: address, RelayKey: key, RelayID: id, RelayOnly: relayOnly,
		Note: func(format string, args ...any) {
			mu.Lock()
			notes = append(notes, format)
			mu.Unlock()
			t.Logf("  note: "+format, args...)
		},
	})
	close(stop)
	<-pumped
	return made, notes
}

// shows checks that a connection is one a client can use: the server
// sends the screen on it, and answers on it.
func shows(t *testing.T, m *upgrade.Made, what string) {
	t.Helper()
	b := &standIn{t: t, c: m.Conn, resumed: -1}
	b.in = readInto(b.c)
	b.c.Send(proto.MsgSettings, true, []byte{30, 80, 0, 0, 0, 0, 0, 0, 0, proto.CanZstd})
	b.pump(8*time.Second, 0, func() bool { return b.frames >= 2 && b.w > 0 })
	if b.frames < 2 || b.w == 0 || b.areas == 0 {
		t.Fatalf("%s: no picture came over it (%d frames, %d areas)", what, b.frames, b.areas)
	}
	t.Logf("%s: %d lanes; the %dx%d screen came over it (%d areas in %d frames)", what, m.Lanes, b.w, b.h, b.areas, b.frames)
	m.Conn.Close()
}

const everything = proto.FeatLanes | proto.FeatHop | proto.FeatBundle | proto.FeatResume

func TestLiveRelayUpgrades(t *testing.T) {
	relayEnv(t)
	// Straight there, when that can be done (here it can: one machine).
	a := throughRelay(t)
	a.c.Send(proto.MsgSettings, true, []byte{30, 80, 0, 0, 0, 0, 0, 0, 0, 0})
	a.pump(5*time.Second, 0, func() bool { return a.frames >= 1 })
	if a.frames == 0 {
		t.Fatal("no picture through the relay")
	}
	began := time.Now()
	m, _ := better(t, a, everything, false)
	if m == nil || m.Kind != upgrade.Direct || m.Lanes != 3 {
		t.Fatalf("with every way open: %+v, want a direct connection with 3 lanes", m)
	}
	shows(t, m, "direct (found in "+time.Since(began).Round(time.Millisecond).String()+")")

	// Set to use the relay always: by the hop, never straight there.
	began = time.Now()
	m, _ = better(t, a, everything, true)
	if m == nil || m.Kind != upgrade.Hop || m.Lanes != 3 || m.Road == nil {
		t.Fatalf("relay only: %+v, want a connection by the UDP hop with 3 lanes", m)
	}
	shows(t, m, "by the relay's UDP hop (found in "+time.Since(began).Round(time.Millisecond).String()+")")

	// The same with a server (or relay) that has no hop: through the
	// relay itself, as several connections acting as one.
	began = time.Now()
	m, _ = better(t, a, everything&^proto.FeatHop, true)
	if m == nil || m.Kind != upgrade.Bundle || m.Lanes != 3 {
		t.Fatalf("relay only, no hop: %+v, want a bundle with 3 lanes", m)
	}
	shows(t, m, "through the relay with lanes (found in "+time.Since(began).Round(time.Millisecond).String()+")")

	// A server from before any of this: nothing better, and no harm.
	if m, _ := better(t, a, proto.FeatResume, true); m != nil {
		t.Fatalf("with a server that offers none of it: %+v", m)
	}
	// And the relayed connection has carried on throughout.
	before := a.frames
	a.c.Send(proto.MsgRefresh, true)
	a.pump(5*time.Second, 0, func() bool { return a.frames > before })
	if a.frames == before {
		t.Fatal("the relayed connection did not survive the asking")
	}
}

// The relay is stopped and started again. Both ends must learn of it at
// once; the server must be back at the new relay within a few seconds;
// and the client, reconnecting, must be able to carry on from the picture
// it had.
func TestLiveRelayRestart(t *testing.T) {
	address, key, id, password := relayEnv(t)
	bin, port, hopPort := os.Getenv("DESKBRIDGE_TEST_RELAY_BIN"), os.Getenv("DESKBRIDGE_TEST_RELAY_PORT"), os.Getenv("DESKBRIDGE_TEST_RELAY_HOP")
	pidFile := os.Getenv("DESKBRIDGE_TEST_RELAY_PID")
	if bin == "" || pidFile == "" {
		t.Skip("no relay program to restart")
	}
	a := throughRelay(t)
	a.c.Send(proto.MsgSettings, true, []byte{30, 80, 0, 0, 0, 0, 0, 0, 0, proto.CanResume})
	var none resume.Token
	a.pump(6*time.Second, 0, func() bool { return a.frames >= 2 && a.token != none })
	if a.token == none || a.frames < 2 {
		t.Fatal("no picture, or nothing to carry on with, through the relay")
	}
	a.pump(3*time.Second, 0, a.still)
	got := uint32(a.frames)

	// Stop the relay, as a host does: with a request to stop.
	pid := 0
	if data, err := os.ReadFile(pidFile); err == nil {
		for _, c := range string(data) {
			if c >= '0' && c <= '9' {
				pid = pid*10 + int(c-'0')
			}
		}
	}
	if pid == 0 {
		t.Fatal("which relay to stop is not known")
	}
	stopped := time.Now()
	syscall.Kill(pid, syscall.SIGTERM)
	// The client's end hears at once (it is not left to time out).
	gone := false
	for deadline := time.Now().Add(3 * time.Second); !gone && time.Now().Before(deadline); {
		select {
		case m := <-a.in:
			gone = m.err != nil
		case <-time.After(50 * time.Millisecond):
		}
	}
	if !gone {
		t.Fatal("the client was not told the relay had gone")
	}
	t.Logf("the client learned the relay had gone after %v", time.Since(stopped).Round(time.Millisecond))

	// A new one in its place, a second and a half later.
	time.Sleep(1500 * time.Millisecond)
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(), "DESKBRIDGE_RELAY_KEY="+key, "PORT="+port, "DESKBRIDGE_RELAY_UDP_LISTEN="+hopPort, "DESKBRIDGE_RELAY_UDP=127.0.0.1:"+hopPort)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	started := time.Now()

	// The client tries as a client does: after one second, two, four...
	var b *standIn
	for try, wait := 0, time.Second; b == nil && try < 6; try, wait = try+1, min(wait*2, 8*time.Second) {
		time.Sleep(wait)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		nc, err := relay.Connect(ctx, address, key, id)
		cancel()
		if err != nil {
			t.Logf("try %d, %v after the relay came back: %v", try+1, time.Since(started).Round(time.Millisecond), err)
			continue
		}
		tc, err := proto.ClientHandshake(nc, proto.DeriveKey(password))
		if err != nil {
			t.Fatal("handshake after the relay came back:", err)
		}
		b = &standIn{t: t, nc: nc, tc: tc, c: proto.NewConn(tc), resumed: -1}
		b.in = readInto(b.c)
		t.Logf("back through the relay on try %d, %v after it came back (%v after it went)", try+1, time.Since(started).Round(time.Millisecond), time.Since(stopped).Round(time.Millisecond))
	}
	if b == nil {
		t.Fatal("the server was not back at the relay in time")
	}
	if d := time.Since(started); d > 6*time.Second {
		t.Errorf("it took %v from the relay coming back to being connected through it", d)
	}
	// Carrying on from the picture it had.
	b.fb, b.w, b.h = a.fb, a.w, a.h
	b.c.Send(proto.MsgSettings, false, []byte{30, 80, 0, 0, 0, 0, 0, 0, 0, proto.CanResume})
	b.c.Send(proto.MsgResume, true, resume.Ask{Token: a.token, Frame: got}.Encode())
	b.pump(6*time.Second, 0, func() bool { return b.resumed >= 0 && b.frames >= 1 })
	if b.resumed != 1 {
		t.Errorf("the server did not carry on from where the client was (answer %d)", b.resumed)
	} else {
		t.Logf("carried on from the picture the client had: %d areas needed sending", b.areas)
	}
}
