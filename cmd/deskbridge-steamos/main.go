//go:build linux

// Command deskbridge-steamos is the Deskbridge server for a Steam Deck
// running SteamOS: it lets a Deskbridge client see the Deck's screen, hear
// it, and work its keyboard and mouse, in Game mode and in Desktop mode.
//
//	deskbridge-steamos install     set it up to run whenever the Deck is on
//	deskbridge-steamos password    make a new strong password ("choose" to type one, "show" to see it)
//	deskbridge-steamos status      say whether it is running and what it sees
//	deskbridge-steamos uninstall   remove it
//	deskbridge-steamos             run it here, in this terminal
//
// It runs as the signed-in user, from the home folder, and changes nothing
// in the system area, so SteamOS updates leave it alone.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"deskbridge/internal/bundle"
	"deskbridge/internal/proto"
	"deskbridge/internal/recorder"
	"deskbridge/internal/relay"
)

const unitName = "deskbridge.service"

func home() string {
	h, err := os.UserHomeDir()
	if err != nil || h == "" {
		fmt.Fprintln(os.Stderr, "The home folder could not be found.")
		os.Exit(1)
	}
	return h
}

func installDir() string {
	if selfStarting() {
		return qnapDir() // (an app from App Center, or a Batocera service, keeps everything in its own folder)
	}
	return filepath.Join(home(), ".local", "share", "deskbridge")
}
func installedExe() string { return filepath.Join(installDir(), programName()) }
func configDir() string {
	if selfStarting() {
		return filepath.Join(qnapDir(), "config")
	}
	return filepath.Join(home(), ".config", "deskbridge")
}
func passwordPath() string { return filepath.Join(configDir(), "password.txt") }
func relayPath() string    { return filepath.Join(configDir(), "relay.txt") }
func logPath() string      { return filepath.Join(installDir(), "log.txt") }
func unitPath() string {
	return filepath.Join(home(), ".config", "systemd", "user", unitName)
}

func readPassword() string {
	data, _ := os.ReadFile(passwordPath())
	return strings.TrimSpace(string(data))
}

// newPassword makes a password nobody could guess: twelve characters in
// three groups, from letters and digits that are hard to mistake for one
// another, as the Windows server does. That is about as many possibilities
// as a 59-digit binary number.
func newPassword() string {
	const alphabet = "abcdefghjkmnpqrstuvwxyz23456789"
	var sb strings.Builder
	for i := 0; i < 12; i++ {
		if i > 0 && i%4 == 0 {
			sb.WriteByte('-')
		}
		// Bytes that would favour the start of the alphabet are thrown
		// away, so every character is equally likely.
		var b [1]byte
		for {
			if _, err := rand.Read(b[:]); err != nil {
				fmt.Fprintln(os.Stderr, "No random numbers are to be had, so no password can be made:", err)
				os.Exit(1)
			}
			if int(b[0]) < 256-256%len(alphabet) {
				break
			}
		}
		sb.WriteByte(alphabet[int(b[0])%len(alphabet)])
	}
	return sb.String()
}

func askPassword(in *bufio.Reader) string {
	for {
		fmt.Print("Type a password for connecting to this " + deviceName() + " (12 or more characters): ")
		line, err := in.ReadString('\n')
		pw := strings.TrimSpace(line)
		if len(pw) >= 12 {
			return pw
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "\nNo password was given.")
			os.Exit(1)
		}
		fmt.Println("That is too short.")
	}
}

func savePassword(pw string) error {
	if err := os.MkdirAll(configDir(), 0700); err != nil {
		return err
	}
	return os.WriteFile(passwordPath(), []byte(pw+"\n"), 0600)
}

