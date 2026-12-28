//go:build linux

package main

import (
	"os"
	"testing"
	"time"

	"deskbridge/internal/proto"
)

// The server tells its clients who is connected: each by the name it
// gave, counted once however many connections it holds, and afresh
// whenever someone comes or goes.
func TestLiveClients(t *testing.T) {
	if os.Getenv("DESKBRIDGE_TEST_ADDR") == "" {
		t.Skip("no server to test against")
	}
	// told waits for a client to be told of exactly these names.
	told := func(a *standIn, what string, want ...string) []proto.Client {
		t.Helper()
		var last []proto.Client
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			select {
			case m := <-a.in:
				if m.err != nil {
					t.Fatalf("%s: %v", what, m.err)
				}
				switch m.typ {
				case proto.MsgFrameEnd:
					a.c.Send(proto.MsgAck, true)
				case proto.MsgFeatures:
					if len(m.p) < 2 || m.p[1]&proto.Feat2Clients == 0 {
						t.Fatalf("%s: the server does not say it tells clients who is connected (%v)", what, m.p)
					}
				case proto.MsgClients:
					list, ok := proto.DecodeClients(m.p)
					if !ok {
						t.Fatalf("%s: a list that cannot be read: %v", what, m.p)
					}
					last = list
					if len(list) == len(want) {
						match := true
						for i := range want {
							match = match && list[i].Name == want[i]
						}
						if match {
							return list
						}
					}
				}
			case <-time.After(50 * time.Millisecond):
			}
		}
		t.Fatalf("%s: last told %+v, want %v", what, last, want)
		return nil
	}
	iAm := func(a *standIn, instance byte, name string) {
		a.c.Send(proto.MsgSettings, false, []byte{5, 80, 0, 0, 0, 0, 0, 0, 0, 0})
		a.c.Send(proto.MsgIAm, true, append([]byte{instance, 1, 2, 3, 4, 5, 6, 7}, name...))
	}
	a := dialStandIn(t)
	defer a.nc.Close()
	iAm(a, 1, "DAVID-PC")
	if list := told(a, "alone", "DAVID-PC"); !list[0].You {
		t.Fatalf("alone, not marked as itself: %+v", list)
	}
	b := dialStandIn(t)
	iAm(b, 2, "LAPTOP\x07\n")
	if list := told(a, "the first, when a second comes", "DAVID-PC", "LAPTOP"); !list[0].You || list[1].You {
		t.Fatalf("the first client's list: %+v", list)
	}
	if list := told(b, "the second", "DAVID-PC", "LAPTOP"); list[0].You || !list[1].You {
		t.Fatalf("the second client's list: %+v", list)
	}
	// The first client's second connection (as when a better connection
	// takes over): still two clients.
	a2 := dialStandIn(t)
	defer a2.nc.Close()
	iAm(a2, 1, "DAVID-PC")
	if list := told(a2, "a client's second connection", "DAVID-PC", "LAPTOP"); !list[0].You {
		t.Fatalf("a client's second connection: %+v", list)
	}
	// An older client, which does not say who it is: known by its address.
	old := dialStandIn(t)
	old.c.Send(proto.MsgSettings, true, []byte{5, 80, 0, 0, 0, 0, 0, 0, 0, 0})
	told(a, "with an older client as well", "DAVID-PC", "LAPTOP", "127.0.0.1")
	old.nc.Close()
	// One goes: the others are told.
	b.nc.Close()
	told(a, "after two went", "DAVID-PC")
	t.Log("each client was told who is connected, by name, as they came and went")
}
