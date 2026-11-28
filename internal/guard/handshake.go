package guard

import (
	"crypto/tls"
	"errors"
	"log"
	"net"
	"time"

	"deskbridge/internal/proto"
)

// ErrShutOut means the connection was turned away without being looked at.
var ErrShutOut = errors.New("turned away: too many wrong passwords, or too many attempts at once")

// Source is the address a connection is counted against: its host, without
// the port.
func Source(nc net.Conn) string {
	remote := nc.RemoteAddr().String()
	if h, _, err := net.SplitHostPort(remote); err == nil {
		return h
	}
	return remote
}

// Handshake checks a new connection's password as proto.ServerHandshake
// does, with the limits on guessing applied, and writes what happens to
// the log. On any error the connection should be closed.
func (g *Guard) Handshake(nc net.Conn, cfg *tls.Config, key []byte) (*tls.Conn, string, error) {
	who := Source(nc)
	ok, delay, remaining := g.Begin(who, time.Now())
	if !ok {
		if remaining > 0 {
			// Said once when it was shut out; not again for every knock.
			return nil, "", ErrShutOut
		}
		log.Printf("%s: turned away: too many attempts at once", who)
		return nil, "", ErrShutOut
	}
	if delay > 0 {
		time.Sleep(delay)
	}
	tc, role, err := proto.ServerHandshake(nc, cfg, key)
	wrong := errors.Is(err, proto.ErrAuth)
	banned, failures := g.Done(who, time.Now(), err == nil, wrong)
	switch {
	case banned > 0:
		log.Printf("%s: wrong password, %d times in the last %s: shut out for %s", who, failures, window, banned)
	case wrong:
		log.Printf("%s: wrong password (%d in the last %s)", who, failures, window)
	case err != nil:
		log.Printf("%s: connection dropped before the password was checked (%v)", who, err)
	}
	return tc, role, err
}
