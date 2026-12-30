package orglife

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
)

// one of the stores that organization.purged leaves.
func leftIn(t *testing.T, r *purgerRig, i, n int) map[string]any {
	t.Helper()
	left := r.purged(t)["left"].([]any)
	require.Len(t, left, n)
	return left[i].(map[string]any)
}

// TestPurgeLockedObjects: a version that a lock keeps stays, and the purge ends: the event
// counts it and names its place. Nothing asks to get around the lock (fakes3).
func TestPurgeLockedObjects(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	keys := purgeKeys(r.a)
	r.fake.Find(keys[0], "").Hold = true
	r.fake.Find(keys[1], "").Until = time.Now().Add(time.Hour)
	require.False(t, r.run(t))
	require.True(t, r.gone(t))
	assert.Equal(t, 2, r.ofA())
	assert.Equal(t, 4.0, r.purged(t)["objects"])
	assert.Equal(t, 2.0, r.purged(t)["objects_locked"])
	assert.Equal(t, map[string]any{"store": s3Place(r.fake), "recordings": 0.0, "exports": 0.0, "objects_locked": 2.0, "prefixes": r.prefixes()},
		leftIn(t, r, 0, 1))
}

// TestPurgeOwnBucketUntouched: the purge sends no request to the bucket of the customer, the
// present one or an earlier one, and the event names both with what the organization
// has there. Nobody can read it: its key is gone.
func TestPurgeOwnBucketUntouched(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	now, earlier := r.ownBkt.settings(), StorageSettings{Endpoint: "https://s3.example.test", Bucket: "earlier", Prefix: "werbot/"}
	r.exec(t, `INSERT INTO org_storage (org_id, endpoint, bucket, access_key, secret_ciphertext, secret_key_id, verified_at)
		VALUES ($1, $2, $3, 'x', 'x', 'org:00000000', now())`, r.a.ID, now.Endpoint, now.Bucket)
	r.exec(t, `INSERT INTO audit_event (org_id, actor_kind, action, data) VALUES ($1, 'user', 'org_storage.set',
		jsonb_build_object('endpoint', $2::text, 'bucket', $3::text, 'prefix', $4::text)), ($1, 'user', 'org_storage.set',
		jsonb_build_object('endpoint', $5::text, 'bucket', $6::text, 'prefix', ''))`, r.a.ID, earlier.Endpoint, earlier.Bucket, earlier.Prefix, now.Endpoint, now.Bucket)
	r.exec(t, "UPDATE recording SET store = $2 WHERE org_id = $1", r.a.ID, now.place())
	r.exec(t, "UPDATE org_export SET store = $2 WHERE org_id = $1", r.a.ID, now.place())
	_, err := r.ownBkt.install(t, r).PutObject(t.Context(), purgeKeys(r.a)[1], strings.NewReader("own"))
	require.NoError(t, err)
	requests := len(r.ownBkt.Lines())

	require.False(t, r.run(t))
	require.True(t, r.gone(t))
	assert.Zero(t, r.ofA())
	assert.Len(t, r.ownBkt.Lines(), requests, "no request")
	assert.Equal(t, 1, r.ownBkt.Count(""))
	want := map[string]map[string]any{
		now.place(): {"store": now.place(), "endpoint": now.Endpoint, "bucket": now.Bucket, "prefixes": []any{r.a.ID.String() + "/"},
			"recordings": 1.0, "exports": 1.0},
		earlier.place(): {"store": earlier.place(), "endpoint": earlier.Endpoint, "bucket": "earlier", "prefixes": []any{"werbot/" + r.a.ID.String() + "/"},
			"recordings": 0.0, "exports": 0.0},
	}
	for i := range 2 {
		got := leftIn(t, r, i, 2)
		assert.Equal(t, want[got["store"].(string)], got)
	}
}

// install is a client of the bucket f, as its owner has one.
func (f *ownFake) install(t *testing.T, r *purgerRig) recstore.Bucket {
	t.Helper()
	in, err := f.settings().normalize()
	require.NoError(t, err)
	b, err := r.stores.open(t.Context(), in, testSecret)
	require.NoError(t, err)
	return b
}

