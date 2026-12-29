package modules

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk"
)

// besideHook is an approval hook that gets the host.
type besideHook struct {
	h  sdk.Host
	fn func(ctx context.Context, h sdk.Host, a sdk.Approval) error
}

func (k *besideHook) OnCreate(ctx context.Context, _ pgx.Tx, a sdk.Approval) error {
	return k.fn(ctx, k.h, a)
}

// startBeside is a hookRig, whose server has a pool of one connection, with a besideHook
// that every organization has.
func startBeside(t *testing.T) (*hookRig, *besideHook) {
	t.Helper()
	k := &besideHook{}
	r := startHookRig(t, func(r *hookRig, h sdk.Host) {
		k.h = h
		r.acc.AddHook(k, func(context.Context, uuid.UUID) bool { return true })
	})
	t.Cleanup(r.host.Close)
	r.policy(t, r.a, false)
	r.policy(t, r.b, false)
	return r, k
}

// ask is request with a limit, for a request that would wait for ever.
func (r *hookRig) ask(t *testing.T, f dbtest.Fixture) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	_, err := r.acc.CreateRequest(ctx, f.Principal(f.MemberID), access.CreateRequestInput{ResourceID: &f.ResourceID, Duration: time.Hour, Reason: "x"})
	return err
}

func (r *hookRig) configs(t *testing.T, org uuid.UUID) []string {
	t.Helper()
	rows, _ := dbtest.SystemPool(t, r.pool).Query(t.Context(), "SELECT config::text FROM resource WHERE org_id = $1 ORDER BY id", org)
	configs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return configs
}

// TestHookOpensTransactionBeside: a hook of a request, whose transaction has the only
// connection of the server, opens others beside it. They have the role and the settings of
// those of the server, see and change the rows of their organization alone, and stay
// committed when the request is refused after them.
func TestHookOpensTransactionBeside(t *testing.T) {
	r, k := startBeside(t)
	type session struct{ User, Org, StatementTimeout, JIT string }
	const settings = `SELECT current_user, current_setting('werbot.org_id'), current_setting('statement_timeout'), current_setting('jit')`
	read := func(dst *session) func(pgx.Tx) error {
		return func(tx pgx.Tx) error {
			return tx.QueryRow(t.Context(), settings).Scan(&dst.User, &dst.Org, &dst.StatementTimeout, &dst.JIT)
		}
	}
	var main, beside session
	require.NoError(t, k.h.InOrg(t.Context(), r.a.OrgID, read(&main)))
	assert.Nil(t, r.host.beside.pool, "no pool before a hook needs it")
	before := r.configs(t, r.b.OrgID)
	require.NotEmpty(t, before)

	var changed, seen, ofB int64
	refused := errors.New("refused")
	k.fn = func(ctx context.Context, h sdk.Host, a sdk.Approval) error {
		err := h.InOrg(ctx, a.OrgID, func(tx pgx.Tx) error {
			if err := read(&beside)(tx); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `UPDATE resource SET config = '{"beside": true}'`)
			if err != nil {
				return err
			}
			changed = tag.RowsAffected()
			if tag, err = tx.Exec(ctx, "UPDATE resource SET config = '{}' WHERE org_id = $1", r.b.OrgID); err != nil {
				return err
			}
			ofB = tag.RowsAffected()
			return tx.QueryRow(ctx, "SELECT count(*) FROM resource").Scan(&seen)
		})
		if err != nil {
			return err
		}
		var n int
		if err := h.InOrgReadOnly(ctx, a.OrgID, func(tx pgx.Tx) error { return tx.QueryRow(ctx, "SELECT count(*) FROM resource").Scan(&n) }); err != nil {
			return err
		}
		if err := h.System(ctx, "module:m:test", func(tx pgx.Tx) error { return tx.QueryRow(ctx, "SELECT count(*) FROM organization").Scan(&n) }); err != nil {
			return err
		}
		return connect.NewError(connect.CodeFailedPrecondition, refused)
	}
	require.ErrorIs(t, r.ask(t, r.a), refused)
	assert.Equal(t, main, beside)
	assert.Equal(t, "werbot_app", beside.User)
	own := r.configs(t, r.a.OrgID)
	require.Contains(t, own, `{"beside": true}`, "control: committed without the request")
	assert.EqualValues(t, len(own), changed)
	assert.EqualValues(t, len(own), seen)
	assert.Zero(t, ofB)
	assert.Equal(t, before, r.configs(t, r.b.OrgID))
	require.NoError(t, k.h.InOrg(t.Context(), r.a.OrgID, read(&main)), "outside a hook the pool of the server serves")
	assert.EqualValues(t, besideConns, r.host.beside.pool.Config().MaxConns)
}

