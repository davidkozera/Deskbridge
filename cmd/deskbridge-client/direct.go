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
// it), the next best is tried: by way of the relay's UDP hop, if the relay
// has one, and failing that through the relay as several connections
// acting as one, so that sound and typing do not wait behind the picture
// (see internal/upgrade). If none of it can be done, nothing changes and
// nothing is said: the relayed connection goes on being used.

import (
	"context"
	"time"

	"deskbridge/internal/proto"
	"deskbridge/internal/recorder"
	"deskbridge/internal/upgrade"
)

const wmDirect = wmApp + 28 // main: a direct connection is ready to take a tab over

// directResult is a direct connection made for a tab's relayed one.
type directResult struct {
	tab  uintptr
	from uintptr // the relayed connection it is to replace
	l    *link
}

var directResults = make(chan *directResult, 8)

// tryDirect starts looking for a better connection for a tab's relayed
// one (see internal/upgrade): straight to the server, or by way of the
// relay's UDP hop, or through the relay as several connections acting as
// one. UI thread.
func tryDirect(tb *tab) {
	old := tb.l
	if old == nil || !old.relayed || old.bundled {
		return
	}
	relayOnly := false
	if i := findComputer(tb.target.name); i >= 0 {
		// Set to go through the relay always: never straight there. (By
		// the relay's UDP hop, or with lanes through the relay, it still
		// goes through the relay.)
		relayOnly = computers[i].relayOnly
	}
	rt := routeTo(tb.target.name, tb.target.host, tb.target.port)
	nextLinkID++
	id, tabID, t := nextLinkID, tb.id, tb.target
	go func() {
		// Let the connection settle first: its first picture matters more.
		select {
		case <-time.After(3 * time.Second):
		case <-old.done:
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 70*time.Second)
		defer cancel()
		go func() { // give up if the relayed connection ends meanwhile
			select {
			case <-old.done:
				cancel()
			case <-ctx.Done():
			}
		}()
		made := upgrade.Better(ctx, upgrade.Ask{
			Send: func(typ byte, payload []byte) error {
				select {
				case old.out <- [2][]byte{{typ}, payload}:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
			Offer: old.directOffer,
			Hop: func() []byte {
				if p := old.hop.Load(); p != nil {
					return *p
				}
				return nil
			},
			Features:     byte(old.features.Load()),
			Password:     proto.DeriveKey(t.password),
			RelayAddress: rt.relayAddress, RelayKey: rt.relayKey, RelayID: rt.relayID,
			RelayOnly: relayOnly,
			Note:      func(format string, args ...any) { recorder.Note("tab %q: "+format, append([]any{t.name}, args...)...) },
		})
		if made == nil {
			return // the relayed connection carries on as it is
		}
		l := newLink(id, made.Conn, t.name)
		switch made.Kind {
		case upgrade.Bundle:
			l.relayed, l.bundled = true, true
		case upgrade.Hop:
			l.direct, l.viaHop = true, true
		default:
			l.direct = true
		}
		l.road = made.Road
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
		how := "directly"
		switch {
		case res.l.bundled:
			how = "through the relay, with sound and typing on connections of their own"
		case res.l.viaHop:
			how = "by way of the relay's UDP hop"
		}
		setTabStatus(tb, "Connected to "+tb.target.name+" over the internet, "+how+".\r\n\r\nClick the remote screen to type on the remote PC. Click in this pane to get your own keyboard back."+videoNote())
	}
}
