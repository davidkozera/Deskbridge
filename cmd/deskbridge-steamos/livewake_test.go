//go:build linux

package main

import (
	"net"
	"os"
	"testing"
	"time"

	"deskbridge/internal/proto"
	"deskbridge/internal/wake"
)

// A client that is not otherwise connected can ask the server, on a
// maintenance connection, to wake another computer on its network, and is
// told whether the wake-up went out.
func TestLiveWake(t *testing.T) {
	if os.Getenv("DESKBRIDGE_TEST_ADDR") == "" {
		t.Skip("no server to test against")
	}
	nc, err := net.Dial("tcp", os.Getenv("DESKBRIDGE_TEST_ADDR"))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	tc, err := proto.ClientHandshakeAs(nc, proto.DeriveKey(os.Getenv("DESKBRIDGE_TEST_PASSWORD")), proto.RoleMaintenance)
	if err != nil {
		t.Fatal("handshake:", err)
	}
	c := proto.NewConn(tc)
	mac, _ := net.ParseMAC("02:11:22:33:44:55")
	if err := c.Send(proto.MsgWake, true, wake.Encode([]net.HardwareAddr{mac})); err != nil {
		t.Fatal(err)
	}
	tc.SetReadDeadline(time.Now().Add(5 * time.Second))
	version := false
	for {
		typ, p, err := c.Read()
		if err != nil {
			t.Fatalf("no answer to the wake-up (version told: %v): %v", version, err)
		}
		switch typ {
		case proto.MsgNotice:
			version = version || (len(p) > 1 && p[0] == proto.NoticeVersion)
		case proto.MsgWakeSent:
			if len(p) != 1 {
				t.Fatalf("an answer of %d bytes", len(p))
			}
			t.Logf("asked on a maintenance connection, the server sent the wake-up on %d network(s) and said so", p[0])
			if p[0] == 0 {
				t.Log("(none here: this machine has no network to broadcast on)")
			}
			return
		case proto.MsgFrameEnd, proto.MsgFeatures:
			t.Fatal("a maintenance connection was treated as an ordinary one")
		}
	}
}
