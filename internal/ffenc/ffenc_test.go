package ffenc

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func software(t *testing.T) Kind {
	if !Available() {
		t.Skip("ffmpeg is not installed")
	}
	for _, k := range Kinds() {
		if !k.Hardware {
			if err := try(k); err != nil {
				t.Skip("no software encoder here:", err)
			}
			return k
		}
	}
	t.Skip("no software encoder listed")
	return Kind{}
}

func picture(w, h, stride, n int) []byte {
	pix := make([]byte, stride*h*4)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			o := (y*stride + x) * 4
			pix[o], pix[o+1], pix[o+2] = byte(x+n*7), byte(y+n*3), byte((x+y)/2)
		}
	}
	// A block that moves, so that frames differ.
	for y := 20; y < 80; y++ {
		for x := 20 + n*9; x < 100+n*9 && x < w; x++ {
			o := (y*stride + x) * 4
			pix[o], pix[o+1], pix[o+2] = 255, 255, 255
		}
	}
	return pix
}

// A frame comes out for each picture in, promptly, the first of them a key
// frame; and what comes out is a stream a decoder accepts, with every
// picture in it.
func TestOneOutForEachIn(t *testing.T) {
	k := software(t)
	const w, h, stride, n = 640, 360, 648, 45 // rows longer than the picture, as a capture's can be
	e, err := Start(k, w, h, 30, 3_000_000)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	var stream []byte
	slowest := time.Duration(0)
	for i := 0; i < n; i++ {
		start := time.Now()
		pkts, err := e.Encode(picture(w, h, stride, i), stride)
		if err != nil {
			t.Fatal(err)
		}
		if len(pkts) != 1 {
			t.Fatalf("picture %d: %d frames came out", i, len(pkts))
		}
		if i > 0 {
			slowest = max(slowest, time.Since(start))
		}
		if pkts[0].Key != (i == 0) {
			t.Fatalf("picture %d: key frame is %v", i, pkts[0].Key)
		}
		if len(pkts[0].Data) < 5 || pkts[0].Data[0] != 0 || pkts[0].Data[1] != 0 {
			t.Fatalf("picture %d: not a start-coded frame: % x", i, pkts[0].Data[:min(8, len(pkts[0].Data))])
		}
		stream = append(stream, pkts[0].Data...)
	}
	t.Logf("%s: slowest frame after the first took %v", k, slowest)
	if slowest > 120*time.Millisecond {
		t.Errorf("frames are slow to come out: %v", slowest)
	}
	// Decode it back and count the pictures.
	file := filepath.Join(t.TempDir(), "out.h264")
	if err := os.WriteFile(file, stream, 0600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-count_frames", "-select_streams", "v:0",
		"-show_entries", "stream=nb_read_frames,width,height", "-of", "csv=p=0", file).CombinedOutput()
	if err != nil {
		t.Skip("ffprobe is not here to check the stream:", err)
	}
	if got := string(out); got != "640,360,45\n" {
		t.Fatalf("decoded back as %q, want 640,360,45", got)
	}
}

func TestBadSizesAndClose(t *testing.T) {
	k := software(t)
	if _, err := Start(k, 641, 360, 30, 1e6); err == nil {
		t.Fatal("an odd width was accepted")
	}
	e, err := Start(k, 320, 240, 30, 1_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Encode(make([]byte, 100), 320); err == nil {
		t.Fatal("a picture too small was accepted")
	}
	dir := e.dir
	e.Close()
	e.Close()
	if _, err := e.Encode(picture(320, 240, 320, 0), 320); err == nil {
		t.Fatal("encoding after Close gave no error")
	}
	time.Sleep(1500 * time.Millisecond)
	if _, err := os.Stat(dir); err == nil {
		t.Fatal("the scratch directory was left behind")
	}
}

// An encoder that cannot start says why, rather than hanging.
func TestBrokenEncoder(t *testing.T) {
	if !Available() {
		t.Skip("ffmpeg is not installed")
	}
	bad := Kind{Codec: H264, Name: "one that does not exist", args: func(int) []string { return []string{"-c:v", "no_such_encoder"} }}
	start := time.Now()
	if err := try(bad); err == nil {
		t.Fatal("a broken encoder was taken to work")
	} else {
		t.Log("it said:", err)
	}
	if time.Since(start) > 6*time.Second {
		t.Fatal("finding out took too long")
	}
}

func TestKeyFrame(t *testing.T) {
	for _, c := range []struct {
		codec byte
		data  []byte
		key   bool
	}{
		{H264, []byte{0, 0, 0, 1, 0x67, 1, 2, 0, 0, 1, 0x65, 9}, true},
		{H264, []byte{0, 0, 0, 1, 0x09, 0xF0, 0, 0, 1, 0x41, 9}, false},
		{HEVC, []byte{0, 0, 0, 1, 0x40, 1, 0, 0, 1, 0x26, 1}, true}, // VPS, then an IDR slice (type 19)
		{HEVC, []byte{0, 0, 0, 1, 0x02, 1, 9, 9}, false},            // a trailing slice (type 1)
		{H264, nil, false},
	} {
		if got := keyFrame(c.codec, c.data); got != c.key {
			t.Errorf("% x: key=%v, want %v", c.data, got, c.key)
		}
	}
}

func TestWorking(t *testing.T) {
	kinds, note := Working()
	t.Logf("working here: %v (%s)", kinds, note)
}
