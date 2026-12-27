package session

import (
	"context"
	"net/netip"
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

// parent is an open http session of MemberID from the https front.
func (e appEnv) parent(t *testing.T) (uuid.UUID, Start) {
	t.Helper()
	s, _ := e.login(t)
	p := e.httpStart(s)
	id, err := e.svc.Start(t.Context(), p)
	require.NoError(t, err)
	return id, p
}

// childOf is an exec session under the parent id that p started.
func childOf(id uuid.UUID, p Start) Start {
	return Start{OrgID: p.OrgID, UserID: p.UserID, ResourceID: p.ResourceID, GatewayID: p.GatewayID, InstanceID: p.InstanceID,
		ClientIP: p.ClientIP, Kind: "exec", Target: "apps/web/main", Command: "ls -l", ParentID: &id}
}

// A child is recorded under its open parent, with its kind, target and
// command, and audits the parent.
func TestStartChildSession(t *testing.T) {
	e := newAppEnv(t)
	parent, p := e.parent(t)
	for _, kind := range []string{"exec", "terminal"} {
		c := childOf(parent, p)
		c.Kind = kind
		id, err := e.svc.Start(t.Context(), c)
		require.NoError(t, err, kind)
		var linked uuid.UUID
		var gotKind, target, command, audited string
		require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT parent_id, kind, target, command FROM session WHERE id = $1", id).
			Scan(&linked, &gotKind, &target, &command))
		assert.Equal(t, parent, linked)
		assert.Equal(t, [3]string{kind, "apps/web/main", "ls -l"}, [3]string{gotKind, target, command})
		require.NoError(t, e.sys.QueryRow(t.Context(),
			"SELECT data->>'parent_id' FROM audit_event WHERE action = 'session.start' AND data->>'session_id' = $1", id.String()).Scan(&audited))
		assert.Equal(t, parent.String(), audited)
	}
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'session.start' AND NOT data ? 'parent_id'"),
		"the parent's own start names none")
}

