package orgkey_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// TestKeysLazyOnce: parallel first uses on two replicas make one key.
func TestKeysLazyOnce(t *testing.T) {
	r := newRig(t)
	replicas := []*orgkey.Keys{r.replica(t, r.box), r.replica(t, r.box)}
	assert.Empty(t, r.row(t, r.a))
	values := make([]sealed, 8)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range values {
		wg.Go(func() {
			<-start
			ct, keyID, err := replicas[i%2].Seal(t.Context(), r.a, []byte("pw"))
			assert.NoError(t, err)
			values[i] = sealed{ct, keyID}
		})
	}
	close(start)
	wg.Wait()
	for _, v := range values {
		assert.Equal(t, values[0].keyID, v.keyID)
		opens(t, r.replica(t, r.box), r.a, v, "pw")
	}
	assert.Empty(t, r.row(t, r.b))
}

// waiting waits until a statement of the test database waits for a lock.
func (r *rig) waiting(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		var n int
		err := r.pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_locks l JOIN pg_stat_activity a USING (pid)
			WHERE NOT l.granted AND a.datname = current_database()`).Scan(&n)
		return err == nil && n > 0
	}, 2*time.Second, 5*time.Millisecond)
}

// TestKeysCreateRace: while another replica stores a key, Seal waits. It uses
// the other key when that one is committed and its own when it is rolled back.
func TestKeysCreateRace(t *testing.T) {
	for name, commit := range map[string]bool{"committed": true, "rolled back": false} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			theirs := seal(t, r.replica(t, r.box), r.a, "theirs")
			var wrapped []byte
			var wrapKeyID string
			require.NoError(t, r.sys.QueryRow(t.Context(), "DELETE FROM org_key RETURNING wrapped, wrap_key_id").Scan(&wrapped, &wrapKeyID))
			tx, err := r.sys.Begin(t.Context())
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
			_, err = tx.Exec(t.Context(), "INSERT INTO org_key (org_id, wrapped, wrap_key_id) VALUES ($1, $2, $3)", r.a, wrapped, wrapKeyID)
			require.NoError(t, err)

			k := r.replica(t, r.box)
			done := make(chan sealed, 1)
			go func() {
				ct, keyID, err := k.Seal(t.Context(), r.a, []byte("ours"))
				assert.NoError(t, err)
				done <- sealed{ct, keyID}
			}()
			r.waiting(t)
			if commit {
				require.NoError(t, tx.Commit(t.Context()))
			} else {
				require.NoError(t, tx.Rollback(t.Context()))
			}
			ours := <-done
			assert.Equal(t, commit, ours.keyID == theirs.keyID)
			opens(t, r.replica(t, r.box), r.a, ours, "ours")
		})
	}
}

// TestKeysCommitFails: a key whose commit failed is neither used nor cached;
// the next Seal stores another one.
func TestKeysCommitFails(t *testing.T) {
	r := newRig(t)
	owner := dbtest.OwnerPool(t, r.pool)
	_, err := owner.Exec(t.Context(), `CREATE FUNCTION no_commit() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RAISE EXCEPTION ''no commit''; END';
		CREATE CONSTRAINT TRIGGER no_commit AFTER INSERT ON org_key DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION no_commit()`)
	require.NoError(t, err)
	k := r.replica(t, r.box)
	for range 2 {
		ct, _, err := k.Seal(t.Context(), r.a, []byte("pw"))
		require.ErrorContains(t, err, "no commit")
		require.Nil(t, ct)
	}
	assert.Empty(t, r.row(t, r.a))
	_, err = owner.Exec(t.Context(), "DROP TRIGGER no_commit ON org_key")
	require.NoError(t, err)
	opens(t, r.replica(t, r.box), r.a, seal(t, k, r.a, "pw"), "pw")
}

// TestKeysCreateSurvivesCallerRollback: the first Seal of an organization
// inside a transaction that is rolled back leaves a stored key, so what was
// sealed opens everywhere.
func TestKeysCreateSurvivesCallerRollback(t *testing.T) {
	r := newRig(t)
	k := r.replica(t, r.box)
	var v sealed
	rollback := errors.New("the caller rolls back")
	err := dbx.InOrg(t.Context(), r.pool, r.a, uuid.Nil, func(pgx.Tx) error {
		v = seal(t, k, r.a, "pw")
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	opens(t, r.replica(t, r.box), r.a, v, "pw")
	assert.Equal(t, v.keyID, seal(t, k, r.a, "again").keyID)
}

// TestKeysCacheNoDB: a key used once needs no database.
func TestKeysCacheNoDB(t *testing.T) {
	r := newRig(t)
	k := r.replica(t, r.box)
	v := seal(t, k, r.a, "pw")
	k.Close()
	reads, writes := calls(k, v)
	for _, set := range []map[string]func(context.Context, uuid.UUID) error{reads, writes} {
		for call, fn := range set {
			require.NoError(t, fn(t.Context(), r.a), call)
			require.Error(t, fn(t.Context(), r.b), "control: %s for B needs the closed pool", call)
		}
	}
}

// TestKeysForget: a destroyed key is used until it is forgotten and not after;
// Forget leaves the key of B in the cache.
func TestKeysForget(t *testing.T) {
	r := newRig(t)
	k := r.replica(t, r.box)
	ofA, ofB := seal(t, k, r.a, "a"), seal(t, k, r.b, "b")
	r.deleteKey(t, r.a)
	r.deleteKey(t, r.b)
	opens(t, k, r.a, ofA, "a")
	k.Forget(r.a)
	_, err := k.Open(t.Context(), r.a, ofA.ct, ofA.keyID)
	require.ErrorIs(t, err, orgkey.ErrNoKey)
	opens(t, k, r.b, ofB, "b")
	k.ForgetAll()
	_, err = k.Open(t.Context(), r.b, ofB.ct, ofB.keyID)
	require.ErrorIs(t, err, orgkey.ErrNoKey)
}

// TestKeysForgetDuringLoad: a key that was being read when it was forgotten
// does not stay in the cache, and who asks after that gets a read of its own.
func TestKeysForgetDuringLoad(t *testing.T) {
	for name, forget := range map[string]func(*orgkey.Keys, uuid.UUID){
		"Forget":    (*orgkey.Keys).Forget,
		"ForgetAll": func(k *orgkey.Keys, _ uuid.UUID) { k.ForgetAll() },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			v := seal(t, r.replica(t, r.box), r.a, "pw")
			k := r.replica(t, r.box)
			release := r.lockKeys(t)
			loaded := make(chan error, 2)
			open := func() {
				_, err := k.Open(t.Context(), r.a, v.ct, v.keyID)
				loaded <- err
			}
			go open()
			r.waiting(t)
			forget(k, r.a)
			go open()
			waitCallers(t, 2)
			release()
			require.NoError(t, <-loaded)
			require.NoError(t, <-loaded)
			require.EqualValues(t, 2, k.Pool().Stat().AcquireCount(), "a read before Forget does not serve a caller after it")

			k.Forget(r.a)
			release = r.lockKeys(t)
			go open()
			r.waiting(t)
			forget(k, r.a)
			release()
			require.NoError(t, <-loaded, "who asked before gets the key")
			r.deleteKey(t, r.a)
			_, err := k.Open(t.Context(), r.a, v.ct, v.keyID)
			require.ErrorIs(t, err, orgkey.ErrNoKey)
		})
	}
}