// TestPurgeNeverEmptiesOwnBucket: the storage of an organization is refused as that of the
// installation, and so is no organization.
func TestPurgeNeverEmptiesOwnBucket(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	asked := func(recstore.Bucket, string) error { t.Error("asked"); return nil }
	own := &purgeRun{Purger: r.newPurger(r.replica(t, r.ownBkt.settings().place())), org: r.a.ID}
	assert.ErrorContains(t, own.eachPlace(t.Context(), asked), "no storage of the installation")
	assert.False(t, own.purge(t.Context(), r.a.ID))
	assert.Equal(t, []string{blocked + "storage"}, r.events(t))
	nobody := &purgeRun{Purger: r.purger}
	assert.ErrorContains(t, nobody.eachPlace(t.Context(), asked), "no organization")
	assert.Equal(t, 6, r.ofA())

	var prefixes []string
	require.NoError(t, (&purgeRun{Purger: r.purger, org: r.a.ID}).eachPlace(t.Context(), func(_ recstore.Bucket, prefix string) error {
		prefixes = append(prefixes, prefix)
		return nil
	}))
	assert.Equal(t, []string{r.a.ID.String() + "/", r.a.ID.String() + "/"}, prefixes)
}

// TestPurgeFormerStorage: what lies in a storage that the installation used before stops the
// purge before its end, with everything else done: the operator hears where it is,
// and nothing says that the organization is purged. When the setting comes back the
// purge empties it; when the storage is given up the event says who did it.
func TestPurgeFormerStorage(t *testing.T) {
	t.Parallel()
	for name, returns := range map[string]bool{"setting returns": true, "given up": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newPurgerRig(t)
			others := r.others(t)
			r.exec(t, "UPDATE recording SET store = 'fs' WHERE org_id = $1", r.a.ID)
			r.exec(t, "UPDATE org_export SET store = 'fs', object_key = CASE WHEN status = 'ready' THEN object_key END WHERE org_id = $1", r.a.ID)
			require.False(t, r.run(t))
			require.True(t, r.begun(t))
			assert.Equal(t, map[string]int{"organization": 1, "membership": 3, "user_ssh_key": 1}, r.rig.named(t, r.a.ID))
			assert.Zero(t, r.ofA())
			fs := map[string]any{"store": "fs", "recordings": 1.0, "exports": 1.0, "prefixes": []any{"orgs/" + r.a.ID.String() + "/", r.a.ID.String() + "/"}}
			assert.Equal(t, map[string]any{"org_id": r.a.ID.String(), "name": r.a.Name, "reason": "former_storage", "purge_started": true, "stores": []any{fs}},
				one[map[string]any](t, r.rig, "SELECT data FROM audit_event WHERE action = 'organization.purge_blocked'"))
			require.False(t, r.run(t))
			assert.Equal(t, []string{blocked + "former_storage"}, r.events(t), "once a day")
			assert.Contains(t, r.log.String(), `the storage \"fs\" now, which can have objects of the organization: set it again, or give it up with werbot-server purge-leave-storage, `+
				"also when it is the one in use under another name")

			if returns {
				r.purger = r.newPurger(r.replica(t, "fs"))
				r.put(t, purgeKeys(r.a)[0], "from the volume")
				require.False(t, r.run(t))
				r.requirePurged(t)
				assert.Equal(t, []any{}, r.purged(t)["left"])
				assert.Equal(t, others, r.others(t))
				return
			}
			r.abandon(t, "s3")
			require.False(t, r.run(t))
			require.False(t, r.gone(t), "another storage was given up")
			r.abandon(t, "fs")
			require.False(t, r.run(t))
			r.requirePurged(t)
			got := leftIn(t, r, 0, 1)
			assert.Equal(t, r.b.Owner.String(), got["left_by"].(map[string]any)["by"])
			delete(got, "left_by")
			assert.Equal(t, fs, got)
			assert.Equal(t, others, r.others(t))
		})
	}
}

// TestPurgeCryptoShred: a copy of an object of A cannot be opened after the purge, and
// neither the server that purged nor another one makes A a new key, from the moment
// the old one went. That of B opens as before.
func TestPurgeCryptoShred(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	other := r.replica(t, "s3")
	type copied struct {
		ct    []byte
		keyID string
	}
	of := map[uuid.UUID]copied{}
	for _, org := range []uuid.UUID{r.a.ID, r.b.ID} {
		ct, keyID, err := r.stores.keys.Seal(t.Context(), org, []byte("secret"))
		require.NoError(t, err)
		of[org] = copied{ct, keyID}
	}
	r.exec(t, "UPDATE recording SET store = 'fs' WHERE org_id = $1", r.a.ID) // the purge stops at its end
	require.False(t, r.run(t))
	require.True(t, r.begun(t))
	for _, keys := range []*orgkey.Keys{r.stores.keys, other.keys} {
		_, err := keys.Open(t.Context(), r.a.ID, of[r.a.ID].ct, of[r.a.ID].keyID)
		require.ErrorIs(t, err, orgkey.ErrNoKey)
		_, _, err = keys.Seal(t.Context(), r.a.ID, []byte("late"))
		require.ErrorIs(t, err, orgstate.ErrPurging)
	}
	assert.Zero(t, r.rig.named(t, r.a.ID)["org_key"], "no new one")
	r.abandon(t, "fs")
	require.False(t, r.run(t))
	r.requirePurged(t)
	for _, keys := range []*orgkey.Keys{r.stores.keys, other.keys} {
		_, err := keys.Open(t.Context(), r.a.ID, of[r.a.ID].ct, of[r.a.ID].keyID)
		require.ErrorIs(t, err, orgkey.ErrNoKey)
		_, _, err = keys.Seal(t.Context(), r.a.ID, []byte("late"))
		require.Error(t, err)
		plain, err := keys.Open(t.Context(), r.b.ID, of[r.b.ID].ct, of[r.b.ID].keyID)
		require.NoError(t, err)
		assert.Equal(t, "secret", string(plain))
	}
}

