//go:build linux

package main

// A Raspberry Pi running Batocera.
//
// Batocera is a system made only for playing games: a game menu
// (EmulationStation) and emulators, drawn through a small compositor
// (LabWC, on a Pi 4 from Batocera 44). The whole of it but one folder is
// read-only and replaced when Batocera is upgraded; that folder,
// /userdata, is where everything of the person's is kept, and is also a
// network share. So this edition:
//
//   - lives entirely in /userdata/system/deskbridge, and is started and
//     stopped by a "service" script of the kind Batocera runs for its
//     person (/userdata/system/services/deskbridge), which can be switched
//     on and off in the game menu. It puts itself in the background as
//     the QNAP edition does (see qnap.go). Everything on Batocera runs as
//     root, and so does this.
//
//   - reads the screen straight from the display (direct_screen.go),
//     which shows whatever is on it whichever program drew it.
//     Should that not work, it falls back to asking the compositor for a
//     picture with Batocera's own screenshot tool (grim), which is slow
//     but sure.
//
//   - works the keyboard, the mouse and a controller as devices of its
//     own making (uinput). The pointer is one that says where it is, as
//     a drawing tablet does, since under a compositor one that only says
//     how far it moved cannot be put anywhere exactly.
//
//   - records sound from Batocera's sound system (PipeWire), with
//     whichever of its recorders is there.

import (
	"bufio"
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"deskbridge/internal/ffenc"
	"deskbridge/internal/proto"
	"deskbridge/internal/wake"
)

const (
	batoceraService = "/userdata/system/services/deskbridge"
	batoceraHome    = "/userdata/system/deskbridge"
)

// batoceraScript is the service script: what Batocera runs to start and
// stop Deskbridge, and lists under SYSTEM SETTINGS > SERVICES.
//
//go:embed batocera-service.sh
var batoceraScript string

// sessionEnv is what a program must be told to reach the compositor and
// the sound system: taken from a program that is already using them.
func sessionEnv() []string {
	keep := []string{"XDG_RUNTIME_DIR", "WAYLAND_DISPLAY", "PULSE_SERVER", "PULSE_RUNTIME_PATH", "PIPEWIRE_RUNTIME_DIR", "PIPEWIRE_REMOTE", "DBUS_SESSION_BUS_ADDRESS", "HOME"}
	best := map[string]string{}
	for _, pid := range pids() {
		switch name := procName(pid); {
		case strings.HasPrefix(name, "emulationstatio"), name == "labwc", name == "sway", name == "pipewire", name == "wireplumber", name == "pipewire-pulse":
			e := procEnv(pid)
			for _, k := range keep {
				if best[k] == "" && e[k] != "" {
					best[k] = e[k]
				}
			}
		}
	}
	if best["XDG_RUNTIME_DIR"] == "" {
		best["XDG_RUNTIME_DIR"] = "/var/run"
	}
	if best["HOME"] == "" {
		best["HOME"] = "/userdata/system"
	}
	if best["WAYLAND_DISPLAY"] == "" {
		if found, _ := filepath.Glob(best["XDG_RUNTIME_DIR"] + "/wayland-[0-9]"); len(found) > 0 {
			best["WAYLAND_DISPLAY"] = filepath.Base(found[0])
		}
	}
	out := []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C"}
	for _, k := range keep {
		if best[k] != "" {
			out = append(out, k+"="+best[k])
		}
	}
	return out
}

// ---------- the screen ----------

var directFailed atomic.Int32 // how many times running, reading the display directly gave no picture at all

// runBatocera shows the screen: read from the display directly, or if
// that has failed three times running and the screenshot tool is there,
// with that.
func (s *screen) runBatocera() {
	if directFailed.Load() >= 3 {
		if _, err := exec.LookPath("grim"); err == nil {
			s.runGrim()
			return
		}
	}
	if s.runDirectWith(func(w, h int) (input, error) { return newUinputPointing(w, h) }, wantHalf) {
		directFailed.Store(0)
	} else if directFailed.Add(1) == 3 {
		log.Print("screen: reading the display directly keeps failing; trying Batocera's screenshot tool instead")
	}
}