func systemctl(args ...string) (string, error) {
	args = append([]string{"--user"}, args...)
	out, err := exec.Command("systemctl", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func addresses() []string {
	var out []string
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && n.IP.To4() != nil {
			out = append(out, n.IP.String())
		}
	}
	return out
}

func install() {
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
	unit := "[Unit]\nDescription=Deskbridge server\nAfter=pipewire.service\n\n" +
		"[Service]\nExecStart=" + installedExe() + " run\nRestart=always\nRestartSec=3\n\n" +
		"[Install]\nWantedBy=default.target\n"
	if err := os.MkdirAll(filepath.Dir(unitPath()), 0755); err == nil {
		err = os.WriteFile(unitPath(), []byte(unit), 0644)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "Could not write", unitPath()+":", err)
		os.Exit(1)
	}
	systemctl("daemon-reload")
	if out, err := systemctl("enable", unitName); err != nil {
		fmt.Fprintln(os.Stderr, "Could not set it to start by itself:", out)
	}
	if out, err := systemctl("restart", unitName); err != nil {
		fmt.Fprintln(os.Stderr, "Could not start it:", out)
		fmt.Fprintln(os.Stderr, "It can still be run by hand:", installedExe())
		fmt.Fprintln(os.Stderr, "Its password:", installedExe(), "password show")
		os.Exit(1)
	}
	// Keep it running across the switch between Game mode and Desktop
	// mode, when for a moment nobody is signed in. Not essential.
	exec.Command("loginctl", "enable-linger").Run()

	fmt.Println()
	fmt.Println("Deskbridge", proto.Version, "is installed and running, and starts whenever the Steam Deck is on.")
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
		fmt.Println("The password, made for this Steam Deck:")
		fmt.Println()
		fmt.Println("    " + made)
		fmt.Println()
		fmt.Println("Type it into the client once; the client can remember it. To see it again:")
		fmt.Println("    " + installedExe() + " password show")
	} else {
		fmt.Println("The password already set is kept. To replace it with a new strong one:")
		fmt.Println("    " + installedExe() + " password")
	}
	fmt.Println()
	fmt.Println("Game mode works as it is.")
	fmt.Println("Desktop mode: the first time a client connects, the Deck asks on its own screen whether to share")
	fmt.Println("the screen and input. Choose the screen and allow it. (With Desktop mode set to X11 it does not ask.)")
	fmt.Println("If the client shows no picture, it says why. So does:  " + installedExe() + " status")
}

func uninstall() {
	systemctl("disable", "--now", unitName)
	os.Remove(unitPath())
	systemctl("daemon-reload")
	os.RemoveAll(installDir())
	if dir, err := os.UserCacheDir(); err == nil {
		os.RemoveAll(filepath.Join(dir, "deskbridge"))
	}
	fmt.Println("Deskbridge is removed. The password and relay settings are still in", configDir()+"; delete that folder to remove them too.")
}

func status() {
	out, _ := systemctl("is-active", unitName)
	fmt.Println("Service:", out)
	switch mode, display, _ := detect(); mode {
	case modeGame:
		fmt.Println("The Deck is in Game mode.")
	case modeDesktopX11:
		fmt.Println("The Deck is in Desktop mode (X11), display", display+".")
	case modeDesktopWayland:
		fmt.Println("The Deck is in Desktop mode (Wayland). Sharing needs to be allowed on the Deck's screen when asked.")
	default:
		fmt.Println("Neither Game mode nor Desktop mode was found running.")
	}
	if _, err := os.Stat("/dev/uinput"); err != nil {
		fmt.Println("Input devices: /dev/uinput is missing, so the keyboard and mouse will not work in Game mode.")
	} else if f, err := os.OpenFile("/dev/uinput", os.O_WRONLY, 0); err != nil {
		fmt.Println("Input devices: not allowed (" + err.Error() + "), so the keyboard and mouse will not work in Game mode.")
	} else {
		f.Close()
		fmt.Println("Input devices: allowed.")
	}
	if path, err := helperPath(); err != nil {
		fmt.Println("Screen helper: could not be put in place:", err)
	} else if out, err := exec.Command(path, "--version").CombinedOutput(); err != nil {
		fmt.Println("Screen helper: does not run on this system:", err, strings.TrimSpace(string(out)))
	} else {
		fmt.Println("Screen helper:", strings.TrimSpace(string(out)))
	}
	if _, err := exec.LookPath("parec"); err != nil {
		fmt.Println("Sound: parec was not found, so there will be no sound.")
	} else {
		fmt.Println("Sound: parec found.")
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
		fmt.Println("  (none yet)")
	}
}

// ---------- the relay, for reaching the Deck from another network ----------
// The same arrangement as on the Windows server (see its relay.go).

type relaySettings struct{ address, key, id string }

var (
	relayMu    sync.Mutex
	relayNow   relaySettings
	relayStop  context.CancelFunc
	relayServe func(net.Conn)

	// bundles keeps the extra connections of a client that comes through
	// the relay as several connections acting as one (internal/bundle).
	bundles bundle.Lot
)

