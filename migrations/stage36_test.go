package migrations_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestMigrationStreamTicketModerate: 00640 adds the moderate mode, which
// names a session and no resource; the stage 21 tickets keep working before
// and after it; down deletes moderate tickets and restores the stage 21
// checks under their names.
func TestMigrationStreamTicketModerate(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	sess := f.StartSession(t, pool, f.MemberID)
	run := dbtest.AgentRun(t, pool, f.OrgID, dbtest.Agent(t, pool, f.OrgID, f.MemberID, "a36"), 10, 2)
	pr := provider22(t, owner)
	ticket := func(mode string, session, resource, runID *uuid.UUID, command *string) error {
		_, err := pool.Exec(ctx, `INSERT INTO stream_ticket (org_id, mode, session_id, resource_id, user_id, gateway_instance_id,
			target_server_id, expires_at, agent_run_id, command)
			VALUES ($1, $2, $3, $4, $5, $6, $7, now() + interval '30 seconds', $8, $9)`,
			f.OrgID, mode, session, resource, f.OtherMemberID, f.InstanceID, uuid.New(), runID, command)
		return err
	}
	res, ls := &f.ResourceID, "ls"
	stage21 := func(when string) {
		require.NoError(t, ticket("exec", nil, res, &run, &ls), when)
		require.NoError(t, ticket("stream", nil, res, &run, nil), when)
		require.NoError(t, ticket("web", nil, res, nil, nil), when)
		require.NoError(t, ticket("observe", &sess, nil, nil, nil), when)
	}

	_, err := pr.DownTo(ctx, 620)
	require.NoError(t, err)
	p35 := constraintDefs(t, pool, "stream_ticket")
	stage21("before up")
	violates(t, ticket("moderate", &sess, nil, nil, nil), "23514", "stream_ticket_check")

	_, err = pr.Up(ctx)
	require.NoError(t, err)
	stage21("after up")
	require.NoError(t, ticket("moderate", &sess, nil, nil, nil))
	violates(t, ticket("moderate", nil, res, nil, nil), "23514", "stream_ticket_check")
	violates(t, ticket("moderate", &sess, res, nil, nil), "23514", "stream_ticket_check")
	violates(t, ticket("moderate", &sess, nil, &run, nil), "23514", "stream_ticket_check")
	violates(t, ticket("observe", nil, res, nil, nil), "23514", "stream_ticket_check")
	violates(t, ticket("bogus", nil, nil, nil, nil), "23514", "stream_ticket_mode_check")

	_, err = pr.DownTo(ctx, 620)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, `SELECT count(*) FROM stream_ticket WHERE mode = 'moderate'`), "down deletes moderate tickets")
	assert.Equal(t, 8, count22(t, pool, `SELECT count(*) FROM stream_ticket`), "stage 21 tickets stay")
	assert.Equal(t, p35, constraintDefs(t, pool, "stream_ticket"), "stage 21 checks under their names")
	stage21("after down")
	violates(t, ticket("moderate", &sess, nil, nil, nil), "23514", "stream_ticket_check")

	_, err = pr.Up(ctx)
	require.NoError(t, err)
	require.NoError(t, ticket("moderate", &sess, nil, nil, nil), "up again")
}
