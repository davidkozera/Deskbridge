package ws

import (
	"bytes"
	"testing"
)

// Masking eight bytes at a time must give what masking one at a time
// does, from any place in the mask and for any length.
func TestXor(t *testing.T) {
	mask := [4]byte{0x12, 0xA7, 0x5C, 0xE1}
	for n := 0; n < 40; n++ {
		for pos := 0; pos < 4; pos++ {
			plain := make([]byte, n)
			for i := range plain {
				plain[i] = byte(i*37 + n)
			}
			want := make([]byte, n)
			for i := range plain {
				want[i] = plain[i] ^ mask[(pos+i)&3]
			}
			got := append([]byte(nil), plain...)
			if next := xor(got, mask, pos); !bytes.Equal(got, want) || next != (pos+n)&3 {
				t.Fatalf("%d bytes from place %d: wrong (next %d)", n, pos, next)
			}
		}
	}
}
