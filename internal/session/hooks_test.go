package session

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// fakeHook is a session hook that records the sessions it is told about and
// runs do, when set, in the hook's transaction.
type fakeHook struct {
	feature sdk.Feature
	seen    []sdk.SessionInfo
	do      func(ctx context.Context, tx pgx.Tx, s sdk.SessionInfo) error
}

func (h *fakeHook) Feature() sdk.Feature { return h.feature }

func (h *fakeHook) OnEnd(ctx context.Context, tx pgx.Tx, s sdk.SessionInfo) error {
	h.seen = append(h.seen, s)
	if h.do == nil {
		return nil
	}
	return h.do(ctx, tx, s)
}

func (h *fakeHook) ids() (ids []uuid.UUID) {
	for _, s := range h.seen {
		ids = append(ids, s.ID)
	}
	return ids
}

// whenSet is a gate that follows on, for every organization.
func whenSet(on *atomic.Bool) func(context.Context, uuid.UUID) bool {
	return func(context.Context, uuid.UUID) bool { return on.Load() }
}

// startExec starts an exec session of resource res on instance a.
func (e env) startExec(t *testing.T, res uuid.UUID, command string, classes []string) uuid.UUID {
	t.Helper()
	id, err := e.svc.Start(bg, Start{OrgID: e.org, UserID: e.user, ResourceID: res, GatewayID: e.gw, InstanceID: e.a,
		ClientIP: netip.MustParseAddr("10.0.0.1"), Kind: "exec", Command: command, Classes: classes})
	require.NoError(t, err)
	return id
}

// An active hook is told once about each session End, EndMissing and EndLost
// close, with the closed session's info; a repeat End and an inactive hook
// tell it nothing.
func TestSessionEndHook(t *testing.T) {
	e := setup(t)
	var active atomic.Bool
	active.Store(true)
	h := &fakeHook{feature: "ai_assistant"}
	e.svc.AddEndHook(h, whenSet(&active))
	res := dbtest.Resource(t, e.pool, e.org, "db1", map[string]string{"env": "prod"})

	id := e.startExec(t, res, "ls -la", []string{"read"})
	require.NoError(t, e.svc.End(bg, e.org, e.a, id, "closed", nil, nil))
	require.Len(t, h.seen, 1)
	got := h.seen[0]
	assert.Equal(t, id, got.ID)
	assert.Equal(t, e.org, got.OrgID)
	assert.Equal(t, res, got.ResourceID)
	assert.Equal(t, e.user, got.UserID)
	assert.Equal(t, [5]string{"exec", "ls -la", "closed", "db1", "ssh"},
		[5]string{got.Kind, got.Command, got.EndReason, got.ResourceName, got.ResourceType})
	assert.Equal(t, []string{"read"}, got.Classes)
	assert.Equal(t, map[string]string{"env": "prod"}, got.ResourceLabels)
	require.NotNil(t, got.EndedAt, "the hook sees the closed row")
	assert.False(t, got.StartedAt.IsZero())

	require.NoError(t, e.svc.End(bg, e.org, e.a, id, "again", nil, nil))
	assert.Len(t, h.seen, 1, "a repeat End closes nothing")

	m1, m2 := e.open(t, &e.a, 2*time.Minute), e.open(t, &e.a, 2*time.Minute)
	n, err := e.svc.EndMissing(bg, e.org, e.a, nil, "gateway_restart")
	require.NoError(t, err)
	require.EqualValues(t, 2, n)
	assert.ElementsMatch(t, []uuid.UUID{m1, m2}, h.ids()[1:], "EndMissing: once per closed row")

	lost := e.open(t, nil, 0)
	other := dbtest.Org(t, e.pool)
	var otherLost uuid.UUID
	require.NoError(t, e.sys.QueryRow(bg, `INSERT INTO session (org_id, client_ip) VALUES ($1, '10.0.0.2') RETURNING id`,
		other).Scan(&otherLost))
	_, err = e.svc.EndLost(bg, time.Minute)
	require.NoError(t, err)
	require.Len(t, h.seen, 5)
	orgOf := map[uuid.UUID]uuid.UUID{}
	for _, s := range h.seen[3:] {
		orgOf[s.ID] = s.OrgID
		assert.Equal(t, "gateway_removed", s.EndReason, "no instance has it any more")
	}
	assert.Equal(t, map[uuid.UUID]uuid.UUID{lost: e.org, otherLost: other}, orgOf, "EndLost: each row with its own organization")

	active.Store(false)
	id = e.startExec(t, res, "ls", nil)
	require.NoError(t, e.svc.End(bg, e.org, e.a, id, "closed", nil, nil))
	assert.Len(t, h.seen, 5, "an inactive hook is not called")
	assert.NotNil(t, e.ended(t, id))
}

// statements counts the statements of a pool that contain a marker.
type statements struct{ hookReads, savepoints atomic.Int64 }

func (s *statements) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.Contains(d.SQL, "river_job") {
		s.hookReads.Add(1)
	}
	if strings.Contains(d.SQL, "session_hook") {
		s.savepoints.Add(1)
	}
	return ctx
}

