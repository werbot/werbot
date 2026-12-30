package session_test

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/session"
)

// supportSession is a session of a person of support of f, with the name and the request.
func supportSession(t *testing.T, e recEnv) (id, user, request uuid.UUID, name string) {
	t.Helper()
	name = "acme"
	user, request = dbtest.NewSupport(t, e.pool, dbtest.Tenant{ID: e.f.OrgID, Name: name})
	dbtest.GrantSupport(t, e.pool, request)
	id = e.f.StartSession(t, e.pool, user)
	_, err := e.sys.Exec(t.Context(), "UPDATE session SET support_request_id = $2 WHERE id = $1", id, request)
	require.NoError(t, err)
	return id, user, request, "Support of " + name
}

// TestSupportSessionKeepsName: the list of sessions names the person of support by
// the name of the request and has its id, which a member has not, also after the
// access and without the account. An address is never there. B sees nothing of it.
func TestSupportSessionKeepsName(t *testing.T) {
	e := newRecEnv(t)
	b := dbtest.Seed(t, e.pool)
	b.StartSession(t, e.pool, b.MemberID)
	svc := session.New(e.pool)
	id, user, request, name := supportSession(t, e)
	check := func(when string) {
		t.Helper()
		items, _, err := svc.ListSessions(t.Context(), e.f.Principal(e.f.OwnerID), session.ListFilter{})
		require.NoError(t, err)
		require.Len(t, items, 2, when)
		for _, s := range items {
			if s.ID == id {
				assert.Equal(t, name, s.UserLogin, when)
				assert.Equal(t, &request, s.SupportRequestID, when)
			} else {
				assert.NotEmpty(t, s.UserLogin, "a member")
				assert.NotEqual(t, name, s.UserLogin, "a member")
				assert.Nil(t, s.SupportRequestID, "a member")
			}
		}
		one, err := svc.GetSession(t.Context(), e.f.Principal(e.f.OwnerID), id)
		require.NoError(t, err)
		assert.Equal(t, name, one.UserLogin, when)
		assert.Equal(t, &request, one.SupportRequestID, when)
		items, _, err = svc.ListSessions(t.Context(), b.Principal(b.OwnerID), session.ListFilter{})
		require.NoError(t, err)
		require.Len(t, items, 1)
		assert.NotEqual(t, name, items[0].UserLogin)
	}
	check("during the access")
	dbtest.EndSupport(t, e.pool, request)
	check("after the access")
	_, err := e.sys.Exec(t.Context(), "DELETE FROM users WHERE id = $1", user)
	require.NoError(t, err)
	check("without the account")
}

// TestSupportRecordingEventsAreMarked: the recording of a session of support is
// finished, and its lock fails, after the access; both events have the mark.
func TestSupportRecordingEventsAreMarked(t *testing.T) {
	e := newRecEnv(t)
	member := e.sid
	id, _, request, _ := supportSession(t, e)
	dbtest.EndSupport(t, e.pool, request)
	hook, locks := &fakeHook{err: errors.New("refused")}, session.NewLocks()
	locks.Add(hook, on)
	for sid, want := range map[uuid.UUID]*string{id: new(request.String()), member: nil} {
		e.sid = sid
		gz, hashes := makeChunks(t, 1)
		e.ingestAll(t, gz, hashes)
		require.NoError(t, e.finish(t, 1, sumLen(gz), hashes[0]))
		require.Error(t, session.WorkRecordingLockAttempt(t.Context(), e.pool, session.StaticStores(e.store, "fs"), locks, e.f.OrgID, sid, 25))
		for _, action := range []string{"recording.finish", "recording.lock_given_up"} {
			var mark *string
			require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT data->>'support_request_id' FROM audit_event WHERE action = $1 AND target_id = $2",
				action, sid.String()).Scan(&mark), action)
			assert.Equal(t, want, mark, action)
		}
	}
}
