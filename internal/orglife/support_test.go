package orglife

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestExportSupportRequests: an export names who had access and why, and has no
// address of the support, also while an access goes on: a temporary member is not in
// the file of the members.
func TestExportSupportRequests(t *testing.T) {
	t.Parallel()
	r := newExportRig(t, "")
	requester, request := dbtest.NewSupport(t, r.pool, r.a)
	dbtest.GrantSupport(t, r.pool, request)
	_, waiting := dbtest.NewSupport(t, r.pool, r.a)
	_, ofB := dbtest.NewSupport(t, r.pool, r.b)
	r.exec(t, "INSERT INTO session (org_id, user_id, client_ip, support_request_id) VALUES ($1, $2, '10.0.0.1', $3)",
		r.a.ID, requester, request)
	before := r.dump(t, r.b.ID)

	files := r.export(t, r.a.ID)
	requests := rows(t, files["tables/support_access_request.ndjson"])
	require.Len(t, requests, 2)
	var ids []any
	for _, row := range requests {
		ids = append(ids, row["id"])
		assert.Equal(t, "Support of "+r.a.Name, row["requester_name"])
		assert.Equal(t, "A session does not start", row["reason"])
		assert.NotContains(t, row, "requester_email")
	}
	assert.ElementsMatch(t, []any{request.String(), waiting.String()}, ids)

	var members []any
	for _, row := range rows(t, files["tables/users.ndjson"]) {
		members = append(members, row["id"])
	}
	assert.ElementsMatch(t, []any{r.a.Owner.String(), r.a.Admin.String(), r.a.Member.String()}, members)
	var sessions []any
	for _, row := range rows(t, files["tables/session.ndjson"]) {
		require.Contains(t, row, "support_request_id")
		sessions = append(sessions, row["support_request_id"])
	}
	assert.ElementsMatch(t, []any{nil, request.String()}, sessions, "a session names the request behind it")
	assert.Contains(t, files["tables/membership.ndjson"], requester.String(), "the membership itself is there, by the id")
	for path, file := range files {
		assert.NotContains(t, file, "@support.example.test", path)
		assert.NotContains(t, file, ofB.String(), path)
	}
	assert.Equal(t, before, r.dump(t, r.b.ID))
}

// TestPurgeSupportRequests: the purge takes the requests of A in every state and the
// temporary membership. The accounts of the support stay, and so does all of B.
func TestPurgeSupportRequests(t *testing.T) {
	t.Parallel()
	r := newRowsRig(t)
	batches, last, err := r.purgeOrder(t)
	require.NoError(t, err)
	assert.Empty(t, last)
	requireOrder(t, batches, "membership", "support_access_request")

	var active []uuid.UUID
	for _, tn := range []dbtest.Tenant{r.a, r.b} {
		requester, request := dbtest.NewSupport(t, r.pool, tn)
		dbtest.GrantSupport(t, r.pool, request)
		dbtest.NewSupport(t, r.pool, tn)
		active = append(active, requester)
	}
	require.Equal(t, 3, r.named(t, r.a.ID)["support_access_request"], "control: ended, active and pending")
	require.Equal(t, 4, r.named(t, r.a.ID)["membership"], "control")
	ofB, others := r.named(t, r.b.ID), r.unnamed(t, r.a.ID.String())

	_, err = PurgeTables(t.Context(), r.pool, r.a.ID)
	require.NoError(t, err)
	r.exec(t, "DELETE FROM organization WHERE id = $1", r.a.ID)
	assert.Empty(t, r.named(t, r.a.ID))
	assert.Equal(t, others, r.unnamed(t, ""), "no row names A, and all others are there")
	assert.Equal(t, ofB, r.named(t, r.b.ID))
	assert.Equal(t, 1, one[int](t, r, "SELECT count(*) FROM users WHERE id = $1", active[0]))
}

// TestPurgeEndsAccessElsewhere: a member of A who has access to B loses it with the
// purge of A. The account belongs to an instance admin and stays.
func TestPurgeEndsAccessElsewhere(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	requester, request := dbtest.NewSupport(t, r.pool, r.b)
	r.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", r.a.ID, requester)
	dbtest.GrantSupport(t, r.pool, request)
	const reason = "SELECT CASE WHEN expires_at <= now() THEN disabled_reason ELSE 'open' END FROM membership WHERE support_request_id = $1"
	require.Equal(t, "open", one[string](t, r.rig, reason, request), "control")

	require.False(t, r.run(t))
	require.True(t, r.gone(t))
	assert.Equal(t, "requester_removed", one[string](t, r.rig, reason, request))
}

// TestPurgeAccountOfSupport: the purge of A deletes the account of a member of A who
// had access to B before. The request stays in B with the name, and B loses no row.
func TestPurgeAccountOfSupport(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	requester, request := dbtest.NewSupport(t, r.pool, r.b)
	dbtest.GrantSupport(t, r.pool, request)
	r.exec(t, "DELETE FROM membership WHERE support_request_id = $1", request)
	r.exec(t, "UPDATE support_access_request SET status = 'ended' WHERE id = $1", request)
	r.exec(t, "UPDATE users SET instance_admin = false WHERE id = $1", requester)
	r.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", r.a.ID, requester)
	const row = "SELECT concat_ws('|', requested_by, requester_name, requester_email, status) FROM support_access_request WHERE id = $1"
	require.Contains(t, one[string](t, r.rig, row, request), requester.String(), "control")
	ofB := r.rig.named(t, r.b.ID)

	require.False(t, r.run(t))
	require.True(t, r.gone(t))
	assert.Contains(t, r.named, requester)
	assert.Zero(t, one[int](t, r.rig, "SELECT count(*) FROM users WHERE id = $1", requester))
	assert.Equal(t, "Support of "+r.b.Name+"||ended", one[string](t, r.rig, row, request))
	assert.Equal(t, ofB, r.rig.named(t, r.b.ID))
}
