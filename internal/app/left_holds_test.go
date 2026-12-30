package app

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/tenancy"
)

// leftRig is a server whose build has no module with holds, a year of audit retention
// for the installation and a day of both retentions for each organization by plan. A
// and B have the same data: events in two months of long ago and three days ago, and two
// recordings, both due, that ended two days and 100 days ago.
type leftRig struct {
	retentionRig
	reg        *metrics.Registry
	held, next time.Time // the first days of two months, the held one and the one before it
}

func newLeftRig(t *testing.T) leftRig {
	t.Helper()
	month := time.Now().UTC().AddDate(-2, 0, 0)
	month = time.Date(month.Year(), month.Month(), 1, 0, 0, 0, 0, time.UTC)
	r := leftRig{retentionRig: retentionRig{storageRig: storageRig{stage4: newStage4(t, slog.New(slog.DiscardHandler))},
		src: &downPlans{planSource: newPlanSource()}}, reg: metrics.NewRegistry(), held: month, next: month.AddDate(0, -1, 0)}
	r.a, r.b = dbtest.Seed(t, r.pool), dbtest.Seed(t, r.pool)
	require.NoError(t, r.d.Plans.SetSource(r.src))
	for _, at := range []time.Time{r.held, r.next, time.Now().AddDate(0, 0, -3)} {
		r.exec(t, "SELECT werbot_month_partitions(p, $1::timestamptz, $1::timestamptz) FROM unnest('{audit_event,query_event}'::text[]) p", at)
		for _, f := range []dbtest.Fixture{r.a, r.b} {
			r.exec(t, "INSERT INTO audit_event (org_id, actor_kind, action, created_at) VALUES ($1, 'system', 'member.invite', $2)", f.OrgID, at.Add(time.Hour))
			r.exec(t, "INSERT INTO query_event (org_id, session_id, t, kind, created_at) VALUES ($1, uuidv7(), $2, 'query', $2)", f.OrgID, at.Add(time.Hour))
		}
	}
	for _, f := range []dbtest.Fixture{r.a, r.b} {
		r.keepDays(f.OrgID, 1)
		r.recording(t, f)
		r.exec(t, "UPDATE session SET started_at = now() - interval '101 days', ended_at = now() - interval '100 days' WHERE id = $1", r.recording(t, f))
	}

	workers, logger := river.NewWorkers(), slog.New(slog.DiscardHandler)
	registerAuditExport(workers, export.Deps{Pool: r.pool, Keys: r.d.Keys, Metrics: r.reg, Logger: logger}, 365*24*time.Hour,
		session.StaticStores(noObjects{recstore.NewFS(t.TempDir()), func() {}}, "fs"), r.d.registries.Locks, r.d.Limits)
	client, err := jobs.NewClient(r.pool, workers, nil, logger, tenancy.Middleware(tenancy.SystemJobs, logger))
	require.NoError(t, err)
	r.d.Jobs = client
	r.work(t)
	return r
}

func (r leftRig) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := r.sys.Exec(t.Context(), sql, args...)
	require.NoError(t, err, sql)
}

func (r leftRig) asOwner(t *testing.T, sql string) {
	t.Helper()
	_, err := dbtest.OwnerPool(t, r.pool).Exec(t.Context(), sql)
	require.NoError(t, err, sql)
}

// hold leaves the table of the module worm, with an active hold of f over the held
// month and a released one of B over all time.
func (r leftRig) hold(t *testing.T, f dbtest.Fixture) {
	t.Helper()
	r.asOwner(t, `CREATE TABLE ee_legal_hold (org_id uuid NOT NULL REFERENCES organization ON DELETE CASCADE,
			from_ts timestamptz NOT NULL, to_ts timestamptz NOT NULL, released_at timestamptz);
		SELECT werbot_org_rls('ee_legal_hold')`)
	r.exec(t, "INSERT INTO ee_legal_hold (org_id, from_ts, to_ts) VALUES ($1, $2, $3)", f.OrgID, r.held, r.held.AddDate(0, 0, 9))
	r.exec(t, "INSERT INTO ee_legal_hold (org_id, from_ts, to_ts, released_at) VALUES ($1, now() - interval '9 years', now(), now())", r.b.OrgID)
}

