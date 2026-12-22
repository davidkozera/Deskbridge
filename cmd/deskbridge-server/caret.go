//go:build windows

package main

import (
	"unsafe"
)

var (
	pGetGUIThreadInfo = user32.NewProc("GetGUIThreadInfo")
	pClientToScreenFn = user32.NewProc("ClientToScreen")
)

// guiThreadInfo is Windows' GUITHREADINFO.
type guiThreadInfo struct {
	size    uint32
	flags   uint32
	active  uintptr
	focus   uintptr
	capture uintptr
	menu    uintptr
	move    uintptr
	caret   uintptr
	rcCaret [4]int32 // left, top, right, bottom, within the caret's window
}

// caretAt is where the typing caret is on the screen being sent, when
// Windows knows: it does for programs that use its own caret (Notepad,
// Word, most older programs) and not for those that draw their own
// (browsers, most newer ones), for which see focus.Tracker.Changed.
func caretAt(s *session) (x, y int, ok bool) {
	info := guiThreadInfo{}
	info.size = uint32(unsafe.Sizeof(info))
	if r, _, _ := pGetGUIThreadInfo.Call(0, uintptr(unsafe.Pointer(&info))); r == 0 || info.caret == 0 {
		return 0, 0, false
	}
	if info.rcCaret[2] <= info.rcCaret[0] && info.rcCaret[3] <= info.rcCaret[1] {
		return 0, 0, false
	}
	pt := [2]int32{info.rcCaret[0], (info.rcCaret[1] + info.rcCaret[3]) / 2}
	if r, _, _ := pClientToScreenFn.Call(info.caret, uintptr(unsafe.Pointer(&pt))); r == 0 {
		return 0, 0, false
	}
	x, y = int(pt[0])-int(s.regionX.Load()), int(pt[1])-int(s.regionY.Load())
	if x < 0 || y < 0 || x >= int(s.regionW.Load()) || y >= int(s.regionH.Load()) {
		return 0, 0, false // on another display
	}
	return x, y, true
}
