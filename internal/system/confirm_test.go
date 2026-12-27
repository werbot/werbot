package system_test

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/system"
)

func (d marksDB) count(t *testing.T, sql string, args ...any) (n int) {
	t.Helper()
	require.NoError(t, d.sys.QueryRow(t.Context(), sql, args...).Scan(&n))
	return n
}

// TestConfirm: only an instance admin confirms, and only the change of the code. Then
// the marks are recorded, the stop is over and one event names the person.
func TestConfirm(t *testing.T) {
	d := newMarksDB(t)
	a, b := dbtest.NewTenant(t, d.pool, "a"), dbtest.NewTenant(t, d.pool, "b")
	var admin, member string
	require.NoError(t, d.sys.QueryRow(t.Context(), "UPDATE users SET instance_admin = true WHERE id = $1 RETURNING email", a.Admin).Scan(&admin))
	require.NoError(t, d.sys.QueryRow(t.Context(), "SELECT email FROM users WHERE id = $1", b.Admin).Scan(&member))
	before := d.now
	before.Address = "before.example.test"
	d.set(t, asJSON(t, before), "")
	_, _, err := d.inst.Start(t.Context())
	require.NoError(t, err)
	bound, stopped := d.stored(t)
	require.NotEmpty(t, stopped)
	const events = "SELECT count(*) FROM audit_event WHERE action = 'installation.confirm'"
	unchanged := func(why string) {
		t.Helper()
		gotBound, gotStopped := d.stored(t)
		assert.Equal(t, [2]string{bound, stopped}, [2]string{gotBound, gotStopped}, why)
		assert.Zero(t, d.count(t, events), why)
	}

	s, code, done, err := d.inst.Confirm(t.Context(), admin, "")
	require.NoError(t, err)
	assert.False(t, done)
	assert.Regexp(t, "^[0-9a-f]{8}$", code)
	assert.Equal(t, []string{"address"}, s.Changed)
	unchanged("no code")

	other := d.inst
	other.Address = "other.example.test"
	_, otherCode, _, err := other.Confirm(t.Context(), admin, "")
	require.NoError(t, err)
	require.NotEqual(t, code, otherCode)
	_, again, done, err := d.inst.Confirm(t.Context(), admin, otherCode)
	require.NoError(t, err)
	assert.False(t, done)
	assert.Equal(t, code, again)
	unchanged("the code of another address")

	for _, by := range []string{member, "nobody@example.test", ""} {
		_, _, done, err = d.inst.Confirm(t.Context(), by, code)
		require.ErrorIs(t, err, apperr.ErrPermissionDenied)
		assert.False(t, done)
		unchanged(by)
	}

	off := d.inst
	off.OutboundOff = true // the code is that of the marks
	_, code, done, err = off.Confirm(t.Context(), " "+admin+" ", code)
	require.NoError(t, err)
	assert.True(t, done)
	assert.NotEmpty(t, code)
	gotBound, gotStopped := d.stored(t)
	assert.JSONEq(t, asJSON(t, d.now), gotBound)
	assert.Empty(t, gotStopped)
	assert.Equal(t, 1, d.count(t, events+` AND org_id IS NULL AND actor_user_id = $1 AND target_type = 'installation' AND target_id = (SELECT id::text FROM installation)
		AND data->'from'->>'address' = 'before.example.test' AND data->'to'->>'address' = $2`, a.Admin, ourAddress))
	assert.Equal(t, 1, d.count(t, events))

	_, code, done, err = d.inst.Confirm(t.Context(), admin, code)
	require.NoError(t, err)
	assert.False(t, done, "nothing to confirm")
	assert.Empty(t, code)
	assert.Equal(t, 1, d.count(t, events))
}

// The code of a change does not fit after another one, also when the server is the same.
func TestConfirmAfterAnotherChange(t *testing.T) {
	d := newMarksDB(t)
	a := dbtest.NewTenant(t, d.pool, "a")
	var admin string
	require.NoError(t, d.sys.QueryRow(t.Context(), "UPDATE users SET instance_admin = true WHERE id = $1 RETURNING email", a.Admin).Scan(&admin))
	first, second := d.now, d.now
	first.Table++
	second.Table += 2
	d.set(t, asJSON(t, first), "")
	_, code, _, err := d.inst.Confirm(t.Context(), admin, "")
	require.NoError(t, err)
	d.set(t, asJSON(t, second), "")
	_, _, done, err := d.inst.Confirm(t.Context(), admin, code)
	require.NoError(t, err)
	assert.False(t, done)
	d.set(t, asJSON(t, first), "")
	_, _, done, err = d.inst.Confirm(t.Context(), admin, code)
	require.NoError(t, err)
	assert.True(t, done, "control")
}

