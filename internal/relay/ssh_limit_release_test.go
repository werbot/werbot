package relay

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// get requests a relay of cli without an upgrade and returns the status.
func (l *limitRig) get(ctx context.Context, t *testing.T) (int, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, serveSSH(t, l.r, &cli).URL+"/v1/ssh/"+uuid.NewString(), http.NoBody)
	require.NoError(t, err)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	return res.StatusCode, res.Body.Close()
}

// taken is a hook of hookTickets that expects a place to be taken by then and
// goes on with end.
func (l *limitRig) taken(t *testing.T, end func(ctx context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error {
		assert.EqualValues(t, 1, l.live(), "the place is taken by then")
		return end(ctx)
	}
}

// TestRelayLimitReleased: the place comes back on every way out of the
// handler: after three of each the full number, two, opens again.
func TestRelayLimitReleased(t *testing.T) {
	fails := func(context.Context) error { return errors.New("broken") }
	panics := func(context.Context) error { panic(http.ErrAbortHandler) }
	for name, leave := range map[string]func(t *testing.T, l *limitRig){
		"gateway ends it": func(t *testing.T, l *limitRig) { l.open(t, &cli).end(t) },
		"client leaves": func(t *testing.T, l *limitRig) {
			require.NoError(t, l.open(t, &cli).ws.Close(websocket.StatusNormalClosure, ""))
		},
		"connection lost": func(t *testing.T, l *limitRig) { require.NoError(t, l.open(t, &cli).ws.CloseNow()) },
		"unknown pool": func(t *testing.T, l *limitRig) {
			l.spy.pool = uuid.New()
			assert.Equal(t, http.StatusNotFound, refusedSSH(t, serveSSH(t, l.r, &cli), uuid.NewString()).status)
			l.spy.pool = uuid.Nil
		},
		"pool check fails": func(t *testing.T, l *limitRig) {
			l.tickets.check = l.taken(t, fails)
			assert.Equal(t, http.StatusServiceUnavailable, refusedSSH(t, serveSSH(t, l.r, &cli), uuid.NewString()).status)
		},
		"pool check panics": func(t *testing.T, l *limitRig) {
			l.tickets.check = l.taken(t, panics)
			_, err := l.get(t.Context(), t)
			require.Error(t, err)
		},
		"plan check panics": func(t *testing.T, l *limitRig) {
			l.admit.Store(new(admitFunc(func(ctx context.Context) (int64, error) { return 0, panics(ctx) })))
			_, err := l.get(t.Context(), t)
			require.Error(t, err)
			l.admit.Store(nil)
		},
		"client gone during the check": func(t *testing.T, l *limitRig) {
			ctx, cancel := context.WithCancel(t.Context())
			l.tickets.check = l.taken(t, func(ctx context.Context) error {
				cancel()
				<-ctx.Done()
				return ctx.Err()
			})
			_, err := l.get(ctx, t)
			require.ErrorIs(t, err, context.Canceled)
		},
		"no upgrade": func(t *testing.T, l *limitRig) {
			status, err := l.get(t.Context(), t)
			require.NoError(t, err)
			assert.Equal(t, http.StatusUpgradeRequired, status)
		},
		"ticket refused": func(t *testing.T, l *limitRig) {
			l.tickets.create = l.taken(t, fails)
			closed(t, mustSSH(t, serveSSH(t, l.r, &cli), uuid.New()))
		},
		"gateway does not answer": func(t *testing.T, l *limitRig) {
			l.g.via.Store(nil)
			closed(t, mustSSH(t, serveSSH(t, l.r, &cli), uuid.New()))
			take(t, l.g.ids)
			l.g.via.Store(l.r)
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLimitRig(t, 2)
			for range 3 { // more often than there are places
				leave(t, l)
				l.waitLive(t, 0)
				l.tickets.check, l.tickets.create = nil, nil
			}
			l.wantFree(t)
		})
	}
}

// TestRelayLimitReleasedOnShutdown: the shutdown of the replica ends the
// relays, one that waits for its gateway too, and every place comes back.
func TestRelayLimitReleasedOnShutdown(t *testing.T) {
	l := newLimitRig(t, 3)
	first, second := l.open(t, &cli), l.open(t, &cli)
	l.g.via.Store(nil)
	waiting := mustSSH(t, serveSSH(t, l.r, &cli), uuid.New())
	take(t, l.g.ids)
	l.refused(t) // positive control: all three are taken

	require.NoError(t, l.stop())
	for _, ws := range []*websocket.Conn{first.ws, second.ws, waiting} {
		code, _ := closed(t, ws)
		assert.Equal(t, websocket.StatusInternalError, code)
	}
	l.waitNone(t)
}
