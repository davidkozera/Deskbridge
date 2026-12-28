// Package bundle makes several connections through the relay act as one,
// so that a session carried by the relay can have lanes (see proto's
// lanes.go) as a direct connection does.
//
// Through the relay a session is one stream of web traffic. Everything in
// it arrives in order, which means one lost packet anywhere between the
// two PCs and the relay holds up all that follows until it has been sent
// again: sound stops because a piece of picture went missing, and the
// answer to a key press waits behind a screenful. Separate connections do
// not wait for one another. So the client makes a few more through the
// relay, one for each lane, and the server treats them and the main one
// as a single connection: sound on its own, the small urgent things on
// their own, copy and paste on its own, and the picture on the main one.
//
// Each extra connection is made exactly as any other is: through the
// relay, with the password proved at each end. What it proves the
// password for is being a lane (proto.RoleLane), and the first thing said
// on it is which bundle it belongs to (a number the client makes up) and
// which lane it is. The server keeps it waiting. The main connection
// comes last (proto.RoleBundle) and names the same bundle; the server
// gathers the lanes kept for it and from there on it is a connection with
// lanes like any other. A lane nobody claims is closed after a short
// while.
package bundle

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"deskbridge/internal/proto"
)

const (
	claimWithin = 30 * time.Second // how long a lane waits for its main connection
	maxWaiting  = 24               // lanes kept waiting at once, over all bundles
	stepWait    = 10 * time.Second // for each short exchange
)

// ID names a bundle.
type ID [16]byte

// ---------- the client's side ----------

// Conn is a bundle as the client holds it: the main connection, password
// already proved, with its lanes ready to be opened. It satisfies what
// internal/direct's OpenLanes and JoinLanes ask of a connection.
type Conn struct {
	net.Conn
	lanes map[byte]io.ReadWriteCloser
}

// OpenLane hands over a lane made earlier.
func (c *Conn) OpenLane(id byte) (io.ReadWriteCloser, error) {
	rw := c.lanes[id]
	if rw == nil {
		return nil, errors.New("no such lane in the bundle")
	}
	delete(c.lanes, id)
	return rw, nil
}

// AcceptLane is the server's part; a client's bundle has none to accept.
func (c *Conn) AcceptLane(context.Context) (byte, io.ReadWriteCloser, error) {
	return 0, nil, errors.New("the client's end opens lanes; it does not accept them")
}

// Close closes the main connection and any lane not yet handed over.
func (c *Conn) Close() error {
	for _, rw := range c.lanes {
		rw.Close()
	}
	return c.Conn.Close()
}

// Open makes a bundle: a lane connection for each of lanes, then the
// main one. connect makes one connection to the server (through the
// relay); key is the password's key. The connections are made one after
// another: a server looks at only so many newcomers from one place at
// once. If any part fails, everything made so far is closed.
func Open(connect func() (net.Conn, error), key []byte, lanes []byte) (*Conn, error) {
	var id ID
	if _, err := rand.Read(id[:]); err != nil {
		return nil, err
	}
	b := &Conn{lanes: map[byte]io.ReadWriteCloser{}}
	fail := func(nc net.Conn, err error) (*Conn, error) {
		if nc != nil {
			nc.Close()
		}
		for _, rw := range b.lanes {
			rw.Close()
		}
		return nil, err
	}
	for _, lane := range lanes {
		nc, err := connect()
		if err != nil {
			return fail(nil, err)
		}
		tc, err := proto.ClientHandshakeAs(nc, key, proto.RoleLane)
		if err != nil {
			return fail(nc, err)
		}
		tc.SetDeadline(time.Now().Add(stepWait))
		if _, err := tc.Write(append(id[:], lane)); err != nil {
			return fail(tc, err)
		}
		// The server says when it has the lane waiting, so that the
		// main connection cannot get there before its lanes.
		var ack [1]byte
		if _, err := io.ReadFull(tc, ack[:]); err != nil || ack[0] != 1 {
			return fail(tc, errors.New("the server did not take the lane"))
		}
		tc.SetDeadline(time.Time{})
		b.lanes[lane] = tc
	}
	nc, err := connect()
	if err != nil {
		return fail(nil, err)
	}
	tc, err := proto.ClientHandshakeAs(nc, key, proto.RoleBundle)
	if err != nil {
		return fail(nc, err)
	}
	tc.SetDeadline(time.Now().Add(stepWait))
	if _, err := tc.Write(id[:]); err != nil {
		return fail(tc, err)
	}
	tc.SetDeadline(time.Time{})
	b.Conn = tc
	return b, nil
}

