package gateway_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"sync"
	"testing"

	"github.com/werbot/werbot/internal/gateway"
)

// front is the client side of a session. Until stick it hands on what the session writes.
// Then Write, CloseWrite and Close wait until release, as on an SSH connection that the
// client does not read. Input goes on all the time.
type front struct {
	net.Conn
	user *userSide
	life context.Context // of the test

	mu      sync.Mutex
	stuck   chan struct{}
	waiting int      // calls that wait or waited
	after   [][]byte // the writes that began after markEnd
	ended   bool
}

// userSide is the client: Write is its input, Read the output of the session.
type userSide struct{ net.Conn }

func newFront(t *testing.T) *front {
	u, c := net.Pipe()
	f := &front{Conn: c, user: &userSide{u}, life: t.Context()}
	t.Cleanup(func() { _ = u.Close(); _ = c.Close(); f.unstick() })
	return f
}

func (f *front) wait() {
	f.mu.Lock()
	stuck := f.stuck
	if stuck != nil {
		f.waiting++
	}
	f.mu.Unlock()
	if stuck != nil {
		<-stuck
	}
}

func (f *front) Write(p []byte) (int, error) {
	f.mu.Lock()
	if f.ended {
		f.after = append(f.after, bytes.Clone(p))
	}
	f.mu.Unlock()
	f.wait()
	return f.Conn.Write(p)
}

func (f *front) CloseWrite() error { f.wait(); return nil }
func (f *front) Close() error      { f.wait(); return f.Conn.Close() }

func (f *front) stick() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stuck = make(chan struct{})
}

// release lets the session write again, to a client that reads all.
func (f *front) release() {
	go func() { _, _ = io.Copy(io.Discard, f.user) }()
	f.unstick()
}

func (f *front) unstick() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stuck != nil {
		close(f.stuck)
		f.stuck = nil
	}
}

func (f *front) holds() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.waiting > 0
}

func (f *front) markEnd() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ended = true
}

// output is what the session wrote after markEnd, without the text that tells a terminal
// why it closed.
func (f *front) output() (out [][]byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.after {
		if !bytes.HasPrefix(p, []byte("Session closed")) {
			out = append(out, p)
		}
	}
	return out
}

// datagrams are the client side of a datagram session on a front: one datagram is one
// write of the client or of the session.
type datagrams struct{ *front }

func (d datagrams) Recv(buf []byte) (uint32, int, error) { n, err := d.Read(buf); return 1, n, err }
func (d datagrams) Send(_ uint32, p []byte) error        { _, err := d.Write(p); return err }

// as makes f the client of a session of kind k; edit sets the rest.
func (f *front) as(s *gateway.Session, k gateway.Kind) {
	s.Kind = k
	switch k {
	case gateway.KindTerminal:
		s.Terminal = &gateway.Terminal{ReadWriter: f, Term: "xterm", Window: gateway.Window{Cols: 80, Rows: 24},
			Resize: make(chan gateway.Window), SetExitStatus: func(int) {}}
	case gateway.KindExec:
		s.Exec = &gateway.Exec{Stdin: f, Stdout: f, Stderr: io.Discard, SetExitStatus: func(int) {}}
	case gateway.KindDatagram:
		s.Datagram = datagrams{f}
	case gateway.KindHTTP:
		f.asHTTP(s)
	default:
		s.Stream = f
	}
}
