//go:build windows

package main

// Waking a PC that is asleep (see internal/wake).
//
// Each server says, while connected, which hardware addresses its network
// adapters have; they are kept with the saved connection. A wake-up for
// them is then sent two ways at once: from this PC, which reaches the
// sleeping one if both are on the same network; and through every other
// PC connected at the time, which reaches it if one of those is on its
// network, as when this PC is away from home and connected to another PC
// there.
//
// And a third way: through the other saved PCs, connected or not. Each
// that can be reached (by its own address or through the relay) is asked,
// on a short connection of the kind used to check versions, to send the
// wake-up on its network, and says whether it did. So a PC that is always
// on at home (a NAS, say) wakes the others without a tab being opened to
// it first. Nothing is shown on those PCs and nobody using them is
// disturbed.
//
// One is sent whenever the person connects to a saved PC that is not
// connected already, and on "Wake up" in the menu of its tab or card. It
// is never sent by a tab reconnecting by itself: a PC allowed to sleep
// would be woken again the moment it dozed off. On connecting, the other
// saved PCs are only asked if the PC has not answered within a few
// seconds: one that is awake needs none of it.

import (
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"deskbridge/internal/proto"
	"deskbridge/internal/wake"
)

const (
	wmWakeInfo   = wmApp + 27 // main: a server said which addresses wake it; wParam is the connection's id
	wmWakeLater  = wmApp + 32 // main: a PC being connected to has had its few seconds to answer
	wmWakeReport = wmApp + 33 // main: the saved PCs asked to send a wake-up have answered
)

var (
	wakeLater  []string               // PCs being connected to that may turn out to be asleep, oldest first (UI thread)
	wakeReport atomic.Pointer[string] // what the saved PCs did, for the status line
	wakeSaid   string                 // what the status line was given when "Wake up" was chosen (UI thread)
)

// wakeThroughSaved asks every saved PC that is not connected (those that
// are have been asked already) and is not the one to be woken, to send
// the wake-up on its own network. It returns how many are being asked;
// the asking goes on in the background. With tell, what came of it is
// added to the status line afterwards. Runs on the UI thread.
func wakeThroughSaved(macs []net.HardwareAddr, target string, tell bool) int {
	if len(macs) == 0 {
		return 0
	}
	skip := map[string]bool{}
	for _, tb := range tabs {
		if tb.l != nil {
			skip[savedServer{host: tb.target.host, port: tb.target.port}.key()] = true
		}
	}
	var list []savedServer
	for _, c := range computers {
		o := savedServer{name: c.name, host: c.host, port: c.port, rt: routeTo(c.name, c.host, c.port)}
		if c.name == target || skip[o.key()] {
			continue
		}
		skip[o.key()] = true
		if pw := dpapi(pCryptUnprotectData, c.password); pw != nil {
			o.password = string(pw)
			list = append(list, o)
		}
	}
	if len(list) == 0 {
		return 0
	}
	payload := wake.Encode(macs)
	go func() {
		var (
			wg   sync.WaitGroup
			mu   sync.Mutex
			sent []string
		)
		for _, o := range list {
			wg.Add(1)
			go func(o savedServer) {
				defer wg.Done()
				m, _ := openMaintenance(o, false)
				if m == nil {
					return // asleep itself, away, or too old to be asked
				}
				defer m.close()
				if m.c.Send(proto.MsgWake, true, payload) != nil {
					return
				}
				select {
				case networks := <-m.woke:
					if networks > 0 {
						mu.Lock()
						sent = append(sent, o.name)
						mu.Unlock()
					}
				case <-m.done:
				case <-time.After(4 * time.Second): // (a server from before 1.14.0-alpha.26 does not answer, or do it)
				}
			}(o)
		}
		wg.Wait()
		if !tell {
			return
		}
		s := "None of your other saved PCs could send it as well: each was asleep, out of reach, or needs updating (1.14.0-alpha.26 or newer)."
		if len(sent) > 0 {
			s = "Also sent through " + strings.Join(sent, ", ") + ", without connecting to it."
			if len(sent) > 1 {
				s = "Also sent through " + strings.Join(sent, ", ") + ", without connecting to them."
			}
		}
		wakeReport.Store(&s)
		pPostMessage.Call(hMain, wmWakeReport, 0, 0)
	}()
	return len(list)
}

