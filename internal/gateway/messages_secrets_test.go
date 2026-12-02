package gateway

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	sdksecrets "github.com/werbot/werbot/sdk/secrets"
)

// A store refusal reads as its fixed text on every front, whatever detail
// the error carries.
func TestOpenTextCredentialRefusals(t *testing.T) {
	for _, sentinel := range []error{sdksecrets.ErrUnavailable, sdksecrets.ErrNotFound} {
		err := fmt.Errorf("%w: vault read status 503", sentinel)
		require.Equal(t, sentinel.Error(), openText(err, "db", KindExec, nil))
		require.Equal(t, "error", streamCloseReason(err), "a web stream closes with error")
	}
}

// An ssh session reads the refusal text and exits 1; a forwarded port is
// refused with it.
func TestSSHFrontCredentialTexts(t *testing.T) {
	var store *storeFake
	e := newSSHEnvWith(t, Config{}, func(p *Pipeline) {
		store = useRef(t, p, p.ctl.(*fakeControl), testRef, valueMarker)
	})
	c := e.client(t, "alice+db")
	for _, tc := range []struct {
		err  error
		want string
	}{
		{sdksecrets.ErrUnavailable, "credential store unavailable\r\n"},
		{fmt.Errorf("%w: vault read status 404", sdksecrets.ErrNotFound), "credential reference not found\r\n"},
	} {
		store.set(func(f *storeFake) { f.err = tc.err })
		out, code := sshExec(t, c, "ls")
		require.Equal(t, 1, code)
		require.Equal(t, tc.want, out)
	}
	store.set(func(f *storeFake) { f.err = sdksecrets.ErrUnavailable })
	_, err := e.client(t, "alice+tcp").Dial("tcp", "10.0.0.1:80")
	var oce *gossh.OpenChannelError
	require.ErrorAs(t, err, &oce)
	require.Equal(t, gossh.Prohibited, oce.Reason)
	require.Equal(t, "credential store unavailable", oce.Message)
}

// sshExec runs cmd without a PTY and returns its output, both streams, and exit code.
func sshExec(t *testing.T, c *gossh.Client, cmd string) (string, int) {
	t.Helper()
	s, err := c.NewSession()
	require.NoError(t, err)
	defer s.Close() //nolint:errcheck // already closed by the server
	var out, errOut bytes.Buffer
	s.Stdout, s.Stderr = &out, &errOut
	require.NoError(t, s.Start(cmd))
	code := exitCode(t, s.Wait())
	return out.String() + errOut.String(), code
}
