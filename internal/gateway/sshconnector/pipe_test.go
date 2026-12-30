package sshconnector

import (
	"errors"
	"fmt"
	"io"
	"net"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

func TestPipeNoEcho(t *testing.T) {
	clientUser, client := net.Pipe()
	targetUser, target := net.Pipe()
	piped := make(chan error, 1)
	go func() { piped <- pipe(client, target, func() {}, gateway.Secret{}) }()
	echoed := &lockedBuffer{}
	clientDone := make(chan struct{})
	go func() { _, _ = io.Copy(echoed, clientUser); close(clientDone) }()

	_, err := io.WriteString(clientUser, "client-to-target")
	require.NoError(t, err)
	got := make([]byte, len("client-to-target"))
	_, err = io.ReadFull(targetUser, got)
	require.NoError(t, err)
	require.Equal(t, "client-to-target", string(got))
	require.NoError(t, targetUser.Close()) // the target ends: the pipe closes the client side

	require.NoError(t, <-piped)
	<-clientDone
	require.Empty(t, echoed.String(), "the client got data back")
}

// A panic in a relay closes both sides and re-panics on the pipe caller.
func TestPipeRelayPanic(t *testing.T) {
	targetUser, target := net.Pipe()
	p := recovered(func() { _ = pipe(panicConn{}, target, func() {}, gateway.Secret{}) })
	require.Contains(t, fmt.Sprint(p), "fault injected")
	_, err := targetUser.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF, "the target side is not closed")
}

// An input that breaks off is not its end: the target is told only of an end.
func TestPipeBrokenInput(t *testing.T) {
	for input, told := range map[error]bool{io.EOF: true, errors.New("broken off"): false} {
		clientUser, client := net.Pipe()
		_, conn := net.Pipe()
		target := &halfCloser{Conn: conn}
		err := pipe(readErrConn{client, input}, target, func() {}, gateway.Secret{})
		require.Equal(t, told, err == nil, "%v", err)
		require.Equal(t, told, target.told, "%v", input)
		_ = clientUser.Close()
	}
}

// readErrConn is a Conn whose Read returns err.
type readErrConn struct {
	net.Conn
	err error
}

func (c readErrConn) Read([]byte) (int, error) { return 0, c.err }

// halfCloser notes CloseWrite and then ends.
type halfCloser struct {
	net.Conn
	told bool
}

func (c *halfCloser) CloseWrite() error {
	c.told = true
	return c.Close()
}

type panicConn struct{ panicRW }

func (panicConn) Close() error { return nil }
