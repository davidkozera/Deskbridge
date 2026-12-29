// Package ffenc encodes video with the ffmpeg program, for the Steam Deck
// server: SteamOS has ffmpeg, and through it the Deck's hardware encoder
// (VA-API), which a program cannot otherwise reach without libraries that
// differ from one SteamOS version to the next.
//
// ffmpeg is run as a child process. Pictures go to it down a pipe, one
// after another, exactly as they sit in memory. It writes each encoded
// frame as a file of its own in a scratch directory in memory (never on
// disk), renaming it into place only once it is complete, so a frame is
// never read half-written and never has to be picked out of a stream: a
// file there is a whole frame. The encoder is set up to give a frame out
// for each one in, without holding any back.
package ffenc

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The codecs, numbered as the Deskbridge protocol numbers them.
const (
	H264 = 2
	HEVC = 1
)

// Kind is one way of encoding: a codec and the ffmpeg encoder that does it.
type Kind struct {
	Codec    byte
	Name     string // for people: "the Deck's graphics hardware (VA-API)"
	Hardware bool
	args     func(bitrate int) []string // ffmpeg's arguments between the input and the output
}

func (k Kind) String() string { return k.Name }

// CodecName is a codec's name for people.
func CodecName(codec byte) string {
	if codec == HEVC {
		return "H.265"
	}
	return "H.264"
}

// renderNode is the graphics device VA-API encodes on.
const renderNode = "/dev/dri/renderD128"

func rate(bitrate int) []string {
	b := strconv.Itoa(bitrate)
	return []string{"-b:v", b, "-maxrate", b, "-bufsize", strconv.Itoa(bitrate / 2)}
}

// Kinds lists every way known, best first within each codec: the graphics
// hardware, then the processor.
func Kinds() []Kind {
	vaapi := func(encoder string, extra ...string) func(int) []string {
		return func(bitrate int) []string {
			// Converted to the encoder's layout and handed to the
			// graphics hardware; no frames held back for reordering; a
			// key frame only at the start (one can be had at any time by
			// starting again).
			args := append([]string{"-vaapi_device", renderNode, "-vf", "format=nv12,hwupload",
				"-c:v", encoder, "-bf", "0", "-g", "100000"}, extra...)
			return append(args, rate(bitrate)...)
		}
	}
	// "-async_depth 1" tells the hardware encoder to work on one frame at
	// a time, which is what keeps it from holding frames back. An ffmpeg
	// too old to know the option is tried without it.
	const hardware = "the graphics hardware (VA-API)"
	return []Kind{
		{HEVC, hardware, true, vaapi("hevc_vaapi", "-async_depth", "1")},
		{HEVC, hardware, true, vaapi("hevc_vaapi")},
		{H264, hardware, true, vaapi("h264_vaapi", "-async_depth", "1")},
		{H264, hardware, true, vaapi("h264_vaapi")},
		// A Raspberry Pi up to the 4 has an H.264 encoder of its own,
		// reached through Linux's video devices. (On anything else this
		// fails its trial and is passed over.)
		// It is particular about what it is asked, so it is asked a few
		// ways, plainest first; the first that works is the one used.
		{H264, v4l2, true, v4l2Args("yuv420p", "-g", "100000")},
		{H264, v4l2, true, v4l2Args("nv12", "-g", "100000")},
		{H264, v4l2, true, v4l2Args("yuv420p")},
		{H264, v4l2, true, v4l2Args("yuv420p", "-num_output_buffers", "4", "-num_capture_buffers", "4", "-g", "100000")},
		{H264, "the processor (x264)", false, func(bitrate int) []string {
			return append([]string{"-c:v", "libx264", "-preset", "ultrafast", "-tune", "zerolatency", "-pix_fmt", "yuv420p",
				"-x264-params", "keyint=100000:scenecut=0", "-threads", strconv.Itoa(SoftwareThreads)}, rate(bitrate)...)
		}},
	}
}

const v4l2 = "the video hardware (V4L2)"

// v4l2Args asks for the video hardware's H.264 encoder, with pictures
// handed to it in the given layout. Only a bit rate is asked for: the
// hardware decides the rest, and refuses much of what a software encoder
// takes.
func v4l2Args(layout string, extra ...string) func(int) []string {
	return func(bitrate int) []string {
		args := append([]string{"-c:v", "h264_v4l2m2m", "-pix_fmt", layout}, extra...)
		return append(args, "-b:v", strconv.Itoa(bitrate))
	}
}

// Program is the ffmpeg to run, found once.
var (
	programOnce sync.Once
	program     string
)

// Program, if set before anything here is first used, is the ffmpeg to
// run, for a computer where it is not among the programs found by name.
var Program string

// Available reports whether ffmpeg is installed.
func Available() bool {
	programOnce.Do(func() {
		if program = Program; program == "" {
			program, _ = exec.LookPath("ffmpeg")
		}
	})
	return program != ""
}

