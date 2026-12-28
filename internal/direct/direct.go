// Package direct makes a connection straight between a client and a server
// that can each reach the internet but not each other: two PCs behind
// different home routers, say.
//
// Such a pair first meets through the relay (see internal/relay), which
// carries everything between them. That works everywhere but is the long
// way round. Once they are talking, they use that conversation to arrange a
// direct path:
//
//  1. Each opens a UDP socket and asks a public "STUN" server what address
//     that socket has as seen from the internet. (The STUN server learns
//     the PC's public address and nothing else.)
//  2. They tell each other, through the relay, the addresses they found,
//     along with their addresses on their own networks.
//  3. Each sends packets to the other's addresses. A router lets replies in
//     from wherever its own PC has just sent to, so once both have sent,
//     each router takes the other's packets for replies. This is "hole
//     punching". It works with most home routers; where it does not (some
//     mobile and office networks), nothing arrives, and the relay goes on
//     being used.
//  4. Over that path they open a QUIC connection, which gives an ordered,
//     encrypted stream over UDP. The stream is handed back as a net.Conn,
//     and the ordinary Deskbridge handshake, password and all, runs on it
//     exactly as it would on a connection made the usual way.
//
// The server's side of this is a Host; the client's is Dial. What the
// server tells the client is an Offer: its addresses, the fingerprint of
// the certificate its end of the QUIC connection will present, and a
// one-time token. The client connects only to something presenting that
// certificate, and the server listens only to whoever presents that token,
// so the path belongs to the two that arranged it.
package direct

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"errors"
	"io"
	"math/big"
	"net"
	"net/netip"
	"sync"
	"time"

	"deskbridge/internal/hop"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/qlogwriter"
)

// Servers are the public STUN servers asked, in turn, until one answers.
var Servers = []string{"stun.cloudflare.com:3478", "stun.l.google.com:19302"}

const (
	alpn = "deskbridge-direct"

	// MaxAddrs bounds how many addresses either side lists.
	MaxAddrs = 8
)

// config is how the QUIC connection is set up, the same at both ends.
func config(stats *Stats) *quic.Config {
	return &quic.Config{
		Tracer:               func(context.Context, bool, quic.ConnectionID) qlogwriter.Trace { return stats },
		HandshakeIdleTimeout: 6 * time.Second,
		MaxIdleTimeout:       30 * time.Second,
		// A packet every few seconds keeps the routers' doors open.
		KeepAlivePeriod: 8 * time.Second,
		// Room for a burst of video without stalling.
		InitialStreamReceiveWindow:     4 << 20,
		MaxStreamReceiveWindow:         32 << 20,
		InitialConnectionReceiveWindow: 6 << 20,
		MaxConnectionReceiveWindow:     48 << 20,
	}
}

// ---------- addresses ----------

// Socket is a UDP socket with the addresses it can be reached at.
type Socket struct {
	Conn  *net.UDPConn
	Addrs []netip.AddrPort // as seen from the internet first (if a STUN server answered), then on this PC's own networks
}

// Open makes a UDP socket and finds its addresses. The STUN servers are
// given a few seconds between them; if none answers, the socket still has
// its addresses on this PC's own networks.
func Open(ctx context.Context) (*Socket, error) {
	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return nil, err
	}
	s := &Socket{Conn: conn}
	port := uint16(conn.LocalAddr().(*net.UDPAddr).Port)
	if public, err := Public(ctx, conn, Servers); err == nil {
		s.Addrs = append(s.Addrs, public)
	}
	for _, ip := range localIPs() {
		if a := netip.AddrPortFrom(ip, port); len(s.Addrs) < MaxAddrs && !contains(s.Addrs, a) {
			s.Addrs = append(s.Addrs, a)
		}
	}
	conn.SetReadDeadline(time.Time{})
	return s, nil
}

func contains(list []netip.AddrPort, a netip.AddrPort) bool {
	for _, have := range list {
		if have == a {
			return true
		}
	}
	return false
}

