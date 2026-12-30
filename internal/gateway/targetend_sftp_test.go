//go:build unix

package gateway_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/sftpproxy/sftptest"
	"github.com/werbot/werbot/internal/gateway/sshtest"
)

// TestPausedSFTPEnds: an SFTP session at its limit of requests, whose client the
// gateway does not read, ends at once with everything that ends a session. The
// target is OpenSSH sftp-server, held in the open of a FIFO that nobody writes.
func TestPausedSFTPEnds(t *testing.T) {
	sshtest.SFTPServer(t)
	type running struct {
		g     *gateway.EndGateway
		leave context.CancelFunc
		conn  net.Conn // of the gateway, at the target
	}
	ends := map[string]func(t *testing.T, r running){
		"client gone": func(_ *testing.T, r running) { r.leave() }, // the context of its channel
		"target gone": func(_ *testing.T, r running) { _ = r.conn.Close() },
	}
	for _, c := range gateway.EndCauses() {
		switch c.Name {
		case "access revoked", "terminate", "shutdown":
			ends[c.Name] = func(t *testing.T, r running) { c.Now(t, r.g) }
		}
	}
	require.Len(t, ends, 5)
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			home, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			require.NoError(t, syscall.Mkfifo(filepath.Join(home, "fifo"), 0o600))
			target := sshtest.StartTarget(t, endPassword, nil, sshtest.SFTP(home)).Addr
			conns, gone := make(chan net.Conn, 1), make(chan struct{})
			host, port := splitAddr(t, serveTCP(t, func(c net.Conn) {
				defer close(gone)
				up, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer up.Close()
				conns <- c
				go func() { _, _ = io.Copy(c, up) }()
				_, _ = io.Copy(up, c)
			}))
			g := gateway.NewEndGateway(t, true, (&dialLog{}).dial)
			f := newFront(t)
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			done := g.Run(ctx, t, realConnectors["ssh"], func(s *gateway.Session) {
				f.as(s, gateway.KindExec)
				sshSession(func(s *gateway.Session) {
					s.Command, s.Exec.Command = connector.SFTPCommand, connector.SFTPCommand
				})(s, host, port)
			})
			_, err = sftptest.NewClient(f.user)
			require.NoError(t, err)
			send(t, f, []byte{0, 0, 0, 21, 3, 0, 0, 0, 1, 0, 0, 0, 4, 'f', 'i', 'f', 'o', 0, 0, 0, 1, 0, 0, 0, 0}) // OPEN to read
			read := append([]byte{0, 0, 0, 25, 5, 0, 0, 0, 2, 0, 0, 0, 4}, make([]byte, 16)...)                    // READ of handle 0, no bytes
			require.NoError(t, f.user.SetWriteDeadline(time.Now().Add(time.Second)))
			_, err = f.user.Write(bytes.Repeat(read, 10_000))
			require.ErrorContains(t, err, "timeout", "the gateway reads on at the limit")
			require.Empty(t, done, "the session ended at the limit")

			end(t, running{g, leave, <-conns})
			select {
			case <-done:
			case <-time.After(endWithin):
				t.Fatal("the session waits on")
			}
			require.Eventually(t, func() bool { return closed(gone) }, endWithin, time.Millisecond, "the connection to the target is open")
		})
	}
}
