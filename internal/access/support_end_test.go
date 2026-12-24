package access_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// nameSupport binds the person of support to the resource, as the owner.
func (e supportEnv) nameSupport() error {
	_, err := e.svc.Create(as(e.f, e.f.OwnerID), e.f.OrgID, access.CreateInput{SubjectType: "user", SubjectID: e.support, ResourceID: &e.f.ResourceID})
	return err
}

// ofSupport counts what e.support has: approvals, grants, bindings and teams.
func (e supportEnv) ofSupport(t *testing.T) (n [4]int) {
	t.Helper()
	require.NoError(t, e.pool.QueryRow(bg, `SELECT (SELECT count(*) FROM approval WHERE requester_user_id = $1),
		(SELECT count(*) FROM access_grant WHERE user_id = $1), (SELECT count(*) FROM access_binding WHERE subject_id = $1),
		(SELECT count(*) FROM team_member WHERE user_id = $1)`, e.support).Scan(&n[0], &n[1], &n[2], &n[3]))
	return n
}

// TestSupportReuseEndsWithAccess: an approved query is used again in the same access. The
// next access of the same person starts with nothing: the same query waits for a person
// again, and no approval, grant, binding or team is left.
func TestSupportReuseEndsWithAccess(t *testing.T) {
	e := newSupportEnv(t)
	asType(t, e.pool, e.f.ResourceID, "mysql")
	first, a := e.commandOf(t, e.support), e.access(t, e.support)
	for _, id := range []uuid.UUID{first.ID, a.ID} {
		_, err := e.svc.Decide(bg, e.as(e.f.OwnerID), id, true, "")
		require.NoError(t, err)
	}
	assert.Equal(t, first.ID, e.commandOf(t, e.support).ID, "the same access")
	require.NoError(t, e.nameSupport())
	dbtest.Team(t, e.pool, e.f.OrgID, e.support)
	require.Equal(t, [4]int{2, 1, 1, 1}, e.ofSupport(t))
	others := e.access(t, e.f.MemberID)

	e.end(t)
	e.again(t)
	assert.Zero(t, e.ofSupport(t))
	again := e.commandOf(t, e.support)
	assert.NotEqual(t, first.ID, again.ID)
	assert.Equal(t, access.StatusPending, again.Status)
	assert.Equal(t, access.StatusPending, status(t, e.pool, others.ID), "the request of a member stays")
}

// TestSupportListsAfterEnd: the lists of the organization have the login of support while the
// access runs. Afterwards they have no row of it, so none without a name; the rows of others
// stay.
func TestSupportListsAfterEnd(t *testing.T) {
	e := newSupportEnv(t)
	for _, user := range []uuid.UUID{e.support, e.f.MemberID} {
		_, err := e.svc.Decide(bg, e.as(e.f.OwnerID), e.access(t, user).ID, true, "")
		require.NoError(t, err)
		e.run(t, user)
	}
	require.NoError(t, e.nameSupport())
	names := func() (out []string) {
		requests, _, err := e.svc.ListRequests(bg, e.as(e.f.OwnerID), access.RequestFilter{Scope: access.ScopeAll})
		require.NoError(t, err)
		for _, r := range requests {
			out = append(out, r.RequesterLogin)
			for _, v := range r.Votes {
				out = append(out, v.Login)
			}
		}
		grants, err := e.svc.ListGrants(bg, e.as(e.f.OwnerID), access.GrantFilter{})
		require.NoError(t, err)
		for _, g := range grants {
			out = append(out, g.UserLogin)
		}
		items, err := e.svc.Items(bg, e.f.OrgID, sdk.AccessScope{})
		require.NoError(t, err)
		for _, i := range items {
			out = append(out, i.SubjectName)
		}
		return out
	}
	var login, member string
	require.NoError(t, e.pool.QueryRow(bg, "SELECT (SELECT login FROM users WHERE id = $1), (SELECT login FROM users WHERE id = $2)",
		e.support, e.f.MemberID).Scan(&login, &member))
	assert.Contains(t, names(), login)
	assert.NotContains(t, names(), "")
	e.expire(t)
	assert.Contains(t, names(), login, "expired, the row is still there")
	e.end(t)
	after := names()
	assert.NotContains(t, after, login)
	assert.NotContains(t, after, "")
	assert.Contains(t, after, member)
}

// TestSupportBindingMeetsEnd: a binding to the person that is created while the access ends
// does not outlive it, whichever commits first.
func TestSupportBindingMeetsEnd(t *testing.T) {
	const member = "SELECT FROM membership WHERE user_id = $1 FOR UPDATE"
	t.Run("the end first", func(t *testing.T) {
		e := newSupportEnv(t)
		ended, bound := dbtest.InOrder(t, e.pool, e.endNow, e.nameSupport, member, e.support)
		require.NoError(t, ended)
		require.ErrorContains(t, bound, "subject is not in organization")
		assert.Zero(t, e.ofSupport(t))
	})
	t.Run("the binding first", func(t *testing.T) {
		e := newSupportEnv(t)
		// The binding stops after its insert: its event waits for the lock on the table.
		tx, err := e.pool.Begin(bg)
		require.NoError(t, err)
		defer tx.Rollback(bg) //nolint:errcheck // a no-op after Commit
		_, err = tx.Exec(bg, "LOCK TABLE audit_event IN SHARE MODE")
		require.NoError(t, err)
		bound, ended := make(chan error, 1), make(chan error, 1)
		go func() { bound <- e.nameSupport() }()
		e.waiting(t, 1)
		go func() { ended <- e.endNow() }()
		e.waiting(t, 2)
		require.NoError(t, tx.Commit(bg))
		require.NoError(t, <-bound)
		require.NoError(t, <-ended)
		assert.Zero(t, e.ofSupport(t))
		e.again(t)
		assert.Zero(t, e.ofSupport(t), "the next access has no binding")
	})
}

// waiting returns once n transactions wait for a lock.
func (e supportEnv) waiting(t *testing.T, n int) {
	t.Helper()
	login := dbtest.LoginPool(t, e.pool)
	require.Eventually(t, func() bool {
		var got int
		err := login.QueryRow(bg, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&got)
		return err == nil && got == n
	}, 30*time.Second, 10*time.Millisecond)
}

// TestBindingLocksOrganizationFirst: a new binding that waits for the membership has locked
// the organization already, the order of every change of the state.
func TestBindingLocksOrganizationFirst(t *testing.T) {
	e := newSupportEnv(t)
	organization := func() error {
		_, err := e.pool.Exec(bg, "SELECT FROM organization WHERE id = $1 FOR UPDATE NOWAIT", e.f.OrgID)
		return err
	}
	require.NoError(t, organization(), "nobody has it before")
	tx, err := e.pool.Begin(bg)
	require.NoError(t, err)
	defer tx.Rollback(bg) //nolint:errcheck // a no-op after Commit
	_, err = tx.Exec(bg, "SELECT FROM membership WHERE user_id = $1 FOR UPDATE", e.support)
	require.NoError(t, err)
	bound := make(chan error, 1)
	go func() { bound <- e.nameSupport() }()
	e.waiting(t, 1)
	var held *pgconn.PgError
	require.ErrorAs(t, organization(), &held)
	assert.Equal(t, "55P03", held.Code)
	require.NoError(t, tx.Commit(bg))
	require.NoError(t, <-bound)
}