// localIPs lists this PC's IPv4 addresses on the networks it is on.
func localIPs() []netip.Addr {
	var out []netip.Addr
	ifaces, _ := net.Interfaces()
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip, ok := netip.AddrFromSlice(n.IP.To4())
			if ok && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() {
				out = append(out, ip)
			}
		}
	}
	return out
}

// EncodeAddrs packs addresses: six bytes each.
func EncodeAddrs(addrs []netip.AddrPort) []byte {
	var b []byte
	for _, a := range addrs {
		if a.Addr().Is4() && a.Port() != 0 && len(b) < 6*MaxAddrs {
			ip := a.Addr().As4()
			b = append(b, ip[:]...)
			b = binary.BigEndian.AppendUint16(b, a.Port())
		}
	}
	return b
}

// DecodeAddrs unpacks what EncodeAddrs made, leaving out addresses that
// could not be a PC's (unspecified, multicast and the like).
func DecodeAddrs(b []byte) []netip.AddrPort {
	if len(b)%6 != 0 || len(b) > 6*MaxAddrs {
		return nil
	}
	var out []netip.AddrPort
	for ; len(b) >= 6; b = b[6:] {
		ip := netip.AddrFrom4([4]byte(b[:4]))
		port := binary.BigEndian.Uint16(b[4:])
		if port == 0 || ip.IsUnspecified() || ip.IsMulticast() || ip == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
			continue
		}
		out = append(out, netip.AddrPortFrom(ip, port))
	}
	return out
}

// ---------- the offer ----------

// Offer is what the server tells the client so that it can connect.
type Offer struct {
	Addrs []netip.AddrPort
	Cert  [32]byte // SHA-256 of the certificate the server's end presents
	Token [32]byte // what the client says first, to be let in
}

// Encode packs an offer.
func (o Offer) Encode() []byte {
	b := append([]byte{1}, o.Cert[:]...) // 1: the layout's version
	b = append(b, o.Token[:]...)
	return append(b, EncodeAddrs(o.Addrs)...)
}

// DecodeOffer unpacks an offer.
func DecodeOffer(b []byte) (Offer, error) {
	var o Offer
	if len(b) < 65 || b[0] != 1 {
		return o, errors.New("not an offer this version understands")
	}
	copy(o.Cert[:], b[1:33])
	copy(o.Token[:], b[33:65])
	if o.Addrs = DecodeAddrs(b[65:]); len(o.Addrs) == 0 {
		return o, errors.New("the offer has no addresses")
	}
	return o, nil
}

// ---------- by way of the relay's UDP hop ----------

// Hop is the relay's UDP hop (see internal/hop) as a way between the two:
// for when neither can reach the other's addresses. Each end tells the
// hop where it is, and the client then connects to the hop's address as
// though it were the server's: the hop passes the packets on. It is the
// same connection, checked the same way (the certificate in the offer,
// the token), as one made directly.
type Hop struct {
	Addr netip.AddrPort
	Key  []byte // the relay key, which signs each end's hello to the hop
}

// HopHeadStart is how long the server's own addresses are given to answer
// before the hop is tried as well: the straight way is the better one.
const HopHeadStart = 700 * time.Millisecond

// hopSession is the name a connection's two ends give the hop: made from
// the offer's token, which only they know, and not the token itself.
func hopSession(token [32]byte) hop.Session {
	sum := sha256.Sum256(append([]byte("deskbridge hop session"), token[:]...))
	return hop.Session(sum[:16])
}

// hellos keeps telling the hop where this end is until stop is closed:
// often at first, so the hop knows both ends as soon as may be, then now
// and then, so that it follows an end whose router gives it a new door.
func hellos(send func([]byte, net.Addr) (int, error), hp Hop, session hop.Session, end byte, stop <-chan struct{}) {
	to := net.UDPAddrFromAddrPort(hp.Addr)
	for i := 0; ; i++ {
		send(hop.Hello(hp.Key, session, end, time.Now()), to)
		wait := 5 * time.Second
		if i < 20 {
			wait = 200 * time.Millisecond
		}
		select {
		case <-stop:
			return
		case <-time.After(wait):
		}
	}
}

