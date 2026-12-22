package orglife

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river/rivertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/session/recstore"
)

// replaceRig is a purgeRig whose A has ten recordings and no export yet.
type replaceRig struct {
	*purgeRig
	recordings []uuid.UUID
	queue      string // of the exports of A
}

func newReplaceRig(t *testing.T) *replaceRig {
	t.Helper()
	r := &replaceRig{purgeRig: newPurgeRig(t), queue: jobs.QueueOrgExport}
	r.exec(t, "DELETE FROM org_export WHERE org_id = $1", r.a.ID)
	for i := range 10 {
		r.recordings = append(r.recordings, r.record(t, r.a, "fs", fmt.Sprint("recording ", i)))
	}
	return r
}

// next makes one more export of A that has to skip skipped recordings.
func (r *replaceRig) next(t *testing.T, skipped int) ExportArgs {
	t.Helper()
	a := r.pending(t, r.a)
	r.damage(skipped)
	require.NoError(t, r.work(t.Context(), r.worker, a, r.queue, 1))
	require.Equal(t, skipped, one[int](t, r.rig, "SELECT skipped_recordings FROM org_export WHERE org_id = $1 AND id = $2 AND status = 'ready'", a.Org, a.ExportID))
	return a
}

// damage makes the first skipped recordings unreadable and the others good.
func (r *replaceRig) damage(skipped int) {
	r.rec.mu.Lock()
	defer r.rec.mu.Unlock()
	for i, id := range r.recordings {
		delete(r.rec.fail, id)
		if i < skipped {
			r.rec.fail[id] = recstore.ErrChain
		}
	}
}

// ready are the exports of A that can be downloaded, the oldest first.
func (r *replaceRig) ready(t *testing.T) []uuid.UUID {
	t.Helper()
	return one[[]uuid.UUID](t, r.rig, "SELECT coalesce(array_agg(id ORDER BY created_at, id), '{}') FROM org_export WHERE org_id = $1 AND status = 'ready' AND expires_at > now()", r.a.ID)
}

// replacedBy is the export that replaced a, "" without one.
func (r *replaceRig) replacedBy(t *testing.T, a ExportArgs) string {
	t.Helper()
	return one[string](t, r.rig, "SELECT coalesce(replaced_by::text, '') FROM org_export WHERE org_id = $1 AND id = $2", a.Org, a.ExportID)
}

// TestExportReplacesOlder: of the exports of an organization the newest can be
// downloaded and the one that skipped the fewest recordings, never more. The others
// name the export that replaced them, the audit log too, and their objects go with
// the next purge. B keeps what it has.
func TestExportReplacesOlder(t *testing.T) {
	t.Parallel()
	type step struct {
		skipped int
		stay    []int // the steps whose exports are ready after this one
	}
	for name, steps := range map[string][]step{
		"more are missing each time":  {{0, []int{0}}, {3, []int{0, 1}}, {7, []int{0, 2}}, {9, []int{0, 3}}},
		"nothing is missing":          {{0, []int{0}}, {0, []int{1}}, {0, []int{2}}},
		"as many are missing":         {{4, []int{0}}, {4, []int{1}}, {4, []int{2}}},
		"fewer are missing each time": {{9, []int{0}}, {7, []int{1}}, {0, []int{2}}},
		"up and down":                 {{5, []int{0}}, {2, []int{1}}, {8, []int{1, 2}}, {2, []int{3}}, {3, []int{3, 4}}, {1, []int{5}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newReplaceRig(t)
			r.stateOfB = r.state(t, r.b)
			var made []ExportArgs
			before := map[int]bool{}
			for n, s := range steps {
				made = append(made, r.next(t, s.skipped))
				var stay []uuid.UUID
				var objects []string
				for _, i := range s.stay {
					stay, objects = append(stay, made[i].ExportID), append(objects, "orgs/"+place(made[i]))
				}
				assert.Equal(t, stay, r.ready(t), "after step %d", n)
				for i := range before {
					if slices.Contains(s.stay, i) {
						assert.Empty(t, r.replacedBy(t, made[i]))
						continue
					}
					delete(before, i)
					assert.Equal(t, "expired object", r.row(t, made[i]))
					assert.Equal(t, made[n].ExportID.String(), r.replacedBy(t, made[i]))
					assert.Equal(t, fmt.Sprintf(`system org_export.ready org_export {"complete": %t, "skipped_recordings": %d}; `+
						`system org_export.replaced org_export {"replaced_by": %q, "skipped_recordings": %[2]d, "new_skipped_recordings": %[4]d}`,
						steps[i].skipped == 0, steps[i].skipped, made[n].ExportID, s.skipped), r.audited(t, made[i]))
				}
				before[n] = true
				r.purge(t)
				assert.ElementsMatch(t, objects, r.stored(t))
			}
			for _, i := range steps[len(steps)-1].stay {
				r.open(t, made[i])
			}
			r.requireBUntouched(t)
		})
	}
}

