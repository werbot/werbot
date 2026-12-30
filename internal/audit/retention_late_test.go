package audit_test

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk/recordings"
)

// lateKinds write an event of org that happened at at and whose row is of written.
var lateKinds = map[string]func(t *testing.T, e retEnv, org uuid.UUID, at, written time.Time){
	"query": func(t *testing.T, e retEnv, org uuid.UUID, at, written time.Time) {
		e.exec(t, "INSERT INTO query_event (org_id, session_id, t, kind, created_at) VALUES ($1, uuidv7(), $2, 'query', $3)", org, at, written)
	},
	"refused connection": func(t *testing.T, e retEnv, org uuid.UUID, at, written time.Time) {
		e.deny(t, org, "session.deny", at, written)
	},
	"refused command": func(t *testing.T, e retEnv, org uuid.UUID, at, written time.Time) {
		e.deny(t, org, "session.command_denied", at, written)
	},
	"secret": func(t *testing.T, e retEnv, org uuid.UUID, at, written time.Time) {
		e.secret(t, org, e.session(t, org, at, written), written)
	},
	"secret of a session that is gone": func(t *testing.T, e retEnv, org uuid.UUID, _, written time.Time) {
		e.secret(t, org, uuid.New(), written)
	},
}

// session is a session of org that ran from start to end.
func (e retEnv) session(t *testing.T, org uuid.UUID, start, end time.Time) (id uuid.UUID) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(t.Context(), `INSERT INTO session (org_id, client_ip, started_at, ended_at, end_reason)
		VALUES ($1, '127.0.0.1', $2, $3, 'closed') RETURNING id`, org, start, end).Scan(&id))
	return id
}

func (e retEnv) secret(t *testing.T, org, session uuid.UUID, written time.Time) {
	t.Helper()
	e.exec(t, `INSERT INTO audit_event (org_id, actor_kind, action, data, created_at)
		VALUES ($1, 'gateway', 'secret.fetch', jsonb_build_object('session_id', $2::text), $3)`, org, session.String(), written)
}

// deny writes a refusal with the time of the gateway as session.Deny does.
func (e retEnv) deny(t *testing.T, org uuid.UUID, action string, at, written time.Time) {
	t.Helper()
	e.exec(t, "INSERT INTO audit_event (org_id, actor_kind, action, data, created_at) VALUES ($1, 'gateway', $2, jsonb_build_object('at', $3::text), $4)",
		org, action, at.UTC().Format(time.RFC3339), written)
}

