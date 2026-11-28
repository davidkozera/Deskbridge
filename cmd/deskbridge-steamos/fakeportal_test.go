//go:build linux

package main

// A stand-in for the desktop's portals, for trying the Wayland path where
// there is no Wayland desktop: it answers the same calls in the same way,
// agrees to everything, hands over a real PipeWire connection, and writes
// down the input it is told about. Driven by a script; skipped otherwise.

import (
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

type fakePortal struct {
	conn *dbus.Conn
	log  *os.File
}

func (f *fakePortal) respond(sender dbus.Sender, options map[string]dbus.Variant, results map[string]dbus.Variant) dbus.ObjectPath {
	token, _ := options["handle_token"].Value().(string)
	who := strings.ReplaceAll(strings.TrimPrefix(string(sender), ":"), ".", "_")
	path := dbus.ObjectPath(portalPath + "/request/" + who + "/" + token)
	go func() {
		time.Sleep(50 * time.Millisecond)
		f.conn.Emit(path, "org.freedesktop.portal.Request.Response", uint32(0), results)
	}()
	return path
}

func (f *fakePortal) CreateSession(sender dbus.Sender, options map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	return f.respond(sender, options, map[string]dbus.Variant{
		"session_handle": dbus.MakeVariant(portalPath + "/session/x/deskbridge")}), nil
}

func (f *fakePortal) SelectDevices(sender dbus.Sender, session dbus.ObjectPath, options map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	t, _ := options["restore_token"].Value().(string)
	fmt.Fprintf(f.log, "devices types=%v persist=%v token=%q\n", options["types"].Value(), options["persist_mode"].Value(), t)
	return f.respond(sender, options, map[string]dbus.Variant{}), nil
}

func (f *fakePortal) SelectSources(sender dbus.Sender, session dbus.ObjectPath, options map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	return f.respond(sender, options, map[string]dbus.Variant{}), nil
}

type fakeStream struct {
	Node  uint32
	Props map[string]dbus.Variant
}

func (f *fakePortal) Start(sender dbus.Sender, session dbus.ObjectPath, parent string, options map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	type size struct{ W, H int32 }
	return f.respond(sender, options, map[string]dbus.Variant{
		"devices":       dbus.MakeVariant(uint32(3)),
		"restore_token": dbus.MakeVariant("token-for-next-time"),
		// The desktop counts the screen as half the picture's size, as
		// a desktop scaled to 200% would.
		"streams": dbus.MakeVariant([]fakeStream{{42, map[string]dbus.Variant{"size": dbus.MakeVariant(size{640, 400})}}}),
	}), nil
}

func (f *fakePortal) OpenPipeWireRemote(session dbus.ObjectPath, options map[string]dbus.Variant) (dbus.UnixFD, *dbus.Error) {
	c, err := net.Dial("unix", os.Getenv("XDG_RUNTIME_DIR")+"/pipewire-0")
	if err != nil {
		return 0, dbus.MakeFailedError(err)
	}
	file, err := c.(*net.UnixConn).File()
	if err != nil {
		return 0, dbus.MakeFailedError(err)
	}
	return dbus.UnixFD(file.Fd()), nil
}

func (f *fakePortal) NotifyPointerMotionAbsolute(session dbus.ObjectPath, options map[string]dbus.Variant, stream uint32, x, y float64) *dbus.Error {
	fmt.Fprintf(f.log, "motion stream=%d x=%.1f y=%.1f\n", stream, x, y)
	return nil
}

func (f *fakePortal) NotifyPointerButton(session dbus.ObjectPath, options map[string]dbus.Variant, button int32, state uint32) *dbus.Error {
	fmt.Fprintf(f.log, "button %d state=%d\n", button, state)
	return nil
}

func (f *fakePortal) NotifyPointerAxisDiscrete(session dbus.ObjectPath, options map[string]dbus.Variant, axis uint32, steps int32) *dbus.Error {
	fmt.Fprintf(f.log, "axis %d steps=%d\n", axis, steps)
	return nil
}

func (f *fakePortal) NotifyKeyboardKeycode(session dbus.ObjectPath, options map[string]dbus.Variant, keycode int32, state uint32) *dbus.Error {
	fmt.Fprintf(f.log, "key %d state=%d\n", keycode, state)
	return nil
}

func TestRunFakePortal(t *testing.T) {
	out := os.Getenv("DESKBRIDGE_FAKE_PORTAL")
	if out == "" {
		t.Skip("not asked to stand in for the desktop")
	}
	conn, err := dbus.Connect(busAddress())
	if err != nil {
		t.Fatal(err)
	}
	log, err := os.Create(out)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakePortal{conn, log}
	conn.Export(f, portalPath, remoteDesk)
	conn.Export(f, portalPath, screenCast)
	if reply, err := conn.RequestName(portalName, dbus.NameFlagDoNotQueue); err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		t.Fatal("could not take the portal's name:", err, reply)
	}
	time.Sleep(25 * time.Second)
}
