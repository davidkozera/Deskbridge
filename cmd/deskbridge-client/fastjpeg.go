//go:build windows

package main

import (
	"os"
	"path/filepath"
	"time"

	"deskbridge/internal/proto"
	"deskbridge/internal/recorder"
	"deskbridge/internal/wic"
)

// tryFastJPEG has Windows' own JPEG codec tried out in a separate copy of
// this program, and puts it to use for drawing the photograph-like parts
// of the screen only if that copy found it right and quicker than the
// codec built in. Until then, and otherwise, the built-in codec does the
// work. A file named nowic.txt beside the program keeps it off.
func tryFastJPEG() {
	if exe, err := os.Executable(); err == nil {
		if _, err := os.Stat(filepath.Join(filepath.Dir(exe), "nowic.txt")); err == nil {
			recorder.Note("Windows' JPEG codec is not used: nowic.txt is present")
			return
		}
	}
	found := wic.Probe()
	recorder.Note("%s", found.Note)
	if found.Encode || found.Decode {
		f := &proto.FastJPEG{}
		if found.Encode {
			f.Encode = wic.Encode
		}
		if found.Decode {
			f.Decode = wic.Decode
		}
		proto.SetFastJPEG(f)
		go watchFastJPEG()
	}
}

// watchFastJPEG puts on record any time the codec fails and the built-in
// one has to do an area instead, and its being given up.
func watchFastJPEG() {
	seen := int64(0)
	for {
		time.Sleep(10 * time.Second)
		if n := proto.FastJPEGFailures.Load(); n != seen {
			enc, dec := proto.FastJPEGInUse()
			recorder.Note("Windows' JPEG codec has failed %d times (the built-in codec did those areas); still used for encoding: %v, decoding: %v", n, enc, dec)
			seen = n
		}
	}
}
