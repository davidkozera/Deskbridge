package hop

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"net"
	"time"
)

// Looking after a hop.
//
// A hop takes UDP and nothing else, so the relay it belongs to is how it
// is looked after: the relay can ask a hop which version it is, and tell
// it to update itself, with packets signed with the relay key. These are
// the only packets a hop ever answers, and only the first kind: the
// answer is shorter than the question, and goes only to someone who has
// shown the key.

const (
	controlSize = 160 // every control packet, padded: longer than any answer
	askVersion  = 1
	tellUpdate  = 2
	maxWord     = 64 // the longest version or word carried
)

// The first byte, as for a hello, is nothing a connection's packet starts
// with.
var (
	controlMagic = [8]byte{0x00, 'D', 'B', 'c', 't', 'l', '1', 0x00}
	answerMagic  = [8]byte{0x00, 'D', 'B', 'a', 'n', 's', '1', 0x00}
)

// control makes a control packet: the kind, a word (the version to move
// to, for an update), and when it was made.
func control(key []byte, kind byte, word string, now time.Time) []byte {
	b := make([]byte, controlSize)
	copy(b, controlMagic[:])
	b[8] = kind
	binary.BigEndian.PutUint64(b[9:], uint64(now.UnixMilli()))
	b[17] = byte(copy(b[18:18+maxWord], word))
	mac := hmac.New(sha256.New, key)
	mac.Write(b[:controlSize-32])
	copy(b[controlSize-32:], mac.Sum(nil))
	return b
}

func parseControl(key, b []byte) (kind byte, word string, made int64, ok bool) {
	if len(b) != controlSize || [8]byte(b[:8]) != controlMagic || int(b[17]) > maxWord {
		return
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(b[:controlSize-32])
	if !hmac.Equal(mac.Sum(nil), b[controlSize-32:]) {
		return
	}
	return b[8], string(b[18 : 18+int(b[17])]), int64(binary.BigEndian.Uint64(b[9:17])), true
}

// answer makes the answer to "which version": the version, and the time
// from the question (so that it can only be the answer to that one).
func answer(key []byte, version string, made int64) []byte {
	b := make([]byte, 0, 8+8+1+maxWord+32)
	b = append(b, answerMagic[:]...)
	b = binary.BigEndian.AppendUint64(b, uint64(made))
	if len(version) > maxWord {
		version = version[:maxWord]
	}
	b = append(b, byte(len(version)))
	b = append(b, version...)
	mac := hmac.New(sha256.New, key)
	mac.Write(b)
	return mac.Sum(b)
}

// handleControl deals with a control packet. It reports whether the
// packet was one (and was good).
func (h *Hop) handleControl(pkt []byte, from net.Addr) bool {
	kind, word, made, ok := parseControl(h.key, pkt)
	if !ok {
		return false
	}
	now := time.Now().UnixMilli()
	if age := now - made; age > fresh.Milliseconds() || age < -fresh.Milliseconds() {
		return false
	}
	switch kind {
	case askVersion:
		h.conn.WriteTo(answer(h.key, h.Version, made), from)
	case tellUpdate:
		h.mu.Lock()
		newer := made > h.lastTold
		if newer {
			h.lastTold = made
		}
		h.mu.Unlock()
		if newer && h.OnUpdate != nil { // (told several times over, for luck: acted on once)
			go h.OnUpdate(word)
		}
	default:
		return false
	}
	return true
}

// Ask asks the hop at addr which version it is.
func Ask(ctx context.Context, addr, key string) (string, error) {
	to, err := net.ResolveUDPAddr("udp4", addr)
	if err != nil {
		return "", err
	}
	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if d, ok := ctx.Deadline(); ok {
		conn.SetDeadline(d)
	} else {
		conn.SetDeadline(time.Now().Add(3 * time.Second))
	}
	buf := make([]byte, 512)
	for try := 0; try < 3; try++ {
		made := time.Now()
		if _, err := conn.WriteTo(control([]byte(key), askVersion, "", made), to); err != nil {
			return "", err
		}
		conn.SetReadDeadline(time.Now().Add(700 * time.Millisecond))
		for {
			n, from, err := conn.ReadFromUDP(buf)
			if err != nil {
				break // nothing in time: ask again
			}
			if !from.IP.Equal(to.IP) || from.Port != to.Port || n < 8+8+1+32 || [8]byte(buf[:8]) != answerMagic {
				continue
			}
			b := buf[:n]
			mac := hmac.New(sha256.New, []byte(key))
			mac.Write(b[:n-32])
			size := int(b[16])
			if !hmac.Equal(mac.Sum(nil), b[n-32:]) || int64(binary.BigEndian.Uint64(b[8:16])) != made.UnixMilli() || 17+size+32 != n {
				continue
			}
			return string(b[17 : 17+size]), nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
	}
	return "", errors.New("the hop did not answer")
}

// Tell tells the hop at addr to move to a version (or, with an empty
// version, to the newest for its channel). Nothing comes back; it is
// said a few times in case a packet is lost.
func Tell(addr, key, version string) error {
	to, err := net.ResolveUDPAddr("udp4", addr)
	if err != nil {
		return err
	}
	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return err
	}
	defer conn.Close()
	pkt := control([]byte(key), tellUpdate, version, time.Now())
	for i := 0; i < 3; i++ {
		if _, err := conn.WriteTo(pkt, to); err != nil {
			return err
		}
		time.Sleep(60 * time.Millisecond)
	}
	return nil
}
