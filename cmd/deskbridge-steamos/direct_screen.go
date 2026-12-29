//go:build linux

package main

// Reading the screen straight from the display.
//
// Where the game menu and each emulator draw to the display themselves,
// or through a compositor that cannot be asked for the picture, the
// screen is read directly from the display hardware (internal/kms):
// whatever is on it, whichever program drew it. That is how the Batocera
// edition gets its picture (see batocera.go). Reading the display is
// something only the system administrator may do.

import (
	"fmt"
	"image"
	"image/png"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"

	"deskbridge/internal/kms"
	"deskbridge/internal/proto"
)

// runDirect reads the screen straight from the display until nobody is
// watching or the display stops answering.
func (s *screen) runDirect() {
	s.runDirectWith(func(int, int) (input, error) { return newUinputInput() }, nil)
}

// runDirectWith is runDirect with the keyboard and mouse made by the
// caller, who is told the size of the screen; and, if half is given, with
// the picture read at half size when half says a game is running, or when
// reading at full size cannot keep up with what is being drawn, so long
// as half says that is allowed (it is asked about once a second). It
// reports whether a picture was ever had.
//
// What it costs to read a display's memory decides how this goes about
// it (see internal/kms):
//
//   - It reads when the display starts showing a new picture, and not
//     otherwise: it waits for each refresh of the screen and asks, which
//     costs nothing, whether the picture on show is the one it last
//     read. So each picture drawn is read once, as soon as it is shown,
//     and a still screen costs nothing.
//   - A new picture is read whole. (Reading only bands whose looked-at
//     row had changed was tried, and is wrong for anything that moves: a
//     figure crossing a band without touching the row looked at was left
//     behind there, which showed as the picture breaking up along
//     horizontal lines.) Only the look taken now and then at a picture
//     the display has not turned from is done by looking at one row in
//     eight.
//   - A picture is not read more often than the client wants pictures.
//   - A picture must be read before the program drawing has come back
//     round to its memory and begun the next one there, or what is read
//     is part one picture and part the next ("torn"). So after each read
//     it asks whether the display has moved on meanwhile: a read that was
//     overtaken is thrown away, and if reading at full size keeps being
//     overtaken it goes to half size, which takes half as long, until the
//     screen is still again.
func (s *screen) runDirectWith(makeInput func(w, h int) (input, error), half func() (game, allowed bool)) (shown bool) {
	card, plane, err := kms.Find()
	if err != nil {
		s.setInput(nil)
		s.say("Screen: read directly from the display.", "The screen cannot be read: "+err.Error()+".")
		time.Sleep(2 * time.Second)
		return false
	}
	defer card.Close()
	in, err := makeInput(plane.Width, plane.Height)
	if err != nil {
		s.sayInput("The keyboard and mouse cannot be worked: " + err.Error() + ". The screen can still be watched.")
		s.setInput(nil)
		in = nil
	} else {
		s.sayInput("")
		s.setInput(in)
	}
	defer s.setInput(nil)
	log.Printf("screen: read directly from %s, %dx%d (%s)", card.Path, plane.Width, plane.Height, kms.FormatName(plane.Format))
	return s.watchDisplay(&cardLayer{card, plane.ID, plane.CRTC}, in, half)
}

// layer is one layer of a display, as watchDisplay needs it: which
// picture it is showing, that picture read, and the wait for the screen's
// next refresh.
type layer interface {
	Showing() (uint32, error)
	Read(dst []byte, how kms.Read) (pix []byte, w, h int, fb uint32, changed []kms.Span, err error)
	WaitRefresh() error
	Refreshes() (uint32, error) // how many times the screen has refreshed: a count
}

type cardLayer struct {
	card        *kms.Card
	plane, crtc uint32
}

func (l *cardLayer) Showing() (uint32, error)   { return l.card.Showing(l.plane) }
func (l *cardLayer) WaitRefresh() error         { return l.card.WaitRefresh(l.crtc) }
func (l *cardLayer) Refreshes() (uint32, error) { return l.card.Refreshes(l.crtc) }
func (l *cardLayer) Read(dst []byte, how kms.Read) ([]byte, int, int, uint32, []kms.Span, error) {
	return l.card.GrabChanged(l.plane, dst, how)
}

