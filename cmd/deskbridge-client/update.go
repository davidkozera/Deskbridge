//go:build windows

package main

// The Update button.
//
// The client looks for a newer published version when it starts (and a few
// times a day after that). It also learns the connected server's version,
// and asks the other saved servers for theirs (see fleet.go). If this PC or
// any of those servers is behind, an Update button appears in the pane and
// the window title says so.
//
// Which versions count is set by the release channel chosen under "More":
// Mainline, Beta or Alpha (see channel.go). Changing it offers to move this
// PC and its servers to that channel's newest version, which can be an
// older one when leaving Alpha or Beta.
//
// One click then: downloads the setup program and checks its signature;
// sends it to the connected server over the existing connection and to the
// other saved servers over connections of their own, all at once, where it
// is checked again and installed; and finally updates this PC, which needs
// one Windows administrator prompt, after which the client reopens by
// itself.

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"strings"

	"deskbridge/internal/proto"
	"deskbridge/internal/update"
)

const (
	wmUpdateInfo   = wmApp + 11 // main: newest version or server version learned
	wmUpdateStatus = wmApp + 12 // main: show the text left in updateText
	wmUpdateDone   = wmApp + 13 // main: the update run ended without restarting
	wmRunSetup     = wmApp + 14 // main: start setup to update this PC

	wmUpdateLooked = wmApp + 26 // main: the lookup the person asked for is over

	idUpdate = 111
	idCheck  = 120
)

var (
	pShellExecute  = syscall.NewLazyDLL("shell32.dll").NewProc("ShellExecuteW")
	pDestroyWindow = user32.NewProc("DestroyWindow")

	latestRelease atomic.Pointer[foundRelease] // newest published version, once known
	updateText    atomic.Pointer[string]
	setupFile     atomic.Pointer[string]

	// Touched only on the UI thread.
	hUpdate       uintptr
	hCheck        uintptr // "Check for updates"
	asking        int     // a check the person asked for: 1 looking the newest version up, 2 asking the PCs
	lookupError   atomic.Pointer[string]
	checkAsked    = make(chan struct{}, 1)
	updateOffered bool // something can be moved: the button shows
	updateNewer   bool // and at least one of those moves is to a newer version
	updating      bool
	titleBase     = "Deskbridge"
	updateNote    string // what to keep on screen when the server restarts for its update
	updateNoteAt  time.Time
)

// setTitle sets the window title, adding a hint when an update is waiting
// (the pane with the button is usually hidden).
func setTitle(s string) {
	titleBase = s
	if updateNewer {
		s += "  -  update available: open the left pane"
	}
	setText(hMain, s)
}

// watchForUpdates checks for a newer version now and then.
func watchForUpdates() {
	if _, ok := update.Parse(proto.Version); !ok {
		return // a development build
	}
	asked := false  // this check follows a change of channel, so say how it went
	manual := false // or a click on "Check for updates", which reports for itself
	for {
		channel := releaseChannel.Load()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		rel, err := update.Latest(ctx, int(channel))
		cancel()
		name := update.ChannelName(int(channel))
		if manual {
			var failed *string
			if err != nil {
				s := err.Error()
				failed = &s
			} else {
				latestRelease.Store(&foundRelease{rel, channel})
			}
			lookupError.Store(failed)
			pPostMessage.Call(hMain, wmUpdateLooked, 0, 0)
		}
		switch {
		case manual:
		case err == nil:
			latestRelease.Store(&foundRelease{rel, channel})
			if asked {
				updateProgress("Following " + name + " releases. The newest version is " + rel.Version + ".")
			}
			pPostMessage.Call(hMain, wmUpdateInfo, 0, 0)
		case asked:
			updateProgress("Following " + name + " releases, but the newest version could not be looked up: " + err.Error() + ".")
		}
		if !manual {
			pPostMessage.Call(hMain, wmCheckServers, 0, 0)
		}
		select {
		case <-checkNow: // the channel was changed
			asked, manual = true, false
		case <-checkAsked:
			asked, manual = false, true
		case <-time.After(6 * time.Hour):
			asked, manual = false, false
		}
	}
}

