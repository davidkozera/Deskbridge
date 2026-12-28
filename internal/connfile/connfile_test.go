package connfile

import (
	"reflect"
	"strings"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	in := []Connection{
		{Name: "Office laptop", Host: "192.168.1.20", Port: "47600", Password: "abcd-efgh-jkmn", Width: 1920, Height: 1080, Display: 1,
			HasSettings: true, FPS: 120, Quality: 85, Sound: true, CopyPaste: true, Video: true, FastCapture: true},
		{Name: "Quiet one", Host: "10.0.0.9", Port: "47600", Display: DisplayNotSet, HasSettings: true, FPS: 15, Quality: 50, AllowSleep: true},
		{Name: `Den, "the big one"`, Host: "den-pc", Port: "5000", Password: `p,"w` + " d", Display: DisplayAll},
		{Name: "Café", Host: "cafe.local", Port: "47600", Display: DisplayNotSet},
	}
	data := Encode(in)
	if !strings.HasPrefix(string(data), "\xEF\xBB\xBFName,Computer,Port,Password,Resolution,Display,Frames per second,Quality,Sound,Allow sleep,Copy and paste,Video for motion,Fast capture,Colour,Icon,Always use relay\r\n") {
		t.Fatalf("unexpected start: %q", data[:140])
	}
	out, skipped, err := Decode(data)
	if err != nil || skipped != 0 || !reflect.DeepEqual(in, out) {
		t.Fatalf("round trip: %v, skipped %d\n in %+v\nout %+v", err, skipped, in, out)
	}
}

func TestDecodeByHand(t *testing.T) {
	// No header, short rows, a bad port, unsafe characters, a duplicate
	// name, a row without a computer.
	data := "Laptop,10.0.0.5,,,,,60,90,YES,no,true,0,on\n" +
		",server2,99999,pw,2560 X 1440,all\n" +
		"Bad|name\x01,host3,80,,nonsense,99\n" +
		"laptop,10.0.0.6\n" +
		"No computer,,47600\n" +
		"\n"
	out, skipped, err := Decode([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	want := []Connection{
		{Name: "Laptop", Host: "10.0.0.5", Port: "47600", Display: DisplayNotSet,
			HasSettings: true, FPS: 60, Quality: 90, Sound: true, CopyPaste: true, FastCapture: true},
		{Name: "server2", Host: "server2", Port: "47600", Password: "pw", Width: 2560, Height: 1440, Display: DisplayAll},
		{Name: "Badname", Host: "host3", Port: "80", Display: DisplayNotSet},
	}
	if skipped != 2 || !reflect.DeepEqual(out, want) {
		t.Fatalf("skipped %d\n got %+v\nwant %+v", skipped, out, want)
	}
	if _, _, err := Decode([]byte("")); err == nil {
		t.Fatal("an empty file was accepted")
	}
	if _, _, err := Decode([]byte("a,\"b\nc")); err == nil {
		t.Fatal("a broken file was accepted")
	}
	var many strings.Builder
	for i := 0; i < MaxConnections+5; i++ {
		many.WriteString("n" + strings.Repeat("x", i) + ",host\n")
	}
	if out, skipped, _ := Decode([]byte(many.String())); len(out) != MaxConnections || skipped != 5 {
		t.Fatalf("limit: %d read, %d skipped", len(out), skipped)
	}
}

func TestColourAndIcon(t *testing.T) {
	in := []Connection{
		{Name: "A", Host: "a", Port: "7890", Display: DisplayNotSet, Colour: "Blue", Icon: "Laptop"},
		{Name: "B", Host: "b", Port: "7890", Display: DisplayNotSet, HasSettings: true, FPS: 30, Quality: 85, Sound: true, Icon: "Game"},
		{Name: "C", Host: "c", Port: "7890", Display: DisplayNotSet},
	}
	out, skipped, err := Decode(Encode(in))
	if err != nil || skipped != 0 || len(out) != len(in) {
		t.Fatal(err, skipped, out)
	}
	for i := range in {
		if out[i] != in[i] {
			t.Errorf("row %d: got %+v, want %+v", i, out[i], in[i])
		}
	}
	// A file from before the columns existed reads as none.
	old, _, err := Decode([]byte("Name,Computer\r\nX,x\r\n"))
	if err != nil || len(old) != 1 || old[0].Colour != "" || old[0].Icon != "" {
		t.Fatal(err, old)
	}
}

func TestRelayOnly(t *testing.T) {
	in := []Connection{
		{Name: "A", Host: "a", Port: "7890", Display: DisplayNotSet, RelayOnly: true},
		{Name: "B", Host: "b", Port: "7890", Display: DisplayNotSet, Colour: "Blue", RelayOnly: true},
		{Name: "C", Host: "c", Port: "7890", Display: DisplayNotSet, Colour: "Blue"},
	}
	out, skipped, err := Decode(Encode(in))
	if err != nil || skipped != 0 || len(out) != 3 {
		t.Fatalf("decode: %v, %d skipped, %d read", err, skipped, len(out))
	}
	if !out[0].RelayOnly || !out[1].RelayOnly || out[2].RelayOnly || out[1].Colour != "Blue" || out[0].HasSettings {
		t.Fatalf("read back as %+v", out)
	}
	// A file from before the column existed says nothing: not set.
	old, _, err := Decode([]byte("Name,Computer,Port,Password\r\nOld,old,7890,pw\r\n"))
	if err != nil || len(old) != 1 || old[0].RelayOnly {
		t.Fatalf("an old file read as %+v (%v)", old, err)
	}
}