// gameRunning reports whether Batocera is running a game: its launcher
// (emulatorlauncher) is there for as long as one is.
func gameRunning() bool {
	for _, pid := range pids() {
		for i, a := range procArgs(pid) {
			if i < 4 && strings.Contains(a, "emulatorlauncher") {
				return true
			}
		}
	}
	return false
}

// fullSizeFile is the file whose being there keeps the picture at full
// size in games too: fullres.txt beside the program (on the network
// share: system\deskbridge\fullres.txt). What is in it does not matter.
func fullSizeFile() string { return filepath.Join(qnapDir(), "fullres.txt") }

// wantHalf reports whether the screen should be read at half size now:
// while a game runs, unless the person has said not to. A game is drawn
// small and blown up to fill the screen, so half the size loses little
// of it and is a quarter of the work to read, encode and send.
func wantHalf() bool {
	if _, err := os.Stat(fullSizeFile()); err == nil {
		return false
	}
	// Nor if a client that is connected has asked for full size: every
	// client is shown the one picture, so one asking is enough.
	sessMu.Lock()
	for s := range sessions {
		if s.fullGames.Load() {
			sessMu.Unlock()
			return false
		}
	}
	sessMu.Unlock()
	return gameRunning()
}

// gameSizeFeature is what a Batocera server adds to the second byte of
// the features it tells a client of: that games are shown at half size,
// and that the client may ask otherwise.
func gameSizeFeature() byte {
	if isBatocera() {
		return proto.Feat2GameSize
	}
	return 0
}

// grimOnce takes one picture with grim: the pixels as blue, green, red
// and a spare byte each, and the size.
func grimOnce(env []string) (pix []byte, w, h int, err error) {
	cmd := exec.Command("grim", "-t", "ppm", "-")
	cmd.Env = env
	var errs bytes.Buffer
	cmd.Stderr = &errs
	out, err := cmd.Output()
	if err != nil {
		return nil, 0, 0, errors.New(strings.TrimSpace(errs.String() + " " + err.Error()))
	}
	return ppm(out)
}

// ppm reads a picture in the plain "P6" layout: a few words of text
// (P6, the width, the height, 255), then red, green and blue for each
// pixel.
func ppm(b []byte) (pix []byte, w, h int, err error) {
	r := bufio.NewReader(bytes.NewReader(b))
	var words []string
	for len(words) < 4 {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, 0, 0, errors.New("the screenshot tool gave something that is not a picture")
		}
		if !strings.HasPrefix(line, "#") {
			words = append(words, strings.Fields(line)...)
		}
	}
	w, _ = strconv.Atoi(words[1])
	h, _ = strconv.Atoi(words[2])
	if words[0] != "P6" || words[3] != "255" || w <= 0 || h <= 0 || w > 8192 || h > 8192 {
		return nil, 0, 0, errors.New("the screenshot tool gave a picture of a kind not known")
	}
	rgb := make([]byte, w*h*3)
	if _, err := io.ReadFull(r, rgb); err != nil {
		return nil, 0, 0, errors.New("the screenshot tool gave a picture cut short")
	}
	pix = make([]byte, w*h*4)
	for i := 0; i < w*h; i++ {
		pix[i*4], pix[i*4+1], pix[i*4+2], pix[i*4+3] = rgb[i*3+2], rgb[i*3+1], rgb[i*3], 255
	}
	return pix, w, h, nil
}