// HopAt makes a Hop from where the relay says its UDP hop is and the relay
// key, if there is a hop and its name can be found.
func HopAt(ctx context.Context, where, key string) (Hop, bool) {
	if where == "" || key == "" {
		return Hop{}, false
	}
	addr, err := ResolveHop(ctx, where)
	if err != nil {
		return Hop{}, false
	}
	return Hop{Addr: addr, Key: []byte(key)}, true
}

// ResolveHop finds the address of a hop given as a name (or address) and
// a port.
func ResolveHop(ctx context.Context, where string) (netip.AddrPort, error) {
	host, port, err := net.SplitHostPort(where)
	if err != nil {
		return netip.AddrPort{}, err
	}
	n, err := net.LookupPort("udp", port)
	if err != nil || n <= 0 || n > 65535 {
		return netip.AddrPort{}, errors.New("the hop's port is not a port")
	}
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", host)
	if err != nil {
		return netip.AddrPort{}, err
	}
	for _, ip := range ips {
		if a, ok := netip.AddrFromSlice(ip.To4()); ok && !a.IsUnspecified() && !a.IsMulticast() {
			return netip.AddrPortFrom(a, uint16(n)), nil
		}
	}
	return netip.AddrPort{}, errors.New("the hop's name has no address")
}

// ---------- the server's side ----------

// Host is the server's end while a direct path is being made.
type Host struct {
	Offer Offer

	sock  *Socket
	tr    *quic.Transport
	ln    *quic.Listener
	once  sync.Once
	stats *Stats
	done  chan struct{} // closed when the Host is
	hop   netip.AddrPort
}

// Via has the server's end reachable by way of the relay's UDP hop as
// well, for as long as the Host lasts. Call it before the offer is sent.
func (h *Host) Via(hp Hop) {
	if !hp.Addr.IsValid() || h.hop.IsValid() {
		return
	}
	h.hop = hp.Addr
	go hellos(h.tr.WriteTo, hp, hopSession(h.Offer.Token), hop.Server, h.done)
}

// NewHost opens the server's end: a socket, its addresses, and a listener
// that will accept the one connection that presents the offer's token.
func NewHost(ctx context.Context) (*Host, error) {
	sock, err := Open(ctx)
	if err != nil {
		return nil, err
	}
	if len(sock.Addrs) == 0 {
		sock.Conn.Close()
		return nil, errors.New("this PC is not on a network")
	}
	cert, hash, err := newCert()
	if err != nil {
		sock.Conn.Close()
		return nil, err
	}
	h := &Host{sock: sock, tr: &quic.Transport{Conn: sock.Conn}, stats: &Stats{}, done: make(chan struct{})}
	h.Offer = Offer{Addrs: sock.Addrs, Cert: hash}
	if _, err := rand.Read(h.Offer.Token[:]); err != nil {
		sock.Conn.Close()
		return nil, err
	}
	h.ln, err = h.tr.Listen(&tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{alpn}, MinVersion: tls.VersionTLS13}, config(h.stats))
	if err != nil {
		h.tr.Close()
		sock.Conn.Close()
		return nil, err
	}
	return h, nil
}

// Punch sends packets to the client's addresses for a few seconds, so that
// the router on this side will let the client's packets in. It returns at
// once; the sending goes on in the background until ctx ends.
func (h *Host) Punch(ctx context.Context, client []netip.AddrPort) {
	go func() {
		for i := 0; i < 25; i++ {
			for _, a := range client {
				h.tr.WriteTo(probe, net.UDPAddrFromAddrPort(a))
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(200 * time.Millisecond):
			}
		}
	}()
}

