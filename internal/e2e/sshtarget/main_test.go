package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

const testPassword = "p@ss"

// dialTarget serves newServer with sftpDir on a free local port and connects with testPassword.
func dialTarget(t *testing.T, sftpDir string) *gossh.Client {
	t.Helper()
	srv, err := newServer("127.0.0.1:0", testPassword, sftpDir)
	require.NoError(t, err)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	c, err := gossh.Dial("tcp", ln.Addr().String(), &gossh.ClientConfig{
		User: "werbot", Auth: []gossh.AuthMethod{gossh.Password(testPassword)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(), //nolint:gosec // ephemeral host key of the test server
		Timeout:         5 * time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// runSplit runs cmd and returns its stdout and stderr; chunks are the reads of stdout.
func runSplit(t *testing.T, c *gossh.Client, cmd string) (stdout, stderr string, chunks []string) {
	t.Helper()
	sess, err := c.NewSession()
	require.NoError(t, err)
	defer sess.Close()
	out, err := sess.StdoutPipe()
	require.NoError(t, err)
	var errOut bytes.Buffer
	sess.Stderr = &errOut
	require.NoError(t, sess.Start(cmd))
	var all bytes.Buffer
	buf := make([]byte, 64)
	for {
		n, err := out.Read(buf)
		if n > 0 {
			chunks = append(chunks, string(buf[:n]))
			all.Write(buf[:n])
		}
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
	}
	require.NoError(t, sess.Wait())
	return all.String(), errOut.String(), chunks
}

func TestSSHTargetSecretCommands(t *testing.T) {
	c := dialTarget(t, t.TempDir())

	stdout, stderr, _ := runSplit(t, c, "cat /var/tmp/secret")
	assert.Equal(t, testPassword+"\n", stdout, "one write of the password")
	assert.Empty(t, stderr)

	stdout, stderr, chunks := runSplit(t, c, "cat /var/tmp/secret.split")
	assert.Equal(t, testPassword+"\n", stdout, "two writes of the password")
	assert.Empty(t, stderr)
	require.GreaterOrEqual(t, len(chunks), 2, "the password arrives in two writes")
	assert.Less(t, len(chunks[0]), len(testPassword), "the first write cuts the value")

	stdout, stderr, _ = runSplit(t, c, "cat /var/tmp/secret.err")
	assert.Empty(t, stdout)
	assert.Equal(t, testPassword+"\n", stderr, "the password on stderr")

	stdout, _, _ = runSplit(t, c, "echo hi")
	assert.Equal(t, "hi\n", stdout, "echo is unchanged")
}

// sftpPacket is one SFTP packet: uint32 length, then typ and body.
func sftpPacket(typ byte, body ...byte) []byte {
	return append(binary.BigEndian.AppendUint32(nil, uint32(1+len(body))), append([]byte{typ}, body...)...) //nolint:gosec // short test packets
}

// readSFTP reads one SFTP packet and returns its type and body.
func readSFTP(t *testing.T, r io.Reader) (byte, []byte) {
	t.Helper()
	var n [4]byte
	_, err := io.ReadFull(r, n[:])
	require.NoError(t, err)
	b := make([]byte, binary.BigEndian.Uint32(n[:]))
	_, err = io.ReadFull(r, b)
	require.NoError(t, err)
	return b[0], b[1:]
}

// TestSSHTargetSFTP: the sftp subsystem runs OpenSSH sftp-server in the
// -sftp-dir folder, so REALPATH "." is that folder.
func TestSSHTargetSFTP(t *testing.T) {
	if sftpServer() == "" {
		if os.Getenv("CI") == "true" {
			t.Fatal("OpenSSH sftp-server not found")
		}
		t.Skip("OpenSSH sftp-server not found")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	c := dialTarget(t, dir)
	sess, err := c.NewSession()
	require.NoError(t, err)
	defer sess.Close()
	in, err := sess.StdinPipe()
	require.NoError(t, err)
	out, err := sess.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, sess.RequestSubsystem("sftp"))

	_, err = in.Write(sftpPacket(1, 0, 0, 0, 3)) // INIT, version 3
	require.NoError(t, err)
	typ, body := readSFTP(t, out)
	require.Equal(t, byte(2), typ, "VERSION")
	require.Equal(t, []byte{0, 0, 0, 3}, body[:4])

	_, err = in.Write(sftpPacket(16, 0, 0, 0, 7, 0, 0, 0, 1, '.')) // REALPATH id 7 "."
	require.NoError(t, err)
	typ, body = readSFTP(t, out)
	require.Equal(t, byte(104), typ, "NAME")
	require.Equal(t, []byte{0, 0, 0, 7, 0, 0, 0, 1}, body[:8], "id 7, one name")
	n := binary.BigEndian.Uint32(body[8:12])
	assert.Equal(t, dir, string(body[12:12+n]))
}