// ---------- the server's side ----------

// Lot is where a server keeps lanes waiting for their main connections.
type Lot struct {
	mu      sync.Mutex
	waiting map[ID]map[byte]*parked
	count   int
}

type parked struct {
	net.Conn
	once sync.Once
	done chan struct{}
}

// Close closes the lane and lets whoever is keeping its connection go.
func (p *parked) Close() error {
	p.once.Do(func() { close(p.done) })
	return p.Conn.Close()
}

// Park takes a connection that proved the password as a lane, keeps it
// until its main connection claims it, and returns only when the lane is
// finished with (so the caller can go on to close the connection, as it
// would any other). A lane not claimed in time is closed.
func (l *Lot) Park(tc net.Conn) {
	var hello [17]byte
	tc.SetDeadline(time.Now().Add(stepWait))
	if _, err := io.ReadFull(tc, hello[:]); err != nil {
		return
	}
	id, lane := ID(hello[:16]), hello[16]
	if lane == proto.LaneMain || lane > proto.LaneBulk {
		return
	}
	p := &parked{Conn: tc, done: make(chan struct{})}
	l.mu.Lock()
	if l.count >= maxWaiting {
		l.mu.Unlock()
		return
	}
	if l.waiting == nil {
		l.waiting = map[ID]map[byte]*parked{}
	}
	if l.waiting[id] == nil {
		l.waiting[id] = map[byte]*parked{}
	}
	if old := l.waiting[id][lane]; old != nil {
		old.Close() // said twice: the later one stands
		l.count--
	}
	l.waiting[id][lane] = p
	l.count++
	l.mu.Unlock()
	if _, err := tc.Write([]byte{1}); err != nil {
		l.drop(id, lane, p)
		return
	}
	tc.SetDeadline(time.Time{})
	select {
	case <-p.done:
		return
	case <-time.After(claimWithin):
	}
	// Still waiting? Then nobody is coming for it.
	if l.drop(id, lane, p) {
		return
	}
	<-p.done // claimed in the meantime: until the session is done with it
}

// drop takes a lane out of the waiting ones, if it is still there, and
// closes it.
func (l *Lot) drop(id ID, lane byte, p *parked) bool {
	l.mu.Lock()
	still := l.waiting[id][lane] == p
	if still {
		delete(l.waiting[id], lane)
		if len(l.waiting[id]) == 0 {
			delete(l.waiting, id)
		}
		l.count--
	}
	l.mu.Unlock()
	if still {
		p.Close()
	}
	return still
}

// Waiting is how many lanes are being kept.
func (l *Lot) Waiting() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.count
}

// Claim takes a connection that proved the password as a bundle's main
// one, reads which bundle, and returns it together with the lanes kept
// for it: a connection that internal/direct's TakeLanes can take lanes
// from. With no lanes waiting it is still a good connection, just one
// without lanes.
func (l *Lot) Claim(tc net.Conn) (*Taken, error) {
	var id ID
	tc.SetDeadline(time.Now().Add(stepWait))
	if _, err := io.ReadFull(tc, id[:]); err != nil {
		return nil, err
	}
	tc.SetDeadline(time.Time{})
	l.mu.Lock()
	lanes := l.waiting[id]
	delete(l.waiting, id)
	l.count -= len(lanes)
	l.mu.Unlock()
	t := &Taken{Conn: tc}
	for lane, p := range lanes {
		t.ids = append(t.ids, lane)
		t.lanes = append(t.lanes, p)
	}
	return t, nil
}

// Taken is a bundle as the server holds it.
type Taken struct {
	net.Conn
	ids   []byte
	lanes []*parked
}

// AcceptLane hands over the next lane that was kept for the bundle.
func (t *Taken) AcceptLane(context.Context) (byte, io.ReadWriteCloser, error) {
	if len(t.lanes) == 0 {
		return 0, nil, errors.New("no more lanes")
	}
	id, rw := t.ids[0], t.lanes[0]
	t.ids, t.lanes = t.ids[1:], t.lanes[1:]
	return id, rw, nil
}

// OpenLane is the client's part.
func (t *Taken) OpenLane(byte) (io.ReadWriteCloser, error) {
	return nil, errors.New("the server's end accepts lanes; it does not open them")
}

// Close closes the main connection and any lane not handed over.
func (t *Taken) Close() error {
	for _, p := range t.lanes {
		p.Close()
	}
	t.lanes = nil
	return t.Conn.Close()
}
