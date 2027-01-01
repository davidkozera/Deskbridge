//go:build windows

package main

// Several connections at once, each in a tab.
//
// A tab is one connection the person has opened: it lasts from the click on
// Connect until it is closed, through connecting, being connected, and any
// reconnecting in between. One tab is in front. Its remote screen is the
// one on show, it gets the keyboard, mouse, sound and clipboard, and the
// pane's display and resolution lists are about it. The others stay
// connected behind it at a low frame rate, so their pictures are current
// the moment they are switched to.
//
// The strip of tabs sits above the remote screen, each tab labelled with
// its connection's name. Click a tab to switch to it and its x (or
// middle-click it) to close it; Ctrl+Alt+PageDown and Ctrl+Alt+PageUp
// step through them, which also works in full screen.

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"deskbridge/internal/proto"
	"deskbridge/internal/recorder"
)

const (
	wmNameChanged = wmApp + 19 // main: the connection boxes changed; the Connect button may need relabelling
	wmSwitchTab   = wmApp + 20 // main: step through the tabs; wParam 1 for the next, 0 for the previous

	tabsHeight = 38 // at 96 dpi
	maxTabs    = 12

	timerReconnectBase = 1000 // a reconnect timer's id is this plus its tab's id
)

var (
	pFillRect         = user32.NewProc("FillRect")
	pGetSysColor      = user32.NewProc("GetSysColor")
	pGetSysColorBrush = user32.NewProc("GetSysColorBrush")
)

// tab is one opened connection. Touched only on the UI thread.
type tab struct {
	id       uintptr
	target   target
	remember bool  // "Remember password" as it stood when the connection was started
	l        *link // the live connection; nil while connecting, reconnecting or stopped
	// Games at full size, for a connection that is not saved (a saved
	// one keeps this with it: see gamesize.go).
	fullGames bool

	connecting        bool // an attempt is under way
	reconnecting      bool // attempts keep being made until one works
	attempt           int
	everConnected     bool
	wasFar            bool         // its last connection was across the internet (through the relay, or made from one that was)
	restoreFullscreen bool         // go back to full screen once reconnected
	viewNote          string       // shown in place of the remote screen while there is none
	status            string       // this tab's text for the pane
	watching          bool         // another PC was in control when we last heard
	colour, icon      int          // chosen on the tab, for a connection that is not saved (see style.go)
	held              *heldPicture // the picture of a connection that was lost, to carry on from (see resume.go)

	opts options // its frame rate, quality and tick boxes

	wantedDisplay    int        // noPreference, -1 for all, or a display's index
	displayRequested bool       // it has been asked for on this connection
	wantedRes        resolution // zero: leave the remote display as it is
	resRequested     bool
}

// stopped reports that nothing is connected or being tried: the attempt
// failed, or another PC took the connection over.
func (tb *tab) stopped() bool { return tb.l == nil && !tb.connecting && !tb.reconnecting }

var (
	// Touched only on the UI thread.
	hTabs     uintptr
	tabs      []*tab
	active    *tab // the tab in front; nil when there are none
	nextTabID uintptr

	connectResults = make(chan *connectResult, 64)

	// From the settings file: the tabs that were open when the client was
	// last closed, and the one that was in front. launchTabsKnown is false
	// for a file from before these were kept.
	launchTabs      []string
	launchFront     string
	launchTabsKnown bool
)

func tabByID(id uintptr) *tab {
	for _, tb := range tabs {
		if tb.id == id {
			return tb
		}
	}
	return nil
}

// tabOfLink finds the tab a live connection belongs to.
func tabOfLink(id uintptr) *tab {
	for _, tb := range tabs {
		if tb.l != nil && tb.l.id == id {
			return tb
		}
	}
	return nil
}

func tabNamed(name string) *tab {
	for _, tb := range tabs {
		if name != "" && strings.EqualFold(tb.target.name, name) {
			return tb
		}
	}
	return nil
}

// tabFor finds the tab already open for a connection: one of the same
// name, or one to the same PC (a second tab to it would only show the same
// screen twice).
func tabFor(t target) *tab {
	if tb := tabNamed(t.name); tb != nil {
		return tb
	}
	for _, tb := range tabs {
		if strings.EqualFold(tb.target.host, t.host) && tb.target.port == t.port && !tb.stopped() {
			return tb
		}
	}
	return nil
}

func newTab(t target) *tab {
	nextTabID++
	tb := &tab{id: nextTabID, target: t, wantedDisplay: noPreference}
	tabs = append(tabs, tb)
	if len(tabs) == 1 {
		layout() // the strip appears
	}
	pInvalidateRect.Call(hTabs, 0, 0)
	return tb
}

// sendTo queues a message for one connection. Like queue, it drops the
// message if the connection is stalled, so the UI never waits.
func sendTo(l *link, t byte, payload []byte) {
	select {
	case l.out <- [2][]byte{{t}, payload}:
	default:
	}
}

// sendSettings tells a server its connection's settings: in full for the
// connection in front, pared down for the ones behind it.
func sendSettings(l *link) {
	if tb := tabOfLink(l.id); tb != nil {
		sendTo(l, proto.MsgSettings, settingsPayload(tb.opts, cur.Load() == l))
	}
}

func setTabStatus(tb *tab, s string) {
	tb.status = s
	if tb == active {
		setStatus(s)
	}
}

// activate brings a tab to the front (nil: there are none left). byPerson
// says the person switched to it, so the pane's boxes should follow.
func activate(tb *tab, byPerson bool) {
	if tb == active {
		return
	}
	qualityShown, barsLevel = false, -1
	hideVideo() // the graphics card's video window belongs to the connection being left
	old := active
	releaseKeys() // nothing may stay held down on the connection being left
	clear(pressed)
	active = tb
	var l *link
	if tb != nil {
		l = tb.l
		recorder.Note("tab %q brought to the front", tb.target.name)
	}
	cur.Store(l)
	framesShown.Store(0)
	measuredFPS = -1
	if old != nil && old.l != nil {
		old.l.behindAt.Store(time.Now().UnixNano()) // it sleeps once it has been behind a while (see sleep.go)
		sendSettings(old.l)                         // down to the background rate
		if l == nil && old.l.peer != nil {
			old.l.peer.Deactivate()
		}
	}
	if l != nil {
		wakeLink(l) // if it was asleep, its picture comes back first
		sendSettings(l)
		if l.peer != nil {
			// Coming from another tab, what was copied while that one was
			// in front should be there to paste on this one.
			l.peer.Activate(old != nil)
		}
	}
	if tb == nil {
		// Back to choosing a connection: the pane shows the one named in
		// the boxes.
		wantedDisplay, wantedRes = noPreference, resolution{}
		if i := findComputer(cleanName(getText(hName))); i >= 0 {
			wantedDisplay, wantedRes = computers[i].display, computers[i].res
			if computers[i].hasOpts {
				showOptions(computers[i].opts)
			}
		}
	} else {
		showOptions(tb.opts) // the pane's settings are this connection's
		if byPerson {
			showInPane(tb)
		}
	}
	refreshPane()
	homeRefresh() // the home screen asks after the saved PCs only while it is on show
}

