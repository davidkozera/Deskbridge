//go:build windows

package main

import "deskbridge/internal/proto"

// Games at full size, for a connection to a Batocera server.
//
// A Batocera server reads its screen at half size while a game runs: a
// game is drawn small and blown up, so little is lost, and it is a
// quarter of the work for a small computer to read, encode and send. A
// server that does this says so (proto.Feat2GameSize), and a connection
// to it can then ask for games at full size, from the menu of its tab
// ("Show games at full size"). The choice is kept with the saved
// connection, and told to the server each time the connection is made.
// It is offered for no other kind of server.

const wmGameSize = wmApp + 34 // main: a connection's server shows games at half size unless asked; wParam is the connection's id

// fullGamesFor is whether a tab's connection is set to games at full
// size: kept with the saved connection, or with the tab if it is not a
// saved one. UI thread.
func fullGamesFor(tb *tab) bool {
	if i := findComputer(tb.target.name); i >= 0 {
		return computers[i].fullGames
	}
	return tb.fullGames
}

// sendGameSize tells a tab's server what its connection is set to.
func sendGameSize(tb *tab) {
	if tb.l == nil || !tb.l.gameSize.Load() {
		return
	}
	v := byte(0)
	if fullGamesFor(tb) {
		v = 1
	}
	sendTo(tb.l, proto.MsgGameSize, []byte{v})
}

// gameSizePicked turns "Show games at full size" on or off for a tab's
// connection, tells the server, and says what that means.
func gameSizePicked(tb *tab) {
	on := !fullGamesFor(tb)
	if i := findComputer(tb.target.name); i >= 0 {
		computers[i].fullGames = on
		saveSettings()
	} else {
		tb.fullGames = on
	}
	sendGameSize(tb)
	if on {
		setTabStatus(tb, tb.target.name+" will show games at full size. Expect fewer pictures a second than at half size: there is four times as much for it to read, encode and send. It changes within a second or two.")
	} else {
		setTabStatus(tb, tb.target.name+" will show games at half size, which is quicker; its menus stay at full size. It changes within a second or two.")
	}
}
