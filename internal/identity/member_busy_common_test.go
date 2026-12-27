package identity

// Common test of F1p and F1p-busy, for the composition: copy it to
// internal/identity/member_busy_common_test.go. It holds the queue of the support access
// (support_end_queue(org, person), migration 00867), not a row, and sets no timeout of its
// own: the bound is that of the migration.

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// commonStand is ann, a member at home who has support access to accesses other
// organizations, and an LDAP provider that reports her as inactive.
type commonStand struct {
	busyStand
	requests []uuid.UUID
}

func newCommonStand(t *testing.T, accesses int) commonStand {
	t.Helper()
	pool, _ := dbtest.New(t)
	app, err := pgxpool.NewWithConfig(t.Context(), pool.Config()) // its own, to count the tries
	require.NoError(t, err)
	t.Cleanup(app.Close)
	connectors := NewConnectors()
	s := commonStand{busyStand: busyStand{svc: New(app, nil, Config{Connectors: connectors}), app: app, sys: dbtest.SystemPool(t, pool),
		a: dbtest.NewFullTenant(t, pool, "a"), b: dbtest.NewFullTenant(t, pool, "b")}}
	s.bob = s.a.Member
	s.owner = principal.With(t.Context(), principal.Principal{UserID: s.a.Owner, OrgID: s.a.ID, Role: principal.RoleOwner})
	s.svc.SetDeprovisionDeps((&fakeDeps{}).deps())
	for range accesses {
		s.requests = append(s.requests, dbtest.SupportBy(t, pool, s.bob))
	}
	c := &fakeConnector{kind: "ldap", recheck: answer(sdk.RecheckResult{Active: false}, nil)}
	c.link = sdk.ExternalLink{Ref: IdPRef{OrgID: s.a.ID, IdPID: uuid.New()}, UserID: s.bob, Subject: "ann"}
	c.links = []sdk.ExternalLink{c.link}
	require.NoError(t, connectors.Add(releasingConnector{c}))
	return s
}

// holdQueue stands alone in the queue of the last access of the person, as somebody who
// ends it.
func (s commonStand) holdQueue(t *testing.T) pgx.Tx {
	t.Helper()
	tx, err := s.sys.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	_, err = tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock(support_end_queue(org_id, $1)) FROM (SELECT org_id FROM membership
		WHERE user_id = $1 AND support_request_id IS NOT NULL ORDER BY org_id DESC LIMIT 1) last`, s.bob)
	require.NoError(t, err)
	return tx
}

func (s commonStand) open(t *testing.T) (n int) {
	t.Helper()
	for _, r := range s.requests {
		if dbtest.SupportState(t, s.sys, r) == "open" {
			n++
		}
	}
	return n
}

// TestCommonBusyAtHome: the person is removed or disabled at home while the queue of one of
// the accesses is held. All the time: three tries, an answer within 10 s and nothing
// changed, at home, in B or in an access; the same call gets through later. During the
// first try only: it gets through.
func TestCommonBusyAtHome(t *testing.T) {
	for name, c := range map[string]struct {
		run     func(s commonStand) error
		refusal error
		event   string
		steps   int64 // transactions, when nobody is in the way
	}{
		"remove":  {func(s commonStand) error { return s.svc.RemoveMember(s.owner, s.bob) }, errNotRemoved, "member.remove", 2},
		"disable": {func(s commonStand) error { return s.svc.RecheckConnectors(context.Background(), time.Hour, 10) }, ErrNotSignedOut, "member.deprovision", 1},
	} {
		events := func(t *testing.T, s commonStand) int {
			return count(t, s.sys, "SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = $2", s.a.ID, c.event)
		}
		for _, accesses := range []int{1, 2} {
			names := map[int]string{1: ", one access", 2: ", two accesses"}
			t.Run(name+names[accesses]+", held all the time", func(t *testing.T) {
				s := newCommonStand(t, accesses)
				home, b := s.rows(t, s.a.ID), s.rows(t, s.b.ID)
				held := s.holdQueue(t)
				before, start := s.app.Stat().AcquireCount(), time.Now()
				require.ErrorIs(t, c.run(s), c.refusal)
				assert.LessOrEqual(t, time.Since(start), 10*time.Second)
				assert.EqualValues(t, 3, s.app.Stat().AcquireCount()-before, "tries")
				assert.Equal(t, home, s.rows(t, s.a.ID))
				assert.Equal(t, b, s.rows(t, s.b.ID))
				assert.Equal(t, accesses, s.open(t), "the accesses go on")

				require.NoError(t, held.Rollback(t.Context()))
				require.NoError(t, c.run(s), "control: the same call later")
				assert.Equal(t, 1, events(t, s))
				assert.Zero(t, s.open(t), "the accesses are over")
			})
			t.Run(name+names[accesses]+", held during the first try", func(t *testing.T) {
				s := newCommonStand(t, accesses)
				held := s.holdQueue(t)
				before := s.app.Stat().AcquireCount()
				done := make(chan error, 1)
				go func() { done <- c.run(s) }()
				require.Eventually(t, func() bool { return s.app.Stat().AcquireCount()-before == 2 }, 10*time.Second, 5*time.Millisecond, "a second try")
				require.NoError(t, held.Rollback(t.Context()))
				require.NoError(t, <-done)
				assert.Equal(t, c.steps+1, s.app.Stat().AcquireCount()-before, "one try more than steps")
				assert.Equal(t, 1, events(t, s))
				assert.Zero(t, s.open(t))
			})
		}
	}
}