// showInPane fills the connection boxes with a tab's connection.
func showInPane(tb *tab) {
	setText(hName, tb.target.name)
	setText(hHost, tb.target.host)
	setText(hPort, tb.target.port)
	setText(hPass, tb.target.password)
	setChecked(hRemember, tb.remember)
	saved := uintptr(0)
	if findComputer(tb.target.name) >= 0 {
		pickedName = tb.target.name
		saved = 1
	}
	pEnableWindow.Call(hForget, saved)
}

// refreshPane brings everything that depends on the tab in front up to
// date: the lists, the buttons, the title, the status text, the picture.
func refreshPane() {
	pInvalidateRect.Call(hTabs, 0, 0) // its two icons are for a live connection
	showTakeControl()
	showDisplays()
	showResolutions()
	refreshConnectButton()
	if active != nil {
		setStatus(active.status)
	}
	refreshUpdate() // also the version line and the layout
	refreshTitle()
	pInvalidateRect.Call(hView, 0, 0)
	pInvalidateRect.Call(hTabs, 0, 0)
}

// refreshTitle names the connection in front in the window's title.
func refreshTitle() {
	title := "Deskbridge"
	if tb := active; tb != nil {
		title += " - " + tb.target.name
		if l := tb.l; l != nil {
			l.fbMu.RLock()
			if l.fbW > 0 {
				title += fmt.Sprintf(" (%d x %d)", l.fbW, l.fbH)
			}
			l.fbMu.RUnlock()
		}
	}
	setTitle(title)
}

// refreshConnectButton labels the pane's main button for the connection
// named in the boxes: Disconnect if it is the tab in front, and so on.
func refreshConnectButton() {
	text, enabled := "Connect", uintptr(1)
	if tb := tabNamed(typedTarget().name); tb != nil && tb == active {
		switch {
		case tb.l != nil:
			text = "Disconnect"
		case tb.reconnecting:
			text = "Stop trying"
		case tb.connecting:
			text, enabled = "Connecting...", 0
		}
	}
	setText(hConnect, text)
	pEnableWindow.Call(hConnect, enabled)
}

// connectClicked runs for the pane's main button, and for Enter anywhere
// in the pane. Only a deliberate press of the button itself disconnects.
func connectClicked() {
	tb := tabNamed(typedTarget().name)
	focus, _, _ := pGetFocus.Call()
	switch {
	case tb != nil && tb == active && (tb.l != nil || tb.reconnecting):
		if focus == hConnect {
			closeTab(tb) // Disconnect, or Stop trying
		}
	case tb != nil && tb == active && tb.connecting:
	default:
		startConnect()
	}
}

// closeTab ends a tab's connection, or its attempts to connect, and
// removes the tab.
func closeTab(tb *tab) {
	pKillTimer.Call(hMain, timerReconnectBase+tb.id)
	wasActive := tb == active
	if wasActive {
		releaseKeys()
		clear(pressed)
		cur.Store(nil)
	}
	if l := tb.l; l != nil {
		keepThumb(l, tb.target.name) // for its card on the home screen
		tb.l = nil
		goodbye(l) // its receiver's report will find no tab and be ignored
	}
	index := 0
	for i, x := range tabs {
		if x == tb {
			index = i
			tabs = append(tabs[:i], tabs[i+1:]...)
			break
		}
	}
	saveSettings() // it is not to be opened again next time
	if !wasActive {
		pInvalidateRect.Call(hTabs, 0, 0)
		refreshUpdate()
		return
	}
	if len(tabs) == 0 {
		if fullscreen {
			toggleFullscreen()
		}
		activate(nil, false)
		setStatus("Disconnected.")
		openPane() // so Connect is within reach
		homeHot, homeScroll = -1, 0
		homeRefresh()
		transferChanged()
		return
	}
	next := tabs[min(index, len(tabs)-1)]
	activate(next, true)
	if next.l != nil {
		pSetFocus.Call(hView)
	}
}

// stepTab switches to the next or previous tab, wrapping round.
func stepTab(forward bool) {
	if active == nil {
		// From the Home tab: to the first connection, or the last.
		if n := len(tabs); n > 0 {
			to := tabs[0]
			if !forward {
				to = tabs[n-1]
			}
			activate(to, true)
			if cur.Load() != nil {
				pSetFocus.Call(hView)
			}
		}
		return
	}
	if len(tabs) < 2 {
		return
	}
	for i, tb := range tabs {
		if tb == active {
			step := len(tabs) - 1
			if forward {
				step = 1
			}
			activate(tabs[(i+step)%len(tabs)], true)
			if cur.Load() != nil {
				pSetFocus.Call(hView)
			}
			return
		}
	}
}

// ---------- connecting ----------

// startConnect connects to whatever is typed in the pane, in a tab of its
// own, or switches to the tab that connection already has.
func startConnect() {
	t := typedTarget()
	if t.host == "" || t.password == "" {
		setStatus("Enter the computer's name or IP address and the password first.")
		return
	}
	if tb := tabFor(t); tb == nil || tb.l == nil {
		wakeOnConnect(t.name) // in case it is asleep
	}
	if tb := tabFor(t); tb != nil {
		if !tb.stopped() {
			sameName := strings.EqualFold(tb.target.name, t.name)
			activate(tb, !sameName)
			if !sameName {
				setStatus("That PC is already open in the tab \"" + tb.target.name + "\". Close that tab first to connect to it with other settings.")
			}
			refreshConnectButton()
			if tb.l != nil && sameName {
				pSetFocus.Call(hView)
			}
			return
		}
		// A stopped tab of this name: try again with what is typed now.
		tb.target, tb.remember = t, checked(hRemember)
		if tb == active {
			tb.opts = readOptions()
		}
		activate(tb, false)
		connectTo(tb, false)
		return
	}
	// A failed first attempt in front is being corrected (a mistyped
	// address, say): the new attempt takes its tab over.
	reuse := active != nil && active.stopped() && !active.everConnected
	if !reuse && len(tabs) >= maxTabs {
		setStatus("There are " + strconv.Itoa(maxTabs) + " connections open, which is as many as Deskbridge keeps at once. Close a tab first.")
		return
	}
	// The display and resolution this connection starts with: its saved
	// ones; or, when no tab is open, what the resolution list shows.
	shown := resolution{}
	switch {
	case active == nil:
		shown = wantedRes
	case reuse:
		shown = active.wantedRes
	}
	// Its settings: what the pane shows, except that with another tab in
	// front the pane shows that tab's, so a saved connection then starts
	// with its own.
	opts := readOptions()
	if active != nil && !reuse {
		if i := findComputer(t.name); i >= 0 && computers[i].hasOpts {
			opts = computers[i].opts
		}
	}
	var tb *tab
	if reuse {
		tb = active
		tb.target = t
	} else {
		tb = newTab(t)
	}
	tb.opts = opts
	tb.remember = checked(hRemember)
	tb.wantedDisplay, tb.wantedRes = noPreference, shown
	if i := findComputer(t.name); i >= 0 {
		tb.wantedDisplay, tb.wantedRes = computers[i].display, computers[i].res
	} else if i := entryFor(t); i >= 0 {
		tb.wantedDisplay = computers[i].display // being renamed: still that connection
		if active != nil && !reuse {
			tb.wantedRes = computers[i].res
		}
	}
	activate(tb, false)
	connectTo(tb, false)
}

