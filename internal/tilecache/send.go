package tilecache

import (
	"encoding/binary"
	"errors"
	"sync"

	"deskbridge/internal/proto"
)

// Out is one changed area made ready to send: encoded, or found to be
// something the client already holds.
type Out struct {
	Kind byte
	Data []byte
	held bool
	id   uint32
	key  Key
}

// Size is how many bytes it will take to send, near enough.
func (o Out) Size() int {
	if o.held {
		return 13
	}
	return len(o.Data) + 14
}

// Held reports whether the client already holds it, so that it was not
// encoded at all.
func (o Out) Held() bool { return o.held }

// Prepare makes the given areas of a picture (rows stride pixels long)
// ready to send, several at a time; sem limits how many. Areas the client
// already holds are not encoded. s may be nil, for a client that keeps
// nothing: everything is then encoded.
func Prepare(s *Sender, pix []byte, stride int, rects []proto.Rect, quality int, sem chan struct{}) []Out {
	out := make([]Out, len(rects))
	if s != nil {
		s.Begin()
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i, r := range rects {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			o := &out[i]
			if s != nil {
				o.key = Sum(pix, stride, r, quality)
				mu.Lock()
				o.id, o.held = s.Lookup(o.key)
				mu.Unlock()
				if o.held {
					return
				}
			}
			o.Kind, o.Data = proto.EncodeRect(pix, stride, r, quality)
		}()
	}
	wg.Wait()
	return out
}

// Send sends one prepared area: as a reference to what the client holds,
// or as the encoded piece, which the client is told to keep if that is
// worth while. Nothing is flushed.
func Send(s *Sender, c *proto.Conn, r proto.Rect, o Out) error {
	at := make([]byte, 0, 13)
	xy := func(b []byte) []byte {
		b = binary.LittleEndian.AppendUint16(b, uint16(r.X))
		return binary.LittleEndian.AppendUint16(b, uint16(r.Y))
	}
	if o.held {
		if s == nil {
			return errors.New("a held piece with nothing holding it")
		}
		return c.Send(proto.MsgRectUse, false, xy(binary.LittleEndian.AppendUint32(at, o.id)))
	}
	hdr := xy(nil)
	hdr = binary.LittleEndian.AppendUint16(hdr, uint16(r.W))
	hdr = binary.LittleEndian.AppendUint16(hdr, uint16(r.H))
	hdr = append(hdr, o.Kind)
	if s != nil {
		id, drop, keep := s.Store(o.key, len(o.Data))
		if len(drop) > 0 { // never with none: that would mean "forget everything"
			if err := c.Send(proto.MsgCacheDrop, false, EncodeDrop(drop)); err != nil {
				return err
			}
		}
		if keep {
			return c.Send(proto.MsgRectStore, false, binary.LittleEndian.AppendUint32(at, id), hdr, o.Data)
		}
	}
	return c.Send(proto.MsgRect, false, hdr, o.Data)
}

// Forget empties the sender and tells the client to forget everything.
func Forget(s *Sender, c *proto.Conn) error {
	if s == nil {
		return nil
	}
	s.Reset()
	return c.Send(proto.MsgCacheDrop, false, nil)
}

// ParseRect reads a MsgRect payload: where, how big, how encoded, and the data.
func ParseRect(p []byte) (r proto.Rect, enc byte, data []byte, ok bool) {
	if len(p) < 9 {
		return proto.Rect{}, 0, nil, false
	}
	r = proto.Rect{
		X: int(binary.LittleEndian.Uint16(p[0:])), Y: int(binary.LittleEndian.Uint16(p[2:])),
		W: int(binary.LittleEndian.Uint16(p[4:])), H: int(binary.LittleEndian.Uint16(p[6:])),
	}
	return r, p[8], p[9:], true
}

// Stored takes a MsgRectStore payload: it keeps the piece and returns it
// for drawing. ok is false if the message is not sound.
func (c *Store) Stored(p []byte) (r proto.Rect, enc byte, data []byte, ok bool) {
	if len(p) < 13 {
		return proto.Rect{}, 0, nil, false
	}
	id := binary.LittleEndian.Uint32(p)
	if r, enc, data, ok = ParseRect(p[4:]); !ok {
		return
	}
	c.Put(id, Kept{W: r.W, H: r.H, Enc: enc, Data: data}) // if it will not keep it, a later use is simply a miss
	return r, enc, data, true
}

// Use takes a MsgRectUse payload and returns the piece to draw and where.
// ok is false if the client does not hold it, which should not happen:
// the picture then needs sending afresh (MsgRefresh).
func (c *Store) Use(p []byte) (r proto.Rect, enc byte, data []byte, ok bool) {
	if len(p) < 8 {
		return proto.Rect{}, 0, nil, false
	}
	k, held := c.Get(binary.LittleEndian.Uint32(p))
	if !held {
		return proto.Rect{}, 0, nil, false
	}
	r = proto.Rect{X: int(binary.LittleEndian.Uint16(p[4:])), Y: int(binary.LittleEndian.Uint16(p[6:])), W: k.W, H: k.H}
	return r, k.Enc, k.Data, true
}
