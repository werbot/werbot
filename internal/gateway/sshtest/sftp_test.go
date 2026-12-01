package sshtest

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/gateway/sftpproxy/sftptest"
)

// sftpSession opens the sftp subsystem on tg.
func sftpSession(t *testing.T, tg *Target) (io.ReadWriter, error) {
	t.Helper()
	c, err := gossh.Dial("tcp", tg.Addr, &gossh.ClientConfig{User: "u", HostKeyCallback: gossh.FixedHostKey(tg.HostKey), Timeout: 5 * time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	s, err := c.NewSession()
	require.NoError(t, err)
	in, err := s.StdinPipe()
	require.NoError(t, err)
	out, err := s.StdoutPipe()
	require.NoError(t, err)
	return struct {
		io.Reader
		io.Writer
	}{out, in}, s.RequestSubsystem("sftp")
}

// TestSFTPSubsystem: the SFTP option serves sftp-server in the given home;
// a target without it refuses the subsystem.
func TestSFTPSubsystem(t *testing.T) {
	SFTPServer(t)
	home := t.TempDir()
	rw, err := sftpSession(t, StartTarget(t, "", nil, SFTP(home)))
	require.NoError(t, err)
	c, err := sftptest.NewClient(rw)
	require.NoError(t, err)
	require.NoError(t, c.Put("a.txt", []byte("hello"), 2))
	data, err := os.ReadFile(filepath.Join(home, "a.txt")) //nolint:gosec // the test's own file
	require.NoError(t, err)
	require.Equal(t, "hello", string(data))
	got, err := c.Get("a.txt", 3)
	require.NoError(t, err)
	require.Equal(t, "hello", string(got))

	_, err = sftpSession(t, StartTarget(t, "", nil))
	require.Error(t, err)
}