// connectTo starts a connection attempt for a tab in the background. auto
// marks an attempt made by reconnecting rather than by the person.
func connectTo(tb *tab, auto bool) {
	if tb.connecting || tb.l != nil {
		return
	}
	tb.connecting = true
	timeout := 8 * time.Second
	if auto {
		timeout = 4 * time.Second
	} else {
		tb.viewNote = "Connecting to " + tb.target.name + "..."
		setTabStatus(tb, "Connecting to "+tb.target.label()+"...")
	}
	nextLinkID++
	id, tabID, t := nextLinkID, tb.id, tb.target
	rt := routeTo(t.name, t.host, t.port)
	// Coming back to a connection that was across the internet: the relay
	// is tried at once, not after the PC's own address has had its turn.
	rt.relayAtOnce = auto && tb.wasFar
	go func() {
		res := &connectResult{tab: tabID, target: t, auto: auto}
		// Its own address first; through the relay if that does not answer
		// and the PC has a place there (see internet.go).
		nc, relayed, err := rt.dial(timeout)
		if err != nil {
			res.err = describeRouteError(err, t.host, t.port)
		} else {
			if tc, ok := nc.(*net.TCPConn); ok {
				tc.SetNoDelay(true)
			}
			tc, err := proto.ClientHandshake(nc, proto.DeriveKey(t.password))
			if errors.Is(err, proto.ErrAuth) {
				nc.Close()
				res.err, res.badPassword = "Wrong password.", true
			} else if err != nil {
				nc.Close()
				res.err = "Connection failed: " + err.Error()
			} else {
				res.l = newLink(id, proto.NewConn(tc), t.name)
				res.l.relayed = relayed
			}
		}
		connectResults <- res
		pPostMessage.Call(hMain, wmConnectDone, 0, 0)
	}()
	if tb == active {
		refreshConnectButton()
		refreshTitle()
		pInvalidateRect.Call(hView, 0, 0)
	}
	pInvalidateRect.Call(hTabs, 0, 0)
}

// connectAtLaunch connects to the saved computer when the client starts,
// and keeps trying if it is not answering yet (still starting up, say).
func connectAtLaunch() {
	t := typedTarget()
	tb := newTab(t)
	tb.remember = checked(hRemember)
	tb.opts = readOptions() // loaded from the saved connection at start
	if i := findComputer(t.name); i >= 0 {
		tb.wantedDisplay, tb.wantedRes = computers[i].display, computers[i].res
	}
	tb.reconnecting = true
	tb.viewNote = "Connecting to " + t.name + "..."
	tb.status = "Connecting to " + t.label() + "..."
	activate(tb, false)
	connectTo(tb, true)
}

// reopenTabs opens the tabs that were open when the client was last
// closed: each saved connection among them that has a remembered password.
// Like connectAtLaunch, each keeps trying until its PC answers.
func reopenTabs() {
	var opened []*tab
	var front *tab
	for _, name := range launchTabs {
		i := findComputer(name)
		if i < 0 || tabNamed(name) != nil || len(tabs) >= maxTabs {
			continue
		}
		c := computers[i]
		pw := dpapi(pCryptUnprotectData, c.password)
		if pw == nil {
			continue // no remembered password: it cannot be opened unasked
		}
		t := target{name: c.name, host: c.host, port: c.port, password: string(pw)}
		tb := newTab(t)
		tb.remember = true
		tb.opts = readOptions()
		if c.hasOpts {
			tb.opts = c.opts
		}
		tb.wantedDisplay, tb.wantedRes = c.display, c.res
		tb.reconnecting = true
		tb.viewNote = "Connecting to " + t.name + "..."
		tb.status = "Connecting to " + t.label() + "..."
		opened = append(opened, tb)
		if front == nil || strings.EqualFold(name, launchFront) {
			front = tb
		}
	}
	if front == nil {
		return
	}
	activate(front, true)
	for _, tb := range opened {
		connectTo(tb, true)
	}
}

// onConnectDone takes in the attempts that have finished.
func onConnectDone() {
	for {
		select {
		case res := <-connectResults:
			connectFinished(res)
		default:
			return
		}
	}
}

