//go:build linux

package main

import "deskbridge/internal/update"

// edition says which kind of computer this program was built for. The
// program is one and the same; the edition decides how it finds the
// screen, where it keeps itself, and which updates it takes.
//
//	steamos  a Steam Deck: a signed-in user's own service, reading the
//	         screen through Game mode or the desktop
//	qnap     a QNAP NAS: an app from App Center, showing HD Station's
//	         screen (see qnap.go)
//	batocera a Raspberry Pi running Batocera: one of Batocera's user
//	         services, reading the display directly (see batocera.go)
//	kindle   a jailbroken Kindle: started by a job of the Kindle's own
//	         system, reading its e-ink screen (see kindle.go)
//
// Set when the program is built (-ldflags "-X main.edition=pi").
var edition = "steamos"

func isQNAP() bool { return edition == "qnap" }

func isBatocera() bool { return edition == "batocera" }

func isKindle() bool { return edition == "kindle" }

// selfStarting reports whether this edition puts itself in the
// background and keeps to its own folder, there being no service manager
// to do it (see qnap.go).
func selfStarting() bool { return isQNAP() || isBatocera() || isKindle() }

// hasPad reports whether this edition can be a game controller for its
// clients (see gamepad.go).
func hasPad() bool { return isBatocera() }

// programName is the name the program is installed under.
func programName() string {
	switch {
	case isQNAP():
		return update.QNAPAsset
	case isBatocera():
		return update.BatoceraAsset
	case isKindle():
		return update.KindleAsset
	}
	return update.SteamOSAsset
}

// deviceName is what the computer is called in what is said to people.
func deviceName() string {
	switch {
	case isQNAP():
		return "QNAP NAS"
	case isBatocera():
		return "Batocera"
	case isKindle():
		return "Kindle"
	}
	return "Steam Deck"
}

func systemName() string {
	switch {
	case isQNAP():
		return "QNAP (HD Station)"
	case isBatocera():
		return "Batocera"
	case isKindle():
		return "Kindle"
	}
	return "SteamOS"
}

// versionMark follows the version number in what clients are told this
// server's version is, so that a client knows which update it takes.
func versionMark() string {
	switch {
	case isQNAP():
		return update.QNAPMark
	case isBatocera():
		return update.BatoceraMark
	case isKindle():
		return update.KindleMark
	}
	return update.SteamOSMark
}
