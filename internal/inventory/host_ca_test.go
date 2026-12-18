package inventory_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

func TestRenewDuringRotation(t *testing.T) {
	e := setupHosts(t)
	id, s := e.enrolledHost(t, "web-1")
	nextTarget := e.ca.startRotation(t, e.org, "target")
	nextHost := e.ca.startRotation(t, e.org, "host")

	r, err := renew(t, e.hosts, id, s)
	require.NoError(t, err)
	assert.Equal(t, nextHost.PublicKey().Marshal(), r.Certificate.SignatureKey.Marshal(), "signed by the next host CA")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM ssh_host WHERE id = $1 AND ca_generation = 2", id))
	assert.Equal(t, []string{keyLine(e.ca.target.PublicKey()), keyLine(nextTarget.PublicKey())}, r.TargetCAKeys)
	assert.Equal(t, []string{keyLine(e.ca.host.PublicKey()), keyLine(nextHost.PublicKey())}, r.HostCAKeys)
}

// pending reports the RenewPending of the only host of the organization.
func (e hostEnv) pending(t *testing.T) bool {
	t.Helper()
	hs, err := e.hosts.List(e.ctx, e.ownerP())
	require.NoError(t, err)
	require.Len(t, hs, 1)
	return hs[0].RenewPending
}

// TestRenewRotationStartedMeanwhile: a host CA rotation committed while the
// certificate was signed with the current key refuses the renewal (the
// rotation would count the host as renewed); the retry signs with the next
// key (Ruling T4-a).
func TestRenewRotationStartedMeanwhile(t *testing.T) {
	e := setupHosts(t)
	id, s := e.enrolledHost(t, "web-1")
	e.exec(t, "UPDATE ssh_host SET cert_expires_at = now() + interval '1 day' WHERE id = $1", id)
	var next ssh.Signer
	e.ca.onSign = func() { next = e.ca.startRotation(t, e.org, "host") }

	_, err := renew(t, e.hosts, id, s)
	require.ErrorIs(t, err, apperr.ErrUnavailable)
	assert.ErrorContains(t, err, "CA rotation changed; retry")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM ssh_host WHERE id = $1 AND ca_generation = 1 AND cert_expires_at < now() + interval '2 days'", id),
		"nothing stored")
	assert.Equal(t, 0, e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'host.renew'"))
	assert.True(t, e.pending(t))

	r, err := renew(t, e.hosts, id, s)
	require.NoError(t, err, "the retry")
	assert.Equal(t, next.PublicKey().Marshal(), r.Certificate.SignatureKey.Marshal())
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM ssh_host WHERE id = $1 AND ca_generation = 2", id))
	assert.False(t, e.pending(t), "renewed since the rotation started")
}

// TestEnrollRotationStartedMeanwhile: a target or host CA rotation committed
// between reading the CA keys, signing and the transaction refuses the
// enrollment; the token is not spent and no host is stored (Ruling T4-a).
func TestEnrollRotationStartedMeanwhile(t *testing.T) {
	e := setupHosts(t)
	ctx := context.Background()
	tok, raw := e.joinToken(t, nil, 0)
	in := signedIn(t, raw, "web-1")
	next := map[string]ssh.Signer{}
	for _, purpose := range []string{"target", "host"} {
		e.ca.onSign = func() { next[purpose] = e.ca.startRotation(t, e.org, purpose) }
		_, err := e.hosts.Enroll(ctx, in)
		require.ErrorIs(t, err, apperr.ErrUnavailable, purpose)
		assert.ErrorContains(t, err, "CA rotation changed; retry", purpose)
		assert.Equal(t, 0, e.count(t, "SELECT count(*) FROM ssh_host"), purpose)
		assert.Equal(t, 0, e.uses(t, tok.ID), purpose)
	}

	en, err := e.hosts.Enroll(ctx, in)
	require.NoError(t, err, "the retry")
	assert.Equal(t, next["host"].PublicKey().Marshal(), en.Certificate.SignatureKey.Marshal())
	assert.Equal(t, []string{keyLine(e.ca.target.PublicKey()), keyLine(next["target"].PublicKey())}, en.TargetCAKeys)
	assert.Equal(t, 1, e.uses(t, tok.ID))
	assert.False(t, e.pending(t))

	// Finished while a host signed under the rotation enrolled: its answer
	// would still list the retired host CA key.
	e.ca.onSign = func() { e.ca.finishRotation(t, e.org, "host") }
	_, err = e.hosts.Enroll(ctx, signedIn(t, raw, "web-2"))
	require.ErrorIs(t, err, apperr.ErrUnavailable, "finished")
	assert.Equal(t, 1, e.uses(t, tok.ID), "finished")
}

