package proto

import (
	"bufio"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// Lanes.
//
// A connection is one stream: everything sent arrives in the order it was
// sent. That is what the picture needs, but it also means that one lost
// packet holds up everything behind it until it has been sent again:
// sound stutters because a piece of picture went missing, and a large
// file being copied stands in the picture's way.
//
// A direct connection across the internet (see internal/direct) can carry
// several streams side by side, each in order within itself and none
// waiting for another. The kinds of message that do not depend on the
// picture's order each get one, a lane:
//
//   - sound;
//   - the small things that should never wait: the answers to "are you
//     there?", the pointer's shape and place, the link's measurements;
//   - copy and paste, files above all.
//
// Everything else stays on the main stream, in order as before. Which
// lane a message takes is decided by its type alone (LaneOf), the same at
// both ends, so nothing else in the program needs to know lanes exist.
// On a connection without them (the local network, the relay) everything
// goes down the one stream, as it always has.

const (
	LaneMain  = 0
	LaneSound = 1
	LaneLight = 2
	LaneBulk  = 3
	laneCount = 4
)

// LaneOf says which lane a message of type t takes when there is one.
func LaneOf(t byte) byte {
	switch t {
	case MsgAudioFmt, MsgAudio, MsgAudioAAC:
		return LaneSound
	case MsgPing, MsgPong, MsgCursor, MsgPointer, MsgLinkInfo, MsgPad:
		return LaneLight
	}
	if IsClipMsg(t) {
		return LaneBulk
	}
	return LaneMain
}

type lane struct {
	rw   io.ReadWriteCloser
	mu   sync.Mutex
	w    *bufio.Writer
	send atomic.Bool // messages of its kinds are sent on it (they are always read from it)
}

func (l *lane) write(hdr []byte, parts [][]byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if d, ok := l.rw.(interface{ SetWriteDeadline(time.Time) error }); ok {
		d.SetWriteDeadline(time.Now().Add(15 * time.Second))
	}
	if _, err := l.w.Write(hdr); err != nil {
		return err
	}
	for _, p := range parts {
		if _, err := l.w.Write(p); err != nil {
			return err
		}
	}
	return l.w.Flush() // nothing on a lane waits to be sent with something else
}

type inMsg struct {
	t   byte
	p   []byte
	err error
}

// AddLane gives the connection a lane: another stream to the same peer,
// carrying the kinds of message LaneOf gives that number. Messages are
// read from it from now on. They are sent on it only once send is true or
// UseLane is called, until when they go down the main stream as before:
// an end must not send on a lane until it knows the other end is reading
// it.
//
// Lanes are added before the first Read, never after.
func (c *Conn) AddLane(id byte, rw io.ReadWriteCloser, send bool) {
	if id == LaneMain || id >= laneCount || c.lanes[id] != nil {
		rw.Close()
		return
	}
	l := &lane{rw: rw, w: bufio.NewWriterSize(rw, 64<<10)}
	l.send.Store(send)
	c.lanes[id] = l
	if c.inbox == nil {
		c.inbox, c.quit = make(chan inMsg, 64), make(chan struct{})
	}
}

// UseLane starts sending on a lane added earlier.
func (c *Conn) UseLane(id byte) {
	if id < laneCount && c.lanes[id] != nil {
		c.lanes[id].send.Store(true)
	}
}

// Lanes lists the lanes the connection has.
func (c *Conn) Lanes() []byte {
	var ids []byte
	for id, l := range c.lanes {
		if l != nil {
			ids = append(ids, byte(id))
		}
	}
	return ids
}

// readLanes is Read for a connection with lanes: each stream is read by a
// goroutine of its own, and their messages are taken as they come. Within
// a lane they keep their order.
func (c *Conn) readLanes() (byte, []byte, error) {
	c.reading.Do(func() {
		pump := func(r io.Reader) {
			for {
				t, p, err := c.readFrom(r)
				select {
				case c.inbox <- inMsg{t, p, err}:
				case <-c.quit:
					return
				}
				if err != nil {
					return
				}
			}
		}
		go pump(c.r)
		for _, l := range c.lanes {
			if l != nil {
				go pump(bufio.NewReaderSize(l.rw, 64<<10))
			}
		}
	})
	if c.dead != nil {
		return 0, nil, c.dead
	}
	select {
	case m := <-c.inbox:
		if m.err != nil {
			c.dead = m.err // one stream gone is the connection gone
		}
		return m.t, m.p, m.err
	case <-c.quit:
		return 0, nil, io.ErrClosedPipe
	}
}