func connectFinished(res *connectResult) {
	tb := tabByID(res.tab)
	if tb == nil || tb.l != nil || (res.auto && !tb.reconnecting) {
		// The tab was closed, or its reconnecting stopped, while this
		// attempt was under way.
		if res.l != nil {
			res.l.close()
		}
		if tb != nil {
			tb.connecting = false
		}
		return
	}
	tb.connecting = false
	if res.l == nil {
		switch {
		case tb.reconnecting && res.badPassword:
			stopReconnect(tb, "Reconnecting stopped: the password was not accepted. It may have been changed on that PC.\r\n\r\nEnter the new one and click Connect.", "The password was not accepted")
		case tb.reconnecting:
			scheduleReconnect(tb)
		default:
			tb.viewNote = "Could not connect to " + tb.target.name
			if res.badPassword {
				tb.viewNote = "Wrong password for " + tb.target.name
			}
			setTabStatus(tb, res.err)
			if tb == active {
				openPane() // so the reason is visible
				refreshConnectButton()
				pInvalidateRect.Call(hView, 0, 0)
			}
			pInvalidateRect.Call(hTabs, 0, 0)
		}
		return
	}
	l := res.l
	backToFullscreen := tb == active && tb.reconnecting && tb.restoreFullscreen
	pKillTimer.Call(hMain, timerReconnectBase+tb.id)
	tb.reconnecting, tb.attempt, tb.viewNote, tb.restoreFullscreen = false, 0, "", false
	tb.everConnected = true
	tb.wasFar = l.relayed || l.direct
	if l.relayed && !l.bundled {
		refreshRelayVersion() // shown at the bottom of the pane; it may have changed since last asked
	}
	tb.displayRequested, tb.resRequested = false, false
	tb.watching = false
	tb.l = l
	if tb == active {
		cur.Store(l)
		if l.peer != nil {
			l.peer.Activate(false)
		}
	}
	route := "on the local network"
	switch {
	case l.viaHop:
		route = "across the internet, by way of the relay's UDP hop"
	case l.direct:
		route = "across the internet, directly"
	case l.bundled:
		route = "across the internet, through the relay as several connections"
	case l.relayed:
		route = "across the internet, through the relay"
	}
	recorder.Note("tab %q: connected %s", tb.target.name, route)
	resumeOn(tb, l) // if the tab kept the picture of a connection that was lost
	go sender(l)
	go receiver(l)
	go heartbeat(l)
	sendSettings(l)
	how := ""
	if l.relayed {
		how = " over the internet, through the relay"
		if i := findComputer(tb.target.name); i >= 0 && computers[i].relayOnly {
			how += " (this connection is set to use it always)"
		}
	}
	tb.status = "Connected to " + tb.target.name + how + ".\r\n\r\nClick the remote screen to type on the remote PC. Click in this pane to get your own keyboard back." + videoNote()
	if !res.auto {
		rememberComputer(tb)
	}
	saveSettings()
	tryDirect(tb) // a relayed connection is tried for a direct path (see direct.go)
	if tb != active {
		pInvalidateRect.Call(hTabs, 0, 0)
		refreshUpdate()
		return
	}
	refreshPane()
	if backToFullscreen {
		toggleFullscreen()
	}
	pSetFocus.Call(hView)
}

// onDisconnected runs when a live connection has ended by itself: the
// network, the remote PC restarting, or another PC taking it over. (A tab
// the person closes is detached from its connection first, so that ending
// is not seen here.)
func onDisconnected(id uintptr) {
	tb := tabOfLink(id)
	if tb == nil {
		return
	}
	l := tb.l
	recorder.Note("tab %q: the connection was lost", tb.target.name)
	keepThumb(l, tb.target.name) // for its card on the home screen
	tb.l = nil
	l.close()
	if !l.replaced.Load() {
		holdPicture(tb, l) // to go on showing, and to carry on from when reconnected
	}
	wasFullscreen := false
	if tb == active {
		cur.Store(nil)
		clear(pressed)
		wasFullscreen = fullscreen
		if fullscreen {
			toggleFullscreen()
		}
	}
	if l.replaced.Load() {
		// Reconnecting would only start a tug of war.
		tb.viewNote = tb.target.name + " dropped this connection to make room for another PC"
		tb.status = "Disconnected: " + tb.target.name + " dropped this connection to make room for another PC.\r\n\r\nClick Connect to connect again."
		if tb == active {
			openPane()
		}
	} else {
		// A network blip, the remote PC restarting, this PC waking from
		// sleep: keep trying, without getting in the way.
		tb.reconnecting, tb.attempt, tb.restoreFullscreen = true, 0, wasFullscreen
		scheduleReconnect(tb)
	}
	if tb == active {
		refreshPane()
	} else {
		pInvalidateRect.Call(hTabs, 0, 0)
		refreshUpdate()
	}
}

// ---------- reconnecting ----------

// scheduleReconnect arranges a tab's next attempt: after 1, 2, 4 and then
// every 8 seconds.
func scheduleReconnect(tb *tab) {
	tb.attempt++
	if tb.held != nil && time.Since(tb.held.at) > heldFor {
		tb.held = nil // too long ago for any server to carry on from: let the memory go
	}
	delay := 1000 << min(tb.attempt-1, 3)
	s := ""
	if updateNote != "" && time.Since(updateNoteAt) < 3*time.Minute {
		s = updateNote + "\r\n\r\n" // expected: the remote PC is restarting for its update
	}
	if tb.everConnected {
		tb.viewNote = "Connection lost. Reconnecting..."
		s += "The connection to " + tb.target.name + " was lost. Reconnecting (attempt " + strconv.Itoa(tb.attempt) + ")..."
	} else {
		tb.viewNote = "Trying to reach " + tb.target.name + "..."
		s += tb.target.label() + " is not answering yet. Trying again (attempt " + strconv.Itoa(tb.attempt) + ")..."
	}
	setTabStatus(tb, s+"\r\n\r\nClick \"Stop trying\", or close the tab, to give up.")
	pSetTimer.Call(hMain, timerReconnectBase+tb.id, uintptr(delay), 0)
	if tb == active {
		refreshConnectButton()
		pInvalidateRect.Call(hView, 0, 0)
	}
	pInvalidateRect.Call(hTabs, 0, 0)
}

// stopReconnect gives up on a tab because trying again cannot help (a
// changed password). The tab stays, so the cause can be put right.
func stopReconnect(tb *tab, why, note string) {
	tb.held = nil // nothing will carry on from it now
	tb.reconnecting, tb.attempt, tb.restoreFullscreen = false, 0, false
	tb.viewNote = note
	pKillTimer.Call(hMain, timerReconnectBase+tb.id)
	setTabStatus(tb, why)
	if tb == active {
		openPane() // so Connect is within reach
		refreshConnectButton()
		pInvalidateRect.Call(hView, 0, 0)
	}
	pInvalidateRect.Call(hTabs, 0, 0)
}

// reconnectTimer fires when it is time for a tab's next attempt.
func reconnectTimer(timer uintptr) {
	pKillTimer.Call(hMain, timer)
	if tb := tabByID(timer - timerReconnectBase); tb != nil && tb.reconnecting {
		connectTo(tb, true)
	}
}

// ---------- the strip of tabs ----------
//
// Along the top of the remote screen: a tab for each connection, then two
// icons: signal bars, which open a card about the connection; "Send to
// remote PC", which opens a menu; and "Full screen".
//
// In full screen the strip is put away, and slides down as a toolbar when
// the pointer rests at the top edge of the screen above it; it slides away
// again once the pointer has left it. The toolbar has two things more: a
// handle at its left-hand end to move it along the top edge by, and a pin
// at its right-hand end that keeps it on show.

const (
	tabCloseWidth   = 28 // the x at a tab's right-hand end, at 96 dpi
	stripBarsWidth  = 40 // the signal bars
	stripSoundWidth = 40 // the loudspeaker: the remote PC's sound, on or off
	stripSendWidth  = 54 // the Send icon and its small arrow
	stripFullWidth  = 44 // the Full screen icon
	stripPinWidth   = 40 // the toolbar's pin
	stripGripWidth  = 18 // the toolbar's handle, for moving it along

	timerBarShow  = 5 // the pointer has rested at the top edge: show the toolbar
	timerBarHide  = 6 // while the toolbar is on show: has the pointer left it?
	timerBarSlide = 7 // the toolbar is sliding in or out
)

