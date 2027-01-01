//go:build linux

package main

// A stand-in client, for trying the server against a real display or a real
// PipeWire. It only runs when DESKBRIDGE_TEST_ADDR names a running server
// (see the scripts that drive it); otherwise it is skipped.

import (
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"deskbridge/internal/proto"
)

func TestLiveServer(t *testing.T) {
	addr := os.Getenv("DESKBRIDGE_TEST_ADDR")
	if addr == "" {
		t.Skip("no server to test against")
	}
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	tc, err := proto.ClientHandshake(nc, proto.DeriveKey(os.Getenv("DESKBRIDGE_TEST_PASSWORD")))
	if err != nil {
		t.Fatal("handshake:", err)
	}
	c := proto.NewConn(tc)
	c.Send(proto.MsgSettings, true, []byte{30, 80, 1, 0, 0, 0, 0, 0})
	var fb []byte
	w, h, frames, rects, audio := 0, 0, 0, 0, 0
	moved := false
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		tc.SetReadDeadline(deadline)
		typ, p, err := c.Read()
		if err != nil {
			break
		}
		switch typ {
		case proto.MsgSize:
			w, h = int(binary.LittleEndian.Uint32(p)), int(binary.LittleEndian.Uint32(p[4:]))
			fb = make([]byte, w*h*4)
		case proto.MsgRect:
			r := proto.Rect{X: int(binary.LittleEndian.Uint16(p)), Y: int(binary.LittleEndian.Uint16(p[2:])),
				W: int(binary.LittleEndian.Uint16(p[4:])), H: int(binary.LittleEndian.Uint16(p[6:]))}
			if err := proto.DecodeRect(p[8], p[9:], r, fb, w, h); err != nil {
				t.Fatal("a tile could not be decoded:", err)
			}
			rects++
		case proto.MsgFrameEnd:
			frames++
			c.Send(proto.MsgAck, true)
			if !moved {
				moved = true
				mv := binary.LittleEndian.AppendUint16(nil, 300)
				mv = binary.LittleEndian.AppendUint16(mv, 200)
				c.Send(proto.MsgMouseMove, true, mv)
				// The letter A down and up.
				c.Send(proto.MsgKey, true, []byte{0x41, 0, 0x1E, 0, 0})
				c.Send(proto.MsgKey, true, []byte{0x41, 0, 0x1E, 0, 2})
				// A left click there, and the wheel turned one notch away.
				c.Send(proto.MsgMouseBtn, true, append([]byte{0, 1}, mv...))
				c.Send(proto.MsgMouseBtn, true, append([]byte{0, 0}, mv...))
				c.Send(proto.MsgWheel, true, []byte{120, 0, 0})
			}
		case proto.MsgNotice:
			t.Logf("notice %d: %s", p[0], p[1:])
		case proto.MsgAudio:
			audio += len(p)
		}
	}
	t.Logf("size %dx%d, %d frames, %d tiles, %d bytes of sound", w, h, frames, rects, audio)
	if w == 0 || frames == 0 {
		t.Fatal("no picture arrived")
	}
	switch os.Getenv("DESKBRIDGE_TEST_PATTERN") {
	case "fakescope":
		// Every pixel says where it is (see pwgrab/fakescope.c). These
		// tiles are too busy to be sent exactly, so allow for JPEG.
		bad := 0
		for _, at := range [][2]int{{10, 10}, {300, 200}, {1000, 700}, {1279, 799}} {
			o := (at[1]*w + at[0]) * 4
			db, dg := int(fb[o])-at[0]&255, int(fb[o+1])-at[1]&255
			if db < -40 || db > 40 || dg < -40 || dg > 40 {
				bad++
				t.Logf("pixel %v: blue %d green %d", at, fb[o], fb[o+1])
			}
		}
		if w != 1280 || h != 800 || bad > 0 {
			t.Fatal("the picture is not the one that was sent")
		}
	case "fakedamage":
		// A still background where every pixel says where it is, and one
		// white block crossing it (see pwgrab/fakescope.c). The block must
		// be there once and only once: a part of the picture left stale
		// would show as a second block, or a gap in the background.
		white, wrong := 0, 0
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				o := (y*w + x) * 4
				if fb[o] > 215 && fb[o+1] > 215 && fb[o+2] > 215 && y >= 290 && y < 390 {
					white++
					continue
				}
				db, dg, dr := int(fb[o])-x&255, int(fb[o+1])-y&255, int(fb[o+2])-7
				if db < -48 || db > 48 || dg < -48 || dg > 48 || dr < -48 || dr > 48 {
					wrong++
				}
			}
		}
		t.Logf("%d white pixels (the block is %d), %d pixels of background wrong", white, 120*80, wrong)
		// The background's own blue reaches 255 at the right of each
		// 256-pixel band, so a little of it counts as white.
		if w != 1280 || h != 800 || white < 120*80*9/10 || white > 120*80*14/10 || wrong > 400 {
			t.Fatal("the picture is not the one that was sent")
		}
	case "nonblank":
		seen := map[byte]bool{}
		for i := 0; i < len(fb); i += 4 * 97 {
			seen[fb[i]] = true
		}
		if len(seen) < 2 {
			t.Fatal("the picture is blank")
		}
	}
}

