package gateway_test

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/sshtest"
)

// shedAfter is the input that a session gets before its channel is shed.
const shedAfter = 4 << 20

// counted is input without end; every 8 bytes are their number, so a gap shows.
type counted struct{ n uint64 }

func (c *counted) Read(p []byte) (int, error) {
	n := len(p) / 8
	for i := range n {
		binary.BigEndian.PutUint64(p[8*i:], c.n)
		c.n++
	}
	return 8 * n, nil
}

// requireStart checks that got is a start of counted without a gap.
func requireStart(t *testing.T, got []byte) {
	t.Helper()
	for i := 0; i+8 <= len(got); i += 8 {
		if n := binary.BigEndian.Uint64(got[i:]); n != uint64(i/8) {
			t.Fatalf("a gap: byte %d of the %d that the target got is byte %d of the input", i, len(got), 8*n)
		}
	}
}

// sink is a TCP target that keeps what it gets.
type sink struct {
	addr string
	mu   sync.Mutex
	got  []byte
	err  error         // that ended the first connection, nil: the end of its input
	done chan struct{} // closed after it
}

func newSink(t *testing.T) *sink {
	s := &sink{done: make(chan struct{})}
	s.addr = serveTCP(t, func(c net.Conn) { s.keep(c); close(s.done) })
	return s
}

func (s *sink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.got = append(s.got, p...)
	return len(p), nil
}

func (s *sink) size() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.got)
}

func (s *sink) keep(c net.Conn) { _, s.err = io.Copy(s, c) }

