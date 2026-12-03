package gateway

import (
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestRunTextClientError: a connector's ClientError reaches the user as it
// is, also wrapped; the wrapped detail never does.
func TestRunTextClientError(t *testing.T) {
	require.Equal(t, "sftp: malformed packet", runText(ClientError("sftp: malformed packet"), "db"))
	require.Equal(t, "sftp subsystem is not available on the target",
		runText(fmt.Errorf("%w: %w", ClientError("sftp subsystem is not available on the target"), io.ErrUnexpectedEOF), "db"))
	require.Equal(t, "Connection to db failed", runText(fmt.Errorf("dial 10.0.0.1:22: %w", io.EOF), "db"))
}