// watchDisplay shows a layer of the display until nobody is watching or
// it stops answering. It reports whether a picture was ever had.
func (s *screen) watchDisplay(card layer, in input, half func() (game, allowed bool)) (shown bool) {
	how := "Screen: read directly from the display."
	s.say(how, "")

	var (
		last, spare []byte      // the picture given out last; memory to read the next into
		lastW       int         // its width
		lastH       int         // its height
		lastFB      uint32      // which of the display's pictures it was read from
		readAt      time.Time   // when
		phase       int         // which row of each band is looked at next
		verify      bool        // the display has moved on since the last whole read: read it whole once it goes quiet
		halved      bool        // reading at half size
		askedAt     time.Time   // when half was last asked
		keepUp      bool        // at half size because full size could not keep up, not because a game was seen
		torn        []time.Time // when reads were lately overtaken
		tornRun     int         // how many running have been thrown away
		newAt       time.Time   // when the display last turned to a new picture
		byRefresh   = true      // waiting for the screen's refreshes works here
		refreshBad  int
		failures    int
	)
	for s.watched() {
		now := time.Now()
		interval := time.Second / time.Duration(min(max(s.fps.Load(), 1), 60))
		// wait waits for the screen's next refresh, or failing that half
		// the time between pictures.
		wait := func() {
			if byRefresh {
				began := time.Now()
				if err := card.WaitRefresh(); err == nil {
					refreshBad = 0
					if time.Since(began) < time.Millisecond {
						time.Sleep(2 * time.Millisecond) // (a display that answers at once must not be asked in a spin)
					}
					return
				} else if refreshBad++; refreshBad >= 3 {
					byRefresh = false
					log.Printf("screen: the display will not say when it refreshes (%v); looking by the clock instead", err)
				}
			}
			time.Sleep(max(interval/2, 4*time.Millisecond))
		}
		if half != nil && now.Sub(askedAt) > time.Second {
			askedAt = now
			game, allowed := half()
			if keepUp && now.Sub(newAt) > 1500*time.Millisecond {
				keepUp = false // still again: full size can manage that
			}
			if want := allowed && (game || keepUp); want != halved {
				halved, last = want, nil // (a picture of another size: start afresh)
				if halved && game {
					how = "Screen: read directly from the display, at half size while a game runs."
					log.Print("screen: a game is running: reading at half size")
				} else if halved {
					how = "Screen: read directly from the display, at half size while it is moving fast."
					log.Print("screen: reading at full size cannot keep up with what is being drawn: reading at half size until it is still")
				} else {
					how = "Screen: read directly from the display."
					log.Print("screen: reading at full size")
				}
				s.say(how, "")
			}
		}
		fb, ferr := card.Showing()
		if ferr == nil && fb != lastFB {
			newAt = now
		}
		full := last == nil || ferr != nil || fb != lastFB // a new picture is read whole
		switch {
		case last == nil:
		case ferr == nil && fb != 0 && fb == lastFB:
			// Still the picture last read.
			switch {
			case verify && now.Sub(readAt) >= 60*time.Millisecond:
				full = true // gone quiet: once, whole
			case now.Sub(readAt) >= 300*time.Millisecond:
				// A look now and then all the same, for a program that
				// draws over the picture on show without turning to another.
			default:
				wait()
				continue
			}
		case now.Sub(readAt) < interval-3*time.Millisecond:
			// A new picture, sooner than the client wants them.
			wait()
			continue
		}
		readAt = now
		moving := ferr == nil && fb != lastFB // read because the display turned to a new picture
		countBefore, countErr := card.Refreshes()
		got, w, h, gotFB, spans, err := card.Read(spare, kms.Read{Half: halved, Prev: last, Phase: phase, Full: full})
		phase++
		if err != nil {
			// Usual for a moment when one program hands the screen to
			// another (the game menu starting an emulator). If it goes
			// on, look for the screen afresh.
			if failures++; failures >= 10 {
				s.say(how, "The screen cannot be read: "+err.Error()+".")
				time.Sleep(time.Second)
				return shown
			}
			time.Sleep(100 * time.Millisecond)
			continue
		}
		failures, shown = 0, true
		if gotFB != lastFB {
			newAt = now
		}
		// Overtaken? The picture read stays as it is for as long as it
		// is on the screen, which is until the refresh after the program
		// has handed the display its next one. (Being handed the next one
		// is not enough: that happens early in every frame, and the
		// picture on the screen is not touched until it leaves it.) So a
		// read is suspect if the screen refreshed while it went on and
		// the display had by then been handed another picture; and, since
		// a program turns between as few as two pieces of memory, so that
		// two turns bring the first back looking untouched, if it
		// refreshed twice or more while something was being drawn. Where
		// the screen will not say when it refreshes, having been handed
		// another picture has to do. A suspect read is thrown away and
		// the new picture read at the next refresh; but not for ever, or
		// a screen that always outruns the reading would show nothing.
		overtaken := false
		after, aerr := card.Showing()
		handed := aerr == nil && after != gotFB
		if countAfter, err := card.Refreshes(); err == nil && countErr == nil {
			passed := countAfter - countBefore
			overtaken = (handed && passed >= 1) || (moving && passed >= 2)
		} else {
			overtaken = handed
		}
		if overtaken && last != nil {
			for len(torn) > 0 && now.Sub(torn[0]) > 1500*time.Millisecond {
				torn = torn[1:]
			}
			torn = append(torn, now)
			newAt = now
			if half != nil && !halved && !keepUp && len(torn) >= 3 {
				keepUp, askedAt = true, time.Time{} // (asked again at once, which is where the size changes)
			}
			if tornRun < 2 {
				tornRun++
				spare = got
				wait()
				continue
			}
		}
		tornRun = 0
		if full {
			verify = false
		} else if gotFB != lastFB {
			verify = true
		}
		lastFB = gotFB
		if len(spans) == 0 {
			spare = got // nothing new: the memory is read into again
			wait()
			continue
		}
		// Where it differs from the picture before, if there was one of
		// the same size: whoever sends it on need look no further.
		known := last != nil && lastW == w && lastH == h
		var areas []proto.Rect
		if known {
			for _, sp := range spans {
				areas = append(areas, proto.Rect{X: 0, Y: sp.From, W: w, H: sp.To - sp.From})
			}
		} else if sized, ok := in.(interface{ setSize(w, h int) }); ok && in != nil {
			sized.setSize(w, h) // the pointer is placed by the size of the picture the client sees
		}
		last, lastW, lastH, spare = got, w, h, nil // a picture given out is never written to again
		s.publishChange(last, w, h, areas, known)
		wait()
	}
	return true // (nobody is watching any more: nothing went wrong)
}

