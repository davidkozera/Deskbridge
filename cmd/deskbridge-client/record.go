//go:build windows

package main

// The flight recorder, and the button that saves it to a file.
//
// The client keeps a short running record of how it is doing (see
// internal/recorder): a line a second of vital signs for the connection
// in front, and a line for each thing of note. Servers keep their own.
// "Save diagnostics" collects this PC's record and that of every server
// connected just now into one text file, wherever the person chooses. The
// file is for sending to the author when something has looked wrong; it
// holds no passwords, keys, relay codes or network addresses, and nothing
// is sent anywhere unless the person sends it.

import (
	"context"
	"deskbridge/internal/relay"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"deskbridge/internal/proto"
	"deskbridge/internal/recorder"
)

const (
	wmRecord = wmApp + 30 // main: the records asked for have been collected

	idDiag = 121
)

var (
	hDiag uintptr // "Save diagnostics"

	// Counted by the goroutines that receive and show the picture, read
	// once a second by the UI thread for the record.
	shownTotal  atomic.Int64 // frames put on the screen
	videoTotal  atomic.Int64 // of them, video frames
	areasTotal  atomic.Int64 // areas of ordinary screen update drawn
	reusedTotal atomic.Int64 // of them, drawn from what was kept
	movesTotal  atomic.Int64 // parts of the picture moved
	lateTotal   atomic.Int64 // video frames shown in a hurry because the queue had grown long
	queuedNow   atomic.Int32 // video frames waiting their time

	// UI thread only.
	lastSigns  struct{ shown, video, areas, reused, moves, got int64 }
	lastPaint  int64 // paintNanos at the last line
	signsQuiet int
	collecting bool
)

// recordTick adds the second's line of vital signs. UI thread, from the
// once-a-second timer.
func recordTick() {
	l := cur.Load()
	now := struct{ shown, video, areas, reused, moves, got int64 }{
		shownTotal.Load(), videoTotal.Load(), areasTotal.Load(), reusedTotal.Load(), movesTotal.Load(), 0}
	connected, sleeping := 0, 0
	for _, tb := range tabs {
		if tb.l != nil {
			connected++
			now.got += tb.l.c.Received()
			if tb.l.asleep.Load() {
				sleeping++
			}
		}
	}
	was := lastSigns
	lastSigns = now
	if now.shown == was.shown && now.areas == was.areas && signsQuiet < 9 {
		signsQuiet++ // nothing happened: one line in ten is enough
		return
	}
	signsQuiet = 0
	front := "no connection in front"
	if l != nil {
		l.fbMu.RLock()
		w, h := l.fbW, l.fbH
		l.fbMu.RUnlock()
		route := "local network"
		switch {
		case l.viaHop:
			route = "internet, by the relay's UDP hop"
		case l.direct:
			route = "internet, direct"
		case l.bundled:
			route = "internet, relay with lanes"
		case l.relayed:
			route = "internet, relay"
		}
		front = fmt.Sprintf("front %q %dx%d (%s, %d kbit/s, %d ms)", l.name, w, h, route, l.linkKbit.Load(), l.linkMs.Load())
		if n := l.ahead.Counts(); n.Learned > 0 {
			front += fmt.Sprintf(" [scrolling: learned %d times, shown ahead %d times, %d borne out, %d taken back]", n.Learned, n.Guessed, n.Settled, n.Undone)
		}
		if l.road != nil {
			sent, lost, trip, _ := l.road.Read()
			front += fmt.Sprintf(" [direct path: %d packets sent, %d lost so far, round trip %d ms]", sent, lost, trip.Milliseconds())
		}
	}
	painted := paintNanos.Load()
	recorder.Note("vitals %s: %d frames shown (%d video), %d areas (%d from kept), %d moves, %d KB received, %d video frames waiting; painting took %d ms; %d tabs connected, %d asleep; %s",
		front, now.shown-was.shown, now.video-was.video, now.areas-was.areas, now.reused-was.reused, now.moves-was.moves,
		(now.got-was.got)>>10, queuedNow.Load(), (painted-lastPaint)/1000000, connected, sleeping, recorder.Memory())
	lastPaint = painted
}

