package gateway

import (
	"context"
	"io"
	"net"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

func TestRelayConn(t *testing.T) {
	st := &fakeStream{ctx: t.Context(), in: make(chan frame, 16), closed: make(chan struct{})}
	c := newRelayConn(st, netip.MustParseAddr("::ffff:"+relayIP))
	for _, f := range []frame{{data: []byte("hello")}, {cols: 80, rows: 24}, {cmd: &gatewayv1.ModeratorCommand{Type: "pause"}}, {data: []byte("you")}, browserClosed} {
		st.in <- f
	}
	buf := make([]byte, 3)
	var got []string
	for {
		n, err := c.Read(buf)
		if err != nil {
			require.Equal(t, io.EOF, err, "the end of the stream is the end of the connection")
			break
		}
		got = append(got, string(buf[:n]))
	}
	assert.Equal(t, []string{"hel", "lo", "you"}, got, "a long frame is read in parts; windows and commands are skipped")

	n, err := c.Write([]byte("answer"))
	require.NoError(t, err)
	assert.Equal(t, 6, n)
	assert.Equal(t, "answer", st.output())

	assert.Equal(t, relayIP, clientIP(c.RemoteAddr()).String(), "the client address is the client's")
	assert.Equal(t, "relay", c.LocalAddr().String())
	assert.Equal(t, "relay", transportOf(c))
	require.NoError(t, c.SetDeadline(time.Time{}))
	require.NoError(t, c.Close())
	require.NoError(t, c.Close(), "Close is idempotent")
}

// Expected: after Close, Read and Write fail with net.ErrClosed, although the
// stream still brings data and takes it; a Read that waited does too.
func TestRelayConnClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &fakeStream{ctx: t.Context(), in: make(chan frame, 16), closed: make(chan struct{})}
		c := newRelayConn(st, netip.MustParseAddr(relayIP))
		buf := make([]byte, 3)
		st.in <- frame{data: []byte("hello")}
		n, err := c.Read(buf)
		require.NoError(t, err, "open: data is read")
		require.Equal(t, "hel", string(buf[:n]))
		_, err = c.Write([]byte("a"))
		require.NoError(t, err, "open: data is written")

		require.NoError(t, c.Close())
		_, err = c.Read(buf)
		require.ErrorIs(t, err, net.ErrClosed, "the rest of a frame")
		_, err = c.Write([]byte("b"))
		require.ErrorIs(t, err, net.ErrClosed)
		assert.Equal(t, "a", st.output())

		for name, late := range map[string]frame{"data": {data: []byte("late")}, "end": browserClosed} {
			c = newRelayConn(st, netip.MustParseAddr(relayIP))
			waited := make(chan error, 1)
			go func() { _, err := c.Read(make([]byte, 8)); waited <- err }()
			synctest.Wait()
			require.NoError(t, c.Close())
			st.in <- late
			require.ErrorIs(t, <-waited, net.ErrClosed, "a Read that waited: %s", name)
		}
	})
}

func TestRelayListener(t *testing.T) {
	ln := newRelayListener()
	assert.Equal(t, "relay", ln.Addr().String())
	a, b := net.Pipe()
	defer b.Close() //nolint:errcheck // test pipe
	delivered := make(chan bool, 1)
	go func() { delivered <- ln.deliver(a) }()
	c, err := ln.Accept()
	require.NoError(t, err)
	assert.Same(t, a, c)
	assert.True(t, <-delivered)

	require.NoError(t, ln.Close())
	require.NoError(t, ln.Close(), "Close is idempotent")
	_, err = ln.Accept()
	require.ErrorIs(t, err, net.ErrClosed)
	assert.False(t, ln.deliver(a), "a closed listener takes no connection")
}

// stalledStream is a stream whose client reads nothing: Write holds the
// stream until its context ends, and Close waits for it, as tunnelStream does.
type stalledStream struct {
	*fakeStream
	busy chan struct{}
}

func (s stalledStream) Write([]byte) error {
	s.busy <- struct{}{}
	defer func() { <-s.busy }()
	<-s.ctx.Done()
	return s.ctx.Err()
}

func (s stalledStream) Close(reason string) error {
	s.busy <- struct{}{}
	defer func() { <-s.busy }()
	return s.fakeStream.Close(reason)
}

type stalledControl struct{ webControl }

func (stalledControl) OpenStream(ctx context.Context, _ uuid.UUID) (relayStream, error) {
	return stalledStream{&fakeStream{ctx: ctx, in: make(chan frame), closed: make(chan struct{})}, make(chan struct{}, 1)}, nil
}

// Expected: closing a connection whose client reads nothing returns at once,
// as with TCP, and its stream is canceled streamCloseWait later; the call of a
// real stream ends another streamCloseWait after that, about 10 s after Close
// (tunnelClient.OpenStream). The handshake limit holds for such a client too.
func TestRelayCloseStalledClient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newWebFront(stalledControl{}, nil)
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			f.openRelay(t.Context(), streamOpen{ClientIP: netip.MustParseAddr(relayIP)})
		}()
		c, err := f.relay.Accept()
		require.NoError(t, err)
		written := make(chan error, 1)
		go func() { _, err := c.Write([]byte("x")); written <- err }()
		synctest.Wait()

		start := time.Now()
		require.NoError(t, c.Close())
		assert.Zero(t, time.Since(start), "Close does not wait for the write")
		<-ended
		assert.Equal(t, streamCloseWait, time.Since(start))
		require.ErrorIs(t, <-written, context.Canceled)
	})
}
