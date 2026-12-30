package kubeproxy

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"slices"
	"sync"
	"sync/atomic"
)

// Bounds of a SPDY frame. The package queues 50 frames a stream while nobody reads.
const (
	maxSPDYControl     = 128       // of a control frame, whose headers may take 20000 times as much when they are unpacked; client-go sends 50 at most
	maxSPDYClientData  = 128 << 10 // kubectl sends 32 KiB
	maxSPDYClusterData = 1 << 20   // containerd 2.3 sends 32 KiB, whatever the command writes; CRI-O and the API servers of the clouds were not measured
)

// clusterSends is how much a cluster may send on each stream of a command: only the
// outputs have no end.
var clusterSends = [channels]int64{chanStdout: math.MaxInt64, chanStderr: math.MaxInt64, chanError: maxStatus}

// flagFin marks the last frame of a stream.
const flagFin = 1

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
	held   *share        // counts the data
	want   int           // streams to open
	ids    []uint32      // of those that opened
	opened chan struct{} // closed when all did

	mu    sync.Mutex
	ended []uint32 // of those the other side sends nothing on any more: all it sent there came

	left  map[uint32]int64 // what a cluster may still send on its streams
	asked atomic.Uint32    // the ping of the gateway that waits for its answer; 0: none

	waits atomic.Bool   // for the next frame, not for room
	kept  atomic.Uint32 // frames of data that came
	seen  uint32        // of them when quiet was asked last

	hdr  [12]byte // the head of the current frame: 8 bytes, and the 4 of a control frame that name its stream
	out  []byte   // of it, what the package still gets
	skip uint32   // bytes of a control frame behind that
	data uint32   // bytes of data still to read
	lost bool     // the data: nobody would read it
}

func newSPDYFrames(client bool, want int, held *share) *spdyFrames {
	return &spdyFrames{client: client, held: held, want: want, opened: make(chan struct{})}
}

// read is a read of the package from r. It gets a control frame as it is, and a byte for
// each piece of data, for the data itself waits in held: version 0.5.1 keeps up to 50
// frames of a stream after they were read, for it leaves them in the array of its queue.
//
// An error ends the connection: a frame the gateway does not take, or the goodbye of the
// other side.
func (f *spdyFrames) read(r io.Reader, p []byte) (int, error) {
	if len(f.out) == 0 && f.skip == 0 {
		if err := f.next(r); err != nil {
			return 0, err
		}
	}
	if len(f.out) > 0 {
		n := copy(p, f.out)
		f.out = f.out[n:]
		return n, nil
	}
	n, err := r.Read(p[:min(len(p), int(f.skip))])
	f.skip -= uint32(n) //nolint:gosec // at most skip
	return n, err
}

// next reads the head of the next frame that is not lost, or a piece of data.
func (f *spdyFrames) next(r io.Reader) error {
	for f.data == 0 {
		if err := f.head(r); err != nil {
			return err
		}
		if f.data == 0 {
			return nil
		}
		if f.lost {
			if _, err := io.CopyN(io.Discard, r, int64(f.data)); err != nil {
				return err
			}
			f.data = 0
		}
	}
	return f.piece(r)
}

// piece reads the next piece of data into held. The last one has the flags of the frame.
func (f *spdyFrames) piece(r io.Reader) error {
	n := min(f.data, maxPiece)
	if err := f.held.take(int64(n)); err != nil {
		return err
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return err
	}
	f.held.keep(binary.BigEndian.Uint32(f.hdr[:]), b)
	f.kept.Add(1)
	flags := f.hdr[4]
	if f.data -= n; f.data > 0 {
		flags = 0
	} else if flags&flagFin != 0 {
		f.end(binary.BigEndian.Uint32(f.hdr[:]))
	}
	f.out = []byte{f.hdr[0], f.hdr[1], f.hdr[2], f.hdr[3], flags, 0, 0, 1, 0} // the length is 1
	return nil
}

