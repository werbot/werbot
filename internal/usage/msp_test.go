package usage_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// TestMSPAdminIsNoUsage: what an admin of the parent does in a child counts nobody active
// there, neither from outside nor during support access; a member of the child counts.
func TestMSPAdminIsNoUsage(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	a, b := dbtest.NewTenant(t, pool, "a"), dbtest.NewTenant(t, pool, "b")
	child, foreign := dbtest.NewChildTenant(t, pool, a.ID, "child"), dbtest.NewChildTenant(t, pool, b.ID, "foreign")
	write := func(actor uuid.UUID) {
		t.Helper()
		require.NoError(t, dbx.System(t.Context(), pool, dbx.ReasonModule, func(tx pgx.Tx) error {
			return auditlog.Write(t.Context(), tx, auditlog.Event{OrgID: &child.ID, ActorUserID: &actor, ActorKind: "user", Action: "org_limit.set",
				TargetType: "organization", TargetID: child.ID.String(), Data: map[string]any{"msp_parent_org_id": a.ID.String()}})
		}))
	}
	count := func(from string, args ...any) (n int) {
		t.Helper()
		require.NoError(t, sys.QueryRow(t.Context(), "SELECT count(*) FROM "+from, args...).Scan(&n))
		return n
	}

	write(a.Admin)
	assert.Zero(t, count("usage_daily"), "no member of the child")

	_, request := dbtest.NewSupport(t, pool, child)
	_, err := sys.Exec(t.Context(), "UPDATE support_access_request SET requested_by = $2 WHERE id = $1", request, a.Admin)
	require.NoError(t, err)
	dbtest.GrantSupport(t, pool, request)
	write(a.Admin)
	assert.Equal(t, 1, count("audit_event WHERE org_id = $1 AND data ->> 'support_request_id' = $2", child.ID, request.String()), "control: marked")
	assert.Zero(t, count("usage_daily"), "a temporary member")

	write(child.Admin)
	assert.Equal(t, 1, count("usage_daily WHERE org_id = $1 AND kind = 'human' AND subject_id = $2", child.ID, child.Admin))
	assert.Equal(t, 1, count("usage_daily"), "nobody in A, B or the child of B")
	assert.Zero(t, count("audit_event WHERE org_id = $1 AND action = 'org_limit.set'", foreign.ID))
}
