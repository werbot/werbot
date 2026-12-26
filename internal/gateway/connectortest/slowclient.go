package connectortest

import (
	"bytes"
	"math/rand/v2"
	"net"
	"sync"
	"time"
)

// SlowClient is a client that is there: it takes 256 KiB of output a second and
// sends a byte every second. It is for tests in fake time.
type SlowClient struct {
	Got    bytes.Buffer // all output so far
	closed chan struct{}
	once   sync.Once
}

// NewSlowClient returns a client that has got nothing yet.
func NewSlowClient() *SlowClient { return &SlowClient{closed: make(chan struct{})} }

func (c *SlowClient) Read(p []byte) (int, error) {
	if err := c.wait(time.Second); err != nil {
		return 0, err
	}
	p[0] = 'x'
	return 1, nil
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
