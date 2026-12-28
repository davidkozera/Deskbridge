//go:build windows

package main

// The internet relay in the client's care, alongside the PCs.
//
// The relay keeps itself up to date (see internal/selfupdate): it can be
// asked which version it and its UDP hop are, and told to move to a
// version, by anyone who holds its key, which this client does. So
// "Check for updates" lists it with the PCs, the Update button counts it,
// and an update moves it too: last, since PCs reached through it are sent
// their updates through it.

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"deskbridge/internal/relay"
	"deskbridge/internal/update"
)

// relayState is what the last check found out about the relay.
type relayState struct {
	address    string // which relay it was asked of
	version    string // "" if it did not say
	hop        string // its UDP hop's version: "" for no hop, "?" if the hop did not answer
	tooOld     bool   // from before it could say its version or update itself
	err        string // it could not be asked at all
	autoUpdate bool
}

var relayKnown atomic.Pointer[relayState]

// askRelay finds out about the relay. Any goroutine; the address and key
// are the UI thread's copies.
func askRelay(address, key string) {
	if address == "" {
		relayKnown.Store(nil)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	st, err := relay.Status(ctx, address, key)
	now := &relayState{address: address}
	switch {
	case errors.Is(err, relay.ErrNoStatus):
		now.tooOld = true
	case err != nil:
		now.err = err.Error()
	default:
		now.version, now.autoUpdate = st["version"], st["autoupdate"] == "1"
		if st["udp"] != "" || st["hopversion"] != "" {
			now.hop = st["hopversion"]
			if now.hop == "" {
				now.hop = "?"
			}
		}
		if _, ok := update.Parse(now.version); !ok {
			now.version = "" // a development build, or nothing said
		}
	}
	relayKnown.Store(now)
}

// relayVersionShown is what the bottom of the pane says of the relay's
// version. UI thread.
func relayVersionShown() string {
	st := relayKnown.Load()
	switch {
	case st == nil || st.address != relayAddress:
		return "checking..."
	case st.tooOld:
		return "an older version (not reported)"
	case st.err != "":
		return "not answering"
	case st.version == "":
		return "version not reported"
	}
	return st.version
}

// refreshRelayVersion asks the relay its version again, in the
// background, and has the pane brought up to date when it has answered:
// for when a relay has just been set, or a connection through it has just
// been made (it may have been restarted, or have updated itself, since
// it was last asked). UI thread.
func refreshRelayVersion() {
	address, key := relayAddress, relayKey
	if address == "" {
		relayKnown.Store(nil)
		return
	}
	go func() {
		askRelay(address, key)
		pPostMessage.Call(hMain, wmUpdateInfo, 0, 0)
	}()
}

// relayBehind reports whether the relay, or its hop, should be moved to
// target. UI thread.
func relayBehind(target string) bool {
	st := relayKnown.Load()
	if st == nil || st.address != relayAddress || target == "" || st.version == "" {
		return false
	}
	// Only to a version known to have a relay to fetch.
	if r := latestRelease.Load(); r == nil || r.rel.Version != target || !r.rel.HasRelay() {
		return false
	}
	if update.Allowed(st.version, target) {
		return true
	}
	_, hopOK := update.Parse(st.hop)
	return hopOK && update.Allowed(st.hop, target)
}

// relayLines says what is known of the relay, for "Check for updates".
func relayLines(target string) []string {
	st := relayKnown.Load()
	if relayAddress == "" || st == nil || st.address != relayAddress {
		return nil
	}
	switch {
	case st.tooOld:
		return []string{"Internet relay: too old to say its version or to update itself. Move it to this version once by hand (see INTERNET in the README); after that it is updated from here."}
	case st.err != "":
		return []string{"Internet relay: not answering (" + st.err + ")"}
	case st.version == "":
		return []string{"Internet relay: did not say its version"}
	}
	verdict := func(v string) string {
		if target != "" && update.Allowed(v, target) && relayBehind(target) {
			return ": can be updated"
		}
		return ": up to date"
	}
	lines := []string{"Internet relay, " + st.version + verdict(st.version)}
	switch {
	case st.hop == "?":
		lines = append(lines, "Relay's UDP hop: not answering")
	case st.hop != "":
		if _, ok := update.Parse(st.hop); ok {
			lines = append(lines, "Relay's UDP hop, "+st.hop+verdict(st.hop))
		} else {
			lines = append(lines, "Relay's UDP hop, "+st.hop)
		}
	}
	return lines
}

// updateRelay tells the relay to move to version and says how that went,
// in a line for the pane. Any goroutine; the address and key are the UI
// thread's copies.
func updateRelay(address, key, version string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	said, err := relay.Update(ctx, address, key, version)
	switch {
	case errors.Is(err, relay.ErrCannotUpdate):
		return "Internet relay: too old to update itself. Move it to this version once by hand (see INTERNET in the README)."
	case err != nil:
		return "Internet relay: could not be told to update: " + err.Error() + "."
	case said != "started":
		return "Internet relay: " + said + "."
	}
	// It fetches the version, checks it and restarts into it: a few
	// seconds. Watch for it to say it is the new version.
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); {
		time.Sleep(2 * time.Second)
		c, done := context.WithTimeout(context.Background(), 4*time.Second)
		st, err := relay.Status(c, address, key)
		done()
		if err != nil {
			continue // restarting
		}
		if st["version"] == version {
			line := "Internet relay: now version " + version + "."
			if hop := st["hopversion"]; hop != "" && hop != version {
				line += " Its UDP hop is still " + hop + " (it follows within a minute, or at its next restart)."
			}
			return line + " Connections through it dropped for a moment and come back by themselves."
		}
		if why := st["update"]; len(why) > 12 && why[:12] == "not updated:" {
			return "Internet relay: " + why + "."
		}
	}
	return "Internet relay: told to update to " + version + ", but it has not said it is done. Check again in a minute."
}
