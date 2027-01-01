//go:build linux

package main

// A QNAP NAS showing HD Station.
//
// A NAS has no desktop of its own. What QNAP offers for the HDMI port is
// HD Station (HybridDesk Station): an Ubuntu system kept in a folder of
// its own, run "chroot" (with that folder as its whole world), whose X
// display draws what a television plugged into the NAS shows. That
// display is what this edition lets a client see and work:
//
//   - The screen is read from HD Station's X display, and the keyboard
//     and mouse are worked through it, exactly as for a Steam Deck's
//     Desktop mode (x11.go). The display is found by looking for the X
//     server among the running programs, and reached through that
//     program's own view of the files (/proc/<its number>/root), so it
//     does not matter where on the NAS HD Station is kept.
//
//   - Sound is recorded from HD Station's sound system (PulseAudio) by
//     running its own recorder, inside its folder, as the user whose
//     sound it is.
//
// QTS has no service manager of the usual kind: an app from App Center
// is started and stopped by a script of its own (see qnap/Deskbridge.sh).
// So this edition can put itself in the background ("start"), and find
// and stop that copy ("stop"); the script does nothing else. It keeps
// everything in the app's own folder, and runs as the administrator, as
// apps on a NAS do.

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/png"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"deskbridge/internal/ffenc"
	"deskbridge/internal/proto"
)

const (
	qnapApp     = "Deskbridge"            // the app's name in App Center
	qnapApps    = "/etc/config/qpkg.conf" // QTS's list of installed apps
	qnapPidFile = "/var/run/deskbridge.pid"
)

// qnapDir is the app's folder: the one this program is in.
func qnapDir() string {
	if isKindle() {
		return kindleDir() // (a Kindle keeps it on its drive and runs a copy: see kindle.go)
	}
	if exe, err := selfPath(); err == nil {
		return filepath.Dir(exe)
	}
	return "."
}

// appSetting reads one setting of one app from QTS's list of installed
// apps ("[HD_Station]", then lines of "Name = value").
func appSetting(app, name string) string {
	raw, _ := os.ReadFile(qnapApps)
	in := false
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			in = strings.EqualFold(line, "["+app+"]")
			continue
		}
		if k, v, ok := strings.Cut(line, "="); in && ok && strings.EqualFold(strings.TrimSpace(k), name) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// ---------- finding HD Station's display ----------

// xServer is an X display found running.
type xServer struct {
	pid     string
	root    string // its view of the files: /proc/<pid>/root
	folder  string // the folder that view is of, if it can be told
	display string // its number, such as "0"
	auth    string // the key file it was started with, as a path here; "" if none
	ours    bool   // it shares this program's view of what is mounted (so is not in a container)
	hd      bool   // its folder is HD Station's
}

func procArgs(pid string) []string {
	raw, _ := os.ReadFile("/proc/" + pid + "/cmdline")
	return strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
}

func procEnv(pid string) map[string]string {
	out := map[string]string{}
	raw, _ := os.ReadFile("/proc/" + pid + "/environ")
	for _, kv := range bytes.Split(raw, []byte{0}) {
		if k, v, ok := strings.Cut(string(kv), "="); ok {
			out[k] = v
		}
	}
	return out
}

func procName(pid string) string {
	raw, _ := os.ReadFile("/proc/" + pid + "/comm")
	return strings.TrimSpace(string(raw))
}

// pids lists the running programs' numbers.
func pids() []string {
	var out []string
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		if n := e.Name(); n[0] >= '1' && n[0] <= '9' {
			out = append(out, n)
		}
	}
	return out
}

// under gives a path as a program with the given view of the files sees
// it, as a path here.
func under(root, path string) string {
	if path == "" {
		return ""
	}
	return filepath.Join(root, filepath.Clean("/"+path))
}

