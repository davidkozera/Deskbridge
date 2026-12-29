//go:build linux

package main

// The Raspberry Pi edition (see edition.go).
//
// It is for a Pi running RetroPie: one that starts straight into the game
// menu (EmulationStation), with no desktop. There the game menu and each
// emulator draw to the display themselves, so there is no desktop program
// to ask for the picture, and nothing to ask to press keys either. So:
//
//   - The screen is read directly from the display hardware (internal/kms):
//     whatever is on the screen, the game menu, an emulator or the text
//     console.
//   - The keyboard and mouse are devices made in software (uinput.go), as
//     in a Steam Deck's Game mode, and so is the game controller
//     (gamepad.go).
//   - Sound comes from a tap put into the Pi's sound setup when this is
//     installed (pisound.go).
//
// Reading the display and making input devices are things only the system
// administrator may do, so on a Pi this runs as a service of the whole
// system (as root), where on a Steam Deck it is the signed-in user's own.

import (
	"bytes"
	"fmt"
	"image"
	"image/png"
	"io"
	"log"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"deskbridge/internal/ffenc"
	"deskbridge/internal/kms"
	"deskbridge/internal/pace"
	"deskbridge/internal/proto"
)

// piStarting is what the Pi edition does once as it starts running.
func piStarting() {
	// The game being watched needs the processor too: the video encoder
	// is given two of the Pi's four cores, not all of them.
	ffenc.SoftwareThreads = 2
	exec.Command("modprobe", "uinput").Run() // for the keyboard, mouse and controller; harmless if already there
	startSoundTap()
}

// runDirect reads the screen straight from the display until nobody is
// watching or the display stops answering.
func (s *screen) runDirect() {
	s.runDirectWith(func(int, int) (input, error) { return newUinputInput() })
}

// runDirectWith is runDirect with the keyboard and mouse made by the
// caller, who is told the size of the screen. It reports whether a
// picture was ever had.
func (s *screen) runDirectWith(makeInput func(w, h int) (input, error)) (shown bool) {
	const how = "Screen: read directly from the display."
	card, plane, err := kms.Find()
	if err != nil {
		s.setInput(nil)
		s.say(how, "The screen cannot be read: "+err.Error()+".")
		time.Sleep(2 * time.Second)
		return false
	}
	defer card.Close()
	in, err := makeInput(plane.Width, plane.Height)
	if err != nil {
		s.sayInput("The keyboard and mouse cannot be worked: " + err.Error() + ". The screen can still be watched.")
		s.setInput(nil)
	} else {
		s.sayInput("")
		s.setInput(in)
	}
	defer s.setInput(nil)
	log.Printf("screen: read directly from %s, %dx%d (%s)", card.Path, plane.Width, plane.Height, kms.FormatName(plane.Format))
	s.say(how, "")

	var last, pix []byte
	var lastFB uint32
	failures, same := 0, 0
	for s.watched() {
		start := time.Now()
		got, w, h, fb, err := card.Grab(plane.ID, pix)
		if err != nil {
			// Usual for a moment when one program hands the screen to
			// another (the game menu starting an emulator). If it goes
			// on, look for the screen afresh.
			if failures++; failures >= 10 {
				s.say(how, "The screen cannot be read: "+err.Error()+".")
				time.Sleep(time.Second)
				return shown
			}
			time.Sleep(100 * time.Millisecond)
			continue
		}
		failures, pix, shown = 0, got, true
		if last == nil || len(last) != len(pix) || !bytes.Equal(pix, last) {
			last, pix = pix, nil // a picture given out is never written to again
			s.publish(last, w, h)
			same = 0
		} else if fb == lastFB {
			same++
		}
		lastFB = fb
		interval := time.Second / time.Duration(min(max(s.fps.Load(), 1), 60))
		// Nothing has changed for a while, and whatever is drawing has
		// not turned to a new picture: look less often (five times a
		// second), until something does.
		if same > 30 {
			interval = max(interval, 200*time.Millisecond)
		}
		if d := pace.Rest(interval, time.Since(start), time.Since(time.Unix(0, inputAt.Load()))); d > 0 {
			time.Sleep(d)
		}
	}
	return true // (nobody is watching any more: nothing went wrong)
}

