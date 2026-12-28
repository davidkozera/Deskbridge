package relay

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"deskbridge/internal/ws"
)

// A relay code is what the person copies from wherever they set the relay
// up and pastes into Deskbridge: the relay's address and its key in one
// piece, "https://relay.example.net#the-key".

// ParseCode splits a relay code into the relay's address and key.
func ParseCode(code string) (address, key string, err error) {
	code = strings.TrimSpace(code)
	i := strings.LastIndexByte(code, '#')
	if i < 0 {
		return "", "", errors.New("a relay code looks like https://address#key")
	}
	address, key = strings.TrimRight(strings.TrimSpace(code[:i]), "/"), strings.TrimSpace(code[i+1:])
	if err := CheckAddress(address); err != nil {
		return "", "", err
	}
	if len(key) < MinKey || len(key) > 200 || strings.ContainsAny(key, " \t\r\n") {
		return "", "", errors.New("the key in the relay code is not the right shape")
	}
	return address, key, nil
}

// CheckAddress reports whether address is a usable relay address. It must
// be https, so the relay key is never sent in the clear; plain http is
// allowed only to this same PC, for trying things out.
func CheckAddress(address string) error {
	u, err := url.Parse(address)
	if err != nil || u.Host == "" || len(address) > 300 || strings.ContainsAny(address, " \t\r\n|") {
		return errors.New("the relay's address is not a web address")
	}
	if u.Path != "" || u.RawQuery != "" || u.User != nil {
		return errors.New("the relay's address should be just https:// and a name")
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1"):
	default:
		return errors.New("the relay's address must begin with https://")
	}
	return nil
}

var (
	// ErrKey means the relay did not accept the relay key.
	ErrKey = errors.New("the relay did not accept the relay key")
	// ErrAway means the wanted PC is not connected to the relay: it is
	// off, asleep, offline, or not set up to use this relay.
	ErrAway = errors.New("that PC is not connected to the relay")
)

func dial(ctx context.Context, address, key, path string) (*ws.Conn, error) {
	c, err := ws.Dial(ctx, address+path, http.Header{keyHeader: {key}})
	var status *ws.StatusError
	if errors.As(err, &status) {
		switch status.Code {
		case http.StatusForbidden:
			return nil, ErrKey
		case http.StatusNotFound:
			return nil, ErrAway
		}
	}
	return c, err
}

// Connect reaches the server with the given ID through the relay. What
// comes back behaves like a direct connection to that server.
func Connect(ctx context.Context, address, key, id string) (net.Conn, error) {
	c, err := dial(ctx, address, key, "/v1/connect?id="+url.QueryEscape(id))
	if err != nil {
		return nil, err
	}
	go keepUp(c)
	return c, nil
}

// keepUp sends a ping down a session's connection now and then, for as
// long as it lasts. A connection that carries only some kinds of message
// (see internal/bundle) can go a long while with nothing to say, and the
// relay, and the web front door before it, close one they hear nothing
// on.
func keepUp(c *ws.Conn) {
	for {
		time.Sleep(20 * time.Second)
		if c.Ping() != nil {
			return
		}
	}
}

// Status asks the relay how it is: lines of a word and a value (see
// Server.Status), as a map.
func Status(ctx context.Context, address, key string) (map[string]string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", address+"/v1/status", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set(keyHeader, key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusForbidden:
		return nil, ErrKey
	case http.StatusNotFound:
		return nil, ErrNoStatus
	default:
		return nil, errors.New("the relay answered " + resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, line := range strings.Split(string(body), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), " "); ok && len(out) < 40 {
			out[k] = strings.TrimSpace(v)
		}
	}
	return out, nil
}

// Update tells the relay to update itself to a version (see
// Server.Update). What comes back is the relay's own line on what it has
// set about doing. A relay from before it could update itself gives
// ErrCannotUpdate.
func Update(ctx context.Context, address, key, version string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", address+"/v1/update?version="+url.QueryEscape(version), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set(keyHeader, key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	switch resp.StatusCode {
	case http.StatusOK:
		return strings.TrimSpace(string(body)), nil
	case http.StatusForbidden:
		return "", ErrKey
	case http.StatusNotFound, http.StatusNotImplemented, http.StatusMethodNotAllowed:
		return "", ErrCannotUpdate
	}
	return "", errors.New("the relay answered " + resp.Status)
}

// ErrNoStatus means the relay is a version from before it could say how
// it is.
var ErrNoStatus = errors.New("the relay is a version from before it could say how it is")

// ErrCannotUpdate means the relay is a version from before it could
// update itself: it has to be moved to a newer one by hand, once.
var ErrCannotUpdate = errors.New("the relay is too old to update itself")

