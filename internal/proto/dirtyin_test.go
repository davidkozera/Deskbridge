package proto

import (
	"math/rand"
	"reflect"
	"testing"
)

// DirtyRectsIn must give exactly what DirtyRects gives whenever every
// change lies inside the areas it is told about.
func TestDirtyRectsIn(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for round := 0; round < 400; round++ {
		w, h, tile := 50+rng.Intn(400), 40+rng.Intn(300), []int{16, 64}[rng.Intn(2)]
		prev := make([]byte, w*h*4)
		rng.Read(prev)
		cur := append([]byte(nil), prev...)
		var areas []Rect
		for n := rng.Intn(6); n > 0; n-- {
			a := Rect{rng.Intn(w), rng.Intn(h), 1 + rng.Intn(120), 1 + rng.Intn(90)}
			a.W, a.H = min(a.W, w-a.X), min(a.H, h-a.Y)
			areas = append(areas, a)
			// Change some pixels inside it; sometimes none at all.
			for k := rng.Intn(4); k > 0; k-- {
				x, y := a.X+rng.Intn(a.W), a.Y+rng.Intn(a.H)
				cur[(y*w+x)*4+rng.Intn(3)] ^= 0x55
			}
		}
		// Areas reaching past the edges, and empty ones, must do no harm.
		areas = append(areas, Rect{-20, -20, 10, 10}, Rect{w - 3, h - 3, 50, 50}, Rect{5, 5, 0, 0})
		want := DirtyRects(cur, prev, w, h, tile)
		// The area at the corner is real, so a change there is allowed.
		got := DirtyRectsIn(cur, prev, w, h, tile, areas)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("round %d (%dx%d, tile %d):\n got %v\nwant %v", round, w, h, tile, got, want)
		}
	}
	if got := DirtyRectsIn(make([]byte, 64), make([]byte, 64), 4, 4, 16, nil); got != nil {
		t.Fatal("no areas should mean no changes:", got)
	}
	if got := DirtyRectsIn(make([]byte, 64), nil, 4, 4, 16, nil); len(got) != 1 {
		t.Fatal("no previous picture means everything changed:", got)
	}
}

func BenchmarkDirtyFull4K(b *testing.B) {
	w, h := 3840, 2160
	cur, prev := make([]byte, w*h*4), make([]byte, w*h*4)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		DirtyRects(cur, prev, w, h, 64)
	}
}

func BenchmarkDirtyIn4K(b *testing.B) {
	w, h := 3840, 2160
	cur, prev := make([]byte, w*h*4), make([]byte, w*h*4)
	areas := []Rect{{1000, 500, 600, 300}}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		DirtyRectsIn(cur, prev, w, h, 64, areas)
	}
}
