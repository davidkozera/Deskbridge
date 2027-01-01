//go:build linux

package main

// Updating: a client can send this server a newer copy of itself, as it
// sends Windows servers their setup program. The copy must carry the
// publisher's signature for the Steam Deck server of that version (see
// internal/update), and the version must be one this server may move to: a
// newer one, or a more settled release channel's. Then it replaces its own
// file and starts again, which drops connections for a few seconds.

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"deskbridge/internal/proto"
	"deskbridge/internal/update"
)

var installing atomic.Bool

// updateReceiver takes one update as it arrives over a connection.
type updateReceiver struct {
	c         *proto.Conn
	who       string
	version   string
	signature string
	size      int
	data      []byte
	active    bool
}

func (u *updateReceiver) refuse(why string) {
	u.active, u.data = false, nil
	log.Printf("%s: update refused: %s", u.who, why)
	u.c.Send(proto.MsgUpdateResult, true, append([]byte{0}, why...))
}

// handle deals with a message if it is part of an update, and reports
// whether it was.
func (u *updateReceiver) handle(t byte, p []byte) bool {
	switch t {
	case proto.MsgUpdateBegin:
		parts := strings.Split(string(p), "\n")
		u.active, u.data = false, nil
		if len(parts) != 3 {
			u.refuse("the update was not described properly.")
			return true
		}
		size, err := strconv.Atoi(parts[2])
		switch {
		case err != nil || size < 1 || size > update.MaxInstaller:
			u.refuse("the update is not a sensible size.")
		case parts[0] == proto.Version:
			u.refuse("it already runs version " + proto.Version + ".")
		case !update.Allowed(proto.Version, parts[0]):
			u.refuse("it runs version " + proto.Version + ", which cannot be replaced by version " + parts[0] + ".")
		case installing.Load():
			u.refuse("it is already installing an update.")
		default:
			u.version, u.signature, u.size = parts[0], parts[1], size
			u.data = make([]byte, 0, size)
			u.active = true
		}
	case proto.MsgUpdateData:
		if u.active {
			if len(u.data)+len(p) > u.size {
				u.refuse("more arrived than was announced.")
			} else {
				u.data = append(u.data, p...)
			}
		}
	case proto.MsgUpdateEnd:
		if !u.active {
			return true
		}
		u.active = false
		data := u.data
		u.data = nil
		switch {
		case len(data) != u.size:
			u.refuse("the update arrived incomplete.")
		case verifyOwn(u.version, data, u.signature) != nil:
			switch {
			case update.Verify(u.version, data, u.signature) == nil:
				// The genuine setup program, but the one for Windows.
				u.refuse("it is a " + deviceName() + " and was sent the Windows setup program. Update the Deskbridge client first; newer ones send a " + deviceName() + " its own update.")
			case update.VerifySteamOS(u.version, data, u.signature) == nil || update.VerifyPi(u.version, data, u.signature) == nil || update.VerifyQNAP(u.version, data, u.signature) == nil || update.VerifyBatocera(u.version, data, u.signature) == nil || update.VerifyKindle(u.version, data, u.signature) == nil:
				// Genuine, but for the other kind of Linux server.
				u.refuse("it is a " + deviceName() + " and was sent the update for another kind of computer. Update the Deskbridge client first.")
			default:
				u.refuse(update.ErrBadSignature.Error() + ".")
			}
		case !bytes.HasPrefix(data, []byte("\x7fELF")):
			u.refuse("the update is not a program this " + deviceName() + " can run.")
		case !installing.CompareAndSwap(false, true):
			u.refuse("it is already installing an update.")
		default:
			if err := replaceSelf(data); err != nil {
				installing.Store(false)
				u.refuse("the new version could not be put in place: " + err.Error() + ".")
				return true
			}
			log.Printf("%s: installing version %s", u.who, u.version)
			u.c.Send(proto.MsgUpdateResult, true, []byte{1})
			go restartSelf()
		}
	default:
		return false
	}
	return true
}

// verifyOwn checks an update against the signature for this kind of
// server: a Steam Deck takes the Steam Deck server, a QNAP NAS the QNAP
// server, a Batocera the Batocera server, a Kindle the Kindle server, and
// none another's.
func verifyOwn(version string, program []byte, signature string) error {
	if isQNAP() {
		return update.VerifyQNAP(version, program, signature)
	}
	if isBatocera() {
		return update.VerifyBatocera(version, program, signature)
	}
	if isKindle() {
		return update.VerifyKindle(version, program, signature)
	}
	return update.VerifySteamOS(version, program, signature)
}

func selfPath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(exe)
}

// replaceSelf swaps this program's file for the new one. The copy that is
// running carries on from the old file until it restarts.
func replaceSelf(program []byte) error {
	if isKindle() {
		return kindleReplace(program) // kept on the Kindle's drive, with the one before to go back to
	}
	exe, err := selfPath()
	if err != nil {
		return err
	}
	tmp := exe + ".new"
	if err := os.WriteFile(tmp, program, 0755); err != nil {
		return err
	}
	if err := os.Rename(tmp, exe); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// restartSelf starts the new version in place of this one.
func restartSelf() {
	time.Sleep(700 * time.Millisecond) // let the answer reach the client
	if isKindle() {
		kindleRestart() // (comes back only if the new version could not be started)
		return
	}
	if os.Getenv("INVOCATION_ID") != "" {
		// Started by the service manager, which starts it again (the
		// service is set to restart whenever it stops).
		os.Exit(0)
	}
	if exe, err := selfPath(); err == nil {
		err = syscall.Exec(exe, os.Args, os.Environ())
		log.Print("could not start the new version: ", err)
	}
	os.Exit(1)
}