// TestHookBesideHangingOnes: while a hook of A waits in its transaction, one of B opens its
// own, and the next one of A waits without a connection. When two organizations wait, a
// third one is told after five seconds to try again. Nobody waits any more after that.
func TestHookBesideHangingOnes(t *testing.T) {
	r, k := startBeside(t)
	c := dbtest.Seed(t, r.pool)
	r.policy(t, c, false)
	cfg := r.pool.Config()
	cfg.MaxConns = 20
	many, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(many.Close)
	r.acc = access.New(many, &dbtest.Mails{}, fixedSettings{}, access.Config{})
	r.acc.AddHook(k, func(context.Context, uuid.UUID) bool { return true })

	hangs := map[uuid.UUID]chan struct{}{r.a.OrgID: make(chan struct{}), r.b.OrgID: make(chan struct{})}
	entered := make(chan uuid.UUID, 10)
	k.fn = func(ctx context.Context, h sdk.Host, a sdk.Approval) error {
		return h.InOrg(ctx, a.OrgID, func(pgx.Tx) error {
			entered <- a.OrgID
			if hang := hangs[a.OrgID]; hang != nil {
				select {
				case <-hang:
				case <-t.Context().Done(): // a failed test must not hang
					return t.Context().Err()
				}
			}
			return nil
		})
	}
	answers := make(chan error, 2)
	go func() { answers <- r.ask(t, r.a) }()
	require.Equal(t, r.a.OrgID, <-entered)
	require.NoError(t, r.ask(t, c), "beside one that hangs")
	require.Equal(t, c.OrgID, <-entered)

	begin := time.Now()
	err = r.ask(t, r.a)
	require.ErrorIs(t, err, dbx.ErrNoPlace, "the second one of A")
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(apperr.ToConnect(err)))
	assert.InDelta(t, 5, time.Since(begin).Seconds(), 2)
	assert.EqualValues(t, 1, r.host.beside.pool.Stat().AcquiredConns(), "only the first one of A has a connection")

	go func() { answers <- r.ask(t, r.b) }()
	require.Equal(t, r.b.OrgID, <-entered)
	require.ErrorIs(t, r.ask(t, c), dbx.ErrNoPlace, "beside two that hang")
	close(hangs[r.a.OrgID])
	require.NoError(t, r.ask(t, c))
	close(hangs[r.b.OrgID])
	require.NoError(t, <-answers)
	require.NoError(t, <-answers)
}

// TestHookBesideChildLimit: the check of the children, which runs as werbot_system, takes the
// place of the organization it is about, so its hooks have one connection with it too.
func TestHookBesideChildLimit(t *testing.T) {
	r, k := startBeside(t)
	var inside error
	k.fn = func(ctx context.Context, h sdk.Host, a sdk.Approval) error {
		check := func(ctx context.Context) error {
			return h.Limits().Check(ctx, a.OrgID, sdk.LimitChildOrganizations)
		}
		if err := check(ctx); err != nil {
			return err
		}
		return h.InOrg(ctx, a.OrgID, func(pgx.Tx) error {
			short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
			defer cancel()
			inside = check(short)
			return nil
		})
	}
	require.NoError(t, r.ask(t, r.a))
	require.ErrorIs(t, inside, context.DeadlineExceeded, "the place is taken")
}