// foundRelease is a published version and the channel it was looked up for.
type foundRelease struct {
	rel     update.Release
	channel int32
}

// liveServer is a connected server that should be updated, with the name
// of its connection.
type liveServer struct {
	l    *link
	name string
}

// updatePlan works out what, if anything, should be updated: the version to
// move to, whether this PC needs it, which of the connected PCs do, and
// which of the other saved servers do.
//
// The version to move to is the one published for the chosen channel.
// This PC's own version stands in when that is not known (or this PC is
// ahead of it), so servers can still be brought level with this PC, but
// only if this PC's version is one the chosen channel runs.
func updatePlan() (target string, client bool, live []liveServer, rest []savedServer) {
	channel := releaseChannel.Load()
	// Whichever of the two the channel would rather run (see update.Pick):
	// following Alpha from a Beta version of the same number, that is the
	// Alpha version, though the Beta one "sorts later".
	published := ""
	if r := latestRelease.Load(); r != nil && r.channel == channel {
		published = r.rel.Version
	}
	target = update.Pick(int(channel), proto.Version, published)
	if target == "" {
		return "", false, nil, nil
	}
	// A Steam Deck is only counted if that version is known to have a
	// Steam Deck server (Mainline versions do not, so far).
	deckToo, piToo, nasToo, batoToo, kinToo := false, false, false, false, false
	if r := latestRelease.Load(); r != nil && r.rel.Version == target {
		deckToo, piToo, nasToo, batoToo, kinToo = r.rel.HasSteamOS(), r.rel.HasPi(), r.rel.HasQNAP(), r.rel.HasBatocera(), r.rel.HasKindle() // (and the same for the other kinds of Linux server)
	}
	for _, tb := range tabs {
		if l := tb.l; l != nil {
			takes := !l.steamos.Load() || (l.pi.Load() && piToo) || (l.nas.Load() && nasToo) || (l.bato.Load() && batoToo) || (l.kin.Load() && kinToo) || (!l.pi.Load() && !l.nas.Load() && !l.bato.Load() && !l.kin.Load() && deckToo)
			if v := l.version.Load(); v != nil && update.Allowed(*v, target) && takes {
				live = append(live, liveServer{l, tb.target.name})
			}
		}
	}
	return target, update.Allowed(proto.Version, target), live, behind(target, deckToo, piToo, nasToo, batoToo, kinToo)
}

// packages is what a version is made of: the setup program, for Windows
// PCs, and if the version has one the server for Steam Decks. Each comes
// with its own signature.
type packages struct {
	version       string
	signature     string
	installer     []byte
	deckSignature string
	deck          []byte // nil if the version has none, or none was needed
	piSignature   string
	pi            []byte // the same, for a Raspberry Pi
	nasSignature  string
	nas           []byte // the same, for a QNAP NAS
	batoSignature string
	bato          []byte // the same, for a Raspberry Pi running Batocera
	kinSignature  string
	kin           []byte // the same, for a Kindle
}

// linuxKind names a kind of Linux server.
func linuxKind(pi, nas, bato, kin bool) string {
	if kin {
		return "Kindle"
	}
	if bato {
		return "Batocera"
	}
	if nas {
		return "QNAP"
	}
	if pi {
		return "Raspberry Pi"
	}
	return "Steam Deck"
}

// suited picks the update for a kind of server.
func (p *packages) suited(steamos, pi, nas, bato, kin bool) (signature string, program []byte, ok bool) {
	if kin {
		return p.kinSignature, p.kin, p.kin != nil
	}
	if bato {
		return p.batoSignature, p.bato, p.bato != nil
	}
	if nas {
		return p.nasSignature, p.nas, p.nas != nil
	}
	if pi {
		return p.piSignature, p.pi, p.pi != nil
	}
	if steamos {
		return p.deckSignature, p.deck, p.deck != nil
	}
	return p.signature, p.installer, true
}