// What the keys the client sends come to on Linux.
func TestKeys(t *testing.T) {
	for _, k := range []struct {
		vk, scan uint16
		ext      bool
		want     int
	}{
		{0x41, 0x1E, false, 30},  // A
		{0x0D, 0x1C, false, 28},  // Enter
		{0x0D, 0x1C, true, 96},   // keypad Enter
		{0x1B, 0x01, false, 1},   // Esc
		{0x25, 0x4B, true, 105},  // Left
		{0x64, 0x4B, false, 75},  // keypad 4
		{0xA1, 0x36, true, 54},   // right Shift, however it is flagged
		{0xA1, 0x36, false, 54},  //
		{0xA3, 0x1D, true, 97},   // right Ctrl
		{0xA5, 0x38, true, 100},  // right Alt
		{0x5B, 0x5B, true, 125},  // Windows key
		{0x2E, 0x53, true, 111},  // Delete
		{0x7B, 0x58, false, 88},  // F12
		{0x13, 0x45, false, 119}, // Pause
		{0x90, 0x45, true, 69},   // Num Lock
		{0x2C, 0x37, true, 99},   // Print Screen
		{0, 0, false, 0},
	} {
		if got := linuxKey(k.vk, k.scan, k.ext); got != k.want {
			t.Errorf("key vk %#x scan %#x extended %v: got %d, want %d", k.vk, k.scan, k.ext, got, k.want)
		}
	}
}