// TestExportReplacesNothing: an export that did not become ready leaves the older
// ones as they are, whatever ended it.
func TestExportReplacesNothing(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		attempt int
		during  func(t *testing.T, r *replaceRig, a ExportArgs, stop func())
		want    string // status and code of the new one
	}{
		"fails, tried again": {1, func(_ *testing.T, r *replaceRig, _ ExportArgs, _ func()) {
			r.rec.fail[r.recordings[9]] = apperr.ErrUnavailable
		}, "running object"},
		"failed": {5, func(_ *testing.T, r *replaceRig, _ ExportArgs, _ func()) {
			r.rec.fail[r.recordings[9]] = coded{"AccessDenied"}
		}, "failed AccessDenied"},
		"too slow": {1, func(_ *testing.T, r *replaceRig, _ ExportArgs, _ func()) {
			r.rec.fail[r.recordings[9]] = errTooSlow
		}, "failed too_slow"},
		"server stops": {1, func(_ *testing.T, _ *replaceRig, _ ExportArgs, stop func()) { stop() }, "running object"},
		"interrupted": {1, func(t *testing.T, r *replaceRig, a ExportArgs, _ func()) {
			r.exec(t, "UPDATE org_export SET status = 'failed', failure_code = 'interrupted' WHERE org_id = $1 AND id = $2", a.Org, a.ExportID)
		}, "failed interrupted object"},
		"its row went": {1, func(t *testing.T, r *replaceRig, a ExportArgs, _ func()) {
			r.exec(t, "DELETE FROM org_export WHERE org_id = $1 AND id = $2", a.Org, a.ExportID)
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newReplaceRig(t)
			best, last := r.next(t, 1), r.next(t, 4)
			r.damage(4)
			kept := func() string {
				return one[string](t, r.rig, "SELECT string_agg(e::text, ';' ORDER BY id) FROM org_export e WHERE org_id = $1 AND id = ANY($2)",
					r.a.ID, []uuid.UUID{best.ExportID, last.ExportID})
			}
			before := kept()
			a := r.pending(t, r.a)
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			r.during(func(context.Context) { c.during(t, r, a, stop) })
			_ = r.work(ctx, r.worker, a, r.queue, c.attempt)
			assert.Equal(t, c.want, one[string](t, r.rig, `SELECT coalesce((SELECT concat_ws(' ', status, failure_code, CASE WHEN object_key IS NOT NULL THEN 'object' END)
				FROM org_export WHERE org_id = $1 AND id = $2), '')`, a.Org, a.ExportID))
			assert.Equal(t, before, kept())
			assert.ElementsMatch(t, []string{"orgs/" + place(best), "orgs/" + place(last)}, r.stored(t))
			assert.Zero(t, r.queued(t, "orglife.purge"))

			r.damage(4)
			r.next(t, 4)
			assert.Equal(t, "expired object", r.row(t, last), "control: one that becomes ready does")
			assert.Equal(t, "ready object", r.row(t, best))
		})
	}
}

// queued counts the live jobs of kind.
func (r *replaceRig) queued(t *testing.T, kind string) int {
	t.Helper()
	return one[int](t, r.rig, "SELECT count(*) FROM river_job WHERE kind = $1 AND finalized_at IS NULL", kind)
}

