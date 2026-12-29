// Package relay lets two PCs that can only make outgoing connections reach
// each other across the internet.
//
// A relay runs somewhere both can reach (see cmd/deskbridge-relay). Each
// Deskbridge server keeps one quiet connection open to it, saying "I am the
// PC with this ID". A client asks the relay for that ID; the relay tells
// the server, the server makes a second outgoing connection for the
// session, and the relay passes bytes between the two.
//
// The relay never sees inside a session: what it carries is Deskbridge's
// own encrypted connection, password check included, exactly as on a local
// network. The relay key only decides who may use the relay at all.
//
// Everything travels as WebSocket over HTTPS, so it passes wherever web
// traffic does, and can be hosted behind an ordinary web front door.
package relay

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"deskbridge/internal/ws"
)

const (
	keyHeader = "X-Deskbridge-Relay-Key"

	// MinKey is the shortest relay key accepted.
	MinKey = 16

	listenIdle  = 90 * time.Second // a waiting server pings every 25 seconds
	sessionIdle = 2 * time.Minute  // both ends of a session exchange pings every few seconds
	acceptWait  = 15 * time.Second // how long a server has to pick up a caller

	maxListeners = 200
	// A client's session may be several connections side by side (see
	// internal/bundle), each of which counts.
	maxSessions = 600
)

// ValidID reports whether id is a well-formed server ID: 32 hex digits.
func ValidID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// NewID makes a server ID.
func NewID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// Server is a relay. Use it as an http.Handler.
type Server struct {
	key []byte
	// Log, if set, is told about comings and goings.
	Log func(format string, args ...any)

	mu        sync.Mutex
	listeners map[string]*ws.Conn      // server ID -> its waiting connection
	pending   map[string]chan *ws.Conn // token -> where the server's session connection is handed over
	arriving  map[string]chan struct{} // server ID -> closed once a server that is just now connecting is on the books
	sessions  int

	// UDP, if set, is where this relay's UDP hop is to be found (a name
	// or address and a port: see internal/hop). Servers are told when
	// they connect. Set before the relay starts serving.
	UDP string
	// Extra, if set, adds lines to Status (the version, how the host is
	// treating the relay).
	Extra func() string
	// Update, if set, is how the relay is told to update itself (see
	// internal/selfupdate): to the given version, or with none to the
	// newest for its channel. It returns at once, with a line saying what
	// it has set about doing.
	Update func(version string) string

	live    map[*ws.Conn]struct{} // every connection open, for Shutdown
	down    bool
	began   time.Time
	carried atomic.Int64 // bytes passed between the ends of sessions, since it began
	served  atomic.Int64 // sessions carried, since it began
}

// NewServer makes a relay that admits whoever knows key.
func NewServer(key string) *Server {
	return &Server{key: []byte(key), listeners: map[string]*ws.Conn{}, pending: map[string]chan *ws.Conn{},
		live: map[*ws.Conn]struct{}{}, began: time.Now()}
}

// track notes a connection as open, for Shutdown, and returns what to
// call when it has closed. A relay shutting down takes no more.
func (s *Server) track(c *ws.Conn) (forget func()) {
	s.mu.Lock()
	if s.down {
		s.mu.Unlock()
		c.Close()
		return func() {}
	}
	s.live[c] = struct{}{}
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		delete(s.live, c)
		s.mu.Unlock()
	}
}

// Shutdown closes every connection, saying goodbye on each, so that both
// ends of every session and every waiting server learn at once that the
// relay is going (and start again with whatever takes its place) and are
// not left to find out by hearing nothing. It reports how many it closed.
func (s *Server) Shutdown() int {
	s.mu.Lock()
	s.down = true
	all := make([]*ws.Conn, 0, len(s.live))
	for c := range s.live {
		all = append(all, c)
	}
	s.mu.Unlock()
	for _, c := range all {
		c.Close()
	}
	return len(all)
}

// Status describes the relay, a line to a fact: for a client's diagnostics.
func (s *Server) Status() string {
	s.mu.Lock()
	listeners, sessions := len(s.listeners), s.sessions
	s.mu.Unlock()
	text := fmt.Sprintf("up %d\nwaiting %d\nsessions %d\nserved %d\ncarried %d\n",
		int(time.Since(s.began).Seconds()), listeners, sessions, s.served.Load(), s.carried.Load())
	if s.UDP != "" {
		text += "udp " + s.UDP + "\n"
	}
	if s.Extra != nil {
		text += s.Extra()
	}
	return text
}

