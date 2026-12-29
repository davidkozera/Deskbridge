//go:build linux

package kms

import (
	"os"
	"testing"
	"time"
)

// Only the kernel's own files for pictures' memory have a number that
// tells one piece of memory from another; anything else is not kept in
// view between reads.
func TestMemoryNumber(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "x")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, ok := memoryNumber(int(f.Fd())); ok {
		t.Fatal("an ordinary file was taken for a picture's memory")
	}
}

// Waiting for drawing to finish: at once for a file that is ready, and
// never longer than a fiftieth of a second for one that is not.
func TestDrawn(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "x")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	began := time.Now()
	drawn(int(f.Fd()))
	if took := time.Since(began); took > 10*time.Millisecond {
		t.Fatalf("a file that is ready was waited on for %v", took)
	}
	r, w, err := os.Pipe() // nothing to read: not ready
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	began = time.Now()
	drawn(int(r.Fd()))
	if took := time.Since(began); took < 15*time.Millisecond || took > 200*time.Millisecond {
		t.Fatalf("a file that is not ready was waited on for %v, not a fiftieth of a second", took)
	}
}
