package playout

import (
	"sync"
	"testing"
	"time"
)

func fixed(d time.Duration) func(time.Duration) time.Duration {
	return func(time.Duration) time.Duration { return d }
}

// Frames come out in order, each about the wait after it went in, and
// evenly spaced even though they went in unevenly.
func TestQueueTiming(t *testing.T) {
	var mu sync.Mutex
	var shown []byte
	var at []time.Time
	q := NewQueue(func(p []byte) {
		mu.Lock()
		shown, at = append(shown, p[0]), append(at, time.Now())
		mu.Unlock()
	}, fixed(60*time.Millisecond))
	defer q.Close()
	start := time.Now()
	// Captured every 20 ms; the odd ones arrive 15 ms late.
	for i := 0; i < 20; i++ {
		due := start.Add(time.Duration(i) * 20 * time.Millisecond)
		if i%2 == 1 {
			due = due.Add(15 * time.Millisecond)
		}
		time.Sleep(time.Until(due))
		q.Add(uint32(1000+i*20), []byte{byte(i)})
	}
	time.Sleep(150 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(shown) != 20 {
		t.Fatalf("%d of 20 frames shown", len(shown))
	}
	for i, b := range shown {
		if int(b) != i {
			t.Fatalf("out of order: %v", shown)
		}
	}
	for i := 3; i < 20; i++ {
		gap := at[i].Sub(at[i-1])
		if gap < 10*time.Millisecond || gap > 30*time.Millisecond {
			t.Errorf("frames %d and %d came out %v apart, not about 20 ms", i-1, i, gap)
		}
	}
	if first := at[0].Sub(start); first < 50*time.Millisecond || first > 90*time.Millisecond {
		t.Errorf("the first frame waited %v, not about 60 ms", first)
	}
}

// Flush shows everything waiting straight away, in order, and returns only
// once it has all been shown.
func TestQueueFlush(t *testing.T) {
	var mu sync.Mutex
	var shown []byte
	q := NewQueue(func(p []byte) {
		mu.Lock()
		shown = append(shown, p[0])
		mu.Unlock()
	}, fixed(2*time.Second))
	defer q.Close()
	for i := 0; i < 5; i++ {
		q.Add(uint32(i*33), []byte{byte(i)})
	}
	start := time.Now()
	q.Flush()
	if took := time.Since(start); took > 200*time.Millisecond {
		t.Fatalf("flush took %v", took)
	}
	mu.Lock()
	if string(shown) != "\x00\x01\x02\x03\x04" {
		t.Fatalf("after flush: %v", shown)
	}
	mu.Unlock()
	if q.Waiting() != 0 {
		t.Fatal("frames still waiting after a flush")
	}
	// A flush with nothing waiting must not make the next frame skip its wait.
	q.Flush()
	q.Add(5000, []byte{9})
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	n := len(shown)
	mu.Unlock()
	if n != 5 {
		t.Fatal("a frame added after a flush was shown without waiting")
	}
}

// A queue that has fallen far behind stops keeping time and catches up.
func TestQueueCatchesUp(t *testing.T) {
	var mu sync.Mutex
	n := 0
	q := NewQueue(func([]byte) { mu.Lock(); n++; mu.Unlock() }, fixed(10*time.Second))
	defer q.Close()
	for i := 0; i < behindBy+20; i++ {
		q.Add(uint32(i*16), []byte{0})
	}
	time.Sleep(200 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if n < 15 || n > 25 {
		t.Fatalf("%d frames shown; about 20 should have been let through to catch up", n)
	}
}

// Close during a wait drops what is waiting and calls Show no more; Add
// and Flush afterwards do not block.
func TestQueueClose(t *testing.T) {
	var mu sync.Mutex
	n := 0
	q := NewQueue(func([]byte) { mu.Lock(); n++; mu.Unlock() }, fixed(5*time.Second))
	q.Add(0, []byte{0})
	q.Add(33, []byte{0})
	time.Sleep(20 * time.Millisecond)
	q.Close()
	q.Close()
	done := make(chan struct{})
	go func() {
		for i := 0; i < 200; i++ {
			q.Add(uint32(66+i), []byte{0})
		}
		q.Flush()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Add or Flush blocked after Close")
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if n != 0 {
		t.Fatalf("Show was called %d times for frames that were dropped", n)
	}
}