// probe is what is sent to open a router's door. Its first byte marks it as
// not being part of a QUIC connection, so the far end's QUIC ignores it.
var probe = []byte{0x00, 0x01, 0x00, 0x00, 'd', 'e', 's', 'k', 'b', 'r', 'i', 'd', 'g', 'e'}

// Accept waits for the client to connect and present the token, and gives
// the stream between them as a connection. Closing that connection closes
// the Host. If ctx ends first, the Host is closed and an error returned.
func (h *Host) Accept(ctx context.Context) (net.Conn, error) {
	for {
		qc, err := h.ln.Accept(ctx)
		if err != nil {
			h.Close()
			return nil, err
		}
		conn, err := h.admit(ctx, qc)
		if err != nil {
			qc.CloseWithError(1, "not let in")
			if ctx.Err() != nil {
				h.Close()
				return nil, ctx.Err()
			}
			continue // someone else knocking; keep waiting for the client
		}
		h.ln.Close() // the one connection has come: no more are taken
		conn.onClose = h.Close
		conn.via = h.hop.IsValid() && sameAddr(qc.RemoteAddr(), h.hop)
		return conn, nil
	}
}

func (h *Host) admit(ctx context.Context, qc *quic.Conn) (*Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	stream, err := qc.AcceptStream(ctx)
	if err != nil {
		return nil, err
	}
	var token [32]byte
	stream.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(stream, token[:]); err != nil {
		return nil, err
	}
	stream.SetReadDeadline(time.Time{})
	if subtle.ConstantTimeCompare(token[:], h.Offer.Token[:]) != 1 {
		return nil, errors.New("wrong token")
	}
	return &Conn{Stream: stream, qc: qc, stats: h.stats}, nil
}

// Close shuts the server's end.
func (h *Host) Close() {
	h.once.Do(func() {
		close(h.done)
		h.ln.Close()
		h.tr.Close()
		h.sock.Conn.Close()
	})
}

// ---------- the client's side ----------

// Dial connects to a server from the client's socket, given the server's
// offer. Every address in the offer is tried at once and the first to
// answer is used. The socket is closed when the connection is, or if no
// address answers before ctx ends.
func Dial(ctx context.Context, sock *Socket, offer Offer) (net.Conn, error) {
	return DialVia(ctx, sock, offer, nil, false)
}

// DialVia is Dial with the relay's UDP hop as one more way to the server
// (hp may be nil for none). The server's own addresses are tried first
// and the hop a moment later, so that the hop is used only when they do
// not answer; with only set, the hop alone is tried.
func DialVia(ctx context.Context, sock *Socket, offer Offer, hp *Hop, only bool) (net.Conn, error) {
	tr := &quic.Transport{Conn: sock.Conn}
	stats := &Stats{}
	stop := make(chan struct{})
	var stopOnce sync.Once
	closeAll := func() {
		stopOnce.Do(func() { close(stop) })
		tr.Close()
		sock.Conn.Close()
	}
	if hp != nil && !hp.Addr.IsValid() {
		hp = nil
	}
	addrs := offer.Addrs
	if hp != nil {
		go hellos(tr.WriteTo, *hp, hopSession(offer.Token), hop.Client, stop)
		if only {
			addrs = nil
		}
		var rest []netip.AddrPort
		for _, a := range addrs {
			if a != hp.Addr {
				rest = append(rest, a)
			}
		}
		addrs = append(rest, hp.Addr) // last, and tried a moment after the others
	}
	tlsConf := &tls.Config{
		NextProtos:         []string{alpn},
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, // checked just below, against the fingerprint in the offer
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 || sha256.Sum256(raw[0]) != offer.Cert {
				return errors.New("not the server that made the offer")
			}
			return nil
		},
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		qc  *quic.Conn
		err error
	}
	results := make(chan result, len(addrs))
	for _, a := range addrs {
		go func() {
			if hp != nil && a == hp.Addr && len(addrs) > 1 {
				select {
				case <-time.After(HopHeadStart):
				case <-ctx.Done():
					results <- result{nil, ctx.Err()}
					return
				}
			}
			qc, err := tr.Dial(ctx, net.UDPAddrFromAddrPort(a), tlsConf, config(stats))
			results <- result{qc, err}
		}()
	}
	var won *quic.Conn
	var last error
	for range addrs {
		r := <-results
		switch {
		case r.err != nil:
			last = r.err
		case won == nil:
			won = r.qc
			cancel() // the others can stop trying
		default:
			r.qc.CloseWithError(0, "another path won")
		}
	}
	if won == nil {
		closeAll()
		if last == nil {
			last = errors.New("no address to try")
		}
		return nil, last
	}
	stream, err := won.OpenStreamSync(context.Background())
	if err == nil {
		_, err = stream.Write(offer.Token[:])
	}
	if err != nil {
		won.CloseWithError(1, "could not start")
		closeAll()
		return nil, err
	}
	via := hp != nil && sameAddr(won.RemoteAddr(), hp.Addr)
	if !via {
		stopOnce.Do(func() { close(stop) }) // the hop is not the way taken: no more need be said to it
	}
	return &Conn{Stream: stream, qc: won, onClose: closeAll, stats: stats, via: via}, nil
}

