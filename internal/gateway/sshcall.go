package gateway

import (
	"bytes"
	"io"
	"sync"

	gossh "golang.org/x/crypto/ssh"
)

// smallRead is the buffer of a Read that expects little: one waits in every idle
// session.
const smallRead = 1 << 10

var smallPool = sync.Pool{New: func() any { b := make([]byte, smallRead); return &b }}

// sshChannel makes the calls of a channel ones that its client can be given up in
// (sshClient.do). It counts those that keep a session from ending while the client
// does nothing: every Write, SendRequest and Close, and a Read once the channel is
// closed.
type sshChannel struct {
	gossh.Channel
	cl *sshClient

	mu     sync.Mutex
	reads  int64
	closed bool
	bulk   bool // the last Read got more than smallRead holds
}

// channel is ch with its calls counted for cl.
func (cl *sshClient) channel(ch gossh.Channel) *sshChannel { return &sshChannel{Channel: ch, cl: cl} }

func (c *sshChannel) Read(p []byte) (int, error) {
	pool := c.reading(1)
	defer c.reading(-1)
	bp := pool.Get().(*[]byte)
	b := (*bp)[:min(len(p), len(*bp))]
	var n int
	var err error
	if !c.cl.do(func() { n, err = c.Channel.Read(b) }, nil) {
		return 0, io.ErrClosedPipe // the call keeps the buffer
	}
	copy(p, b[:n])
	pool.Put(bp)
	c.mu.Lock()
	c.bulk = n >= smallRead
	c.mu.Unlock()
	return n, err
}

// reading counts n reads in and is the pool of the buffer for the next one.
func (c *sshChannel) reading(n int64) *sync.Pool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads += n
	if c.closed {
		c.cl.calls.Add(n)
	}
	if c.bulk {
		return &bufPool
	}
	return &smallPool
}

func (c *sshChannel) Write(p []byte) (int, error) { return c.write(c.Channel, p) }

// write writes p to w, a stream of the channel, from a buffer of its own.
func (c *sshChannel) write(w io.Writer, p []byte) (n int, err error) {
	pool := &bufPool
	if len(p) <= smallRead {
		pool = &smallPool
	}
	bp := pool.Get().(*[]byte)
	for {
		b := (*bp)[:copy(*bp, p[n:])]
		var m int
		err = c.cl.wait(func() (err error) { m, err = w.Write(b); return err })
		if err == io.ErrClosedPipe { //nolint:errorlint // wait's own: the call keeps the buffer and m
			return n, err
		}
		if n += m; err != nil || n >= len(p) {
			pool.Put(bp)
			return n, err
		}
	}
}

func (c *sshChannel) CloseWrite() error { return c.cl.wait(c.Channel.CloseWrite) }

func (c *sshChannel) SendRequest(name string, wantReply bool, payload []byte) (ok bool, err error) {
	payload = bytes.Clone(payload) // it may be sent after the caller left
	var answer bool
	err = c.cl.wait(func() (err error) { answer, err = c.Channel.SendRequest(name, wantReply, payload); return err })
	if err != nil {
		return false, err
	}
	return answer, nil
}

// Close tells the client also when it was given up already; nobody waits for it then.
func (c *sshChannel) Close() error {
	c.mu.Lock()
	first := !c.closed
	if first {
		c.closed = true
		c.cl.calls.Add(c.reads)
	}
	c.mu.Unlock()
	if first && closed(c.cl.left) {
		c.cl.conn.leave(c.cl)
		go func() { _ = c.Channel.Close(); c.cl.conn.returned(c.cl) }()
		return io.ErrClosedPipe
	}
	return c.cl.wait(c.Channel.Close)
}

// Stderr is the extended data of the channel, its writes counted too.
func (c *sshChannel) Stderr() io.ReadWriter { return sshStderr{c.Channel.Stderr(), c} }

type sshStderr struct {
	io.ReadWriter
	c *sshChannel
}

func (e sshStderr) Write(p []byte) (int, error) { return e.c.write(e.ReadWriter, p) }