// findX lists the X displays running on the NAS, the likeliest to be HD
// Station's first: one whose folder is HD Station's, then any other that
// is not in a container. (Containers that draw to a display of their own
// are common on a NAS, and theirs is not the one wanted.)
func findX() []xServer {
	hdFolder := appSetting("HD_Station", "Install_Path")
	mine, _ := os.Readlink("/proc/self/ns/mnt")
	var found []xServer
	for _, pid := range pids() {
		switch procName(pid) {
		case "Xorg", "X", "Xorg.bin", "Xvfb", "Xtigervnc", "Xvnc":
		default:
			continue
		}
		x := xServer{pid: pid, root: "/proc/" + pid + "/root", display: "0"}
		x.folder, _ = os.Readlink(x.root)
		args := procArgs(pid)
		for i, a := range args {
			if i > 0 && strings.HasPrefix(a, ":") {
				if _, err := strconv.Atoi(strings.TrimPrefix(a, ":")); err == nil {
					x.display = strings.TrimPrefix(a, ":")
				}
			}
			if a == "-auth" && i+1 < len(args) {
				x.auth = under(x.root, args[i+1])
			}
		}
		theirs, _ := os.Readlink("/proc/" + pid + "/ns/mnt")
		x.ours = mine != "" && theirs == mine
		x.hd = x.folder != "" && x.folder != "/" && (x.folder == hdFolder || strings.Contains(x.folder, "HD_Station"))
		found = append(found, x)
	}
	rank := func(x xServer) int {
		switch {
		case x.hd:
			return 0
		case x.ours && procName(x.pid) != "Xvfb":
			return 1
		case x.ours:
			return 2
		}
		return 3
	}
	sort.SliceStable(found, func(i, j int) bool { return rank(found[i]) < rank(found[j]) })
	return found
}

// keys lists the key files that might let this program onto a display,
// likeliest first, ending with none at all (a display may ask for none).
func (x xServer) keys() []string {
	var out []string
	add := func(path string) {
		if path == "" {
			return
		}
		for _, o := range out {
			if o == path {
				return
			}
		}
		if _, err := os.Stat(path); err == nil {
			out = append(out, path)
		}
	}
	add(x.auth)
	// What the programs drawing on that display were told to use.
	for _, pid := range pids() {
		if folder, _ := os.Readlink("/proc/" + pid + "/root"); folder != x.folder {
			continue
		}
		if e := procEnv(pid); strings.TrimPrefix(e["DISPLAY"], ":") == x.display || strings.HasPrefix(e["DISPLAY"], ":"+x.display+".") {
			add(under(x.root, e["XAUTHORITY"]))
			if e["HOME"] != "" {
				add(under(x.root, e["HOME"]+"/.Xauthority"))
			}
		}
	}
	add(under(x.root, "/root/.Xauthority"))
	homes, _ := filepath.Glob(under(x.root, "/home") + "/*/.Xauthority")
	for _, h := range homes {
		add(h)
	}
	return append(out, "")
}

// open connects to the display, trying each key in turn.
func (x xServer) open() (*x11, error) {
	var last error
	for _, key := range x.keys() {
		c, err := dialX11At(x.root+"/tmp/.X11-unix/X"+x.display, x.display, key)
		if err != nil && errors.Is(err, os.ErrNotExist) {
			// No file to connect to: try the display's other door, a name
			// that is not a file (and so is not inside its folder).
			c, err = dialX11At("@/tmp/.X11-unix/X"+x.display, x.display, key)
		}
		if err == nil {
			return c, nil
		}
		last = err
	}
	return nil, last
}

// noHDStation says why there is no screen to show.
func noHDStation() string {
	switch enabled := appSetting("HD_Station", "Enable"); {
	case appSetting("HD_Station", "Install_Path") == "":
		return "HD Station is not installed on this NAS. Install it from App Center: its screen is what Deskbridge shows."
	case !strings.EqualFold(enabled, "TRUE"):
		return "HD Station is stopped. Start it in App Center: its screen is what Deskbridge shows."
	}
	return "HD Station is installed but its screen is not running. It may be waiting for a display on the HDMI port: plug a television, monitor or HDMI dummy plug into the NAS, or stop and start HD Station in App Center."
}

// runHD shows HD Station's screen until nobody is watching or it goes.
func (s *screen) runHD() {
	found := findX()
	if len(found) == 0 {
		s.setInput(nil)
		s.say("Screen: none found.", noHDStation())
		time.Sleep(2 * time.Second)
		return
	}
	x, err := found[0].open()
	if err != nil {
		s.setInput(nil)
		s.say("Screen: HD Station.", "Could not open HD Station's display: "+err.Error()+".")
		time.Sleep(2 * time.Second)
		return
	}
	what := "HD Station"
	if !found[0].hd {
		what = "the display found running (not recognised as HD Station's)"
	}
	log.Printf("screen: %s, display :%s of program %s, %dx%d", what, found[0].display, found[0].pid, x.w, x.h)
	s.watchX11(x, "Screen: HD Station.", "HD Station's display")
}

