package access_test

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// marked is p with the mark that the sign-in gives to a principal of support.
func marked(p principal.Principal) principal.Principal {
	p.SupportRequestID = new(uuid.New())
	return p
}

// TestSupportAskLimit: past SupportAsksPerMinute access requests in a minute the next one of
// a person of support, by hand or by an agent, is refused: no request, no event, no mail and
// nothing in the channels. Another person of support and a regular member still ask, and what
// is refused for its form costs nothing. The count is over before the transaction of the
// request begins, so that a refused one locks nothing: both get by with one connection.
func TestSupportAskLimit(t *testing.T) {
	e := newSupportEnv(t)
	setPolicy(t, e.pool, e.policy, "requesters = '"+everybody+"'")
	dbtest.OneRateWindow(t, e.pool)
	cfg := e.app.Config()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(bg, cfg)
	require.NoError(t, err)
	t.Cleanup(one.Close)
	e.svc = e.newService(one)
	h := access.NewAccessRequestHandler(e.svc)
	ctx, cancel := context.WithTimeout(bg, time.Minute)
	defer cancel()
	asks := func(p principal.Principal, reason string) error {
		_, err := h.CreateRequest(principal.With(ctx, p), connect.NewRequest(&werbotv1.CreateRequestRequest{ResourceId: e.f.ResourceID.String(), Reason: reason}))
		return err
	}
	person, agent := marked(e.as(e.support)), marked(e.run(t, e.support))

	for range access.SupportAsksPerMinute + 1 {
		require.NoError(t, asks(e.f.Principal(e.f.MemberID), "x"), "a regular member")
		require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(asks(person, string(make([]rune, 1025)))))
	}
	for i := range access.SupportAsksPerMinute {
		require.NoError(t, asks([]principal.Principal{person, agent}[i%2], "x"), "request %d", i+1)
	}
	require.Equal(t, access.SupportAsksPerMinute, e.pendingOf(t, e.support))
	e.ch.take()
	for who, p := range map[string]principal.Principal{"person": person, "agent": agent} {
		e.refused(t, apperr.ErrResourceExhausted.Error(), func() error { return asks(p, "x") })
		assert.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(asks(p, "x")), who)
		assert.Empty(t, e.ch.take(), who)
	}

	require.NoError(t, asks(marked(e.f.Principal(e.newSupport(t))), "x"), "another person of support")
	require.NoError(t, asks(e.f.Principal(e.f.MemberID), "x"), "a regular member")
}

// TestSupportAskLimitStoreError: when the count fails, support does not ask.
func TestSupportAskLimitStoreError(t *testing.T) {
	e := newSupportEnv(t)
	_, err := e.ask(marked(e.as(e.support)), false)
	require.NoError(t, err)
	_, err = dbtest.OwnerPool(t, e.pool).Exec(bg, "DROP TABLE rate_limit")
	require.NoError(t, err)
	e.refused(t, "rate_limit", func() error { _, err := e.ask(marked(e.as(e.support)), false); return err })
}
