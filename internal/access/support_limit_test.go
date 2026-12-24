package access_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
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

// TestSupportAsksOneWithHooks: while a hook of a module has an access request of a person of
// support, the next one of the person, also by an agent or to another organization, is
// refused at once and takes no connection. Others still ask, and so does the person where no
// hook runs. The place is free again however the first one ends.
func TestSupportAsksOneWithHooks(t *testing.T) {
	e := newSupportEnv(t)
	setPolicy(t, e.pool, e.policy, "requesters = '"+everybody+"'")
	cfg := e.app.Config()
	cfg.MaxConns = 2
	pool, err := pgxpool.NewWithConfig(bg, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	e.svc = e.newService(pool)
	h, active := hookOn(e.svc)
	person, agent := marked(e.as(e.support)), marked(e.run(t, e.support))
	elsewhere := person
	elsewhere.OrgID = uuid.New()
	ask := func(p principal.Principal) error {
		ctx, cancel := context.WithTimeout(bg, 10*time.Second)
		defer cancel()
		_, err := e.svc.CreateRequest(ctx, p, access.CreateRequestInput{ResourceID: &e.f.ResourceID, Reason: "x"})
		return err
	}

	for name, end := range map[string]func(cancel func()) error{
		"created":  func(func()) error { return nil },
		"error":    func(func()) error { return errors.New("boom") },
		"panic":    func(func()) error { panic("hook") },
		"canceled": func(cancel func()) error { cancel(); return context.Canceled },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(bg)
			defer cancel()
			entered, released, first := make(chan struct{}, 2), make(chan struct{}), make(chan error, 1)
			release := sync.OnceFunc(func() { close(released) })
			defer release()
			h.set(func(_ context.Context, _ pgx.Tx, a sdk.Approval) error {
				if a.RequesterUserID != e.support {
					return nil
				}
				entered <- struct{}{}
				<-released
				return end(cancel)
			})
			go func() {
				_, err := e.svc.CreateRequest(ctx, person, access.CreateRequestInput{ResourceID: &e.f.ResourceID, Reason: "x"})
				first <- err
			}()
			select {
			case <-entered:
			case err := <-first:
				require.FailNow(t, "the first one is refused", "%v", err)
			}

			last, err := pool.Acquire(bg)
			require.NoError(t, err)
			defer last.Release()
			for who, p := range map[string]principal.Principal{"person": person, "agent": agent, "another organization": elsewhere} {
				err := ask(p)
				require.ErrorIs(t, err, apperr.ErrResourceExhausted, who)
				require.ErrorContains(t, err, "another request of yours is still being created, try again", who)
			}
			last.Release()
			require.NoError(t, ask(e.f.Principal(e.f.MemberID)), "a regular member")
			require.NoError(t, ask(marked(e.f.Principal(e.newSupport(t)))), "another person of support")
			active.Store(false)
			require.NoError(t, ask(person), "no hook runs")
			active.Store(true)

			release()
			assert.Equal(t, name == "created", <-first == nil)
			h.set(nil)
			require.NoError(t, ask(person), "the place is free")
		})
	}
}
