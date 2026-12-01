package sshconnector

import (
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/sftpproxy"
)

// TestSFTPSessionErrorText: a session error of the proxy reaches the user
// as its fixed text (Ruling T7-a).
func TestSFTPSessionErrorText(t *testing.T) {
	e := newSFTPEnv(t, "")
	e.start(e.hooks())
	_, err := e.user.Write([]byte{0, 0, 0, 0}) // a packet of length 0
	require.NoError(t, err)
	requireClientText(t, wait(t, e.served), "sftp: malformed packet")
}

// TestSFTPSessionErrorAllowlist: only the proxy's listed session errors are
// for the user; any other error, "sftp: " text or not, keeps the gateway's
// text (Ruling T7-c).
func TestSFTPSessionErrorAllowlist(t *testing.T) {
	for _, e := range []error{sftpproxy.ErrPacketTooLarge, sftpproxy.ErrMalformed, sftpproxy.ErrTooManyRequests,
		sftpproxy.ErrUnsupportedVersion, sftpproxy.ErrNoHome, sftpproxy.ErrUnsafeHome} {
		requireClientText(t, sessionError(e), e.Error())
	}
	requireClientText(t, sessionError(fmt.Errorf("%w %d", sftpproxy.ErrUnsupportedVersion, 6)), "sftp: unsupported protocol version 6")
	for _, err := range []error{
		errors.New("sftp: read 10.0.0.1:22: connection reset"),
		fmt.Errorf("sftp: target: %w", io.ErrUnexpectedEOF),
		io.EOF,
	} {
		var ce gateway.ClientError
		require.False(t, errors.As(sessionError(err), &ce), "%v became text for the user", err)
	}
}

// requireClientText checks that err carries text for the user as it is.
func requireClientText(t *testing.T, err error, text string) {
	t.Helper()
	var ce gateway.ClientError
	require.ErrorAs(t, err, &ce)
	require.Equal(t, text, string(ce))
}
