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
//
// Set when the program is built (-ldflags "-X main.edition=pi").
var edition = "steamos"

func isPi() bool { return edition == "pi" }

// programName is the name the program is installed under.
func programName() string {
	if isPi() {
		return update.PiAsset
	}
	return update.SteamOSAsset
}

// deviceName is what the computer is called in what is said to people.
func deviceName() string {
	if isPi() {
		return "Raspberry Pi"
	}
	return "Steam Deck"
}

func systemName() string {
	if isPi() {
		return "Raspberry Pi"
	}
	return "SteamOS"
}

// versionMark follows the version number in what clients are told this
// server's version is, so that a client knows which update it takes.
func versionMark() string {
	if isPi() {
		return update.PiMark
	}
	return update.SteamOSMark
}