// refreshUpdate shows or hides the Update button.
func refreshUpdate() {
	refreshVersionLine() // the server's version may have just arrived or gone
	target, client, live, rest := updatePlan()
	count := len(live) + len(rest)
	if client {
		count++
	}
	relayToo := relayBehind(target) // the internet relay is counted apart: it is not a PC
	// How many of those moves are to a newer version. The rest go back to
	// an older one, which only happens when leaving Alpha or Beta: the
	// button then says "Switch", and the window title stays quiet about it.
	newer := 0
	if client && update.Newer(target, proto.Version) {
		newer++
	}
	for _, s := range live {
		if v := s.l.version.Load(); v != nil && update.Newer(target, *v) {
			newer++
		}
	}
	for _, o := range rest {
		if o.version == "" || update.Newer(target, o.version) {
			newer++
		}
	}
	if relayToo {
		if st := relayKnown.Load(); st != nil && update.Newer(target, st.version) {
			newer++
		}
	}
	updateOffered, updateNewer = count > 0 || relayToo, newer > 0
	verb := "Update"
	if (relayToo && newer < count+1) || (!relayToo && newer < count) {
		verb = "Switch"
	}
	switch {
	case relayToo && count == 0:
		setText(hUpdate, verb+" the relay to "+target)
	case relayToo && count == 1:
		setText(hUpdate, verb+" 1 PC and the relay to "+target)
	case relayToo:
		setText(hUpdate, verb+" "+strconv.Itoa(count)+" PCs and the relay to "+target)
	case count == 1 && client:
		setText(hUpdate, verb+" to version "+target)
	case count == 1 && len(live) == 1:
		setText(hUpdate, verb+" the remote PC to "+target)
	case count == 1:
		setText(hUpdate, verb+" 1 saved PC to "+target)
	case count == 2 && client && len(live) == 1:
		setText(hUpdate, verb+" both PCs to "+target)
	case count > 1:
		setText(hUpdate, verb+" "+strconv.Itoa(count)+" PCs to "+target)
	}
	enabled := uintptr(1)
	if updating {
		enabled = 0
	}
	pEnableWindow.Call(hUpdate, enabled)
	layout()
	setTitle(titleBase)
}

func updateProgress(s string) {
	updateText.Store(&s)
	pPostMessage.Call(hMain, wmUpdateStatus, 0, 0)
}

// checkForUpdates runs when "Check for updates" is clicked: it looks up the
// newest version on the channel being followed, asks every saved PC which
// version it runs, and says in the pane how this PC and each of them
// stand. Anything behind is then on the Update button as usual.
func checkForUpdates() {
	switch {
	case asking != 0:
		return
	case updating:
		setStatus("An update is under way. Check again when it has finished.")
		return
	}
	if _, ok := update.Parse(proto.Version); !ok {
		setStatus("This is a development build (" + proto.Version + "), which does not look for updates.")
		return
	}
	asking = 1
	setText(hCheck, "Checking...")
	pEnableWindow.Call(hCheck, 0)
	setStatus("Checking for updates...")
	select {
	case checkAsked <- struct{}{}:
	default:
	}
}