// bytes is what the first connection brought.
func (s *sink) bytes(t *testing.T) []byte {
	t.Helper()
	select {
	case <-s.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the target still waits for input")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.got
}

// shedCase sends counted through one kind of session until it fails.
type shedCase struct {
	typ string
	// start starts the target. send returns the error that the client sees, size is what the
	// target has so far, got what it has at the end.
	start  func(t *testing.T) (cfg []byte, send sendFunc, size sizeFunc, got gotFunc)
	goesOn bool // the session goes on: only one of its connections was shed
}

func shedCases() map[string]shedCase {
	return map[string]shedCase{
		"exec":     {typ: "ssh", start: shedExec(false)},
		"terminal": {typ: "ssh", start: shedExec(true)},
		"sftp":     {typ: "ssh", start: shedSFTP},
		"-L":       {typ: "ssh", start: shedForward},
		"-L tcp":   {typ: "tcp", start: shedTCP},
		"-R":       {typ: "ssh", start: shedRemoteForward, goesOn: true},
	}
}

// TestShedChannelKeepsInputWhole: the gateway takes a channel away while its input goes on.
// What the target got is the start of the input, without a gap, and the client sees a break.
func TestShedChannelKeepsInputWhole(t *testing.T) {
	for name, c := range shedCases() {
		for range 3 { // the discard and the session read at the same time, or not
			t.Run(name, func(t *testing.T) { inputStaysWhole(t, c) })
		}
	}
}

func inputStaysWhole(t *testing.T, c shedCase) {
	cfg, send, size, got := c.start(t)
	f := gateway.NewShedFront(t, realConnectors[c.typ], cfg)
	client := f.Client(t)
	sent := make(chan error, 1)
	go func() { sent <- send(t, client, &counted{}) }()
	// before the break: it drops what is on its way to the target, more on a busy machine
	require.Eventually(t, func() bool { return size() >= shedAfter/2 }, 10*time.Second, time.Millisecond, "positive control: the target gets input")
	f.Shed(t, shedAfter)
	var err error
	select {
	case err = <-sent:
	case <-time.After(10 * time.Second):
		t.Fatal("the client still sends")
	}
	requireStart(t, got(t))
	require.Error(t, err, "the client sees the end of a success")
	if c.goesOn {
		require.Empty(t, f.Reasons())
		assert.Regexp(t, `connection to a remote forward ended, .* session_id=[0-9a-f-]{36} origin=127\.0\.0\.1:\d+`, f.Log())
		assert.NotContains(t, f.Log(), uuid.Nil.String())
		return
	}
	requireReason(t, f, "input_overflow")
	assert.Contains(t, f.Log(), "its unread input was over the memory limit")
}

// requireReason waits for the end of the only session of f and checks its reason.
func requireReason(t *testing.T, f *gateway.ShedFront, reason string) {
	t.Helper()
	require.Eventually(t, func() bool { return len(f.Reasons()) == 1 }, 10*time.Second, time.Millisecond, "the session goes on")
	require.Equal(t, []string{reason}, f.Reasons())
}

func sshConfig(t *testing.T, addr string) []byte {
	host, port := splitAddr(t, addr)
	return config(map[string]any{"host": host, "port": port, "login": "root", "portForwarding": true, "remoteForwarding": true})
}

type (
	sendFunc = func(t *testing.T, c *gossh.Client, in io.Reader) error
	sizeFunc = func() int
	gotFunc  = func(t *testing.T) []byte
)

// shedExec writes the input into a file at the target.
func shedExec(pty bool) func(t *testing.T) ([]byte, sendFunc, sizeFunc, gotFunc) {
	return func(t *testing.T) ([]byte, sendFunc, sizeFunc, gotFunc) {
		home := t.TempDir()
		tg := sshtest.StartTarget(t, gateway.ShedSecret, nil, sshtest.Shell(home))
		send := func(_ *testing.T, c *gossh.Client, in io.Reader) error {
			s, err := c.NewSession()
			if err == nil && pty {
				err = s.RequestPty("xterm", 24, 80, gossh.TerminalModes{})
			}
			if err != nil {
				return err
			}
			s.Stdin = in
			return s.Run("cat > in")
		}
		in := filepath.Join(home, "in")
		return sshConfig(t, tg.Addr), send, sizeOf(in), func(t *testing.T) []byte { return fileOf(t, tg, in) }
	}
}

// sizeOf is the size of a file, 0 before there is one.
func sizeOf(name string) sizeFunc {
	return func() int {
		fi, err := os.Stat(name)
		if err != nil {
			return 0
		}
		return int(fi.Size())
	}
}

// fileOf reads a file once the session of tg that writes it is over.
func fileOf(t *testing.T, tg *sshtest.Target, name string) []byte {
	t.Helper()
	for end := time.After(10 * time.Second); ; {
		select {
		case e := <-tg.Events:
			if e != "closed" {
				continue
			}
		case <-end:
			t.Fatal("the command still runs")
		}
		b, err := os.ReadFile(name) //nolint:gosec // a file of the test
		require.NoError(t, err)
		return b
	}
}

// shedForward sends the input through the target to a port behind it.
func shedForward(t *testing.T) ([]byte, sendFunc, sizeFunc, gotFunc) {
	far := newSink(t)
	tg := sshtest.StartTarget(t, gateway.ShedSecret, nil)
	return sshConfig(t, tg.Addr), sendTo(far.addr), far.size, far.bytes
}

func shedTCP(t *testing.T) ([]byte, sendFunc, sizeFunc, gotFunc) {
	far := newSink(t)
	host, port := splitAddr(t, far.addr)
	got := func(t *testing.T) []byte {
		b := far.bytes(t)
		assert.ErrorIs(t, far.err, syscall.ECONNRESET, "the target cannot tell the break from an end")
		return b
	}
	return config(map[string]any{"host": host, "ports": []any{map[string]any{"port": port}}}), sendTo(far.addr), far.size, got
}

func sendTo(addr string) sendFunc {
	return func(_ *testing.T, c *gossh.Client, in io.Reader) error {
		conn, err := c.Dial("tcp", addr)
		if err != nil {
			return err
		}
		_, err = io.Copy(conn, in)
		return err
	}
}

// shedRemoteForward answers a connection to a port of the target with the input.
func shedRemoteForward(t *testing.T) ([]byte, sendFunc, sizeFunc, gotFunc) {
	tg := sshtest.StartTarget(t, gateway.ShedSecret, nil)
	far := &sink{done: make(chan struct{})}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	send := func(_ *testing.T, c *gossh.Client, in io.Reader) error {
		ln, err := c.Listen("tcp", addr)
		if err != nil {
			return err
		}
		fc, err := net.Dial("tcp", addr)
		if err != nil {
			return err
		}
		go func() { defer fc.Close(); far.keep(fc); close(far.done) }()
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		_, err = io.Copy(conn, in)
		return err
	}
	return sshConfig(t, tg.Addr), send, far.size, far.bytes
}

// TestInputEndsAsTheClientEndsIt: with no channel shed, the target gets the whole input and
// its end, and the client what the target answers after it.
func TestInputEndsAsTheClientEndsIt(t *testing.T) {
	const size = shedAfter
	whole := func(t *testing.T, got []byte) { t.Helper(); requireStart(t, got); assert.Len(t, got, size) }
	t.Run("exec", func(t *testing.T) {
		home := t.TempDir()
		tg := sshtest.StartTarget(t, gateway.ShedSecret, nil, sshtest.Shell(home))
		f := gateway.NewShedFront(t, realConnectors["ssh"], sshConfig(t, tg.Addr))
		s, err := f.Client(t).NewSession()
		require.NoError(t, err)
		s.Stdin = io.LimitReader(&counted{}, size)
		out, err := s.Output("cat > in; echo end; exit 3")
		exit, ok := errors.AsType[*gossh.ExitError](err)
		require.True(t, ok, "%v", err)
		assert.Equal(t, 3, exit.ExitStatus())
		assert.Equal(t, "end\n", string(out))
		whole(t, fileOf(t, tg, filepath.Join(home, "in")))
		requireReason(t, f, "closed")
	})
	for name, answer := range map[string]string{"-L": "", "-L tcp": "end"} { // the test target closes the first one at its end
		t.Run(name, func(t *testing.T) {
			got := &sink{done: make(chan struct{})}
			far := serveTCP(t, func(c net.Conn) { got.keep(c); _, _ = io.WriteString(c, answer); close(got.done) })
			typ, cfg := "ssh", sshConfig(t, sshtest.StartTarget(t, gateway.ShedSecret, nil).Addr)
			if name == "-L tcp" {
				host, port := splitAddr(t, far)
				typ, cfg = "tcp", config(map[string]any{"host": host, "ports": []any{map[string]any{"port": port}}})
			}
			f := gateway.NewShedFront(t, realConnectors[typ], cfg)
			conn, err := f.Client(t).Dial("tcp", far)
			require.NoError(t, err)
			_, err = io.Copy(conn, io.LimitReader(&counted{}, size))
			require.NoError(t, err)
			require.NoError(t, conn.(interface{ CloseWrite() error }).CloseWrite())
			out, err := io.ReadAll(conn)
			require.NoError(t, err)
			assert.Equal(t, answer, string(out))
			whole(t, got.bytes(t))
			requireReason(t, f, "closed")
		})
	}
}
