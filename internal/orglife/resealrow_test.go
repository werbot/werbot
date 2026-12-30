package orglife

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// hooked is Keys with a step before every Seal of a value, and one that changes
// what a new value opens to.
type hooked struct {
	*orgkey.Keys
	seal func() error
	open func(plain []byte) []byte
}

func (h hooked) Seal(ctx context.Context, org uuid.UUID, plain []byte) ([]byte, string, error) {
	if h.seal != nil && plain != nil {
		if err := h.seal(); err != nil {
			return nil, "", err
		}
	}
	return h.Keys.Seal(ctx, org, plain)
}

func (h hooked) Hold(ctx context.Context, tx pgx.Tx, org uuid.UUID) (func([]byte, string) ([]byte, error), error) {
	open, err := h.Keys.Hold(ctx, tx, org)
	if err != nil || h.open == nil {
		return open, err
	}
	return func(ct []byte, keyID string) ([]byte, error) {
		plain, err := open(ct, keyID)
		return h.open(plain), err
	}, nil
}

// TestResealChecksBeforeWrite: when one new value of a batch, whichever of its
// row, does not open to the old text, nothing of the batch is written, nor is a
// value sealed with a key that is not the stored one.
func TestResealChecksBeforeWrite(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	k := r.keys(t, r.box)
	before := func() map[string]string { d := r.dump(t, r.a.ID); delete(d, "org_key"); return d }
	r.many(t, r.a, 3, r.box)
	want := before()
	refuses := func(c SealedColumn, text string) {
		wrong := &resealer{pool: r.pool, org: r.a.ID, keys: hooked{Keys: k, open: func(p []byte) []byte {
			if string(p) == text {
				return append(p, '!')
			}
			return p
		}}}
		moved, _, err := wrong.column(t.Context(), c)
		require.ErrorIs(t, err, errDiffer, text)
		assert.Zero(t, moved)
	}
	for _, c := range r.cols {
		for _, name := range c.Ciphertexts {
			refuses(c, plainOf(r.a.ID, c, name))
		}
	}
	refuses(r.col(t, "gateway"), "pool 2") // the last of four rows
	assert.Equal(t, want, before())

	// the stored key changes behind the server between the check of the key and
	// the first value: what it remembers would be read by nobody
	other := r.keys(t, r.box)
	swapped := false
	lost := &resealer{pool: r.pool, org: r.a.ID, keys: hooked{Keys: k, seal: func() error {
		if !swapped {
			swapped = true
			r.exec(t, "DELETE FROM org_key WHERE org_id = $1", r.a.ID)
			_, _, err := other.Seal(t.Context(), r.a.ID, []byte("x"))
			return err
		}
		return nil
	}}}
	first := r.cols[0]
	_, _, err := lost.column(t.Context(), first)
	require.ErrorIs(t, err, errDiffer)
	require.ErrorIs(t, err, secretbox.ErrUnknownKey)
	assert.Equal(t, want, before())

	r.exec(t, "DELETE FROM gateway WHERE name LIKE $1", r.box.KeyID()+"-%") // requireMoved wants one row per table
	_, err = Reseal(t.Context(), r.pool, k, r.a.ID)
	require.NoError(t, err, "control: the next run uses the stored key")
	r.requireMoved(t, other, r.a)
}

// TestResealUsesStoredKey: a server that remembers a key which is not stored
// any more moves the values with the stored one at once.
func TestResealUsesStoredKey(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	stale := r.keys(t, r.box)
	_, _, err := stale.Seal(t.Context(), r.a.ID, []byte("x"))
	require.NoError(t, err)
	r.exec(t, "DELETE FROM org_key WHERE org_id = $1", r.a.ID)
	_, _, err = r.keys(t, r.box).Seal(t.Context(), r.a.ID, []byte("x"))
	require.NoError(t, err)
	_, err = Reseal(t.Context(), r.pool, stale, r.a.ID)
	require.NoError(t, err)
	r.requireMoved(t, r.keys(t, r.box), r.a)
}

