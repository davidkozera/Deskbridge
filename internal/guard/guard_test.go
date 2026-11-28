package guard

import (
	"strconv"
	"testing"
	"time"
)

func try(t *testing.T, g *Guard, who string, now time.Time, right bool) (ok bool, delay, banned time.Duration) {
	t.Helper()
	ok, delay, _ = g.Begin(who, now)
	if ok {
		banned, _ = g.Done(who, now.Add(delay), right, !right)
	}
	return ok, delay, banned
}

func TestOneSource(t *testing.T) {
	var g Guard
	now := time.Unix(1000, 0)
	// Delays grow with each failure; the fifth shuts the source out.
	for i := 0; i < 5; i++ {
		ok, delay, banned := try(t, &g, "a", now, false)
		if !ok || delay != time.Duration(i)*time.Second {
			t.Fatalf("attempt %d: ok %v delay %v", i+1, ok, delay)
		}
		if (i == 4) != (banned == time.Minute) {
			t.Fatalf("attempt %d: banned %v", i+1, banned)
		}
		now = now.Add(10 * time.Second)
	}
	if ok, _, remaining := g.Begin("a", now); ok || remaining <= 0 {
		t.Fatal("a shut-out source was let in")
	}
	// Someone else is unaffected.
	if ok, delay, _ := try(t, &g, "b", now, true); !ok || delay != 0 {
		t.Fatal("another source was held up:", ok, delay)
	}
	// After the ban it may try again; failing again is punished harder.
	now = now.Add(2 * time.Minute)
	ok, _, banned := try(t, &g, "a", now, false)
	if !ok || banned != 2*time.Minute {
		t.Fatal("second ban:", ok, banned)
	}
	// Bans top out.
	for i := 0; i < 12; i++ {
		now = now.Add(2 * time.Hour)
		for j := 0; j < 5; j++ {
			_, _, banned = try(t, &g, "a", now, false)
		}
	}
	if banned != time.Hour {
		t.Fatal("longest ban:", banned)
	}
	// The right password clears the count of failures.
	now = now.Add(2 * time.Hour)
	try(t, &g, "c", now, false)
	try(t, &g, "c", now, false)
	try(t, &g, "c", now, true)
	if ok, delay, _ := g.Begin("c", now); !ok || delay != 0 {
		t.Fatal("still delayed after the right password:", delay)
	}
}

func TestManySources(t *testing.T) {
	var g Guard
	now := time.Unix(1000, 0)
	if ok, _, _ := try(t, &g, "owner", now, true); !ok {
		t.Fatal("owner refused")
	}
	// A hundred addresses, one guess each.
	for i := 0; i < 100; i++ {
		try(t, &g, "x"+strconv.Itoa(i), now, false)
	}
	// A new source is slowed, to the limit...
	if ok, delay, _ := g.Begin("y", now); !ok || delay != 10*time.Second {
		t.Fatal("a new source during a spread-out attack:", ok, delay)
	}
	g.Done("y", now, false, false)
	// ...but the owner, who has proved themselves, is not, and nobody is
	// shut out who has not failed repeatedly themselves.
	if ok, delay, _ := g.Begin("owner", now); !ok || delay != 0 {
		t.Fatal("the owner was held up by others' failures:", ok, delay)
	}
	g.Done("owner", now, true, false)
	// It passes.
	now = now.Add(11 * time.Minute)
	if ok, delay, _ := g.Begin("z", now); !ok || delay != 0 {
		t.Fatal("still slowed after the attack ended:", delay)
	}
}

func TestAtOnce(t *testing.T) {
	var g Guard
	now := time.Unix(1000, 0)
	if ok, _, _ := g.Begin("a", now); !ok {
		t.Fatal()
	}
	if ok, _, _ := g.Begin("a", now); !ok {
		t.Fatal()
	}
	if ok, _, _ := g.Begin("a", now); ok {
		t.Fatal("a third attempt at once from one source was let in")
	}
	g.Done("a", now, false, false)
	if ok, _, _ := g.Begin("a", now); !ok {
		t.Fatal("not let in after one finished")
	}
	n := 2
	for i := 0; i < 40; i++ {
		if ok, _, _ := g.Begin("s"+strconv.Itoa(i), now); ok {
			n++
		}
	}
	if n != 16 {
		t.Fatal("attempts at once:", n)
	}
}
