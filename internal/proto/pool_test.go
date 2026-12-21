package proto

import (
	"bytes"
	"math/rand"
	"net"
	"testing"
)

func TestBufferAndRelease(t *testing.T) {
	for _, n := range []int{1, 100, 1023, 1024, 1025, 5000, 65536, 65537, 3 << 20, 8 << 20, 8<<20 + 1, 40 << 20} {
		b := Buffer(n)
		if len(b) != n {
			t.Fatalf("Buffer(%d) is %d long", n, len(b))
		}
		for i := range b {
			b[i] = 0xAB
		}
		Release(b)
	}
	// What comes back out of the pool is the right size for whoever asks.
	Release(Buffer(5000))
	if b := Buffer(8000); len(b) != 8000 || cap(b) != 8192 {
		t.Fatalf("a buffer of 8000 is %d long with room for %d", len(b), cap(b))
	}
	// Things that did not come from Buffer are left alone.
	Release(nil)
	Release(make([]byte, 3000))
	whole := Buffer(4096)
	Release(whole[100:]) // a part of a buffer is not the buffer
	if b := Buffer(4096); &b[0] == &whole[100] {
		t.Fatal("part of a buffer was taken for a whole one")
	}
}

// Many goroutines taking and handing back at once must never be given a
// buffer someone else still holds.
func TestBuffersAreNotShared(t *testing.T) {
	done := make(chan bool)
	for g := 0; g < 8; g++ {
		go func(g int) {
			rng := rand.New(rand.NewSource(int64(g)))
			ok := true
			for i := 0; i < 3000 && ok; i++ {
				b := Buffer(1024 + rng.Intn(60000))
				mark := byte(g*31 + i)
				for j := range b {
					b[j] = mark
				}
				for j := range b {
					ok = ok && b[j] == mark
				}
				Release(b)
			}
			done <- ok
		}(g)
	}
	for g := 0; g < 8; g++ {
		if !<-done {
			t.Fatal("a buffer changed while one goroutine held it")
		}
	}
}

// Messages read and handed back cost no new memory for their payloads.
func BenchmarkReadAndRelease(b *testing.B) {
	near, far := net.Pipe()
	defer near.Close()
	defer far.Close()
	sender, reader := NewConn(near), NewConn(far)
	payload := make([]byte, 200<<10)
	go func() {
		for {
			if sender.Send(MsgRect, true, payload) != nil {
				return
			}
		}
	}()
	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	for i := 0; i < b.N; i++ {
		_, p, err := reader.Read()
		if err != nil {
			b.Fatal(err)
		}
		Release(p)
	}
}

func benchPicture(w, h int, photo bool) []byte {
	rng := rand.New(rand.NewSource(13))
	pix := make([]byte, w*h*4)
	for i := 0; i < len(pix); i += 4 {
		x, y := i/4%w, i/4/w
		if photo {
			pix[i], pix[i+1], pix[i+2], pix[i+3] = byte(x+rng.Intn(20)), byte(y*2+rng.Intn(20)), byte(x+y+rng.Intn(20)), 255
		} else { // flat areas with a few edges, like a window
			c := byte(240)
			if (x/7+y/11)%9 == 0 {
				c = 30
			}
			pix[i], pix[i+1], pix[i+2], pix[i+3] = c, c, c, 255
		}
	}
	return pix
}

func BenchmarkEncodeRectFlat(b *testing.B) {
	pix := benchPicture(1920, 64, false)
	b.ReportAllocs()
	b.SetBytes(1920 * 64 * 4)
	for i := 0; i < b.N; i++ {
		EncodeRect(pix, 1920, Rect{0, 0, 1920, 64}, 80)
	}
}

func BenchmarkEncodeRectPhoto(b *testing.B) {
	pix := benchPicture(1920, 64, true)
	b.ReportAllocs()
	b.SetBytes(1920 * 64 * 4)
	for i := 0; i < b.N; i++ {
		EncodeRect(pix, 1920, Rect{0, 0, 1920, 64}, 80)
	}
}

