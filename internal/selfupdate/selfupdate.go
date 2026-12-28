//go:build linux

// Package selfupdate lets the relay bring itself up to date.
//
// The relay runs in a container, and a container cannot be updated the
// way an installed program can: its disk is thrown away whenever its host
// restarts it, and what starts again is whatever the image holds. So the
// relay does not install anything. It fetches the relay program of the
// wanted version from the project's releases, checks that it is signed
// with the key every Deskbridge update is signed with, tries it out, and
// then becomes it: the new program takes the old one's place in memory,
// in the same container, without the host knowing anything has changed.
//
// That lasts until the host next restarts the container. So the relay
// also looks, each time it starts, for the newest version of the channel
// its image was made for, and becomes that before it begins work. An
// update is therefore never lost: at worst it is done again a few seconds
// after a restart.
//
// What is fetched is never trusted for where it came from. It is used
// only if its signature is good for exactly the version it claims to be,
// if it is a version this relay may move to (newer, or the same work on
// the other test channel: see update.Allowed), and if, run by itself
// first, it starts and says it is that version. A program that fails any
// of these is dropped and the relay carries on as it is.
package selfupdate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"deskbridge/internal/update"
)

// CheckArg is the argument that makes the relay program try itself out
// and say its version (see Tried).
const CheckArg = "selfcheck"

// Updater brings one running program up to date.
type Updater struct {
	// Current is the version running now.
	Current string
	// Before is called once a new program has passed every check, just
	// before this one becomes it: the moment to say goodbye to whoever is
	// connected. After it returns there is no going back.
	Before func()
	// Log is told what happens.
	Log func(format string, args ...any)

	mu    sync.Mutex
	busy  bool
	state string
}

func (u *Updater) logf(format string, args ...any) {
	u.mu.Lock()
	u.state = fmt.Sprintf(format, args...)
	u.mu.Unlock()
	if u.Log != nil {
		u.Log("update: "+format, args...)
	}
}

// State is the last thing that happened, in words: for whoever asks how
// an update went.
func (u *Updater) State() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.state
}

// ErrBusy means an update is already under way.
var ErrBusy = errors.New("an update is already under way")

// Newest moves to the newest version published for the channel this
// program's own version belongs to, if that is not what is running. It
// returns only if there was nothing to do or it could not be done.
func (u *Updater) Newest(ctx context.Context) error {
	v, ok := update.Parse(u.Current)
	if !ok {
		return errors.New("a development build does not update itself")
	}
	return u.run(func() error {
		rel, err := update.Latest(ctx, v.Channel)
		if err != nil {
			return fmt.Errorf("the newest version could not be looked up: %w", err)
		}
		if update.Pick(v.Channel, u.Current, rel.Version) != rel.Version || rel.Version == u.Current {
			u.logf("version %s is the newest for this channel", u.Current)
			return nil
		}
		return u.become(ctx, rel)
	})
}

// To moves to a particular version. It returns only if there was nothing
// to do or it could not be done.
func (u *Updater) To(ctx context.Context, version string) error {
	if _, ok := update.Parse(u.Current); !ok {
		return errors.New("a development build does not update itself")
	}
	if _, ok := update.Parse(version); !ok {
		return errors.New("that is not a version")
	}
	return u.run(func() error {
		if version == u.Current {
			u.logf("already version %s", version)
			return nil
		}
		if !update.Allowed(u.Current, version) {
			return fmt.Errorf("version %s cannot be replaced by version %s", u.Current, version)
		}
		rel, err := update.ByVersion(ctx, version)
		if err != nil {
			return fmt.Errorf("version %s could not be found: %w", version, err)
		}
		return u.become(ctx, rel)
	})
}

