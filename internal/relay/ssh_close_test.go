package relay

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
)

func TestRelayCloseCodes(t *testing.T) {
	for _, c := range []struct {
		name   string
		err    error
		code   websocket.StatusCode
		reason string
	}{
		{"pool gone after the check", apperr.ErrNotFound, 4004, ReasonNotFound},
		{"denied", apperr.ErrPermissionDenied, 4003, ReasonDenied},
		{"other error", errors.New("db down"), 1011, ReasonError},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, _ := idleSSH(t, c.err)
			code, reason := closed(t, mustSSH(t, serveSSH(t, r, &cli), uuid.New()))
			assert.Equal(t, [2]any{c.code, c.reason}, [2]any{code, reason})
			assert.Zero(t, streams(t, r))
		})
	}

	cl, _, g := wsRelay(t, func(r *Relay) { r.awaitTimeout = 200 * time.Millisecond })
	srv := serveSSH(t, cl.rs[0], &cli)
	g.via.Store(nil)
	code, reason := closed(t, mustSSH(t, srv, uuid.New()))
	assert.Equal(t, [2]any{websocket.StatusInternalError, ReasonError}, [2]any{code, reason}, "no gateway opened the stream")
	g.via.Store(cl.rs[0])
	for reason, code := range map[string]websocket.StatusCode{ReasonClosed: 1000, ReasonError: 1011} {
		ws := mustSSH(t, srv, uuid.New())
		require.NoError(t, peer(t, g).Close(reason))
		got, text := closed(t, ws)
		assert.Equal(t, [2]any{code, reason}, [2]any{got, text})
	}
	drained(t, cl.rs[0])
}

func TestRelaySlotsReleased(t *testing.T) {
	c, _, g := wsRelay(t, func(r *Relay) { r.awaitTimeout, r.ping, r.maxStreams = time.Second, 100*time.Millisecond, 1 })
	b := c.rs[0]
	srv := serveSSH(t, b, &cli)

	g.via.Store(nil)
	_, _ = closed(t, mustSSH(t, srv, uuid.New())) // await timeout
	drained(t, b)

	ctx, cancel := context.WithCancel(context.Background())
	for len(g.ids) > 0 {
		<-g.ids
	}
	go func() { <-g.ids; cancel() }()
	_, err := b.Open(ctx, cli, uuid.New())
	require.ErrorIs(t, err, context.Canceled)
	drained(t, b)
	g.via.Store(b)

	c.tk.mu.Lock()
	c.tk.err = apperr.ErrNotFound
	c.tk.mu.Unlock()
	_, _ = closed(t, mustSSH(t, srv, uuid.New()))
	drained(t, b)
	c.tk.mu.Lock()
	c.tk.err = nil
	c.tk.mu.Unlock()

	ws := mustSSH(t, srv, uuid.New())
	gw := peer(t, g)
	require.NoError(t, ws.Close(websocket.StatusGoingAway, ""))
	assert.Equal(t, ReasonClosed, readClose(t, gw), "the client left")
	drained(t, b)

	ws = mustSSH(t, srv, uuid.New())
	require.NoError(t, peer(t, g).Close(ReasonClosed))
	_, _ = closed(t, ws)
	drained(t, b)

	_ = mustSSH(t, srv, uuid.New()) // never read: pings go unanswered
	assert.Equal(t, ReasonClosed, readClose(t, peer(t, g)), "ping failure")
	drained(t, b)

	web := mustDial(t, serveWS(t, b, &member), "/api/terminal?resource=db")
	gw = peer(t, g)
	go func() { _, _, _ = web.Read(context.Background()) }() // answers pings
	code, reason := closed(t, mustSSH(t, srv, uuid.New()))
	assert.Equal(t, [2]any{websocket.StatusCode(4008), ReasonLimit}, [2]any{code, reason}, "a web terminal holds the only slot")
	assert.EqualValues(t, 1, streamsOf(t, b, "web"))
	require.NoError(t, gw.Close(ReasonClosed))
	drained(t, b)
}
