package orgkey_test

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// TestKeysOwnConnections: callers that hold every connection of the shared
// pool in their transactions all get a key, more of them than Keys has
// connections.
func TestKeysOwnConnections(t *testing.T) {
	r := newRig(t)
	cfg := r.pool.Config()
	cfg.MaxConns, cfg.MinConns = 6, 3
	shared, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(shared.Close)
	k, err := orgkey.New(t.Context(), shared, r.box)
	require.NoError(t, err)
	t.Cleanup(k.Close)
	own := k.Pool().Config()
	assert.Equal(t, [3]int32{2, 0, 0}, [3]int32{own.MaxConns, own.MinConns, own.MinIdleConns})
	for setting, want := range map[string]string{"statement_timeout": "3s", "idle_in_transaction_session_timeout": "5s"} {
		var got string
		require.NoError(t, k.Pool().QueryRow(t.Context(), "SELECT current_setting($1)", setting).Scan(&got))
		assert.Equal(t, want, got, setting)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var holding, wg sync.WaitGroup
	holding.Add(int(cfg.MaxConns))
	for range cfg.MaxConns {
		org := dbtest.Org(t, r.pool)
		wg.Go(func() {
			assert.NoError(t, dbx.InOrg(ctx, shared, org, uuid.Nil, func(pgx.Tx) error {
				holding.Done()
				holding.Wait() // every shared connection is taken
				_, _, err := k.Seal(ctx, org, []byte("pw"))
				return err
			}))
		})
	}
	wg.Wait()
	assert.LessOrEqual(t, k.Pool().Stat().TotalConns(), int32(2))
}

// TestKeysDatabaseStalls: while the database does not answer, a caller waits
// 5 s at most and gets an error that is not ErrNoKey; no key is made, and the
// next call works.
func TestKeysDatabaseStalls(t *testing.T) {
	stalls := func(t *testing.T, call func(context.Context) error) error {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		start := time.Now()
		err := call(ctx)
		require.Error(t, err)
		require.NotErrorIs(t, err, orgkey.ErrNoKey)
		assert.Less(t, time.Since(start), 6*time.Second)
		return err
	}
	t.Run("no connection", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		v := seal(t, r.replica(t, r.box), r.a, "pw")
		k := r.replica(t, r.box)
		var held []*pgxpool.Conn
		for range 2 {
			c, err := k.Pool().Acquire(t.Context())
			require.NoError(t, err)
			t.Cleanup(c.Release) // or closing the pool waits for ever when the test fails
			held = append(held, c)
		}
		err := stalls(t, func(ctx context.Context) error { _, err := k.Open(ctx, r.a, v.ct, v.keyID); return err })
		require.ErrorIs(t, err, context.DeadlineExceeded)
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err = k.Open(ctx, r.a, v.ct, v.keyID)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Less(t, time.Since(start), 2*time.Second, "a caller with less time does not wait longer")
		for _, c := range held {
			c.Release()
		}
		opens(t, k, r.a, v, "pw")
	})
	t.Run("caller holds the organization", func(t *testing.T) {
		t.Parallel()
		r := newRig(t)
		k := r.replica(t, r.box)
		require.NoError(t, dbx.InOrg(t.Context(), r.pool, r.a, uuid.Nil, func(tx pgx.Tx) error {
			if _, err := tx.Exec(t.Context(), "SELECT 1 FROM organization WHERE id = $1 FOR UPDATE", r.a); err != nil {
				return err
			}
			err := stalls(t, func(ctx context.Context) error { _, _, err := k.Seal(ctx, r.a, []byte("x")); return err })
			pgErr, ok := errors.AsType[*pgconn.PgError](err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, "57014", pgErr.Code, "the server ended the wait")
			return nil
		}))
		assert.Empty(t, r.row(t, r.a))
		seal(t, k, r.a, "works now")
	})
}

// lockKeys locks org_key for every reader and writer until release.
func (r *rig) lockKeys(t *testing.T) (release func()) {
	t.Helper()
	tx, err := r.sys.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) })
	_, err = tx.Exec(t.Context(), "LOCK TABLE org_key IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)
	return func() { require.NoError(t, tx.Rollback(t.Context())) }
}