// months says which of the two old months have their audit table still.
func (r leftRig) months(t *testing.T) (held, next bool) {
	t.Helper()
	require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT to_regclass('audit_event_' || $1) IS NOT NULL, to_regclass('audit_event_' || $2) IS NOT NULL",
		r.held.Format("200601"), r.next.Format("200601")).Scan(&held, &next))
	return held, next
}

// fails runs args until its first attempt has failed and returns the error.
func (r leftRig) fails(t *testing.T, args river.JobArgs) (text string) {
	t.Helper()
	res, err := r.d.Jobs.Insert(t.Context(), args, nil)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		var state string
		require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT state, coalesce(errors[1]->>'error', '') FROM river_job WHERE id = $1", res.Job.ID).Scan(&state, &text))
		require.NotEqual(t, "completed", state)
		return text != ""
	}, 20*time.Second, 20*time.Millisecond)
	return text
}

// kept is the number of recordings that the retention counted as held.
func (r leftRig) kept(t *testing.T) string {
	t.Helper()
	w := httptest.NewRecorder()
	r.reg.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	_, n, _ := strings.Cut(w.Body.String(), `werbot_recording_retention_skipped_total{reason="held"} `)
	n, _, _ = strings.Cut(n, "\n")
	return n
}

// everything is what an organization of leftRig has: audit events, query events and recordings.
var everything = [3]int{3, 3, 2}

// TestCommunityRecordingRetentionKeepsHeld: an organization with an active hold that a
// module left loses no recording, neither one in the range of the hold nor another,
// until the hold is released. A released hold of B keeps nothing.
func TestCommunityRecordingRetentionKeepsHeld(t *testing.T) {
	r := newLeftRig(t)
	r.hold(t, r.a)
	r.exec(t, "UPDATE ee_legal_hold SET from_ts = now() - interval '102 days', to_ts = now() - interval '99 days' WHERE released_at IS NULL")
	require.Equal(t, everything, r.left(t, r.b))
	r.job(t, session.RecordingRetentionArgs{})
	assert.Equal(t, everything, r.left(t, r.a))
	assert.Equal(t, [3]int{3, 3, 0}, r.left(t, r.b), "control: its recordings are due")
	assert.Equal(t, "2", r.kept(t))

	r.exec(t, "UPDATE ee_legal_hold SET released_at = now()")
	r.job(t, session.RecordingRetentionArgs{})
	assert.Equal(t, [3]int{3, 3, 0}, r.left(t, r.a))
}

// TestCommunityAuditRetentionKeepsHeld: the month of a hold that a module left stays
// for all, and the events of its organization from the start of the hold on. The
// month before goes, and so do the events of B by its own retention.
func TestCommunityAuditRetentionKeepsHeld(t *testing.T) {
	r := newLeftRig(t)
	r.hold(t, r.a)
	require.Equal(t, everything, r.left(t, r.b))
	r.job(t, audit.RetentionArgs{})
	held, next := r.months(t)
	assert.True(t, held)
	assert.False(t, next)
	assert.Equal(t, [3]int{2, 2, 2}, r.left(t, r.a), "only those of the month before are gone")
	assert.Equal(t, [3]int{0, 0, 2}, r.left(t, r.b))

	r.exec(t, "UPDATE ee_legal_hold SET released_at = now()")
	r.job(t, audit.RetentionArgs{})
	held, _ = r.months(t)
	assert.False(t, held)
	assert.Equal(t, [3]int{0, 0, 2}, r.left(t, r.a))
}

// TestHoldsUnreadableDeletesNothing: a table of holds that is not as expected, or that
// may not be read, stops both retentions for every organization, with an error.
func TestHoldsUnreadableDeletesNothing(t *testing.T) {
	r := newLeftRig(t)
	r.hold(t, r.a)
	for name, sql := range map[string][2]string{
		"no column to_ts": {"ALTER TABLE ee_legal_hold RENAME to_ts TO until", "ALTER TABLE ee_legal_hold RENAME until TO to_ts"},
		"no right":        {"REVOKE SELECT ON ee_legal_hold FROM werbot_system", "GRANT SELECT ON ee_legal_hold TO werbot_system"},
	} {
		r.asOwner(t, sql[0])
		for _, args := range []river.JobArgs{session.RecordingRetentionArgs{}, audit.RetentionArgs{}} {
			assert.Contains(t, r.fails(t, args), "legal holds in the table public.ee_legal_hold: ", "%s: %s", name, args.Kind())
		}
		held, next := r.months(t)
		assert.True(t, held && next, name)
		assert.Equal(t, everything, r.left(t, r.a), name)
		assert.Equal(t, everything, r.left(t, r.b), name)
		r.asOwner(t, sql[1])
	}
	r.job(t, session.RecordingRetentionArgs{})
	r.job(t, audit.RetentionArgs{})
	assert.Equal(t, [3]int{}, r.left(t, r.b), "control")
}

