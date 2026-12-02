package proto

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFileServerOnSend(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.bin")
	data := make([]byte, 300000)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	entries, err := PlanList([]string{path})
	if err != nil || len(entries) != 1 {
		t.Fatal(err, entries)
	}
	if files, bytes := Totals(entries); files != 1 || bytes != int64(len(data)) {
		t.Fatal(files, bytes)
	}
	var s FileServer
	var last int64
	var name string
	s.OnSend = func(id, index uint32, rel string, end, size int64) {
		if id != 7 || index != 0 || size != int64(len(data)) || end < last {
			t.Errorf("bad progress: %d %d %d %d", id, index, end, size)
		}
		last, name = end, rel
	}
	s.Offer(7, entries)
	send := func(byte, []byte) error { return nil }
	for off := int64(0); off < int64(len(data)); off += FetchWindow {
		s.Serve(FetchReq{ID: 7, Index: 0, Offset: off, Length: FetchWindow}, send, func() bool { return false })
	}
	if last != int64(len(data)) || name != "a.bin" {
		t.Fatalf("ended at %d (%q), want %d", last, name, len(data))
	}
	s.Clear()
	last = -1
	s.Serve(FetchReq{ID: 7, Index: 0, Length: 10}, send, func() bool { return false })
	if last != -1 {
		t.Fatal("progress reported after the offer was withdrawn")
	}
}