// waitCallers waits until n callers are waiting for a load. Nothing outside the
// package shows a caller that waits for another load, so it reads the stacks.
func waitCallers(t *testing.T, n int) {
	t.Helper()
	buf := make([]byte, 1<<20)
	require.Eventually(t, func() bool {
		return bytes.Count(buf[:runtime.Stack(buf, true)], []byte("orgkey.(*Keys).load(")) >= n
	}, 2*time.Second, 5*time.Millisecond)
}

// TestKeysOneConnectionPerOrg: while many callers of A wait for a lock on a
// row of A they use one connection, and B is served at once by the other one.
func TestKeysOneConnectionPerOrg(t *testing.T) {
	for name, tc := range map[string]struct {
		hasKey bool
		lock   string
		call   func(*orgkey.Keys, uuid.UUID) error
	}{
		"Seal": {false, "SELECT 1 FROM organization WHERE id = $1 FOR UPDATE", func(k *orgkey.Keys, org uuid.UUID) error {
			_, _, err := k.Seal(t.Context(), org, []byte("pw"))
			return err
		}},
		"Rewrap": {true, "SELECT 1 FROM org_key WHERE org_id = $1 FOR UPDATE", func(k *orgkey.Keys, org uuid.UUID) error {
			_, err := k.Rewrap(t.Context(), org)
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			ofB := seal(t, r.replica(t, r.box), r.b, "pw of B")
			if tc.hasKey {
				seal(t, r.replica(t, r.box), r.a, "pw")
			}
			k := r.replica(t, newBox(t, 2, 1))
			tx, err := r.sys.Begin(t.Context())
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
			_, err = tx.Exec(t.Context(), tc.lock, r.a)
			require.NoError(t, err)

			var wg sync.WaitGroup
			for range 12 {
				wg.Go(func() { assert.NoError(t, tc.call(k, r.a)) })
			}
			r.waiting(t)
			start := time.Now()
			opens(t, k, r.b, ofB, "pw of B")
			assert.Less(t, time.Since(start), time.Second)
			assert.EqualValues(t, 1, k.Pool().Stat().AcquiredConns())
			require.NoError(t, tx.Rollback(t.Context()))
			wg.Wait()
		})
	}
}

// TestKeysLoadOutlivesCaller: a caller whose context ends leaves at once; its
// load goes on and serves the callers behind it.
func TestKeysLoadOutlivesCaller(t *testing.T) {
	r := newRig(t)
	v := seal(t, r.replica(t, r.box), r.a, "pw")
	k := r.replica(t, r.box)
	release := r.lockKeys(t)
	ctx, cancel := context.WithCancel(t.Context())
	first, second := make(chan error, 1), make(chan error, 1)
	open := func(ctx context.Context) error { _, err := k.Open(ctx, r.a, v.ct, v.keyID); return err }
	go func() { first <- open(ctx) }()
	r.waiting(t)
	go func() { second <- open(t.Context()) }()
	cancel()
	require.ErrorIs(t, <-first, context.Canceled)
	require.EqualValues(t, 1, k.Pool().Stat().AcquiredConns(), "the load goes on")
	release()
	require.NoError(t, <-second)
	assert.EqualValues(t, 1, k.Pool().Stat().AcquireCount(), "one read served both")
}

// TestKeysSealBehindRead: a Seal that waits for a read which finds no key
// creates one, and the read still answers ErrNoKey.
func TestKeysSealBehindRead(t *testing.T) {
	r := newRig(t)
	k := r.replica(t, r.box)
	release := r.lockKeys(t)
	read, sealing := make(chan error, 1), make(chan error, 1)
	go func() {
		_, _, err := k.OpenAEAD(t.Context(), r.a, orgkey.PurposeRecording, r.a)
		read <- err
	}()
	r.waiting(t)
	go func() {
		_, _, err := k.Seal(t.Context(), r.a, []byte("pw"))
		sealing <- err
	}()
	waitCallers(t, 2)
	release()
	require.ErrorIs(t, <-read, orgkey.ErrNoKey)
	require.NoError(t, <-sealing)
	assert.NotEmpty(t, r.row(t, r.a))
}
