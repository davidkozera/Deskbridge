//go:build linux

package main

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"deskbridge/internal/proto"
	"deskbridge/internal/update"
)

// A Kindle's screen memory, with rows longer than the picture is wide,
// is turned into a picture; and only the rows that changed are found.
func TestFrameBuffer(t *testing.T) {
	fb := &frameBuffer{w: 3, h: 40, bits: 8, line: 8}
	a := make([]byte, fb.line*fb.h)
	for y := 0; y < fb.h; y++ {
		a[y*8], a[y*8+1], a[y*8+2] = 0, 128, 255
		a[y*8+5] = byte(y) // (beyond the picture: never looked at)
	}
	pix := make([]byte, fb.w*fb.h*4)
	fb.convert(pix, a, 0, fb.h)
	if !bytes.Equal(pix[:12], []byte{0, 0, 0, 255, 128, 128, 128, 255, 255, 255, 255, 255}) {
		t.Fatalf("grey: %v", pix[:12])
	}
	b := append([]byte(nil), a...)
	for y := 0; y < fb.h; y++ {
		b[y*8+6] = 99 // beyond the picture
	}
	if got := fb.changedRows(a, b); len(got) != 0 {
		t.Fatalf("a change beyond the picture was seen: %v", got)
	}
	b[2*8+1], b[5*8], b[39*8+2] = 1, 1, 1
	got := fb.changedRows(a, b)
	if len(got) != 2 || got[0] != (proto.Rect{X: 0, Y: 2, W: 3, H: 4}) || got[1] != (proto.Rect{X: 0, Y: 39, W: 3, H: 1}) {
		t.Fatalf("changed rows: %v", got)
	}
	inv := &frameBuffer{w: 1, h: 1, bits: 8, line: 1, inverted: true}
	inv.convert(pix, []byte{0}, 0, 1)
	if pix[0] != 255 {
		t.Fatal("a screen whose 0 is white was not turned over")
	}
	col := &frameBuffer{w: 1, h: 1, bits: 16, line: 2}
	col.convert(pix, []byte{0x00, 0xf8}, 0, 1) // pure red
	if !bytes.Equal(pix[:4], []byte{0, 0, 255, 255}) {
		t.Fatalf("16 bits: %v", pix[:4])
	}
	rgb := &frameBuffer{w: 1, h: 1, bits: 32, line: 4, redFirst: true}
	rgb.convert(pix, []byte{1, 2, 3, 0}, 0, 1)
	if !bytes.Equal(pix[:4], []byte{3, 2, 1, 255}) {
		t.Fatalf("32 bits, red first: %v", pix[:4])
	}
	if (&frameBuffer{w: 10, h: 10, bits: 4, line: 5}).check() == nil || (&frameBuffer{w: 10, h: 10, bits: 8, line: 5}).check() == nil {
		t.Fatal("a layout that cannot be right was accepted")
	}
}

// touched reads back what was written to a stand-in touch screen.
func touched(b *bytes.Buffer) (out [][3]int32) {
	head := int(unsafe.Sizeof(syscall.Timeval{}))
	raw := b.Bytes()
	for at := 0; at+head+8 <= len(raw); at += head + 8 {
		out = append(out, [3]int32{int32(binary.LittleEndian.Uint16(raw[at+head:])), int32(binary.LittleEndian.Uint16(raw[at+head+2:])), int32(binary.LittleEndian.Uint32(raw[at+head+4:]))})
	}
	b.Reset()
	return out
}

// refuses stands in for a touch screen that takes nothing.
type refuses struct{}

func (refuses) Write([]byte) (int, error) { return 0, syscall.EPERM }

