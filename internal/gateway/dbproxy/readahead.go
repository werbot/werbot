package dbproxy

import (
	"io"
	"net"
	"sync"
)

// Read-ahead buffers of one session's database reply path: at most
// ReadAheadBuffers × ReadAheadSize bytes per session, allocated on first
// use.
const (
	ReadAheadBuffers = 4
	ReadAheadSize    = 64 << 10
)

// ReadAhead reads src on its own goroutine into a fixed set of buffers and
// hands them over in order, so a read of the database overlaps the
// gateway's write of what came before to the client. Its reads return what
// src returned, then src's error. One goroutine reads a ReadAhead; Close may
// be called from any.
//
// The goroutine ends once src returns an error or Close is called while it
// waits for a buffer: the owner closes src and calls Close (a closed
// connection ends a read in progress).
type ReadAhead struct {
	full chan chunk  // read from src, in order
	free chan []byte // buffers the reader is done with; nil: not allocated yet
	done chan struct{}
	once sync.Once
	cur  chunk // being read
	off  int
}

type chunk struct {
	b   []byte
	err error
}

// NewReadAhead starts reading src.
func NewReadAhead(src io.Reader) *ReadAhead {
	r := &ReadAhead{full: make(chan chunk, ReadAheadBuffers), free: make(chan []byte, ReadAheadBuffers), done: make(chan struct{})}
	for range ReadAheadBuffers {
		r.free <- nil
	}
	go r.fill(src)
	return r
}

func (r *ReadAhead) fill(src io.Reader) {
	for {
		var b []byte
		select {
		case b = <-r.free:
		case <-r.done:
			return
		}
		if b == nil {
			b = make([]byte, ReadAheadSize)
		}
		n, err := src.Read(b)
		select {
		case r.full <- chunk{b: b[:n], err: err}:
		case <-r.done:
			return
		}
		if err != nil {
			return
		}
	}
}

// Read reads what src returned in order; after Close it is net.ErrClosed
// once the bytes already read are gone.
func (r *ReadAhead) Read(p []byte) (int, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	n := copy(p, r.cur.b[r.off:])
	r.off += n
	return n, nil
}

// CopyN writes the next n bytes to w straight from the buffers, no further:
// what follows stays to be read. Bytes src ended before are io.EOF, as
// io.CopyN has it.
func (r *ReadAhead) CopyN(w io.Writer, n int64) (int64, error) {
	var sent int64
	for sent < n {
		if err := r.ready(); err != nil {
			return sent, err
		}
		p := r.cur.b[r.off:]
		p = p[:min(int64(len(p)), n-sent)]
		k, err := w.Write(p)
		r.off += k
		sent += int64(k)
		if err != nil {
			return sent, err
		}
	}
	return sent, nil
}

// ready makes the current chunk hold a byte to read, or is src's error.
func (r *ReadAhead) ready() error {
	for r.off == len(r.cur.b) {
		if r.cur.err != nil {
			return r.cur.err
		}
		if r.cur.b != nil {
			r.free <- r.cur.b[:cap(r.cur.b)] // never blocks: free holds every buffer
		}
		r.cur, r.off = r.next(), 0
	}
	return nil
}

// next is the next chunk, read data before a Close.
func (r *ReadAhead) next() chunk {
	select {
	case c := <-r.full:
		return c
	default:
	}
	select {
	case c := <-r.full:
		return c
	case <-r.done:
		return chunk{err: net.ErrClosed}
	}
}

// Close stops reading ahead; it does not close src.
func (r *ReadAhead) Close() error {
	r.once.Do(func() { close(r.done) })
	return nil
}