// quiet tells whether the other side sent no data since the last call and the gateway
// reads on, so that nothing it sent is on the way.
func (f *spdyFrames) quiet() bool {
	seen := f.seen
	f.seen = f.kept.Load()
	return f.seen == seen && f.waits.Load()
}

// head reads the head of the next frame of r and checks it.
func (f *spdyFrames) head(r io.Reader) error {
	f.waits.Store(true)
	_, err := io.ReadFull(r, f.hdr[:8])
	f.waits.Store(false)
	if err != nil {
		return err
	}
	f.out = f.hdr[:8]
	n := binary.BigEndian.Uint32(f.hdr[4:]) & 0xffffff
	if f.hdr[0]&0x80 == 0 {
		f.data = n
		return f.sends(binary.BigEndian.Uint32(f.hdr[:]), int64(n))
	}
	if _, err := io.ReadFull(r, f.hdr[8:]); err != nil {
		return err
	}
	kind := binary.BigEndian.Uint16(f.hdr[2:])
	if !fits(kind, n) {
		return errSPDYFrame
	}
	f.out, f.skip = f.hdr[:], n-4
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

// sends checks a data frame of the stream id with n bytes. A client has no reason to send
// any before its streams are open, when no command holds a slot for what waits.
//
// What the package would drop unread is lost here, for nobody would give it back. It is
// no error: kubectl sends its input on after it closed that stream, and when the gateway
// closes the connection then, the status of the command does not reach it.
func (f *spdyFrames) sends(id uint32, n int64) error {
	longest := int64(maxSPDYClusterData)
	if f.client {
		longest = maxSPDYClientData
	}
	f.lost = f.over(id) || f.client && !slices.Contains(f.ids, id)
	if n > longest || n > 0 && !f.allowed(id, n) {
		return errSPDYFrame
	}
	if n == 0 && f.hdr[4]&flagFin != 0 { // else its data comes first
		f.end(id)
	}
	return nil
}

// allowed counts n bytes the other side sends on the stream id, if it may.
func (f *spdyFrames) allowed(id uint32, n int64) bool {
	switch {
	case f.client:
		return len(f.ids) == f.want
	case f.lost:
		return true
	case n > f.left[id] || !slices.Contains(f.ids, id):
		return false
	}
	f.left[id] -= n
	return true
}

// end notes that the other side sends nothing on the stream id any more. Every id is
// there once, whatever comes: a cluster may repeat a reset without end.
func (f *spdyFrames) end(id uint32) {
	if !slices.Contains(f.ids, id) || f.over(id) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ended = append(f.ended, id)
}

// over tells whether the other side ended the stream id. To the package the end of a
// connection is the end of its streams too.
func (f *spdyFrames) over(id uint32) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.ended, id)
}

// command checks a control frame for the stream id. A cluster may end a stream by
// a reset, but only an open one: the package hangs on another. A client that resets
// one gives up its command, which the package would tell as the end of its input.
func (f *spdyFrames) command(kind uint16, id uint32) error {
	opens := uint16(spdySynReply)
	if f.client {
		opens = spdySynStream
	}
	switch {
	case kind == opens:
		return f.open(id)
	case kind == spdyPing && f.pings(id):
		return nil
	case kind == spdyRstStream && !f.client && slices.Contains(f.ids, id):
		f.end(id)
		return nil
	case kind == spdyRstStream, kind == spdyGoAway:
		return io.EOF
	}
	return errSPDYFrame
}

// pings tells whether the ping id passes: one of the other side, and of the answers to
// a ping of the gateway, which has an odd number, the first: at the next the package
// panics. The gateway sends a client no pings.
func (f *spdyFrames) pings(id uint32) bool {
	return f.client || id%2 == 0 || f.asked.CompareAndSwap(id, 0)
}

func (f *spdyFrames) open(id uint32) error {
	if len(f.ids) == f.want || slices.Contains(f.ids, id) {
		return errSPDYFrame
	}
	if f.ids = append(f.ids, id); len(f.ids) == f.want {
		close(f.opened)
	}
	if f.hdr[4]&flagFin != 0 {
		f.end(id)
	}
	return nil
}
