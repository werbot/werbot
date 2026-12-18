package session

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// agentDenial audits a refused agent command as agentic does: the sponsor is
// the actor, the run and the command's classes are in data.
func (e env) agentDenial(t *testing.T, run uuid.UUID, command string, classes []string) {
	t.Helper()
	user := e.user
	require.NoError(t, dbx.InOrg(bg, e.pool, e.org, uuid.Nil, func(tx pgx.Tx) error {
		return auditlog.Write(context.Background(), tx, auditlog.Event{OrgID: &e.org, ActorUserID: &user, ActorKind: "gateway",
			Action: "session.deny", TargetType: "resource", TargetID: e.res.String(),
			Data: map[string]any{"kind": "exec", "target": command, "reason": "denied", "classes": classes, "agent_run_id": run}})
	}))
}

// denialsByCommand returns the denials of recs by Command and resource.
func denialsByCommand(recs []Recorded) map[string]Recorded {
	out := map[string]Recorded{}
	for _, r := range recs {
		if r.Source == SourceSessionDeny {
			out[r.Command+"@"+r.ResourceID.String()] = r
		}
	}
	return out
}

// Policy denials: the user is the member or the agent run's sponsor, the
// resource its id or its name in the organization; other reasons, unknown
// resources, denials without a user and command denials inside a session
// are skipped. A deleted account's denial stays: its id is not looked up
// (Ruling T4a2-b).
func TestHistoryDenies(t *testing.T) {
	e := historySetup(t)
	ip := netip.MustParseAddr("10.0.0.9")
	user, gone := e.user, dbtest.User(t, e.pool, e.org, "member")
	stranger := dbtest.User(t, e.pool, dbtest.Org(t, e.pool), "member")
	run := e.agentRun(t, "a1")
	sess := e.begin(t, Start{})
	require.NoError(t, e.svc.Deny(bg, e.org, []Denial{
		{UserID: &user, Resource: "web", Kind: "terminal", Reason: "denied", ClientIP: ip},
		{UserID: &user, Resource: "web", Kind: "exec", Target: "rm -rf /", Reason: "approval_denied"},
		{UserID: &user, Resource: "late", Kind: "terminal", Target: "late", Reason: "approval_timeout"},
		{Resource: "web", Kind: "exec", Target: "uptime", Reason: "denied", AgentRunID: &run},
		{UserID: &user, Resource: "web", Target: "busy", Reason: "target_not_allowed"},
		{UserID: &user, Resource: "web", Target: "auth", Reason: "auth_failed"},
		{UserID: &user, Resource: "ghost", Target: "ghost", Reason: "denied"},
		{Resource: "web", Target: "nobody", Reason: "denied"},
		{UserID: &stranger, Resource: "web", Target: "stranger", Reason: "denied"},
		{UserID: &gone, Resource: "web", Target: "gone", Reason: "denied"},
		{UserID: &user, Resource: "web", Kind: "exec", Target: "ls", Reason: "denied", SessionID: &sess},
	}))
	e.exec(t, "DELETE FROM users WHERE id = $1", gone)
	e.agentDenial(t, run, "cat /etc/shadow", []string{"secrets"})
	late := dbtest.Resource(t, e.pool, e.org, "late", nil)

	recs := e.history(t)
	i := slices.IndexFunc(recs, func(r Recorded) bool { return r.UserID == gone })
	require.GreaterOrEqual(t, i, 0, "the denial of the deleted account")
	assert.Equal(t, [2]any{SourceSessionDeny, e.res}, [2]any{recs[i].Source, recs[i].ResourceID})
	recs = slices.Delete(recs, i, i+1)
	got := denialsByCommand(recs)
	agent := e.agentOf(t, run)
	want := func(op, kind, command string, res uuid.UUID, classes []string, ip netip.Addr, agentID, runID *uuid.UUID) Recorded {
		r := got[command+"@"+res.String()]
		return Recorded{Source: SourceSessionDeny, EventID: r.EventID, At: r.At, UserID: e.user, AgentID: agentID, RunID: runID,
			ResourceID: res, Op: op, Kind: kind, Command: command, Classes: classes, IP: ip}
	}
	deny := []Recorded{
		want("connect", "terminal", "", e.res, []string{}, ip, nil, nil),
		want("exec", "exec", "rm -rf /", e.res, []string{}, netip.Addr{}, nil, nil),
		want("connect", "terminal", "", late, []string{}, netip.Addr{}, nil, nil),
		want("exec", "exec", "uptime", e.res, []string{}, netip.Addr{}, agent, &run),
		want("exec", "exec", "cat /etc/shadow", e.res, []string{"secrets"}, netip.Addr{}, agent, &run),
	}
	require.Len(t, bySource(recs, SourceSessionDeny), len(deny), "only the policy denials with a user and a known resource")
	for _, w := range deny {
		assert.NotEmpty(t, w.EventID, w.Command)
		assert.Equal(t, w, got[w.Command+"@"+w.ResourceID.String()])
	}
}