// saveDiagnostics runs on the button: it asks every connected server for
// its record and, when they have answered (or a few seconds have passed),
// offers to save them with this PC's own.
func saveDiagnostics() {
	if collecting {
		return
	}
	collecting = true
	setText(hDiag, "Collecting...")
	pEnableWindow.Call(hDiag, 0)

	// What this PC knows, gathered here on the UI thread.
	var head strings.Builder
	fmt.Fprintf(&head, "Deskbridge diagnostics, saved %s\r\n", time.Now().Format("2006-01-02 15:04:05 -0700"))
	head.WriteString("Holds no passwords, keys, relay codes or network addresses.\r\n\r\n")
	o := readOptions()
	fmt.Fprintf(&head, "Settings: up to %d frames a second, quality %d, sound %v, video for motion %v, fast capture %v, copy and paste %v\r\n",
		o.fps, o.quality, o.audio, o.video, o.fast, o.clip)
	fmt.Fprintf(&head, "Switches: draw video with the graphics card %v, keep video on the remote graphics card %v, sleeping tabs %v, lip-sync %d ms\r\n",
		gpuDraw.Load(), gpuEncode.Load(), sleepTabs.Load(), lipSync.Load())
	fmt.Fprintf(&head, "Decoders here: H.265 %v, H.264 %v; decoding on the graphics card given up: %v\r\n",
		videoCaps.Load()&proto.CodecHEVC != 0, videoCaps.Load()&proto.CodecH264 != 0, gpuBroken.Load())
	fmt.Fprintf(&head, "Sound as AAC: can be played here %v, given up %v, switched off in the settings file %v\r\n", aacOK.Load(), aacBroken.Load(), rawSound.Load())
	fmt.Fprintf(&head, "Window: %d dpi, full screen %v\r\n", dpi, fullscreen)
	type asked struct {
		name string
		l    *link
	}
	var servers []asked
	for i, tb := range tabs {
		state := "not connected"
		if l := tb.l; l != nil {
			version := "version not reported"
			if v := l.version.Load(); v != nil {
				version = *v
			}
			kind := "Windows"
			if l.kin.Load() {
				kind = "Kindle"
			} else if l.bato.Load() {
				kind = "Batocera"
			} else if l.nas.Load() {
				kind = "QNAP"
			} else if l.pi.Load() {
				kind = "Raspberry Pi"
			} else if l.steamos.Load() {
				kind = "Steam Deck"
			}
			l.fbMu.RLock()
			state = fmt.Sprintf("connected, server %s (%s), screen %dx%d, in control %v, asleep %v", version, kind, l.fbW, l.fbH, l.inControl.Load(), l.asleep.Load())
			l.fbMu.RUnlock()
			if l.features.Load()&proto.FeatRecord != 0 {
				servers = append(servers, asked{tb.target.name, l})
			} else {
				state += ", too old to keep a record"
			}
		}
		front := ""
		if tb == active {
			front = " (in front)"
		}
		fmt.Fprintf(&head, "Tab %d%s: %q, %s\r\n", i+1, front, tb.target.name, state)
	}
	head.WriteString("\r\n")
	head.WriteString(recorder.Text("Deskbridge client (Windows "+runtime.GOARCH+")", proto.Version))

	relayAt, relayWith := relayAddress, relayKey
	go func() {
		// Every server at once; none is waited for longer than four seconds.
		texts := make([]string, len(servers))
		var wg sync.WaitGroup
		// And the relay, if one is used, is asked how it is.
		relayText := ""
		if relayAt != "" {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				defer cancel()
				if st, err := relay.Status(ctx, relayAt, relayWith); err != nil {
					relayText = "(it could not say how it is: " + err.Error() + ")\r\n"
				} else {
					relayText = relay.Describe(st)
				}
			}()
		}
		for i, s := range servers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for len(s.l.record) > 0 { // an answer nobody collected
					<-s.l.record
				}
				sendSurely(s.l, proto.MsgRecordGet, nil)
				select {
				case p := <-s.l.record:
					texts[i] = string(p)
				case <-s.l.done:
					texts[i] = "(the connection closed before it answered)\r\n"
				case <-time.After(4 * time.Second):
					texts[i] = "(no answer within four seconds)\r\n"
				}
			}()
		}
		wg.Wait()
		for i, s := range servers {
			fmt.Fprintf(&head, "\r\n---- the server of %q ----\r\n%s", s.name, texts[i])
		}
		if relayText != "" {
			fmt.Fprintf(&head, "\r\n---- the internet relay ----\r\n%s", relayText)
		}
		collectedMu.Lock()
		collectedText = head.String()
		collectedMu.Unlock()
		pPostMessage.Call(hMain, wmRecord, 0, 0)
	}()
}

var (
	collectedMu   sync.Mutex
	collectedText string
)

// recordCollected runs on the UI thread when the records are in: it asks
// where to save them and does.
func recordCollected() {
	collecting = false
	setText(hDiag, "Save diagnostics")
	pEnableWindow.Call(hDiag, 1)
	collectedMu.Lock()
	text := collectedText
	collectedText = ""
	collectedMu.Unlock()
	if text == "" {
		return
	}
	path := chooseTextFile("Save diagnostics", "Deskbridge-diagnostics-"+time.Now().Format("20060102-150405")+".txt")
	if path == "" {
		return
	}
	// With a mark at the start so that Notepad reads it as UTF-8.
	if err := os.WriteFile(path, append([]byte{0xEF, 0xBB, 0xBF}, text...), 0644); err != nil {
		setStatus("The diagnostics could not be saved: " + err.Error())
		return
	}
	recorder.Note("diagnostics saved")
	setStatus("Diagnostics saved to:\r\n" + path + "\r\n\r\nIt holds the last couple of minutes of how this PC and the connected remote PCs were doing. It has no passwords or network addresses in it, though it does name your connections. Send it to the author along with what you saw.")
}

// chooseTextFile shows Windows' "Save as" box for a text file and returns
// the path chosen, or "" if it was cancelled.
func chooseTextFile(title, suggested string) string {
	const overwritePrompt, hideReadOnly, noChangeDir, pathMustExist, explorer = 0x2, 0x4, 0x8, 0x800, 0x80000
	filter := utf16.Encode([]rune("Text files (*.txt)\x00*.txt\x00All files (*.*)\x00*.*\x00\x00"))
	file := make([]uint16, 1024)
	copy(file, utf16.Encode([]rune(suggested)))
	ofn := openFileName{
		owner: hMain, filter: &filter[0], filterIndex: 1, file: &file[0], maxFile: uint32(len(file)),
		title: u16ptr(title), defExt: u16ptr("txt"), flags: explorer | hideReadOnly | noChangeDir | pathMustExist | overwritePrompt,
	}
	ofn.structSize = uint32(unsafe.Sizeof(ofn))
	if r, _, _ := pGetSaveFileName.Call(uintptr(unsafe.Pointer(&ofn))); r == 0 {
		return ""
	}
	return syscall.UTF16ToString(file)
}