// ---------- sound ----------

// hdRecorder makes the command that records what HD Station is playing:
// HD Station's own recorder, run inside its folder as the user whose
// sound system it is.
func hdRecorder() (*exec.Cmd, error) {
	found := findX()
	if len(found) == 0 {
		return nil, errors.New("HD Station is not running")
	}
	root, folder := found[0].root, found[0].folder
	var pulse string
	for _, pid := range pids() {
		if procName(pid) != "pulseaudio" {
			continue
		}
		if f, _ := os.Readlink("/proc/" + pid + "/root"); f == folder {
			pulse = pid
			break
		}
	}
	if pulse == "" {
		return nil, errors.New("HD Station's sound system (PulseAudio) is not running")
	}
	recorder := ""
	for _, p := range []string{"/usr/bin/parec", "/usr/bin/pacat", "/bin/parec"} {
		if _, err := os.Stat(under(root, p)); err == nil {
			recorder = p
			break
		}
	}
	if recorder == "" {
		return nil, errors.New("HD Station has no sound recorder (parec)")
	}
	args := []string{"--format=s16le", "--rate=48000", "--channels=2", "--latency-msec=20", "--client-name=Deskbridge", "-d", "@DEFAULT_MONITOR@"}
	if strings.HasSuffix(recorder, "pacat") {
		args = append([]string{"--record"}, args...)
	}
	cmd := exec.Command(recorder, args...)
	cmd.Dir = "/"
	attr := &syscall.SysProcAttr{Chroot: root}
	if folder != "" && folder != "/" {
		attr.Chroot = folder
	} else if folder == "/" {
		attr.Chroot = ""
	}
	cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C"}
	system := false
	for _, a := range procArgs(pulse) {
		system = system || a == "--system"
	}
	if !system {
		// As the user whose sound system it is, and told what it was told
		// about where its things are.
		if info, err := os.Stat("/proc/" + pulse); err == nil {
			if st, ok := info.Sys().(*syscall.Stat_t); ok {
				attr.Credential = &syscall.Credential{Uid: st.Uid, Gid: st.Gid}
			}
		}
		e := procEnv(pulse)
		for _, k := range []string{"HOME", "USER", "XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "PULSE_RUNTIME_PATH", "PULSE_STATE_PATH", "PULSE_SERVER", "PULSE_COOKIE", "DBUS_SESSION_BUS_ADDRESS"} {
			if e[k] != "" {
				cmd.Env = append(cmd.Env, k+"="+e[k])
			}
		}
	}
	cmd.SysProcAttr = attr
	return cmd, nil
}

// ---------- starting, stopping, and what to tell the person ----------

// qnapStarting is what this edition does once as it starts running.
func qnapStarting() {
	// The NAS has other work to do: the video encoder is not given every
	// core.
	ffenc.SoftwareThreads = 2
	// An ffmpeg for encoding video: one put in the app's folder, else
	// whichever of the NAS's own is found. (Which of them can encode what
	// is tried out in the usual way: see video.go.)
	candidates := []string{filepath.Join(qnapDir(), "ffmpeg")}
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		candidates = append(candidates, p)
	}
	candidates = append(candidates, "/usr/local/medialibrary/bin/ffmpeg", "/mnt/ext/opt/medialibrary/bin/ffmpeg", "/usr/local/apache/bin/ffmpeg")
	more, _ := filepath.Glob("/share/*/.qpkg/*/bin/ffmpeg")
	for _, p := range append(candidates, more...) {
		if info, err := os.Stat(p); err == nil && !info.IsDir() && info.Mode()&0111 != 0 {
			ffenc.Program = p
			log.Print("video: using ", p)
			break
		}
	}
	// App Center shows the version it installed; say which one is running
	// now, which an update sent by a client will have changed.
	if v := appVersion(proto.Version); appSetting(qnapApp, "Install_Path") != "" && appSetting(qnapApp, "Version") != v {
		exec.Command("/sbin/setcfg", qnapApp, "Version", v, "-f", qnapApps).Run()
	}
}

// appVersion is a version as App Center is told it, which allows ten
// characters: 1.14.0-alpha.25 is 1.14.0a25 there (build.sh does the same
// for the package).
func appVersion(v string) string {
	v = strings.Replace(v, "-alpha.", "a", 1)
	return strings.Replace(v, "-beta.", "b", 1)
}

