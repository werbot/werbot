package orglife

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lock makes the bucket keep the object of a until the time until.
func (r *purgeRig) lock(t *testing.T, a ExportArgs, until time.Time) {
	t.Helper()
	v := r.fake.Find(place(a), "")
	require.NotNil(t, v)
	v.Until, v.Mode = until, "GOVERNANCE"
}

// TestPurgeOwnBucket: orglife.purge sends no request to an own bucket, it queues
// one job for the organization. That one deletes every version of the exports that
// are over, and nothing else in the bucket.
func TestPurgeOwnBucket(t *testing.T) {
	r := newPurgeRig(t)
	kind := r.own(t)
	r.set(t, r.b, r.fake.settings())
	old, failed := r.made(t, r.a, kind, "ready", "-1 second"), r.made(t, r.a, kind, "failed", "0")
	fresh, ofB := r.made(t, r.a, kind, "ready", "1 hour"), r.made(t, r.b, kind, "ready", "1 hour")
	b, err := r.stores.Bucket(t.Context(), r.a.ID, kind, 1)
	require.NoError(t, err)
	_, err = b.PutObject(t.Context(), exportKey(old), strings.NewReader("a second version"))
	require.NoError(t, err)
	_, err = b.Put(t.Context(), r.a.ID, r.a.Session, 0, []byte("a recording"))
	require.NoError(t, err)
	r.stateOfB = r.state(t, r.b)
	seen := len(r.fake.lines())

	r.purge(t)
	r.purge(t)
	assert.Len(t, r.fake.lines(), seen, "no request")
	assert.Equal(t, 1, r.ownJobs(t, r.a), "jobs do not pile up")
	assert.Zero(t, r.ownJobs(t, r.b))
	assert.Equal(t, "expired object", r.row(t, old))

	r.purgeOwn(t, r.a)
	assert.Equal(t, "expired", r.row(t, old))
	assert.Equal(t, "failed AccessDenied", r.row(t, failed))
	assert.Equal(t, "ready object", r.row(t, fresh))
	assert.Zero(t, r.fake.Count(exportPrefix(old))+r.fake.Count(exportPrefix(failed)))
	assert.Equal(t, 1, r.fake.Count(exportPrefix(fresh)))
	assert.Equal(t, 1, r.fake.Count(exportPrefix(ofB)))
	assert.Equal(t, 1, r.fake.Count(r.a.ID.String()+"/"+r.a.Session.String()+"/"))
	assert.Equal(t, r.stateOfB, r.state(t, r.b))
	assert.Empty(t, r.log.String())
}

// TestPurgeLockedObject: an object that a lock or a refusal keeps stays in its
// row, with one line in the log for a run, and goes when the bucket lets it go.
func TestPurgeLockedObject(t *testing.T) {
	r := newPurgeRig(t)
	kind := r.own(t)
	first, second, free := r.made(t, r.a, kind, "ready", "-1 second"), r.made(t, r.a, kind, "ready", "-1 second"), r.made(t, r.a, kind, "ready", "-1 second")
	r.lock(t, first, time.Now().Add(time.Hour))
	r.lock(t, second, time.Now().Add(time.Hour))
	r.purge(t)
	for run := 1; run <= 2; run++ {
		r.purgeOwn(t, r.a)
		assert.Equal(t, "expired object", r.row(t, first))
		assert.Equal(t, "expired object", r.row(t, second))
		assert.Equal(t, "expired", r.row(t, free))
		assert.Equal(t, 2, r.fake.Count(""))
		assert.Equal(t, run, r.logged(logStays))
		assert.Contains(t, r.log.String(), "exports=2 locked_versions=2")
	}
	r.lock(t, first, time.Time{})
	r.lock(t, second, time.Time{})
	r.fake.asked("delete", denied)
	r.purgeOwn(t, r.a)
	assert.Equal(t, "expired object", r.row(t, first))
	assert.Equal(t, 3, r.logged(logStays))
	assert.Contains(t, r.log.String(), "AccessDenied")

	r.fake.Intercept = nil
	r.purgeOwn(t, r.a)
	assert.Equal(t, "expired", r.row(t, first))
	assert.Equal(t, "expired", r.row(t, second))
	assert.Zero(t, r.fake.Count(""))
	assert.Equal(t, 3, r.logged(logStays))
}

// TestPurgeRemovedBucket: when the settings of the bucket went or name another
// one, its exports are forgotten with one warning for each, no request goes to the
// old bucket and nothing is deleted in the new one.
func TestPurgeRemovedBucket(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *purgeRig) *ownFake{
		"removed": func(t *testing.T, r *purgeRig) *ownFake {
			_, err := r.storage.Delete(owner(t, r.a))
			require.NoError(t, err)
			return nil
		},
		"replaced": func(t *testing.T, r *purgeRig) *ownFake {
			next := newOwnFake(t)
			r.set(t, r.a, next.settings())
			return next
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newPurgeRig(t)
			a := r.made(t, r.a, r.own(t), "ready", "-1 second")
			next := change(t, r)
			seen := len(r.fake.lines())
			var ofNext int
			if next != nil {
				ofNext = len(next.lines())
			}
			r.purge(t)
			for range 2 {
				r.purgeOwn(t, r.a)
				assert.Equal(t, "expired", r.row(t, a))
				assert.Equal(t, 1, r.logged(logRemoved))
			}
			assert.Zero(t, r.logged(logStays))
			assert.Len(t, r.fake.lines(), seen)
			assert.Equal(t, 1, r.fake.Count(""))
			if next != nil {
				assert.Len(t, next.lines(), ofNext)
			}
			r.requireBUntouched(t)
		})
	}
}