// The history of an organization has none of another's sessions, denials or
// query events, also when a row of its own names a session or resource of the other.
func TestHistoryOrgScoped(t *testing.T) {
	e := historySetup(t)
	other := dbtest.Org(t, e.pool)
	gw := dbtest.Gateway(t, e.pool, other, "edge")
	o := env{svc: e.svc, pool: e.pool, sys: e.sys, org: other, user: dbtest.User(t, e.pool, other, "member"),
		res: dbtest.Resource(t, e.pool, other, "web", nil), gw: gw, a: dbtest.Instance(t, e.pool, other, gw)}
	o.exec(t, "UPDATE resource SET type = 'postgres' WHERE org_id = $1", other)
	sess := o.begin(t, Start{DBName: "app"})
	ouser := o.user
	require.NoError(t, o.svc.Deny(bg, other, []Denial{{UserID: &ouser, Resource: "web", Reason: "denied"}}))
	o.queryEvent(t, other, sess, "query", "allow", time.Now())
	require.Len(t, o.history(t), 3, "the other organization's records")

	own := e.begin(t, Start{})
	e.queryEvent(t, e.org, sess, "query", "allow", time.Now())
	user := e.user
	require.NoError(t, dbx.InOrg(bg, e.pool, e.org, uuid.Nil, func(tx pgx.Tx) error {
		if err := auditlog.Write(bg, tx, auditlog.Event{OrgID: &e.org, ActorUserID: &user, ActorKind: "gateway", Action: "session.deny",
			TargetType: "resource", TargetID: o.res.String(), Data: map[string]any{"kind": "terminal", "reason": "denied"}}); err != nil {
			return err
		}
		return auditlog.Write(bg, tx, auditlog.Event{OrgID: &e.org, ActorKind: "gateway", Action: "session.deny", TargetType: "resource",
			TargetID: e.res.String(), Data: map[string]any{"kind": "terminal", "reason": "denied", "agent_run_id": o.agentRun(t, "a1")}})
	}))

	recs := e.history(t)
	require.Len(t, recs, 1)
	assert.Equal(t, own.String(), recs[0].EventID)
}

// sqlLog records the statements a pool sends.
type sqlLog struct {
	mu  sync.Mutex
	sql []string
}

func (l *sqlLog) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sql = append(l.sql, d.SQL)
	return ctx
}

func (*sqlLog) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// The history is read in one read-only repeatable-read transaction whose
// statements are bounded by a 30 s timeout.
func TestHistoryReadOnlyTx(t *testing.T) {
	_, url := dbtest.New(t)
	cfg, err := pgxpool.ParseConfig(url)
	require.NoError(t, err)
	log := &sqlLog{}
	cfg.ConnConfig.Tracer = log
	pool, err := pgxpool.NewWithConfig(bg, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	_, _, err = New(pool).DecisionHistory(bg, uuid.New(), time.Now().Add(-time.Hour), time.Now(), 1)
	require.NoError(t, err)
	log.mu.Lock()
	defer log.mu.Unlock()
	require.GreaterOrEqual(t, len(log.sql), 2)
	assert.Contains(t, strings.ToLower(log.sql[0]), "begin isolation level repeatable read read only")
	assert.Equal(t, "SET LOCAL statement_timeout = '30s'", log.sql[1])
}

// A denial whose target is a resource id names that resource, also when
// another resource of the organization has that id as its name.
func TestHistoryDenyResourceIDBeforeName(t *testing.T) {
	e := historySetup(t)
	clash := dbtest.Resource(t, e.pool, e.org, e.res.String(), nil)
	e.exec(t, "UPDATE resource SET name = name WHERE id = $1", e.res) // the id match is now last in the heap
	user := e.user
	require.NoError(t, dbx.InOrg(bg, e.pool, e.org, uuid.Nil, func(tx pgx.Tx) error {
		return auditlog.Write(bg, tx, auditlog.Event{OrgID: &e.org, ActorUserID: &user, ActorKind: "gateway", Action: "session.deny",
			TargetType: "resource", TargetID: e.res.String(), Data: map[string]any{"kind": "terminal", "reason": "denied"}})
	}))

	recs := e.history(t)
	require.Len(t, recs, 1)
	assert.Equal(t, e.res, recs[0].ResourceID, "not the resource %s named by the id", clash)
}
