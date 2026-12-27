package gateway

import (
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
)

var bufPool = sync.Pool{New: func() any { b := make([]byte, 32<<10); return &b }}

// CopyBuffer is io.Copy through a pooled 32 KiB buffer. EOF is a nil error.
func CopyBuffer(dst io.Writer, src io.Reader) (int64, error) {
	bp := bufPool.Get().(*[]byte)
	defer bufPool.Put(bp)
	return io.CopyBuffer(dst, src, *bp)
}

// Input writes a client's input to its target. A write that fails tells that the
// target takes no more, not that its answer is over: the connector then ends the
// input with Lost and lets the output run to its own end. One goroutine writes and
// calls Lost; Sent and Took are for any.
type Input struct {
	target io.Writer
	err    error
	sent   atomic.Int64
	failed atomic.Bool // sent is final
}

// NewInput is the input of target.
func NewInput(target io.Writer) *Input { return &Input{target: target} }

func (i *Input) Write(p []byte) (int, error) {
	n, err := i.target.Write(p)
	i.sent.Add(int64(n))
	if err != nil {
		i.err = err
		i.failed.Store(true)
	}
	return n, err
}

// Lost is the error of the write that failed, nil without one. After one it reads
// and drops what src still brings, until the session closes src.
func (i *Input) Lost(src io.Reader) error {
	if i.err != nil {
		go func() { _, _ = io.Copy(io.Discard, src) }()
	}
	return i.err
}

// Sent is how many bytes the target took.
func (i *Input) Sent() int64 { return i.sent.Load() }

// Took is false once a write has failed before the target had the first n bytes.
func (i *Input) Took(n int64) bool { return !i.failed.Load() || n <= i.sent.Load() }

// IsClosed reports an end caused by a closed connection, pipe or channel
// (an SSH channel write after the remote close is io.EOF).
func IsClosed(err error) bool {
	return errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, io.EOF)
}