// piProbe prints what the display hardware says and saves a picture of
// the screen: for finding out why there is no picture.
func piProbe() {
	fmt.Println("Deskbridge", proto.Version, "for", systemName()+": what the display says.")
	if os.Geteuid() != 0 {
		fmt.Println("(Not running as root: the display will not hand its picture over. Run it with sudo.)")
	}
	kmsProbe(os.Stdout, ".")
}

// kmsProbe says, to out, what the display hardware says, and saves a
// picture of each screen it could read in the folder given. It reports
// whether any was saved.
func kmsProbe(out io.Writer, folder string) (saved bool) {
	cards := kms.Cards()
	if len(cards) == 0 {
		fmt.Fprintln(out, "No display devices (/dev/dri is empty).")
		return false
	}
	for _, path := range cards {
		c, err := kms.Open(path)
		if err != nil {
			fmt.Fprintf(out, "%s: %v\n", path, err)
			continue
		}
		planes, err := c.Planes()
		if err != nil {
			fmt.Fprintf(out, "%s: its layers could not be listed: %v\n", path, err)
			c.Close()
			continue
		}
		fmt.Fprintf(out, "%s: %d layers showing something\n", path, len(planes))
		for _, p := range planes {
			fmt.Fprintf(out, "  layer %d on screen %d: picture %d, %dx%d, pixels %q, rows of %d bytes, starting at %d, arrangement %#x, memory handed over: %v\n",
				p.ID, p.CRTC, p.FB, p.Width, p.Height, kms.FormatName(p.Format), p.Pitch, p.Offset, p.Modifier, p.HasHandle)
		}
		if len(planes) > 0 {
			began := time.Now()
			pix, w, h, _, err := c.Grab(planes[0].ID, nil)
			if err != nil {
				fmt.Fprintln(out, "  reading layer", planes[0].ID, "failed:", err)
			} else {
				took := time.Since(began)
				img := image.NewNRGBA(image.Rect(0, 0, w, h))
				for i := 0; i < w*h; i++ {
					img.Pix[i*4], img.Pix[i*4+1], img.Pix[i*4+2], img.Pix[i*4+3] = pix[i*4+2], pix[i*4+1], pix[i*4], 255
				}
				name := filepath.Join(folder, "deskbridge-screen-"+filepath.Base(path)+".png")
				f, err := os.Create(name)
				if err == nil {
					err = png.Encode(f, img)
					f.Close()
				}
				if err != nil {
					fmt.Fprintln(out, "  the picture was read (", took.Round(time.Millisecond), ") but could not be saved:", err)
				} else {
					saved = true
					fmt.Fprintf(out, "  the %dx%d picture was read in %v and saved as %s: it should be what the screen shows.\n", w, h, took.Round(time.Millisecond), name)
				}
			}
		}
		c.Close()
	}
	return saved
}

// ---------- installing ----------

func needRoot(what string) {
	if os.Geteuid() != 0 {
		fmt.Fprintln(os.Stderr, "This needs the system administrator's rights. Run it as:")
		fmt.Fprintln(os.Stderr, "    sudo "+what)
		os.Exit(1)
	}
}

// piUser is the person whose game menu and emulators run on this Pi: the
// one who ran the installer with sudo, or failing that whoever is running
// the game menu, or failing that the first ordinary user.
func piUser() (*user.User, error) {
	if name := os.Getenv("SUDO_USER"); name != "" && name != "root" {
		return user.Lookup(name)
	}
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		comm, err := os.ReadFile("/proc/" + e.Name() + "/comm")
		if err != nil || !strings.HasPrefix(strings.TrimSpace(string(comm)), "emulationstatio") {
			continue
		}
		if info, err := e.Info(); err == nil {
			if u, err := user.LookupId(fmt.Sprint(uidOf(info))); err == nil && u.Uid != "0" {
				return u, nil
			}
		}
	}
	return user.LookupId("1000")
}

