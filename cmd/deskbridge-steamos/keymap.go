//go:build linux

package main

// The client sends keys as a Windows keyboard reports them: a scan code,
// whether it is one of the "extended" keys, and Windows' own name for the
// key (its virtual-key code). Linux numbers keys its own way. For the main
// block the two agree; the rest are listed here.

var extendedKeys = map[uint16]int{
	0x1C: 96,  // keypad Enter
	0x1D: 97,  // right Ctrl
	0x35: 98,  // keypad /
	0x37: 99,  // Print Screen
	0x38: 100, // right Alt
	0x47: 102, // Home
	0x48: 103, // Up
	0x49: 104, // Page Up
	0x4B: 105, // Left
	0x4D: 106, // Right
	0x4F: 107, // End
	0x50: 108, // Down
	0x51: 109, // Page Down
	0x52: 110, // Insert
	0x53: 111, // Delete
	0x5B: 125, // left Windows key
	0x5C: 126, // right Windows key
	0x5D: 127, // menu key
	0x20: 113, // mute
	0x2E: 114, // volume down
	0x30: 115, // volume up
	0x22: 164, // play/pause
	0x24: 166, // stop
	0x10: 165, // previous track
	0x19: 163, // next track
	0x46: 119, // Ctrl+Pause (Break)
	0x32: 172, // browser home
}

var otherKeys = map[uint16]int{
	0x64: 183, 0x65: 184, 0x66: 185, 0x67: 186, 0x68: 187, 0x69: 188, // F13-F18
	0x6A: 189, 0x6B: 190, 0x6C: 191, 0x6D: 192, 0x6E: 193, 0x76: 194, // F19-F24
	0x70: 93, 0x73: 89, 0x79: 92, 0x7B: 94, 0x7D: 124, // Japanese keys
}

// linuxKey turns a key from the client into Linux's code for it, or 0 if
// there is none.
func linuxKey(vk, scan uint16, extended bool) int {
	switch vk {
	case 0x13: // Pause, which shares a scan code with Num Lock
		return 119
	case 0x90: // Num Lock
		return 69
	case 0x2C: // Print Screen, reported in more than one way
		return 99
	}
	if extended {
		if k, ok := extendedKeys[scan]; ok {
			return k
		}
	}
	if scan >= 1 && scan <= 0x58 {
		return int(scan)
	}
	return otherKeys[scan]
}
