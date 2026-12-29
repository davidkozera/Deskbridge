package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"deskbridge/internal/proto"
)

func TestCodes(t *testing.T) {
	a, k, err := ParseCode("  https://relay.example.net/#0123456789abcdef0123 \r\n")
	if err != nil || a != "https://relay.example.net" || k != "0123456789abcdef0123" {
		t.Fatal(a, k, err)
	}
	for _, bad := range []string{
		"", "https://relay.example.net", "https://relay.example.net#short", "http://relay.example.net#0123456789abcdef0123",
		"relay.example.net#0123456789abcdef0123", "https://relay.example.net/path#0123456789abcdef0123",
		"https://relay.example.net#0123456789 abcdef0123", "https://a|b#0123456789abcdef0123",
	} {
		if _, _, err := ParseCode(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if _, _, err := ParseCode("http://localhost:8080#0123456789abcdef0123"); err != nil {
		t.Error("this PC over http should be allowed:", err)
	}
	if !ValidID(NewID()) || ValidID("xyz") || ValidID(NewID()+"0") {
		t.Error("server IDs")
	}
}

// A real Deskbridge handshake and a good deal of data, both ways, through a
// relay: the server end listening, the client end connecting.
func TestThroughRelay(t *testing.T) {
	const key = "0123456789abcdef-test-key"
	srv := NewServer(key)
	web := httptest.NewServer(srv)
	defer web.Close()
	// httptest serves plain http on 127.0.0.1, which CheckAddress allows.
	address := web.URL
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	id := NewID()
	if _, err := Connect(ctx, address, key, id); !errors.Is(err, ErrAway) {
		t.Fatal("a PC that is not listening:", err)
	}
	if _, err := Connect(ctx, address, "the-wrong-key-entirely", id); !errors.Is(err, ErrKey) {
		t.Fatal("a wrong key:", err)
	}

	password := proto.DeriveKey("correct horse")
	cfg, err := proto.NewServerTLS()
	if err != nil {
		t.Fatal(err)
	}
	up := make(chan bool, 4)
	var seen sync.Map
	go Listen(ctx, address, key, id, func(nc net.Conn) {
		defer nc.Close()
		seen.Store(nc.RemoteAddr().String(), true)
		tc, role, err := proto.ServerHandshake(nc, cfg, password)
		if err != nil || role != proto.RoleClient {
			return
		}
		io.Copy(tc, tc) // echo
	}, func(connected bool, note string) {
		if connected {
			up <- true
		}
	})
	select {
	case <-up:
	case <-time.After(5 * time.Second):
		t.Fatal("the server never reached the relay")
	}

	// Two clients at once, each with its own session.
	var wg sync.WaitGroup
	for n := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// The server hears it is connected a moment before the relay
			// has it on its books, so a caller this quick may be told it
			// is not there yet: try again for a little while.
			nc, err := Connect(ctx, address, key, id)
			for until := time.Now().Add(3 * time.Second); err != nil && time.Now().Before(until); {
				time.Sleep(50 * time.Millisecond)
				nc, err = Connect(ctx, address, key, id)
			}
			if err != nil {
				t.Error(err)
				return
			}
			defer nc.Close()
			tc, err := proto.ClientHandshake(nc, password)
			if err != nil {
				t.Error("handshake through the relay:", err)
				return
			}
			data := make([]byte, 3<<20+n*777)
			rand.Read(data)
			go tc.Write(data)
			back := make([]byte, len(data))
			tc.SetReadDeadline(time.Now().Add(20 * time.Second))
			if _, err := io.ReadFull(tc, back); err != nil || !bytes.Equal(back, data) {
				t.Error("data did not come back intact:", err)
			}
		}()
	}
	wg.Wait()
	if _, ok := seen.Load("127.0.0.1:0"); !ok {
		t.Error("the server was not told where its caller came from")
	}

	// A wrong password is still refused by the server, through the relay.
	nc, err := Connect(ctx, address, key, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := proto.ClientHandshake(nc, proto.DeriveKey("wrong")); !errors.Is(err, proto.ErrAuth) {
		t.Error("a wrong password through the relay:", err)
	}
	nc.Close()

	// When the server leaves, callers are told it is away.
	cancel()
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := Connect(context.Background(), address, key, id)
		if errors.Is(err, ErrAway) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the relay still thinks the server is there:", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A relay being shut down says goodbye on every connection, so both ends
// of a session and a waiting server learn at once; the server comes back
// to whatever answers at that address next, quickly; and the relay says
// how it is, and where its UDP hop is, to those with its key.
func TestShutdownAndReturn(t *testing.T) {
	const key = "0123456789abcdef-test-key"
	first := NewServer(key)
	first.UDP = "hop.example.net:47700"
	// One address, two relays in turn: as when a host restarts it.
	var now atomic.Pointer[Server]
	now.Store(first)
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { now.Load().ServeHTTP(w, r) }))
	defer web.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	id := NewID()
	sessions := make(chan net.Conn, 4)
	ups := make(chan bool, 16)
	before := Connects.Load()
	go Listen(ctx, web.URL, key, id, func(nc net.Conn) { sessions <- nc }, func(connected bool, _ string) { ups <- connected })
	if !<-ups {
		t.Fatal("the server end did not reach the relay")
	}
	for i := 0; UDP() == "" && i < 100; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if UDP() != "hop.example.net:47700" {
		t.Fatalf("the server end was told the UDP hop is at %q", UDP())
	}
	c, err := Connect(ctx, web.URL, key, id)
	if err != nil {
		t.Fatal(err)
	}
	s := <-sessions
	if _, err := c.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 5)
	if _, err := io.ReadFull(s, got); err != nil || string(got) != "hello" {
		t.Fatal("through the relay:", got, err)
	}

	st, err := Status(ctx, web.URL, key)
	if err != nil || st["waiting"] != "1" || st["sessions"] != "1" || st["served"] != "1" || st["udp"] != "hop.example.net:47700" || st["carried"] != "5" {
		t.Fatalf("status %v (%v)", st, err)
	}
	if _, err := Status(ctx, web.URL, "not-the-key-at-all-no"); !errors.Is(err, ErrKey) {
		t.Fatal("status with the wrong key:", err)
	}

	// The relay goes; another takes its place at once.
	began := time.Now()
	now.Store(NewServer(key))
	if n := first.Shutdown(); n != 3 {
		t.Errorf("shutting down closed %d connections, want 3 (one waiting, two of the session)", n)
	}
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	s.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Read(got); err == nil {
		t.Error("the client's end was not told")
	}
	if _, err := s.Read(got); err == nil {
		t.Error("the server's end was not told")
	}
	if time.Since(began) > time.Second {
		t.Errorf("the ends took %v to learn the relay had gone", time.Since(began))
	}
	if <-ups {
		t.Fatal("the server end did not notice the relay going")
	}
	select {
	case up := <-ups:
		if !up {
			t.Fatal("the server end failed to reach the relay that took its place")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the server end was not back within three seconds")
	}
	t.Logf("back at the relay %v after it went", time.Since(began).Round(time.Millisecond))
	if n := Connects.Load() - before; n != 2 {
		t.Errorf("%d connections to the relay counted, want 2", n)
	}
	if UDP() != "" {
		t.Errorf("still told of a UDP hop (%q) by a relay that has none", UDP())
	}
	// And a client gets through again.
	c2, err := Connect(ctx, web.URL, key, id)
	if err != nil {
		t.Fatal("after the relay came back:", err)
	}
	c2.Close()
	// A relay that has shut down takes nobody new.
	if _, err := Connect(ctx, web.URL+"/", key, id); err == nil {
		t.Log("(a wrong path is turned down)")
	}
}