// TestPurgeLateChunk: a chunk that comes after the objects went, and before the rows did,
// goes with the second look at the bucket. One that is on its way when the rows go is waited
// for: it holds the row of its recording.
func TestPurgeLateChunk(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	begun := one[int](t, r.rig, "SELECT count(*) FROM recording WHERE org_id = $1", r.a.ID)
	require.Equal(t, 1, begun)
	tx, err := r.sys.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = tx.Exec(t.Context(), "SELECT FROM recording WHERE org_id = $1 FOR UPDATE", r.a.ID)
	require.NoError(t, err)
	done := make(chan bool, 1)
	go func() { more, _ := r.purger.Run(t.Context()); done <- more }()
	r.waitLock(t, 1)
	require.Zero(t, r.ofA(), "the first look is over")
	r.put(t, purgeKeys(r.a)[1], "late")
	require.NoError(t, tx.Commit(t.Context()))
	require.False(t, <-done)
	r.requirePurged(t)
	assert.Equal(t, 7.0, r.purged(t)["objects"])
}

// TestPurgeUnfinishedObjects: a storage that gives up nothing hinders the purge. One
// whose time was over while it moved on is asked again soon, and nobody is told.
func TestPurgeUnfinishedObjects(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	refused := false
	r.fake.Intercept = func(w http.ResponseWriter, req *http.Request) bool {
		if refused = req.Method == http.MethodPost; refused {
			fakes3.Error(w, http.StatusForbidden, "AccessDenied")
		}
		return refused
	}
	require.False(t, r.run(t))
	assert.Equal(t, []string{blocked + "storage"}, r.events(t))
	assert.Equal(t, 6, r.ofA())
	assert.Equal(t, 1, r.rig.named(t, r.a.ID)["org_key"], "no later step ran")

	r.fake.Intercept = nil
	r.purger = r.newPurger(&Stores{})
	r.purger.stores = NewStores(r.stores.keys, &slowBucket{Bucket: r.stores.install}, "s3", r.ownBkt.client, nil)
	require.True(t, r.run(t))
	assert.Empty(t, r.events(t))
	require.False(t, r.gone(t))
	r.purger = r.newPurger(r.stores)
	require.False(t, r.run(t))
	r.requirePurged(t)
}

// TestPurgeStorageFailsAfterLockedObjects: a storage that fails after it said what is locked
// stops the purge like any other one: something can be left there that no lock keeps.
func TestPurgeStorageFailsAfterLockedObjects(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	r.fake.Find(purgeKeys(r.a)[1], "").Hold = true
	good := r.stores.install
	r.stores.install = &slowBucket{Bucket: good, broken: errors.New("broken")}
	require.False(t, r.run(t))
	assert.Equal(t, []string{blocked + "storage"}, r.events(t))
	assert.Equal(t, 1, r.rig.named(t, r.a.ID)["org_key"], "no later step ran")
	r.stores.install = good
	require.False(t, r.run(t))
	require.True(t, r.gone(t))
	assert.Equal(t, 1.0, r.purged(t)["objects_locked"])
}

// slowBucket ends its time after it deleted something, or is broken once it said that
// something is locked.
type slowBucket struct {
	recstore.Bucket
	broken error
}

func (s *slowBucket) Place() string { return s.Bucket.(*recstore.S3).Place() }

func (s *slowBucket) WithPrefix(prefix string) recstore.Bucket {
	return &slowBucket{s.Bucket.WithPrefix(prefix), s.broken}
}

func (s *slowBucket) DeletePrefix(ctx context.Context, prefix string) (deleted, locked int, err error) {
	deleted, locked, err = s.Bucket.DeletePrefix(ctx, prefix)
	switch {
	case s.broken != nil && locked > 0:
		err = s.broken
	case s.broken == nil && deleted > 0:
		err = recstore.ErrUnfinished
	}
	return deleted, locked, err
}