// Packet is one encoded frame.
type Packet struct {
	Data    []byte
	Key     bool // decoding can start here
	Picture int  // which picture it is of: 0 for the first given to Encode, and so on
}

// Encoder is a running ffmpeg.
type Encoder struct {
	Kind Kind
	W, H int

	cmd    *exec.Cmd
	in     io.WriteCloser
	dir    string
	next   int // the number of the next file expected
	fed    int // how many pictures have gone in
	errOut bytes.Buffer
	exited chan struct{}
	once   sync.Once
	wait   time.Duration // how long to wait for a picture's frame to come out
}

// scratch is where the encoded frames pass through: memory, not disk.
func scratch() (string, error) {
	for _, base := range []string{os.Getenv("XDG_RUNTIME_DIR"), "/dev/shm", os.TempDir()} {
		if base == "" {
			continue
		}
		if dir, err := os.MkdirTemp(base, "deskbridge-video-"); err == nil {
			return dir, nil
		}
	}
	return "", errors.New("nowhere to put encoded frames")
}

// Start runs an encoder for pictures w by h (both even), at about fps
// frames a second and bitrate bits a second.
func Start(kind Kind, w, h, fps, bitrate int) (*Encoder, error) {
	if !Available() {
		return nil, errors.New("ffmpeg is not installed")
	}
	if w < 16 || h < 16 || w%2 != 0 || h%2 != 0 {
		return nil, fmt.Errorf("cannot encode pictures of %d by %d", w, h)
	}
	dir, err := scratch()
	if err != nil {
		return nil, err
	}
	fps = min(max(fps, 1), 120)
	args := []string{"-hide_banner", "-loglevel", "error",
		// The input is taken as it comes, with no looking ahead, and by
		// one thread: several would hold pictures back to work on them
		// side by side.
		"-threads", "1", "-probesize", "32", "-analyzeduration", "0",
		"-f", "rawvideo", "-pix_fmt", "bgr0", "-video_size", fmt.Sprintf("%dx%d", w, h), "-framerate", strconv.Itoa(fps),
		"-i", "pipe:0", "-an", "-fps_mode", "passthrough"}
	args = append(args, kind.args(bitrate)...)
	args = append(args, "-f", "image2", "-atomic_writing", "1", "-start_number", "1", filepath.Join(dir, "%09d.bin"))
	e := &Encoder{Kind: kind, W: w, H: h, dir: dir, next: 1, exited: make(chan struct{}),
		wait: min(max(3*time.Second/time.Duration(fps), 40*time.Millisecond), 150*time.Millisecond)}
	e.cmd = exec.Command(program, args...)
	e.cmd.Stderr = &e.errOut
	if e.in, err = e.cmd.StdinPipe(); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	if err := e.cmd.Start(); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	yield(e.cmd) // other programs go first (see nice_linux.go)
	go func() { e.cmd.Wait(); close(e.exited) }()
	return e, nil
}

// problem is what ffmpeg said went wrong, in a line.
func (e *Encoder) problem() error {
	lines := strings.Split(strings.TrimSpace(e.errOut.String()), "\n")
	if last := strings.TrimSpace(lines[len(lines)-1]); last != "" {
		if len(last) > 200 {
			last = last[:200]
		}
		return errors.New("ffmpeg: " + last)
	}
	return errors.New("ffmpeg stopped")
}

// Encode gives the encoder one picture, pix, whose rows are stride pixels
// long (four bytes a pixel, blue first); the top-left W by H of it is
// encoded. It returns the frames that have come out, which is normally
// the one for this picture. (Some versions of ffmpeg give each frame out
// only as the next picture goes in; Packet.Picture says which picture a
// frame is of, and Behind how many are still inside.)
func (e *Encoder) Encode(pix []byte, stride int) ([]Packet, error) {
	if stride < e.W || len(pix) < ((e.H-1)*stride+e.W)*4 {
		return nil, errors.New("the picture is smaller than the encoder was started for")
	}
	select {
	case <-e.exited:
		return nil, e.problem()
	default:
	}
	// An encoder that has stopped taking pictures (hardware ones can
	// seize up) would hold this up for ever: it is given a few seconds,
	// then stopped, which is reported like any other failure.
	stuck := time.AfterFunc(stuckAfter, func() { e.cmd.Process.Kill() })
	defer stuck.Stop()
	var err error
	if stride == e.W {
		_, err = e.in.Write(pix[:e.W*e.H*4])
	} else {
		for y := 0; y < e.H && err == nil; y++ {
			_, err = e.in.Write(pix[y*stride*4 : (y*stride+e.W)*4])
		}
	}
	if err != nil {
		<-e.exited
		return nil, e.problem()
	}
	e.fed++
	// Its frame is the next file to appear. The very first takes longer:
	// the encoder is still starting up.
	deadline := time.Now().Add(e.wait)
	if e.next == 1 {
		deadline = time.Now().Add(4 * time.Second)
	}
	var out []Packet
	for {
		p, ok := e.take()
		if ok {
			out = append(out, p)
			if e.next > e.fed { // everything fed has come out
				return out, nil
			}
			continue
		}
		if len(out) > 0 || time.Now().After(deadline) {
			return out, nil
		}
		select {
		case <-e.exited:
			return nil, e.problem()
		case <-time.After(time.Millisecond):
		}
	}
}

