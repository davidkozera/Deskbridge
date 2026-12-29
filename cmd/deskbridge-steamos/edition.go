//go:build linux

package main

import "deskbridge/internal/update"

// edition says which kind of computer this program was built for. The
// program is one and the same; the edition decides how it finds the
// screen, where it keeps itself, and which updates it takes.
//
//	steamos  a Steam Deck: a signed-in user's own service, reading the
//	         screen through Game mode or the desktop
//	pi       a Raspberry Pi running RetroPie: a service of the whole
//	         system, reading the display directly (see pi.go)
//	qnap     a QNAP NAS: an app from App Center, showing HD Station's
//	         screen (see qnap.go)
//	batocera a Raspberry Pi running Batocera: one of Batocera's user
//	         services, reading the display directly (see batocera.go)
//
// Set when the program is built (-ldflags "-X main.edition=pi").
var edition = "steamos"

func isPi() bool   { return edition == "pi" }
func isQNAP() bool { return edition == "qnap" }

func isBatocera() bool { return edition == "batocera" }

// selfStarting reports whether this edition puts itself in the
// background and keeps to its own folder, there being no service manager
// to do it (see qnap.go).
func selfStarting() bool { return isQNAP() || isBatocera() }

// hasPad reports whether this edition can be a game controller for its
// clients (see gamepad.go).
func hasPad() bool { return isPi() || isBatocera() }

// programName is the name the program is installed under.
func programName() string {
	switch {
	case isPi():
		return update.PiAsset
	case isQNAP():
		return update.QNAPAsset
	case isBatocera():
		return update.BatoceraAsset
	}
	return update.SteamOSAsset
}

// deviceName is what the computer is called in what is said to people.
func deviceName() string {
	switch {
	case isPi():
		return "Raspberry Pi"
	case isQNAP():
		return "QNAP NAS"
	case isBatocera():
		return "Batocera"
	}
	return "Steam Deck"
}

func systemName() string {
	switch {
	case isPi():
		return "Raspberry Pi"
	case isQNAP():
		return "QNAP (HD Station)"
	case isBatocera():
		return "Batocera"
	}
	return "SteamOS"
}

// versionMark follows the version number in what clients are told this
// server's version is, so that a client knows which update it takes.
func versionMark() string {
	switch {
	case isPi():
		return update.PiMark
	case isQNAP():
		return update.QNAPMark
	case isBatocera():
		return update.BatoceraMark
	}
	return update.SteamOSMark
}
