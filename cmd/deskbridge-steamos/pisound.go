//go:build linux

package main

// Sound from a Raspberry Pi running RetroPie.
//
// On such a Pi there is no sound system to ask for a copy of what is
// playing: the game menu and the emulators play straight through ALSA,
// Linux's own sound layer, to the HDMI output. But ALSA lets what
// "the default output" means be defined, and has a piece (its "file"
// plugin) that passes sound on to an output while handing a copy to a
// program. So the installer redefines the default output, for the user
// who runs RetroPie, as: bring the sound to one fixed form (48,000
// samples a second, two channels, 16 bits), give a copy to this program
// run as "soundtap", and play it through whatever the default output
// was before. Nothing else about the Pi's sound is changed, and the
// television plays exactly what it did.
//
// "soundtap" is a few lines: it reads the copy and hands it, piece by
// piece, to the server through a socket. It never makes whatever is
// playing wait: if the server is not running, or not keeping up, the
// pieces are dropped. (And if this program has been removed without the
// sound setup being put back, the command in the setup swallows the copy
// itself, so that games still play.)
//
// The change is to one file, .asoundrc in that user's home folder,
// between two marked lines, and uninstalling takes it out again. A copy
// of the file as it was is kept beside it. Choosing a sound output in
// RetroPie's own audio settings rewrites that file and so removes the
// tap: running the installer again puts it back.

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	tapBegin = "# >>> Deskbridge sound tap >>> (added by deskbridge-pi install; taken out by uninstall)"
	tapEnd   = "# <<< Deskbridge sound tap <<<"
	// What the default output was is kept under this name.
	tapReal = "deskbridge_real"
)

func soundSocket() string {
	if p := os.Getenv("DESKBRIDGE_SOUND_SOCKET"); p != "" {
		return p // (for trying things out)
	}
	return "/run/deskbridge/sound.sock"
}

func uidOf(info fs.FileInfo) uint32 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return st.Uid
	}
	return 0
}

// ---------- the tap's two ends ----------

// soundTap is the program the sound setup runs: it passes what it is
// given on standard input to the server, a fiftieth of a second at a
// time, and never holds up whoever is giving it.
func soundTap() {
	to := &net.UnixAddr{Name: soundSocket(), Net: "unixgram"}
	var conn *net.UnixConn
	chunk := make([]byte, 3840)
	for {
		if _, err := io.ReadFull(os.Stdin, chunk); err != nil {
			return // whatever was playing has stopped
		}
		if conn == nil {
			if conn, _ = net.DialUnix("unixgram", nil, to); conn == nil {
				continue // no server to give it to: dropped
			}
		}
		conn.SetWriteDeadline(time.Now().Add(2 * time.Millisecond))
		if _, err := conn.Write(chunk); err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
			conn.Close()
			conn = nil // the server went: look for it again with the next piece
		}
	}
}

// startSoundTap has the server listen for what the taps send, and give
// it to the clients that are listening. Returns at once.
func startSoundTap() {
	path := soundSocket()
	os.MkdirAll(filepath.Dir(path), 0755)
	os.Remove(path)
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		log.Print("sound: the tap's socket could not be made: ", err)
		return
	}
	os.Chmod(path, 0666) // whoever runs the games must be able to write to it
	go func() {
		buf := make([]byte, 8192)
		for {
			n, _, err := conn.ReadFromUnix(buf)
			if err != nil {
				log.Print("sound: the tap's socket stopped: ", err)
				return
			}
			if n == 3840 {
				sound.spread(append([]byte(nil), buf[:n]...))
			}
		}
	}()
}

// ---------- the sound setup ----------

// tapBlock is what is added to the user's sound setup: real names what
// the default output was.
func tapBlock(real, program string) string {
	return tapBegin + "\n" +
		"pcm.!default {\n" +
		"    type plug\n" +
		"    slave { pcm \"deskbridge_tap\" rate 48000 channels 2 format S16_LE }\n" +
		"}\n" +
		"pcm.deskbridge_tap {\n" +
		"    type file\n" +
		"    slave.pcm { type plug slave.pcm \"" + real + "\" }\n" +
		"    file \"| " + program + " soundtap 2>/dev/null || cat >/dev/null\"\n" +
		"    format \"raw\"\n" +
		"}\n" +
		tapEnd + "\n"
}

// withoutTap takes the tap out of a sound setup, giving the setup as it
// was before.
func withoutTap(text string) string {
	for {
		a := strings.Index(text, tapBegin)
		if a < 0 {
			break
		}
		b := strings.Index(text[a:], tapEnd)
		if b < 0 {
			text = text[:a] // (cut short somehow: drop the rest of it)
			break
		}
		rest := strings.TrimPrefix(text[a+b+len(tapEnd):], "\n")
		text = text[:a] + rest
	}
	// What the default output was goes back to being the default.
	text = strings.ReplaceAll(text, "pcm.!"+tapReal, "pcm.!default")
	return text
}

// withTap puts the tap into a sound setup (having first taken out any
// that is there already).
func withTap(text, program string) string {
	text = withoutTap(text)
	real := "sysdefault" // the system's own default, when the user's setup does not set one
	for _, name := range []string{"pcm.!default", "pcm.default"} {
		if strings.Contains(text, name) {
			text = strings.ReplaceAll(text, name, "pcm.!"+tapReal)
			real = tapReal
		}
	}
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return text + tapBlock(real, program)
}