// Describe puts what a relay said of itself (see Status) into a few lines
// for a person to read. It names no addresses.
func Describe(st map[string]string) string {
	num := func(k string) int64 {
		n, _ := strconv.ParseInt(st[k], 10, 64)
		return n
	}
	var b strings.Builder
	version := st["version"]
	if version == "" {
		version = "not reported"
	}
	up := time.Duration(num("up")) * time.Second
	fmt.Fprintf(&b, "Relay version %s, running for %s (it was last started, or restarted by its host, that long ago).\r\n", version, up.Round(time.Second))
	fmt.Fprintf(&b, "%d PCs waiting to be called; %d connections being carried now; %d carried and %d MB passed since it started.\r\n",
		num("waiting"), num("sessions"), num("served"), num("carried")>>20)
	if _, known := st["periods"]; known {
		if t := num("throttled"); t == 0 {
			b.WriteString("Its host has not held it back for using too much processor.\r\n")
		} else {
			fmt.Fprintf(&b, "Its host has held it back %d times (%d ms in all, of %d periods) for using more processor than it is allowed: if that grows while video plays, give it more.\r\n",
				t, num("throttledms"), num("periods"))
		}
	}
	if st["udp"] != "" {
		b.WriteString("It has a UDP hop to offer.\r\n")
	} else {
		b.WriteString("It has no UDP hop: PCs that cannot reach each other directly go through the relay itself.\r\n")
	}
	if _, here := st["hopsessions"]; here {
		fmt.Fprintf(&b, "The hop runs alongside it: %d connections now, %d MB passed since it started.\r\n", num("hopsessions"), num("hopbytes")>>20)
	}
	return b.String()
}

// How the server's place at the relay has fared, for the record: how many
// times it has been taken up, and where the relay's UDP hop is, if it has
// said. (A process is one server, with one relay.)
var (
	Connects atomic.Int64
	udpHop   atomic.Pointer[string]
)

// UDP is where the relay's UDP hop is (a name or address and a port), or
// empty if the relay has none or has not said.
func UDP() string {
	if p := udpHop.Load(); p != nil {
		return *p
	}
	return ""
}

// addr is the far end of a relayed connection, as the relay reported it.
type addr string

func (a addr) Network() string { return "relay" }
func (a addr) String() string  { return net.JoinHostPort(string(a), "0") }

// Listen keeps a server known to the relay under id until ctx ends, and
// calls serve (on a goroutine of its own) with each connection a client
// makes through it. state is told, in words for the log, how it is going.
// It returns only when ctx ends.
func Listen(ctx context.Context, address, key, id string, serve func(net.Conn), state func(connected bool, note string)) {
	// A relay that goes away is most often one being restarted by its
	// host, and back within the minute: so the first tries come quickly
	// (a client is very likely trying to get back in at the same moment),
	// and only a relay that stays away is asked less and less often.
	tries := 0
	for ctx.Err() == nil {
		began := time.Now()
		err := listenOnce(ctx, address, key, id, serve, state)
		if ctx.Err() != nil {
			return
		}
		empty := ""
		udpHop.Store(&empty)
		state(false, err.Error())
		if time.Since(began) > 30*time.Second {
			tries = 0 // it was working
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(retryIn(tries)):
		}
		tries++
	}
}

// retryIn is how long to wait before the given try (counted from nothing)
// at reaching the relay again: a third of a second, then one, two, three
// and five seconds, five-second tries for the first two minutes or so,
// and then slowly out to one a minute. Each is varied a little, so that
// many servers set adrift at once do not all come back at one instant.
func retryIn(try int) time.Duration {
	var d time.Duration
	switch {
	case try == 0:
		d = 300 * time.Millisecond
	case try <= 3:
		d = time.Duration(try) * time.Second
	case try <= 26:
		d = 5 * time.Second
	default:
		d = min(time.Duration(try-25)*5*time.Second, time.Minute)
	}
	var b [1]byte
	rand.Read(b[:])
	return d + d*time.Duration(b[0])/1024 // up to a quarter more
}

func listenOnce(ctx context.Context, address, key, id string, serve func(net.Conn), state func(bool, string)) error {
	dctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	c, err := dial(dctx, address, key, "/v1/listen?id="+url.QueryEscape(id))
	cancel()
	if err != nil {
		return err
	}
	defer c.Close()
	Connects.Add(1)
	state(true, "")
	c.Idle = listenIdle
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		tick := time.NewTicker(25 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				c.Close()
				return
			case <-stop:
				return
			case <-tick.C:
				// Its answer keeps this end from going Idle, and the
				// ping itself does the same for the relay's end.
				if c.Ping() != nil {
					return
				}
			}
		}
	}()
	lines := bufio.NewScanner(c)
	lines.Buffer(make([]byte, 1024), 1024)
	for lines.Scan() {
		parts := strings.Fields(lines.Text())
		if len(parts) == 2 && parts[0] == "udp" && len(parts[1]) <= 260 {
			if _, _, err := net.SplitHostPort(parts[1]); err == nil {
				udpHop.Store(&parts[1]) // where the relay's UDP hop is (see internal/hop)
			}
			continue
		}
		if len(parts) != 3 || parts[0] != "incoming" || !ValidID(parts[1]) {
			continue
		}
		from := "internet"
		if ip := net.ParseIP(parts[2]); ip != nil {
			from = ip.String()
		}
		go func() {
			actx, cancel := context.WithTimeout(ctx, acceptWait)
			defer cancel()
			s, err := dial(actx, address, key, "/v1/accept?token="+parts[1])
			if err != nil {
				return
			}
			s.Remote = addr(from)
			go keepUp(s)
			serve(s)
		}()
	}
	if err := lines.Err(); err != nil {
		return err
	}
	return errors.New("the relay closed the connection")
}
