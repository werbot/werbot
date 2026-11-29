package redis

import (
	"bufio"
	"io"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func readReplyString(s string) (any, error) {
	return ReadReply(bufio.NewReaderSize(strings.NewReader(s), 16))
}

func TestReadReply(t *testing.T) {
	for in, want := range map[string]any{
		"+OK\r\n":                               "OK",
		"-ERR x\r\n":                            ReplyError("ERR x"),
		":5\r\n":                                int64(5),
		":-7\r\n":                               int64(-7),
		"$-1\r\n":                               nil,
		"*-1\r\n":                               nil,
		"$0\r\n\r\n":                            []byte{},
		"$5\r\na\r\nb\x00\r\n":                  []byte("a\r\nb\x00"),
		"*0\r\n":                                []any{},
		"*2\r\n$1\r\na\r\n:1\r\n":               []any{[]byte("a"), int64(1)},
		"*2\r\n*1\r\n-E e\r\n+s\r\n":            []any{[]any{ReplyError("E e")}, "s"},
		"+" + strings.Repeat("x", 100) + "\r\n": strings.Repeat("x", 100),
	} {
		got, err := readReplyString(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	assert.Equal(t, "ERR x", ReplyError("ERR x").Error())

	_, err := readReplyString("")
	assert.ErrorIs(t, err, io.EOF)
	for _, in := range []string{
		"+OK", "+OK\n", ":", ":+1\r\n", ":x\r\n", "$-2\r\n", "$+1\r\na\r\n", "$1\r\nab\r\n", "$3\r\nab",
		"*-2\r\n", "*1\r\n", "%0\r\n", "_\r\n", "\r\n", "$?\r\n", "*2\r\n+a\r\n",
	} {
		_, err := readReplyString(in)
		assert.Error(t, err, "%q", in)
	}
}

func TestReadReplyBounds(t *testing.T) {
	_, err := readReplyString(strings.Repeat("*1\r\n", MaxDepth) + ":1\r\n")
	require.NoError(t, err, "depth 128")
	_, err = readReplyString(strings.Repeat("*1\r\n", MaxDepth+1) + ":1\r\n")
	require.ErrorIs(t, err, ErrDepth, "depth 129")

	_, err = readReplyString("+" + strings.Repeat("x", MaxLine-1) + "\r\n")
	require.NoError(t, err, "line of 64 KiB")
	_, err = readReplyString("+" + strings.Repeat("x", MaxLine) + "\r\n")
	require.ErrorIs(t, err, ErrLine)

	// A declared length or count is never allocated up front: the reader
	// fails on the missing bytes without taking 100 MiB.
	_, err = readReplyString("$104857600\r\nabc")
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	_, err = readReplyString("$536870913\r\n")
	require.ErrorIs(t, err, errBulk, "512 MiB + 1")
	_, err = readReplyString("$9223372036854775807\r\n")
	require.ErrorIs(t, err, errBulk)
	_, err = readReplyString("*9223372036854775807\r\n:1\r\n")
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
}

// TestReadReplyNoPreallocation: a declared bulk length close to the 512 MiB
// bound with a short body allocates by the bytes that arrived, not by the
// declared length.
func TestReadReplyNoPreallocation(t *testing.T) {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, err := readReplyString("$536870000\r\nabc")
	runtime.ReadMemStats(&after)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	if d := after.TotalAlloc - before.TotalAlloc; d >= 1<<20 {
		t.Fatalf("allocated %d bytes for a 3-byte body", d)
	}
}