// TestCommunityRecordingRetentionHoldBeingSet: while somebody sets a hold, in whatever build,
// no recording goes: the lock is that of the table. The next run deletes them when nothing
// came of it.
func TestCommunityRecordingRetentionHoldBeingSet(t *testing.T) {
	r := newLeftRig(t)
	r.hold(t, r.b)
	r.exec(t, "UPDATE ee_legal_hold SET released_at = now()")
	tx, err := r.sys.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = tx.Exec(t.Context(), "INSERT INTO ee_legal_hold (org_id, from_ts, to_ts) VALUES ($1, now() - interval '1 year', now())", r.a.OrgID)
	require.NoError(t, err)
	r.job(t, session.RecordingRetentionArgs{})
	assert.Equal(t, everything, r.left(t, r.a))
	assert.Equal(t, everything, r.left(t, r.b))
	require.NoError(t, tx.Rollback(t.Context()))
	r.job(t, session.RecordingRetentionArgs{})
	assert.Equal(t, [3]int{3, 3, 0}, r.left(t, r.a))
	assert.Equal(t, [3]int{3, 3, 0}, r.left(t, r.b))
}

// TestHoldsWithoutTable: where no module ever had holds both retentions delete what is due.
func TestHoldsWithoutTable(t *testing.T) {
	r := newLeftRig(t)
	require.Equal(t, everything, r.left(t, r.b))
	r.job(t, session.RecordingRetentionArgs{})
	r.job(t, audit.RetentionArgs{})
	held, next := r.months(t)
	assert.False(t, held || next)
	assert.Equal(t, [3]int{}, r.left(t, r.a))
	assert.Equal(t, [3]int{}, r.left(t, r.b))
	assert.Empty(t, r.kept(t))
}

// TestModuleHookAndTable: a build with a lock hook asks the hook alone which recordings are
// held: it says that nothing of A is, and all of B. Events are kept by both, the hook
// and the table. Both deletions lock the table, so nothing goes while it cannot be read.
func TestModuleHookAndTable(t *testing.T) {
	r := newLeftRig(t)
	r.hold(t, r.a)
	r.d.registries.Locks.Add(&holdAll{org: r.b.OrgID}, func(context.Context, uuid.UUID) bool { return false })
	r.job(t, session.RecordingRetentionArgs{})
	assert.Equal(t, [3]int{3, 3, 0}, r.left(t, r.a))
	assert.Equal(t, everything, r.left(t, r.b))
	assert.Equal(t, "2", r.kept(t))

	r.recording(t, r.a)
	r.asOwner(t, "REVOKE SELECT ON ee_legal_hold FROM werbot_system")
	for _, args := range []river.JobArgs{session.RecordingRetentionArgs{}, audit.RetentionArgs{}} {
		assert.Contains(t, r.fails(t, args), "legal holds in the table public.ee_legal_hold: ", args.Kind())
	}
	assert.Equal(t, [3]int{3, 3, 1}, r.left(t, r.a))

	r.asOwner(t, "GRANT SELECT ON ee_legal_hold TO werbot_system")
	r.job(t, session.RecordingRetentionArgs{})
	r.job(t, audit.RetentionArgs{})
	assert.Equal(t, [3]int{2, 2, 0}, r.left(t, r.a), "from the start of the hold in the table on")
	assert.Equal(t, everything, r.left(t, r.b))
	r.exec(t, "UPDATE ee_legal_hold SET released_at = now()")
	r.job(t, audit.RetentionArgs{})
	assert.Equal(t, [3]int{}, r.left(t, r.a))
	assert.Equal(t, everything, r.left(t, r.b), "the hook")
}
