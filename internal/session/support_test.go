package session

import (
	"context"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// supportEnv is env with a person of support, whose request waits.
type supportEnv struct {
	env
	support, request uuid.UUID
}

func setupSupport(t *testing.T) supportEnv {
	t.Helper()
	e := supportEnv{env: setup(t)}
	e.support, e.request = dbtest.NewSupport(t, e.pool, dbtest.Tenant{ID: e.org, Name: "acme"})
	return e
}

func (e env) tryStart(t *testing.T, user uuid.UUID, run *uuid.UUID) (uuid.UUID, error) {
	t.Helper()
	at, err := e.svc.Now(bg)
	require.NoError(t, err)
	return e.svc.Start(bg, Start{OrgID: e.org, UserID: user, ResourceID: e.res, GatewayID: e.gw, InstanceID: e.a,
		ClientIP: netip.MustParseAddr("10.0.0.1"), AgentRunID: run, AuthAt: at})
}

// started is tryStart that must succeed.
func (e env) started(t *testing.T, user uuid.UUID) uuid.UUID {
	t.Helper()
	id, err := e.tryStart(t, user, nil)
	require.NoError(t, err)
	return id
}

// requestOf is the request stored with session id.
func (e env) requestOf(t *testing.T, id uuid.UUID) (request *uuid.UUID) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(bg, "SELECT support_request_id FROM session WHERE id = $1", id).Scan(&request))
	return request
}

// supportMarks are the events of the organization by action with their mark, "" for none.
func (e env) supportMarks(t *testing.T) map[string][]string {
	t.Helper()
	rows, err := e.sys.Query(bg, `SELECT action, coalesce(data->>'support_request_id', '') FROM audit_event WHERE org_id = $1 ORDER BY id`, e.org)
	require.NoError(t, err)
	out := map[string][]string{}
	var action, mark string
	_, err = pgx.ForEachRow(rows, []any{&action, &mark}, func() error { out[action] = append(out[action], mark); return nil })
	require.NoError(t, err)
	return out
}

// TestSupportSessionStartNotCounted: a session of support has the mark and is no
// usage, that of a run of theirs neither; one of a member counts and has no mark.
func TestSupportSessionStartNotCounted(t *testing.T) {
	e := setupSupport(t)
	dbtest.GrantSupport(t, e.pool, e.request)
	id := e.started(t, e.support)
	agent := dbtest.Agent(t, e.pool, e.org, e.support, "a1")
	run := dbtest.AgentRun(t, e.pool, e.org, agent, 10, 4)
	_, err := e.tryStart(t, e.support, &run)
	require.NoError(t, err)
	assert.Equal(t, map[string][]string{"session.start": {e.request.String(), e.request.String()}}, e.supportMarks(t))
	assert.Equal(t, &e.request, e.requestOf(t, id))
	assert.Empty(t, e.usage(t, e.org))

	id = e.started(t, e.user)
	assert.Equal(t, []string{e.request.String(), e.request.String(), ""}, e.supportMarks(t)["session.start"])
	assert.Nil(t, e.requestOf(t, id))
	assert.Equal(t, []string{"human:" + e.user.String()}, e.usage(t, e.org))
}

// TestSupportSessionStartEndsWithAccess: the access can end before the job removes
// the membership; then nothing starts, and nothing is stored. A regular member and
// support of another organization are not held back by it.
func TestSupportSessionStartEndsWithAccess(t *testing.T) {
	e := setupSupport(t)
	dbtest.GrantSupport(t, e.pool, e.request)
	other := env{svc: e.svc, pool: e.pool, sys: e.sys, org: dbtest.Org(t, e.pool)}
	other.gw = dbtest.Gateway(t, e.pool, other.org, "edge")
	other.res, other.a = dbtest.Resource(t, e.pool, other.org, "web", nil), dbtest.Instance(t, e.pool, other.org, other.gw)
	supportB, ofB := dbtest.NewSupport(t, e.pool, dbtest.Tenant{ID: other.org, Name: "b"})
	dbtest.GrantSupport(t, e.pool, ofB)

	end := func(at string) {
		t.Helper()
		e.exec(t, "UPDATE membership SET created_at = created_at - interval '1 hour', expires_at = "+at+" WHERE user_id = $1", e.support)
	}
	end("now() + interval '1 minute'")
	e.started(t, e.support)
	for _, at := range []string{"now()", "now() - interval '1 hour'"} {
		end(at)
		_, err := e.tryStart(t, e.support, nil)
		require.ErrorIs(t, err, apperr.ErrNotFound)
		require.EqualError(t, err, "user not found: not found")
	}
	assert.Len(t, e.supportMarks(t)["session.start"], 1, "a refused start leaves no event")
	e.started(t, e.user)
	assert.Equal(t, &ofB, e.requestOf(t, other.started(t, supportB)))

	dbtest.EndSupport(t, e.pool, e.request)
	_, err := e.tryStart(t, e.support, nil)
	require.ErrorIs(t, err, apperr.ErrNotFound)
}

