package motion

import (
	"time"

	"deskbridge/internal/proto"
)

// Decision is how a frame should be sent.
type Decision int

const (
	Tiles Decision = iota // the ordinary way: the areas that changed
	Video                 // the moving part as video, the rest the ordinary way
	Leave                 // video has just ended: redraw sharply what it drew
)

const (
	enterFraction = 0.20                   // this much of the screen moving (or enterPixels, if that is less)...
	enterPixels   = 500000                 // (a film in a window on a large screen is far less than a fifth of it)
	enterAfter    = 400 * time.Millisecond // ...for this long without a pause starts video
	slowFraction  = 0.06                   // on a slow link, this much...
	slowAfter     = 100 * time.Millisecond // ...for this long: there, tiles cannot keep up with motion at all
	exitFraction  = 0.03                   // less than this much of the video's part changing...
	exitAfter     = 300 * time.Millisecond // ...for this long ends it
	growAfter     = 300 * time.Millisecond // motion outside the video's part for this long widens it
	shrinkAfter   = 3 * time.Second        // motion in less than half of it for this long narrows it
	settleFor     = 10 * time.Second       // and it is not narrowed again sooner than this after any change
)

// Options are what Step needs to know about the connection.
type Options struct {
	Tile    int  // the size of a screen tile
	Least   int  // video's part is no smaller than this each way: encoders refuse tiny pictures
	Partial bool // video may cover only part of the screen (the client can place it)
	Limited bool // the link is slower than a local network
	Note    func(format string, args ...any)
}

// Policy decides, frame by frame, whether motion should be sent as video
// and which part of the screen the video should cover. It asks for an
// encoder through the function Step is given and never waits for one.
//
// Size must be called (it is the Tracker's) before Step.
type Policy struct {
	Tracker
	Active bool // video is on

	heavySince, quietSince time.Time // zero while not in such a run
	growSince, shrinkSince time.Time
	partSince              time.Time  // when the part in use last changed
	target                 proto.Rect // the part that should be video
	part                   proto.Rect // the part that is, while Active
}

// Part is the part of the screen video is covering, while Active.
func (p *Policy) Part() proto.Rect { return p.part }

// Heavy reports whether enough is moving that video may be about to start.
func (p *Policy) Heavy() bool { return !p.heavySince.IsZero() }

// Fresh is for when the whole picture is about to be redrawn the ordinary
// way: video is off, and everything seen is forgotten.
func (p *Policy) Fresh() {
	p.Active = false
	p.heavySince, p.quietSince, p.growSince, p.shrinkSince = time.Time{}, time.Time{}, time.Time{}, time.Time{}
	p.Reset()
}

// Stop is for when video cannot go on (switched off, or the encoder
// failed). It says Leave if video was on, so that what it drew is redrawn.
func (p *Policy) Stop() Decision {
	p.heavySince = time.Time{}
	if p.Active {
		p.Active = false
		return Leave
	}
	return Tiles
}

func (o Options) note(format string, args ...any) {
	if o.Note != nil {
		o.Note(format, args...)
	}
}

// Step takes what changed in the frame captured at now on the w×h screen
// and decides how to send it. waiting, if given, says which tiles are
// changed only because they have not been sent yet, which is not motion.
//
// encoder is asked for an encoder for a part of the screen. It starts one
// if need be and answers at once: ok if there is an encoder to use right
// now, and the part that one is for. That may be a different part from
// the one asked for: an encoder already running can carry on while its
// successor is started. Video begins only with an encoder for exactly the
// part wanted, and ends if there is none to use.
func (p *Policy) Step(now time.Time, rects []proto.Rect, waiting func(tx, ty int) bool, w, h int, o Options,
	encoder func(part proto.Rect) (inUse proto.Rect, ok bool)) Decision {
	p.Add(now, rects, waiting)
	whole := Whole(w, h)
	choose := func(box proto.Rect) proto.Rect {
		if !o.Partial {
			return whole
		}
		return Region(box, w, h, o.Tile, o.Least)
	}

	if !p.Active {
		box, moving, _ := p.Look(now, nil)
		enterAt, wait := min(int(enterFraction*float64(w*h)), enterPixels), enterAfter
		if o.Limited {
			enterAt, wait = min(int(slowFraction*float64(w*h)), enterPixels), slowAfter
		}
		if moving < enterAt {
			p.heavySince = time.Time{}
			return Tiles
		}
		// Something is moving like video does. Get an encoder for the
		// part where it is, and wait to see that it keeps on.
		if part := choose(box); p.heavySince.IsZero() {
			p.heavySince, p.target = now, part
		} else if !Inside(part, p.target) {
			p.target = choose(Union(p.target, part)) // it spread while waiting
		}
		inUse, ok := encoder(p.target)
		if !ok || inUse != p.target || now.Sub(p.heavySince) < wait {
			return Tiles
		}
		p.Active, p.part, p.partSince = true, inUse, now
		p.heavySince, p.quietSince, p.growSince, p.shrinkSince = time.Time{}, time.Time{}, time.Time{}, time.Time{}
		o.note("video: on, %dx%d at %d,%d of a %dx%d screen", inUse.W, inUse.H, inUse.X, inUse.Y, w, h)
		return Video
	}

	// Video is on. Does its part still suit where the motion is?
	part := p.part
	box, moving, outside := p.Look(now, &part)
	if !o.Partial {
		p.target = whole
	} else {
		switch {
		case outside >= enterPixels/4 || outside*4 >= part.W*part.H:
			// A good deal is moving outside it. If that lasts, widen it.
			if p.growSince.IsZero() {
				p.growSince = now
			} else if now.Sub(p.growSince) >= growAfter && p.target == part {
				p.target = choose(Union(part, box))
				o.note("video: widening to %dx%d at %d,%d", p.target.W, p.target.H, p.target.X, p.target.Y)
			}
			p.shrinkSince = time.Time{}
		case moving > 0 && box.W*box.H*2 < part.W*part.H:
			// The motion fills less than half of it. If that lasts, narrow it.
			if p.shrinkSince.IsZero() {
				p.shrinkSince = now
			} else if smaller := choose(box); now.Sub(p.shrinkSince) >= shrinkAfter && now.Sub(p.partSince) >= settleFor &&
				p.target == part && smaller.W*smaller.H*4 < part.W*part.H*3 {
				p.target = smaller
				o.note("video: narrowing to %dx%d at %d,%d", p.target.W, p.target.H, p.target.X, p.target.Y)
			}
			p.growSince = time.Time{}
		default:
			p.growSince, p.shrinkSince = time.Time{}, time.Time{}
			p.target = part // content with what there is (and any change of mind is forgotten)
		}
	}
	inUse, ok := encoder(p.target)
	if !ok {
		p.Active = false
		o.note("video: off (no encoder to use)")
		return Leave
	}
	if inUse != p.part {
		p.part, p.partSince = inUse, now
		p.growSince, p.shrinkSince = time.Time{}, time.Time{}
	}
	// How much of the video's own part changed in this frame?
	inside, _ := Split(rects, p.part)
	if float64(Area(inside)) >= exitFraction*float64(p.part.W*p.part.H) {
		p.quietSince = time.Time{}
	} else if p.quietSince.IsZero() {
		p.quietSince = now
	}
	if !p.quietSince.IsZero() && now.Sub(p.quietSince) >= exitAfter {
		p.Active = false
		o.note("video: off (the motion stopped)")
		return Leave
	}
	return Video
}
