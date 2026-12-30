package orglife

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
)

// kept is keptUntil of A in a transaction of its own.
func (r *lifeRig) kept(t *testing.T, byDefault time.Duration) (until time.Time) {
	t.Helper()
	require.NoError(t, r.life.system(t.Context(), func(tx pgx.Tx) error {
		at, err := keptUntil(t.Context(), tx, r.a.ID, byDefault)
		if err == nil {
			until = *at
		}
		return err
	}))
	return until
}

// TestDeleteExtendsForRetention: the date of the purge is the last one that a
// retention rule or the default retention of the bucket of the installation keeps
// a recording until. A recording without an end counts from the end of its session, from
// now only while that lives. Recordings in own buckets and those of B do not count, and
// without the answer of the bucket nothing is deleted.
func TestDeleteExtendsForRetention(t *testing.T) {
	const day = 24 * time.Hour
	r := newLifeRig(t)
	r.exec(t, "DELETE FROM recording WHERE org_id = $1", r.a.ID)
	keep := func(org uuid.UUID, store, set string, args ...any) {
		t.Helper()
		tn := r.a
		if org == r.b.ID {
			tn = r.b
		}
		r.recording(t, tn, store)
		r.exec(t, "UPDATE recording SET "+set+" WHERE org_id = $1 AND store = $2 AND retain_until IS NULL AND verified_at IS NULL", append([]any{org, store}, args...)...)
	}
	const own = "org:0123456789abcdef0123456789abcdef"
	keep(r.a.ID, own, "retain_until = now() + interval '900 days', verified_at = now()")
	keep(r.b.ID, "s3", "retain_until = now() + interval '800 days', verified_at = now()")
	r.deletes(t, month, "own bucket and B")
	keep(r.a.ID, "fs", "retain_until = now() + interval '10 days', verified_at = now()")
	r.deletes(t, month, "over before the 30 days")
	keep(r.a.ID, "s3", "retain_until = now() + interval '100 days', verified_at = now()")
	r.deletes(t, 100*day, "the last date")

	fake := fakes3.New(t)
	s3, err := recstore.NewS3(t.Context(), config.RecordingsS3{Endpoint: fake.URL, Bucket: fakes3.Bucket, Region: "us-east-1",
		AccessKey: "AKTEST", SecretKey: testSecret}, nil, nil)
	require.NoError(t, err)
	stores := NewStores(r.keys(t, r.box), s3, "s3", r.fake.client, func(context.Context, uuid.UUID) error { return nil })
	stores.checkWait = 5 * time.Second
	r.life = r.lifecycle(stores)
	r.deletes(t, 100*day, "a bucket without object lock")
	fake.LockXML = `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled><Rule><DefaultRetention>
		<Mode>GOVERNANCE</Mode><Days>200</Days></DefaultRetention></Rule></ObjectLockConfiguration>`
	r.deletes(t, 200*day, "the default counts from the end of a recording")
	r.exec(t, "UPDATE recording SET verified_at = now() - interval '150 days' WHERE org_id = $1", r.a.ID)
	r.deletes(t, 100*day, "over before the rule")
	r.exec(t, "UPDATE recording SET verified_at = NULL WHERE org_id = $1 AND store = 's3'", r.a.ID)
	r.deletes(t, 200*day, "a live session still gets objects")
	r.exec(t, "UPDATE session SET ended_at = now() - interval '400 days', end_reason = 'lost' WHERE org_id = $1", r.a.ID)
	r.deletes(t, 100*day, "no gateway finished it, and the rule is over")
	r.exec(t, "UPDATE session SET ended_at = now() - interval '50 days' WHERE org_id = $1", r.a.ID)
	r.deletes(t, 150*day, "the rule counts from the end of its session")
	r.exec(t, "UPDATE session SET end_reason = 'gateway_lost' WHERE org_id = $1", r.a.ID)
	r.deletes(t, 152*day, "its gateway can have sent objects for two days more")
	r.exec(t, "UPDATE session SET lost_at = ended_at, gateway_instance_id = $2 WHERE org_id = $1", r.a.ID, dbtest.Instance(t, r.sys, r.a.ID, dbtest.Gateway(t, r.sys, r.a.ID, "away")))
	r.deletes(t, 200*day, "it is away and may still run it")
	r.exec(t, "UPDATE session SET lost_at = NULL WHERE org_id = $1", r.a.ID)
	r.exec(t, "UPDATE session SET ended_at = now() - interval '1 day' WHERE org_id = $1", r.a.ID)
	r.deletes(t, 200*day, "its gateway can still send objects")
	r.exec(t, "UPDATE session SET ended_at = now() - interval '50 days' WHERE org_id = $1", r.a.ID)
	r.exec(t, "UPDATE recording SET verified_at = now() - interval '20 days' WHERE org_id = $1 AND store = 's3'", r.a.ID)
	r.deletes(t, 180*day, "a gateway finished it after the end of its session")
	r.exec(t, "UPDATE recording SET verified_at = NULL WHERE org_id = $1 AND store = 's3'", r.a.ID)
	assert.Equal(t, r.kept(t, 200*day), r.kept(t, 200*day), "a later look has the same date")

	fake.LockCode = http.StatusForbidden
	r.refused(t, "the retention of the recordings cannot be read, try again later: unavailable", "the bucket refuses")
	assert.Contains(t, r.log.String(), "the retention of the recording storage cannot be read")
	fake.LockCode = http.StatusNotImplemented
	r.deletes(t, 100*day, "a storage without object lock")

	stores.checkWait = 100 * time.Millisecond
	fake.Intercept = func(_ http.ResponseWriter, req *http.Request) bool {
		select {
		case <-req.Context().Done():
		case <-time.After(5 * time.Second):
		}
		return true
	}
	begun := time.Now()
	r.refused(t, "the retention of the recordings cannot be read, try again later: unavailable", "the bucket does not answer")
	assert.Less(t, time.Since(begun), 4*time.Second, "nobody waits for it")
}

// TestPurgeEndsForLostSession: a gateway that is away moves the date of a purge that is
// promised, not the one of a purge that is due: it could move that for ever.
func TestPurgeEndsForLostSession(t *testing.T) {
	const day = 24 * time.Hour
	r := newLifeRig(t)
	r.exec(t, "UPDATE recording SET retain_until = NULL, verified_at = NULL, store = 's3' WHERE org_id = $1", r.a.ID)
	r.exec(t, "UPDATE session SET ended_at = now() - interval '100 days', end_reason = 'gateway_lost', lost_at = now(), gateway_instance_id = $2 WHERE org_id = $1",
		r.a.ID, dbtest.Instance(t, r.sys, r.a.ID, dbtest.Gateway(t, r.sys, r.a.ID, "away")))
	assert.WithinDuration(t, time.Now().Add(50*day), r.kept(t, 50*day), time.Minute)
	_, err := r.life.Delete(t.Context(), ownerOf(r.a), r.a.Name)
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now().Add(-48*day), r.kept(t, 50*day), time.Minute, "the end, two days, and the rule")
}