// wakeReported adds what the saved PCs did to what "Wake up" said, if
// that is still what the status line says.
func wakeReported() {
	s := wakeReport.Swap(nil)
	if s == nil || wakeSaid == "" || getText(hStatus) != wakeSaid {
		return
	}
	wakeSaid += "\r\n\r\n" + *s
	setStatus(wakeSaid)
}

// wakeLaterDue runs a few seconds after the person connected to a saved
// PC: if it has still not answered it may be asleep, and the other saved
// PCs are asked to wake it.
func wakeLaterDue() {
	if len(wakeLater) == 0 {
		return
	}
	name := wakeLater[0]
	wakeLater = wakeLater[1:]
	for _, tb := range tabs {
		if tb.target.name == name && tb.l != nil {
			return // it answered: it is awake
		}
	}
	open := false
	for _, tb := range tabs {
		open = open || tb.target.name == name
	}
	if i := findComputer(name); i >= 0 && open { // (still being tried, not given up on and closed)
		wakeThroughSaved(computers[i].macs, name, false)
	}
}

// wakeInfoArrived keeps what a server said with its saved connection.
func wakeInfoArrived(tb *tab) {
	l := tb.l
	if l == nil {
		return
	}
	info := l.wakeInfo.Load()
	i := findComputer(tb.target.name)
	if info == nil || i < 0 {
		return
	}
	// A server with nothing to say (a Steam Deck, which cannot be woken)
	// leaves what is kept alone.
	if macs := wake.Decode(*info); len(macs) > 0 && wake.Format(macs) != wake.Format(computers[i].macs) {
		computers[i].macs = macs
		saveSettings()
	}
}

// sendWake sends a wake-up for some addresses from this PC and through
// every connected PC but the one named. It reports how many PCs were
// asked to pass it on.
func sendWake(macs []net.HardwareAddr, except string) (through int) {
	if len(macs) == 0 {
		return 0
	}
	go wake.Send(macs) // from this PC; it does not matter here whether a network was there to send on
	payload := wake.Encode(macs)
	for _, tb := range tabs {
		if tb.l != nil && tb.l.canWake.Load() && tb.target.name != except {
			sendTo(tb.l, proto.MsgWake, payload)
			through++
		}
	}
	return through
}

// wakeOnConnect runs as the person connects to a PC: if it is a saved one
// whose addresses are known, a wake-up goes ahead of the connection.
// Harmless if the PC is awake.
func wakeOnConnect(name string) {
	if i := findComputer(name); i >= 0 && len(computers[i].macs) > 0 {
		sendWake(computers[i].macs, name)
		wakeLater = append(wakeLater, name)
		time.AfterFunc(3*time.Second, func() { pPostMessage.Call(hMain, wmWakeLater, 0, 0) })
	}
}

// wakeAsked runs on "Wake up" in a connection's menu.
func wakeAsked(name string) {
	i := findComputer(name)
	if i < 0 || len(computers[i].macs) == 0 {
		setStatus(name + " has not said how to wake it yet. Connect to it once while it is awake (it needs Deskbridge 1.14.0 or newer), and it can be woken from then on.")
		return
	}
	through := sendWake(computers[i].macs, name)
	asked := wakeThroughSaved(computers[i].macs, name, true)
	s := "Sent a wake-up for " + name + " from this PC"
	switch {
	case through == 1:
		s += " and through the other connected PC"
	case through > 1:
		s += " and through the " + strconv.Itoa(through) + " other connected PCs"
	}
	s += "."
	if asked > 0 {
		s += " Your other saved PCs are being asked to send it too."
	}
	s += "\r\n\r\nGive it up to a minute, then connect. If it does not wake: it must be on the same network as this PC or one of the connected ones, " +
		"and waking over the network must be something its network adapter can do while asleep. Many Wi-Fi adapters and laptops cannot."
	openPane()
	wakeSaid = s
	setStatus(s)
	// Its card says how it is; ask again soon.
	homeChecked = homeChecked.Add(-time.Hour)
	if homeShown() {
		pSetTimer.Call(hMain, timerHome, 20000, 0)
	}
}