// TestExportReplacesReadyOnly: an export whose time is over is not the most
// complete one, and it is not called replaced.
func TestExportReplacesReadyOnly(t *testing.T) {
	t.Parallel()
	r := newReplaceRig(t)
	over, some := r.next(t, 0), r.next(t, 5)
	r.exec(t, "UPDATE org_export SET expires_at = now() - interval '1 second' WHERE id = $1", over.ExportID)
	last := r.next(t, 7)
	assert.Equal(t, []uuid.UUID{some.ExportID, last.ExportID}, r.ready(t))
	assert.Equal(t, "ready object", r.row(t, over), "the purge ends it")
	assert.Empty(t, r.replacedBy(t, over))
	r.purge(t)
	assert.Equal(t, "expired", r.row(t, over))
	assert.Empty(t, r.replacedBy(t, over))

	// Its transaction began later, but the new one is the one that becomes ready.
	r.exec(t, "UPDATE org_export SET expires_at = now() + interval '8 days' WHERE id = $1", some.ExportID)
	assert.Equal(t, []uuid.UUID{r.next(t, 5).ExportID}, r.ready(t))
}

// whileLocked holds the row of A until n others that do starts wait for a lock.
func (r *replaceRig) whileLocked(t *testing.T, n int, do func()) {
	t.Helper()
	require.NoError(t, dbx.InOrg(t.Context(), r.pool, r.a.ID, uuid.Nil, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), "SELECT FROM organization WHERE id = $1 FOR UPDATE", r.a.ID)
		require.NoError(t, err)
		do()
		r.waiting(t, n)
		return nil
	}))
}

// waiting returns when n transactions wait for a lock.
func (r *replaceRig) waiting(t *testing.T, n int) {
	t.Helper()
	login := dbtest.LoginPool(t, r.pool)
	require.Eventually(t, func() bool {
		var waiting int
		err := login.QueryRow(t.Context(), "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'").Scan(&waiting)
		return err == nil && waiting == n
	}, 20*time.Second, 20*time.Millisecond)
}

// TestExportsReplaceAtOnce: of two exports that become ready at the same time on two
// servers each sees the other, and neither fails.
func TestExportsReplaceAtOnce(t *testing.T) {
	t.Parallel()
	r := newReplaceRig(t)
	servers := []*Exports{r.worker, r.jobRig.exports(r.replica(t))}
	for _, c := range []struct{ first, second, ready int }{{0, 0, 1}, {2, 0, 2}, {0, 2, 2}, {6, 4, 2}, {4, 4, 1}} {
		r.exec(t, "DELETE FROM org_export WHERE org_id = $1", r.a.ID)
		old := []ExportArgs{r.made(t, r.a, "fs", "ready", "1 hour"), r.made(t, r.a, "fs", "ready", "2 hours")}
		r.exec(t, "UPDATE org_export SET skipped_recordings = 8 WHERE org_id = $1", r.a.ID)
		both := []ExportArgs{r.pending(t, r.a), r.pending(t, r.a)}
		errs := make(chan error, len(both))
		r.whileLocked(t, len(both), func() {
			for i, skipped := range []int{c.first, c.second} {
				go func() {
					errs <- servers[i].finish(rivertest.WorkContext(t.Context(), r.river), both[i], &exportTarget{kind: "fs", keyID: "org:00000000"}, 1, skipped)
				}()
			}
		})
		require.NoError(t, errors.Join(<-errs, <-errs))
		ready := r.ready(t)
		// Two stay when the one that came second is the less complete one.
		assert.LessOrEqual(t, len(ready), c.ready)
		best := both[0]
		if c.second < c.first {
			best = both[1]
		}
		if c.first != c.second {
			assert.Contains(t, ready, best.ExportID)
		}
		for _, a := range old {
			assert.Equal(t, "expired object", r.row(t, a))
			assert.Contains(t, []string{both[0].ExportID.String(), both[1].ExportID.String()}, r.replacedBy(t, a))
		}
	}
}
