//go:build unix

package app

import (
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	tcpv1 "github.com/werbot/werbot/gen/werbot/connector/tcp/v1"
	connectorv1 "github.com/werbot/werbot/gen/werbot/connector/v1"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/sftpproxy/sftptest"
)

// kindOfAccess is one way to reach a target over SSH: open starts it on a connection to
// its resource, again proves that one more can start, and got is what the target received.
type kindOfAccess struct {
	sshClient
	open  func(t *testing.T, c *gossh.Client) openChannel
	again func(c *gossh.Client) error
	got   func() string

	conn     *pausedConn
	chans    []openChannel
	before   int         // connections of the sessions before the end
	received string      // by the target until the end
	asked    time.Time   // for one more after the end
	answers  chan answer // to it
}

const targetScript = `read a; echo "$a" >> FILE; read b; cat /dev/zero & cat >> FILE`

// sftpInput writes lines to a file of the target; the line "go" asks for more data than
// a channel takes unread.
type sftpInput struct {
	w         io.Writer
	file, big string
	off       uint64
}

func (s *sftpInput) Write(line []byte) (int, error) {
	if string(line) == "go\n" {
		for i := range uint64(60) { // at most 64 may wait for an answer
			p := sftpPacket(5, s.big, i<<16)
			p = binary.BigEndian.AppendUint32(p, 64<<10)
			if err := s.send(p); err != nil {
				return 0, err
			}
		}
		return len(line), nil
	}
	p := binary.BigEndian.AppendUint32(sftpPacket(6, s.file, s.off), uint32(len(line))) //nolint:gosec // a short line
	s.off += uint64(len(line))
	return len(line), s.send(append(p, line...))
}

func (s *sftpInput) send(p []byte) error {
	_, err := s.w.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(p))), p...)) //nolint:gosec // a short packet
	return err
}

// sftpPacket begins a READ or WRITE of handle at off.
func sftpPacket(typ byte, handle string, off uint64) []byte {
	p := binary.BigEndian.AppendUint32([]byte{typ}, 7)
	p = binary.BigEndian.AppendUint32(p, uint32(len(handle))) //nolint:gosec // a short name
	return binary.BigEndian.AppendUint64(append(p, handle...), off)
}

func sessionChannel(t *testing.T, c *gossh.Client) (*gossh.Session, openChannel) {
	t.Helper()
	sess, err := c.NewSession()
	require.NoError(t, err)
	in, err := sess.StdinPipe()
	require.NoError(t, err)
	out, err := sess.StdoutPipe()
	require.NoError(t, err)
	return sess, openChannel{in, out}
}

// kindsOfAccess creates a resource with an own tap for each kind, whose files are in home.
func (s *stack) kindsOfAccess(t *testing.T, home string) []*kindOfAccess {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(home, "big"), make([]byte, 4<<20), 0o600))
	file := func(name string) func() string {
		return func() string { b, _ := os.ReadFile(filepath.Join(home, name)); return string(b) } //nolint:gosec // a file of the test
	}
	run := func(c *gossh.Client) error {
		sess, err := c.NewSession()
		if err != nil {
			return err
		}
		defer sess.Close() //nolint:errcheck // a test session
		return sess.Run("true")
	}
	dial := func(addr string) func(c *gossh.Client) error {
		return func(c *gossh.Client) error {
			nc, err := c.Dial("tcp", addr)
			if err == nil {
				_ = nc.Close()
			}
			return err
		}
	}
	forward := func(addr string) func(t *testing.T, c *gossh.Client) openChannel {
		return func(t *testing.T, c *gossh.Client) openChannel {
			nc, err := c.Dial("tcp", addr)
			require.NoError(t, err)
			return openChannel{nc, nc}
		}
	}
	script := func(name string, pty bool) func(t *testing.T, c *gossh.Client) openChannel {
		return func(t *testing.T, c *gossh.Client) openChannel {
			sess, ch := sessionChannel(t, c)
			if pty {
				require.NoError(t, sess.RequestPty("xterm", 40, 120, gossh.TerminalModes{}))
			}
			require.NoError(t, sess.Start(strings.ReplaceAll(targetScript, "FILE", name)))
			return ch
		}
	}
	sftp := func(t *testing.T, c *gossh.Client) openChannel {
		sess, ch := sessionChannel(t, c)
		require.NoError(t, sess.RequestSubsystem("sftp"))
		cl, err := sftptest.NewClient(struct {
			io.Reader
			io.Writer
		}{ch.out, ch.in})
		require.NoError(t, err)
		in := &sftpInput{w: ch.in}
		in.file, err = cl.Open("in-sftp", 0x2|0x8) // write, create
		require.NoError(t, err)
		in.big, err = cl.Open("big", 0x1)
		require.NoError(t, err)
		return openChannel{in, ch.out}
	}
	farSink, farGot := newSink(t)
	portSink, portGot := newSink(t)
	port := connectortest.NewTap(t, portSink)
	_, portNumber, _ := net.SplitHostPort(port.Addr)
	target := func() *connectortest.Tap { return connectortest.NewTap(t, s.target.Addr) }
	return []*kindOfAccess{
		{sshClient: sshClient{name: "terminal", tap: target()}, open: script("in-terminal", true), again: run, got: file("in-terminal")},
		{sshClient: sshClient{name: "exec", tap: target()}, open: script("in-exec", false), again: run, got: file("in-exec")},
		{sshClient: sshClient{name: "sftp", tap: target()}, open: sftp, again: run, got: file("in-sftp")},
		{sshClient: sshClient{name: "forward", tap: target()}, open: forward(farSink), again: dial(farSink), got: farGot},
		{sshClient: sshClient{name: "port", tap: port}, open: forward("port:" + portNumber), again: dial("port:" + portNumber), got: portGot},
	}
}

// bindKind creates the resource of k, for p only.
func (s *stack) bindKind(t *testing.T, p supportPerson, k *kindOfAccess) {
	t.Helper()
	if k.name != "port" {
		s.bindSSH(t, p, k.sshClient)
		return
	}
	host, port := hostPort(t, k.tap.Addr)
	s.bindNew(t, p, k.name, "tcp", &tcpv1.Config{Host: host, Ports: []*connectorv1.PortRange{{Port: port}}}, "")
}