// runGrim shows the screen with the screenshot tool, a picture at a time.
func (s *screen) runGrim() {
	const how = "Screen: from Batocera's screenshot tool (slow)."
	env := sessionEnv()
	first, w, h, err := grimOnce(env)
	if err != nil {
		s.setInput(nil)
		s.say(how, "The screen cannot be read: "+err.Error()+".")
		directFailed.Store(0) // (and the direct way gets another go)
		time.Sleep(2 * time.Second)
		return
	}
	in, err := newUinputPointing(w, h)
	if err != nil {
		s.sayInput("The keyboard and mouse cannot be worked: " + err.Error() + ". The screen can still be watched.")
		s.setInput(nil)
	} else {
		s.sayInput("")
		s.setInput(in)
	}
	defer s.setInput(nil)
	log.Printf("screen: from the screenshot tool, %dx%d", w, h)
	s.say(how, "")
	s.publish(first, w, h)
	last, failures := first, 0
	for s.watched() {
		start := time.Now()
		pix, w, h, err := grimOnce(env)
		if err != nil {
			if failures++; failures >= 5 {
				s.say(how, "The screen cannot be read: "+err.Error()+".")
				time.Sleep(time.Second)
				return
			}
			time.Sleep(200 * time.Millisecond)
			continue
		}
		failures = 0
		if !bytes.Equal(pix, last) {
			last = pix
			s.publish(pix, w, h)
		}
		if d := time.Second/time.Duration(min(max(s.fps.Load(), 1), 15)) - time.Since(start); d > 0 {
			time.Sleep(d)
		}
	}
}

// ---------- sound ----------

var batoceraRecorderAt atomic.Int32 // which of the recorders to try next

// batoceraRecorders lists the ways of recording what Batocera is playing,
// likeliest first: each gives 48 kHz stereo, 16 bits, with nothing else.
func batoceraRecorders() [][]string {
	return [][]string{
		{"parec", "--format=s16le", "--rate=48000", "--channels=2", "--latency-msec=20", "--client-name=Deskbridge", "-d", "@DEFAULT_MONITOR@"},
		{"pacat", "--record", "--format=s16le", "--rate=48000", "--channels=2", "--latency-msec=20", "--client-name=Deskbridge", "-d", "@DEFAULT_MONITOR@"},
		{"pw-record", "--format=s16", "--rate=48000", "--channels=2", "--latency=20ms", "-P", "{ stream.capture.sink = true }", "-"},
		{"pw-cat", "--record", "--format=s16", "--rate=48000", "--channels=2", "--latency=20ms", "-P", "{ stream.capture.sink = true }", "-"},
		{"ffmpeg", "-nostdin", "-loglevel", "error", "-f", "pulse", "-i", "@DEFAULT_MONITOR@", "-f", "s16le", "-ar", "48000", "-ac", "2", "-"},
	}
}

// batoceraRecorder makes the command for the recorder whose turn it is,
// passing over those Batocera does not have.
func batoceraRecorder() (*exec.Cmd, error) {
	all := batoceraRecorders()
	for i := 0; i < len(all); i++ {
		c := all[(int(batoceraRecorderAt.Load())+i)%len(all)]
		if path, err := exec.LookPath(c[0]); err == nil {
			batoceraRecorderAt.Store(int32((int(batoceraRecorderAt.Load()) + i) % len(all)))
			cmd := exec.Command(path, c[1:]...)
			cmd.Env = sessionEnv()
			return cmd, nil
		}
	}
	return nil, errors.New("Batocera has none of the sound recorders known (parec, pacat, pw-record, pw-cat, ffmpeg)")
}

// ---------- starting, and what to tell the person ----------

func batoceraStarting() {
	// The game being watched needs the processor too.
	ffenc.SoftwareThreads = 2
	exec.Command("modprobe", "uinput").Run() // for the keyboard, mouse and controller; harmless if already there
}