func BenchmarkDecodeRectFlat(b *testing.B) {
	pix := benchPicture(1920, 64, false)
	kind, data := EncodeRect(pix, 1920, Rect{0, 0, 1920, 64}, 80)
	if kind == EncJPEG {
		b.Fatal("expected the lossless kind")
	}
	dst := make([]byte, len(pix))
	b.ReportAllocs()
	b.SetBytes(1920 * 64 * 4)
	for i := 0; i < b.N; i++ {
		DecodeRect(kind, data, Rect{0, 0, 1920, 64}, dst, 1920, 64)
	}
	if !bytes.Equal(dst, pix) {
		b.Fatal("the lossless kind lost something")
	}
}

// Flat areas sent the Zstandard way come back exactly, and smaller than
// the deflate way made them.
func TestZstdAreas(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	const w, h = 700, 300
	pix := benchPicture(w, h, false)
	for i := 0; i < 400; i++ { // some "text": short dark runs
		o := (rng.Intn(h)*w + rng.Intn(w-8)) * 4
		for k := 0; k < rng.Intn(8)*4; k++ {
			if k%4 != 3 { // (not the fourth byte of a pixel, which is always 255)
				pix[o+k] = 20
			}
		}
	}
	for _, r := range []Rect{{0, 0, w, 64}, {64, 64, 192, 64}, {1, 3, 77, 31}, {0, 256, w, 44}} {
		kindOld, old := EncodeRect(pix, w, r, 80)
		kind, data := EncodeRect(pix, w, r, 80|WithZstd)
		if kindOld != EncFlate || kind != EncZstd {
			t.Fatalf("%v: kinds %d and %d", r, kindOld, kind)
		}
		for name, c := range map[string]struct {
			kind byte
			data []byte
		}{"deflate": {kindOld, old}, "zstd": {kind, data}} {
			fb := make([]byte, len(pix))
			if err := DecodeRect(c.kind, c.data, r, fb, w, h); err != nil {
				t.Fatalf("%v %s: %v", r, name, err)
			}
			for y := r.Y; y < r.Y+r.H; y++ {
				o := (y*w + r.X) * 4
				if !bytes.Equal(fb[o:o+r.W*4], pix[o:o+r.W*4]) {
					t.Fatalf("%v %s: row %d came back changed", r, name, y)
				}
			}
		}
		if len(data) > len(old)*11/10+64 {
			t.Errorf("%v: zstd %d bytes, deflate %d", r, len(data), len(old))
		}
	}
	// Photographs are JPEG whichever way is asked for.
	photo := benchPicture(256, 64, true)
	if kind, _ := EncodeRect(photo, 256, Rect{0, 0, 256, 64}, 80|WithZstd); kind != EncJPEG {
		t.Errorf("a photograph was sent as kind %d", kind)
	}
	// Damaged data is refused, not drawn.
	_, data := EncodeRect(pix, w, Rect{0, 0, w, 64}, 80|WithZstd)
	fb := make([]byte, len(pix))
	if DecodeRect(EncZstd, data[:len(data)/2], Rect{0, 0, w, 64}, fb, w, h) == nil {
		t.Error("half an area was accepted")
	}
	if DecodeRect(EncZstd, data, Rect{0, 0, w / 2, 64}, fb, w, h) == nil {
		t.Error("an area of the wrong size was accepted")
	}
}

func BenchmarkEncodeRectFlatZstd(b *testing.B) {
	pix := benchPicture(1920, 64, false)
	b.ReportAllocs()
	b.SetBytes(1920 * 64 * 4)
	for i := 0; i < b.N; i++ {
		EncodeRect(pix, 1920, Rect{0, 0, 1920, 64}, 80|WithZstd)
	}
}

func BenchmarkDecodeRectFlatZstd(b *testing.B) {
	pix := benchPicture(1920, 64, false)
	kind, data := EncodeRect(pix, 1920, Rect{0, 0, 1920, 64}, 80|WithZstd)
	dst := make([]byte, len(pix))
	b.ReportAllocs()
	b.SetBytes(1920 * 64 * 4)
	for i := 0; i < b.N; i++ {
		DecodeRect(kind, data, Rect{0, 0, 1920, 64}, dst, 1920, 64)
	}
}
