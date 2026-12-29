// Package proto holds everything that is not Windows-specific: message
// framing, the password handshake, the screen codec and audio conversion.
package proto

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const DefaultPort = "47600"

// Server -> client
const (
	MsgSize         = 1 // w u32, h u32
	MsgRect         = 2 // x,y,w,h u16, enc u8, data
	MsgFrameEnd     = 3
	MsgCursor       = 4  // system cursor id u16
	MsgAudioFmt     = 5  // sample rate u32 (always 16-bit stereo)
	MsgAudio        = 6  // s16le stereo PCM
	MsgVideo        = 7  // flags u8 (1=key frame, 2=new stream, 4=placed), codec u8, w u16, h u16, n u16, if placed x u16, y u16 (where on the picture the video goes), n changed areas of the picture (x,y,w,h u16), one encoded frame
	MsgNotice       = 8  // kind u8 (NoticeVideo, NoticeCapture), then UTF-8 text for the client's pane
	MsgUpdateResult = 9  // ok u8, then text: the server's answer to an update it was sent
	MsgMonitors     = 10 // selected i8 (-1 = all), count u8, then per display: x i32, y i32, w u32, h u32, flags u8 (1 = main)
	MsgPong         = 11 // the answer to MsgPing
	MsgPointer      = 13 // x u16, y u16, visible u8: where the remote pointer is on the picture, for a client that is not the one moving it
	MsgControl      = 14 // u8 (1: this client is in control of the mouse and keyboard; 0: it is not), then the name of the PC that is
	MsgLinkInfo     = 45 // u32 kbit/s the link carries (0: no limit seen), u16 round trip in ms (see internal/pace)
	MsgRelayInfo    = 15 // "id\naddress": this server's ID at its relay and the relay's address, or "\n" if it uses none (see internal/relay)
	MsgDirectOffer  = 50 // answer to MsgDirect: what the client needs to connect straight to the server (see internal/direct), or nothing if the server could not arrange it
	MsgStamp        = 48 // u32: when the video frame that follows was captured, in milliseconds on the server's clock (see internal/playout)
	MsgWakeInfo     = 46 // six bytes for each of the server's network adapters in use: the hardware addresses to wake it by (see internal/wake); none from a server that cannot be woken
	MsgModes        = 12 // current w u16, h u16, count u8, then that many (w u16, h u16): resolutions the shown display supports
	MsgFeatures     = 51 // u8: what this server can do beyond the basics, a bit for each of the Feat values
	MsgMove         = 52 // from x, y, to x, y, w, h (u16 each): part of the picture the client has moved to another place in it
	MsgRectStore    = 53 // id u32, then as MsgRect: draw it, and keep what was sent under that number
	MsgRectUse      = 54 // id u32, x u16, y u16: draw what was kept under that number, here
	MsgCacheDrop    = 55 // id u32, any number of them: forget what was kept under those numbers
	MsgAsleep       = 56 // u8: 1 once the server has stopped sending the screen as MsgSleep asked, 0 when it starts again
	MsgRecord       = 57 // text: the server's record of how it has been doing lately, as MsgRecordGet asked (see internal/recorder)
	MsgSession      = 61 // 16 bytes: this connection's token, for the client to come back with if the connection drops (see internal/resume)
	MsgResumed      = 62 // u8: the answer to MsgResume. 1: the client's picture stands, and only what changed since follows; 0: the whole picture follows
	MsgWakeSent     = 74 // on a maintenance connection, in answer to MsgWake: one byte, how many networks the wake-up went out on (none: it could not be sent)
	MsgHop          = 70 // before the answer to MsgDirectHop: the address of the relay's UDP hop (six bytes), if the server can be reached by way of it
	MsgLanes        = 67 // the first message on a direct connection: the numbers of the lanes the server has taken up (see lanes.go), one byte each
	MsgAudioAAC     = 63 // sound as AAC: one or more frames, each with its ADTS header (see internal/aac). Stereo at the rate MsgAudioFmt gave
)