// A client's left button is a finger on the Kindle's touch screen, said
// the way that touch screen says it.
func TestKindleTouch(t *testing.T) {
	var wrote bytes.Buffer
	var told []string
	touch := &kindleTouch{out: &wrote, path: "a stand-in", w: 1001, h: 2001, tell: func(s string) { told = append(told, s) },
		kind: touchKind{slot: true, id: true, touch: true, x0: 0, x1: 2000, y0: 100, y1: 4100}}
	touch.move(10, 10) // no finger down: nothing
	touch.button(1, true, 10, 10)
	if wrote.Len() != 0 {
		t.Fatal("something was written without the left button")
	}
	touch.button(0, true, 500, 1000)
	want := [][3]int32{{evAbs, absSlot, 0}, {evAbs, absTrackingID, 1}, {evAbs, absMTX, 1000}, {evAbs, absMTY, 2100}, {evKey, btnTouch, 1}, {evSyn, synReport, 0}}
	if got := touched(&wrote); len(got) != len(want) || got[1] != want[1] || got[2] != want[2] || got[3] != want[3] || got[4] != want[4] || got[5] != want[5] {
		t.Fatalf("finger down: %v", got)
	}
	touch.move(1000, 2000)
	if got := touched(&wrote); len(got) != 4 || got[1] != ([3]int32{evAbs, absMTX, 2000}) || got[2] != ([3]int32{evAbs, absMTY, 4100}) {
		t.Fatalf("drag: %v", got)
	}
	touch.button(0, false, 1000, 2000)
	if got := touched(&wrote); len(got) != 4 || got[1] != ([3]int32{evAbs, absTrackingID, -1}) || got[2] != ([3]int32{evKey, btnTouch, 0}) {
		t.Fatalf("finger up: %v", got)
	}
	touch.button(0, true, 0, 0)
	if got := touched(&wrote); got[1] != ([3]int32{evAbs, absTrackingID, 2}) {
		t.Fatalf("the second touch has the first's number: %v", got)
	}
	touch.button(0, false, 0, 0)
	touched(&wrote)

	// A touch screen that also says how hard and how wide: said on the
	// way down, and taken back on the way up, so that the next touch's
	// are not thrown away as nothing new.
	full := &kindleTouch{out: &wrote, w: 100, h: 100, tell: func(string) {}, kind: touchKind{slot: true, id: true, major: true, pressure: true, touch: true, finger: true, x1: 99, y1: 99, majorMax: 255, pressureMax: 255}}
	full.button(0, true, 5, 6)
	down := touched(&wrote)
	full.button(0, false, 5, 6)
	up := touched(&wrote)
	has := func(list [][3]int32, e [3]int32) bool {
		for _, x := range list {
			if x == e {
				return true
			}
		}
		return false
	}
	if !has(down, [3]int32{evAbs, absPress, 63}) || !has(down, [3]int32{evAbs, absMajor, 8}) || !has(down, [3]int32{evKey, btnToolFinger, 1}) ||
		!has(up, [3]int32{evAbs, absPress, 0}) || !has(up, [3]int32{evAbs, absMajor, 0}) || !has(up, [3]int32{evKey, btnToolFinger, 0}) || !has(up, [3]int32{evAbs, absTrackingID, -1}) {
		t.Fatalf("a touch screen with pressure and size: down %v, up %v", down, up)
	}

	// A touch screen that will not take what is written: said once, and
	// unsaid when it does again.
	broken := &kindleTouch{out: refuses{}, path: "a stand-in", w: 100, h: 100, tell: func(s string) { told = append(told, s) }, kind: touchKind{x1: 99, y1: 99}}
	broken.button(0, true, 1, 1)
	broken.button(0, false, 1, 1)
	if len(told) != 1 || !strings.Contains(told[0], "did not take") {
		t.Fatalf("a touch screen that refuses: %v", told)
	}
	broken.out = &wrote
	broken.button(0, true, 1, 1)
	if len(told) != 2 || told[1] != "" {
		t.Fatalf("it takes touches again, and nobody was told: %v", told)
	}
	touched(&wrote)

	// The older way of saying it, with no numbered touches.
	old := &kindleTouch{out: &wrote, w: 100, h: 100, tell: func(string) {}, kind: touchKind{x1: 99, y1: 99}}
	old.button(0, true, 5, 6)
	if got := touched(&wrote); len(got) != 4 || got[0] != ([3]int32{evAbs, absMTX, 5}) || got[2] != ([3]int32{evSyn, synMTReport, 0}) {
		t.Fatalf("older way, down: %v", got)
	}
	old.close()
	if got := touched(&wrote); len(got) != 2 || got[0] != ([3]int32{evSyn, synMTReport, 0}) {
		t.Fatalf("older way, lifted on closing: %v", got)
	}

	// On its side.
	side := &kindleTouch{w: 200, h: 100, turned: 1, kind: touchKind{x1: 99, y1: 199}}
	if x, y := side.place(0, 0); x != 99 || y != 0 {
		t.Fatalf("on its side: %d,%d", x, y)
	}
}

