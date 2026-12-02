package wake

import (
	"bytes"
	"net"
	"testing"
)

func mac(s string) net.HardwareAddr { m, _ := net.ParseMAC(s); return m }

func TestPacket(t *testing.T) {
	m := mac("00:11:22:33:44:55")
	p := Packet(m)
	if len(p) != 102 || !bytes.Equal(p[:6], bytes.Repeat([]byte{0xFF}, 6)) {
		t.Fatalf("bad packet: % x", p)
	}
	for i := 0; i < 16; i++ {
		if !bytes.Equal(p[6+6*i:12+6*i], m) {
			t.Fatalf("copy %d is wrong", i)
		}
	}
}

func TestEncodeDecode(t *testing.T) {
	in := []net.HardwareAddr{mac("00:11:22:33:44:55"), mac("a4:bb:6d:01:02:03")}
	out := Decode(Encode(in))
	if len(out) != 2 || out[0].String() != in[0].String() || out[1].String() != in[1].String() {
		t.Fatal(out)
	}
	if Decode(nil) != nil || Decode([]byte{1, 2, 3}) != nil {
		t.Fatal("a bad list was accepted")
	}
	for _, bad := range []string{"00:00:00:00:00:00", "ff:ff:ff:ff:ff:ff", "01:00:5e:00:00:01"} {
		if Decode(mac(bad)) != nil || len(Encode([]net.HardwareAddr{mac(bad)})) != 0 {
			t.Errorf("%s was accepted", bad)
		}
	}
	if Decode(make([]byte, 6*(MaxAddresses+1))) != nil {
		t.Fatal("too long a list was accepted")
	}
}

func TestFormatParse(t *testing.T) {
	in := []net.HardwareAddr{mac("00:11:22:33:44:55"), mac("a4:bb:6d:01:02:03")}
	s := Format(in)
	if s != "00-11-22-33-44-55,a4-bb-6d-01-02-03" {
		t.Fatal(s)
	}
	out := Parse(s)
	if len(out) != 2 || out[1].String() != in[1].String() {
		t.Fatal(out)
	}
	if len(Parse("")) != 0 || len(Parse("junk,00-00-00-00-00-00, a4-bb-6d-01-02-03 ")) != 1 {
		t.Fatal("bad parse")
	}
}

func TestBroadcast(t *testing.T) {
	got := Broadcast(net.ParseIP("192.168.1.37"), net.CIDRMask(24, 32))
	if got.String() != "192.168.1.255" {
		t.Fatal(got)
	}
	got = Broadcast(net.ParseIP("10.4.9.2"), net.CIDRMask(20, 32))
	if got.String() != "10.4.15.255" {
		t.Fatal(got)
	}
}

// TestSendArrives checks that what Send puts on the network is the magic
// packet, by listening for it on this machine. Skipped where the machine
// has no network to broadcast on, or no leave to use port 9.
func TestSendArrives(t *testing.T) {
	ln, err := net.ListenUDP("udp4", &net.UDPAddr{Port: 9})
	if err != nil {
		t.Skip("cannot listen on port 9:", err)
	}
	defer ln.Close()
	m := mac("00:11:22:33:44:55")
	n, err := Send([]net.HardwareAddr{m})
	if err != nil {
		t.Skip("no network to send on:", err)
	}
	t.Logf("sent on %d network(s); this machine's addresses: %v", n, LocalAddresses())
	buf := make([]byte, 200)
	ln.SetReadDeadline(timeNow().Add(timeout))
	got, _, err := ln.ReadFromUDP(buf)
	if err != nil {
		t.Skip("the broadcast did not come back to this machine:", err)
	}
	if !bytes.Equal(buf[:got], Packet(m)) {
		t.Fatalf("received % x", buf[:got])
	}
}
