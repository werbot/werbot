package httpproxy

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// frame builds one frame of opcode op with n payload bytes, masked or not.
//
//nolint:gosec // the byte conversions cut n on purpose: n is below the size each form carries
func frame(op byte, n int, masked bool) []byte {
	b := []byte{0x80 | op}
	var m byte
	if masked {
		m = 0x80
	}
	switch {
	case n < 126:
		b = append(b, m|byte(n))
	case n < 1<<16:
		b = append(b, m|126, byte(n>>8), byte(n))
	default:
		b = append(b, m|127, 0, 0, 0, 0, byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
	}
	if masked {
		b = append(b, 1, 2, 3, 4)
	}
	return append(b, make([]byte, n)...)
}

// The same stream gives the same count however the reads cut it: whole,
// a byte at a time, and at each byte of the 14-byte header.
func TestFrameCounterSplits(t *testing.T) {
	var stream []byte
	for _, f := range []struct {
		op     byte
		n      int
		masked bool
	}{{1, 5, true}, {0, 0, false}, {2, 200, true}, {9, 3, false}, {2, 70000, true}, {0, 125, false}, {8, 2, true}} {
		stream = append(stream, frame(f.op, f.n, f.masked)...)
	}
	const want = 5 // text, continuation, binary, binary, continuation; ping and close excluded
	count := func(chunk func(rest []byte) int) int64 {
		var c frameCounter
		for rest := stream; len(rest) > 0; {
			k := min(chunk(rest), len(rest))
			c.feed(rest[:k])
			rest = rest[k:]
		}
		return c.n.Load()
	}
	assert.EqualValues(t, want, count(func(r []byte) int { return len(r) }), "whole")
	assert.EqualValues(t, want, count(func([]byte) int { return 1 }), "one byte at a time")
	for _, k := range []int{2, 3, 4, 7, 13, 14} { // the cuts fall inside every kind of header
		assert.EqualValues(t, want, count(func([]byte) int { return k }), "reads of %d", k)
	}
	// the 14-byte header of a masked 70000-byte frame, cut at each byte
	hdr := frame(2, 70000, true)[:14]
	for cut := 1; cut < 14; cut++ {
		var c frameCounter
		c.feed(hdr[:cut])
		assert.EqualValues(t, 0, c.n.Load(), "cut %d: not complete", cut)
		c.feed(hdr[cut:])
		assert.EqualValues(t, 1, c.n.Load(), "cut %d", cut)
	}
}

// A frameConn calls touch for the reads and writes that complete a data
// frame, and not for control frames or partial headers.
func TestFrameConnTouch(t *testing.T) {
	text := []byte{0x81, 0x02, 'h', 'i'}
	ping := []byte{0x89, 0x00}
	var touches int
	c := &frameConn{ReadWriteCloser: nopRWC{bytes.NewReader(append(append([]byte{}, ping...), text...))}, touch: func() { touches++ }}
	buf := make([]byte, len(ping))
	_, err := c.Read(buf)
	require.NoError(t, err)
	assert.Zero(t, touches, "a control frame is not activity")
	_, err = c.Read(make([]byte, 1)) // half a header
	require.NoError(t, err)
	assert.Zero(t, touches, "a partial header is not activity")
	_, err = c.Read(make([]byte, 8))
	require.NoError(t, err)
	assert.Equal(t, 1, touches)
	_, err = c.Write(text)
	require.NoError(t, err)
	assert.Equal(t, 2, touches, "the client's frames count too")
}

// What came from the upstream before the session ended does not reach the client after.
func TestFrameConnOver(t *testing.T) {
	ended := errors.New("ended")
	ctx, end := context.WithCancelCause(t.Context())
	c := &frameConn{ReadWriteCloser: nopRWC{bytes.NewReader(make([]byte, 8))}, ctx: ctx}
	n, err := c.Read(make([]byte, 4))
	require.NoError(t, err)
	assert.Equal(t, 4, n)
	end(ended)
	n, err = c.Read(make([]byte, 4))
	require.ErrorIs(t, err, ended)
	assert.Zero(t, n)
}

type nopRWC struct{ *bytes.Reader }

func (nopRWC) Write(p []byte) (int, error) { return len(p), nil }
func (nopRWC) Close() error                { return nil }