func sameAddr(a net.Addr, b netip.AddrPort) bool {
	u, ok := a.(*net.UDPAddr)
	if !ok {
		return false
	}
	ap := u.AddrPort()
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()) == b
}

// ---------- the connection ----------

// Conn is the stream between client and server, as a net.Conn.
type Conn struct {
	*quic.Stream
	qc      *quic.Conn
	onClose func()
	once    sync.Once
	stats   *Stats
	via     bool
}

// ViaHop reports whether the connection goes by way of the relay's UDP
// hop, not straight between the two.
func (c *Conn) ViaHop() bool { return c.via }

// Stats says how the connection under the stream has been doing.
func (c *Conn) Stats() *Stats { return c.stats }

// OpenLane opens another stream to the same peer, side by side with the
// first (see proto's lanes.go), telling the peer its number. Streams of
// one connection share its encryption and belong to whoever proved
// themselves on the first: nothing more is needed to trust one.
func (c *Conn) OpenLane(id byte) (io.ReadWriteCloser, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := c.qc.OpenStreamSync(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := st.Write([]byte{id}); err != nil {
		st.CancelRead(0)
		st.Close()
		return nil, err
	}
	return laneStream{st}, nil
}

// AcceptLane waits for a stream the peer opened with OpenLane and returns
// it with its number.
func (c *Conn) AcceptLane(ctx context.Context) (byte, io.ReadWriteCloser, error) {
	st, err := c.qc.AcceptStream(ctx)
	if err != nil {
		return 0, nil, err
	}
	var id [1]byte
	st.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(st, id[:]); err != nil {
		st.CancelRead(0)
		st.Close()
		return 0, nil, err
	}
	st.SetReadDeadline(time.Time{})
	return id[0], laneStream{st}, nil
}

// laneStream closes both directions of a stream at once.
type laneStream struct{ *quic.Stream }

func (l laneStream) Close() error {
	l.Stream.CancelRead(0)
	return l.Stream.Close()
}

func (c *Conn) LocalAddr() net.Addr  { return c.qc.LocalAddr() }
func (c *Conn) RemoteAddr() net.Addr { return c.qc.RemoteAddr() }

// Close ends the stream and the connection under it.
func (c *Conn) Close() error {
	c.once.Do(func() {
		c.Stream.CancelRead(0)
		c.Stream.Close()
		c.qc.CloseWithError(0, "closed")
		if c.onClose != nil {
			c.onClose()
		}
	})
	return nil
}

// newCert makes a certificate for one Host, and its fingerprint.
func newCert() (tls.Certificate, [32]byte, error) {
	var hash [32]byte
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, hash, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "deskbridge"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(30 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, hash, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, sha256.Sum256(der), nil
}
