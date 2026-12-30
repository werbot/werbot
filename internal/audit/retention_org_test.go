package audit_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/sdk/recordings"
)

// TestAuditRetentionPerOrg: the plan of A deletes the events of A older than
// its days in both tables, whole UTC days; B without a limit and the events
// of no organization keep theirs.
func TestAuditRetentionPerOrg(t *testing.T) {
	e := newOrgEnv(t)
	e.events(t, e.a, 90, 31, 29, 1)
	e.events(t, e.b, 90, 31, 29, 1)
	e.exec(t, "INSERT INTO audit_event (actor_kind, action, created_at) VALUES ('system', 'member.invite', $1)", e.ago(90))
	edge := e.ago(30).UTC().Truncate(day) // the first day that is kept
	e.auditAt(t, e.a, "edge.kept", edge)
	e.auditAt(t, e.a, "edge.deleted", edge.Add(-time.Microsecond))
	e.plans.days[e.a] = 30

	e.runOrgs(t, 0)
	e.left(t, e.a, 29, 1)
	e.left(t, e.b, 90, 31, 29, 1)
	assert.Equal(t, []int{90}, e.ages(t, "audit_event", nil), "no organization, no plan")
	var kept []string
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT array_agg(action) FROM audit_event WHERE action LIKE 'edge.%'").Scan(&kept))
	assert.Equal(t, []string{"edge.kept"}, kept)
}

// TestAuditRetentionPerOrgTwoPlans: each organization is cut by its own plan.
func TestAuditRetentionPerOrgTwoPlans(t *testing.T) {
	e := newOrgEnv(t)
	for _, org := range []uuid.UUID{e.a, e.b} {
		e.events(t, org, 80, 50, 20, 5)
	}
	e.plans.days[e.a], e.plans.days[e.b] = 7, 60
	e.runOrgs(t, 0)
	e.left(t, e.a, 5)
	e.left(t, e.b, 50, 20, 5)
}

// TestAuditRetentionInstallationShorter: with a retention of the installation
// that is as short as the plan or shorter, no organization loses single rows.
func TestAuditRetentionInstallationShorter(t *testing.T) {
	e := newOrgEnv(t)
	e.events(t, e.a, 90, 31, 5)
	e.plans.days[e.a] = 30
	for _, setting := range []time.Duration{10 * day, 30 * day} {
		e.runOrgs(t, setting)
		e.left(t, e.a, 90, 31, 5)
	}
	e.runOrgs(t, 60*day)
	e.left(t, e.a, 5)
}

// TestOrgRetentionNoPlans: without plans nothing is asked or deleted.
func TestOrgRetentionNoPlans(t *testing.T) {
	e := newOrgEnv(t)
	e.events(t, e.a, 90)
	r := audit.NewOrgRetention(e.pool, 10*day, nil, asHolds(func(context.Context) ([]recordings.Window, error) {
		return nil, errors.New("not asked")
	}), slog.New(slog.DiscardHandler))
	require.NoError(t, r.Run(t.Context(), e.now))
	e.left(t, e.a, 90)
}

// TestOrgRetentionError: a plan that is not known, or whose limit cannot be
// read in the transaction, deletes nothing of A; B goes on.
func TestOrgRetentionError(t *testing.T) {
	for name, fail := range map[string]func(p *orgPlans, org uuid.UUID){
		"plan":  func(p *orgPlans, org uuid.UUID) { p.errs[org] = errors.New("source down") },
		"limit": func(p *orgPlans, org uuid.UUID) { p.inTx[org] = errors.New("db down") },
	} {
		t.Run(name, func(t *testing.T) {
			e := newOrgEnv(t)
			e.events(t, e.a, 90, 31, 5)
			e.events(t, e.b, 90, 31, 5)
			e.plans.days[e.a], e.plans.days[e.b] = 30, 30
			fail(e.plans, e.a)
			var logs bytes.Buffer
			r := audit.NewOrgRetention(e.pool, 0, e.plans.keep, nil, slog.New(slog.NewTextHandler(&logs, nil)))
			require.NoError(t, r.Run(t.Context(), e.now))
			assert.Regexp(t, `level=WARN msg="audit retention: organization skipped" org_id=`+e.a.String()+` err=".* down"`, logs.String())
			assert.NotContains(t, logs.String(), `skipped" org_id=`+e.b.String())
			e.left(t, e.a, 90, 31, 5)
			e.left(t, e.b, 5)

			clear(e.plans.errs)
			clear(e.plans.inTx)
			e.runOrgs(t, 0)
			e.left(t, e.a, 5)
		})
	}
}