// kmsProbe says, to out, what the display hardware says, and saves a
// picture of each screen it could read in the folder given. It reports
// whether any was saved.
func kmsProbe(out io.Writer, folder string) (saved bool) {
	cards := kms.Cards()
	if len(cards) == 0 {
		fmt.Fprintln(out, "No display devices (/dev/dri is empty).")
		return false
	}
	for _, path := range cards {
		c, err := kms.Open(path)
		if err != nil {
			fmt.Fprintf(out, "%s: %v\n", path, err)
			continue
		}
		planes, err := c.Planes()
		if err != nil {
			fmt.Fprintf(out, "%s: its layers could not be listed: %v\n", path, err)
			c.Close()
			continue
		}
		fmt.Fprintf(out, "%s: %d layers showing something\n", path, len(planes))
		for _, p := range planes {
			fmt.Fprintf(out, "  layer %d on screen %d: picture %d, %dx%d, pixels %q, rows of %d bytes, starting at %d, arrangement %#x, memory handed over: %v\n",
				p.ID, p.CRTC, p.FB, p.Width, p.Height, kms.FormatName(p.Format), p.Pitch, p.Offset, p.Modifier, p.HasHandle)
		}
		if len(planes) > 0 {
			began := time.Now()
			pix, w, h, _, err := c.Grab(planes[0].ID, nil)
			if err != nil {
				fmt.Fprintln(out, "  reading layer", planes[0].ID, "failed:", err)
			} else {
				took := time.Since(began)
				img := image.NewNRGBA(image.Rect(0, 0, w, h))
				for i := 0; i < w*h; i++ {
					img.Pix[i*4], img.Pix[i*4+1], img.Pix[i*4+2], img.Pix[i*4+3] = pix[i*4+2], pix[i*4+1], pix[i*4], 255
				}
				name := filepath.Join(folder, "deskbridge-screen-"+filepath.Base(path)+".png")
				f, err := os.Create(name)
				if err == nil {
					err = png.Encode(f, img)
					f.Close()
				}
				if err != nil {
					fmt.Fprintln(out, "  the picture was read (", took.Round(time.Millisecond), ") but could not be saved:", err)
				} else {
					// And again, now that the memory is in view: this is
					// what each picture costs while a client watches.
					again := time.Now()
					for i := 0; i < 10; i++ {
						pix, _, _, _, _ = c.Grab(planes[0].ID, pix)
					}
					fmt.Fprintf(out, "  ten more reads took %v each.\n", (time.Since(again) / 10).Round(time.Millisecond/10))
					// At half size; and when nothing has changed, which is
					// what a still screen costs if it is read at all.
					var small, spare []byte
					again = time.Now()
					for i := 0; i < 10; i++ {
						small, _, _, _, _, _ = c.GrabChanged(planes[0].ID, small, kms.Read{Half: true, Full: true})
					}
					fmt.Fprintf(out, "  at half size: %v each.\n", (time.Since(again) / 10).Round(time.Millisecond/10))
					again, moved := time.Now(), 0
					for i := 0; i < 10; i++ {
						var spans []kms.Span
						spare, _, _, _, spans, _ = c.GrabChanged(planes[0].ID, spare, kms.Read{Prev: pix, Phase: i})
						moved += len(spans)
					}
					fmt.Fprintf(out, "  looking only for what changed: %v each (%d changed parts seen in ten looks).\n", (time.Since(again) / 10).Round(time.Millisecond/10), moved)
					// Whether the screen says when it refreshes.
					again = time.Now()
					var werr error
					for i := 0; i < 10 && werr == nil; i++ {
						werr = c.WaitRefresh(planes[0].CRTC)
					}
					if werr != nil {
						fmt.Fprintln(out, "  the screen will not say when it refreshes:", werr)
					} else {
						fmt.Fprintf(out, "  the screen refreshes every %v.\n", (time.Since(again) / 10).Round(time.Millisecond/10))
					}
					saved = true
					fmt.Fprintf(out, "  the %dx%d picture was read in %v and saved as %s: it should be what the screen shows.\n", w, h, took.Round(time.Millisecond), name)
				}
			}
		}
		c.Close()
	}
	return saved
}
