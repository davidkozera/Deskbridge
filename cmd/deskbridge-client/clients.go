//go:build windows

package main

import (
	"crypto/rand"
	"os"
	"strconv"
	"time"

	"deskbridge/internal/proto"
)

// Who else is connected.
//
// A server that can (proto.Feat2Clients) tells this client which clients
// are connected to it, by name, whenever that changes. Each connected
// tab shows how many there are in a small badge after its name, and
// pointing at the badge names them.

const wmClients = wmApp + 31 // main: a connection learned who is connected to its PC; wParam is its id

// instance tells this run of the client apart from any other, so that a
// server counts it once when for a moment it holds two connections.
var instance = func() (b [8]byte) {
	rand.Read(b[:])
	b[0] |= 1 // (never all zero, which means "did not say")
	return
}()

// sayWhoIAm tells a server this PC's name (proto.MsgIAm). Not from the
// reader itself, which must not wait on the sender.
func sayWhoIAm(l *link) {
	name, _ := os.Hostname()
	msg := [2][]byte{{proto.MsgIAm}, append(instance[:len(instance):len(instance)], proto.CleanName([]byte(name))...)}
	go func() {
		select {
		case l.out <- msg:
		case <-time.After(10 * time.Second): // (a connection that stuck is on its way out anyway)
		}
	}()
}

// clientsOf is who is connected to a tab's PC, as far as it has said.
func clientsOf(tb *tab) []proto.Client {
	if tb == nil || tb.l == nil {
		return nil
	}
	if list := tb.l.clients.Load(); list != nil {
		return *list
	}
	return nil
}

// badgeSpan is where along the strip tab i's badge goes: just before the
// place of the tab's x, whether or not the x is showing, so that it does
// not move as the pointer comes and goes. Nothing on a tab too narrow
// for it, or with no count to show.
func badgeSpan(i int, g stripParts) (from, to int, ok bool) {
	if i < 0 || i >= len(tabs) || g.tabW < sc(130) {
		return 0, 0, false
	}
	n := len(clientsOf(tabs[i]))
	if n == 0 {
		return 0, 0, false
	}
	x := i*g.tabW + g.tabsX
	to = x + g.tabW - sc(tabCloseWidth) - sc(2)
	wide := sc(20)
	if n >= 10 {
		wide = sc(27)
	}
	if to > g.barsX { // (under the icons at the right-hand end)
		return 0, 0, false
	}
	return to - wide, to, true
}

// badgeTip is what pointing at a tab's badge says: the clients, by name.
func badgeTip(tb *tab) string {
	list := clientsOf(tb)
	if len(list) == 0 {
		return ""
	}
	s := strconv.Itoa(len(list)) + " PCs connected to " + tb.target.name + ":"
	if len(list) == 1 {
		s = "1 PC connected to " + tb.target.name + ":"
	}
	for _, c := range list {
		s += "\r\n" + c.Name
		switch {
		case c.You && c.InControl && len(list) > 1:
			s += "  (this PC, in control)"
		case c.You:
			s += "  (this PC)"
		case c.InControl && len(list) > 1:
			s += "  (in control)"
		}
	}
	return s
}
