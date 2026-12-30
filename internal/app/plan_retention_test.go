package app

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/recordings"
)

// downPlans are the plans of a source that can go down.
type downPlans struct {
	*planSource
	down atomic.Bool
}

func (s *downPlans) Plan(ctx context.Context, orgID uuid.UUID) (sdk.Plan, error) {
	if s.down.Load() {
		return sdk.Plan{}, errors.New("source down")
	}
	return s.planSource.Plan(ctx, orgID)
}

// holdAll is a lock hook that holds everything of one organization; onWindows,
// if set, runs before the windows are read.
type holdAll struct {
	org       uuid.UUID
	onWindows func()
}

func (h *holdAll) OnFinish(context.Context, recordings.Recording) (time.Time, error) {
	return time.Time{}, nil
}

func (h *holdAll) Held(_ context.Context, r recordings.Recording) (bool, error) {
	return r.OrgID == h.org, nil
}

func (h *holdAll) HoldWindows(context.Context) ([]recordings.Window, error) {
	if h.onWindows != nil {
		h.onWindows()
	}
	if h.org == uuid.Nil {
		return nil, nil
	}
	return []recordings.Window{{OrgID: h.org}}, nil
}

// retentionRig are the services of a server without a retention of its own,
// two organizations with plans and a source that can go down.
type retentionRig struct {
	storageRig
	src  *downPlans
	hold *holdAll
}

func newRetentionRig(t *testing.T) retentionRig {
	t.Helper()
	r := retentionRig{storageRig: storageRig{stage4: newStage4(t, slog.New(slog.DiscardHandler))},
		src: &downPlans{planSource: newPlanSource()}, hold: &holdAll{}}
	r.a, r.b = dbtest.Seed(t, r.pool), dbtest.Seed(t, r.pool)
	require.NoError(t, r.d.Plans.SetSource(r.src))
	r.d.registries.Locks.Add(r.hold, func(context.Context, uuid.UUID) bool { return false }) // no plan has worm
	_, err := r.sys.Exec(t.Context(), "SELECT werbot_month_partitions(p, now() - interval '9 days', now()) FROM unnest('{audit_event,query_event}'::text[]) p")
	require.NoError(t, err)
	r.work(t)
	return r
}

// keepDays gives org a plan that keeps audit events and recordings for n days.
func (r retentionRig) keepDays(org uuid.UUID, n int64) {
	r.src.set(org, sdk.Plan{Limits: map[sdk.Limit]int64{sdk.LimitAuditRetentionDays: n, sdk.LimitRecordingRetentionDays: n}})
	r.d.Plans.Invalidate(org)
}

// old writes an audit event, a query event and a recording of f, two days old.
func (r retentionRig) old(t *testing.T, f dbtest.Fixture) {
	t.Helper()
	r.recording(t, f)
	for _, sql := range []string{
		"INSERT INTO audit_event (org_id, actor_kind, action, created_at) VALUES ($1, 'system', 'member.invite', now() - interval '2 days')",
		"INSERT INTO query_event (org_id, session_id, t, kind, created_at) VALUES ($1, uuidv7(), now() - interval '2 days', 'query', now() - interval '2 days')",
	} {
		_, err := r.sys.Exec(t.Context(), sql, f.OrgID)
		require.NoError(t, err)
	}
}

// retain runs both retentions; a pass that cannot learn a plan fails and is
// retried, so recordings go through the function of the job.
func (r retentionRig) retain(t *testing.T) error {
	t.Helper()
	r.job(t, audit.RetentionArgs{})
	_, err := r.recordings(t, func() {})
	return err
}

// recordings runs the retention of recordings with onDelete before each one.
func (r retentionRig) recordings(t *testing.T, onDelete func()) (int, error) {
	t.Helper()
	return session.ApplyRecordingRetention(t.Context(), r.pool, session.StaticStores(noObjects{recstore.NewFS(t.TempDir()), onDelete}, "fs"), r.d.Keys, r.d.registries.Locks,
		keepRecordings(r.d.Limits), time.Now(), nil)
}

// noObjects is a recording store without objects: it only names them.
type noObjects struct {
	session.RecordingStore
	onDelete func()
}

func (s noObjects) Delete(context.Context, uuid.UUID, uuid.UUID, []recordings.Object) error {
	s.onDelete()
	return nil
}

