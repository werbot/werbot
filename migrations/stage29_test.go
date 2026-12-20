package migrations_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	accessdbq "github.com/werbot/werbot/internal/access/dbq"
	agenticdbq "github.com/werbot/werbot/internal/agentic/dbq"
	auditdbq "github.com/werbot/werbot/internal/audit/dbq"
	inventorydbq "github.com/werbot/werbot/internal/inventory/dbq"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	systemdbq "github.com/werbot/werbot/internal/system/dbq"
)

// TestMigration00500: membership gains disabled_at and disabled_reason, set
// together or not at all; disabling notifies werbot_org_changed; down drops
// both columns and up adds them again.
func TestMigration00500(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	const cols = `SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'membership' AND column_name IN ('disabled_at', 'disabled_reason') AND is_nullable = 'YES'`
	assert.Equal(t, 2, count22(t, pool, cols))
	assert.Equal(t, 4, count22(t, pool, "SELECT count(*) FROM membership WHERE disabled_at IS NULL AND disabled_reason IS NULL"))

	for _, q := range []string{
		"UPDATE membership SET disabled_at = now() WHERE user_id = $1",
		"UPDATE membership SET disabled_reason = 'scim' WHERE user_id = $1",
	} {
		_, err := pool.Exec(ctx, q, f.MemberID)
		require.ErrorContains(t, err, "membership_disabled_reason")
	}

	conn, err := pool.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(ctx, "LISTEN werbot_org_changed")
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", f.MemberID)
	require.NoError(t, err)
	wctx, cancel := context.WithTimeout(ctx, time.Second)
	n, err := conn.Conn().WaitForNotification(wctx)
	cancel()
	require.NoError(t, err)
	assert.Equal(t, f.OrgID.String(), n.Payload)

	pr := provider22(t, owner)
	_, err = pr.DownTo(ctx, 480)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, cols))
	_, err = pr.Up(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, count22(t, pool, cols))
}

// TestPeopleQueriesSkipDisabled: every query that picks people to mail or
// to approve returns an enabled member and never a disabled one.
func TestPeopleQueriesSkipDisabled(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	owner2 := dbtest.User(t, pool, f.OrgID, principal.RoleOwner)
	email := func(id uuid.UUID) (e string) {
		require.NoError(t, sys.QueryRow(ctx, "SELECT email FROM users WHERE id = $1", id).Scan(&e))
		return e
	}
	_, err := sys.Exec(ctx, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id IN ($1, $2)", owner2, f.MemberID)
	require.NoError(t, err)
	on, off := []string{email(f.OwnerID), email(f.AdminID)}, []string{email(owner2), email(f.MemberID)}

	owners, err := systemdbq.New(sys).LicenseMailEmails(ctx) // no instance admin: the owners
	require.NoError(t, err)
	sinks, err := auditdbq.New(sys).SinkManagerEmails(ctx, f.OrgID)
	require.NoError(t, err)
	hosts, err := inventorydbq.New(sys).OrgManagerEmails(ctx, f.OrgID)
	require.NoError(t, err)
	alertRows, err := agenticdbq.New(sys).AlertRecipients(ctx, agenticdbq.AlertRecipientsParams{OrgID: f.OrgID, SponsorUserID: f.MemberID})
	require.NoError(t, err)
	var alerts []string
	for _, r := range alertRows {
		alerts = append(alerts, r.Email)
	}
	rows, err := accessdbq.New(sys).ListMembers(ctx, f.OrgID)
	require.NoError(t, err)
	var approvers []string
	for _, r := range rows {
		approvers = append(approvers, r.Email)
	}

	assert.Equal(t, []string{email(f.OwnerID)}, owners)
	for name, got := range map[string][]string{"sinks": sinks, "hosts": hosts, "alerts": alerts, "approvers": approvers} {
		assert.Subset(t, got, on, name)
		for _, e := range off {
			assert.NotContains(t, got, e, name)
		}
	}
}
