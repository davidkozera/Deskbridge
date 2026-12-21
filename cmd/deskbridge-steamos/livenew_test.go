//go:build linux

package main

import (
	"encoding/binary"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"deskbridge/internal/proto"
	"deskbridge/internal/tilecache"
)

// TestLiveNew drives a running server the way a current client does: it
// says it can move parts of the picture and keep pieces of it, and then
// asks for the whole picture again, puts the connection to sleep, wakes
// it and collects the record. The script that runs it shows a page
// scrolling and then two pictures turn and turn about, and then leaves
// the screen still.
//
// The picture built up from moves and kept pieces must be the same as the
// one the server sends afresh.
func TestLiveNew(t *testing.T) {
	addr := os.Getenv("DESKBRIDGE_TEST_ADDR")
	if addr == "" || os.Getenv("DESKBRIDGE_TEST_NEW") == "" {
		t.Skip("no server showing the right things to test against")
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
	// 30 frames a second, quality 80, no sound, no video; can move and keep.
	settings := []byte{30, 80, 0, 0, 0, 0, 0, 0, 0, proto.CanMove | proto.CanCache | proto.CanZstd}
	oldWay := os.Getenv("DESKBRIDGE_TEST_NEW") == "old" // as a client from before would: to compare how much is sent
	if oldWay {
		settings[9] = 0
	}
	c.Send(proto.MsgSettings, true, settings)

	var (
		fb                                        []byte
		w, h                                      int
		kept                                      tilecache.Store
		features                                  byte
		plain, stored, used, missed, moves, sizes int
		frames, drops                             int
		asleep, awake                             int
		record                                    string
		lastFrame                                 time.Time
	)
	draw := func(r proto.Rect, enc byte, data []byte) {
		if fb == nil {
			t.Fatal("a piece of picture before its size")
		}
		if err := proto.DecodeRect(enc, data, r, fb, w, h); err != nil {
			t.Fatalf("drawing %v: %v", r, err)
		}
	}
	in := readInto(c)
	// pump handles what arrives until done says so or the time is up.
	pump := func(limit time.Duration, done func() bool) {
		deadline := time.Now().Add(limit)
		for time.Now().Before(deadline) && !done() {
			var m liveMsg
			select {
			case m = <-in:
			case <-time.After(100 * time.Millisecond):
				continue
			}
			if m.err != nil {
				t.Fatal("the connection ended:", m.err)
			}
			typ, p := m.typ, m.p
			switch typ {
			case proto.MsgSize:
				w, h = int(binary.LittleEndian.Uint32(p)), int(binary.LittleEndian.Uint32(p[4:]))
				if len(fb) != w*h*4 {
					fb = make([]byte, w*h*4)
				}
				sizes++
			case proto.MsgRect:
				r, enc, data, _ := tilecache.ParseRect(p)
				draw(r, enc, data)
				plain++
			case proto.MsgRectStore:
				r, enc, data, ok := kept.Stored(p)
				if !ok {
					t.Fatal("a bad store message")
				}
				draw(r, enc, data)
				stored++
			case proto.MsgRectUse:
				if r, enc, data, ok := kept.Use(p); ok {
					draw(r, enc, data)
					used++
				} else {
					missed++
				}
			case proto.MsgCacheDrop:
				kept.Drop(p)
				drops++
			case proto.MsgMove:
				m, ok := proto.DecodeMove(p)
				if !ok || !proto.ApplyMove(fb, w, h, m) {
					t.Fatalf("a move that cannot be carried out: %+v", m)
				}
				moves++
			case proto.MsgFrameEnd:
				frames++
				lastFrame = time.Now()
				c.Send(proto.MsgAck, true)
			case proto.MsgFeatures:
				features = p[0]
			case proto.MsgAsleep:
				if p[0] == 1 {
					asleep++
				} else {
					awake++
				}
			case proto.MsgRecord:
				record = string(p)
			case proto.MsgVideo:
				t.Fatal("video arrived though it was not asked for")
			}
		}
	}
	still := func() bool { return frames > 0 && time.Since(lastFrame) > 1200*time.Millisecond }
	never := func() bool { return false }

	// The scrolling and the two pictures by turns.
	pump(11500*time.Millisecond, never)
	pump(4*time.Second, still)
	t.Logf("%d KB received for the scrolling and the two pictures by turns", c.Received()>>10)
	if oldWay {
		return
	}
	t.Logf("%dx%d: %d frames; %d plain areas, %d stored, %d drawn from kept (%d missing), %d moves", w, h, frames, plain, stored, used, missed, moves)
	if features&(proto.FeatSleep|proto.FeatRefresh|proto.FeatRecord) != proto.FeatSleep|proto.FeatRefresh|proto.FeatRecord {
		t.Fatalf("the server did not say it can sleep, redraw and keep a record (said %d)", features)
	}
	if moves == 0 {
		t.Error("the scrolling was not sent as moves")
	}
	if used == 0 || stored == 0 {
		t.Errorf("nothing was drawn from kept pieces (%d stored, %d used)", stored, used)
	}
	if missed != 0 {
		t.Errorf("%d pieces referred to were not held", missed)
	}
	built := append([]byte(nil), fb...)

	// The whole picture afresh must be what was built up piece by piece.
	differ := func(a, b []byte) int {
		n := 0
		for i := 0; i+3 < len(a) && i+3 < len(b); i += 4 {
			for k := 0; k < 3; k++ {
				if d := int(a[i+k]) - int(b[i+k]); d > 48 || d < -48 {
					n++
					break
				}
			}
		}
		return n
	}
	before := frames
	c.Send(proto.MsgRefresh, true)
	for i := range fb {
		fb[i] = 0x7F // so that anything not sent again shows
	}
	pump(3*time.Second, func() bool { return frames > before && still() })
	if wrong := differ(fb, built); wrong > w*h/1000 {
		t.Errorf("the picture built from moves and kept pieces differs from the one sent afresh in %d of %d pixels", wrong, w*h)
	} else {
		t.Logf("built up and sent afresh agree (%d of %d pixels apart)", wrong, w*h)
	}
	fresh := append([]byte(nil), fb...)

	// Asleep: the server says so, and sends no more picture.
	before = frames
	c.Send(proto.MsgSleep, true, []byte{1})
	pump(3*time.Second, func() bool { return asleep > 0 })
	if asleep != 1 {
		t.Fatal("the server did not say it had gone to sleep")
	}
	atSleep := frames
	pump(1500*time.Millisecond, never)
	if frames != atSleep {
		t.Errorf("%d frames arrived while asleep", frames-atSleep)
	}
	if n, _ := kept.Used(); n != 0 {
		t.Errorf("going to sleep should have had everything kept forgotten; %d bytes remain", n)
	}
	// Awake: it says so and sends the whole picture.
	for i := range fb {
		fb[i] = 0x7F
	}
	sizesBefore := sizes
	c.Send(proto.MsgSleep, true, []byte{0})
	pump(4*time.Second, func() bool { return awake > 0 && frames > atSleep && still() })
	if awake != 1 || frames == atSleep {
		t.Fatalf("on waking: said awake %d times, sent %d frames", awake, frames-atSleep)
	}
	if sizes == sizesBefore {
		t.Error("the picture's size was not sent again on waking")
	}
	if wrong := differ(fb, fresh); wrong > w*h/1000 {
		t.Errorf("the picture sent on waking differs from the one before sleeping in %d pixels", wrong)
	}

	// The record.
	c.Send(proto.MsgRecordGet, true)
	pump(3*time.Second, func() bool { return record != "" })
	for _, want := range []string{"== Deskbridge server (Steam Deck)", "vitals", "moves", "asleep", "awake", "whole picture again"} {
		if !strings.Contains(record, want) {
			t.Errorf("the record does not mention %q", want)
		}
	}
	if strings.Contains(record, "127.0.0.1") || strings.Contains(record, os.Getenv("DESKBRIDGE_TEST_PASSWORD")) {
		t.Error("the record holds an address or the password")
	}
	if out := os.Getenv("DESKBRIDGE_TEST_RECORD"); out != "" {
		os.WriteFile(out, []byte(record), 0600)
	}
}