// runningCopy finds the copy of this program that "start" put in the
// background: its number, or 0.
func runningCopy() int {
	raw, err := os.ReadFile(qnapPidFile)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 || pid == os.Getpid() {
		return 0
	}
	if procName(strconv.Itoa(pid)) != procName(strconv.Itoa(os.Getpid())) {
		return 0 // that number is some other program's by now
	}
	return pid
}

// qnapStart puts the server in the background, where it carries on
// after whoever started it has gone.
func qnapStart() {
	if isKindle() {
		// From a fresh copy of what is on the Kindle's drive (see kindle.go).
		if runningCopy() != 0 {
			fmt.Println("Deskbridge is already running.")
		} else if err := kindleStart(); err != nil {
			fmt.Fprintln(os.Stderr, "Could not start Deskbridge:", err)
			os.Exit(1)
		} else {
			fmt.Println("Deskbridge started.")
		}
		return
	}
	if pid := runningCopy(); pid != 0 {
		fmt.Println("Deskbridge is already running.")
		return
	}
	exe, err := selfPath()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Could not find this program:", err)
		os.Exit(1)
	}
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	cmd := exec.Command(exe, "run")
	cmd.Dir = filepath.Dir(exe)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = null, null, null
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "Could not start Deskbridge:", err)
		os.Exit(1)
	}
	os.WriteFile(qnapPidFile, []byte(strconv.Itoa(cmd.Process.Pid)+"\n"), 0644)
	cmd.Process.Release()
	fmt.Println("Deskbridge started.")
}

// qnapStop stops the copy in the background, and reports whether there
// was one.
func qnapStop() bool {
	pid := runningCopy()
	if pid == 0 {
		os.Remove(qnapPidFile)
		return false
	}
	syscall.Kill(pid, syscall.SIGTERM)
	for i := 0; i < 50 && runningCopy() == pid; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if runningCopy() == pid {
		syscall.Kill(pid, syscall.SIGKILL)
	}
	os.Remove(qnapPidFile)
	return true
}

// qnapRestartIfRunning starts the background copy afresh, as after its
// password is changed.
func qnapRestartIfRunning() {
	if qnapStop() {
		qnapStart()
	}
}

func qnapStatus() {
	fmt.Println("Deskbridge", proto.Version, "for", systemName())
	if pid := runningCopy(); pid != 0 {
		fmt.Println("Service: running (program", strconv.Itoa(pid)+").")
	} else {
		fmt.Println("Service: not running. Start Deskbridge in App Center.")
	}
	if pw := readPassword(); pw != "" {
		fmt.Println("Password:", pw)
	} else {
		fmt.Println("Password: none yet (one is made the first time the service starts).")
	}
	fmt.Println("Addresses:", strings.Join(addresses(), ", "), "  port", proto.DefaultPort)
	if found := findX(); len(found) == 0 {
		fmt.Println("Screen:", noHDStation())
	} else if x, err := found[0].open(); err != nil {
		fmt.Println("Screen: HD Station's display could not be opened:", err)
	} else {
		fmt.Printf("Screen: HD Station's display, %dx%d.\n", x.w, x.h)
		if x.xtest == 0 {
			fmt.Println("Keyboard and mouse: cannot be worked (the display lacks the XTEST extension).")
		} else {
			fmt.Println("Keyboard and mouse: can be worked.")
		}
		x.close()
	}
	if cmd, err := hdRecorder(); err != nil {
		fmt.Println("Sound: none:", err.Error()+".")
	} else {
		fmt.Println("Sound: recorded with HD Station's", filepath.Base(cmd.Path)+".")
	}
	if raw, err := os.ReadFile(logPath()); err == nil {
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		fmt.Println("\nThe end of the log (" + logPath() + "):")
		for _, l := range lines[max(len(lines)-15, 0):] {
			fmt.Println("  " + l)
		}
	}
}

