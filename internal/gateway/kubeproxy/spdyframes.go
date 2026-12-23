package kubeproxy

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"slices"
	"sync/atomic"
)

// Bounds of a SPDY frame. The package queues 50 frames a stream while nobody reads.
const (
	maxSPDYControl     = 128       // of a control frame, whose headers may take 20000 times as much when they are unpacked; client-go sends 50 at most
	maxSPDYClientData  = 128 << 10 // kubectl sends 32 KiB
	maxSPDYClusterData = 1 << 20
)

// clusterSends is how much a cluster may send on each stream of a command: only the
// outputs have no end.
var clusterSends = [channels]int64{chanStdout: math.MaxInt64, chanStderr: math.MaxInt64, chanError: maxStatus}

// Types of SPDY/3.1 control frames.
const (
	spdySynStream = 1
	spdySynReply  = 2
	spdyRstStream = 3
	spdyPing      = 6
	spdyGoAway    = 7
)

var errSPDYFrame = errors.New("kubernetes: a frame the gateway does not take")

// spdyFrames follows the frames a client or a cluster sends, before the package
// unpacks and queues them.
type spdyFrames struct {
	client bool
	want   int           // streams to open
	ids    []uint32      // of those that opened
	opened chan struct{} // closed when all did

	left  map[uint32]int64 // what a cluster may still send on its streams
	asked atomic.Uint32    // the ping of the gateway that waits for its answer; 0: none

	hdr  [12]byte // 8 of a frame, and the 4 of a control frame that name its stream
	have int      // bytes of hdr read
	skip uint32   // payload bytes of the current frame still to pass
}

func newSPDYFrames(client bool, want int) *spdyFrames {
	return &spdyFrames{client: client, want: want, opened: make(chan struct{})}
}

// pass advances over p, the next bytes, and returns how many are good. The rest
// begins with a frame that ends the connection: one the gateway does not take, or
// the goodbye of the other side.
func (f *spdyFrames) pass(p []byte) (int, error) {
	n := 0
	for n < len(p) {
		if f.skip > 0 {
			k := min(uint64(len(p)-n), uint64(f.skip))
			f.skip, n = f.skip-uint32(k), n+int(k) //nolint:gosec // k is at most either
			continue
		}
		k := copy(f.hdr[f.have:f.header()], p[n:])
		if f.have += k; f.have == f.header() {
			if err := f.start(); err != nil {
				return n, err
			}
		}
		n += k
	}
	return n, nil
}

// header is how much of hdr the current frame fills, as far as it is known.
func (f *spdyFrames) header() int {
	if f.have >= 8 && f.control() {
		return 12
	}
	return 8
}

func (f *spdyFrames) control() bool { return f.hdr[0]&0x80 != 0 }

// start checks the frame whose header is complete.
func (f *spdyFrames) start() error {
	f.have, f.skip = 0, binary.BigEndian.Uint32(f.hdr[4:])&0xffffff
	if !f.control() {
		return f.data(binary.BigEndian.Uint32(f.hdr[:]))
	}
	kind := binary.BigEndian.Uint16(f.hdr[2:])
	if !fits(kind, f.skip) {
		return errSPDYFrame
	}
	f.skip -= 4
	return f.command(kind, binary.BigEndian.Uint32(f.hdr[8:]))
}

// fits tells whether a control frame may have n bytes.
//
// The bounds hold only while the package ends each frame where this check does.
// Version 0.5.1 takes the length of a data frame as it is, whatever the flags are.
// Of a PING it reads 4 bytes and of a RST_STREAM 8, whatever the length is, so only
// these lengths pass. Of a SYN_STREAM it reads 10 and of a SYN_REPLY 4, and unpacks
// the headers from the rest: from no byte more, and one it leaves is an error. With
// less than the 10 or 4 the rest would be 4 GiB. No other type passes, and after an
// error the package reads no further.
func fits(kind uint16, n uint32) bool {
	switch kind {
	case spdyPing:
		return n == 4
	case spdyRstStream:
		return n == 8
	case spdySynStream:
		return n >= 10 && n <= maxSPDYControl
	}
	return n >= 4 && n <= maxSPDYControl
}

// data checks a data frame of the stream id. A client has no reason to send any
// before its streams are open, when no command holds a slot for what waits.
func (f *spdyFrames) data(id uint32) error {
	n := int64(f.skip)
	switch {
	case n == 0:
		return nil
	case f.client && n <= maxSPDYClientData && len(f.ids) == f.want:
		return nil
	case !f.client && n <= maxSPDYClusterData && n <= f.left[id]:
		f.left[id] -= n
		return nil
	}
	return errSPDYFrame
}

// command checks a control frame for the stream id. A cluster may end a stream by
// a reset, but only an open one: the package hangs on another. A client that resets
// one gives up its command, which the package would tell as the end of its input.
// A ping of the other side passes, and of the answers to a ping of the gateway, which
// has an odd number, the first: at the next the package panics. The gateway sends a
// client no pings.
func (f *spdyFrames) command(kind uint16, id uint32) error {
	opens := uint16(spdySynReply)
	if f.client {
		opens = spdySynStream
	}
	switch {
	case kind == opens:
		return f.open(id)
	case kind == spdyPing && (f.client || id%2 == 0 || f.asked.CompareAndSwap(id, 0)),
		kind == spdyRstStream && !f.client && slices.Contains(f.ids, id):
		return nil
	case kind == spdyRstStream, kind == spdyGoAway:
		return io.EOF
	}
	return errSPDYFrame
}

func (f *spdyFrames) open(id uint32) error {
	if len(f.ids) == f.want || slices.Contains(f.ids, id) {
		return errSPDYFrame
	}
	if f.ids = append(f.ids, id); len(f.ids) == f.want {
		close(f.opened)
	}
	return nil
}