// What the pointer can be over at the end of the strip.
const (
	iconNone = iota
	iconBars
	iconSound
	iconSend
	iconFull
	iconPin
	iconGrip
)

var (
	// Touched only on the UI thread.
	barShown  bool // in full screen: the toolbar is on show (or sliding in)
	barArmed  bool // the pointer is at the top edge; the toolbar is about to appear
	barMenu   bool // its Send menu is open
	barMisses int  // how many checks in a row found the pointer away from it
	barSlide  int  // how many pixels of the toolbar are tucked above the top edge
	barPinned bool // it stays on show in full screen
	barOffset int  // how far it has been moved along from the middle, in pixels

	// A tab held by the mouse button: once the pointer has moved a little
	// it is being dragged, and changes places with the tabs it passes.
	heldTab     *tab
	heldX       int
	tabDragging bool

	barDrag               bool // it is being moved along
	barDragFrom, barDragX int  // barOffset and the pointer when that began

	// What the pointer is over, so that it can light up: a tab (-1 for
	// none), that tab's x, or one of the icons.
	hotTab   = -1
	hotHome  bool // ... or the Home tab
	hotClose bool
	hotIcon  int
	tracking bool

	stripShape [3]int // the shape last given to the strip's window
)

// stripParts is where things are along the strip, in pixels.
type stripParts struct {
	width, tabW int
	homeX       int // where the Home tab starts; it ends where the first tab starts
	tabsX       int // where the first tab starts
	barsX       int // where the signal bars, the loudspeaker, "Send", "Full screen" and the pin start
	soundX      int
	sendX       int
	fullX       int
	pinX        int // the strip's width when there is no pin
}

func stripGeometry() stripParts {
	var rc rect
	pGetClientRect.Call(hTabs, uintptr(unsafe.Pointer(&rc)))
	g := stripParts{width: int(rc.right), tabW: sc(200), tabsX: sc(6)}
	g.pinX = g.width
	if fullscreen {
		g.tabsX = sc(stripGripWidth)
		g.pinX = max(g.width-sc(stripPinWidth), 0)
	}
	// The Home tab comes first, always: it is the "Your PCs" screen, and
	// cannot be closed or moved.
	g.homeX = g.tabsX
	g.tabsX += sc(stripHomeWidth)
	g.fullX = max(g.pinX-sc(stripFullWidth), 0)
	g.sendX = max(g.fullX-sc(stripSendWidth), 0)
	g.soundX = max(g.sendX-sc(stripSoundWidth), 0)
	g.barsX = max(g.soundX-sc(stripBarsWidth), 0)
	if n := len(tabs); n > 0 {
		g.tabW = max(min(sc(200), (g.barsX-g.tabsX)/n), sc(48))
	}
	return g
}

// toggleSound is the loudspeaker in the strip: the same as ticking or
// unticking "Play sound from the remote PC" in the pane. Off, the server
// in front is told to send no sound at all; it is kept with the
// connection like the pane's other settings.
func toggleSound() {
	setChecked(hAudio, !checked(hAudio))
	applySettings()
}

// soundShown has the strip's loudspeaker, and its tooltip, say what the
// sound setting now is.
func soundShown() {
	if hTabs != 0 {
		placeTips()
		pInvalidateRect.Call(hTabs, 0, 0)
	}
}

// tabAt says which tab is x pixels along the strip (-1 for none), and
// whether that is on the tab's x.
func (g stripParts) tabAt(x int) (i int, onClose bool) {
	x -= g.tabsX
	if x < 0 || x/g.tabW >= len(tabs) {
		return -1, false
	}
	i = x / g.tabW
	return i, x >= (i+1)*g.tabW-sc(tabCloseWidth)
}

// homeAt says whether x pixels along the strip is on the Home tab.
func (g stripParts) homeAt(x int) bool {
	return x >= g.homeX && x < g.tabsX && g.iconAt(x) == iconNone
}

// stripHomeWidth is how wide the Home tab is, at 96 dpi.
const stripHomeWidth = 92

// iconAt says which of the things at the ends of the strip is x pixels
// along it.
func (g stripParts) iconAt(x int) int {
	switch {
	case x >= g.pinX:
		return iconPin
	case x >= g.fullX:
		return iconFull
	case x >= g.sendX:
		return iconSend
	case x >= g.soundX:
		return iconSound
	case x >= g.barsX:
		return iconBars
	case fullscreen && x < g.homeX:
		return iconGrip
	}
	return iconNone
}

// stripHover works out what the pointer, x along the strip, is over; and
// has the strip redrawn if that changed. Off the strip is x < 0.
func stripHover(x int) {
	tabAt, closeAt, icon, home := -1, false, iconNone, false
	if x >= 0 {
		g := stripGeometry()
		if icon = g.iconAt(x); icon == iconNone {
			tabAt, closeAt = g.tabAt(x)
			home = g.homeAt(x)
		}
	}
	if tabAt != hotTab || closeAt != hotClose || icon != hotIcon || home != hotHome {
		hotTab, hotClose, hotIcon, hotHome = tabAt, closeAt, icon, home
		pInvalidateRect.Call(hTabs, 0, 0)
	}
}

// dragTab runs as the pointer moves with a tab held: the tab goes to
// whichever place along the strip the pointer is over, and the tabs in
// between shuffle along.
func dragTab(x int) {
	if !tabDragging {
		if d := x - heldX; d > -sc(6) && d < sc(6) {
			return // not yet more than an unsteady click
		}
		tabDragging = true
	}
	from := -1
	for i, tb := range tabs {
		if tb == heldTab {
			from = i
		}
	}
	if from < 0 { // closed while held (its connection was replaced, say)
		heldTab, tabDragging = nil, false
		pReleaseCapture.Call()
		return
	}
	g := stripGeometry()
	to := min(max((x-g.tabsX)/g.tabW, 0), len(tabs)-1)
	if x < g.tabsX {
		to = 0
	}
	if to == from {
		return
	}
	tb := tabs[from]
	copy(tabs[from:], tabs[from+1:])
	copy(tabs[to+1:], tabs[to:len(tabs)-1])
	tabs[to] = tb
	hotTab, hotClose = to, false
	pInvalidateRect.Call(hTabs, 0, 0)
}

// barSpan is where the full-screen toolbar goes along a screen cw pixels
// wide: only as wide as it needs to be, so that the corners of the remote
// screen stay reachable; in the middle unless it has been moved along.
func barSpan(cw int) (x, w int) {
	ends := stripGripWidth + stripBarsWidth + stripSoundWidth + stripSendWidth + stripFullWidth + stripPinWidth
	w = min(max(len(tabs)*sc(160)+sc(ends+stripHomeWidth), sc(460)), cw*8/10)
	return min(max((cw-w)/2+barOffset, 0), max(cw-w, 0)), w
}