// batoceraVersion is what Batocera says it is.
func batoceraVersion() string {
	raw, err := os.ReadFile("/usr/share/batocera/batocera.version")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// batoceraInstall puts the program and its service script in their
// places and switches the service on: for installing from a terminal.
// (Copying the two files over the network and switching the service on
// in the game menu does the same.)
func batoceraInstall() {
	self, err := selfPath()
	if err != nil {
		fmt.Fprintln(os.Stderr, "This program could not find itself:", err)
		os.Exit(1)
	}
	if _, err := os.Stat("/userdata/system"); err != nil {
		fmt.Fprintln(os.Stderr, "This does not look like Batocera: there is no /userdata/system.")
		os.Exit(1)
	}
	target := filepath.Join(batoceraHome, programName())
	if self != target {
		qnapStop()
		data, err := os.ReadFile(self)
		if err == nil {
			err = os.MkdirAll(batoceraHome, 0755)
		}
		if err == nil {
			os.Remove(target)
			err = os.WriteFile(target, data, 0755)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "Could not put the program in", batoceraHome+":", err)
			os.Exit(1)
		}
	}
	os.MkdirAll(filepath.Dir(batoceraService), 0755)
	if err := os.WriteFile(batoceraService, []byte(batoceraScript), 0755); err != nil {
		fmt.Fprintln(os.Stderr, "Could not write", batoceraService+":", err)
		os.Exit(1)
	}
	if out, err := exec.Command("batocera-services", "enable", "deskbridge").CombinedOutput(); err != nil {
		fmt.Println("The service could not be switched on by itself (" + strings.TrimSpace(string(out)+" "+err.Error()) + ").")
		fmt.Println("Switch it on in the game menu: MAIN MENU > SYSTEM SETTINGS > SERVICES > DESKBRIDGE.")
	}
	exec.Command(target, "start").Run()
	time.Sleep(2 * time.Second)
	fmt.Println("Deskbridge is installed in", batoceraHome, "and starts with Batocera.")
	out, _ := exec.Command(target, "password", "show").Output()
	fmt.Println("\nThe password clients need:", strings.TrimSpace(string(out)))
	fmt.Println("Addresses:", strings.Join(addresses(), ", "))
}

func batoceraUninstall() {
	qnapStop()
	exec.Command("batocera-services", "disable", "deskbridge").Run()
	os.Remove(batoceraService)
	fmt.Println("Deskbridge is stopped and will not start with Batocera. To remove it altogether, delete the folder", batoceraHome+".")
}

func batoceraStatus() {
	fmt.Println("Deskbridge", proto.Version, "for", systemName(), batoceraVersion())
	if pid := runningCopy(); pid != 0 {
		fmt.Println("Service: running (program", strconv.Itoa(pid)+").")
	} else {
		fmt.Println("Service: not running. Switch it on in MAIN MENU > SYSTEM SETTINGS > SERVICES > DESKBRIDGE.")
	}
	if pw := readPassword(); pw != "" {
		fmt.Println("Password:", pw)
	} else {
		fmt.Println("Password: none yet (one is made the first time the service starts).")
	}
	fmt.Println("Addresses:", strings.Join(addresses(), ", "), "  port", proto.DefaultPort)
	if raw, err := os.ReadFile(logPath()); err == nil {
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		fmt.Println("\nThe end of the log (" + logPath() + "):")
		for _, l := range lines[max(len(lines)-15, 0):] {
			fmt.Println("  " + l)
		}
	}
}

