//go:build windows

package main

// A colour and an icon for each connection, to tell its tab from the
// others at a glance. They are chosen from the menu that opens with a
// right-click on the tab (or on the connection's card on the home screen)
// and are kept with the saved connection.

import (
	"unsafe"
)

// tabColour is one of the colours on offer. Each has two shades: one that
// shows on a light theme and one on a dark.
type tabColour struct {
	name        string
	light, dark uint32
}

// The first is "none". The order is what the settings file's numbers mean,
// so new ones go at the end.
var tabColours = []tabColour{
	{"None", 0, 0},
	{"Red", rgb(209, 52, 56), rgb(240, 100, 100)},
	{"Orange", rgb(218, 110, 20), rgb(245, 150, 70)},
	{"Yellow", rgb(190, 150, 0), rgb(240, 205, 70)},
	{"Green", rgb(30, 140, 60), rgb(95, 200, 120)},
	{"Teal", rgb(0, 135, 135), rgb(70, 200, 200)},
	{"Blue", rgb(0, 110, 210), rgb(95, 165, 250)},
	{"Purple", rgb(125, 75, 200), rgb(175, 135, 245)},
	{"Pink", rgb(200, 60, 140), rgb(245, 125, 190)},
	{"Grey", rgb(110, 110, 110), rgb(170, 170, 170)},
}

// tabIcon is one of the icons on offer, from Windows' own icon font.
type tabIcon struct{ name, glyph string }

// The first is "none"; as with the colours, new ones go at the end.
var tabIcons = []tabIcon{
	{"None", ""},
	{"Desktop PC", ""},
	{"Laptop", ""},
	{"Tablet", ""},
	{"Screen", ""},
	{"Game", ""},
	{"Home", ""},
	{"Work", ""},
	{"School", ""},
	{"Globe", ""},
	{"Cloud", ""},
	{"Star", ""},
	{"Heart", ""},
	{"Folder", ""},
	{"Cog", ""},
	{"Tools", ""},
	{"Music", ""},
}

// styleOf is a connection's colour and icon: the saved connection's, or
// for one that is not saved, what was chosen on its tab.
func styleOf(name string, tb *tab) (colour, icon int) {
	if i := findComputer(name); i >= 0 {
		colour, icon = computers[i].colour, computers[i].icon
	} else if tb != nil {
		colour, icon = tb.colour, tb.icon
	}
	if colour < 0 || colour >= len(tabColours) {
		colour = 0
	}
	if icon < 0 || icon >= len(tabIcons) {
		icon = 0
	}
	return colour, icon
}

// shade is a colour as it should look on the theme in use; ok is false for
// "none".
func shade(colour int) (c uint32, ok bool) {
	if colour <= 0 || colour >= len(tabColours) || look.contrast {
		return 0, false
	}
	if look.dark {
		return tabColours[colour].dark, true
	}
	return tabColours[colour].light, true
}

// styleMenu shows the menu for choosing a connection's colour and icon, at
// a place on the screen, and applies the choice. tb is its tab, if it has
// one. closable adds "Close tab".
func styleMenu(name string, tb *tab, x, y int32) {
	menu, _, _ := pCreatePopupMenu.Call()
	colours, _, _ := pCreatePopupMenu.Call()
	icons, _, _ := pCreatePopupMenu.Call()
	if menu == 0 || colours == 0 || icons == 0 {
		return
	}
	defer pDestroyMenu.Call(menu) // takes the two inside it along
	const popup, checked, separator = 0x0010, 0x0008, 0x0800
	const colourBase, iconBase, closeID, wakeID, relayOnlyID, gameSizeID = 100, 200, 1, 2, 3, 4
	colour, icon := styleOf(name, tb)
	for i, c := range tabColours {
		flags := uintptr(0)
		if i == colour {
			flags = checked
		}
		pAppendMenu.Call(colours, flags, uintptr(colourBase+i), uintptr(unsafe.Pointer(u16ptr(c.name))))
	}
	for i, c := range tabIcons {
		flags := uintptr(0)
		if i == icon {
			flags = checked
		}
		pAppendMenu.Call(icons, flags, uintptr(iconBase+i), uintptr(unsafe.Pointer(u16ptr(c.name))))
	}
	pAppendMenu.Call(menu, popup, colours, uintptr(unsafe.Pointer(u16ptr("Colour"))))
	pAppendMenu.Call(menu, popup, icons, uintptr(unsafe.Pointer(u16ptr("Icon"))))
	// A saved PC can be set to be reached through the internet relay
	// always, never by its own address (see relayOnlyPicked).
	if i := findComputer(name); i >= 0 {
		const greyed = 0x0001
		flags, text := uintptr(0), "Always connect through the internet relay"
		if computers[i].relayOnly {
			flags = checked
		} else if relayAddress == "" {
			flags, text = greyed, text+" (no relay code is set)"
		}
		pAppendMenu.Call(menu, separator, 0, 0)
		pAppendMenu.Call(menu, flags, relayOnlyID, uintptr(unsafe.Pointer(u16ptr(text))))
	}
	// A Batocera server shows games at half size, which is quicker; a
	// connection to one can ask for full size (see gamesize.go). Offered
	// only on the tab of such a connection while it is connected.
	if tb != nil && tb.l != nil && tb.l.gameSize.Load() {
		flags := uintptr(0)
		if fullGamesFor(tb) {
			flags = checked
		}
		pAppendMenu.Call(menu, separator, 0, 0)
		pAppendMenu.Call(menu, flags, gameSizeID, uintptr(unsafe.Pointer(u16ptr("Show games at full size (slower)"))))
	}
	// "Wake up" is for a saved PC that is not connected.
	if findComputer(name) >= 0 && (tb == nil || tb.l == nil) {
		pAppendMenu.Call(menu, separator, 0, 0)
		pAppendMenu.Call(menu, 0, wakeID, uintptr(unsafe.Pointer(u16ptr("Wake up"))))
	}
	if tb != nil {
		pAppendMenu.Call(menu, separator, 0, 0)
		pAppendMenu.Call(menu, 0, closeID, uintptr(unsafe.Pointer(u16ptr("Close tab"))))
	}
	barMenu = true // in full screen, the toolbar stays while its menu is open
	// TPM_RETURNCMD | TPM_NONOTIFY | TPM_RIGHTBUTTON: just tell us what was picked.
	choice, _, _ := pTrackPopupMenu.Call(menu, 0x0100|0x0080|0x0002, uintptr(x), uintptr(y), 0, hMain, 0)
	barMenu = false
	switch c := int(choice); {
	case c == wakeID:
		wakeAsked(name)
		return
	case c == relayOnlyID:
		relayOnlyPicked(name, tb)
		return
	case c == gameSizeID && tb != nil:
		if tabByID(tb.id) == tb {
			gameSizePicked(tb)
		}
		return
	case c == closeID && tb != nil:
		if tabByID(tb.id) == tb {
			closeTab(tb)
		}
		return
	case c >= iconBase && c < iconBase+len(tabIcons):
		icon = c - iconBase
	case c >= colourBase && c < colourBase+len(tabColours):
		colour = c - colourBase
	default:
		return
	}
	if tb != nil {
		tb.colour, tb.icon = colour, icon
	}
	if i := findComputer(name); i >= 0 {
		computers[i].colour, computers[i].icon = colour, icon
		saveSettings()
	}
	pInvalidateRect.Call(hTabs, 0, 0)
	pInvalidateRect.Call(hView, 0, 0) // the home screen's cards show them too
}