// Of two commands with the same code one confirms, and one whose person lost the right
// while it waited does not.
func TestConfirmAtOnce(t *testing.T) {
	d := newMarksDB(t)
	a := dbtest.NewTenant(t, d.pool, "a")
	var admin string
	require.NoError(t, d.sys.QueryRow(t.Context(), "UPDATE users SET instance_admin = true WHERE id = $1 RETURNING email", a.Admin).Scan(&admin))
	before := d.now
	before.Table++
	d.set(t, asJSON(t, before), "")
	_, code, _, err := d.inst.Confirm(t.Context(), admin, "")
	require.NoError(t, err)

	var wg sync.WaitGroup
	var confirmed atomic.Int64
	for range 4 {
		wg.Go(func() {
			_, _, done, err := d.inst.Confirm(t.Context(), admin, code)
			assert.NoError(t, err)
			if done {
				confirmed.Add(1)
			}
		})
	}
	wg.Wait()
	assert.EqualValues(t, 1, confirmed.Load())
	assert.Equal(t, 1, d.count(t, "SELECT count(*) FROM audit_event WHERE action = 'installation.confirm'"))

	d.set(t, asJSON(t, before), "")
	tx, err := d.sys.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(t.Context()) }()
	_, err = tx.Exec(t.Context(), "SELECT FROM installation FOR UPDATE") // as RemoveInstanceAdmin begins
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), "UPDATE users SET instance_admin = false WHERE id = $1", a.Admin)
	require.NoError(t, err)
	refused := make(chan error, 1)
	go func() { _, _, _, err := d.inst.Confirm(t.Context(), admin, code); refused <- err }()
	login := dbtest.LoginPool(t, d.pool)
	require.Eventually(t, func() bool {
		var waits bool
		err := login.QueryRow(t.Context(), "SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')").Scan(&waits)
		return err == nil && waits
	}, 10*time.Second, 10*time.Millisecond)
	require.NoError(t, tx.Commit(t.Context()))
	require.ErrorIs(t, <-refused, apperr.ErrPermissionDenied)
}

// A database of an older version says what to do.
func TestConfirmOldSchema(t *testing.T) {
	d := newMarksDB(t)
	_, err := dbtest.OwnerPool(t, d.pool).Exec(t.Context(), "ALTER TABLE installation DROP COLUMN bound_to, DROP COLUMN stopped")
	require.NoError(t, err)
	_, _, _, err = d.inst.Confirm(t.Context(), "a@example.test", "")
	require.ErrorContains(t, err, "start the server once first")
}

// TestAwaiting: what waits in the queue and outside, of all organizations.
func TestAwaiting(t *testing.T) {
	d := newMarksDB(t)
	awaiting := func() system.Awaiting {
		t.Helper()
		a, err := d.inst.Awaiting(t.Context())
		require.NoError(t, err)
		return a
	}
	assert.Equal(t, system.Awaiting{}, awaiting())

	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := d.sys.Exec(t.Context(), sql, args...)
		require.NoError(t, err)
	}
	a, b := dbtest.Org(t, d.pool), dbtest.Org(t, d.pool)
	job := func(kind, state, args string) {
		t.Helper()
		exec(`INSERT INTO river_job (kind, state, args, max_attempts, finalized_at) VALUES ($1, $2::text::river_job_state, $3::jsonb, 5, CASE WHEN $2 = 'completed' THEN now() END)`, kind, state, args)
	}
	job("send_email", "available", "{}")
	job("send_email", "retryable", "{}")
	job("send_email", "completed", "{}")
	job("license.check", "scheduled", "{}")
	exec("UPDATE organization SET state = 'pending_deletion', purge_after = now() + interval '1 day' WHERE id = $1", b)
	for pool, ends := range map[string]string{"local": "1 hour", "valid": "1 hour", "also": "2 hours", "ended": "-1 hour"} {
		id := dbtest.Instance(t, d.pool, a, dbtest.Gateway(t, d.pool, a, pool))
		exec("UPDATE gateway_instance SET cert_expires_at = now() + $2::text::interval WHERE id = $1", id, ends)
	}
	got := awaiting()
	assert.Equal(t, []int64{2, 1, 0, 3, 1}, []int64{got.Emails, got.Jobs, got.Passwords, got.Gateways, got.GatewaysEnded})
	require.Len(t, got.Deletions, 1)

	// the table of the module rotation: one resource for each way to a new password
	_, err := dbtest.OwnerPool(t, d.pool).Exec(t.Context(), `CREATE TABLE ee_rotation_policy (resource_id uuid, org_id uuid, enabled bool);
		CREATE TABLE ee_rotation (resource_id uuid, org_id uuid, next_attempt_at timestamptz)`)
	require.NoError(t, err)
	policy := func(res, org uuid.UUID, on bool) {
		t.Helper()
		exec("INSERT INTO ee_rotation_policy VALUES ($1, $2, $3)", res, org, on)
	}
	queued, ended, unused := uuid.New(), uuid.New(), uuid.New()
	off := uuid.New()
	policy(queued, a, true)
	policy(ended, a, true)
	policy(unused, b, true)
	policy(off, a, false)
	job("rotation.retry", "scheduled", `{"resource_id": "`+queued.String()+`"}`)
	job("rotation.retry", "completed", `{"resource_id": "`+ended.String()+`"}`)
	job("rotation.retry", "scheduled", `{"resource_id": "`+off.String()+`"}`)
	assert.EqualValues(t, 1, awaiting().Passwords)
	fx := dbtest.Seed(t, d.pool)
	open := fx.StartSession(t, d.pool, fx.OwnerID)
	var res, org uuid.UUID
	require.NoError(t, d.sys.QueryRow(t.Context(), "SELECT resource_id, org_id FROM session WHERE id = $1", open).Scan(&res, &org))
	policy(res, org, true)
	assert.EqualValues(t, 2, awaiting().Passwords, "an open session")
	exec("UPDATE session SET ended_at = now(), end_reason = 'error' WHERE id = $1", open)
	assert.EqualValues(t, 1, awaiting().Passwords)

	exec("INSERT INTO ee_rotation VALUES ($1, $2, now() - interval '1 day'), ($3, $2, NULL)", ended, a, unused)
	assert.EqualValues(t, 2, awaiting().Passwords, "due, its job has run")

	_, err = dbtest.OwnerPool(t, d.pool).Exec(t.Context(), "ALTER TABLE ee_rotation_policy RENAME COLUMN enabled TO active")
	require.NoError(t, err)
	got = awaiting()
	assert.Zero(t, got.Passwords, "a table that the module has changed")
	assert.EqualValues(t, 2, got.Emails)
}
