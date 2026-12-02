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
// One is sent whenever the person connects to a saved PC that is not
// connected already, and on "Wake up" in the menu of its tab or card. It
// is never sent by a tab reconnecting by itself: a PC allowed to sleep
// would be woken again the moment it dozed off.

import (
	"net"
	"strconv"
	"time"

	"deskbridge/internal/proto"
	"deskbridge/internal/wake"
)

const wmWakeInfo = wmApp + 27 // main: a server said which addresses wake it; wParam is the connection's id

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
	if i := findComputer(name); i >= 0 {
		sendWake(computers[i].macs, name)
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
	s := "Sent a wake-up for " + name + " from this PC"
	switch {
	case through == 1:
		s += " and through the other connected PC"
	case through > 1:
		s += " and through the " + strconv.Itoa(through) + " other connected PCs"
	}
	s += ".\r\n\r\nGive it up to a minute, then connect. If it does not wake: it must be on the same network as this PC or one of the connected ones, " +
		"and waking over the network must be something its network adapter can do while asleep. Many Wi-Fi adapters and laptops cannot."
	openPane()
	setStatus(s)
	// Its card says how it is; ask again soon.
	homeChecked = homeChecked.Add(-time.Hour)
	if homeShown() {
		pSetTimer.Call(hMain, timerHome, 20000, 0)
	}
}