// TestOrgRetentionHoldPerOrg: a hold of A keeps the events of A from its start
// on and none of B; the days before it go.
func TestOrgRetentionHoldPerOrg(t *testing.T) {
	setup := func(t *testing.T) *orgEnv {
		e := newOrgEnv(t)
		for _, org := range []uuid.UUID{e.a, e.b} {
			e.events(t, org, 100, 80, 60, 40, 5)
			e.plans.days[org] = 30
		}
		return e
	}
	for name, tc := range map[string]struct {
		window func(e *orgEnv) recordings.Window
		a      []int
	}{
		"inside":       {func(e *orgEnv) recordings.Window { return recordings.Window{From: e.ago(70), To: e.ago(50)} }, []int{60, 40, 5}},
		"open end":     {func(e *orgEnv) recordings.Window { return recordings.Window{From: e.ago(85)} }, []int{80, 60, 40, 5}},
		"open start":   {func(e *orgEnv) recordings.Window { return recordings.Window{To: e.ago(50)} }, []int{100, 80, 60, 40, 5}},
		"no bounds":    {func(*orgEnv) recordings.Window { return recordings.Window{} }, []int{100, 80, 60, 40, 5}},
		"ended before": {func(e *orgEnv) recordings.Window { return recordings.Window{To: e.ago(110)} }, []int{5}},
		"kept anyway":  {func(e *orgEnv) recordings.Window { return recordings.Window{From: e.ago(10)} }, []int{5}},
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			w := tc.window(e)
			w.OrgID = e.a
			e.holds = []recordings.Window{w}
			e.runOrgs(t, 0)
			e.left(t, e.a, tc.a...)
			e.left(t, e.b, 5)
			e.holds = nil
			e.runOrgs(t, 0)
			e.left(t, e.a, 5) // released: the next run deletes them
		})
	}
	t.Run("two windows", func(t *testing.T) {
		e := setup(t)
		e.holds = []recordings.Window{{OrgID: e.a, From: e.ago(45), To: e.ago(35)}, {OrgID: e.a, From: e.ago(85), To: e.ago(75)}}
		e.runOrgs(t, 0)
		e.left(t, e.a, 80, 60, 40, 5)
	})
	t.Run("window without an organization", func(t *testing.T) {
		e := setup(t)
		e.holds = []recordings.Window{{From: e.ago(85)}}
		e.runOrgs(t, 0)
		e.left(t, e.a, 80, 60, 40, 5)
		e.left(t, e.b, 80, 60, 40, 5)
	})
	t.Run("windows cannot be read", func(t *testing.T) {
		e := setup(t)
		failing := func(context.Context) ([]recordings.Window, error) { return nil, errors.New("db down") }
		require.NoError(t, audit.NewOrgRetention(e.pool, 0, e.plans.keep, asHolds(failing), slog.New(slog.DiscardHandler)).Run(t.Context(), e.now))
		e.left(t, e.a, 100, 80, 60, 40, 5)
		e.left(t, e.b, 100, 80, 60, 40, 5)
	})
}

// TestOrgRetentionHoldDuringRun: a hold set while the run deletes keeps every
// day the run has not reached.
func TestOrgRetentionHoldDuringRun(t *testing.T) {
	e := newOrgEnv(t)
	e.events(t, e.a, 100, 80, 60, 5)
	e.plans.days[e.a] = 30
	reads := 0
	holds := func(context.Context) ([]recordings.Window, error) {
		if reads++; reads <= 4 { // the first day of both tables, before and after its DELETE
			return nil, nil
		}
		return []recordings.Window{{OrgID: e.a}}, nil
	}
	require.NoError(t, audit.NewOrgRetention(e.pool, 0, e.plans.keep, asHolds(holds), slog.New(slog.DiscardHandler)).Run(t.Context(), e.now))
	e.left(t, e.a, 80, 60, 5)
}

// TestOrgRetentionHoldWithinDay: a hold that starts in the middle of a day
// keeps the events of that day from its start on.
func TestOrgRetentionHoldWithinDay(t *testing.T) {
	e := newOrgEnv(t)
	at := func(hour int) time.Time { return e.ago(60).UTC().Truncate(day).Add(time.Duration(hour) * time.Hour) }
	for _, hour := range []int{1, 5, 13, 20} {
		e.auditAt(t, e.a, "member.invite", at(hour))
		e.queryAt(t, e.a, "query", at(hour))
	}
	e.plans.days[e.a] = 30
	hours := func(table string) (out []int) {
		require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT array_agg(extract(hour FROM created_at AT TIME ZONE 'UTC')::int ORDER BY created_at) FROM "+table+
			" WHERE org_id = $1", e.a).Scan(&out))
		return out
	}
	e.holds = []recordings.Window{{OrgID: e.a, From: at(12), To: at(14)}}
	e.runOrgs(t, 0)
	assert.Equal(t, []int{13, 20}, hours("audit_event"))
	assert.Equal(t, []int{13, 20}, hours("query_event"))
	e.holds = nil
	e.runOrgs(t, 0)
	e.left(t, e.a)
}

// TestOrgRetentionHoldLateIngest: a query that ran within the hold and was
// written to query_event after its end is held too, also when it is not the
// first row of its day.
func TestOrgRetentionHoldLateIngest(t *testing.T) {
	e := newOrgEnv(t)
	noon := e.ago(60).UTC().Truncate(day).Add(12 * time.Hour)
	e.queryAt(t, e.a, "query", noon.Add(-time.Hour)) // ran and written after the hold
	e.exec(t, "INSERT INTO query_event (org_id, session_id, t, kind, created_at) VALUES ($1, uuidv7(), $2, 'query', $3)", e.a, e.ago(80), noon)
	e.plans.days[e.a] = 30
	e.holds = []recordings.Window{{OrgID: e.a, From: e.ago(90), To: e.ago(70)}}
	e.runOrgs(t, 0)
	assert.Len(t, e.ages(t, "query_event", &e.a), 2)
	e.holds = nil
	e.runOrgs(t, 0)
	assert.Empty(t, e.ages(t, "query_event", &e.a))
}