// Client -> server
const (
	MsgAck           = 16
	MsgMouseMove     = 17 // x,y u16
	MsgMouseBtn      = 18 // button u8 (0=L 1=R 2=M 3=X1 4=X2), down u8, x,y u16
	MsgWheel         = 19 // delta i16, horizontal u8
	MsgKey           = 20 // vk u16, scan u16, flags u8 (1=extended, 2=up)
	MsgSettings      = 21 // fps u8, quality u8, audio on u8, allow sleep u8, clipboard on u8, video on u8, decodable codecs u8 (bit per codec), fast capture u8, video kept on the graphics card u8, what the client understands u8 (the Can values)
	MsgVideoRestart  = 22 // the client lost its decoder: begin a new video stream
	MsgUpdateBegin   = 23 // "version\nsignature\nsize": a signed setup program follows, for the server to install
	MsgUpdateData    = 24 // bytes of the setup program
	MsgUpdateEnd     = 25
	MsgSelectMonitor = 26 // i8: which display to show, -1 for all of them
	MsgAction        = 27 // u8: one of the Action values
	MsgTakeControl   = 43 // this client wants the mouse and keyboard (clicking or typing takes them too)
	MsgRelaySet      = 44 // "address\nkey": use this relay to be reachable across the internet; empty to stop
	MsgDirect        = 49 // from a client connected through the relay: its addresses (six bytes each), to try for a direct connection
	MsgWake          = 47 // six bytes for each hardware address: broadcast a wake-up for them on the server's own network
	MsgPing          = 28 // "are you there?", sent every couple of seconds
	MsgSetResolution = 29 // w u16, h u16: change the shown display's resolution; 0,0 puts it back
	MsgSleep         = 58 // u8: 1 stops the server sending this client the screen (a tab nobody is looking at), 0 starts it again with a whole picture
	MsgRefresh       = 59 // send the whole picture again, start video afresh and forget what the client was told to keep
	MsgRecordGet     = 60 // ask for the server's record of how it has been doing
	MsgResume        = 64 // token (16 bytes), frame u32: the client still has the picture of an earlier connection, up to that frame (see internal/resume)
	MsgBye           = 65 // the client is closing this connection on purpose and will not be back for its picture
	MsgDirectHop     = 69 // as MsgDirect, from a client that can also go by way of the relay's UDP hop: a byte of flags (1: by the hop only), then its addresses
	MsgPad           = 71 // the state of a game controller at the client, sent when it changes: buttons u16 (as XInput numbers them), left and right trigger u8 each, then left stick x, y and right stick x, y as i16 (up and right positive)
	MsgKeepUp        = 66 // u8: the most frames a second the client can show just now, when that is fewer than it asked for; 0 when it can keep up again
)

// Things the client can ask the server to do that cannot be done by sending
// keys, either because Windows will not let them be typed remotely
// (Ctrl+Alt+Del, Win+L) or because they are not keys at all.
const (
	ActionCtrlAltDel  = 1
	ActionLock        = 2
	ActionTaskManager = 3
	ActionSignOut     = 4
	ActionRestart     = 5
	ActionShutDown    = 6
)

// Kinds of notice.
const (
	NoticeVideo    = 1 // which video encoder is in use
	NoticeCapture  = 2 // which screen capture method is in use
	NoticeVersion  = 3 // the server's version
	NoticeGeneral  = 4 // something to tell the person, shown as it is
	NoticeReplaced = 5 // another client connected and took this one's place
)

