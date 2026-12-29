package proto

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Who is connected.
//
// A server tells each of its clients which clients are connected to it,
// by name, whenever that changes (MsgClients), so that a client can show
// how many there are and who. The names are the clients' own: each tells
// the server what its PC is called when it connects (MsgIAm). A client
// that does not say (an older one) is known by the address it came from.
//
// One client may for a moment hold two connections to a server: while a
// better connection takes over from a first one, or when it comes back
// after a break before the server has noticed the old one go. So that it
// is not counted twice, each client also gives a number it makes up when
// it starts, and connections that give the same number are one client.

const (
	// MsgIAm, client to server: eight bytes the client made up when it
	// started, then the name of its PC.
	MsgIAm = 72
	// MsgClients, server to client: a count (u8), then for each client
	// connected a byte of flags (ClientYou, ClientInControl), the length
	// of its name (u8) and its name.
	MsgClients = 73

	// Feat2Clients, in the second byte of MsgFeatures: the server takes
	// MsgIAm and sends MsgClients.
	Feat2Clients = 1

	// Feat2GameSize, in the second byte of MsgFeatures: the server shows
	// games at half size unless a client asks otherwise, and takes
	// MsgGameSize. (A Batocera server: see cmd/deskbridge-steamos's
	// batocera.go.)
	Feat2GameSize = 2
	// MsgGameSize, client to server: one byte, 1 to have games shown at
	// full size for as long as this client is connected, 0 to leave the
	// server to show them at half size.
	MsgGameSize = 75

	ClientYou       = 1 // this entry is the client being told
	ClientInControl = 2 // this client has the keyboard and mouse (on servers where one at a time does)

	MaxClientName = 48 // characters
	maxClientList = 32
)

// Client is one connected client, as a server describes it.
type Client struct {
	Name      string
	You       bool
	InControl bool
}

// CleanName makes a name sent by the other end fit to show: nothing but
// printable characters, no longer than MaxClientName, no spaces at the
// ends. What is not text at all comes out empty.
func CleanName(b []byte) string {
	if !utf8.Valid(b) {
		return ""
	}
	var out strings.Builder
	n := 0
	for _, r := range string(b) {
		if !unicode.IsPrint(r) || r == utf8.RuneError {
			continue
		}
		if n++; n > MaxClientName {
			break
		}
		out.WriteRune(r)
	}
	return strings.TrimSpace(out.String())
}

// EncodeClients makes the payload of MsgClients.
func EncodeClients(list []Client) []byte {
	if len(list) > maxClientList {
		list = list[:maxClientList]
	}
	b := []byte{byte(len(list))}
	for _, c := range list {
		flags := byte(0)
		if c.You {
			flags |= ClientYou
		}
		if c.InControl {
			flags |= ClientInControl
		}
		name := c.Name
		for len(name) > 200 {
			_, size := utf8.DecodeLastRuneInString(name)
			name = name[:len(name)-size]
		}
		b = append(b, flags, byte(len(name)))
		b = append(b, name...)
	}
	return b
}

// DecodeClients reads the payload of MsgClients. Names are cleaned.
func DecodeClients(p []byte) ([]Client, bool) {
	if len(p) < 1 || int(p[0]) > maxClientList {
		return nil, false
	}
	n := int(p[0])
	p = p[1:]
	list := make([]Client, 0, n)
	for i := 0; i < n; i++ {
		if len(p) < 2 || len(p) < 2+int(p[1]) {
			return nil, false
		}
		name := CleanName(p[2 : 2+int(p[1])])
		if name == "" {
			name = "(no name)"
		}
		list = append(list, Client{Name: name, You: p[0]&ClientYou != 0, InControl: p[0]&ClientInControl != 0})
		p = p[2+int(p[1]):]
	}
	return list, len(p) == 0
}

// Party is one connection, as a server knows it, for working out the
// list of clients: the number its client made up (zero if it gave none),
// the name it gave, where it came from, and whether it is in control.
type Party struct {
	Instance  [8]byte
	Name      string
	Address   string
	InControl bool
}

// ClientsFor works out what to tell the connection at index me: the
// clients connected, each counted once however many connections it has,
// in the order they first appear, with the one being told marked.
func ClientsFor(all []Party, me int) []Client {
	var zero [8]byte
	var list []Client
	seen := map[[8]byte]int{}
	for i, p := range all {
		name := p.Name
		if name == "" {
			name = p.Address
		}
		if name == "" {
			name = "(no name)"
		}
		at := -1
		if p.Instance != zero {
			if j, ok := seen[p.Instance]; ok {
				at = j
			}
		}
		if at < 0 {
			at = len(list)
			list = append(list, Client{Name: name})
			if p.Instance != zero {
				seen[p.Instance] = at
			}
		} else if p.Name != "" {
			list[at].Name = name // (a connection that has said its name speaks for the one that has not yet)
		}
		list[at].You = list[at].You || i == me
		list[at].InControl = list[at].InControl || p.InControl
	}
	return list
}
