package app

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// supportOf lets user, who supports nobody in tn yet, into tn for an hour.
func (r *purgeStand) supportOf(t *testing.T, tn dbtest.Tenant, user uuid.UUID) (request uuid.UUID) {
	t.Helper()
	require.NoError(t, r.sys.QueryRow(t.Context(), `INSERT INTO support_access_request (org_id, requested_by, requester_name, requester_email, reason, role, duration, expires_at)
		SELECT $1, id, name, email, 'A session does not start', 'admin', '1 hour', now() + interval '1 hour' FROM users WHERE id = $2 RETURNING id`, tn.ID, user).Scan(&request))
	dbtest.GrantSupport(t, r.pool, request)
	return request
}

// TestPurgeWithOpenSupport: rows that a deletion does not leave, as from a copy of the
// database, do not stand in the way of a purge: a temporary membership in A and a request
// that waits go with A, nothing hinders the server, and the same person keeps the access
// to B. Every other row is as before.
func TestPurgeWithOpenSupport(t *testing.T) {
	t.Parallel()
	r := newPurgeStand(t)
	staff, active := dbtest.NewSupport(t, r.pool, r.a)
	dbtest.GrantSupport(t, r.pool, active)
	r.exec(t, `INSERT INTO user_session (token_hash, user_id, org_id, expires_at) VALUES ('\x01', $1, $2, now() + interval '1 hour')`, staff, r.a.ID)
	_, pending := dbtest.NewSupport(t, r.pool, r.a)
	inB := r.supportOf(t, r.b, staff)
	_, err := r.d.Identity.Membership(t.Context(), r.a.ID, staff)
	require.NoError(t, err, "control")
	of := []uuid.UUID{r.a.ID, r.a.Owner, r.a.Admin, r.a.Member}
	before := r.rows(t, of...)

	r.job(t, orglife.PurgeArgs{})
	assert.Equal(t, []string{"organization.purged"}, r.journal(t))
	assert.Zero(t, r.count(t, "SELECT count(*) FROM support_access_request WHERE id IN ($1, $2)", active, pending))
	assert.Zero(t, r.count(t, "SELECT count(*) FROM membership WHERE support_request_id IN ($1, $2)", active, pending))
	assert.Equal(t, before, r.rows(t, of...))
	assert.Equal(t, 1, r.count(t, "SELECT count(*) FROM membership WHERE support_request_id = $1 AND disabled_at IS NULL AND expires_at > now()", inB))
}

// TestSupportOwnOrgDeleted: the only own organization of a person of support is deleted.
// That takes no membership away yet, so the access to B goes on until its end. The purge
// does, and then B refuses at once: the job closes the request, and the journal of B says
// why without a word of A. The person manages the installation, so the account stays.
func TestSupportOwnOrgDeleted(t *testing.T) {
	t.Parallel()
	r := newPurgeStand(t)
	r.exec(t, "UPDATE organization SET state = 'active', purge_after = NULL WHERE id = $1", r.a.ID)
	staff, request := dbtest.NewSupport(t, r.pool, r.b)
	r.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", r.a.ID, staff)
	dbtest.GrantSupport(t, r.pool, request)
	open := func() error { _, err := r.d.Identity.Membership(t.Context(), r.b.ID, staff); return err }
	status := func() (status string) {
		require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT status FROM support_access_request WHERE id = $1", request).Scan(&status))
		return status
	}
	life := orglife.NewLifecycle(r.pool, r.d.Stores, r.d.registries.Locks.HoldWindows, r.d.Identity.RevokeOrgSessions, r.d.Support, r.d.Logger)

	_, err := life.Delete(t.Context(), principal.Principal{UserID: r.a.Owner, OrgID: r.a.ID, Role: principal.RoleOwner}, r.a.Name)
	require.NoError(t, err)
	require.NoError(t, open())
	r.exec(t, "UPDATE organization SET purge_after = now() WHERE id = $1", r.a.ID)
	r.job(t, orglife.PurgeArgs{})
	require.Equal(t, "organization.purged", r.journal(t)[0])
	require.Error(t, open(), "at once")
	assert.Equal(t, 1, r.count(t, "SELECT count(*) FROM users WHERE id = $1", staff))

	require.NoError(t, r.d.Support.Expire(t.Context()))
	require.Eventually(t, func() bool { return status() == "ended" }, 10*time.Second, 10*time.Millisecond,
		"by this call, or by the job of the server when that has the account just now")
	assert.Equal(t, 1, r.count(t, `SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = 'support_access.end' AND target_id = $2
		AND data->>'reason' = 'requester_removed'`, r.b.ID, request.String()))
	for _, row := range r.rows(t)["audit_event"] {
		if strings.Contains(row, r.b.ID.String()) {
			assert.NotContains(t, row, r.a.ID.String())
		}
	}
}
