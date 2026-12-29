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
	"sync"
	"sync/atomic"
	"syscall"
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

// gameMenu finds the game menu itself (EmulationStation), not the script
// of the same name that starts it: its number, or "".
func gameMenu() string {
	for _, pid := range pids() {
		if !strings.HasPrefix(procName(pid), "emulationstatio") {
			continue
		}
		if args := procArgs(pid); len(args) > 0 && !strings.HasSuffix(args[0], "sh") {
			return pid
		}
	}
	return ""
}

// parentOf is the number of the program that started the one given.
func parentOf(pid string) string {
	raw, err := os.ReadFile("/proc/" + pid + "/stat")
	if err != nil {
		return ""
	}
	// "number (name) state parent ...": the name may hold anything, so
	// what follows its last bracket is what is read.
	rest := string(raw)
	if i := strings.LastIndexByte(rest, ')'); i >= 0 {
		if f := strings.Fields(rest[i+1:]); len(f) >= 2 {
			return f[1]
		}
	}
	return ""
}

// startedByMenu lists the programs the game menu has started and that
// are still running, with what each was started as: a game, with its
// launcher and its emulator, is among them for as long as it runs.
func startedByMenu() (pidsOut []string, what []string) {
	menu := gameMenu()
	if menu == "" {
		return nil, nil
	}
	for _, pid := range pids() {
		for p, hops := parentOf(pid), 0; p != "" && p != "0" && p != "1" && hops < 8; p, hops = parentOf(p), hops+1 {
			if p == menu {
				pidsOut = append(pidsOut, pid)
				what = append(what, procName(pid)+" ("+strings.Join(procArgs(pid), " ")+")")
				break
			}
		}
	}
	return pidsOut, what
}

var (
	gameMu    sync.Mutex
	gameSince = map[string]time.Time{} // programs the game menu started, and since when each has been seen
)

// gameRunning reports whether Batocera is running a game. A game is
// started by the game menu, through Batocera's launcher, and both the
// launcher and the emulator are there for as long as it runs: so a game
// is running if the launcher is (by any of the names it has gone by), or
// if anything the game menu started has been running for a few seconds
// (the menu also runs small helpers, which come and go at once).
func gameRunning() bool {
	started, _ := startedByMenu()
	gameMu.Lock()
	defer gameMu.Unlock()
	now := time.Now()
	seen := map[string]bool{}
	running := false
	for _, pid := range started {
		seen[pid] = true
		if gameSince[pid].IsZero() {
			gameSince[pid] = now
		}
		running = running || now.Sub(gameSince[pid]) >= 3*time.Second
		for i, a := range procArgs(pid) {
			if i < 4 && (strings.Contains(a, "emulatorlauncher") || strings.Contains(a, "batocera-launch") || strings.Contains(a, "configgen")) {
				running = true
			}
		}
	}
	for pid := range gameSince {
		if !seen[pid] {
			delete(gameSince, pid)
		}
	}
	return running
}

// fullSizeFile is the file whose being there keeps the picture at full
// size in games too: fullres.txt beside the program (on the network
// share: system\deskbridge\fullres.txt). What is in it does not matter.
func fullSizeFile() string { return filepath.Join(qnapDir(), "fullres.txt") }