// batoceraProbe says everything about this Batocera that bears on
// showing its screen, into a file as well as to whoever ran it: for
// finding out why there is no picture or no sound. The file is in the
// program's folder, where it can be read over the network share.
func batoceraProbe() {
	// Into the file line by line as it goes, so that what was found is
	// kept even if something further on never finishes.
	file := filepath.Join(qnapDir(), "probe.txt")
	var out io.Writer = os.Stdout
	if f, err := os.Create(file); err == nil {
		defer f.Close()
		out = io.MultiWriter(os.Stdout, f)
	}
	say := func(format string, a ...any) { fmt.Fprintf(out, format+"\n", a...) }
	say("Deskbridge %s for %s: what this Batocera says.", proto.Version, systemName())
	say("Batocera: %s", batoceraVersion())
	if raw, err := os.ReadFile("/boot/boot/batocera.board"); err == nil {
		say("Board: %s", strings.TrimSpace(string(raw)))
	}
	if o, err := exec.Command("uname", "-rm").Output(); err == nil {
		say("Kernel: %s", strings.TrimSpace(string(o)))
	}
	for _, pid := range pids() {
		switch name := procName(pid); {
		case strings.HasPrefix(name, "emulationstatio"), name == "labwc", name == "sway", name == "Xorg", name == "pipewire", name == "pipewire-pulse", name == "wireplumber", name == "pulseaudio":
			say("Running: %s (%s)", name, strings.Join(procArgs(pid), " "))
		}
	}
	say("Session: %s", strings.Join(sessionEnv()[2:], " "))
	for _, tool := range []string{"grim", "wf-recorder", "parec", "pacat", "pactl", "pw-record", "pw-cat", "ffmpeg", "batocera-services"} {
		if p, err := exec.LookPath(tool); err == nil {
			say("Has: %s", p)
		} else {
			say("Has not: %s", tool)
		}
	}
	say("Game running: %v. Half size in games: %v (a file %s turns it off).", gameRunning(), func() bool { _, err := os.Stat(fullSizeFile()); return err != nil }(), fullSizeFile())
	// The video devices, and what ffmpeg says it can encode with.
	names, _ := filepath.Glob("/sys/class/video4linux/*/name")
	for _, n := range names {
		if raw, err := os.ReadFile(n); err == nil {
			say("Video device: /dev/%s: %s", filepath.Base(filepath.Dir(n)), strings.TrimSpace(string(raw)))
		}
	}
	if o, err := exec.Command("ffmpeg", "-hide_banner", "-encoders").Output(); err == nil {
		for _, line := range strings.Split(string(o), "\n") {
			if l := strings.ToLower(line); strings.Contains(l, "264") || strings.Contains(l, "hevc") || strings.Contains(l, "v4l2") {
				say("ffmpeg encoder: %s", strings.TrimSpace(line))
			}
		}
	}
	// The display, read directly.
	saved := kmsProbe(out, qnapDir())
	// The screenshot tool.
	if _, err := exec.LookPath("grim"); err == nil {
		began := time.Now()
		pix, w, h, err := grimOnce(sessionEnv())
		if err != nil {
			say("Screenshot tool: failed: %v", err)
		} else {
			say("Screenshot tool: gave a %dx%d picture in %v.", w, h, time.Since(began).Round(time.Millisecond))
			if !saved {
				img := image.NewNRGBA(image.Rect(0, 0, w, h))
				for i := 0; i < w*h; i++ {
					img.Pix[i*4], img.Pix[i*4+1], img.Pix[i*4+2], img.Pix[i*4+3] = pix[i*4+2], pix[i*4+1], pix[i*4], 255
				}
				if f, err := os.Create(filepath.Join(qnapDir(), "deskbridge-screen-grim.png")); err == nil {
					png.Encode(f, img)
					f.Close()
				}
			}
		}
	}
	// Input devices.
	if in, err := newUinputPointing(1920, 1080); err != nil {
		say("Keyboard and mouse: cannot be made: %v", err)
	} else {
		say("Keyboard and mouse: devices can be made.")
		in.close()
	}
	// Sound: each recorder there is, for a moment.
	env := sessionEnv()
	for _, c := range batoceraRecorders() {
		path, err := exec.LookPath(c[0])
		if err != nil {
			continue
		}
		cmd := exec.Command(path, c[1:]...)
		cmd.Env = env
		var errs bytes.Buffer
		cmd.Stderr = &errs
		pipe, _ := cmd.StdoutPipe()
		if err := cmd.Start(); err != nil {
			say("Sound with %s: could not be started: %v", c[0], err)
			continue
		}
		got := make(chan int, 1)
		go func() {
			n, _ := io.ReadFull(pipe, make([]byte, 19200))
			got <- n
		}()
		select {
		case n := <-got:
			say("Sound with %s: gave %d bytes (it works if that is 19200). %s", c[0], n, strings.TrimSpace(errs.String()))
		case <-time.After(3 * time.Second):
			say("Sound with %s: started but gave nothing in three seconds. %s", c[0], strings.TrimSpace(errs.String()))
		}
		cmd.Process.Kill()
		cmd.Wait()
	}
	say("Video: trying each way of encoding (up to a minute)...")
	if kinds, note := ffenc.Working(); !ffenc.Available() {
		say("Video: no ffmpeg. Moving pictures will be sent as changed areas only.")
	} else {
		say("Video: ffmpeg can encode with: %v %s", kinds, note)
	}
	say("Wake-ups for other computers go out from: %s", wake.Format(wake.LocalAddresses()))
	fmt.Println("\nAll of that is also in", file, "(on the network share: system\\deskbridge\\probe.txt). It holds no password.")
}
