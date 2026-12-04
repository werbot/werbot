package cli

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadLine(t *testing.T) {
	h := newHarness(t)
	h.env.Stdin = strings.NewReader("  https://x \nrest\n")
	got, err := readLine(h.env, "Server URL: ")
	require.NoError(t, err)
	assert.Equal(t, "https://x", got)
	assert.Equal(t, "Server URL: ", h.errOut.String())

	rest, err := readLine(h.env, "")
	require.NoError(t, err)
	assert.Equal(t, "rest", rest, "a later reader still sees the remaining input")

	eof, err := readLine(h.env, "")
	require.NoError(t, err)
	assert.Empty(t, eof)
}
