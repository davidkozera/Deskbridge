package motion

import (
	"testing"
	"time"

	"deskbridge/internal/proto"
)

// fakeEncoders stands in for the encoders: one takes `warm` to start, and
// the one before carries on meanwhile.
type fakeEncoders struct {
	now            *time.Time
	warm           time.Duration
	have, starting proto.Rect
	readyAt        time.Time
	started        int
	broken         bool
}

func (f *fakeEncoders) ask(part proto.Rect) (proto.Rect, bool) {
	if f.broken {
		return proto.Rect{}, false
	}
	if f.starting.W > 0 && !f.now.Before(f.readyAt) {
		if f.starting == part {
			f.have = f.starting
		}
		f.starting = proto.Rect{}
	}
	if f.have != part && f.starting.W == 0 {
		f.starting, f.readyAt = part, f.now.Add(f.warm)
		f.started++
	}
	return f.have, f.have.W > 0
}

type run struct {
	t    *testing.T
	p    Policy
	enc  fakeEncoders
	now  time.Time
	w, h int
	o    Options
	log  []string
	last Decision
}

func newRun(t *testing.T, w, h int) *run {
	r := &run{t: t, now: time.Now(), w: w, h: h}
	r.enc = fakeEncoders{now: &r.now, warm: 250 * time.Millisecond}
	r.o = Options{Tile: 64, Least: 256, Partial: true, Note: func(f string, a ...any) { r.log = append(r.log, f) }}
	r.p.Size(w, h, 64)
	return r
}

// play runs frames at 60 a second for a while with the given areas
// changing `fps` times a second; it returns how many frames went each way.
func (r *run) play(length time.Duration, fps int, rects ...proto.Rect) (tiles, video, leave int) {
	frames := int(length * 60 / time.Second)
	for i := 0; i < frames; i++ {
		r.now = r.now.Add(time.Second / 60)
		var changed []proto.Rect
		if i*fps/60 != (i-1)*fps/60 {
			changed = rects
		}
		r.last = r.p.Step(r.now, changed, nil, r.w, r.h, r.o, r.enc.ask)
		switch r.last {
		case Tiles:
			tiles++
		case Video:
			video++
		case Leave:
			leave++
		}
	}
	return
}

var film = proto.Rect{X: 640, Y: 320, W: 1280, H: 704}

func TestFilmInAWindow(t *testing.T) {
	r := newRun(t, 3840, 2160)
	tiles, video, _ := r.play(2*time.Second, 24, film)
	if video == 0 || !r.p.Active {
		t.Fatal("a film playing for two seconds never became video")
	}
	if tiles > 60 {
		t.Errorf("it took %d frames (of 60 a second) to start video", tiles)
	}
	if want := (proto.Rect{X: 640, Y: 320, W: 1280, H: 704}); r.p.Part() != want {
		t.Errorf("the video covers %v, not the film's %v", r.p.Part(), want)
	}
	if r.enc.started != 1 {
		t.Errorf("%d encoders were started for one film", r.enc.started)
	}
	// The film is paused: video ends, once.
	_, video, leave := r.play(time.Second, 0)
	if leave != 1 || r.p.Active {
		t.Errorf("after the film stopped: left video %d times, still on: %v", leave, r.p.Active)
	}
	if video > 30 {
		t.Errorf("video went on for %d frames after the film stopped", video)
	}
	// It plays again: the encoder is still there, so only the wait.
	tiles, _, _ = r.play(time.Second, 24, film)
	if !r.p.Active || tiles > 45 || r.enc.started != 1 {
		t.Errorf("playing again: on %v after %d frames, %d encoders started in all", r.p.Active, tiles, r.enc.started)
	}
}

func TestBurstsAndSmallThingsStayTiles(t *testing.T) {
	r := newRun(t, 1920, 1080)
	// A window opening: a quarter of a second of everything changing.
	if _, video, _ := r.play(250*time.Millisecond, 60, proto.Rect{W: 1920, H: 1080}); video != 0 {
		t.Error("a window opening became video")
	}
	r.play(time.Second, 0)
	// A small animation (a spinner) for a long time.
	if _, video, _ := r.play(3*time.Second, 30, proto.Rect{X: 900, Y: 500, W: 128, H: 128}); video != 0 {
		t.Error("a spinner became video")
	}
}