func (u *Updater) run(f func() error) error {
	u.mu.Lock()
	if u.busy {
		u.mu.Unlock()
		return ErrBusy
	}
	u.busy = true
	u.mu.Unlock()
	defer func() {
		u.mu.Lock()
		u.busy = false
		u.mu.Unlock()
	}()
	err := f()
	if err != nil {
		u.logf("not updated: %v", err)
	}
	return err
}

// become fetches a release's relay, checks it, and turns this program
// into it. On success it does not return.
func (u *Updater) become(ctx context.Context, rel update.Release) error {
	if !update.Allowed(u.Current, rel.Version) {
		return fmt.Errorf("version %s cannot be replaced by version %s", u.Current, rel.Version)
	}
	u.logf("fetching version %s", rel.Version)
	program, err := update.DownloadRelay(ctx, rel) // signature checked
	if err != nil {
		return err
	}
	// Put where it can be run, and tried out by itself before anything
	// is given up for it. (Where one way of holding it will not run, the
	// next is tried.)
	var path string
	var cleanup func()
	var tried error
	for way := 0; ; way++ {
		path, cleanup, err = place(program, way)
		if err == errNoMoreWays {
			if tried == nil {
				tried = errors.New("nowhere to put the new program")
			}
			return fmt.Errorf("version %s did not pass its own check: %w", rel.Version, tried)
		}
		if err != nil {
			tried = err
			continue
		}
		if tried = tryOut(ctx, path, rel.Version); tried == nil {
			break
		}
		cleanup()
	}
	u.logf("restarting as version %s", rel.Version)
	if u.Before != nil {
		u.Before()
	}
	// This program becomes the new one, with the same arguments and
	// surroundings. If the system will not have it, carry on as we are
	// (having said goodbye to everyone, who will simply come back).
	err = syscall.Exec(path, os.Args, os.Environ())
	cleanup()
	return fmt.Errorf("the system would not start version %s: %w", rel.Version, err)
}

var errNoMoreWays = errors.New("no more ways")

// place puts a program where it can be run, and returns its path. There
// are several ways, tried in turn (way counts from nothing): in memory
// alone, which leaves nothing on disk and needs no folder this program
// may write to; then as a file in each folder that might take one.
func place(program []byte, way int) (path string, cleanup func(), err error) {
	const execFlag = 0x10 // "may be run": asked for outright where the system knows the flag
	switch way {
	case 0, 1:
		flags := execFlag
		if way == 1 {
			flags = 0 // an older system, which does not know the flag and needs none
		}
		// (Closed when this program becomes the new one, which by then
		// is running from it and needs no handle on it.)
		fd, err := unix.MemfdCreate("deskbridge-relay", flags|unix.MFD_CLOEXEC)
		if err != nil {
			return "", nil, err
		}
		f := os.NewFile(uintptr(fd), "deskbridge-relay")
		if _, err := f.Write(program); err != nil {
			f.Close()
			return "", nil, err
		}
		// By this process's number, so that a child can run it too.
		return fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), fd), func() { f.Close() }, nil
	}
	dirs := []string{os.Getenv("DESKBRIDGE_RELAY_WORK"), "/work", os.TempDir(), "/dev/shm"}
	if way-2 >= len(dirs) {
		return "", nil, errNoMoreWays
	}
	dir := dirs[way-2]
	if dir == "" {
		return "", nil, errors.New("no such folder")
	}
	file := filepath.Join(dir, fmt.Sprintf("deskbridge-relay-%d", time.Now().UnixNano()))
	if err := os.WriteFile(file, program, 0700); err != nil {
		return "", nil, err
	}
	return file, func() { os.Remove(file) }, nil
}

// tryOut runs a program with CheckArg and expects it to say, within a
// short while, that it is the wanted version.
func tryOut(ctx context.Context, path, version string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, CheckArg).Output()
	if err != nil {
		return err
	}
	if said := strings.TrimSpace(string(out)); said != "ok "+version {
		if len(said) > 80 {
			said = said[:80]
		}
		return fmt.Errorf("it said %q", said)
	}
	return nil
}