func (s *Server) logf(format string, args ...any) {
	if s.Log != nil {
		s.Log(format, args...)
	}
}

func (s *Server) admit(w http.ResponseWriter, r *http.Request) bool {
	if subtle.ConstantTimeCompare([]byte(r.Header.Get(keyHeader)), s.key) == 1 {
		return true
	}
	time.Sleep(500 * time.Millisecond) // slow down guessing
	http.Error(w, "the relay key is wrong", http.StatusForbidden)
	return false
}

// caller is the address a request came from, as far as it can be known
// behind a web front door.
func caller(r *http.Request) string {
	// The front door adds the address it saw to the end of this header.
	// Anything before that was supplied by the caller and proves nothing,
	// and servers count wrong passwords against this address.
	if f := r.Header.Get("X-Forwarded-For"); f != "" {
		parts := strings.Split(f, ",")
		if ip := net.ParseIP(strings.TrimSpace(parts[len(parts)-1])); ip != nil {
			return ip.String()
		}
	}
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return h
	}
	return "unknown"
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/":
		io.WriteString(w, "Deskbridge relay. Nothing to see here: Deskbridge servers and clients connect to this address.\n")
	case "/v1/status":
		if s.admit(w, r) {
			io.WriteString(w, s.Status())
		}
	case "/v1/update":
		switch {
		case !s.admit(w, r):
		case r.Method != http.MethodPost:
			http.Error(w, "ask with POST", http.StatusMethodNotAllowed)
		case s.Update == nil:
			http.Error(w, "this relay cannot update itself", http.StatusNotImplemented)
		default:
			io.WriteString(w, s.Update(r.URL.Query().Get("version"))+"\n")
		}
	case "/v1/listen":
		s.listen(w, r)
	case "/v1/connect":
		s.connect(w, r)
	case "/v1/accept":
		s.accept(w, r)
	default:
		http.NotFound(w, r)
	}
}

