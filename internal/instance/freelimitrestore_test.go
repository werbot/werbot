package instance_test

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/pkg/werbot/werbottest"
	"github.com/werbot/werbot/sdk"
)

// deleted marks org for deletion as its owner by does.
func (s stand) deleted(t *testing.T, org, by uuid.UUID) {
	t.Helper()
	s.exec(t, "UPDATE organization SET state = 'pending_deletion', purge_after = now() + interval '30 days', deleted_by = $2 WHERE id = $1", org, by)
}

// restorer is RestoreOrganization of org by its owner user; the session is made
// at once, the call when the result is run.
func (s stand) restorer(t *testing.T, org, user uuid.UUID) func() error {
	t.Helper()
	hc, ctx := s.ClientAs(t, werbottest.Tenant{ID: org}, user), t.Context()
	return func() error {
		_, err := werbotv1connect.NewOrganizationServiceClient(hc, s.URL).RestoreOrganization(ctx,
			connect.NewRequest(&werbotv1.RestoreOrganizationRequest{}))
		return err
	}
}

func (s stand) restore(t *testing.T, org, user uuid.UUID) error {
	t.Helper()
	return s.restorer(t, org, user)()
}

// notRestored is a restore that the limit refuses and that writes nothing.
func (s stand) notRestored(t *testing.T, org, user uuid.UUID) {
	t.Helper()
	restore := s.restorer(t, org, user)
	events := s.count(t, "audit_event")
	assertCode(t, connect.CodeFailedPrecondition, freeOrgRefusal, restore(), "over the limit")
	assert.Equal(t, 1, s.count(t, "organization WHERE id = $1 AND state = 'pending_deletion'", org), "still being deleted")
	assert.Equal(t, events, s.count(t, "audit_event"), "audit events")
}

// held runs sql in a transaction of its own, which keeps the locks until commit.
func (s stand) held(t *testing.T, sql string, args ...any) pgx.Tx {
	t.Helper()
	tx, err := s.Pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	_, err = tx.Exec(t.Context(), sql, args...)
	require.NoError(t, err)
	return tx
}

// waiting returns when n transactions wait for a lock.
func (s stand) waiting(t *testing.T, n int) {
	t.Helper()
	login := dbtest.LoginPool(t, s.Pool)
	require.Eventually(t, func() bool {
		var waiting int
		err := login.QueryRow(t.Context(), "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'").Scan(&waiting)
		return err == nil && waiting >= n
	}, 10*time.Second, time.Millisecond)
}

// TestFreeOrgLimitRestore: in a cloud the owner of 3 Free organizations
// restores no Free one; a paid one they restore, and another owner is not
// concerned.
func TestFreeOrgLimitRestore(t *testing.T) {
	s := newCloud(t)
	a, hc, owned := s.ownsFree(t, "a", 3)
	s.deleted(t, owned[0], a.Member)
	require.NoError(t, s.restore(t, owned[0], a.Member), "control: with 2 others")

	s.deleted(t, owned[0], a.Member)
	s.setState(t, s.made(t, hc, "Third"), sdk.PlanFree)
	b, _, theirs := s.ownsFree(t, "b", 3)
	s.deleted(t, theirs[0], b.Member)
	before := s.rows(t, theirs[0])
	s.notRestored(t, owned[0], a.Member)
	assert.Equal(t, before, s.rows(t, theirs[0]), "rows of B")
	require.NoError(t, s.restore(t, theirs[0], b.Member), "another owner")

	assertCode(t, connect.CodeFailedPrecondition, "organization is not pending deletion", s.restore(t, owned[1], a.Member),
		"an active one gets the answer of its state")

	s.setState(t, owned[0], sdk.PlanActive)
	require.NoError(t, s.restore(t, owned[0], a.Member), "paid")
}

// TestFreeOrgLimitRestoreUnknownPlan: a plan that cannot be read counts as Free.
func TestFreeOrgLimitRestoreUnknownPlan(t *testing.T) {
	s := cloudStand(t, downPlans{}, sdk.FeatureCloud)
	a := s.NewOrg(t, "a")
	hc := s.ClientAs(t, a, a.Member)
	first := s.made(t, hc, "Unknown")
	s.deleted(t, first, a.Member)
	for range 3 {
		s.made(t, hc, "Unknown")
	}
	s.notRestored(t, first, a.Member)
}