// rotationBehindLock returns an onSign hook that starts a host CA rotation
// in a transaction of its own and leaves it open. Once a saving transaction
// waits for the org_ca row lock, the rotation commits and done receives nil;
// when nothing waits within 5 s it commits anyway and done receives an error.
func (e hostEnv) rotationBehindLock(t *testing.T) (hook func(), done <-chan error) {
	ch := make(chan error, 1)
	next := keyLine(e.ca.nextKey(t).PublicKey())
	login := dbtest.LoginPool(t, e.pool) // sees the lock waits of the app connections
	sys := dbtest.SystemPool(t, e.pool)
	return func() {
		ctx := context.Background()
		tx, err := sys.Begin(ctx)
		if err == nil {
			if _, err = tx.Exec(ctx, rotateSQL, e.org, "host", next); err != nil {
				_ = tx.Rollback(ctx)
			}
		}
		if err != nil {
			ch <- err
			return
		}
		go func() { ch <- commitOnceWaited(ctx, login, tx) }()
	}, ch
}

func commitOnceWaited(ctx context.Context, pool *pgxpool.Pool, tx pgx.Tx) error {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		var waiting bool
		err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database()
			AND wait_event_type = 'Lock' AND query LIKE '%LockOrgCAs%')`).Scan(&waiting)
		if err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		if waiting {
			return tx.Commit(ctx)
		}
	}
	return errors.Join(errors.New("no transaction waited for the org_ca lock"), tx.Commit(ctx))
}

// TestEnrollWaitsForRotationLock: a rotation updated but not yet committed
// when the enrollment checks the CAs makes the check wait for it and then
// refuse: the share lock keeps a rotation from committing between the check
// and the commit (Ruling T4-a).
func TestEnrollWaitsForRotationLock(t *testing.T) {
	e := setupHosts(t)
	tok, raw := e.joinToken(t, nil, 0)
	hook, done := e.rotationBehindLock(t)
	e.ca.onSign = hook
	_, err := e.hosts.Enroll(context.Background(), signedIn(t, raw, "web-1"))
	require.NoError(t, <-done)
	require.ErrorIs(t, err, apperr.ErrUnavailable)
	assert.ErrorContains(t, err, "CA rotation changed; retry")
	assert.Equal(t, 0, e.count(t, "SELECT count(*) FROM ssh_host"))
	assert.Equal(t, 0, e.uses(t, tok.ID))
}

// TestRenewWaitsForRotationLock is TestEnrollWaitsForRotationLock for Renew.
func TestRenewWaitsForRotationLock(t *testing.T) {
	e := setupHosts(t)
	id, s := e.enrolledHost(t, "web-1")
	hook, done := e.rotationBehindLock(t)
	e.ca.onSign = hook
	_, err := renew(t, e.hosts, id, s)
	require.NoError(t, <-done)
	require.ErrorIs(t, err, apperr.ErrUnavailable)
	assert.ErrorContains(t, err, "CA rotation changed; retry")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM ssh_host WHERE id = $1 AND ca_generation = 1", id))
	assert.True(t, e.pending(t), "the host still holds a certificate of the old generation")
}