// shapeStrip gives the strip's window its shape: square as a strip of
// tabs; as the full-screen toolbar, rounded at the bottom corners.
func shapeStrip(w, h int) {
	shape := [3]int{w, h, 0}
	if fullscreen {
		shape[2] = 1
	}
	if shape == stripShape {
		return
	}
	stripShape = shape
	rgn := uintptr(0)
	if fullscreen {
		r := sc(12)
		rgn, _, _ = pCreateRoundRectRgn.Call(0, uintptr(-r), uintptr(w+1), uintptr(h+1), uintptr(2*r), uintptr(2*r))
	}
	pSetWindowRgn.Call(hTabs, rgn, 1) // the window keeps the shape; it is not ours to delete
}

// placeBar puts the full-screen toolbar where it belongs: along the top
// edge at its place, with barSlide of its height tucked above the edge.
func placeBar() {
	if !fullscreen || len(tabs) == 0 {
		return
	}
	var rc rect
	pGetClientRect.Call(hMain, uintptr(unsafe.Pointer(&rc)))
	bx, bw := barSpan(int(rc.right))
	shapeStrip(bw, sc(tabsHeight))
	pMoveWindow.Call(hTabs, uintptr(bx), uintptr(-barSlide), uintptr(bw), uintptr(sc(tabsHeight)), 1)
	show := uintptr(0)
	if barShown || barSlide < sc(tabsHeight) {
		show = 8 // SW_SHOWNA
	}
	pShowWindow.Call(hTabs, show)
}

// barReset puts the toolbar away at once: full screen is being entered or
// left.
func barReset() {
	pKillTimer.Call(hMain, timerBarShow)
	pKillTimer.Call(hMain, timerBarHide)
	pKillTimer.Call(hMain, timerBarSlide)
	if barDrag {
		barDrag = false
		pReleaseCapture.Call()
	}
	barShown, barArmed, barMisses = false, false, 0
	barSlide = sc(tabsHeight)
	if fullscreen {
		pShowWindow.Call(hTabs, 0)
	}
}

// showBar slides the full-screen toolbar in or out.
func showBar(on bool) {
	pKillTimer.Call(hMain, timerBarShow)
	barArmed = false
	if !fullscreen || barShown == on {
		return
	}
	barShown, barMisses = on, 0
	if on {
		layout() // sized for the tabs there are now
		const hwndTop, noMove, noSize, noActivate = 0, 0x2, 0x1, 0x10
		pSetWindowPos.Call(hTabs, hwndTop, 0, 0, 0, 0, noMove|noSize|noActivate)
		pInvalidateRect.Call(hTabs, 0, 0)
		pSetTimer.Call(hMain, timerBarHide, 250, 0)
	} else {
		pKillTimer.Call(hMain, timerBarHide)
		hideQuality()
	}
	pSetTimer.Call(hMain, timerBarSlide, 15, 0)
}

// atTopEdge reports whether the pointer, at (cx, cy) in the view, is on
// the strip of screen edge above where the toolbar appears.
func atTopEdge(cx, cy int) bool {
	if cy > sc(1) {
		return false
	}
	var rc rect
	pGetClientRect.Call(hView, uintptr(unsafe.Pointer(&rc)))
	x, w := barSpan(int(rc.right))
	return cx >= x && cx < x+w
}

// barPointer runs as the pointer moves over the remote screen in full
// screen. Resting at the top edge for a moment brings the toolbar out; a
// pointer only passing through does not.
func barPointer(cx, cy int) {
	if barShown {
		return
	}
	switch edge := atTopEdge(cx, cy); {
	case edge && !barArmed:
		barArmed = true
		pSetTimer.Call(hMain, timerBarShow, 300, 0)
	case !edge && barArmed:
		barArmed = false
		pKillTimer.Call(hMain, timerBarShow)
	}
}

// barTimer handles the toolbar's timers.
func barTimer(timer uintptr) {
	var pt [2]int32
	pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	switch timer {
	case timerBarShow:
		pKillTimer.Call(hMain, timerBarShow)
		barArmed = false
		at := pt
		pScreenToClient.Call(hView, uintptr(unsafe.Pointer(&at)))
		if fullscreen && atTopEdge(int(at[0]), int(at[1])) {
			showBar(true)
		}
		return
	case timerBarSlide:
		// A fifth of its height at a time, so in or out takes well under
		// a tenth of a second.
		full := sc(tabsHeight)
		step := max(full/5, 1)
		done := false
		if barShown {
			barSlide = max(barSlide-step, 0)
			done = barSlide == 0
		} else {
			barSlide = min(barSlide+step, full)
			done = barSlide == full
		}
		if done || !fullscreen {
			pKillTimer.Call(hMain, timerBarSlide)
		}
		placeBar()
		return
	}
	if !fullscreen || !barShown {
		pKillTimer.Call(hMain, timerBarHide)
		return
	}
	if barMenu || barPinned || barDrag || qualityShown {
		return
	}
	var rc rect
	pGetWindowRect.Call(hTabs, uintptr(unsafe.Pointer(&rc)))
	if pt[0] >= rc.left && pt[0] < rc.right && pt[1] >= rc.top && pt[1] < rc.bottom+int32(sc(12)) {
		barMisses = 0
	} else if barMisses++; barMisses >= 2 {
		showBar(false)
	}
}