// checkReport ends a check the person asked for by saying what it found.
func checkReport() {
	asking = 0
	setText(hCheck, "Check for updates")
	pEnableWindow.Call(hCheck, 1)

	channel := update.ChannelName(int(releaseChannel.Load()))
	target, client, live, rest := updatePlan()
	var lines []string
	if failed := lookupError.Load(); failed != nil {
		lines = append(lines, "The newest "+channel+" version could not be looked up: "+*failed+".")
	} else if r := latestRelease.Load(); r != nil {
		lines = append(lines, "Newest "+channel+" version: "+r.rel.Version+".")
	}
	verdict := func(behind bool) string {
		if behind {
			return ": can be updated"
		}
		return ": up to date"
	}
	lines = append(lines, "This PC, "+proto.Version+verdict(client))
	count := 0
	if client {
		count++
	}
	// The connected PCs, then the saved ones that are not connected.
	connected := map[string]bool{}
	for _, tb := range tabs {
		if tb.l == nil {
			continue
		}
		connected[savedServer{host: tb.target.host, port: tb.target.port}.key()] = true
		v := tb.l.version.Load()
		if v == nil {
			lines = append(lines, tb.target.name+": did not say its version")
			continue
		}
		behind := false
		for _, s := range live {
			behind = behind || s.l == tb.l
		}
		if behind {
			count++
		}
		lines = append(lines, tb.target.name+", "+*v+verdict(behind))
	}
	if list := savedServers.Load(); list != nil {
		for _, o := range *list {
			if connected[o.key()] {
				continue
			}
			behind := false
			for _, b := range rest {
				behind = behind || b.key() == o.key()
			}
			if behind {
				count++
			}
			switch o.state {
			case serverAnswered:
				version := o.version
				if version == "" {
					version = "version not reported"
				}
				lines = append(lines, o.name+", "+version+verdict(behind))
			case serverOld:
				lines = append(lines, o.name+", older than 1.5.0"+verdict(behind))
			case serverBadPassword:
				lines = append(lines, o.name+": saved password not accepted")
			default:
				lines = append(lines, o.name+": not answering")
			}
		}
	}
	lines = append(lines, relayLines(target)...)
	if relayBehind(target) {
		count++
	}
	switch {
	case count > 0 && target != "":
		lines = append(lines, "", "Click the button above to update to "+target+".")
	case lookupError.Load() == nil:
		lines = append(lines, "", "Nothing needs updating.")
	}
	openPane()
	setStatus(strings.Join(lines, "\r\n"))
}

