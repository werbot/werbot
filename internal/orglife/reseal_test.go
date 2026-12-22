package orglife

import (
	"context"
	"fmt"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// TestResealMovesToOrgKey: every sealed value of A gets the key of A, B stays
// byte for byte; then B moves too, to another key.
func TestResealMovesToOrgKey(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	b := r.dump(t, r.b.ID)
	res, err := Reseal(t.Context(), r.pool, r.keys(t, r.box), r.a.ID)
	require.NoError(t, err)
	assert.Equal(t, Resealed{Moved: len(r.cols)}, res)
	r.requireMoved(t, r.keys(t, r.box), r.a)
	assert.Equal(t, b, r.dump(t, r.b.ID), "B is untouched")

	a := r.dump(t, r.a.ID)
	res, err = Reseal(t.Context(), r.pool, r.keys(t, r.box), r.a.ID)
	require.NoError(t, err)
	assert.Zero(t, res, "nothing is left")
	_, err = Reseal(t.Context(), r.pool, r.keys(t, r.box), r.b.ID)
	require.NoError(t, err)
	r.requireMoved(t, r.keys(t, r.box), r.b)
	assert.Equal(t, a, r.dump(t, r.a.ID), "A is not touched again")
	c := r.col(t, "workload_ca")
	assert.NotEqual(t, r.value(t, r.a.ID, c, "ciphertext").keyID, r.value(t, r.b.ID, c, "ciphertext").keyID)
}

// TestResealKeepsVersion: nothing but the sealed values and their key ids
// changes, updated_at (the version of a credential) included; an organization
// without values gets no key.
func TestResealKeepsVersion(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	others := func() (out []string) {
		for _, table := range r.tables() {
			drop := ""
			for _, c := range r.cols {
				if c.Table == table {
					drop += " - '" + c.KeyID + "'"
					for _, name := range c.Ciphertexts {
						drop += " - '" + name + "'"
					}
				}
			}
			out = append(out, one[string](t, r, fmt.Sprintf("SELECT string_agg((to_jsonb(x)%s)::text, E'\\n' ORDER BY to_jsonb(x)::text) FROM (SELECT * FROM %s WHERE org_id = $1) x",
				drop, table), r.a.ID))
		}
		return out
	}
	r.exec(t, "DELETE FROM credential WHERE kind = 'ssh_ca'") // one row per table: the order does not matter
	before := others()
	require.Contains(t, before[1], "updated_at")
	_, err := Reseal(t.Context(), r.pool, r.keys(t, r.box), r.a.ID)
	require.NoError(t, err)
	assert.Equal(t, before, others())

	empty := dbtest.Org(t, r.pool)
	res, err := Reseal(t.Context(), r.pool, r.keys(t, r.box), empty)
	require.NoError(t, err)
	assert.Zero(t, res)
	assert.Zero(t, one[int](t, r, "SELECT count(*) FROM org_key WHERE org_id = $1", empty))
}

// TestResealSkipsUnknownKey: values that no known key opens stay as they are
// and are counted by column; a row of two values is moved whole or not at all.
func TestResealSkipsUnknownKey(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	stranger, id, err := newBox(t, 9).Seal([]byte("x"))
	require.NoError(t, err)
	r.exec(t, "UPDATE audit_sink SET secret_ciphertext = $1, key_id = $2 WHERE org_id = $3", stranger, id, r.a.ID)
	r.exec(t, "UPDATE mcp_upstream_token SET refresh_ciphertext = 'damaged' WHERE org_id = $1", r.a.ID)
	r.exec(t, "UPDATE user_idp_link SET key_id = NULL WHERE org_id = $1", r.a.ID)
	before, b := r.dump(t, r.a.ID), r.dump(t, r.b.ID)

	res, err := Reseal(t.Context(), r.pool, r.keys(t, r.box), r.a.ID)
	require.NoError(t, err)
	assert.Equal(t, len(r.cols)-3, res.Moved)
	require.Len(t, res.Unmoved, 3)
	assert.Equal(t, "audit_sink", res.Unmoved[0].Column.Table)
	assert.Equal(t, 1, res.Unmoved[0].Count)
	require.ErrorIs(t, res.Unmoved[0].Cause, secretbox.ErrUnknownKey)
	assert.Equal(t, "mcp_upstream_token", res.Unmoved[1].Column.Table)
	assert.Equal(t, 1, res.Unmoved[1].Count)
	assert.Equal(t, "user_idp_link", res.Unmoved[2].Column.Table, "a value without a key id")
	after := r.dump(t, r.a.ID)
	assert.Equal(t, before["audit_sink"], after["audit_sink"])
	assert.Equal(t, before["mcp_upstream_token"], after["mcp_upstream_token"])
	assert.Equal(t, before["user_idp_link"], after["user_idp_link"])
	assert.NotEqual(t, before["credential"], after["credential"], "control: the others moved")
	assert.Equal(t, b, r.dump(t, r.b.ID))
}

// many adds n more gateways to tn whose host keys open to "pool <i>".
func (r *rig) many(t testing.TB, tn dbtest.Tenant, n int, box *secretbox.Box) {
	t.Helper()
	names, cts, ids := make([]string, n), make([][]byte, n), make([]string, n)
	for i := range n {
		var err error
		cts[i], ids[i], err = box.Seal(fmt.Appendf(nil, "pool %d", i))
		require.NoError(t, err)
		names[i] = fmt.Sprintf("%s-%d", ids[i], i)
	}
	_, err := r.sys.Exec(t.Context(), `INSERT INTO gateway (org_id, name, host_key_ciphertext, host_key_key_id)
		SELECT $1, * FROM unnest($2::text[], $3::bytea[], $4::text[])`, tn.ID, names, cts, ids)
	require.NoError(t, err)
}

// TestResealPassesUnknownKeys: more unknown values than one batch holds do not
// stop the run, and the values behind them are moved.
func TestResealPassesUnknownKeys(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	r.many(t, r.a, resealBatch+1, newBox(t, 9))
	r.many(t, r.a, resealBatch+1, r.box)
	res, err := Reseal(t.Context(), r.pool, r.keys(t, r.box), r.a.ID)
	require.NoError(t, err)
	assert.Equal(t, len(r.cols)+resealBatch+1, res.Moved)
	require.Len(t, res.Unmoved, 1)
	assert.Equal(t, resealBatch+1, res.Unmoved[0].Count)
	assert.Equal(t, resealBatch+1, one[int](t, r, "SELECT count(*) FROM gateway WHERE org_id = $1 AND host_key_key_id = $2", r.a.ID, newBox(t, 9).KeyID()))
}

// TestResealSkipsLockedRow: a row that somebody holds is not waited for. It
// keeps what its holder writes, the job reports it as busy, and the next run
// moves the new value.
func TestResealSkipsLockedRow(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	k, c := r.keys(t, r.box), r.col(t, "credential")
	ct, id, err := r.box.Seal([]byte("newer"))
	require.NoError(t, err)
	tx, err := r.sys.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = tx.Exec(t.Context(), "UPDATE credential SET ciphertext = $1, key_id = $2 WHERE org_id = $3 AND ciphertext IS NOT NULL", ct, id, r.a.ID)
	require.NoError(t, err)

	res, err := Reseal(t.Context(), r.pool, k, r.a.ID)
	require.ErrorIs(t, err, errBusy)
	assert.ErrorContains(t, err, "credential.ciphertext")
	assert.Equal(t, len(r.cols)-1, res.Moved, "the others are moved")
	require.NoError(t, tx.Commit(t.Context()))
	assert.Equal(t, value{ct, id}, r.value(t, r.a.ID, c, "ciphertext"))

	res, err = Reseal(t.Context(), r.pool, k, r.a.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Moved)
	v := r.value(t, r.a.ID, c, "ciphertext")
	plain, err := k.Open(t.Context(), r.a.ID, v.ct, v.keyID)
	require.NoError(t, err)
	assert.Equal(t, "newer", string(plain))
}

// TestResealPassesReferences: a row that only others refer to, such as the
// pool of a session that starts, is moved at once.
func TestResealPassesReferences(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	tx, err := r.sys.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = tx.Exec(t.Context(), "SELECT 1 FROM gateway WHERE org_id = $1 FOR KEY SHARE", r.a.ID) // as a foreign key takes it
	require.NoError(t, err)
	_, err = Reseal(t.Context(), r.pool, r.keys(t, r.box), r.a.ID)
	require.NoError(t, err)
	r.requireMoved(t, r.keys(t, r.box), r.a)
}

// TestResealConcurrentWriter: a server of v1.2.0 goes on writing a secret with
// the installation key while the job runs. Its last value stays, whoever wins
// each round, and ends up with the key of the organization.
func TestResealConcurrentWriter(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	k, c := r.keys(t, r.box), r.col(t, "credential")
	const writes = 200
	done := make(chan error, 1)
	go func() {
		for i := range writes {
			ct, id, err := r.box.Seal(fmt.Appendf(nil, "write %d", i))
			if err == nil {
				_, err = r.sys.Exec(context.WithoutCancel(t.Context()), "UPDATE credential SET ciphertext = $1, key_id = $2 WHERE org_id = $3 AND ciphertext IS NOT NULL", ct, id, r.a.ID)
			}
			if err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	runs := 0
	for writing := true; writing; runs++ {
		select {
		case err := <-done:
			require.NoError(t, err)
			writing = false
		default:
		}
		if _, err := Reseal(t.Context(), r.pool, k, r.a.ID); err != nil {
			require.ErrorIs(t, err, errBusy)
			require.True(t, writing, "nobody writes any more")
		}
	}
	require.Greater(t, runs, 1)
	v := r.value(t, r.a.ID, c, "ciphertext")
	assert.Regexp(t, "^org:", v.keyID)
	plain, err := k.Open(t.Context(), r.a.ID, v.ct, v.keyID)
	require.NoError(t, err)
	assert.Equal(t, fmt.Sprintf("write %d", writes-1), string(plain))
}

// BenchmarkReseal moves 10 000 values of one organization.
func BenchmarkReseal(b *testing.B) {
	r := newRig(b)
	k := r.keys(b, r.box)
	for b.Loop() {
		b.StopTimer()
		r.exec(b, "DELETE FROM gateway WHERE name LIKE $1", r.box.KeyID()+"-%")
		r.many(b, r.a, 10_000, r.box)
		b.StartTimer()
		res, err := Reseal(b.Context(), r.pool, k, r.a.ID)
		require.NoError(b, err)
		require.GreaterOrEqual(b, res.Moved, 10_000)
	}
}

// BenchmarkLook looks for something to move when nothing is left, with 100 000
// secrets in the largest table.
func BenchmarkLook(b *testing.B) {
	r := newRig(b)
	k := r.keys(b, r.box)
	r.many(b, r.a, 100_000, r.box)
	for _, org := range []dbtest.Tenant{r.a, r.b} {
		_, err := Reseal(b.Context(), r.pool, k, org.ID)
		require.NoError(b, err)
	}
	c := r.client(b, k, slog.New(slog.DiscardHandler))
	for b.Loop() {
		left, err := EnqueueReseal(b.Context(), r.pool, c, r.box.KeyID(), false)
		require.NoError(b, err)
		require.Zero(b, left)
	}
}