// Sends a running server an update the way the client does, first one it
// should refuse and then a genuine one, and checks it comes back as the new
// version. Driven by a script; skipped otherwise.
func TestLiveUpdate(t *testing.T) {
	addr, file := os.Getenv("DESKBRIDGE_TEST_ADDR"), os.Getenv("DESKBRIDGE_TEST_UPDATE")
	if addr == "" || file == "" {
		t.Skip("no update to test with")
	}
	key := proto.DeriveKey(os.Getenv("DESKBRIDGE_TEST_PASSWORD"))
	program, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	version := os.Getenv("DESKBRIDGE_TEST_VERSION")
	connect := func() (*proto.Conn, net.Conn, string) {
		nc, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		tc, err := proto.ClientHandshakeAs(nc, key, proto.RoleMaintenance)
		if err != nil {
			t.Fatal("handshake:", err)
		}
		c := proto.NewConn(tc)
		tc.SetReadDeadline(time.Now().Add(5 * time.Second))
		for {
			typ, p, err := c.Read()
			if err != nil {
				t.Fatal("no version was reported:", err)
			}
			if typ == proto.MsgNotice && p[0] == proto.NoticeVersion {
				return c, tc, string(p[1:])
			}
		}
	}
	push := func(c *proto.Conn, tc net.Conn, signature string) (bool, string) {
		c.Send(proto.MsgUpdateBegin, true, []byte(version+"\n"+signature+"\n"+strconv.Itoa(len(program))))
		for off := 0; off < len(program); off += 256 << 10 {
			c.Send(proto.MsgUpdateData, true, program[off:min(off+256<<10, len(program))])
		}
		c.Send(proto.MsgUpdateEnd, true)
		tc.SetReadDeadline(time.Now().Add(20 * time.Second))
		for {
			typ, p, err := c.Read()
			if err != nil {
				return false, "no answer: " + err.Error()
			}
			if typ == proto.MsgUpdateResult {
				return p[0] == 1, string(p[1:])
			}
		}
	}
	c, tc, before := connect()
	t.Log("before:", before)
	ok, why := push(c, tc, os.Getenv("DESKBRIDGE_TEST_WRONG_SIG"))
	t.Log("the Windows-signed copy:", ok, why)
	if ok || !strings.Contains(why, "Windows setup program") {
		t.Fatal("a copy signed as the Windows setup program was not refused as such")
	}
	ok, why = push(c, tc, "AAAA")
	if ok || !strings.Contains(why, "not signed") {
		t.Fatal("an unsigned copy was not refused:", ok, why)
	}
	ok, why = push(c, tc, os.Getenv("DESKBRIDGE_TEST_SIG"))
	if !ok {
		t.Fatal("the genuine update was refused: ", why)
	}
	tc.Close()
	time.Sleep(3 * time.Second)
	_, tc2, after := connect()
	tc2.Close()
	t.Log("after:", after)
	mark := " (SteamOS)"
	if m := os.Getenv("DESKBRIDGE_TEST_MARK"); m != "" {
		mark = m // (the script is driving another kind of server)
	}
	if after != version+mark {
		t.Fatal("the server did not come back as the new version")
	}
}

