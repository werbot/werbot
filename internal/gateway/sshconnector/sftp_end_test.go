package sshconnector

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/gateway/sshtest"
)

// The server at the target gets the end of its input when the client left, not when the
// gateway ended the session: then only the connection closes, here a double that does not.
func TestSFTPEndOfInput(t *testing.T) {
	sshtest.SFTPServer(t)
	tg := sshtest.StartTarget(t, "", nil, sshtest.SFTP(t.TempDir()))
	for name, c := range map[string]struct {
		cause error
		eof   bool
	}{"the client left": {nil, true}, "ended by the gateway": {errors.New("a reason"), false}} {
		t.Run(name, func(t *testing.T) {
			client, err := gossh.Dial("tcp", tg.Addr, &gossh.ClientConfig{HostKeyCallback: gossh.FixedHostKey(tg.HostKey)})
			require.NoError(t, err)
			defer client.Close()
			sess, err := client.NewSession()
			require.NoError(t, err)
			ctx, cancel := context.WithCancelCause(t.Context())
			target, err := subsystem(ctx, sess, io.NopCloser(nil))
			require.NoError(t, err)
			cancel(c.cause)
			require.NoError(t, target.Close())
			ended := make(chan struct{})
			go func() { _, _ = io.Copy(io.Discard, target); close(ended) }()
			select {
			case <-ended:
				require.True(t, c.eof, "the server ended as after its whole input")
			case <-time.After(waitFor / 5):
				require.False(t, c.eof, "the server still waits for input")
			}
		})
	}
}