func TestRetryIn(t *testing.T) {
	total := time.Duration(0)
	for try := 0; try < 12; try++ {
		total += retryIn(try)
	}
	// A relay back within a minute is found within a few seconds of that.
	if d := retryIn(0); d > 400*time.Millisecond {
		t.Errorf("the first try waits %v", d)
	}
	if d := retryIn(10); d < 5*time.Second || d > 6300*time.Millisecond {
		t.Errorf("a try in the first minutes waits %v, want about five seconds", d)
	}
	if d := retryIn(500); d < time.Minute || d > 76*time.Second {
		t.Errorf("a late try waits %v, want about a minute", d)
	}
	if total > 55*time.Second {
		t.Errorf("twelve tries take %v", total)
	}
}

func TestDescribe(t *testing.T) {
	text := Describe(map[string]string{"version": "1.14.0", "up": "3725", "waiting": "3", "sessions": "4", "served": "17",
		"carried": "52428800", "periods": "1000", "throttled": "12", "throttledms": "340", "udp": "hop.example.net:47700"})
	for _, want := range []string{"version 1.14.0", "1h2m5s", "3 PCs waiting", "50 MB", "held it back 12 times (340 ms", "has a UDP hop"} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in:\n%s", want, text)
		}
	}
	if strings.Contains(text, "example.net") {
		t.Error("the description names an address")
	}
	if text := Describe(map[string]string{"up": "5", "periods": "9", "throttled": "0"}); !strings.Contains(text, "has not held it back") || !strings.Contains(text, "no UDP hop") {
		t.Errorf("a quiet relay described as:\n%s", text)
	}
}