// wantHalf reports whether the screen should be read at half size now:
// while a game runs, unless the person has said not to. A game is drawn
// small and blown up to fill the screen, so half the size loses little
// of it and is a quarter of the work to read, encode and send.
func wantHalf() (game, allowed bool) {
	if _, err := os.Stat(fullSizeFile()); err == nil {
		return false, false
	}
	// Nor if a client that is connected has asked for full size: every
	// client is shown the one picture, so one asking is enough.
	sessMu.Lock()
	for s := range sessions {
		if s.fullGames.Load() {
			sessMu.Unlock()
			return false, false
		}
	}
	sessMu.Unlock()
	return gameRunning(), true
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

// encoderLab tries the video hardware's H.264 encoder several ways, by
// the tools Batocera has, each for a few seconds, and says what came of
// each: for finding a way of using it that works (see README: Video). It
// also times the processor's encoder, which is what is used meanwhile.
func encoderLab(say func(format string, a ...any)) {
	dir, err := os.MkdirTemp("", "deskbridge-lab")
	if err != nil {
		return
	}
	defer os.RemoveAll(dir)
	try := func(name string, wait time.Duration, out string, program string, args ...string) {
		path, err := exec.LookPath(program)
		if err != nil {
			say("Encoder trial %s: no %s here.", name, program)
			return
		}
		cmd := exec.Command(path, args...)
		cmd.Env = sessionEnv()
		var said bytes.Buffer
		cmd.Stdout, cmd.Stderr = &said, &said
		// Stopped together with anything it started, and not waited on
		// for ever: a helper it leaves behind would otherwise keep what
		// it says open, and the wait for that would never end.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.WaitDelay = 2 * time.Second
		began := time.Now()
		if err := cmd.Start(); err != nil {
			say("Encoder trial %s: could not be started: %v", name, err)
			return
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		result := ""
		select {
		case err := <-done:
			result = "finished"
			if err != nil {
				result = "failed (" + err.Error() + ")"
			}
		case <-time.After(wait):
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			cmd.Process.Kill()
			<-done
			result = "did not finish in " + wait.String() + " and was stopped"
		}
		size := int64(-1)
		if out != "" {
			if info, err := os.Stat(out); err == nil {
				size = info.Size()
			}
		}
		lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(said.String(), "\r", "\n")), "\n")
		keep := 6
		if strings.HasPrefix(name, "E") {
			keep = 60 // (lists, wanted whole)
		}
		say("Encoder trial %s: %s after %v; wrote %d bytes. It said: %s", name, result, time.Since(began).Round(100*time.Millisecond), size,
			strings.Join(lines[max(len(lines)-keep, 0):], " / "))
	}
	src := []string{"-hide_banner", "-nostdin", "-f", "lavfi", "-i", "testsrc=size=640x368:rate=30", "-frames:v", "30"}
	with := func(more ...string) []string { return append(append([]string{}, src...), more...) }
	a, b, c, d := filepath.Join(dir, "a.h264"), filepath.Join(dir, "b.h264"), filepath.Join(dir, "c.mp4"), filepath.Join(dir, "d.h264")
	i := filepath.Join(dir, "i.h264")
	// What the encoder itself says it takes and can be set to, and the
	// encoder worked directly, with no ffmpeg or gstreamer in between:
	// these first, as they say most.
	try("E (what the encoder takes)", 5*time.Second, "", "v4l2-ctl", "-d", "/dev/video11", "--list-formats-out", "--list-formats")
	try("E2 (what the encoder can be set to)", 5*time.Second, "", "sh", "-c", "v4l2-ctl -d /dev/video11 --list-ctrls 2>&1 | tr '\\n' ';' | cut -c1-1500")
	try("I (the encoder worked directly)", 8*time.Second, i, "v4l2-ctl", "-d", "/dev/video11",
		"--set-fmt-video-out=width=640,height=368,pixelformat=YU12", "--set-fmt-video=width=640,height=368,pixelformat=H264",
		"--stream-out-mmap=4", "--stream-mmap=4", "--stream-count=30", "--stream-to="+i)
	try("I2 (the encoder worked directly, handed pictures as the screen holds them)", 8*time.Second, i+"2", "v4l2-ctl", "-d", "/dev/video11",
		"--set-fmt-video-out=width=640,height=368,pixelformat=XR24", "--set-fmt-video=width=640,height=368,pixelformat=H264",
		"--stream-out-mmap=4", "--stream-mmap=4", "--stream-count=30", "--stream-to="+i+"2")
	try("D (gstreamer)", 8*time.Second, d, "gst-launch-1.0", "-q", "videotestsrc", "num-buffers=30", "!", "video/x-raw,width=640,height=368,framerate=30/1", "!",
		"v4l2h264enc", "!", "video/x-h264,level=(string)4", "!", "filesink", "location="+d)
	try("F (gstreamer's encoder)", 5*time.Second, "", "sh", "-c", "gst-inspect-1.0 v4l2h264enc 2>&1 | head -5 | tr '\\n' ';'")
	try("A (ffmpeg, yuv420p, raw H.264)", 8*time.Second, a, "ffmpeg", with("-loglevel", "verbose", "-c:v", "h264_v4l2m2m", "-pix_fmt", "yuv420p", "-b:v", "2M", "-f", "h264", "-y", a)...)
	try("B (ffmpeg, nv12)", 8*time.Second, b, "ffmpeg", with("-c:v", "h264_v4l2m2m", "-pix_fmt", "nv12", "-b:v", "2M", "-f", "h264", "-y", b)...)
	try("C (ffmpeg, into an mp4)", 8*time.Second, c, "ffmpeg", with("-c:v", "h264_v4l2m2m", "-pix_fmt", "yuv420p", "-b:v", "2M", "-y", c)...)
	// The processor's encoder, at the two sizes a game is sent at: how
	// long 120 pictures take says how many a second it can manage.
	try("G (the processor, 960x540, 120 pictures)", 30*time.Second, "", "ffmpeg", "-hide_banner", "-nostdin", "-f", "lavfi", "-i", "testsrc2=size=960x540:rate=60", "-frames:v", "120",
		"-c:v", "libx264", "-preset", "ultrafast", "-tune", "zerolatency", "-threads", "2", "-f", "null", "-")
	try("H (the processor, 1920x1080, 120 pictures)", 40*time.Second, "", "ffmpeg", "-hide_banner", "-nostdin", "-f", "lavfi", "-i", "testsrc2=size=1920x1080:rate=60", "-frames:v", "120",
		"-c:v", "libx264", "-preset", "ultrafast", "-tune", "zerolatency", "-threads", "2", "-f", "null", "-")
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
	for _, tool := range []string{"grim", "wf-recorder", "parec", "pacat", "pactl", "pw-record", "pw-cat", "ffmpeg", "batocera-services", "gst-launch-1.0", "gst-inspect-1.0", "v4l2-ctl"} {
		if p, err := exec.LookPath(tool); err == nil {
			say("Has: %s", p)
		} else {
			say("Has not: %s", tool)
		}
	}
	_, startedAs := startedByMenu()
	for _, w := range startedAs {
		say("Started by the game menu: %s", w)
	}
	gameRunning()
	time.Sleep(3200 * time.Millisecond) // (anything the menu started counts as a game once it has run three seconds)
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
		cmd.WaitDelay = 2 * time.Second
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
	encoderLab(say)
	say("Wake-ups for other computers go out from: %s", wake.Format(wake.LocalAddresses()))
	fmt.Println("\nAll of that is also in", file, "(on the network share: system\\deskbridge\\probe.txt). It holds no password.")
}
