// Package resume lets a client that lost its connection carry on where it
// was, instead of being sent the whole screen again.
//
// A client keeps the picture it had when the connection dropped. A server
// keeps, for a minute or two, its own copy of what that client was
// showing, with a note for each tile of the screen of which frame last
// changed it. When the client comes back it says which was the last frame
// it received in full. Every tile changed by a later frame (one the
// client never got, or got only part of) is sent again along with
// whatever has changed on the screen since; everything else the client
// already has, and is not sent.
//
// On a quick network this saves a fraction of a second. On a slow one,
// where a whole screen takes several seconds to cross, it is the
// difference between the picture being right at once and watching it
// fill in.
//
// Resuming is not a way in: a returning client gives its password like
// any other before it may ask.
package resume

import (
	"crypto/rand"
	"sync"
	"time"

	"deskbridge/internal/proto"
)

// Token names one connection's parked picture.
type Token [16]byte

// NewToken makes a token nobody could guess.
func NewToken() (t Token) {
	rand.Read(t[:])
	return
}

// Stamps notes, for each tile of the screen, the number of the frame that
// last changed it. Frames are numbered from 1; a tile nothing has changed
// reads 0.
type Stamps struct {
	w, h, tile, cols, rows int
	at                     []uint32
}

// Size sets the screen's size and the size of a tile, forgetting
// everything if they are not what they were.
func (s *Stamps) Size(w, h, tile int) {
	if w == s.w && h == s.h && tile == s.tile && s.at != nil {
		return
	}
	s.w, s.h, s.tile = w, h, tile
	s.cols, s.rows = (w+tile-1)/tile, (h+tile-1)/tile
	s.at = make([]uint32, s.cols*s.rows)
}

// Mark notes that frame changed the area r.
func (s *Stamps) Mark(r proto.Rect, frame uint32) {
	if s.at == nil || r.W <= 0 || r.H <= 0 {
		return
	}
	for ty := max(r.Y, 0) / s.tile; ty <= (r.Y+r.H-1)/s.tile && ty < s.rows; ty++ {
		for tx := max(r.X, 0) / s.tile; tx <= (r.X+r.W-1)/s.tile && tx < s.cols; tx++ {
			s.at[ty*s.cols+tx] = frame
		}
	}
}

// MarkAll notes that frame changed everything.
func (s *Stamps) MarkAll(frame uint32) {
	for i := range s.at {
		s.at[i] = frame
	}
}

// Spoil alters one byte, in a picture w pixels wide, of every tile that a
// frame later than `frame` changed, so that comparing the picture with the
// screen finds each of those tiles different and sends it again. It
// returns how many tiles that was, and how many tiles there are.
func (s *Stamps) Spoil(pix []byte, frame uint32) (spoiled, tiles int) {
	for i, at := range s.at {
		if at <= frame {
			continue
		}
		tx, ty := i%s.cols, i/s.cols
		if o := (ty*s.tile*s.w + tx*s.tile) * 4; o < len(pix) {
			pix[o] ^= 0xFF
			spoiled++
		}
	}
	return spoiled, len(s.at)
}

// Parked is what a server keeps of a connection that ended, in case its
// client returns.
type Parked struct {
	Token      Token
	Pix        []byte // what the client was showing, as far as the server sent it (BGRA, W pixels wide)
	X, Y, W, H int    // the part of the desktop it is a picture of
	Stamps     Stamps // which frame last changed each tile
	Frames     uint32 // how many frames the connection was sent
	at         time.Time
}

// Lot is where parked pictures wait. They are large, so few are kept and
// none for long.
type Lot struct {
	// Keep is how many may wait at once (the oldest makes way), For is
	// how long each waits. Zero values mean 2 and 90 seconds.
	Keep int
	For  time.Duration
	// Freed, if set, is called (on a goroutine of its own) when a picture
	// has been let go unclaimed, so that its memory can be handed back.
	Freed func()

	mu     sync.Mutex
	parked []*Parked
}

func (l *Lot) limits() (int, time.Duration) {
	keep, wait := l.Keep, l.For
	if keep <= 0 {
		keep = 2
	}
	if wait <= 0 {
		wait = 90 * time.Second
	}
	return keep, wait
}

// Park keeps a picture for its client to come back to.
func (l *Lot) Park(p *Parked) {
	keep, wait := l.limits()
	p.at = time.Now()
	l.mu.Lock()
	l.parked = append(l.parked, p)
	dropped := false
	for len(l.parked) > keep {
		l.parked, dropped = l.parked[1:], true
	}
	l.mu.Unlock()
	if dropped && l.Freed != nil {
		go l.Freed()
	}
	// Whoever is still here when the time is up is let go.
	time.AfterFunc(wait, func() {
		l.mu.Lock()
		gone := false
		for i, q := range l.parked {
			if q == p {
				l.parked, gone = append(l.parked[:i:i], l.parked[i+1:]...), true
				break
			}
		}
		l.mu.Unlock()
		if gone && l.Freed != nil {
			l.Freed()
		}
	})
}

// Take hands over the picture parked under a token, if it is still
// waiting. It can be taken once.
func (l *Lot) Take(t Token) *Parked {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, p := range l.parked {
		if p.Token == t {
			l.parked = append(l.parked[:i:i], l.parked[i+1:]...)
			return p
		}
	}
	return nil
}

// Waiting is how many pictures are parked.
func (l *Lot) Waiting() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.parked)
}

// Ask is a returning client's request: the token it was given, and the
// number of the last frame it received in full.
type Ask struct {
	Token Token
	Frame uint32
}

// Encode is its form in MsgResume.
func (a Ask) Encode() []byte {
	b := append([]byte(nil), a.Token[:]...)
	return append(b, byte(a.Frame), byte(a.Frame>>8), byte(a.Frame>>16), byte(a.Frame>>24))
}

// DecodeAsk reads what Encode wrote.
func DecodeAsk(p []byte) (a Ask, ok bool) {
	if len(p) < 20 {
		return a, false
	}
	copy(a.Token[:], p)
	a.Frame = uint32(p[16]) | uint32(p[17])<<8 | uint32(p[18])<<16 | uint32(p[19])<<24
	return a, true
}

// Fits reports whether a parked picture can serve a client that says it
// received frame `frame` in full and is now to be shown the w×h part of
// the desktop at (x, y).
func (p *Parked) Fits(frame uint32, x, y, w, h int) bool {
	return p != nil && p.X == x && p.Y == y && p.W == w && p.H == h && len(p.Pix) == w*h*4 && frame <= p.Frames
}