func TestWidensAndNarrows(t *testing.T) {
	r := newRun(t, 3840, 2160)
	r.play(2*time.Second, 30, film)
	if !r.p.Active {
		t.Fatal("no video")
	}
	// A second film starts beside it.
	other := proto.Rect{X: 2240, Y: 320, W: 1280, H: 704}
	_, _, leave := r.play(2*time.Second, 30, film, other)
	if want := Union(film, other); r.p.Part() != want {
		t.Fatalf("with two films the video covers %v, want %v", r.p.Part(), want)
	}
	if leave != 0 {
		t.Error("video was interrupted to widen it; the old encoder should have carried on")
	}
	// The second stops. Not at once, but in time, the video narrows again.
	r.play(2*time.Second, 30, film)
	if r.p.Part() == film {
		t.Error("the video narrowed within two seconds; it should wait to be sure")
	}
	_, _, leave = r.play(12*time.Second, 30, film)
	if r.p.Part() != film || !r.p.Active || leave != 0 {
		t.Errorf("after the second film stopped the video covers %v (on %v, interrupted %d times)", r.p.Part(), r.p.Active, leave)
	}
	if r.enc.started != 3 {
		t.Errorf("%d encoders started; three were needed", r.enc.started)
	}
}

func TestMostOfTheScreenIsAllOfIt(t *testing.T) {
	r := newRun(t, 1920, 1080)
	r.play(2*time.Second, 60, proto.Rect{X: 0, Y: 64, W: 1920, H: 960}) // scrolling a page
	if r.p.Part() != Whole(1920, 1080) {
		t.Errorf("nearly the whole screen moving should be video of all of it, not %v", r.p.Part())
	}
}

func TestClientThatCannotPlaceVideo(t *testing.T) {
	r := newRun(t, 3840, 2160)
	r.o.Partial = false
	r.play(2*time.Second, 30, film)
	if !r.p.Active || r.p.Part() != Whole(3840, 2160) {
		t.Errorf("for a client that cannot place video it must cover everything: on %v, part %v", r.p.Active, r.p.Part())
	}
}

func TestSlowLinkStartsSooner(t *testing.T) {
	quick, slow := newRun(t, 1920, 1080), newRun(t, 1920, 1080)
	slow.o.Limited = true
	slow.enc.warm, quick.enc.warm = 0, 0
	small := proto.Rect{X: 0, Y: 0, W: 512, H: 320} // 8% of the screen
	if _, video, _ := quick.play(2*time.Second, 30, small); video != 0 {
		t.Error("on a quick link 8% of the screen moving should stay tiles")
	}
	tiles, video, _ := slow.play(2*time.Second, 30, small)
	if video == 0 || tiles > 30 {
		t.Errorf("on a slow link it should become video quickly: %d frames of tiles, %d of video", tiles, video)
	}
}

func TestEncoderLostAndFresh(t *testing.T) {
	r := newRun(t, 1920, 1080)
	whole := proto.Rect{W: 1920, H: 1080}
	r.play(2*time.Second, 30, whole)
	if !r.p.Active {
		t.Fatal("no video")
	}
	r.enc.broken = true
	if _, _, leave := r.play(100*time.Millisecond, 30, whole); leave != 1 || r.p.Active {
		t.Errorf("with no encoder video must end, once (ended %d times)", leave)
	}
	r.enc.broken = false
	r.play(2*time.Second, 30, whole)
	if !r.p.Active {
		t.Fatal("video did not come back with the encoder")
	}
	r.p.Fresh()
	if r.p.Active || r.p.Heavy() {
		t.Error("after a fresh start video should be off")
	}
	if d := r.p.Stop(); d != Tiles {
		t.Error("stopping what is not on should be nothing")
	}
}
