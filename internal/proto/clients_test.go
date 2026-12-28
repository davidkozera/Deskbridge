package proto

import (
	"strings"
	"testing"
)

func TestClients(t *testing.T) {
	in := []Client{{Name: "DAVID-PC", You: true, InControl: true}, {Name: "Büro-Laptop"}, {Name: "192.168.1.20"}}
	out, ok := DecodeClients(EncodeClients(in))
	if !ok || len(out) != 3 || out[0] != in[0] || out[1] != in[1] || out[2] != in[2] {
		t.Fatalf("there and back: %+v %v", out, ok)
	}
	if got, ok := DecodeClients([]byte{0}); !ok || len(got) != 0 {
		t.Fatal("an empty list")
	}
	for _, bad := range [][]byte{nil, {1}, {1, 0, 5, 'a'}, {2, 0, 1, 'a'}, {1, 0, 1, 'a', 'x'}, {200}} {
		if _, ok := DecodeClients(bad); ok {
			t.Errorf("accepted %v", bad)
		}
	}
	// Names are made fit to show.
	if got := CleanName([]byte("  PC\x00\r\n\tone\x1b[31m  ")); got != "PCone[31m" {
		t.Errorf("cleaned to %q", got)
	}
	if got := CleanName([]byte(strings.Repeat("é", 100))); len([]rune(got)) != MaxClientName {
		t.Errorf("a long name is %d characters", len([]rune(got)))
	}
	if CleanName([]byte{0xff, 0xfe, 'a'}) != "" {
		t.Error("something that is not text was kept")
	}
}

func TestClientsFor(t *testing.T) {
	a, b := [8]byte{1}, [8]byte{2}
	all := []Party{
		{Instance: a, Name: "DAVID-PC", Address: "192.168.1.10", InControl: true},
		{Name: "", Address: "192.168.1.20"},   // an older client: known by its address
		{Instance: b, Name: "LAPTOP"},         // a second PC
		{Instance: a, Address: "203.0.113.5"}, // DAVID-PC's second connection, name not yet said
		{Name: "", Address: "192.168.1.21"},   // another older client: not the same as the first
	}
	got := ClientsFor(all, 3)
	want := []Client{{Name: "DAVID-PC", You: true, InControl: true}, {Name: "192.168.1.20"}, {Name: "LAPTOP"}, {Name: "192.168.1.21"}}
	if len(got) != len(want) {
		t.Fatalf("%+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("entry %d is %+v, want %+v", i, got[i], want[i])
		}
	}
	// Told to the laptop, the laptop is the one marked.
	if got := ClientsFor(all, 2); !got[2].You || got[0].You {
		t.Errorf("%+v", got)
	}
	// A second connection that has said its name speaks for a first that has not.
	late := []Party{{Instance: a, Address: "10.0.0.1"}, {Instance: a, Name: "DAVID-PC"}}
	if got := ClientsFor(late, 0); len(got) != 1 || got[0].Name != "DAVID-PC" || !got[0].You {
		t.Errorf("%+v", got)
	}
}
