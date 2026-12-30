package audit_test

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
)

func (e *orgEnv) setState(t *testing.T, org uuid.UUID, state string) {
	t.Helper()
	e.exec(t, "UPDATE organization SET state = $2, purge_after = CASE $2 WHEN 'pending_deletion' THEN now() + interval '30 days' END WHERE id = $1", org, state)
}

// TestAuditRetentionPendingDeletion: an organization that is to be deleted keeps
// every event, because its owner can bring it back; then its plan deletes them.
// A suspended one goes on losing them, and so does another organization.
func TestAuditRetentionPendingDeletion(t *testing.T) {
	e := newOrgEnv(t)
	e.plans.days[e.a], e.plans.days[e.b] = 30, 30
	e.events(t, e.a, 90, 31, 5)
	e.events(t, e.b, 90, 31, 5)
	e.setState(t, e.a, "pending_deletion")
	e.runOrgs(t, 0)
	e.left(t, e.a, 90, 31, 5)
	e.left(t, e.b, 5)
	require.Zero(t, e.gapCount(t, e.a))

	e.setState(t, e.a, "suspended")
	e.runOrgs(t, 0)
	e.left(t, e.a, 5)
}

// TestAuditRetentionDeletionDuringRun: a deletion that commits while a day is
// being deleted brings the day back.
func TestAuditRetentionDeletionDuringRun(t *testing.T) {
	e := newOrgEnv(t)
	e.events(t, e.a, 60, 5)
	asked := false
	keep := func(context.Context, uuid.UUID) (func(context.Context, pgx.Tx, time.Duration) (time.Duration, error), error) {
		return func(ctx context.Context, tx pgx.Tx, _ time.Duration) (time.Duration, error) {
			var old int
			err := tx.QueryRow(ctx, "SELECT count(*) FROM audit_event WHERE org_id = $1 AND created_at < $2", e.a, e.ago(30)).Scan(&old)
			if err == nil && old == 0 && !asked { // the DELETE is done
				asked = true
				e.setState(t, e.a, "pending_deletion")
			}
			return 30 * day, err
		}, nil
	}
	require.NoError(t, audit.NewOrgRetention(e.pool, 0, keep, nil, slog.New(slog.DiscardHandler)).Run(t.Context(), e.now))
	require.True(t, asked)
	e.left(t, e.a, 60, 5)
}

// TestAuditRetentionBlocked: a blocked organization keeps every event. Its plan deletes them
// when it is active again.
func TestAuditRetentionBlocked(t *testing.T) {
	e := newOrgEnv(t)
	e.plans.days[e.a], e.plans.days[e.b] = 30, 30
	e.events(t, e.a, 90, 31, 5)
	e.events(t, e.b, 90, 31, 5)
	e.setState(t, e.a, "blocked")
	e.runOrgs(t, 0)
	e.left(t, e.a, 90, 31, 5)
	e.left(t, e.b, 5)
	require.Zero(t, e.gapCount(t, e.a))

	e.setState(t, e.a, "active")
	e.runOrgs(t, 0)
	e.left(t, e.a, 5)
}
