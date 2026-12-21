package proto

import (
	"math/bits"
	"sync"
)

// Buffers that are used again.
//
// Every message read used to get a new piece of memory, and every piece of
// screen encoded or decoded used several more as scratch paper, all thrown
// away moments later for Go to sweep up. At thirty frames a second that
// is a great deal of sweeping: it costs processor time and, now and then,
// a stutter. Buffers of the common sizes are now handed back when done
// with and taken again for the next use.
//
// Handing one back is optional and must be done only by its last user:
// a buffer that is never handed back is simply swept up as before, but
// one handed back while something still reads it will be overwritten
// under that reader's feet.

const (
	poolLeast = 10 // 1 KB: smaller is cheap enough to make afresh
	poolMost  = 23 // 8 MB: larger is rare
)

var pools [poolMost - poolLeast + 1]sync.Pool

// class says which pool holds buffers of at least n bytes, or -1.
func class(n int) int {
	if n <= 0 || n > 1<<poolMost {
		return -1
	}
	return max(bits.Len(uint(n-1)), poolLeast) - poolLeast
}

// Buffer returns n bytes to use, their contents whatever was left in them.
func Buffer(n int) []byte {
	c := class(n)
	if c < 0 {
		return make([]byte, n)
	}
	if b, _ := pools[c].Get().(*[]byte); b != nil {
		return (*b)[:n]
	}
	return make([]byte, n, 1<<(c+poolLeast))
}

// Release hands back a buffer that came from Buffer, or a message that
// came from Conn.Read, once nothing will look at it again. Anything else
// (a part of a buffer, a buffer from elsewhere) is ignored.
func Release(b []byte) {
	n := cap(b)
	if n < 1<<poolLeast || n > 1<<poolMost || n&(n-1) != 0 {
		return
	}
	b = b[:n]
	pools[bits.Len(uint(n-1))-poolLeast].Put(&b)
}