// listen is a server announcing itself and waiting for callers.
func (s *Server) listen(w http.ResponseWriter, r *http.Request) {
	if !s.admit(w, r) {
		return
	}
	id := r.URL.Query().Get("id")
	if !ValidID(id) {
		http.Error(w, "that is not a server ID", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	_, known := s.listeners[id]
	full := !known && len(s.listeners) >= maxListeners
	// The server hears that it is connected a moment before it is on the
	// books here. A caller that comes in that moment (a client that was
	// only waiting for the server to be back) waits for it, and is not
	// told the PC is not there.
	here := make(chan struct{})
	if !full {
		if s.arriving == nil {
			s.arriving = map[string]chan struct{}{}
		}
		s.arriving[id] = here
	}
	s.mu.Unlock()
	if full {
		http.Error(w, "the relay is serving as many PCs as it can", http.StatusServiceUnavailable)
		return
	}
	arrived := func() {
		s.mu.Lock()
		if s.arriving[id] == here {
			delete(s.arriving, id)
		}
		s.mu.Unlock()
		close(here)
	}
	c, err := ws.Accept(w, r)
	if err != nil {
		arrived()
		return
	}
	defer s.track(c)()
	c.Idle = listenIdle
	s.mu.Lock()
	old := s.listeners[id]
	s.listeners[id] = c
	s.mu.Unlock()
	arrived()
	if old != nil {
		old.Close() // the same PC connecting afresh
	}
	s.logf("%s: waiting for callers (from %s)", id[:8], caller(r))
	if s.UDP != "" {
		// Where the UDP hop is. (A server from before there was one
		// passes over any line it does not know.)
		c.SetWriteDeadline(time.Now().Add(10 * time.Second))
		fmt.Fprintf(c, "udp %s\n", s.UDP)
		c.SetWriteDeadline(time.Time{})
	}
	io.Copy(io.Discard, c) // nothing is expected; this ends when it goes away
	c.Close()
	s.mu.Lock()
	if s.listeners[id] == c {
		delete(s.listeners, id)
	}
	s.mu.Unlock()
	s.logf("%s: gone", id[:8])
}

// connect is a client asking for a server.
func (s *Server) connect(w http.ResponseWriter, r *http.Request) {
	if !s.admit(w, r) {
		return
	}
	id := r.URL.Query().Get("id")
	if !ValidID(id) {
		http.Error(w, "that is not a server ID", http.StatusBadRequest)
		return
	}
	token := NewID()
	arrival := make(chan *ws.Conn, 1)
	s.mu.Lock()
	if coming := s.arriving[id]; s.listeners[id] == nil && coming != nil {
		// That PC is connecting this instant: give it its moment.
		s.mu.Unlock()
		select {
		case <-coming:
		case <-time.After(2 * time.Second):
		}
		s.mu.Lock()
	}
	target := s.listeners[id]
	full := s.sessions >= maxSessions
	if target != nil && !full {
		s.pending[token] = arrival
		s.sessions++
	}
	s.mu.Unlock()
	if target == nil {
		http.Error(w, "that PC is not connected to the relay", http.StatusNotFound)
		return
	}
	if full {
		http.Error(w, "the relay is carrying as many sessions as it can", http.StatusServiceUnavailable)
		return
	}
	defer func() {
		s.mu.Lock()
		s.sessions--
		s.mu.Unlock()
	}()
	giveUp := func() {
		s.mu.Lock()
		delete(s.pending, token)
		s.mu.Unlock()
	}
	client, err := ws.Accept(w, r)
	if err != nil {
		giveUp()
		return
	}
	defer s.track(client)()
	from := caller(r)
	target.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, err = fmt.Fprintf(target, "incoming %s %s\n", token, from)
	target.SetWriteDeadline(time.Time{})
	if err != nil {
		giveUp()
		client.Close()
		return
	}
	var server *ws.Conn
	select {
	case server = <-arrival:
	case <-time.After(acceptWait):
		s.mu.Lock()
		_, waiting := s.pending[token]
		delete(s.pending, token)
		s.mu.Unlock()
		if waiting {
			client.Close()
			s.logf("%s: did not pick up a caller from %s", id[:8], from)
			return
		}
		server = <-arrival // it arrived at the last moment
	}
	if server == nil {
		client.Close()
		return
	}
	defer s.track(server)()
	s.logf("%s: session with %s begins", id[:8], from)
	s.served.Add(1)
	client.Idle, server.Idle = sessionIdle, sessionIdle
	done := make(chan struct{}, 2)
	pass := func(to, from *ws.Conn) {
		carry(to, from, &s.carried)
		done <- struct{}{}
	}
	go pass(server, client)
	go pass(client, server)
	<-done
	client.Close()
	server.Close()
	<-done
	s.logf("%s: session with %s ends", id[:8], from)
}

// carry passes what arrives at one end of a session to the other until
// either fails. Small things that have arrived together (key presses,
// acknowledgements, a run of little messages) go on in one piece, not one
// write each.
func carry(to, from *ws.Conn, count *atomic.Int64) {
	buf := make([]byte, 64<<10)
	for {
		n, err := from.Read(buf)
		// More already here, and room for it: take it along. (Only when
		// a whole frame's start is to hand, so this does not wait.)
		for err == nil && n < len(buf)/2 && from.Buffered() >= 16 {
			var more int
			more, err = from.Read(buf[n:])
			n += more
		}
		if n > 0 {
			if _, werr := to.Write(buf[:n]); werr != nil {
				return
			}
			count.Add(int64(n))
		}
		if err != nil {
			return
		}
	}
}

// accept is a server's second connection, picking up a caller it was told
// about.
func (s *Server) accept(w http.ResponseWriter, r *http.Request) {
	if !s.admit(w, r) {
		return
	}
	token := r.URL.Query().Get("token")
	s.mu.Lock()
	arrival := s.pending[token]
	delete(s.pending, token)
	s.mu.Unlock()
	if arrival == nil {
		http.Error(w, "that caller is no longer waiting", http.StatusNotFound)
		return
	}
	c, err := ws.Accept(w, r)
	if err != nil {
		// Nothing arrives, and the caller is dropped when its wait runs
		// out; hand over a dead connection so that is immediate.
		close(arrival)
		return
	}
	arrival <- c
}