func piInstall() {
	needRoot("./" + programName() + " install")
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "This program could not find itself:", err)
		os.Exit(1)
	}
	if err := os.MkdirAll(installDir(), 0755); err != nil {
		fmt.Fprintln(os.Stderr, "Could not create", installDir()+":", err)
		os.Exit(1)
	}
	systemctl("stop", unitName) // an older copy, if it is running
	if self != installedExe() {
		data, err := os.ReadFile(self)
		if err == nil {
			tmp := installedExe() + ".new"
			if err = os.WriteFile(tmp, data, 0755); err == nil {
				err = os.Rename(tmp, installedExe())
			}
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "Could not copy the program into place:", err)
			os.Exit(1)
		}
	}
	made := ""
	if readPassword() == "" {
		made = newPassword()
		if err := savePassword(made); err != nil {
			fmt.Fprintln(os.Stderr, "Could not save the password:", err)
			os.Exit(1)
		}
	}
	var notes []string

	// The programs it uses: ffmpeg, to send games as video and sound
	// compactly; aplay (alsa-utils), to try the sound setup out.
	var missing []string
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		missing = append(missing, "ffmpeg")
	}
	if _, err := exec.LookPath("aplay"); err != nil {
		missing = append(missing, "alsa-utils")
	}
	if len(missing) > 0 {
		fmt.Println("Installing", strings.Join(missing, " and "), "(this can take a minute or two)...")
		cmd := exec.Command("apt-get", append([]string{"install", "-y", "--no-install-recommends"}, missing...)...)
		cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
		if out, err := cmd.CombinedOutput(); err != nil {
			tail := strings.TrimSpace(string(out))
			if i := strings.LastIndex(tail, "\n"); i >= 0 {
				tail = tail[i+1:]
			}
			notes = append(notes, "Could not install "+strings.Join(missing, " and ")+" ("+tail+"). Without ffmpeg, games are sent as still pictures, which is slow. When the Pi is online: sudo apt-get install -y "+strings.Join(missing, " "))
		}
	}

	// The keyboard, mouse and controller are made through "uinput":
	// make sure the system has it loaded, now and after every start.
	exec.Command("modprobe", "uinput").Run()
	os.WriteFile("/etc/modules-load.d/deskbridge.conf", []byte("# For Deskbridge's keyboard, mouse and game controller.\nuinput\n"), 0644)

	// Sound.
	if u, err := piUser(); err != nil {
		notes = append(notes, "Sound was not set up: the user who runs RetroPie could not be worked out ("+err.Error()+").")
	} else {
		notes = append(notes, setUpSound(u))
	}

	unit := "[Unit]\nDescription=Deskbridge server\nAfter=network.target sound.target\n\n" +
		"[Service]\nExecStart=" + installedExe() + " run\nRestart=always\nRestartSec=3\n\n" +
		"[Install]\nWantedBy=multi-user.target\n"
	if err := os.WriteFile(unitPath(), []byte(unit), 0644); err != nil {
		fmt.Fprintln(os.Stderr, "Could not write", unitPath()+":", err)
		os.Exit(1)
	}
	systemctl("daemon-reload")
	if out, err := systemctl("enable", unitName); err != nil {
		fmt.Fprintln(os.Stderr, "Could not set it to start by itself:", out)
	}
	if out, err := systemctl("restart", unitName); err != nil {
		fmt.Fprintln(os.Stderr, "Could not start it:", out)
		fmt.Fprintln(os.Stderr, "It can still be run by hand: sudo", installedExe())
		os.Exit(1)
	}

	fmt.Println()
	fmt.Println("Deskbridge", proto.Version, "is installed and running, and starts whenever the Raspberry Pi is on.")
	fmt.Println()
	fmt.Println("In the Deskbridge client on your PC, connect to one of these, port", proto.DefaultPort+":")
	for _, a := range addresses() {
		fmt.Println("   ", a)
	}
	if name, err := os.Hostname(); err == nil {
		fmt.Println("    or the name", name)
	}
	fmt.Println()
	if made != "" {
		fmt.Println("The password, made for this Raspberry Pi:")
		fmt.Println()
		fmt.Println("    " + made)
		fmt.Println()
		fmt.Println("Type it into the client once; the client can remember it. To see it again:")
		fmt.Println("    sudo " + installedExe() + " password show")
	} else {
		fmt.Println("The password already set is kept. To replace it with a new strong one:")
		fmt.Println("    sudo " + installedExe() + " password")
	}
	fmt.Println()
	for _, n := range notes {
		if n != "" {
			fmt.Println(n)
			fmt.Println()
		}
	}
	fmt.Println("Game controller: an Xbox controller at the client PC works as one plugged into the Pi. The first time,")
	fmt.Println("the game menu will say it has found a new gamepad: hold any button on it and set its buttons, once.")
	fmt.Println()
	fmt.Println("If the client shows no picture, it says why. So do:")
	fmt.Println("    sudo " + installedExe() + " status")
	fmt.Println("    sudo " + installedExe() + " probe")
}