// left counts the old audit events, query events and recordings of f.
func (r retentionRig) left(t *testing.T, f dbtest.Fixture) (n [3]int) {
	t.Helper()
	require.NoError(t, r.sys.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = 'member.invite'),
		(SELECT count(*) FROM query_event WHERE org_id = $1), (SELECT count(*) FROM recording WHERE org_id = $1)`, f.OrgID).Scan(&n[0], &n[1], &n[2]))
	return n
}

var (
	allLeft = [3]int{1, 1, 1}
	allGone = [3]int{}
)

// TestRetentionBadPlanValueDeletesNothing: a plan with a retention of 0 or
// below deletes nothing while the settings keep everything.
func TestRetentionBadPlanValueDeletesNothing(t *testing.T) {
	r := newRetentionRig(t)
	r.old(t, r.a)
	for _, days := range []int64{0, -1} {
		r.old(t, r.b)
		r.keepDays(r.a.OrgID, days)
		r.keepDays(r.b.OrgID, 1)
		require.NoError(t, r.retain(t))
		assert.Equal(t, allLeft, r.left(t, r.a), "%d days", days)
		assert.Equal(t, allGone, r.left(t, r.b), "positive control: B keeps a day")
	}
}

// TestRetentionUnconfirmedPlan: while the source of plans is down neither a
// last known nor an unknown plan deletes anything.
func TestRetentionUnconfirmedPlan(t *testing.T) {
	r := newRetentionRig(t)
	r.old(t, r.a)
	r.old(t, r.b)
	r.keepDays(r.a.OrgID, 1)
	r.keepDays(r.b.OrgID, 1)
	plan, known := r.d.Plans.Get(t.Context(), r.a.OrgID)
	require.True(t, known)
	require.EqualValues(t, 1, plan.Limits[sdk.LimitAuditRetentionDays], "the plan of A is known, that of B is not")

	r.src.down.Store(true)
	require.ErrorContains(t, r.retain(t), "org plan not confirmed")
	assert.Equal(t, allLeft, r.left(t, r.a))
	assert.Equal(t, allLeft, r.left(t, r.b))

	r.src.down.Store(false)
	require.NoError(t, r.retain(t))
	assert.Equal(t, allGone, r.left(t, r.a))
	assert.Equal(t, allGone, r.left(t, r.b))
}

// TestRetentionHoldWithoutWorm: a hold of A keeps its events and recordings
// although its plan has no worm; B is not held.
func TestRetentionHoldWithoutWorm(t *testing.T) {
	r := newRetentionRig(t)
	for _, f := range []dbtest.Fixture{r.a, r.b} {
		r.old(t, f)
		r.keepDays(f.OrgID, 1)
	}
	r.hold.org = r.a.OrgID
	require.NoError(t, r.retain(t))
	assert.Equal(t, allLeft, r.left(t, r.a))
	assert.Equal(t, allGone, r.left(t, r.b))
	r.hold.org = uuid.Nil
	require.NoError(t, r.retain(t))
	assert.Equal(t, allGone, r.left(t, r.a), "released")
}

// TestRecordingRetentionJobPlan: the recording.retention job reads the plan.
func TestRecordingRetentionJobPlan(t *testing.T) {
	r := newRetentionRig(t)
	r.old(t, r.a)
	r.old(t, r.b)
	r.keepDays(r.a.OrgID, 1)
	r.job(t, session.RecordingRetentionArgs{})
	assert.Equal(t, 0, r.left(t, r.a)[2])
	assert.Equal(t, 1, r.left(t, r.b)[2], "B has no limit")
}

// TestRetentionPlanRaisedMeanwhile: a plan raised while its organization has
// its turn deletes nothing more: no other day, no other recording. The control
// invalidates nothing and loses them all.
func TestRetentionPlanRaisedMeanwhile(t *testing.T) {
	for name, raised := range map[string]bool{"control": false, "raised": true} {
		t.Run(name, func(t *testing.T) {
			r := newRetentionRig(t)
			raise := func(at int) func() {
				n := 0
				return func() {
					if n++; raised && n == at {
						r.keepDays(r.a.OrgID, 365)
					}
				}
			}
			for days := 2; days <= 5; days++ {
				_, err := r.sys.Exec(t.Context(), `INSERT INTO audit_event (org_id, actor_kind, action, created_at)
					VALUES ($1, 'system', 'member.invite', now() - make_interval(days => $2))`, r.a.OrgID, days)
				require.NoError(t, err)
				r.recording(t, r.a)
			}
			r.keepDays(r.a.OrgID, 1)
			r.hold.onWindows = raise(3) // read once for each day and table
			r.job(t, audit.RetentionArgs{})
			r.keepDays(r.a.OrgID, 1)
			n, err := r.recordings(t, raise(2))
			require.NoError(t, err)

			left := r.left(t, r.a)
			if !raised {
				assert.Equal(t, 4, n)
				assert.Equal(t, allGone, left)
				return
			}
			assert.Equal(t, 3, left[0], "the first day went by the old plan")
			assert.Equal(t, 2, n, "the one before and the one the plan was raised in")
			assert.Equal(t, 2, left[2])
		})
	}
}