// startUpdate runs when the button is clicked.
func startUpdate() {
	target, client, live, rest := updatePlan()
	relayToo, relayAt, relayWith := relayBehind(target), relayAddress, relayKey
	if updating || (!client && len(live) == 0 && len(rest) == 0 && !relayToo) {
		return
	}
	updating = true
	refreshUpdate()
	openPane()
	go func() {
		done := func(s string) {
			updateText.Store(&s)
			pPostMessage.Call(hMain, wmUpdateDone, 0, 0)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()

		// Only the relay to move: nothing to download here (it fetches
		// its own).
		if relayToo && !client && len(live) == 0 && len(rest) == 0 {
			updateProgress("Updating the internet relay to version " + target + "...")
			line := updateRelay(relayAt, relayWith, target)
			askRelay(relayAt, relayWith)
			done(line)
			return
		}
		updateProgress("Downloading version " + target + "...")
		var rel update.Release
		if r := latestRelease.Load(); r != nil && r.rel.Version == target {
			rel = r.rel
		} else {
			var err error
			if rel, err = update.ByVersion(ctx, target); err != nil {
				done("Version " + target + " could not be found: " + err.Error() + ".")
				return
			}
		}
		installer, signature, err := update.Download(ctx, rel)
		if err != nil {
			done("The update could not be downloaded: " + err.Error() + ".")
			return
		}
		pk := &packages{version: target, signature: signature, installer: installer}
		// A Steam Deck takes its own update, fetched only if one of the
		// servers is a Steam Deck.
		decks, pis, nases, batos, kins := false, false, false, false, false
		for _, s := range live {
			decks = decks || (s.l.steamos.Load() && !s.l.pi.Load() && !s.l.nas.Load() && !s.l.bato.Load() && !s.l.kin.Load())
			kins = kins || s.l.kin.Load()
			pis = pis || s.l.pi.Load()
			nases = nases || s.l.nas.Load()
			batos = batos || s.l.bato.Load()
		}
		for _, o := range rest {
			decks = decks || (o.steamos && !o.pi && !o.nas && !o.bato && !o.kin)
			kins = kins || o.kin
			pis = pis || o.pi
			nases = nases || o.nas
			batos = batos || o.bato
		}
		if kins && rel.HasKindle() {
			if pk.kin, pk.kinSignature, err = update.DownloadKindle(ctx, rel); err != nil {
				pk.kin = nil // said for each Kindle below
				updateProgress("The Kindle update could not be downloaded: " + err.Error() + ". Carrying on with the rest...")
			}
		}
		if batos && rel.HasBatocera() {
			if pk.bato, pk.batoSignature, err = update.DownloadBatocera(ctx, rel); err != nil {
				pk.bato = nil // said for each Batocera server below
				updateProgress("The Batocera update could not be downloaded: " + err.Error() + ". Carrying on with the rest...")
			}
		}
		if nases && rel.HasQNAP() {
			if pk.nas, pk.nasSignature, err = update.DownloadQNAP(ctx, rel); err != nil {
				pk.nas = nil // said for each QNAP NAS below
				updateProgress("The QNAP update could not be downloaded: " + err.Error() + ". Carrying on with the rest...")
			}
		}
		if pis && rel.HasPi() {
			if pk.pi, pk.piSignature, err = update.DownloadPi(ctx, rel); err != nil {
				pk.pi = nil // said for each Raspberry Pi below
				updateProgress("The Raspberry Pi update could not be downloaded: " + err.Error() + ". Carrying on with the rest...")
			}
		}
		if decks && rel.HasSteamOS() {
			if pk.deck, pk.deckSignature, err = update.DownloadSteamOS(ctx, rel); err != nil {
				pk.deck = nil // said for each Steam Deck below
				updateProgress("The Steam Deck update could not be downloaded: " + err.Error() + ". Carrying on with the rest...")
			}
		}

		// The connected servers and the other saved ones, all at once.
		others := make(chan string, 1)
		go func() {
			if len(rest) == 0 {
				others <- ""
				return
			}
			others <- updateServers(rest, pk)
		}()
		if len(live) == 1 {
			updateProgress("Sending version " + target + " to the remote PC...")
		} else if len(live)+len(rest) > 0 {
			updateProgress("Sending version " + target + " to the other PCs...")
		}
		verdicts := make([]string, len(live))
		var wg sync.WaitGroup
		for i, s := range live {
			wg.Add(1)
			go func() {
				defer wg.Done()
				verdicts[i] = pushUpdate(s.l, pk)
			}()
		}
		wg.Wait()
		remote := ""
		switch {
		case len(live) == 1:
			remote = "The remote PC " + verdicts[0]
		case len(live) > 1:
			remote = "Connected PCs:"
			for i, s := range live {
				remote += "\r\n" + s.name + ": " + verdicts[i]
			}
		}
		if lines := <-others; lines != "" {
			if remote != "" {
				remote += "\r\n\r\n"
			}
			remote += "Other saved PCs:\r\n" + lines
		}
		// The internet relay, last: PCs reached through it have been
		// sent their updates through it by now.
		if relayToo {
			updateProgress("Updating the internet relay to version " + target + "...")
			if remote != "" {
				remote += "\r\n\r\n"
			}
			remote += updateRelay(relayAt, relayWith, target)
			askRelay(relayAt, relayWith) // so the button stops counting it
		}
		if !client {
			done(remote)
			return
		}

		dir := filepath.Join(os.TempDir(), "Deskbridge-update")
		os.RemoveAll(dir)
		path := filepath.Join(dir, update.AssetName(target))
		if err := os.MkdirAll(dir, 0700); err == nil {
			err = os.WriteFile(path, installer, 0700)
		}
		if err != nil {
			done(remote + "\r\n\r\nThe update for this PC could not be saved: " + err.Error())
			return
		}
		if remote != "" {
			updateProgress(remote)
		}
		setupFile.Store(&path)
		pPostMessage.Call(hMain, wmRunSetup, 0, 0)
	}()
}

// pushUpdate sends the setup program to a connected server and waits for
// its verdict, which it returns as the end of a sentence about that PC.
func pushUpdate(l *link, pk *packages) string {
	version := pk.version
	signature, installer, ok := pk.suited(l.steamos.Load(), l.pi.Load(), l.nas.Load(), l.bato.Load(), l.kin.Load())
	if !ok {
		return "was not updated: version " + version + " has no " + linuxKind(l.pi.Load(), l.nas.Load(), l.bato.Load(), l.kin.Load()) + " server."
	}
	select { // forget any stale answer
	case <-l.updateResult:
	default:
	}
	send := func(t byte, p []byte) bool {
		select {
		case l.bulk <- [2][]byte{{t}, p}:
			return true
		case <-l.done:
			return false
		}
	}
	ok = send(proto.MsgUpdateBegin, []byte(version+"\n"+signature+"\n"+strconv.Itoa(len(installer))))
	for off := 0; ok && off < len(installer); off += 256 << 10 {
		ok = send(proto.MsgUpdateData, installer[off:min(off+256<<10, len(installer))])
	}
	ok = ok && send(proto.MsgUpdateEnd, nil)
	if !ok {
		return "was not updated: the connection closed."
	}
	select {
	case r := <-l.updateResult:
		if len(r) > 0 && r[0] == 1 {
			return "is installing version " + version + ". Its connection drops for a few seconds while it restarts."
		}
		why := "it gave no reason."
		if len(r) > 1 {
			why = string(r[1:])
		}
		return "was not updated: " + why
	case <-l.done:
		return "was not updated: the connection closed."
	case <-time.After(2 * time.Minute):
		return "did not answer the update request."
	}
}

// updateMessage handles the update-related window messages. It reports
// whether the message was one of them.
func updateMessage(message, wParam uintptr) bool {
	switch message {
	case wmUpdateLooked:
		if asking != 1 {
			break
		}
		// Now the PCs: the saved ones are asked afresh (the connected
		// ones have said already).
		refreshUpdate()
		checkServers()
		if asking = 2; !checking.Load() {
			checkReport()
		}
	case wmUpdateInfo:
		if asking == 2 && !checking.Load() {
			checkReport()
		}
		refreshUpdate()
		if homeShown() { // the cards say which PCs answered
			pInvalidateRect.Call(hView, 0, 0)
		}
	case wmCheckServers:
		checkServers()
	case wmUpdateStatus:
		if s := updateText.Swap(nil); s != nil {
			updateNote, updateNoteAt = *s, time.Now()
			setStatus(*s)
		}
	case wmUpdateDone:
		updating = false
		if s := updateText.Swap(nil); s != nil && *s != "" {
			updateNote, updateNoteAt = *s, time.Now()
			setStatus(*s)
		}
		refreshUpdate()
	case wmRunSetup:
		path := setupFile.Swap(nil)
		if path == nil {
			break
		}
		setStatus("Approve the Windows prompt to update this PC. Deskbridge closes and reopens by itself.")
		r, _, _ := pShellExecute.Call(hMain, uintptr(unsafe.Pointer(u16ptr("runas"))), uintptr(unsafe.Pointer(u16ptr(*path))),
			uintptr(unsafe.Pointer(u16ptr("/silent /relaunch"))), 0, 1)
		if r > 32 {
			pDestroyWindow.Call(hMain) // setup replaces this program once it has exited
			break
		}
		updating = false
		setStatus("This PC was not updated: the Windows prompt was declined. Click Update to try again.")
		refreshUpdate()
	default:
		return false
	}
	return true
}