// TestLiveVideo watches a server whose screen is busy (the script that
// drives it plays a film on the display) and checks that the motion comes
// as video: frames that carry their capture times, in a stream that a
// decoder accepts, followed by a crisp redraw once the motion stops.
func TestLiveVideo(t *testing.T) {
	addr := os.Getenv("DESKBRIDGE_TEST_ADDR")
	if addr == "" || os.Getenv("DESKBRIDGE_TEST_VIDEO") == "" {
		t.Skip("no busy server to test against")
	}
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	tc, err := proto.ClientHandshake(nc, proto.DeriveKey(os.Getenv("DESKBRIDGE_TEST_PASSWORD")))
	if err != nil {
		t.Fatal("handshake:", err)
	}
	c := proto.NewConn(tc)
	// 30 frames a second, quality 80, sound off, video on, both codecs.
	settings := []byte{30, 80, 0, 0, 0, 1, proto.CodecH264 | proto.CodecHEVC, 0}
	// With DESKBRIDGE_TEST_PLACED the film plays in a window, and the
	// client says it can place video that covers part of the picture.
	placed := os.Getenv("DESKBRIDGE_TEST_PLACED") != ""
	if placed {
		settings = append(settings, 0, proto.CanPlaceVideo)
	}
	c.Send(proto.MsgSettings, true, settings)
	var (
		vx, vy, wrongFlag   int
		tilesDuringVideo    int
		outsideAreas        int
		screenW, screenH    int
		stream              []byte
		stamps              []uint32
		stamp               uint32
		stamped             bool
		videoFrames, tiles  int
		tilesAfterVideo     int
		codec               byte
		vw, vh              int
		first               = true
		unstamped, notKeyed int
		lastVideo           time.Time
	)
	deadline := time.Now().Add(14 * time.Second)
	for time.Now().Before(deadline) {
		tc.SetReadDeadline(deadline)
		typ, p, err := c.Read()
		if err != nil {
			break
		}
		switch typ {
		case proto.MsgStamp:
			stamp, stamped = binary.LittleEndian.Uint32(p), true
		case proto.MsgVideo:
			n := int(binary.LittleEndian.Uint16(p[6:]))
			at := 8
			if p[0]&4 != 0 {
				at = 12
			}
			if (p[0]&4 != 0) != placed {
				wrongFlag++
			}
			if first {
				first = false
				if p[0]&3 != 3 {
					notKeyed++
				}
				codec, vw, vh = p[1], int(binary.LittleEndian.Uint16(p[2:])), int(binary.LittleEndian.Uint16(p[4:]))
				if at == 12 {
					vx, vy = int(binary.LittleEndian.Uint16(p[8:])), int(binary.LittleEndian.Uint16(p[10:]))
				}
			}
			// Every changed area that comes with video lies inside it.
			for i := 0; i < n; i++ {
				q := p[at+8*i:]
				ax, ay := int(binary.LittleEndian.Uint16(q)), int(binary.LittleEndian.Uint16(q[2:]))
				aw, ah := int(binary.LittleEndian.Uint16(q[4:])), int(binary.LittleEndian.Uint16(q[6:]))
				if ax < vx || ay < vy || ax+aw > vx+vw || ay+ah > vy+vh {
					outsideAreas++
				}
			}
			if !stamped {
				unstamped++
			} else {
				stamps = append(stamps, stamp)
			}
			stamped = false
			stream = append(stream, p[at+8*n:]...)
			videoFrames++
			lastVideo = time.Now()
		case proto.MsgRect:
			tiles++
			if videoFrames > 0 {
				tilesAfterVideo++
				if time.Since(lastVideo) < 100*time.Millisecond {
					tilesDuringVideo++
				}
			}
		case proto.MsgSize:
			screenW, screenH = int(binary.LittleEndian.Uint32(p)), int(binary.LittleEndian.Uint32(p[4:]))
		case proto.MsgFrameEnd:
			c.Send(proto.MsgAck, true)
		case proto.MsgNotice:
			t.Logf("notice %d: %s", p[0], p[1:])
		}
		// The film stops part of the way through (the script sees to
		// that); a second and a half after the last video frame, enough
		// has been seen.
		if videoFrames > 30 && time.Since(lastVideo) > 1500*time.Millisecond {
			break
		}
	}
	t.Logf("%d video frames (codec %d, %d by %d), %d tiles in all, %d after video began", videoFrames, codec, vw, vh, tiles, tilesAfterVideo)
	if videoFrames < 30 {
		t.Fatalf("only %d frames of video arrived", videoFrames)
	}
	if wrongFlag > 0 || outsideAreas > 0 {
		t.Errorf("%d frames were (or were not) placed against what the client said it can do; %d changed areas lay outside the video", wrongFlag, outsideAreas)
	}
	if placed {
		t.Logf("the video is %dx%d at %d,%d of a %dx%d screen; %d areas came the ordinary way while it played", vw, vh, vx, vy, screenW, screenH, tilesDuringVideo)
		if want := os.Getenv("DESKBRIDGE_TEST_PLACED"); want != fmt.Sprintf("%dx%d+%d+%d", vw, vh, vx, vy) {
			t.Errorf("the video should cover %s", want)
		}
	} else if vw != screenW&^1 || vh != screenH&^1 || vx != 0 || vy != 0 {
		t.Errorf("for a client that cannot place video it must cover the whole %dx%d screen, not %dx%d at %d,%d", screenW, screenH, vw, vh, vx, vy)
	}
	if unstamped > 0 || notKeyed > 0 {
		t.Fatalf("%d frames had no capture time; the stream's first frame flagged wrongly: %d", unstamped, notKeyed)
	}
	// Capture times go up, about a thirtieth of a second apart.
	for i := 1; i < len(stamps); i++ {
		if stamps[i] < stamps[i-1] {
			t.Fatalf("capture times go backwards: %d then %d", stamps[i-1], stamps[i])
		}
	}
	span := float64(stamps[len(stamps)-1]-stamps[0]) / float64(len(stamps)-1)
	t.Logf("capture times are %.1f ms apart on average", span)
	if span < 20 || span > 60 {
		t.Errorf("frames are %.1f ms apart, not about 33", span)
	}
	if tilesAfterVideo == 0 {
		t.Error("nothing was redrawn crisply after the video stopped")
	}
	if out := os.Getenv("DESKBRIDGE_TEST_STREAM"); out != "" {
		if err := os.WriteFile(out, stream, 0600); err != nil {
			t.Fatal(err)
		}
	}
}
