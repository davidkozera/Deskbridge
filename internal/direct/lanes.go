package direct

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go/qlog"
	"github.com/quic-go/quic-go/qlogwriter"

	"deskbridge/internal/proto"
)

// Lanes on a direct connection (see proto's lanes.go for what they are
// for). The client opens them; the server takes up the ones that reach it
// and says which; only then does the client send on them. Until an end
// knows the other is reading a lane, what would go on it goes down the
// main stream, so nothing can be sent into the void.

var lanesWanted = []byte{proto.LaneSound, proto.LaneLight, proto.LaneBulk}

type laneConn interface {
	OpenLane(id byte) (io.ReadWriteCloser, error)
	AcceptLane(ctx context.Context) (byte, io.ReadWriteCloser, error)
}

// HasLanes reports whether a connection is one that can carry lanes.
func HasLanes(nc net.Conn) bool {
	_, ok := nc.(laneConn)
	return ok
}

// OpenLanes is the client's first half: straight after the direct
// connection is made (before or after the password is given, it does not
// matter) it opens the lanes. It returns them for JoinLanes.
func OpenLanes(nc net.Conn) (map[byte]io.ReadWriteCloser, error) {
	lc, ok := nc.(laneConn)
	if !ok {
		return nil, errors.New("not a connection that carries lanes")
	}
	opened := map[byte]io.ReadWriteCloser{}
	for _, id := range lanesWanted {
		rw, err := lc.OpenLane(id)
		if err != nil {
			for _, o := range opened {
				o.Close()
			}
			return nil, err
		}
		opened[id] = rw
	}
	return opened, nil
}

// JoinLanes is the client's second half, once the password has been
// given: the lanes are added to the connection, and the server's first
// message, which says which of them it took up, is waited for. Nothing
// else may have been read from pc yet.
func JoinLanes(pc *proto.Conn, opened map[byte]io.ReadWriteCloser, wait time.Duration) error {
	for id, rw := range opened {
		pc.AddLane(id, rw, false)
	}
	timer := time.AfterFunc(wait, func() { pc.Close() })
	t, p, err := pc.Read()
	if !timer.Stop() && err == nil {
		err = errors.New("timed out")
	}
	if err != nil {
		return fmt.Errorf("the server did not say which lanes it took up: %w", err)
	}
	if t != proto.MsgLanes {
		return fmt.Errorf("the server's first message was of type %d, not its lanes", t)
	}
	for _, id := range p {
		pc.UseLane(id)
	}
	return nil
}

// TakeLanes is the server's part, once the client has given the password
// and before anything else is sent: it takes up the lanes the client has
// opened (they are usually all there already; it waits a short while if
// not), adds them to the connection, and tells the client which. A client
// that opens none, as one from before lanes does, is told "none" and
// carries on down the one stream.
func TakeLanes(pc *proto.Conn, nc net.Conn) []byte {
	lc, ok := nc.(laneConn)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	var ids []byte
	for len(ids) < len(lanesWanted) {
		id, rw, err := lc.AcceptLane(ctx)
		if err != nil {
			break
		}
		wanted := false
		for _, w := range lanesWanted {
			wanted = wanted || w == id
		}
		for _, have := range ids {
			wanted = wanted && have != id
		}
		if !wanted {
			rw.Close()
			continue
		}
		pc.AddLane(id, rw, true)
		ids = append(ids, id)
	}
	pc.Send(proto.MsgLanes, true, ids)
	return ids
}

// Stats counts what a direct connection's packets are doing, for the
// record (see internal/recorder): how many were sent, how many of those
// were lost, and what the connection reckons its round trip and its
// allowance to be. It is filled in by the QUIC library as it goes.
type Stats struct {
	sent, lost atomic.Int64
	rtt        atomic.Int64 // the smoothed round trip, in nanoseconds
	window     atomic.Int64 // how many bytes may be on their way at once
}

// Read returns the counts so far.
func (s *Stats) Read() (sent, lost int64, roundTrip time.Duration, window int) {
	if s == nil {
		return
	}
	return s.sent.Load(), s.lost.Load(), time.Duration(s.rtt.Load()), int(s.window.Load())
}

// AddProducer and SupportsSchemas make Stats something the QUIC library
// will report to.
func (s *Stats) AddProducer() qlogwriter.Recorder { return statsRecorder{s} }
func (s *Stats) SupportsSchemas(string) bool      { return true }

type statsRecorder struct{ s *Stats }

func (r statsRecorder) Close() error { return nil }

func (r statsRecorder) RecordEvent(e qlogwriter.Event) {
	switch e := e.(type) {
	case qlog.PacketSent:
		r.s.sent.Add(1)
	case qlog.PacketLost:
		r.s.lost.Add(1)
	case qlog.MetricsUpdated:
		if e.SmoothedRTT > 0 {
			r.s.rtt.Store(int64(e.SmoothedRTT))
		}
		if e.CongestionWindow > 0 {
			r.s.window.Store(int64(e.CongestionWindow))
		}
	}
}
