package relay

import (
	"context"
	"io"
	"net"
	"net/http/httptest"
	"testing"
	"time"
)

// pair makes a session through a relay and returns its two ends.
func pair(tb testing.TB) (client, server net.Conn, done func()) {
	const key = "0123456789abcdef-test-key"
	srv := NewServer(key)
	web := httptest.NewServer(srv)
	ctx, cancel := context.WithCancel(context.Background())
	id := NewID()
	got := make(chan net.Conn, 1)
	up := make(chan bool, 4)
	go Listen(ctx, web.URL, key, id, func(nc net.Conn) { got <- nc }, func(connected bool, _ string) {
		if connected {
			up <- true
		}
	})
	select {
	case <-up:
	case <-time.After(5 * time.Second):
		tb.Fatal("the server end never reached the relay")
	}
	c, err := Connect(ctx, web.URL, key, id)
	if err != nil {
		tb.Fatal(err)
	}
	var s net.Conn
	select {
	case s = <-got:
	case <-time.After(5 * time.Second):
		tb.Fatal("the session never reached the server end")
	}
	return c, s, func() { c.Close(); s.Close(); cancel(); web.Close() }
}

// What the relay costs to carry a stream of picture-sized writes one way
// (as a server sends), and of small ones (as typing and acknowledgements
// are). The figure includes both ends' own work; the relay's share is the
// difference the relay's code makes to it.
func benchCarry(b *testing.B, size int) {
	c, s, done := pair(b)
	defer done()
	chunk := make([]byte, size)
	for i := range chunk {
		chunk[i] = byte(i * 31)
	}
	b.SetBytes(int64(size))
	b.ResetTimer()
	go func() {
		for i := 0; i < b.N; i++ {
			if _, err := s.Write(chunk); err != nil {
				return
			}
		}
	}()
	if _, err := io.CopyN(io.Discard, c, int64(size)*int64(b.N)); err != nil {
		b.Fatal(err)
	}
}

func BenchmarkCarryPicture(b *testing.B) { benchCarry(b, 48<<10) }
func BenchmarkCarrySmall(b *testing.B)   { benchCarry(b, 64) }