// TestPurgeUnreadableSettings: settings or a key that cannot be read do not mean
// that the bucket was removed. Nothing is deleted and the place stays, until they
// can be read again.
func TestPurgeUnreadableSettings(t *testing.T) {
	r := newPurgeRig(t)
	a := r.made(t, r.a, r.own(t), "ready", "-1 second")
	seen := len(r.fake.lines())
	stay := func(runs int, why string) {
		t.Helper()
		r.purge(t)
		r.purgeOwn(t, r.a)
		assert.Equal(t, "expired object", r.row(t, a), why)
		assert.Equal(t, runs, r.logged(logStays), why)
		assert.Zero(t, r.logged(logRemoved), why)
		assert.Len(t, r.fake.lines(), seen, why)
	}
	closed := r.replica(t)
	closed.keys.Close()
	r.exports.stores = closed
	stay(1, "the settings")

	wrapped := one[[]byte](t, r.rig, "SELECT wrapped FROM org_key WHERE org_id = $1", r.a.ID)
	r.exec(t, "UPDATE org_key SET wrapped = '\\x00' WHERE org_id = $1", r.a.ID)
	r.exports.stores = r.replica(t)
	stay(2, "the key")
	r.exec(t, "UPDATE org_key SET wrapped = $2 WHERE org_id = $1", r.a.ID, wrapped)
	r.exec(t, "UPDATE org_storage SET secret_key_id = 'org:00000000' WHERE org_id = $1", r.a.ID)
	r.exports.stores = r.replica(t)
	stay(3, "the secret")

	r.exports.stores = r.stores // has the client since the export was made
	r.purgeOwn(t, r.a)
	assert.Equal(t, "expired", r.row(t, a), "control")
	assert.Zero(t, r.fake.Count(""))
	r.requireBUntouched(t)
}

// TestPurgeOwnWithoutDatabase: a deletion that cannot read what is due is no
// success.
func TestPurgeOwnWithoutDatabase(t *testing.T) {
	r := newPurgeRig(t)
	a := r.made(t, r.a, r.own(t), "expired", "-1 second")
	closed, err := pgxpool.NewWithConfig(t.Context(), r.pool.Config())
	require.NoError(t, err)
	closed.Close()
	exports := &oldExports{pool: closed, stores: r.stores, logger: r.exports.logger}
	require.Error(t, (&purgeOwnWorker{exports: exports}).Work(t.Context(), &river.Job[PurgeOwnArgs]{Args: PurgeOwnArgs{Org: r.a.ID}}))
	assert.Equal(t, "expired object", r.row(t, a))
	assert.Equal(t, 1, r.fake.Count(""))
	r.purgeOwn(t, r.a)
	assert.Equal(t, "expired", r.row(t, a), "control")
}

// TestPurgeSlowOwnBucket: a bucket that does not answer holds up neither the
// purge nor the deletion in the bucket of another organization.
func TestPurgeSlowOwnBucket(t *testing.T) {
	r := newPurgeRig(t)
	r.exec(t, "DELETE FROM river_job")
	r.exec(t, "DELETE FROM org_export WHERE status = 'pending'")
	ofA := r.made(t, r.a, r.own(t), "ready", "-1 second")
	next := newOwnFake(t)
	r.set(t, r.b, next.settings())
	ofB := r.made(t, r.b, next.settings().place(), "ready", "-1 second")
	installed := r.made(t, r.b, "fs", "ready", "-1 second")
	asked, goOn := make(chan struct{}, 9), make(chan struct{})
	r.fake.Intercept = func(http.ResponseWriter, *http.Request) bool { asked <- struct{}{}; <-goOn; return false }
	c := r.purgeServer(t, r.stores)
	require.NoError(t, c.Start(context.WithoutCancel(t.Context())))
	t.Cleanup(func() { _ = c.Stop(context.WithoutCancel(t.Context())) })
	defer close(goOn)
	const soon = 20 * time.Second
	state := func(kind string) string {
		return one[string](t, r.rig, "SELECT coalesce(string_agg(state::text, ' ' ORDER BY id), '') FROM river_job WHERE kind = $1", kind)
	}
	for _, want := range []string{"completed", "completed completed"} {
		_, err := c.Insert(t.Context(), PurgeArgs{}, nil)
		require.NoError(t, err)
		require.Eventually(t, func() bool { return state("orglife.purge") == want }, soon, 20*time.Millisecond, r.log)
		if want == "completed" {
			select {
			case <-asked:
			case <-time.After(soon):
				t.Fatal("no request to the own bucket", r.log)
			}
		}
	}
	require.Eventually(t, func() bool { return r.row(t, ofB) == "expired" }, soon, 20*time.Millisecond, r.log)
	assert.Equal(t, "expired", r.row(t, installed))
	assert.Zero(t, next.Count(""))
	assert.Equal(t, "expired object", r.row(t, ofA))
	assert.Equal(t, 1, r.ownJobs(t, r.a))
}