// What a server says it can do, in MsgFeatures.
const (
	FeatSleep   = 1   // MsgSleep
	FeatRefresh = 2   // MsgRefresh
	FeatRecord  = 4   // MsgRecordGet
	FeatResume  = 8   // MsgSession and MsgResume
	FeatLanes   = 16  // a direct connection may carry several lanes (see proto.Conn.AddLane)
	FeatHop     = 32  // MsgDirectHop: a connection by way of the relay's UDP hop
	FeatBundle  = 64  // RoleLane and RoleBundle: several connections through the relay as one (see internal/bundle)
	FeatPad     = 128 // MsgPad: a game controller held at the client works as one plugged into the server
)

// What a client says it understands, in the tenth byte of MsgSettings.
const (
	CanPlaceVideo = 1  // video that covers only part of the picture (flag 4 of MsgVideo)
	CanMove       = 2  // MsgMove
	CanCache      = 4  // MsgRectStore, MsgRectUse and MsgCacheDrop
	CanResume     = 8  // MsgResume: it keeps its picture when a connection drops
	CanAAC        = 16 // MsgAudioAAC: it can decode AAC sound
	CanLanes      = 32 // it opens lanes on a direct connection
)

// Video codecs. The values are also bit positions in the settings message.
const (
	CodecHEVC = 1 // H.265
	CodecH264 = 2
)

const maxMsg = 64 << 20

type Conn struct {
	nc   net.Conn
	r    *bufio.Reader
	mu   sync.Mutex
	w    *bufio.Writer
	sent atomic.Int64
	got  atomic.Int64

	// Other ways across for some kinds of message (see lanes.go).
	lanes   [laneCount]*lane
	inbox   chan inMsg
	reading sync.Once
	quit    chan struct{}
	quitOne sync.Once
	dead    error
}

// Received is how many bytes of messages have arrived.
func (c *Conn) Received() int64 { return c.got.Load() }

// Sent is how many bytes of messages have been handed over for sending.
func (c *Conn) Sent() int64 { return c.sent.Load() }

func NewConn(nc net.Conn) *Conn {
	return &Conn{nc: nc, r: bufio.NewReaderSize(nc, 256<<10), w: bufio.NewWriterSize(nc, 256<<10)}
}

// Send writes one message made of the given parts. Safe for concurrent use.
func (c *Conn) Send(t byte, flush bool, parts ...[]byte) error {
	n := 0
	for _, p := range parts {
		n += len(p)
	}
	var hdr [5]byte
	hdr[0] = t
	binary.LittleEndian.PutUint32(hdr[1:], uint32(n))
	if l := c.lanes[LaneOf(t)]; l != nil && l.send.Load() {
		c.sent.Add(int64(n) + 5)
		return l.write(hdr[:], parts)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent.Add(int64(n) + 5)
	c.nc.SetWriteDeadline(time.Now().Add(15 * time.Second))
	if _, err := c.w.Write(hdr[:]); err != nil {
		return err
	}
	for _, p := range parts {
		if _, err := c.w.Write(p); err != nil {
			return err
		}
	}
	if flush {
		return c.w.Flush()
	}
	return nil
}

// Read returns the next message. One goroutine at a time. The payload is
// the caller's; when nothing will look at it again it may be handed back
// with Release, to be used for a later message.
func (c *Conn) Read() (byte, []byte, error) {
	if c.inbox == nil {
		return c.readFrom(c.r)
	}
	return c.readLanes()
}

func (c *Conn) readFrom(r io.Reader) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.LittleEndian.Uint32(hdr[1:])
	if n > maxMsg {
		return 0, nil, errors.New("message too large")
	}
	buf := Buffer(int(n)) // (see pool.go: whoever uses it last may Release it)
	if _, err := io.ReadFull(r, buf); err != nil {
		Release(buf)
		return 0, nil, err
	}
	c.got.Add(int64(n) + 5)
	return hdr[0], buf, nil
}

func (c *Conn) Close() error {
	if c.quit != nil {
		c.quitOne.Do(func() { close(c.quit) })
	}
	for _, l := range c.lanes {
		if l != nil {
			l.rw.Close()
		}
	}
	return c.nc.Close()
}