// Behind is how many pictures have gone in whose frames have not come out.
func (e *Encoder) Behind() int { return e.fed - (e.next - 1) }

// take reads the next encoded frame, if its file is there.
func (e *Encoder) take() (Packet, bool) {
	name := filepath.Join(e.dir, fmt.Sprintf("%09d.bin", e.next))
	data, err := os.ReadFile(name)
	if err != nil {
		return Packet{}, false
	}
	os.Remove(name)
	e.next++
	return Packet{Data: data, Key: keyFrame(e.Kind.Codec, data), Picture: e.next - 2}, true
}

// Close stops the encoder.
func (e *Encoder) Close() {
	e.once.Do(func() {
		e.in.Close()
		go func() {
			select {
			case <-e.exited:
			case <-time.After(time.Second):
				e.cmd.Process.Kill()
				<-e.exited
			}
			os.RemoveAll(e.dir)
		}()
	})
}

// keyFrame reports whether an encoded frame is one decoding can start at,
// by looking at the kinds of the pieces ("NAL units") it is made of.
func keyFrame(codec byte, data []byte) bool {
	for i := 0; i+3 < len(data); i++ {
		if data[i] != 0 || data[i+1] != 0 || data[i+2] != 1 {
			continue
		}
		b := data[i+3]
		if codec == HEVC {
			if t := b >> 1 & 0x3F; t >= 16 && t <= 21 {
				return true
			}
		} else if b&0x1F == 5 {
			return true
		}
		i += 3
	}
	return false
}

// ---------- finding out what works ----------

var (
	probeOnce sync.Once
	working   []Kind
	probeNote string
)

// Working lists the kinds of encoding that work on this machine, found by
// trying each on a few small pictures; and a note for the log about any
// that did not. The trying is done once and takes a second or two.
func Working() ([]Kind, string) {
	probeOnce.Do(func() {
		if !Available() {
			probeNote = "ffmpeg is not installed"
			return
		}
		var notes []string
		for _, k := range Kinds() {
			if k.Hardware {
				if _, err := os.Stat(renderNode); err != nil {
					notes = append(notes, CodecName(k.Codec)+" on "+k.Name+": no graphics device")
					continue
				}
			}
			same := false // an earlier way of doing the very same thing works already
			for _, w := range working {
				same = same || w.Codec == k.Codec && w.Name == k.Name
			}
			if same {
				continue
			}
			if err := try(k); err != nil {
				// (Asked how: the same hardware may be asked several ways.)
				asked := k.args(1_000_000)
				notes = append(notes, CodecName(k.Codec)+" on "+k.Name+" ["+strings.Join(asked[:min(len(asked), 8)], " ")+"]: "+err.Error())
				continue
			}
			working = append(working, k)
		}
		probeNote = strings.Join(notes, "; ")
	})
	return working, probeNote
}

// stuckAfter is how long an encoder may go without taking a picture it is
// handed before it is given up on.
const stuckAfter = 4 * time.Second

// try tries a way of encoding, giving up on one that does not finish in
// good time: a hardware encoder that is there but does not work may
// neither fail nor answer.
func try(k Kind) error {
	const w, h = 640, 368
	e, err := Start(k, w, h, 30, 2_000_000)
	if err != nil {
		return err
	}
	defer e.Close()
	done := make(chan error, 1)
	go func() { done <- trial(e, w, h) }()
	select {
	case err := <-done:
		return err
	case <-time.After(6 * time.Second):
		e.cmd.Process.Kill() // (which also lets the trial, wherever it is waiting, finish)
		return errors.New("it did not answer within six seconds")
	}
}

func trial(e *Encoder, w, h int) error {
	pix := make([]byte, w*h*4)
	got := 0
	for i := 0; i < 4; i++ {
		for j := range pix { // something that changes from picture to picture
			pix[j] = byte(j/4 + i*40)
		}
		pkts, err := e.Encode(pix, w)
		if err != nil {
			return err
		}
		for _, p := range pkts {
			if p.Picture == 0 && !p.Key {
				return errors.New("the first frame out is not a key frame")
			}
		}
		got += len(pkts)
	}
	// One held back until the next picture goes in can be lived with;
	// more than that is too far behind the screen to be of use.
	if got < 3 {
		return fmt.Errorf("only %d frames came out for 4 pictures: it holds frames back", got)
	}
	return nil
}

// SoftwareThreads is how many threads the software encoder (libx264) is
// given. Four suits a PC; a small computer that is also running the game
// being watched does better leaving some of its processor for the game.
var SoftwareThreads = 4