// The parent must be open and of the child's organization, instance, user
// and resource, and no child itself: every mismatch is the same NotFound. A
// kind other than exec and terminal is InvalidArgument. No refusal leaves a row.
func TestStartChildSessionRejects(t *testing.T) {
	e := newAppEnv(t)
	parent, p := e.parent(t)
	child, err := e.svc.Start(t.Context(), childOf(parent, p))
	require.NoError(t, err, "positive control")
	rows := e.count(t, "SELECT count(*) FROM session")
	other := dbtest.Org(t, e.pool)
	e.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", other, p.UserID)

	for name, edit := range map[string]func(*Start){
		"unknown parent":       func(c *Start) { c.ParentID = new(uuid.New()) },
		"another instance":     func(c *Start) { c.InstanceID = dbtest.Instance(t, e.pool, e.f.OrgID, e.f.GatewayID) },
		"another user":         func(c *Start) { c.UserID = e.f.OtherMemberID },
		"another resource":     func(c *Start) { c.ResourceID = e.f.ResourceID },
		"another organization": func(c *Start) { c.OrgID = other },
		"a grandchild":         func(c *Start) { c.ParentID = &child },
	} {
		c := childOf(parent, p)
		edit(&c)
		_, err := e.svc.ParentRun(t.Context(), c.OrgID, c.InstanceID, c.UserID, c.ResourceID, *c.ParentID)
		require.ErrorIs(t, err, ErrParentNotFound, name)
		_, err = e.svc.Start(t.Context(), c)
		require.ErrorIs(t, err, ErrParentNotFound, name)
		assert.Equal(t, "not found: parent session not found", err.Error(), name)
	}
	for _, kind := range []string{"stream", "datagram", "http"} {
		c := childOf(parent, p)
		c.Kind = kind
		_, err := e.svc.Start(t.Context(), c)
		require.ErrorIs(t, err, apperr.ErrInvalidArgument, kind)
		require.ErrorContains(t, err, "child session kind must be exec or terminal")
	}

	assert.Equal(t, rows, e.count(t, "SELECT count(*) FROM session"), "a refusal opens no session")

	for _, c := range []struct {
		name string
		end  func(parent uuid.UUID) error
	}{
		{"a closed parent", func(id uuid.UUID) error {
			return e.svc.End(t.Context(), e.f.OrgID, e.f.InstanceID, id, "closed", nil, nil)
		}},
		{"an admin asked to end the parent", func(id uuid.UUID) error {
			return e.svc.TerminateSession(t.Context(), e.f.Principal(e.f.AdminID), id, "stop")
		}},
		{"the member is disabled", func(uuid.UUID) error { // the last case: it asks to end every session of the member
			return dbx.InOrg(t.Context(), e.pool, e.f.OrgID, uuid.Nil, func(tx pgx.Tx) error {
				_, _, err := e.svc.TerminateUserSessions(t.Context(), tx, e.f.OrgID, p.UserID, "deprovision")
				return err
			})
		}},
	} {
		parent, p := e.parent(t)
		_, err := e.svc.Start(t.Context(), childOf(parent, p))
		require.NoError(t, err, "positive control: before "+c.name)
		rows := e.count(t, "SELECT count(*) FROM session")
		require.NoError(t, c.end(parent), c.name)
		for _, authAt := range []time.Time{{}, time.Now().Add(time.Hour)} { // unknown, or after the end
			st := childOf(parent, p)
			st.AuthAt = authAt
			_, err = e.svc.Start(t.Context(), st)
			require.ErrorIs(t, err, ErrParentNotFound, c.name)
		}
		_, err = e.svc.ParentRun(t.Context(), p.OrgID, p.InstanceID, p.UserID, p.ResourceID, parent)
		require.ErrorIs(t, err, ErrParentNotFound, c.name)
		assert.Equal(t, rows, e.count(t, "SELECT count(*) FROM session"), c.name)
	}
}

// startBlocked starts st and returns once the start waits for a lock or has ended.
func (e appEnv) startBlocked(t *testing.T, st Start) <-chan error {
	t.Helper()
	login, started := dbtest.LoginPool(t, e.pool), make(chan error, 1)
	go func() {
		_, err := e.svc.Start(t.Context(), st)
		started <- err
	}()
	require.Eventually(t, func() bool {
		var waits int
		err := login.QueryRow(t.Context(), "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'").Scan(&waits)
		return len(started) > 0 || err == nil && waits > 0
	}, 10*time.Second, 5*time.Millisecond)
	return started
}

// A child that starts while its parent ends waits for the end and is refused.
func TestStartChildWaitsForParentEnd(t *testing.T) {
	e := newAppEnv(t)
	parent, p := e.parent(t)
	tx, err := e.sys.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = tx.Exec(t.Context(), "UPDATE session SET ended_at = now(), end_reason = 'closed' WHERE id = $1", parent)
	require.NoError(t, err)

	started := e.startBlocked(t, childOf(parent, p))
	require.NoError(t, tx.Commit(t.Context()))
	require.ErrorIs(t, <-started, ErrParentNotFound)
}

// The revoke paths lock an agent run, then its sessions; a child's start takes
// its run (the Guard) and its parent in the same order. While the start waits
// for the run it does not hold the parent, so the two never deadlock.
func TestStartChildLockOrderMatchesRevoke(t *testing.T) {
	e := newAppEnv(t)
	parent, p := e.parent(t)
	const lockRun = "SELECT 1 FROM agent_run WHERE id = $1 FOR UPDATE"
	run := dbtest.AgentRun(t, e.pool, e.f.OrgID, dbtest.Agent(t, e.pool, e.f.OrgID, p.UserID, "a1"), 10, 4)
	e.exec(t, "UPDATE session SET agent_run_id = $2 WHERE id = $1", parent, run)
	revoke, err := e.sys.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = revoke.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = revoke.Exec(t.Context(), lockRun, run)
	require.NoError(t, err)

	st := childOf(parent, p)
	st.Guard = func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, lockRun, run)
		return err
	}
	started := e.startBlocked(t, st)
	require.Empty(t, started, "positive control: the start waits for the run")
	_, err = revoke.Exec(t.Context(), "SELECT 1 FROM session WHERE id = $1 FOR UPDATE NOWAIT", parent)
	require.NoError(t, err, "the waiting start holds the parent")
	require.NoError(t, revoke.Commit(t.Context()))
	require.NoError(t, <-started)
}