func loadRelay() relaySettings {
	data, err := os.ReadFile(relayPath())
	if err != nil {
		return relaySettings{}
	}
	lines := strings.Split(strings.ReplaceAll(string(data), "\r", ""), "\n")
	if len(lines) < 3 {
		return relaySettings{}
	}
	r := relaySettings{strings.TrimSpace(lines[0]), strings.TrimSpace(lines[1]), strings.TrimSpace(lines[2])}
	if !relay.ValidID(r.id) {
		return relaySettings{}
	}
	if r.address != "" && (relay.CheckAddress(r.address) != nil || len(r.key) < relay.MinKey) {
		r.address, r.key = "", ""
	}
	return r
}

func runRelay() {
	if relayStop != nil {
		relayStop()
		relayStop = nil
	}
	r := relayNow
	if r.address == "" || relayServe == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	relayStop = cancel
	serve := relayServe
	go func() {
		last := ""
		relay.Listen(ctx, r.address, r.key, r.id, func(nc net.Conn) { serve(farConn{nc}) }, func(connected bool, note string) {
			now := "relay: connected to " + r.address + "; this Deck can be reached through it"
			if !connected {
				now = "relay: not connected to " + r.address + " (" + note + "); trying again"
			}
			if now != last {
				log.Print(now)
				last = now
				// For the record: how the relay has been keeping.
				if connected {
					recorder.Note("relay: connected (%d times since this server started)", relay.Connects.Load())
				} else {
					recorder.Note("relay: connection lost (%s); trying again", note)
				}
			}
		})
	}()
}

func setRelay(address, key string) error {
	if address != "" {
		if err := relay.CheckAddress(address); err != nil {
			return err
		}
		if len(key) < relay.MinKey || len(key) > 200 || strings.ContainsAny(key, " \t\r\n") {
			return errors.New("the relay key is not the right shape")
		}
	} else {
		key = ""
	}
	relayMu.Lock()
	defer relayMu.Unlock()
	if relayNow.address == address && relayNow.key == key {
		return nil
	}
	r := relaySettings{address, key, relayNow.id}
	if !relay.ValidID(r.id) {
		r.id = relay.NewID()
	}
	if err := os.MkdirAll(configDir(), 0700); err != nil {
		return err
	}
	if err := os.WriteFile(relayPath(), []byte(r.address+"\n"+r.key+"\n"+r.id+"\n"), 0600); err != nil {
		return errors.New("the relay settings could not be saved: " + err.Error())
	}
	relayNow = r
	runRelay()
	return nil
}

func relayInfo() []byte {
	relayMu.Lock()
	defer relayMu.Unlock()
	if relayNow.address == "" {
		return []byte("\n")
	}
	return []byte(relayNow.id + "\n" + relayNow.address)
}

// ---------- running ----------

func run() {
	pw := readPassword()
	if pw == "" && selfStarting() {
		// Started by App Center, with nobody to ask: make a strong one,
		// which "password show" (see README) tells the person.
		pw = newPassword()
		if err := savePassword(pw); err != nil {
			fmt.Fprintln(os.Stderr, "Could not save a password:", err)
			os.Exit(1)
		}
	}
	if pw == "" {
		fmt.Fprintln(os.Stderr, "No password is set. Run:  "+programName()+" install   (or: "+programName()+" password)")
		os.Exit(1)
	}
	// The log goes to the terminal or the system journal, and to a file
	// that "status" can show. The file starts afresh when it gets large.
	os.MkdirAll(installDir(), 0755)
	if st, err := os.Stat(logPath()); err == nil && st.Size() > 1<<20 {
		os.Rename(logPath(), logPath()+".old")
	}
	if isKindle() {
		log.SetOutput(io.MultiWriter(os.Stderr, appendLog(logPath()))) // (never held open: see kindle.go)
	} else if f, err := os.OpenFile(logPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600); err == nil {
		log.SetOutput(io.MultiWriter(os.Stderr, f))
	}
	key := proto.DeriveKey(pw)
	cfg, err := proto.NewServerTLS()
	if err != nil {
		log.Fatal(err)
	}
	ln, err := net.Listen("tcp", ":"+proto.DefaultPort)
	if err != nil {
		log.Fatalf("Could not listen on port %s: %v. Is Deskbridge already running?", proto.DefaultPort, err)
	}
	log.Printf("Deskbridge %s for %s, listening on port %s (%s)", proto.Version, systemName(), proto.DefaultPort, strings.Join(addresses(), ", "))
	if isQNAP() {
		qnapStarting()
	}
	if isBatocera() {
		batoceraStarting()
	}
	if isKindle() {
		kindleStarting()
	}
	go scr.run()
	relayMu.Lock()
	relayServe = func(nc net.Conn) { serve(nc, cfg, key) }
	findEncoders() // which ways of encoding video work here (see video.go)
	relayNow = loadRelay()
	runRelay()
	relayMu.Unlock()
	for {
		nc, err := ln.Accept()
		if err != nil {
			log.Print("accept: ", err)
			continue
		}
		go serve(nc, cfg, key)
	}
}