// A new version that never proved itself is swapped back for the one
// before; and a Kindle that keeps restarting is left alone.
func TestKindleGoBackAndBoot(t *testing.T) {
	was := edition
	edition = "kindle"
	defer func() { edition = was }()
	home := t.TempDir()
	t.Setenv("DESKBRIDGE_KINDLE_HOME", home)
	t.Setenv("DESKBRIDGE_KINDLE_RUN", filepath.Join(home, "run", "none")) // (nowhere: nothing can be started)
	if programName() != update.KindleAsset || versionMark() != update.KindleMark || !selfStarting() || installDir() != home {
		t.Fatal("the Kindle edition does not say what it is")
	}
	main := kindleProgram()
	os.WriteFile(main, []byte("new"), 0755)
	if _, went := kindleGoBack(); went {
		t.Fatal("went back with nothing on trial")
	}
	os.WriteFile(main+".prev", []byte("old"), 0755)
	os.WriteFile(kindleTrial(), []byte("9.9.9\n"), 0644)
	if gaveUp, went := kindleGoBack(); !went || gaveUp != "9.9.9" {
		t.Fatal("did not go back")
	}
	if now, _ := os.ReadFile(main); string(now) != "old" {
		t.Fatalf("the program is %q", now)
	}
	if _, err := os.Stat(kindleTrial()); err == nil {
		t.Fatal("still on trial")
	}

	// Starting: counted, and given up after three.
	kindleBoot()
	kindleBoot()
	kindleBoot()
	if raw, _ := os.ReadFile(kindleStarts()); strings.TrimSpace(string(raw)) != "3" {
		t.Fatalf("starts: %q", raw)
	}
	kindleBoot()
	log, _ := os.ReadFile(filepath.Join(home, "log.txt"))
	if !strings.Contains(string(log), "leaving it alone") || strings.Count(string(log), "could not start") != 3 {
		t.Fatalf("log:\n%s", log)
	}
	os.Remove(kindleStarts())
	os.WriteFile(kindleOff(), nil, 0644)
	kindleBoot()
	if _, err := os.Stat(kindleStarts()); err == nil {
		t.Fatal("it tried to start with disable.txt there")
	}
}

// The Kindle edition running (the script that runs this starts it the way
// the Kindle's start-up job does, with a file standing in for the screen's
// memory): it says it is a Kindle, shows the screen at its size, and shows
// what changes on it.
func TestLiveKindle(t *testing.T) {
	file := os.Getenv("DESKBRIDGE_TEST_KINDLE_FB")
	if os.Getenv("DESKBRIDGE_TEST_ADDR") == "" || file == "" {
		t.Skip("no Kindle edition running to test against")
	}
	a := dialStandIn(t)
	defer a.nc.Close()
	a.c.Send(proto.MsgSettings, true, []byte{30, 80, 1, 0, 0, 0, 0, 0, 0, 0})
	version, said := "", ""
	w, h := 0, 0
	frames, changedAt := 0, 0
	handle := func(m liveMsg) {
		if m.err != nil {
			t.Fatal(m.err)
		}
		switch m.typ {
		case proto.MsgNotice:
			if len(m.p) > 1 && m.p[0] == proto.NoticeVersion {
				version = string(m.p[1:])
			} else if len(m.p) > 1 {
				said += string(m.p[1:]) + " | "
			}
		case proto.MsgSize:
			if len(m.p) >= 8 {
				w, h = int(binary.LittleEndian.Uint32(m.p)), int(binary.LittleEndian.Uint32(m.p[4:]))
			}
		case proto.MsgAudio:
			t.Fatal("a Kindle sent sound")
		case proto.MsgFrameEnd:
			frames++
			a.c.Send(proto.MsgAck, true)
		}
	}
	wait := func(limit time.Duration, done func() bool) {
		for end := time.Now().Add(limit); !done() && time.Now().Before(end); {
			select {
			case m := <-a.in:
				handle(m)
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	wait(15*time.Second, func() bool { return version != "" && frames > 0 && w > 0 })
	if !strings.HasSuffix(version, update.KindleMark) {
		t.Fatalf("it says its version is %q, without the mark of a Kindle", version)
	}
	if frames == 0 || w != 1236 || h != 1648 {
		t.Fatalf("no picture of the Kindle's size: %d frames, %dx%d (it said: %s)", frames, w, h, said)
	}
	// Still: nothing more comes. Then something is drawn: it does.
	wait(1500*time.Millisecond, func() bool { return false })
	changedAt = frames
	f, err := os.OpenFile(file, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteAt(bytes.Repeat([]byte{0}, 1248*40), 1248*700)
	f.Close()
	wait(5*time.Second, func() bool { return frames > changedAt })
	if frames == changedAt {
		t.Fatal("what was drawn on the screen was not shown")
	}
	// A tap, with no touch screen here to take it: no harm.
	a.c.Send(proto.MsgMouseBtn, true, []byte{0, 1, 100, 0, 100, 0})
	a.c.Send(proto.MsgMouseBtn, true, []byte{0, 0, 100, 0, 100, 0})
	a.c.Send(proto.MsgPing, true)
	pong := false
	for end := time.Now().Add(3 * time.Second); !pong && time.Now().Before(end); {
		m := <-a.in
		if m.err != nil {
			t.Fatal("the connection was lost after a tap: ", m.err)
		}
		pong = m.typ == proto.MsgPong
	}
	t.Logf("it says it is %q, showed its %dx%d screen and what changed on it (%d pictures); it said: %s", version, w, h, frames, said)
}
