package gateway

import (
	"bytes"
	"io"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

func TestCopyBuffer(t *testing.T) {
	in := strings.Repeat("x", 100<<10)
	var out bytes.Buffer
	n, err := CopyBuffer(&out, iotest.OneByteReader(strings.NewReader(in[:50])))
	require.NoError(t, err)
	require.EqualValues(t, 50, n)
	out.Reset()
	n, err = CopyBuffer(&out, strings.NewReader(in))
	require.NoError(t, err)
	require.EqualValues(t, len(in), n)
	require.Equal(t, in, out.String())
}

// shortTarget takes left bytes, then no more.
type shortTarget struct{ left int }

func (s *shortTarget) Write(p []byte) (int, error) {
	n := min(len(p), s.left)
	if s.left -= n; n < len(p) {
		return n, syscall.EPIPE
	}
	return n, nil
}

// Input tells what its target took; the rest of the client's input is read only after a
// write has failed.
func TestInput(t *testing.T) {
	in := NewInput(&shortTarget{left: 10})
	_, err := in.Write(make([]byte, 8))
	require.NoError(t, err)
	require.EqualValues(t, 8, in.Sent())
	rest, client := io.Pipe()
	require.NoError(t, in.Lost(rest))
	require.True(t, in.Took(20), "a write that has not failed is on its way")

	_, err = in.Write(make([]byte, 8))
	require.ErrorIs(t, err, syscall.EPIPE)
	require.True(t, in.Took(10))
	require.False(t, in.Took(11))
	require.ErrorIs(t, in.Lost(rest), syscall.EPIPE)
	_, err = client.Write(make([]byte, 1<<20)) // returns once all of it is read
	require.NoError(t, err)
	require.NoError(t, client.Close())
}
