package recorder

import (
	"strings"
	"testing"
	"time"
)

func TestKeepsTheLatest(t *testing.T) {
	r := New(16)
	for i := 0; i < 40; i++ {
		r.Note("line %d", i)
	}
	text := r.Text("test", "1.0")
	if strings.Contains(text, "line 23\r\n") || !strings.Contains(text, "line 24\r\n") || !strings.Contains(text, "line 39\r\n") {
		t.Fatalf("expected lines 24 to 39 only:\n%s", text)
	}
	if strings.Index(text, "line 24") > strings.Index(text, "line 39") {
		t.Fatal("lines are out of order")
	}
	if !strings.HasPrefix(text, "== test 1.0, ") {
		t.Fatalf("heading: %q", text[:40])
	}
	for _, line := range strings.Split(strings.TrimSuffix(text, "\r\n"), "\r\n") {
		if strings.ContainsAny(line, "\r\n") {
			t.Fatalf("a line holds a line break: %q", line)
		}
	}
}

func TestRepeatsAreCounted(t *testing.T) {
	r := New(16)
	r.Note("before")
	for i := 0; i < 500; i++ {
		r.Note("the same\nthing")
	}
	r.Note("after")
	text := r.Text("test", "1.0")
	if strings.Count(text, "the same thing") != 1 || !strings.Contains(text, "the same thing  (and 499 more times)") {
		t.Fatalf("repeats not folded:\n%s", text)
	}
	if !strings.Contains(text, "before") || !strings.Contains(text, "after") {
		t.Fatal("the lines around the repeats were lost")
	}
}

func TestStall(t *testing.T) {
	var s Stall
	every := 10 * time.Millisecond
	ask := func() bool { time.Sleep(every); return s.Stuck(3, every) }
	for i := 0; i < 5; i++ {
		s.Beat()
		if ask() {
			t.Fatal("stuck while beating")
		}
	}
	if ask() || ask() {
		t.Fatal("stuck too soon")
	}
	if !ask() {
		t.Fatal("three askings without a beat should be stuck")
	}
	s.Beat()
	if ask() {
		t.Fatal("still stuck after a beat")
	}
	// The asker itself was held up (the PC slept): that proves nothing.
	ask()
	ask()
	time.Sleep(5 * every)
	if s.Stuck(3, every) {
		t.Fatal("an asking that came late counted against the watched thing")
	}
}