func main() {
	log.SetFlags(log.LstdFlags)
	cmd := "run"
	if len(os.Args) > 1 {
		cmd = strings.TrimLeft(os.Args[1], "-")
	}
	if isBatocera() {
		switch cmd {
		case "status":
			batoceraStatus()
			return
		case "probe":
			batoceraProbe()
			return
		case "install":
			batoceraInstall()
			return
		case "uninstall":
			batoceraUninstall()
			return
		}
	}
	if isKindle() {
		switch cmd {
		case "status":
			kindleStatus()
			return
		case "probe":
			kindleProbe()
			return
		case "install":
			kindleInstall()
			return
		case "boot":
			kindleBoot()
			return
		case "uninstall":
			fmt.Println("Put a file named disable.txt in the deskbridge folder on the Kindle's drive, and tap Deskbridge in the library.")
			return
		}
	}
	if selfStarting() {
		switch cmd {
		case "start":
			qnapStart()
			return
		case "stop":
			if qnapStop() {
				fmt.Println("Deskbridge stopped.")
			} else {
				fmt.Println("Deskbridge was not running.")
			}
			return
		case "restart":
			qnapStop()
			qnapStart()
			return
		}
	}
	if isQNAP() {
		switch cmd {
		case "status":
			qnapStatus()
			return
		case "probe":
			qnapProbe()
			return
		case "install", "uninstall":
			fmt.Println("On a QNAP NAS, Deskbridge is installed and removed in App Center (Install Manually, with the .qpkg file).")
			return
		}
	}
	switch cmd {
	case "run":
		run()
	case "install":
		install()
	case "uninstall":
		uninstall()
	case "status":
		status()
	case "probe":
		// What the display hardware says, and a picture of the screen.
		fmt.Println("Deskbridge", proto.Version, "for", systemName()+": what the display says.")
		kmsProbe(os.Stdout, ".")
	case "password":
		// A new strong one by default; "choose" to type your own, "show"
		// to see the one in use.
		how := ""
		if len(os.Args) > 2 {
			how = strings.TrimLeft(os.Args[2], "-")
		}
		var pw string
		switch how {
		case "show":
			if pw = readPassword(); pw == "" {
				fmt.Println("No password is set yet. Run: " + programName() + " install")
			} else {
				fmt.Println(pw)
			}
			return
		case "choose":
			pw = askPassword(bufio.NewReader(os.Stdin))
		case "":
			pw = newPassword()
		default:
			fmt.Println("Use: " + programName() + " password          make a new strong password")
			fmt.Println("     " + programName() + " password choose   type one of your own (12 or more characters)")
			fmt.Println("     " + programName() + " password show     show the one in use")
			return
		}
		if err := savePassword(pw); err != nil {
			fmt.Fprintln(os.Stderr, "Could not save the password:", err)
			os.Exit(1)
		}
		if selfStarting() {
			qnapRestartIfRunning()
		} else if out, _ := systemctl("is-active", unitName); out == "active" {
			systemctl("restart", unitName)
		}
		if how == "" {
			fmt.Println("The new password:")
			fmt.Println()
			fmt.Println("    " + pw)
			fmt.Println()
		} else {
			fmt.Println("The password is changed.")
		}
		fmt.Println("Clients that saved the old one will be asked for the new one.")
	case "version":
		fmt.Println(proto.Version)
	default:
		fmt.Println("Deskbridge server for "+systemName()+",", proto.Version)
		fmt.Println("Use: " + programName() + " install | password | status | uninstall   (or no word, to run it in this terminal)")
	}
}

// farConn marks a connection that came through the relay: one from across
// the internet, which may be slow.
type farConn struct{ net.Conn }
