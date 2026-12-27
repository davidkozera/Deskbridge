//go:build windows

package main

// The direct connection (see internal/direct).
//
// A connection that had to go through the relay is tried, a few seconds
// after it is up, for a path straight to the server: quicker, and with no
// relay between to slow it. The relayed connection carries the arranging.
// If a direct path can be made, a second connection is made over it, with
// the password checked as always, and the tab changes over to it; the
// relayed one is then let go. If it cannot (some routers do not allow
// it), nothing changes and nothing is said: the relay goes on being used.

import (
	"context"
	"deskbridge/internal/recorder"
	"io"
	"time"

	"deskbridge/internal/direct"
	"deskbridge/internal/proto"
)

const wmDirect = wmApp + 28 // main: a direct connection is ready to take a tab over

// directResult is a direct connection made for a tab's relayed one.
type directResult struct {
	tab  uintptr
	from uintptr // the relayed connection it is to replace
	l    *link
}

var directResults = make(chan *directResult, 8)

// tryDirect starts arranging a direct connection for a tab's relayed
// connection. UI thread.
func tryDirect(tb *tab) {
	old := tb.l
	if old == nil || !old.relayed {
		return
	}
	if i := findComputer(tb.target.name); i >= 0 && computers[i].relayOnly {
		return // set to go through the relay always: no direct path is looked for
	}
	nextLinkID++
	id, tabID, t := nextLinkID, tb.id, tb.target
	go func() {
		// Let the connection settle first: its first picture matters more.
		select {
		case <-time.After(3 * time.Second):
		case <-old.done:
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		go func() { // give up if the relayed connection ends meanwhile
			select {
			case <-old.done:
				cancel()
			case <-ctx.Done():
			}
		}()
		find, done := context.WithTimeout(ctx, 4*time.Second)
		sock, err := direct.Open(find)
		done()
		if err != nil {
			return
		}
		if len(sock.Addrs) == 0 {
			sock.Conn.Close()
			return
		}
		select {
		case old.out <- [2][]byte{{proto.MsgDirect}, direct.EncodeAddrs(sock.Addrs)}:
		case <-ctx.Done():
			sock.Conn.Close()
			return
		}
		// A server older than this, or one that cannot, never answers or
		// answers with nothing.
		var offer direct.Offer
		select {
		case raw := <-old.directOffer:
			if offer, err = direct.DecodeOffer(raw); err != nil {
				sock.Conn.Close()
				return
			}
		case <-time.After(12 * time.Second):
			sock.Conn.Close()
			return
		case <-ctx.Done():
			sock.Conn.Close()
			return
		}
		dial, done := context.WithTimeout(ctx, 10*time.Second)
		conn, err := direct.Dial(dial, sock, offer) // closes the socket itself if it fails
		done()
		if err != nil {
			return
		}
		// Lanes beside the main stream, for a server that takes them up
		// (see proto's lanes.go): opened now, joined once the password
		// has been given.
		var lanes map[byte]io.ReadWriteCloser
		if old.features.Load()&proto.FeatLanes != 0 {
			if lanes, err = direct.OpenLanes(conn); err != nil {
				recorder.Note("tab %q: the direct connection would not open lanes (%v); staying on the relay", t.name, err)
				conn.Close()
				return
			}
		}
		conn.SetDeadline(time.Now().Add(10 * time.Second))
		tc, err := proto.ClientHandshake(conn, proto.DeriveKey(t.password))
		if err != nil {
			conn.Close()
			return
		}
		conn.SetDeadline(time.Time{})
		pc := proto.NewConn(tc)
		if lanes != nil {
			if err := direct.JoinLanes(pc, lanes, 5*time.Second); err != nil {
				recorder.Note("tab %q: %v; staying on the relay", t.name, err)
				pc.Close()
				conn.Close()
				return
			}
		}
		l := newLink(id, pc, t.name)
		l.direct = true
		if st, ok := conn.(interface{ Stats() *direct.Stats }); ok {
			l.road = st.Stats()
		}
		recorder.Note("tab %q: a direct connection is ready, with %d lanes beside the main stream", t.name, len(pc.Lanes()))
		select {
		case directResults <- &directResult{tab: tabID, from: old.id, l: l}:
			pPostMessage.Call(hMain, wmDirect, 0, 0)
		default:
			l.close()
		}
	}()
}

// directReady changes tabs over to the direct connections made for them.
// UI thread.
func directReady() {
	for {
		var res *directResult
		select {
		case res = <-directResults:
		default:
			return
		}
		tb := tabByID(res.tab)
		if tb == nil || tb.l == nil || tb.l.id != res.from {
			res.l.close() // the tab was closed, or has reconnected since
			continue
		}
		old := tb.l
		hadControl := old.inControl.Load()
		// The picture stays up while the new connection sends its first:
		// it starts with the old one's.
		// And the server is asked to carry on from it (see resume.go), so
		// that changing over does not mean sending the screen again. How
		// far the old connection got is noted before its picture is
		// copied: anything it draws after that is sent again.
		got := old.frames.Load()
		old.fbMu.RLock()
		if old.fb != nil {
			fb := append([]byte(nil), old.fb...)
			if tok := old.token.Load(); tok != nil {
				tb.held = &heldPicture{fb: fb, w: old.fbW, h: old.fbH, token: *tok, frame: got, at: time.Now()}
			} else {
				res.l.fb, res.l.fbW, res.l.fbH = fb, old.fbW, old.fbH
			}
		}
		old.fbMu.RUnlock()
		// Let the old one go without the tab noticing (as closing a tab
		// does), and take the new one on as a connection just made.
		tb.l = nil
		old.close()
		wasFullscreen := fullscreen
		connectFinished(&connectResult{tab: tb.id, target: tb.target, l: res.l})
		if tb.l != res.l {
			continue
		}
		if hadControl {
			sendTo(res.l, proto.MsgTakeControl, nil)
		}
		if wasFullscreen != fullscreen {
			toggleFullscreen()
		}
		setTabStatus(tb, "Connected to "+tb.target.name+" over the internet, directly.\r\n\r\nClick the remote screen to type on the remote PC. Click in this pane to get your own keyboard back."+videoNote())
	}
}
