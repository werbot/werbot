package gateway

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protodelim"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// writeLog is a stream that keeps each write as it came.
type writeLog struct {
	relayStream
	writes [][]byte
}

func (l *writeLog) Write(p []byte) error {
	l.writes = append(l.writes, bytes.Clone(p))
	return nil
}

func (l *writeLog) bytes() []byte { return bytes.Join(l.writes, nil) }

// 100 KiB written at once come out as frames of at most 32 KiB that a reader
// fed 7 bytes at a time puts back together, then the exit code.
func TestExecFramesSplit(t *testing.T) {
	log := &writeLog{}
	f := newExecFrames(log)
	out := bytes.Repeat([]byte("0123456789abcdef"), 100<<10/16)
	n, err := f.Stdout().Write(out)
	require.NoError(t, err)
	require.Equal(t, len(out), n)
	_, err = f.Stderr().Write([]byte("warn"))
	require.NoError(t, err)
	require.NoError(t, f.Exit(3))
	require.Len(t, log.writes, 6, "four stdout frames, one stderr, one exit code")

	r := bufio.NewReader(&chunked{b: log.bytes(), n: 7})
	var got []byte
	for {
		var fr gatewayv1.ExecFrame
		require.NoError(t, protodelim.UnmarshalFrom(r, &fr))
		if s := fr.GetStdout(); s != nil {
			got = append(got, s...)
			continue
		}
		if fr.GetStderr() != nil {
			assert.Equal(t, "warn", string(fr.GetStderr()))
			continue
		}
		assert.Equal(t, int32(3), fr.GetExitCode())
		break
	}
	assert.Equal(t, out, got)
}

// Every exec frame fits one stream data frame (32 KiB) whatever the write
// size, so a reader bounded far below the server's 64 KiB reads each one.
func TestExecFrameOversize(t *testing.T) {
	log := &writeLog{}
	f := newExecFrames(log)
	_, err := f.Stderr().Write(make([]byte, 1<<20+1))
	require.NoError(t, err)
	r := bufio.NewReader(bytes.NewReader(log.bytes()))
	for _, w := range log.writes {
		require.LessOrEqual(t, len(w), streamFrameBytes, "one write is one data frame")
	}
	for {
		var fr gatewayv1.ExecFrame
		err := protodelim.UnmarshalOptions{MaxSize: streamFrameBytes}.UnmarshalFrom(r, &fr)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
	}
	n, err := f.Stdout().Write(nil)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Len(t, log.writes, (1<<20+1)/execChunk+1, "an empty write sends no frame")
}

// chunked reads b n bytes at a time.
type chunked struct {
	b []byte
	n int
}

func (c *chunked) Read(p []byte) (int, error) {
	if len(c.b) == 0 {
		return 0, io.EOF
	}
	k := copy(p[:min(len(p), c.n)], c.b)
	c.b = c.b[k:]
	return k, nil
}
