package connectortest

import (
	"bytes"
	"io"
	"math/rand/v2"
	"net"
	"sync"
	"syscall"
	"time"
)

// SlowClient is a client that is there: it takes 256 KiB of output a second and
// sends First at once, then Each every second; without Each its input ends. It
// is for tests in fake time.
type SlowClient struct {
	First, Each string
	Got         bytes.Buffer // all output so far

	closed chan struct{}
	once   sync.Once
}

// NewSlowClient returns a client that has got nothing yet and sends a byte every
// second.
func NewSlowClient() *SlowClient { return &SlowClient{Each: "x", closed: make(chan struct{})} }

// Read needs a p that takes First or Each whole.
func (c *SlowClient) Read(p []byte) (int, error) {
	if c.First != "" {
		n := copy(p, c.First)
		c.First = ""
		return n, nil
	}
	if c.Each == "" {
		return 0, io.EOF
	}
	if err := c.wait(time.Second); err != nil {
		return 0, err
	}
	return copy(p, c.Each), nil
}

func (c *SlowClient) Write(p []byte) (int, error) {
	if err := c.wait(time.Duration(len(p)) * time.Second / (256 << 10)); err != nil {
		return 0, err
	}
	return c.Got.Write(p)
}

// Close ends both directions.
func (c *SlowClient) Close() error { c.once.Do(func() { close(c.closed) }); return nil }

func (c *SlowClient) wait(d time.Duration) error {
	select {
	case <-c.closed:
		return net.ErrClosed
	case <-time.After(d):
		return nil
	}
}

// LongAnswer is 4 MiB of output that does not repeat; a SlowClient takes it in 16 s.
func LongAnswer() []byte {
	b := make([]byte, 4<<20)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(b)
	return b
}

// endedTarget is the connection to a target that has closed after its answer.
type endedTarget struct {
	net.Conn
	answer io.Reader
}

// NewEndedTarget is the connection to a target that runs serve, answers and
// closes: the answer waits to be read, further input brings a reset.
func NewEndedTarget(serve func(net.Conn), answer []byte) net.Conn {
	near, far := net.Pipe()
	go func() { serve(far); _ = far.Close() }()
	return endedTarget{near, bytes.NewReader(answer)}
}

func (c endedTarget) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if err == io.EOF { //nolint:errorlint // the pipe's own end
		return c.answer.Read(p)
	}
	return n, err
}

func (c endedTarget) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if err != nil {
		err = syscall.EPIPE
	}
	return n, err
}