// qnapProbe prints everything about the NAS that bears on showing HD
// Station, and saves a picture of the screen: for finding out why there
// is no picture, or the wrong one.
func qnapProbe() {
	fmt.Println("Deskbridge", proto.Version, "for", systemName()+": what the NAS says.")
	if os.Geteuid() != 0 {
		fmt.Println("(Not running as the administrator: much of this will be hidden. Sign in as an administrator and use sudo.)")
	}
	raw, _ := os.ReadFile("/etc/config/uLinux.conf")
	for _, line := range strings.Split(string(raw), "\n") {
		if t := strings.TrimSpace(line); strings.HasPrefix(t, "Version =") || strings.HasPrefix(t, "Model =") || strings.HasPrefix(t, "Build Number =") {
			fmt.Println("QTS:", t)
		}
	}
	if out, err := exec.Command("uname", "-rm").Output(); err == nil {
		fmt.Println("Kernel:", strings.TrimSpace(string(out)))
	}
	fmt.Printf("HD Station: folder %q, enabled %q, version %q\n", appSetting("HD_Station", "Install_Path"), appSetting("HD_Station", "Enable"), appSetting("HD_Station", "Version"))
	found := findX()
	if len(found) == 0 {
		fmt.Println("No X display is running.", noHDStation())
	}
	for i, x := range found {
		fmt.Printf("Display %d: program %s (%s), :%s, folder %q, HD Station's: %v, outside containers: %v\n  started as: %s\n",
			i+1, x.pid, procName(x.pid), x.display, x.folder, x.hd, x.ours, strings.Join(procArgs(x.pid), " "))
		for _, key := range x.keys() {
			name := key
			if name == "" {
				name = "(no key)"
			}
			c, err := dialX11At(x.root+"/tmp/.X11-unix/X"+x.display, x.display, key)
			if err != nil && errors.Is(err, os.ErrNotExist) {
				c, err = dialX11At("@/tmp/.X11-unix/X"+x.display, x.display, key)
			}
			if err != nil {
				fmt.Printf("  with %s: %v\n", name, err)
				continue
			}
			fmt.Printf("  with %s: connected, %dx%d, keyboard and mouse: %v\n", name, c.w, c.h, c.xtest != 0)
			pix := make([]byte, c.w*c.h*4)
			began := time.Now()
			if err := c.grab(pix, c.w, c.h); err != nil {
				fmt.Println("  reading the screen failed:", err)
			} else {
				took := time.Since(began)
				img := image.NewNRGBA(image.Rect(0, 0, c.w, c.h))
				for p := 0; p < c.w*c.h; p++ {
					img.Pix[p*4], img.Pix[p*4+1], img.Pix[p*4+2], img.Pix[p*4+3] = pix[p*4+2], pix[p*4+1], pix[p*4], 255
				}
				file := filepath.Join(qnapDir(), "deskbridge-screen-"+strconv.Itoa(i+1)+".png")
				f, err := os.Create(file)
				if err == nil {
					err = png.Encode(f, img)
					f.Close()
				}
				if err != nil {
					fmt.Println("  the picture was read but could not be saved:", err)
				} else {
					fmt.Printf("  the picture was read in %v and saved as %s\n", took.Round(time.Millisecond), file)
				}
			}
			c.close()
			break
		}
	}
	for _, pid := range pids() {
		if procName(pid) == "pulseaudio" {
			folder, _ := os.Readlink("/proc/" + pid + "/root")
			fmt.Printf("Sound system: program %s, folder %q, started as: %s\n", pid, folder, strings.Join(procArgs(pid), " "))
		}
	}
	if cmd, err := hdRecorder(); err != nil {
		fmt.Println("Sound: none:", err.Error()+".")
	} else {
		cmd.Stderr = nil
		out, _ := cmd.StdoutPipe()
		if err := cmd.Start(); err != nil {
			fmt.Println("Sound: the recorder could not be started:", err)
		} else {
			got := make(chan int, 1)
			go func() {
				buf := make([]byte, 19200)
				n := 0
				for n < len(buf) {
					m, err := out.Read(buf[n:])
					n += m
					if err != nil {
						break
					}
				}
				got <- n
			}()
			select {
			case n := <-got:
				fmt.Printf("Sound: the recorder gave %d bytes (it works if that is 19200).\n", n)
			case <-time.After(3 * time.Second):
				fmt.Println("Sound: the recorder started but gave nothing in three seconds.")
			}
			cmd.Process.Kill()
			cmd.Wait()
		}
	}
	qnapStarting()
	if ffenc.Program == "" {
		fmt.Println("Video: no ffmpeg found. Moving pictures will be sent as changed areas only, which is slower for video.")
	} else {
		kinds, note := ffenc.Working()
		fmt.Printf("Video: %s; can encode with: %v %s\n", ffenc.Program, kinds, note)
	}
}