func tabsProc(h, message, wParam, lParam uintptr) uintptr {
	x := int(int16(lParam))
	switch message {
	case wmPaint:
		paintTabs(h)
		return 0
	case wmEraseBkgnd:
		return 1
	case wmSize:
		// Everything along the strip is placed from its width (the icons
		// from its right-hand end), so a new size means all of it must be
		// drawn again. Left to itself Windows keeps what is on screen and
		// asks only for the newly uncovered part, which leaves the icons
		// where they were, and a second set where they now belong.
		pInvalidateRect.Call(h, 0, 0)
		placeTips()
	case 0x0215: // WM_CAPTURECHANGED: something else took the mouse
		heldTab, tabDragging = nil, false
	case wmMouseMove:
		if heldTab != nil {
			dragTab(x)
			return 0
		}
		if barDrag {
			var pt [2]int32
			pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
			barOffset = barDragFrom + int(pt[0]) - barDragX
			placeBar()
			return 0
		}
		if !tracking {
			tracking = true
			track := struct {
				size  uint32
				flags uint32
				hwnd  uintptr
				hover uint32
			}{flags: 2 /* TME_LEAVE */, hwnd: h}
			track.size = uint32(unsafe.Sizeof(track))
			pTrackMouseEvent.Call(uintptr(unsafe.Pointer(&track)))
		}
		stripHover(x)
	case wmMouseLeave:
		tracking = false
		stripHover(-1)
	case wmLButtonUp:
		if heldTab != nil {
			moved := tabDragging
			heldTab, tabDragging = nil, false
			pReleaseCapture.Call()
			if moved {
				saveSettings() // the order is what opens next time
			}
			stripHover(x)
			if cur.Load() != nil {
				pSetFocus.Call(hView)
			}
			return 0
		}
		if barDrag {
			barDrag = false
			pReleaseCapture.Call()
			// Kept as where it really is, not how far it was pulled.
			var rc rect
			pGetClientRect.Call(hMain, uintptr(unsafe.Pointer(&rc)))
			bx, bw := barSpan(int(rc.right))
			barOffset = bx - (int(rc.right)-bw)/2
			saveSettings()
		}
		return 0
	case wmLButtonDown:
		g := stripGeometry()
		live := cur.Load() != nil
		switch g.iconAt(x) {
		case iconGrip:
			var pt [2]int32
			pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
			barDrag, barDragFrom, barDragX = true, barOffset, int(pt[0])
			pSetCapture.Call(h)
		case iconPin:
			barPinned = !barPinned
			saveSettings()
			placeTips()
			pInvalidateRect.Call(h, 0, 0)
		case iconFull:
			if live {
				pPostMessage.Call(hMain, wmFullscreen, 0, 0)
			}
		case iconSend:
			if live {
				var rc rect
				pGetWindowRect.Call(h, uintptr(unsafe.Pointer(&rc)))
				barMenu = true
				sendMenuAt(rc.left+int32(g.sendX), rc.bottom)
				barMenu = false
			}
		case iconBars:
			if live {
				toggleQuality()
			}
		case iconSound:
			if live {
				toggleSound()
			}
		default:
			if g.homeAt(x) {
				goHome()
				return 0
			}
			if i, onClose := g.tabAt(x); i >= 0 {
				if tb := tabs[i]; onClose {
					closeTab(tb)
				} else {
					activate(tb, true)
					// Held, it can be dragged along the strip to a new
					// place; let go without moving, this was a click.
					heldTab, heldX, tabDragging = tb, x, false
					pSetCapture.Call(h)
				}
			}
		}
		return 0
	case wmRButtonUp:
		g := stripGeometry()
		if i, _ := g.tabAt(x); i >= 0 && g.iconAt(x) == iconNone {
			var pt [2]int32
			pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
			styleMenu(tabs[i].target.name, tabs[i], pt[0], pt[1])
		}
		return 0
	case wmMButtonUp:
		g := stripGeometry()
		if i, _ := g.tabAt(x); i >= 0 && g.iconAt(x) == iconNone {
			closeTab(tabs[i])
		}
		return 0
	}
	r, _, _ := pDefWindowProc.Call(h, message, wParam, lParam)
	return r
}