func (s *statements) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// Without an active hook a close reads no session info and opens no
// savepoint; with one it does (the positive control of the counter).
func TestSessionEndHookZeroCost(t *testing.T) {
	e := setup(t)
	cfg, err := pgxpool.ParseConfig(e.pool.Config().ConnString())
	require.NoError(t, err)
	tr := &statements{}
	cfg.ConnConfig.Tracer = tr
	traced, err := pgxpool.NewWithConfig(bg, cfg)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	svc := New(traced)

	closeOne := func() {
		t.Helper()
		id := e.open(t, &e.a, 0)
		require.NoError(t, svc.End(bg, e.org, e.a, id, "closed", nil, nil))
		require.NotNil(t, e.ended(t, id))
	}
	closeOne()
	assert.Zero(t, tr.hookReads.Load()+tr.savepoints.Load(), "no hook")

	var active atomic.Bool
	h := &fakeHook{feature: "ai_assistant"}
	svc.AddEndHook(h, whenSet(&active))
	closeOne()
	assert.Zero(t, tr.hookReads.Load()+tr.savepoints.Load(), "an inactive hook")
	assert.Empty(t, h.seen)

	active.Store(true)
	closeOne()
	assert.Len(t, h.seen, 1)
	assert.Positive(t, tr.hookReads.Load(), "an active hook reads the info")
	assert.Positive(t, tr.savepoints.Load(), "an active hook runs in a savepoint")
}

// logs captures the default logger for the test.
func logs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// insertMark is a write of a hook: an audit row of action, found by marks.
func insertMark(ctx context.Context, tx pgx.Tx, org uuid.UUID, action string) error {
	_, err := tx.Exec(ctx, "INSERT INTO audit_event (org_id, actor_kind, action) VALUES ($1, 'system', $2)", org, action)
	return err
}

func (e env) marks(t *testing.T, action string) (n int) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(bg, "SELECT count(*) FROM audit_event WHERE action = $1", action).Scan(&n))
	return n
}

// A hook that returns an error, leaves a failed statement in its transaction
// or panics rolls back only its own writes: the session closes, session.end
// is audited, the writes of a healthy hook commit, and the failure is logged
// by feature without session data. Each close path isolates its hooks.
func TestSessionEndHookFailureIsolated(t *testing.T) {
	e := setup(t)
	buf := logs(t)
	always := func(context.Context, uuid.UUID) bool { return true }
	failing := map[string]func(ctx context.Context, tx pgx.Tx, s sdk.SessionInfo) error{
		"error": func(ctx context.Context, tx pgx.Tx, s sdk.SessionInfo) error {
			if err := insertMark(ctx, tx, s.OrgID, "hook.error"); err != nil {
				return err
			}
			return errors.New("hook refused")
		},
		"statement": func(ctx context.Context, tx pgx.Tx, s sdk.SessionInfo) error {
			if err := insertMark(ctx, tx, s.OrgID, "hook.statement"); err != nil {
				return err
			}
			_, _ = tx.Exec(ctx, "SELECT 1 / 0") // failed, error dropped: tx is aborted
			return nil
		},
		"panic": func(ctx context.Context, tx pgx.Tx, s sdk.SessionInfo) error {
			if err := insertMark(ctx, tx, s.OrgID, "hook.panic"); err != nil {
				return err
			}
			panic("hook panicked")
		},
	}
	for _, name := range []string{"error", "statement", "panic"} {
		e.svc.AddEndHook(&fakeHook{feature: sdk.Feature("bad_" + name), do: failing[name]}, always)
	}
	good := &fakeHook{feature: "good", do: func(ctx context.Context, tx pgx.Tx, s sdk.SessionInfo) error {
		return insertMark(ctx, tx, s.OrgID, "hook.good")
	}}
	e.svc.AddEndHook(good, always)

	id := e.startExec(t, e.res, "secret-command-text", nil)
	require.NoError(t, e.svc.End(bg, e.org, e.a, id, "closed", nil, nil))
	require.NotNil(t, e.ended(t, id))
	assert.Equal(t, 1, e.endAudits(t, "gateway"))

	missing := e.open(t, &e.a, 2*time.Minute)
	_, err := e.svc.EndMissing(bg, e.org, e.a, nil, "gateway_restart")
	require.NoError(t, err)
	require.NotNil(t, e.ended(t, missing))
	assert.Equal(t, 2, e.endAudits(t, "gateway"))

	lost := e.open(t, nil, 0)
	_, err = e.svc.EndLost(bg, time.Minute)
	require.NoError(t, err)
	require.NotNil(t, e.ended(t, lost))
	assert.Equal(t, 1, e.endAudits(t, "system"))

	assert.Equal(t, 3, e.marks(t, "hook.good"), "a healthy hook commits on every path")
	for _, name := range []string{"error", "statement", "panic"} {
		assert.Zero(t, e.marks(t, "hook."+name), "%s: the hook's writes roll back", name)
		assert.Equal(t, 3, strings.Count(buf.String(), `msg="session hook failed" feature=bad_`+name), name)
	}
	assert.NotContains(t, buf.String(), "feature=good")
	for _, data := range []string{id.String(), missing.String(), lost.String(), "secret-command-text", "hook refused", "hook panicked"} {
		assert.NotContains(t, buf.String(), data, "the log carries no session data")
	}
}
