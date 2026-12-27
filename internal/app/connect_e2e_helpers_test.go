package app

import (
	"context"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connectcli"
)

// startTCPEcho echoes each connection until its end of input, then half-closes.
func startTCPEcho(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close() //nolint:errcheck // test echo
				_, _ = io.Copy(c, c)
				_ = c.(*net.TCPConn).CloseWrite()
			}()
		}
	}()
	return ln.Addr().String()
}

// startUDPEcho answers each datagram with "re:" and the datagram.
func startUDPEcho(t *testing.T) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 2048)
		for {
			n, a, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = pc.WriteTo(append([]byte("re:"), buf[:n]...), a)
		}
	}()
	return pc.LocalAddr().String()
}

// cutProxy relays TCP to a gateway; cut closes every relayed connection, as a
// killed instance behind a load balancer does; down also stops the listener. While
// silent is set the connections stay open and nothing arrives, as on a dead line.
// While suspended is set nothing passes and every connection lives, as with a
// suspended client.
type cutProxy struct {
	silent, suspended atomic.Bool
	addr              string
	ln                net.Listener
	mu                sync.Mutex
	to                string
	conns             []net.Conn
}

// lossy writes to Conn unless the line is silent.
type lossy struct {
	net.Conn
	silent *atomic.Bool
}

func (l lossy) Write(p []byte) (int, error) {
	if l.silent.Load() {
		return len(p), nil
	}
	return l.Conn.Write(p)
}

func startCutProxy(t *testing.T, to string) *cutProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &cutProxy{addr: ln.Addr().String(), ln: ln, to: to}
	t.Cleanup(p.down)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			p.mu.Lock()
			up, err := net.Dial("tcp", p.to)
			p.mu.Unlock()
			if err != nil {
				_ = c.Close()
				continue
			}
			p.mu.Lock()
			p.conns = append(p.conns, c, up)
			p.mu.Unlock()
			go func() { _, _ = io.Copy(lossy{up, &p.silent}, suspendable{c, &p.suspended}); _ = up.Close() }()
			go func() { _, _ = io.Copy(lossy{c, &p.silent}, suspendable{up, &p.suspended}); _ = c.Close() }()
		}
	}()
	return p
}

// suspendable passes nothing on while suspended is set.
type suspendable struct {
	io.Reader
	suspended *atomic.Bool
}

func (s suspendable) Read(p []byte) (int, error) {
	n, err := s.Reader.Read(p)
	for s.suspended.Load() {
		time.Sleep(10 * time.Millisecond)
	}
	return n, err
}

// down closes the listener and every relayed connection: the target is gone.
func (p *cutProxy) down() {
	_ = p.ln.Close()
	p.cut()
}

// back ends the silence: new connections go to the address to, the old ones have lost data.
func (p *cutProxy) back(to string) {
	p.mu.Lock()
	p.to = to
	p.mu.Unlock()
	p.cut()
	p.silent.Store(false)
}

func (p *cutProxy) cut() {
	p.suspended.Store(false)
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		_ = c.Close()
	}
	p.conns = nil
}

// connectRun is connectcli.Run in the background.
type connectRun struct {
	stdout, stderr syncBuffer
	cancel         context.CancelFunc
	done           chan error
}

func runConnect(t *testing.T, cfg connectcli.Config) *connectRun {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &connectRun{cancel: cancel, done: make(chan error, 1)}
	go func() { r.done <- connectcli.Run(ctx, cfg, &r.stdout, &r.stderr) }()
	t.Cleanup(func() { _ = r.stop(t) })
	return r
}

func (r *connectRun) ready(t *testing.T, resource, port, proto string) string {
	t.Helper()
	line := resource + " → 127.0.0.1:" + port + " (" + proto + ")\n"
	require.Eventually(t, func() bool { return strings.Contains(r.stdout.String(), line) },
		10*time.Second, 10*time.Millisecond, "stderr %q", r.stderr.String())
	return "127.0.0.1:" + port
}

func (r *connectRun) stop(t *testing.T) error {
	t.Helper()
	r.cancel()
	return r.wait(t)
}

func (r *connectRun) wait(t *testing.T) error {
	t.Helper()
	select {
	case err := <-r.done:
		r.done <- err
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("connect did not return within 10s")
		return nil
	}
}