// TestResealWritesOnlyWhatItRead: a row that does not hold the old bytes any
// more is not replaced, even if a lock did not protect it. Both statements name
// the organization themselves: here they run without row-level security.
func TestResealWritesOnlyWhatItRead(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	c := r.col(t, "mcp_upstream_token")
	want := r.dump(t, r.a.ID)
	ctid := one[string](t, r, "SELECT ctid::text FROM mcp_upstream_token WHERE org_id = $1", r.a.ID)
	id := r.value(t, r.a.ID, c, "access_ciphertext").keyID
	access, refresh := r.value(t, r.a.ID, c, "access_ciphertext").ct, r.value(t, r.a.ID, c, "refresh_ciphertext").ct
	other := "other"
	fresh := func(org uuid.UUID, keyID *string, old ...[]byte) error {
		x := &resealer{pool: r.pool, org: org}
		return r.system(t, func(tx pgx.Tx) error {
			return x.write(t.Context(), tx, c, []newRow{{sealedRow{ctid: ctid, keyID: keyID, old: old}, [][]byte{[]byte("n1"), []byte("n2")}, "org:new"}})
		})
	}
	require.ErrorIs(t, fresh(r.a.ID, &id, access, []byte("other")), errBusy)
	require.ErrorIs(t, fresh(r.a.ID, &id, []byte("other"), refresh), errBusy)
	require.ErrorIs(t, fresh(r.a.ID, &other, access, refresh), errBusy)
	require.ErrorIs(t, fresh(r.b.ID, &id, access, refresh), errBusy)
	assert.Equal(t, want, r.dump(t, r.a.ID))
	require.NoError(t, fresh(r.a.ID, &id, access, refresh), "control")
	assert.Equal(t, value{[]byte("n2"), "org:new"}, r.value(t, r.a.ID, c, "refresh_ciphertext"))

	require.NoError(t, r.system(t, func(tx pgx.Tx) error {
		rows, err := (&resealer{pool: r.pool, org: r.b.ID, keys: r.keys(t, r.box)}).lock(t.Context(), tx, r.col(t, "workload_ca"), "(0,0)")
		require.Len(t, rows, 1, "only the row of B")
		assert.Equal(t, r.value(t, r.b.ID, r.col(t, "workload_ca"), "ciphertext").ct, rows[0].old[0])
		return err
	}))
}

// TestResealComesBack: a row that somebody holds while the job passes it is
// moved in the same run when it is free by the next pass.
func TestResealComesBack(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.many(t, r.a, 1, r.box)
	tx, err := r.sys.Begin(t.Context())
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), "SELECT 1 FROM gateway WHERE id = $1 FOR UPDATE", r.a.Pool)
	require.NoError(t, err)
	x := &resealer{pool: r.pool, org: r.a.ID, keys: hooked{Keys: r.keys(t, r.box), seal: sync.OnceValue(func() error { return tx.Rollback(t.Context()) })}}
	moved, unmoved, err := x.column(t.Context(), r.col(t, "gateway"))
	require.NoError(t, err)
	assert.Zero(t, unmoved.Count)
	assert.Equal(t, 2, moved)
}

// TestResealResumes: a run that stops before any of its values, and after any
// batch, leaves only whole values of either key, and the next run ends the
// work with the result of a run without a stop.
func TestResealResumes(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.many(t, r.a, 2*resealBatch, r.box)
	k, b := r.keys(t, r.box), r.dump(t, r.b.ID)
	errStop := errors.New("stopped")
	total, moved := len(r.cols)+2*resealBatch+1, 0 // + the second value of an upstream token
	for stop, runs := 1, 0; ; runs++ {
		n := 0
		x := &resealer{pool: r.pool, org: r.a.ID, keys: hooked{Keys: k, seal: func() error {
			if n++; n >= stop {
				return errStop
			}
			return nil
		}}}
		res, err := x.run(t.Context())
		moved += res.Moved
		for _, c := range r.cols {
			for _, name := range c.Ciphertexts {
				if c.Table == "gateway" {
					continue
				}
				v := r.value(t, r.a.ID, c, name)
				plain, err := k.Open(t.Context(), r.a.ID, v.ct, v.keyID)
				require.NoError(t, err)
				require.Equal(t, plainOf(r.a.ID, c, name), string(plain))
			}
		}
		if err == nil {
			break
		}
		require.ErrorIs(t, err, errStop)
		require.Less(t, runs, 20)
		if stop++; stop > 3 {
			stop = resealBatch + 2 // one batch of gateways each time
		}
	}
	assert.Equal(t, total-1, moved, "every row once")
	assert.Zero(t, one[int](t, r, "SELECT count(*) FROM gateway WHERE org_id = $1 AND host_key_key_id NOT LIKE 'org:%'", r.a.ID))
	assert.Equal(t, b, r.dump(t, r.b.ID))
}
