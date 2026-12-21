// Package tilecache lets a server say "draw what I sent you before"
// in place of sending the same piece of screen again.
//
// Much of what a screen shows has been on it before: a menu that opens
// and closes, the button under the pointer lighting up and going dark,
// the window you switched away from and back to. The server gives each
// piece it sends a number and the client keeps the piece as it arrived
// (compressed, so it costs little). When the same pixels are needed again
// the server sends only the number.
//
// The server decides everything: what is kept, under which number, and
// what is forgotten when room runs out. The client does as it is told, so
// the two cannot come to disagree about what is kept. The server keeps
// none of the pixels itself, only a short sum of each piece.
package tilecache

import (
	"container/list"
	"encoding/binary"
	"hash/maphash"

	"deskbridge/internal/proto"
)

const (
	// Room is how many bytes of pieces a client is asked to keep.
	Room = 24 << 20
	// Pieces smaller than this are as quick to send as to refer to;
	// larger than the other are rare and would crowd the rest out.
	smallest, largest = 200, 1 << 20
	mostPieces        = 20000
)

// Key identifies a piece of picture by its pixels and size (and by
// whatever else decides how it is encoded, mixed in as salt).
type Key struct {
	sum  uint64
	w, h uint16
	salt uint16
}

var seed = maphash.MakeSeed()

// Sum makes the key of area r of a picture with rows stride pixels long.
func Sum(pix []byte, stride int, r proto.Rect, salt int) Key {
	var h maphash.Hash
	h.SetSeed(seed)
	for y := r.Y; y < r.Y+r.H; y++ {
		o := (y*stride + r.X) * 4
		h.Write(pix[o : o+r.W*4])
	}
	return Key{h.Sum64(), uint16(r.W), uint16(r.H), uint16(salt)}
}

type piece struct {
	key   Key
	id    uint32
	size  int
	frame uint64 // the frame it was last stored or referred to in
}

// Sender is the server's side: which pieces the client holds.
type Sender struct {
	room   int
	used   int
	byKey  map[Key]*list.Element
	order  *list.List // most lately used first
	free   []uint32
	next   uint32
	frame  uint64
	Hits   int // pieces referred to instead of sent, and
	Saved  int // the bytes that were not sent for it
	Stored int
}

// NewSender makes one for a client asked to keep room bytes.
func NewSender(room int) *Sender {
	return &Sender{room: room, byKey: map[Key]*list.Element{}, order: list.New()}
}

// Begin starts a frame. Pieces referred to or stored in a frame are not
// forgotten to make room for others in the same frame: the client has
// yet to be sent the messages that use them.
func (s *Sender) Begin() { s.frame++ }

// Lookup says under which number the client holds the piece, if it does.
func (s *Sender) Lookup(k Key) (id uint32, ok bool) {
	e := s.byKey[k]
	if e == nil {
		return 0, false
	}
	s.order.MoveToFront(e)
	p := e.Value.(*piece)
	p.frame = s.frame
	s.Hits++
	s.Saved += p.size
	return p.id, true
}

// Store decides whether the client should keep a piece of the given size
// that is about to be sent. If so it returns the number to keep it under
// and the numbers of the pieces to forget to make room, which the client
// must be told before the piece is sent. (There can be numbers to forget
// even when the piece itself turns out not to be kept.)
func (s *Sender) Store(k Key, size int) (id uint32, drop []uint32, ok bool) {
	if size < smallest || size > largest || size > s.room/4 {
		return 0, nil, false
	}
	if _, held := s.byKey[k]; held {
		return 0, nil, false
	}
	for s.used+size > s.room || len(s.byKey) >= mostPieces {
		e := s.order.Back()
		if e == nil || e.Value.(*piece).frame == s.frame {
			// Everything left is in use by this very frame: this piece
			// goes unkept.
			return 0, drop, false
		}
		p := s.order.Remove(e).(*piece)
		delete(s.byKey, p.key)
		s.used -= p.size
		s.free = append(s.free, p.id)
		drop = append(drop, p.id)
	}
	if n := len(s.free); n > 0 {
		id, s.free = s.free[n-1], s.free[:n-1]
	} else {
		id = s.next
		s.next++
	}
	s.byKey[k] = s.order.PushFront(&piece{k, id, size, s.frame})
	s.used += size
	s.Stored++
	return id, drop, true
}

// Reset forgets everything, as the client must be told to (see DropAll).
func (s *Sender) Reset() {
	clear(s.byKey)
	s.order.Init()
	s.used, s.free, s.next = 0, nil, 0
}

// Used is how many bytes the client is holding, and in how many pieces.
func (s *Sender) Used() (bytes, pieces int) { return s.used, len(s.byKey) }

// EncodeDrop is the payload of MsgCacheDrop for the given numbers. With
// none it means "forget everything".
func EncodeDrop(ids []uint32) []byte {
	b := make([]byte, 0, 4*len(ids))
	for _, id := range ids {
		b = binary.LittleEndian.AppendUint32(b, id)
	}
	return b
}

// Kept is one piece as the client holds it.
type Kept struct {
	W, H int
	Enc  byte
	Data []byte
}

// Store is the client's side: the pieces it was told to keep.
type Store struct {
	m    map[uint32]Kept
	used int
}

// Put keeps a piece. It reports false if it would not: the server has
// asked for far more than was agreed, which a sound one never does.
func (c *Store) Put(id uint32, k Kept) bool {
	if c.m == nil {
		c.m = map[uint32]Kept{}
	}
	if old, ok := c.m[id]; ok {
		c.used -= len(old.Data)
		delete(c.m, id)
	}
	if c.used+len(k.Data) > 2*Room || len(c.m) > 2*mostPieces {
		return false
	}
	c.m[id] = k
	c.used += len(k.Data)
	return true
}

// Get returns the piece kept under a number.
func (c *Store) Get(id uint32) (Kept, bool) {
	k, ok := c.m[id]
	return k, ok
}

// Drop carries out a MsgCacheDrop.
func (c *Store) Drop(p []byte) {
	if len(p) < 4 {
		c.m, c.used = nil, 0
		return
	}
	for ; len(p) >= 4; p = p[4:] {
		id := binary.LittleEndian.Uint32(p)
		if old, ok := c.m[id]; ok {
			c.used -= len(old.Data)
			delete(c.m, id)
		}
	}
}

// Used is how many bytes are held, and in how many pieces.
func (c *Store) Used() (bytes, pieces int) { return c.used, len(c.m) }
