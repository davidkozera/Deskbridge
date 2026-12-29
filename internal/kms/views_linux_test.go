//go:build linux

package kms

import (
	"os"
	"testing"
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