// TestSessionKeepsItsRequest: only the start decides whose a session is. One of the
// same person from before the access or after it is not marked, and its events
// neither; one of the first access stays of the first.
func TestSessionKeepsItsRequest(t *testing.T) {
	e := setupSupport(t)
	regular := func() uuid.UUID {
		e.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", e.org, e.support)
		id := e.started(t, e.support)
		e.exec(t, "DELETE FROM membership WHERE org_id = $1 AND user_id = $2", e.org, e.support)
		return id
	}
	before := regular()
	dbtest.GrantSupport(t, e.pool, e.request)
	first := e.started(t, e.support)
	dbtest.EndSupport(t, e.pool, e.request)
	after := regular()
	var second uuid.UUID
	require.NoError(t, e.sys.QueryRow(bg, `INSERT INTO support_access_request (org_id, requested_by, requester_name, requester_email, reason, role, duration, expires_at)
		SELECT org_id, requested_by, requester_name, requester_email, reason, role, duration, now() + interval '1 hour'
		FROM support_access_request WHERE id = $1 RETURNING id`, e.request).Scan(&second))
	dbtest.GrantSupport(t, e.pool, second)
	third := e.started(t, e.support)

	want := map[uuid.UUID]*uuid.UUID{before: nil, first: &e.request, after: nil, third: &second}
	for id, request := range want {
		assert.Equal(t, request, e.requestOf(t, id))
		require.NoError(t, e.svc.End(bg, e.org, e.a, id, "closed", nil, nil))
		mark := ""
		if request != nil {
			mark = request.String()
		}
		ends := e.supportMarks(t)["session.end"]
		assert.Equal(t, mark, ends[len(ends)-1])
	}
}

// TestSupportSessionEventsAreMarked: what the gateway and the system write about a
// session of support has the mark, during the access and when the membership and the
// account are gone. The same about a session of a member has none.
func TestSupportSessionEventsAreMarked(t *testing.T) {
	for _, gone := range []bool{false, true} {
		e := setupSupport(t)
		dbtest.GrantSupport(t, e.pool, e.request)
		type kinds struct{ end, missing, lost, terminate uuid.UUID }
		sessions := func(user uuid.UUID) (k kinds) {
			for _, id := range []*uuid.UUID{&k.end, &k.missing, &k.lost, &k.terminate} {
				*id = e.started(t, user)
			}
			return k
		}
		ofSupport, ofMember := sessions(e.support), sessions(e.user)
		for _, k := range []kinds{ofSupport, ofMember} {
			e.exec(t, "UPDATE session SET started_at = now() - interval '1 hour', gateway_instance_id = $2 WHERE id = $1", k.missing, e.b)
			e.exec(t, "UPDATE session SET gateway_instance_id = NULL WHERE id = $1", k.lost)
		}
		terminated := func(user uuid.UUID) {
			require.NoError(t, dbx.InOrg(bg, e.pool, e.org, uuid.Nil, func(tx pgx.Tx) error {
				_, _, err := e.svc.TerminateUserSessions(bg, tx, e.org, user, "support_access")
				return err
			}))
		}
		terminated(e.support)
		terminated(e.user)
		if gone {
			dbtest.EndSupport(t, e.pool, e.request)
			e.exec(t, "DELETE FROM users WHERE id = $1", e.support)
		}
		for _, k := range []kinds{ofSupport, ofMember} {
			require.NoError(t, e.svc.Deny(bg, e.org, []Denial{{SessionID: &k.end, Resource: "web", Reason: "denied"}}))
			require.NoError(t, e.svc.End(bg, e.org, e.a, k.end, "closed", nil, &Result{SecretFetches: []SecretFetch{{Store: "v", Path: "p"}}}))
		}
		n, err := e.svc.EndMissing(bg, e.org, e.b, nil, "missing")
		require.NoError(t, err)
		require.EqualValues(t, 2, n)
		n, err = e.svc.EndLost(bg, time.Hour)
		require.NoError(t, err)
		require.EqualValues(t, 2, n)

		marks := e.supportMarks(t)
		mark := e.request.String()
		assert.Equal(t, []string{mark, ""}, marks["secret.fetch"], "gone %v", gone)
		assert.Equal(t, []string{mark, ""}, marks["session.command_denied"], "gone %v", gone)
		assert.ElementsMatch(t, []string{mark, mark, mark, "", "", ""}, marks["session.end"], "gone %v", gone)
		assert.Equal(t, strings.Repeat(mark, 4), strings.Join(marks["session.terminate"], ""), "gone %v", gone)
		assert.Len(t, marks["session.terminate"], 8)
	}
}

