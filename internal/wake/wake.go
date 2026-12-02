// Package wake wakes a sleeping PC over the local network.
//
// A PC that is asleep keeps its network adapter listening for one thing: a
// "magic packet", which is six bytes of 0xFF followed by the adapter's own
// hardware address sixteen times over. Any PC on the same network can send
// one; it cannot cross the internet, because it is broadcast to the
// network rather than sent to an address. So a server says which hardware
// addresses it has while it is awake, the client keeps them with the saved
// connection, and later either the client sends the packet itself or asks
// another server, one on the sleeping PC's network, to send it.
//
// Whether the PC then wakes is up to its hardware and settings: waking
// must be enabled for the adapter, and many Wi-Fi adapters and laptops do
// not support it at all.
package wake

import (
	"errors"
	"net"
	"strings"
)

// MaxAddresses bounds how many hardware addresses a PC reports or a
// request to wake holds.
const MaxAddresses = 8

// Packet is the magic packet for a hardware address.
func Packet(mac net.HardwareAddr) []byte {
	p := make([]byte, 0, 6+16*6)
	for i := 0; i < 6; i++ {
		p = append(p, 0xFF)
	}
	for i := 0; i < 16; i++ {
		p = append(p, mac...)
	}
	return p
}

// Encode packs hardware addresses for sending: six bytes each.
func Encode(macs []net.HardwareAddr) []byte {
	var b []byte
	for _, m := range macs {
		if usable(m) && len(b) < 6*MaxAddresses {
			b = append(b, m...)
		}
	}
	return b
}

// Decode unpacks what Encode made. Anything that is not a list of usable
// addresses gives nil.
func Decode(b []byte) []net.HardwareAddr {
	if len(b)%6 != 0 || len(b) > 6*MaxAddresses {
		return nil
	}
	var macs []net.HardwareAddr
	for ; len(b) >= 6; b = b[6:] {
		m := net.HardwareAddr(append([]byte(nil), b[:6]...))
		if !usable(m) {
			return nil
		}
		macs = append(macs, m)
	}
	return macs
}

// usable reports whether an address could be a real adapter's: six bytes,
// not all zeros, not the broadcast address, not a group address.
func usable(m net.HardwareAddr) bool {
	if len(m) != 6 || m[0]&1 != 0 {
		return false
	}
	zero := true
	for _, b := range m {
		zero = zero && b == 0
	}
	return !zero
}

// Format writes addresses as text, for a settings file: "aa-bb-cc-dd-ee-ff"
// each, with commas between.
func Format(macs []net.HardwareAddr) string {
	var parts []string
	for _, m := range macs {
		if usable(m) {
			parts = append(parts, strings.ReplaceAll(m.String(), ":", "-"))
		}
	}
	return strings.Join(parts, ",")
}

// Parse reads what Format wrote, leaving out anything unusable.
func Parse(s string) []net.HardwareAddr {
	var macs []net.HardwareAddr
	for _, part := range strings.Split(s, ",") {
		m, err := net.ParseMAC(strings.TrimSpace(part))
		if err == nil && usable(m) && len(macs) < MaxAddresses {
			macs = append(macs, m)
		}
	}
	return macs
}

// virtual are the marks of adapters that are not hardware: a sleeping PC
// is not listening on those.
var virtual = []string{"vethernet", "virtual", "vmware", "hyper-v", "loopback", "bluetooth", "tailscale",
	"wireguard", "zerotier", "docker", "veth", "virbr", "br-", "tun", "tap", "vpn", "npcap", "wsl"}

// LocalAddresses is the hardware addresses of this PC's network adapters
// that are in use: up, with an address on a network, and not virtual.
func LocalAddresses() []net.HardwareAddr {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var macs []net.HardwareAddr
next:
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 || !usable(ifc.HardwareAddr) {
			continue
		}
		name := strings.ToLower(ifc.Name)
		for _, mark := range virtual {
			if strings.Contains(name, mark) {
				continue next
			}
		}
		if len(broadcasts(ifc)) == 0 {
			continue // not on a network
		}
		for _, have := range macs {
			if have.String() == ifc.HardwareAddr.String() {
				continue next
			}
		}
		if len(macs) < MaxAddresses {
			macs = append(macs, ifc.HardwareAddr)
		}
	}
	return macs
}

// span is one network an adapter is on: this PC's address there and the
// address that reaches everything on it.
type span struct{ local, broadcast net.IP }

// broadcasts lists the IPv4 networks an adapter is on.
func broadcasts(ifc net.Interface) []span {
	addrs, err := ifc.Addrs()
	if err != nil {
		return nil
	}
	var out []span
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip := n.IP.To4()
		if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || len(n.Mask) != 4 && len(n.Mask) != 16 {
			continue
		}
		mask := n.Mask
		if len(mask) == 16 {
			mask = mask[12:]
		}
		out = append(out, span{ip, Broadcast(ip, mask)})
	}
	return out
}

// Broadcast is the address that reaches every PC on a network, given one
// address on it and the network's mask.
func Broadcast(ip net.IP, mask net.IPMask) net.IP {
	ip = ip.To4()
	b := make(net.IP, 4)
	for i := range b {
		b[i] = ip[i] | ^mask[i]
	}
	return b
}

// Send broadcasts the magic packet for each address on every network this
// PC is on. It returns how many networks it went out on, and an error if
// that was none.
func Send(macs []net.HardwareAddr) (networks int, err error) {
	if len(macs) == 0 {
		return 0, errors.New("no hardware address is known for that PC")
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return 0, err
	}
	var last error
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		for _, s := range broadcasts(ifc) {
			// From this adapter's own address, so that the packet goes
			// out on this network and not whichever is the default.
			conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: s.local})
			if err != nil {
				last = err
				continue
			}
			sent := false
			for _, m := range macs {
				if !usable(m) {
					continue
				}
				packet := Packet(m)
				// The network's own broadcast address and the general
				// one; ports 9 and 7 are the two that are customary. A
				// sleeping adapter looks only at the packet's contents.
				for _, to := range []net.IP{s.broadcast, net.IPv4bcast} {
					for _, port := range []int{9, 7} {
						if _, err := conn.WriteToUDP(packet, &net.UDPAddr{IP: to, Port: port}); err != nil {
							last = err
						} else {
							sent = true
						}
					}
				}
			}
			conn.Close()
			if sent {
				networks++
			}
		}
	}
	if networks == 0 {
		if last == nil {
			last = errors.New("this PC is not on a network")
		}
		return 0, last
	}
	return networks, nil
}
