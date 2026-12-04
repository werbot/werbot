package cli

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadLine(t *testing.T) {
	h := newHarness(t)
	h.env.Stdin = strings.NewReader("  https://x \nrest\n\n")
	got, err := readLine(context.Background(), h.env, "Server URL: ")
	require.NoError(t, err)
	assert.Equal(t, "https://x", got)
	assert.Equal(t, "Server URL: ", h.errOut.String())

	rest, err := readLine(context.Background(), h.env, "")
	require.NoError(t, err)
	assert.Equal(t, "rest", rest, "a later reader still sees the remaining input")

	blank, err := readLine(context.Background(), h.env, "")
	require.NoError(t, err)
	assert.Empty(t, blank)

	_, err = readLine(context.Background(), h.env, "")
	assert.ErrorIs(t, err, io.EOF, "EOF before any byte is not an empty answer")
}

func TestReadLineKeepsUnterminatedLine(t *testing.T) {
	h := newHarness(t)
	h.env.Stdin = strings.NewReader("abc")
	got, err := readLine(context.Background(), h.env, "")
	require.NoError(t, err)
	assert.Equal(t, "abc", got)
}

func TestReadLineCanceled(t *testing.T) {
	h := newHarness(t)
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	h.env.Stdin = pr
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	_, err := readLine(ctx, h.env, "")
	assert.ErrorIs(t, err, context.Canceled)
}