// TestSupportDenialIsMarked: a refusal names the person of support and has the
// mark, also when the gateway reports it within a day after the access. One of a
// person whose access ended before that, whose request was never granted, or who
// has access to another organization, names nobody.
func TestSupportDenialIsMarked(t *testing.T) {
	e := setupSupport(t)
	other := dbtest.Org(t, e.pool)
	supportB, ofB := dbtest.NewSupport(t, e.pool, dbtest.Tenant{ID: other, Name: "b"})
	dbtest.GrantSupport(t, e.pool, ofB)
	deny := func(user uuid.UUID) (actor *uuid.UUID, mark string) {
		t.Helper()
		require.NoError(t, e.svc.Deny(bg, e.org, []Denial{{UserID: &user, Resource: "web", Kind: "exec", Reason: "denied"}}))
		require.NoError(t, e.sys.QueryRow(bg, `SELECT actor_user_id, coalesce(data->>'support_request_id', '') FROM audit_event
			WHERE action = 'session.deny' ORDER BY id DESC LIMIT 1`).Scan(&actor, &mark))
		return actor, mark
	}
	want := func(user uuid.UUID, actor *uuid.UUID, mark string) {
		t.Helper()
		a, m := deny(user)
		assert.Equal(t, actor, a)
		assert.Equal(t, mark, m)
	}
	want(e.support, nil, "")
	dbtest.GrantSupport(t, e.pool, e.request)
	want(e.support, &e.support, e.request.String())
	dbtest.EndSupport(t, e.pool, e.request)
	want(e.support, &e.support, e.request.String())
	e.exec(t, `UPDATE support_access_request SET created_at = created_at - interval '25 hours', started_at = started_at - interval '25 hours',
		expires_at = expires_at - interval '25 hours' WHERE id = $1`, e.request)
	want(e.support, nil, "")
	want(e.user, &e.user, "")
	want(supportB, nil, "")
	assert.Zero(t, func() (n int) {
		require.NoError(t, e.sys.QueryRow(bg, "SELECT count(*) FROM audit_event WHERE org_id = $1", other).Scan(&n))
		return n
	}())
}

// TestSupportStartWaitsForItsEnd: a start that meets the end of the access waits for
// it and is refused, so that no session of support stays behind.
func TestSupportStartWaitsForItsEnd(t *testing.T) {
	e := setupSupport(t)
	dbtest.GrantSupport(t, e.pool, e.request)
	result := make(chan error, 1)
	at, err := e.svc.Now(bg)
	require.NoError(t, err)
	require.NoError(t, dbx.System(bg, e.pool, dbx.ReasonSetup, func(tx pgx.Tx) error {
		if _, _, err := e.svc.TerminateUserSessions(bg, tx, e.org, e.support, "support_access"); err != nil {
			return err
		}
		if _, err := tx.Exec(bg, "DELETE FROM membership WHERE user_id = $1", e.support); err != nil {
			return err
		}
		go func() {
			_, err := e.svc.Start(context.Background(), Start{OrgID: e.org, UserID: e.support, ResourceID: e.res, GatewayID: e.gw,
				InstanceID: e.a, ClientIP: netip.MustParseAddr("10.0.0.1"), AuthAt: at})
			result <- err
		}()
		require.Eventually(t, func() bool {
			var waits bool
			err := e.sys.QueryRow(bg, `SELECT EXISTS (SELECT 1 FROM pg_locks l JOIN pg_stat_activity a USING (pid)
				WHERE a.datname = current_database() AND NOT l.granted)`).Scan(&waits)
			return err == nil && waits
		}, 10*time.Second, 10*time.Millisecond, "the start waits")
		return nil
	}))
	require.ErrorIs(t, <-result, apperr.ErrNotFound)
	assert.Empty(t, e.supportMarks(t)["session.start"])
}