func asoundrc(u *user.User) string { return filepath.Join(u.HomeDir, ".asoundrc") }

// asUser runs a command as the user who runs RetroPie.
func asUser(u *user.User, name string, args ...string) *exec.Cmd {
	cmd := exec.Command("runuser", append([]string{"-u", u.Username, "--", name}, args...)...)
	cmd.Env = append(os.Environ(), "HOME="+u.HomeDir)
	return cmd
}

// writeAs writes a file that is to belong to the user.
func writeAs(u *user.User, path, text string) error {
	if err := os.WriteFile(path, []byte(text), 0644); err != nil {
		return err
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	return os.Chown(path, uid, gid)
}

// setUpSound puts the tap into the user's sound setup, tries it out, and
// puts things back as they were if it does not work. It returns what to
// tell the person.
func setUpSound(u *user.User) string {
	path := asoundrc(u)
	before, err := os.ReadFile(path)
	existed := err == nil
	if err != nil && !os.IsNotExist(err) {
		return "Sound was not set up: " + path + " could not be read (" + err.Error() + ")."
	}
	clean := withoutTap(string(before))
	if existed && strings.TrimSpace(clean) != "" {
		// As it was, kept beside it (only the first time, so that it
		// stays the setup from before Deskbridge).
		if _, err := os.Stat(path + ".before-deskbridge"); os.IsNotExist(err) {
			writeAs(u, path+".before-deskbridge", clean)
		}
	}
	putBack := func() {
		if strings.TrimSpace(clean) == "" {
			os.Remove(path)
		} else {
			writeAs(u, path, clean)
		}
	}
	if err := writeAs(u, path, withTap(clean, installedExe())); err != nil {
		putBack()
		return "Sound was not set up: " + path + " could not be written (" + err.Error() + ")."
	}
	// Tried out: a second of silence played as that user, with this
	// program listening where the server will, to see that it plays and
	// that the copy arrives.
	if _, err := exec.LookPath("aplay"); err != nil {
		return "Sound is set up for " + u.Username + ", but could not be tried out (aplay is not installed). " +
			"If games have no sound on the television afterwards: sudo " + installedExe() + " uninstall puts it back."
	}
	sock := soundSocket()
	os.MkdirAll(filepath.Dir(sock), 0755)
	os.Remove(sock)
	got := make(chan int, 1)
	stop := func() {}
	if conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sock, Net: "unixgram"}); err == nil {
		os.Chmod(sock, 0666)
		stop = func() { conn.Close() }
		go func() {
			total := 0
			buf := make([]byte, 8192)
			for {
				n, _, err := conn.ReadFromUnix(buf)
				if err != nil {
					break
				}
				total += n
			}
			got <- total
		}()
	} else {
		got <- -1
	}
	out, err := asUser(u, "aplay", "-q", "-D", "default", "-t", "raw", "-f", "S16_LE", "-r", "44100", "-c", "2", "-d", "1", "/dev/zero").CombinedOutput()
	said := strings.TrimSpace(string(out))
	time.Sleep(300 * time.Millisecond) // for the last of the copy to arrive
	stop()
	arrived := <-got
	os.Remove(sock)
	switch {
	case err != nil && strings.Contains(strings.ToLower(said), "busy"):
		// Something is playing and has the output to itself, so the
		// trial could not play: that says nothing against the setup.
		return "Sound is set up for " + u.Username + ". It could not be tried out just now (something is using the sound output). " +
			"Restart the game menu, or the Pi, for it to take effect. If games then have no sound on the television: sudo " + installedExe() + " uninstall puts it back."
	case err != nil:
		putBack()
		if len(said) > 300 {
			said = said[:300]
		}
		return "Sound was NOT set up, and the Pi's sound is as it was: the new setup would not play (" + said + "). The picture and controls work without it."
	}
	if arrived == 0 {
		putBack()
		return "Sound was NOT set up, and the Pi's sound is as it was: the new setup played, but no copy of the sound arrived. The picture and controls work without it."
	}
	return "Sound is set up for " + u.Username + ": games play on the television as before, and a copy reaches the client. " +
		"Restart the game menu, or the Pi, for it to take effect (programs already running keep the old setup). " +
		"Choosing an output in RetroPie's audio settings undoes it; run the installer again afterwards."
}

// removeSound takes the tap out of the user's sound setup.
func removeSound(u *user.User) string {
	path := asoundrc(u)
	text, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(text), tapBegin) {
		return "The Pi's sound setup had nothing of Deskbridge's in it."
	}
	clean := withoutTap(string(text))
	if strings.TrimSpace(clean) == "" {
		err = os.Remove(path)
	} else {
		err = writeAs(u, path, clean)
	}
	os.Remove(path + ".before-deskbridge")
	if err != nil {
		return "The sound tap could not be taken out of " + path + ": " + err.Error() + ". Delete the lines between the two Deskbridge marks in it."
	}
	return "The Pi's sound setup is as it was before Deskbridge. Restart the game menu, or the Pi, for that to take effect."
}

// soundState says, for "status", whether the tap is in place.
func soundState(u *user.User) string {
	text, err := os.ReadFile(asoundrc(u))
	if err != nil || !strings.Contains(string(text), tapBegin) {
		return fmt.Sprintf("the tap is not in %s's sound setup, so there is no sound at the client. Run the installer again to put it there.", u.Username)
	}
	return fmt.Sprintf("the tap is in %s's sound setup.", u.Username)
}