// late is the number of events of lateKinds of org that the parents have.
func (e retEnv) late(t *testing.T, org uuid.UUID) (n int) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM query_event WHERE org_id = $1)
		+ (SELECT count(*) FROM audit_event WHERE org_id = $1 AND action IN ('session.deny', 'session.command_denied', 'secret.fetch'))`, org).Scan(&n))
	return n
}

// keptMonths is what reg counts as kept for reason, "" for nothing.
func keptMonths(reg *metrics.Registry, reason string) string {
	w := httptest.NewRecorder()
	reg.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	_, n, _ := strings.Cut(w.Body.String(), `werbot_audit_retention_kept_total{reason="`+reason+`"} `)
	n, _, _ = strings.Cut(n, "\n")
	return n
}

// in2035 is noon of a day of 2035.
func in2035(m time.Month, d int) time.Time { return time.Date(2035, m, d, 12, 0, 0, 0, time.UTC) }

// newLateEnv has the months February to May of 2035 and two organizations.
func newLateEnv(t *testing.T) (e retEnv, a, b uuid.UUID) {
	t.Helper()
	e = newRetEnv(t)
	for _, parent := range []string{"audit_event", "query_event"} {
		e.exec(t, "SELECT werbot_month_partitions($1, '2035-02-15+00', '2035-05-15+00')", parent)
	}
	return e, dbtest.Org(t, e.pool), dbtest.Org(t, e.pool)
}

// runIn2035 runs the retention of 30 days in July 2035: every month is due.
func (e retEnv) runIn2035(ctx context.Context, holds *audit.Holds, reg *metrics.Registry) error {
	return audit.NewRetention(e.pool, 720*time.Hour, holds, reg, slog.New(slog.DiscardHandler)).Run(ctx, in2035(7, 1))
}

// TestAuditRetentionKeepsLateEvents: a month stays while it has an event that happened
// within a hold of its organization, whenever its row was written. A hold of another
// time or of B, who has no such event, does not keep it, and neither does a released one.
func TestAuditRetentionKeepsLateEvents(t *testing.T) {
	for name, write := range lateKinds {
		t.Run(name, func(t *testing.T) {
			e, a, b := newLateEnv(t)
			write(t, e, a, in2035(3, 9), in2035(4, 2))
			write(t, e, b, in2035(4, 1), in2035(4, 2))
			for hold, tc := range map[string]struct {
				w    recordings.Window
				kept bool
			}{
				"of A":           {recordings.Window{OrgID: a, From: in2035(3, 1), To: in2035(3, 10)}, true},
				"of everybody":   {recordings.Window{From: in2035(3, 1), To: in2035(3, 10)}, true},
				"without a from": {recordings.Window{OrgID: a, To: in2035(3, 10)}, true},
			} {
				reg := metrics.NewRegistry()
				require.NoError(t, e.runIn2035(t.Context(), asHolds(func(context.Context) ([]recordings.Window, error) { return []recordings.Window{tc.w}, nil }), reg), hold)
				assert.Equal(t, tc.kept, e.late(t, a) == 1, hold)
				assert.Equal(t, 1, e.late(t, b), "%s: the month is that of B too", hold)
				assert.NotEmpty(t, keptMonths(reg, "held"))
				assert.Empty(t, keptMonths(reg, "timeout")+keptMonths(reg, "busy"))
			}
			if name == "secret of a session that is gone" {
				return // nobody knows when it was
			}
			require.NoError(t, e.runIn2035(t.Context(), asHolds(func(context.Context) ([]recordings.Window, error) {
				return []recordings.Window{{OrgID: a, From: in2035(2, 1), To: in2035(2, 28)}, {OrgID: b, From: in2035(3, 1), To: in2035(3, 10)}}, nil
			}), metrics.NewRegistry()))
			assert.Zero(t, e.late(t, a)+e.late(t, b))
			assert.False(t, e.exists(t, "query_event_203504") || e.exists(t, "audit_event_203504"))
		})
	}
}

// TestAuditRetentionKeepsEarlyRows: the clock of a gateway can be ahead, so an event can
// be written in the month before it happened.
func TestAuditRetentionKeepsEarlyRows(t *testing.T) {
	e, a, b := newLateEnv(t)
	for _, org := range []uuid.UUID{a, b} {
		lateKinds["refused connection"](t, e, org, in2035(4, 1), in2035(3, 31))
	}
	window := recordings.Window{OrgID: a, From: in2035(4, 1), To: in2035(4, 2)}
	require.NoError(t, e.runIn2035(t.Context(), asHolds(func(context.Context) ([]recordings.Window, error) { return []recordings.Window{window}, nil }), metrics.NewRegistry()))
	assert.True(t, e.exists(t, "audit_event_203503"))
	assert.Equal(t, 1, e.late(t, a))
	window.From, window.To = in2035(4, 10), in2035(4, 12)
	require.NoError(t, e.runIn2035(t.Context(), asHolds(func(context.Context) ([]recordings.Window, error) { return []recordings.Window{window}, nil }), metrics.NewRegistry()))
	assert.False(t, e.exists(t, "audit_event_203503"))
	assert.Zero(t, e.late(t, a)+e.late(t, b))
}

// TestOrgRetentionKeepsLateEvents: the deletion by plan goes by the time of the event
// too. B, with the same rows and a hold of another time, loses them.
func TestOrgRetentionKeepsLateEvents(t *testing.T) {
	for name, write := range lateKinds {
		t.Run(name, func(t *testing.T) {
			e := newOrgEnv(t)
			for _, org := range []uuid.UUID{e.a, e.b} {
				write(t, e.retEnv, org, e.ago(80), e.ago(60))
				e.plans.days[org] = 30
			}
			e.holds = []recordings.Window{{OrgID: e.a, From: e.ago(90), To: e.ago(70)}, {OrgID: e.b, From: e.ago(5)}}
			e.runOrgs(t, 0)
			assert.Equal(t, 1, e.late(t, e.a))
			assert.Zero(t, e.late(t, e.b))
			e.holds = nil
			e.runOrgs(t, 0)
			assert.Zero(t, e.late(t, e.a), "released")
		})
	}
}

// TestAuditRetentionSearchLimit: a month that cannot be searched in time stays, the
// others go on, and the operator sees it apart from the months of a hold.
func TestAuditRetentionSearchLimit(t *testing.T) {
	e, a, b := newLateEnv(t)
	for _, org := range []uuid.UUID{a, b} {
		e.queryAt(t, org, "query", in2035(4, 2))
	}
	var logs strings.Builder
	reg := metrics.NewRegistry()
	holds := asHolds(func(context.Context) ([]recordings.Window, error) {
		return []recordings.Window{{OrgID: a, From: in2035(1, 1), To: in2035(1, 2)}}, nil
	})
	r := audit.NewRetention(e.pool, 720*time.Hour, holds, reg, slog.New(slog.NewTextHandler(&logs, nil)))
	r.SetSearchLimit(300 * time.Millisecond)
	tx := e.hold(t, "LOCK TABLE query_event_203504 IN ACCESS EXCLUSIVE MODE") // the search waits
	require.NoError(t, r.Run(t.Context(), in2035(7, 1)))
	require.NoError(t, tx.Rollback(t.Context()))
	assert.Equal(t, 1, e.late(t, a))
	assert.Equal(t, 1, e.late(t, b))
	assert.False(t, e.exists(t, "query_event_203503"), "the other months go")
	assert.Equal(t, "1", keptMonths(reg, "timeout"))
	assert.Empty(t, keptMonths(reg, "held"))
	assert.Contains(t, logs.String(), `level=WARN msg="audit retention: partition kept, it could not be checked or locked in time" table=query_event_203504 reason=timeout`)

	require.NoError(t, r.Run(t.Context(), in2035(7, 1)))
	assert.False(t, e.exists(t, "query_event_203504"), "the next run searches again")
}