// A child of a session from the https front needs no app session and may not
// name one; its end leaves the parent and the parent's app session alone.
func TestStartChildFromAppSession(t *testing.T) {
	e := newAppEnv(t)
	parent, p := e.parent(t)
	named := childOf(parent, p)
	named.AppSessionID = p.AppSessionID
	_, err := e.svc.Start(t.Context(), named)
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)

	id, err := e.svc.Start(t.Context(), childOf(parent, p))
	require.NoError(t, err)
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM session WHERE id = $1 AND front = 'https' AND app_session_id IS NULL", id))

	require.NoError(t, e.svc.End(t.Context(), e.f.OrgID, e.f.InstanceID, id, "terminated", nil, nil))
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM session WHERE id = $1 AND ended_at IS NULL", parent), "the parent goes on")
	assert.Zero(t, e.count(t, "SELECT count(*) FROM app_session WHERE revoked_at IS NOT NULL"))
}

// Without a parent an https front or an http session still needs its app session.
func TestAppSessionRuleUnchanged(t *testing.T) {
	e := newAppEnv(t)
	parent, p := e.parent(t)
	for name, edit := range map[string]func(*Start){
		"http":  func(c *Start) { c.Kind = "http" },
		"https": func(c *Start) { c.Front = "https" },
	} {
		c := childOf(parent, p)
		c.ParentID = nil
		_, err := e.svc.Start(t.Context(), c)
		require.NoError(t, err, "positive control: an exec from the ssh front")
		edit(&c)
		_, err = e.svc.Start(t.Context(), c)
		require.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
	}
}

// The front, transport, client address and agent run of a child are its
// parent's, whatever the start names.
func TestChildTakesParentFacts(t *testing.T) {
	e := newAppEnv(t)
	parent, p := e.parent(t)
	run := dbtest.AgentRun(t, e.pool, e.f.OrgID, dbtest.Agent(t, e.pool, e.f.OrgID, p.UserID, "a1"), 10, 4)
	facts := func(id uuid.UUID) (front, transport string, ip netip.Addr, runID *uuid.UUID) {
		t.Helper()
		require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT front, transport, client_ip, agent_run_id FROM session WHERE id = $1", id).
			Scan(&front, &transport, &ip, &runID))
		return front, transport, ip, runID
	}

	c := childOf(parent, p)
	c.Front, c.Transport, c.ClientIP, c.AgentRunID = "web", "ws", netip.MustParseAddr("198.51.100.9"), &run
	id, err := e.svc.Start(t.Context(), c)
	require.NoError(t, err)
	front, transport, ip, got := facts(id)
	assert.Equal(t, [3]any{"https", "internal", p.ClientIP}, [3]any{front, transport, ip})
	assert.Nil(t, got, "the child of a person's session is a person's")

	e.exec(t, "UPDATE session SET agent_run_id = $2 WHERE id = $1", parent, run)
	id, err = e.svc.Start(t.Context(), childOf(parent, p))
	require.NoError(t, err)
	_, _, _, got = facts(id)
	require.NotNil(t, got)
	assert.Equal(t, run, *got)
	got, err = e.svc.ParentRun(t.Context(), p.OrgID, p.InstanceID, p.UserID, p.ResourceID, parent)
	require.NoError(t, err)
	assert.Equal(t, &run, got)
}
