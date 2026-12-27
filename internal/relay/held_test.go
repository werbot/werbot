package relay

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
)

const heldText = "the operator has not confirmed this"

// heldRig is a running replica with a gateway, which is held while held is set.
func heldRig(t *testing.T) (l *limitRig, held *atomic.Bool) {
	t.Helper()
	l, held = newLimitRig(t, 0), new(atomic.Bool)
	l.r.cfg.Held = func() string {
		if held.Load() {
			return heldText
		}
		return ""
	}
	return l, held
}

// Before the upgrade a held server answers 503 with its text and takes no place: neither
// one of the organization nor one of the person, and it asks for no ticket.
func TestRelayHeld(t *testing.T) {
	l, held := heldRig(t)
	pool := uuid.New()
	srv := serveSSH(t, l.r, &cli)
	anonymous := serveSSH(t, l.r, nil)

	held.Store(true)
	l.admit.Store(new(admitFunc(func(context.Context) (int64, error) {
		t.Error("a place of the organization is asked for")
		return 0, nil
	})))
	got := refusedSSH(t, srv, pool.String())
	assert.Equal(t, http.StatusServiceUnavailable, got.status)
	assert.Equal(t, heldText+"\n", got.body)
	assert.Equal(t, got, refusedSSH(t, srv, uuid.NewString()), "the same answer for every pool")
	assert.Equal(t, http.StatusUnauthorized, refusedSSH(t, anonymous, pool.String()).status, "a login comes first")
	assert.Empty(t, l.spy.list())
	assert.Zero(t, streams(t, l.r))
	assert.EqualValues(t, 2, rejected(t, l.r, "held"))

	held.Store(false)
	l.admit.Store(nil)
	l.open(t, &cli).works(t)
}

// A web terminal, a live view and a moderator close with their own reason at once, and an
// agent on this server gets the text as the error.
func TestTerminalHeldReason(t *testing.T) {
	l, held := heldRig(t)
	srv := serveWS(t, l.r, &member)
	held.Store(true)
	for _, path := range []string{"/api/terminal?resource=srv", "/api/sessions/" + uuid.NewString() + "/live",
		"/api/sessions/" + uuid.NewString() + "/moderate?ticket=" + uuid.NewString()} {
		code, reason := closed(t, mustDial(t, srv, path))
		assert.Equal(t, websocket.StatusInternalError, code, path)
		assert.Equal(t, "installation_unconfirmed", reason, path)
	}
	_, err := l.r.Exec(t.Context(), member, "srv", "id", nil)
	require.EqualError(t, err, heldText)
	require.ErrorIs(t, err, apperr.ErrUnavailable)
	_, err = l.r.Stream(t.Context(), member, "db", "")
	require.EqualError(t, err, heldText)
	assert.Empty(t, l.spy.list(), "no ticket")
	assert.Zero(t, streams(t, l.r))

	held.Store(false)
	c := mustDial(t, srv, "/api/terminal?resource=srv")
	send(t, c, websocket.MessageBinary, "hello")
	assert.Equal(t, "hello", readData(t, peer(t, l.g)))
}