// TestFreeOrgLimitRestoreParallel: of a creation and a restore at once by an
// owner of 2 Free organizations exactly one succeeds.
func TestFreeOrgLimitRestoreParallel(t *testing.T) {
	s := newCloud(t)
	a, hc, owned := s.ownsFree(t, "a", 3)
	s.deleted(t, owned[0], a.Member)
	restore := s.restorer(t, owned[0], a.Member)
	tx := s.held(t, "LOCK TABLE audit_event IN SHARE MODE")

	errs := make(chan error, 2)
	go func() { errs <- restore() }()
	go func() {
		_, err := s.create(t, hc, "Third")
		errs <- err
	}()
	s.waiting(t, 2)
	require.NoError(t, tx.Commit(t.Context()))

	first, second := <-errs, <-errs
	if first != nil {
		first, second = second, first
	}
	require.NoError(t, first)
	assertCode(t, connect.CodeFailedPrecondition, freeOrgRefusal, second, "the other one")
	assert.Equal(t, 3, s.count(t, "membership m JOIN organization o ON o.id = m.org_id WHERE m.user_id = $1 AND m.role = 'owner' AND o.state = 'active'", a.Member))
}

// TestFreeOrgLimitRestoreLocks: a restore locks the account of the owner before
// the organization, as a deletion does.
func TestFreeOrgLimitRestoreLocks(t *testing.T) {
	s := newCloud(t)
	a, _, owned := s.ownsFree(t, "a", 1)
	s.deleted(t, owned[0], a.Member)
	restore := s.restorer(t, owned[0], a.Member)
	tx := s.held(t, "SELECT FROM users WHERE id = $1 FOR NO KEY UPDATE", a.Member)

	done := make(chan error, 1)
	go func() { done <- restore() }()
	s.waiting(t, 1)
	s.exec(t, "SELECT FROM organization WHERE id = $1 FOR NO KEY UPDATE NOWAIT", owned[0])
	require.NoError(t, tx.Commit(t.Context()))
	require.NoError(t, <-done)
}

// TestFreeOrgLimitRestoreDoesNotApply: an instance admin has no limit at a
// restore, while they are one; nor has anybody without a cloud license or a
// plan source.
func TestFreeOrgLimitRestoreDoesNotApply(t *testing.T) {
	adminOverLimit := func(t *testing.T) (stand, uuid.UUID) {
		t.Helper()
		s := newCloud(t)
		var owned []uuid.UUID
		for range 4 {
			owned = append(owned, s.made(t, s.Client, "Admin's"))
			s.setState(t, owned[len(owned)-1], sdk.PlanFree)
		}
		s.deleted(t, owned[0], s.OwnerID)
		return s, owned[0]
	}
	t.Run("instance admin", func(t *testing.T) {
		s, org := adminOverLimit(t)
		require.NoError(t, s.restore(t, org, s.OwnerID))
	})
	t.Run("no instance admin any more", func(t *testing.T) {
		s, org := adminOverLimit(t)
		restore := s.restorer(t, org, s.OwnerID)
		tx := s.held(t, "UPDATE users SET instance_admin = false WHERE id = $1", s.OwnerID)
		done := make(chan error, 1)
		go func() { done <- restore() }()
		s.waiting(t, 1)
		require.NoError(t, tx.Commit(t.Context()))
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(<-done))
		assert.Equal(t, 1, s.count(t, "organization WHERE id = $1 AND state = 'pending_deletion'", org))
	})
	t.Run("no cloud license", func(t *testing.T) {
		s := cloudStand(t, &werbottest.PlanMap{})
		a, hc, owned := s.ownsFree(t, "a", 3)
		s.deleted(t, owned[0], a.Member)
		s.setState(t, s.made(t, hc, "Third"), sdk.PlanFree)
		require.NoError(t, s.restore(t, owned[0], a.Member))
	})
	t.Run("no plan source", func(t *testing.T) {
		s := cloudStand(t, nil, sdk.FeatureCloud)
		a := s.NewOrg(t, "a")
		hc := s.ClientAs(t, a, a.Member)
		first := s.made(t, hc, "Mine")
		s.deleted(t, first, a.Member)
		for range 3 {
			s.made(t, hc, "Mine")
		}
		require.NoError(t, s.restore(t, first, a.Member))
	})
}