func paintTabs(h uintptr) {
	var ps paintStruct
	screen, _, _ := pBeginPaint.Call(h, uintptr(unsafe.Pointer(&ps)))
	defer pEndPaint.Call(h, uintptr(unsafe.Pointer(&ps)))
	var rc rect
	pGetClientRect.Call(h, uintptr(unsafe.Pointer(&rc)))
	height := int(rc.bottom)
	g := stripGeometry()
	if g.width <= 0 || height <= 0 {
		return
	}
	// Drawn out of sight and then put on the screen in one go, so that
	// nothing flickers as the pointer moves along the strip.
	hdc, _, _ := pCreateCompatibleDC.Call(screen)
	bitmap, _, _ := pCreateCompatibleBitmap.Call(screen, uintptr(g.width), uintptr(height))
	if hdc == 0 || bitmap == 0 {
		pDeleteObject.Call(bitmap)
		pDeleteDC.Call(hdc)
		return
	}
	oldBitmap, _, _ := pSelectObject.Call(hdc, bitmap)
	old, _, _ := pSelectObject.Call(hdc, hFont)
	defer func() {
		pBitBlt.Call(screen, 0, 0, uintptr(g.width), uintptr(height), hdc, 0, 0, 0x00CC0020) // SRCCOPY
		pSelectObject.Call(hdc, old)
		pSelectObject.Call(hdc, oldBitmap)
		pDeleteObject.Call(bitmap)
		pDeleteDC.Call(hdc)
	}()
	pSetBkMode.Call(hdc, 1) // transparent

	// Like a browser's tabs: the strip is a shade away from the tab in
	// front, which is joined to a band of its own colour running along
	// the bottom, above the remote screen. As the full-screen toolbar
	// there is no band: the tab in front is a rounded patch.
	band := sc(3)
	if fullscreen {
		band = 0
	}
	top, bottom := sc(5), height-band
	if fullscreen {
		bottom = height - sc(5)
	}
	fillRect(hdc, 0, 0, g.width, height, look.strip)
	if band > 0 {
		fillRect(hdc, 0, bottom, g.width, height, look.surface)
	}
	// The Home tab, first and always: in front whenever no connection is.
	{
		x, right := g.homeX, g.tabsX
		mid, ink := (top+bottom)/2, look.text
		switch {
		case active == nil && fullscreen:
			roundRect(hdc, x, top, right-sc(2), bottom, sc(6), look.surface, look.surface)
		case active == nil:
			roundRect(hdc, x, top, right-sc(2), bottom+sc(8), sc(7), look.surface, look.surface)
			fillRect(hdc, x, bottom, right-sc(2), height, look.surface)
		case hotHome:
			roundRect(hdc, x, top, right-sc(2), bottom-band, sc(6), look.hover, look.hover)
			mid -= sc(1)
		default:
			ink = look.muted
			mid -= sc(1)
			if len(tabs) > 0 && tabs[0] != active && hotTab != 0 {
				fillRect(hdc, right-sc(1), top+sc(8), right-sc(1)+1, bottom-sc(10), look.line)
			}
		}
		glyph(hdc, hFontIcon, iconHome, x+sc(8), mid-sc(11), x+sc(30), mid+sc(11), ink)
		drawText(hdc, "Home", x+sc(34), mid-sc(12), right-sc(8), mid+sc(12), ink, dtSingle|dtVCentre|dtNoPrefix)
	}
	w := g.tabW
	for i, tb := range tabs {
		x := i*w + g.tabsX
		right := x + w
		if x >= g.barsX {
			break
		}
		// The dot says how the connection is; the words after the name
		// say it too, for anyone the colours do not help.
		label, ink, dot := tb.target.name, look.text, look.good
		switch {
		case tb.l != nil:
			if !tb.l.inControl.Load() {
				label, dot = label+"  (watching)", look.accent
			}
		case tb.stopped():
			label, ink, dot = label+"  (not connected)", look.muted, look.faint
		default:
			label, ink, dot = label+"  (connecting...)", look.muted, look.busy
		}
		front, hot := tb == active, i == hotTab
		// Its colour, if it has been given one, tints the tab: strongly
		// in front, faintly behind.
		colourIndex, iconIndex := styleOf(tb.target.name, tb)
		tint, tinted := shade(colourIndex)
		face := look.surface
		if tinted {
			face = mix(look.surface, tint, 30)
		}
		switch {
		case front && fullscreen:
			roundRect(hdc, x, top, right-sc(2), bottom, sc(6), face, face)
		case front:
			// Rounded at the top, square where it meets the band.
			roundRect(hdc, x, top, right-sc(2), bottom+sc(8), sc(7), face, face)
			fillRect(hdc, x, bottom, right-sc(2), height, face)
		case hot:
			back := look.hover
			if tinted {
				back = mix(look.hover, tint, 22)
			}
			roundRect(hdc, x, top, right-sc(2), bottom-band, sc(6), back, back)
		case tinted:
			back := mix(look.strip, tint, 16)
			roundRect(hdc, x, top, right-sc(2), bottom-band, sc(6), back, back)
			ink = look.muted
		default:
			ink = look.muted
			// A hairline between neighbours, unless one of them is lit.
			if next := i + 1; next < len(tabs) && tabs[next] != active && next != hotTab {
				fillRect(hdc, right-sc(1), top+sc(8), right-sc(1)+1, bottom-sc(10), look.line)
			}
		}
		mid := (top + bottom) / 2
		if !front && !fullscreen {
			mid -= sc(1)
		}
		disc(hdc, x+sc(15), mid, sc(4), dot)
		closeL := right - sc(tabCloseWidth)
		textR := right - sc(10)
		if front || hot {
			textR = closeL
			// The x: there on the tab in front and the one pointed at.
			xInk := look.muted
			if hot && hotClose {
				roundRect(hdc, closeL, mid-sc(9), closeL+sc(18), mid+sc(9), sc(4), look.press, look.press)
				xInk = look.text
			}
			glyph(hdc, hFontIconSmall, iconClose, closeL, mid-sc(9), closeL+sc(18), mid+sc(9), xInk)
		}
		if tinted {
			// And a line of the colour itself along the top of the tab.
			fillRect(hdc, x+sc(7), top, right-sc(9), top+sc(2), tint)
		}
		textL := x + sc(27)
		if g := tabIcons[iconIndex].glyph; g != "" && w >= sc(110) {
			iconInk := ink
			if tinted {
				iconInk = tint
			}
			glyph(hdc, hFontIcon, g, textL-sc(2), mid-sc(11), textL+sc(18), mid+sc(11), iconInk)
			textL += sc(22)
		}
		// How many clients are connected to it, if it has said (pointing
		// at the number names them: see placeTips).
		if from, to, ok := badgeSpan(i, g); ok {
			pill := mix(face, look.text, 14)
			if !front {
				pill = mix(look.strip, look.text, 12)
			}
			roundRect(hdc, from, mid-sc(9), to, mid+sc(9), sc(9), pill, pill)
			drawText(hdc, strconv.Itoa(len(clientsOf(tb))), from, mid-sc(9), to, mid+sc(9), ink, dtCentre|dtSingle|dtVCentre|dtNoPrefix)
			if textR > from-sc(6) {
				textR = from - sc(6)
			}
		}
		drawText(hdc, label, textL, mid-sc(12), textR, mid+sc(12), ink, dtSingle|dtVCentre|dtNoPrefix|dtEllipsis)
	}
	placeTips() // (a tab may have connected, gone or moved since they were placed)
	// The icons at the right-hand end (over any tabs that did not fit):
	// the signal bars, which open the connection card; Send, which opens
	// a menu; and Full screen. The toolbar has a pin after them.
	l := cur.Load()
	live := l != nil
	ink := look.text
	if !live {
		ink = look.faint
	}
	fillRect(hdc, g.barsX, 0, g.width, bottom, look.strip)
	iconTop, iconBottom := top, bottom-band
	lit := func(icon, from, to int, on bool) {
		switch {
		case on:
			roundRect(hdc, from+sc(3), iconTop, to-sc(3), iconBottom, sc(5), look.press, look.press)
		case hotIcon == icon:
			roundRect(hdc, from+sc(3), iconTop, to-sc(3), iconBottom, sc(5), look.hover, look.hover)
		}
	}
	if live {
		lit(iconBars, g.barsX, g.soundX, qualityShown)
		lit(iconSound, g.soundX, g.sendX, false)
		lit(iconSend, g.sendX, g.fullX, false)
		lit(iconFull, g.fullX, g.pinX, false)
	}
	barInk := look.text
	if qualityLevel(l) == 1 {
		barInk = look.busy // a poor connection stands out
	}
	drawBars(hdc, g.barsX, iconTop, g.soundX, iconBottom, qualityLevel(l), barInk, look.faint)
	// The loudspeaker: crossed out, and fainter, while the remote PC's
	// sound is off.
	speaker, speakerInk := iconSpeaker, ink
	if !checked(hAudio) {
		speaker, speakerInk = iconSpeakerOff, look.faint
	}
	glyph(hdc, hFontIcon, speaker, g.soundX+sc(3), iconTop, g.sendX-sc(3), iconBottom, speakerInk)
	glyph(hdc, hFontIcon, iconSendGlyph, g.sendX+sc(6), iconTop, g.sendX+sc(34), iconBottom, ink)
	glyph(hdc, hFontIconSmall, iconChevronDown, g.sendX+sc(32), iconTop+sc(1), g.fullX-sc(6), iconBottom, ink)
	icon := iconFullScreen
	if fullscreen {
		icon = iconBackToWindow
	}
	glyph(hdc, hFontIcon, icon, g.fullX+sc(3), iconTop, g.pinX-sc(3), iconBottom, ink)
	if fullscreen {
		lit(iconPin, g.pinX, g.width-sc(2), barPinned)
		pin := iconPinGlyph
		if barPinned {
			pin = iconPinnedGlyph
		}
		glyph(hdc, hFontIcon, pin, g.pinX+sc(3), iconTop, g.width-sc(5), iconBottom, look.text)
		// The handle: two columns of dots.
		dots := look.faint
		if hotIcon == iconGrip || barDrag {
			dots = look.text
		}
		for col := 0; col < 2; col++ {
			for row := 0; row < 3; row++ {
				cx, cy := sc(6)+col*sc(5), height/2-sc(5)+row*sc(5)
				fillRect(hdc, cx, cy, cx+sc(2), cy+sc(2), dots)
			}
		}
	}
}
