package connectortest

import (
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Tap is an address in front of a TCP target. It counts the connections that the gateway
// has to the target and the bytes that go back to the gateway.
type Tap struct {
	Addr string

	mu sync.Mutex
	s  TapState
}

// TapState is what a Tap counted: Accepted connections, Open ones, those Used, which are
// the ones that sent something, unlike the health probe, the bytes Down to the gateway, and
// when the last connection closed.
type TapState struct {
	Accepted, Open, Used int
	Down                 int64
	ClosedAt             time.Time
}

// NewTap serves each connection of the gateway with a new connection to target.
func NewTap(t testing.TB, target string) *Tap {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	p := &Tap{Addr: ln.Addr().String()}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			p.count(func(s *TapState) { s.Accepted++; s.Open++ })
			go p.relay(c, target)
		}
	}()
	return p
}

// State is what p counted until now.
func (p *Tap) State() TapState {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.s
}

func (p *Tap) count(f func(s *TapState)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f(&p.s)
}

func (p *Tap) relay(c net.Conn, target string) {
	defer c.Close()
	defer func() {
		p.count(func(s *TapState) { s.Open--; s.ClosedAt = time.Now() })
	}()
	up, err := net.Dial("tcp", target)
	if err != nil {
		return
	}
	defer up.Close()
	down := make(chan struct{})
	go func() {
		defer close(down)
		_, _ = io.Copy(tapWriter{c, p}, up)
		_ = c.(*net.TCPConn).CloseWrite() // the target ended first
	}()
	first := make([]byte, 1)
	if n, _ := c.Read(first); n > 0 {
		p.count(func(s *TapState) { s.Used++ }) // now, not when it closes: a probe can be open
		_, _ = up.Write(first)
	}
	_, _ = io.Copy(up, c)              // until the gateway closes its side
	_ = up.(*net.TCPConn).CloseWrite() // the target ends too
	<-down                             // not while the gateway keeps the other half
}

// Endless is a target's answer without end: io.Copy(conn, Endless{}) floods the gateway.
type Endless struct{}

func (Endless) Read(p []byte) (int, error) { return len(p), nil }

type tapWriter struct {
	io.Writer
	p *Tap
}

func (w tapWriter) Write(b []byte) (int, error) {
	n, err := w.Writer.Write(b)
	w.p.count(func(s *TapState) { s.Down += int64(n) })
	return n, err
}