func piUninstall() {
	needRoot(installedExe() + " uninstall")
	systemctl("disable", "--now", unitName)
	os.Remove(unitPath())
	systemctl("daemon-reload")
	if u, err := piUser(); err == nil {
		fmt.Println(removeSound(u))
	}
	os.Remove("/etc/modules-load.d/deskbridge.conf")
	os.RemoveAll(installDir())
	fmt.Println("Deskbridge is removed. The password and relay settings are still in", configDir()+"; delete that folder to remove them too.")
	fmt.Println("(ffmpeg and alsa-utils, if the installer added them, are left: other things may be using them.)")
}

func piStatus() {
	out, _ := systemctl("is-active", unitName)
	fmt.Println("Service:", out)
	if os.Geteuid() != 0 {
		fmt.Println("(Run with sudo for the whole picture: the display and the input devices are the administrator's.)")
	}
	if c, p, err := kms.Find(); err != nil {
		fmt.Println("Screen:", err)
	} else {
		how := "can be read"
		if !p.HasHandle {
			how = "cannot be read without the administrator's rights"
		} else if !kms.Readable(p.Format) {
			how = "is in a layout this cannot read"
		}
		fmt.Printf("Screen: %s, %dx%d, pixels %q: %s.\n", c.Path, p.Width, p.Height, kms.FormatName(p.Format), how)
		c.Close()
	}
	if _, err := os.Stat("/dev/uinput"); err != nil {
		fmt.Println("Input devices: /dev/uinput is missing, so the keyboard, mouse and controller will not work. Try: sudo modprobe uinput")
	} else if f, err := os.OpenFile("/dev/uinput", os.O_WRONLY, 0); err != nil {
		fmt.Println("Input devices: not allowed (" + err.Error() + ").")
	} else {
		f.Close()
		fmt.Println("Input devices: allowed.")
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		fmt.Println("Video and compact sound: ffmpeg was not found, so games are sent as still pictures. Install it: sudo apt-get install -y ffmpeg")
	} else {
		fmt.Println("Video and compact sound: ffmpeg found.")
	}
	if u, err := piUser(); err == nil {
		fmt.Println("Sound:", soundState(u))
	}
	fmt.Println("Addresses:", strings.Join(addresses(), ", "), "port", proto.DefaultPort)
	fmt.Println()
	fmt.Println("The last lines of the log (" + logPath() + "):")
	if data, err := os.ReadFile(logPath()); err == nil {
		lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
		for _, l := range lines[max(0, len(lines)-25):] {
			fmt.Println("  " + l)
		}
	} else {
		fmt.Println("  (none yet, or not readable without sudo)")
	}
}
