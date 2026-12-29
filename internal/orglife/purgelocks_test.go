package orglife

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/sdk/recordings"
)

// TestPurgeLastLook: what forbids a purge is asked again in the last transaction: A became the
// last organization of an instance admin, or has the key of the installation or a child,
// since the steps before. The purge ends when that is over.
func TestPurgeLastLook(t *testing.T) {
	t.Parallel()
	for reason, sql := range map[string][2]string{
		"last_admin_organization": {"UPDATE users SET instance_admin = id = '$A'", "UPDATE users SET instance_admin = id = '$B'"},
		"signing_key":             {signingKey, "DELETE FROM oauth_signing_key"},
		"child_organizations":     {childOf, childless},
	} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			r := newPurgerRig(t)
			do := func(sql string) {
				t.Helper()
				if reason != "last_admin_organization" {
					sql = strings.ReplaceAll(sql, "$A", "'"+r.a.ID.String()+"'")
				}
				r.exec(t, strings.NewReplacer("$A", r.a.Owner.String(), "$B", r.b.Owner.String()).Replace(sql))
			}
			before := 2 + len((&purgeRun{Purger: &Purger{}}).steps()) // the looks at the legal holds: of begin, and before each step
			r.holds = func(look int) ([]recordings.Window, error) {
				if look == before {
					do(sql[0])
				}
				return nil, nil
			}
			require.False(t, r.run(t))
			require.False(t, r.gone(t))
			assert.Equal(t, []string{blocked + reason}, r.events(t))
			do(sql[1])
			r.later(t, day)
			require.False(t, r.run(t))
			r.requirePurged(t)
		})
	}
}

// TestPurgeLocksInstallationFirst: a purge waits for the installation without the lock of the
// organization, as the deletion of an account and of an organization do.
func TestPurgeLocksInstallationFirst(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	tx, err := r.sys.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = tx.Exec(t.Context(), "SELECT FROM installation FOR UPDATE")
	require.NoError(t, err)
	done := make(chan bool, 1)
	go func() { more, _ := r.purger.Run(t.Context()); done <- more }()
	r.waitLock(t, 1)
	_, err = tx.Exec(t.Context(), "SELECT FROM organization WHERE id = $1 FOR UPDATE NOWAIT", r.a.ID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(t.Context()))
	require.False(t, <-done)
	r.requirePurged(t)
}

// TestPurgeLocksMembersBeforeOrganization: the last step waits for a change of the account of
// a member, or of the membership, without the lock of the organization, whose journal
// such a change can write to.
func TestPurgeLocksMembersBeforeOrganization(t *testing.T) {
	t.Parallel()
	for name, lock := range map[string]string{"account": "SELECT FROM users WHERE id = $1 FOR NO KEY UPDATE",
		"membership": "SELECT FROM membership WHERE user_id = $1 FOR NO KEY UPDATE"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newPurgerRig(t)
			tx, err := r.sys.Begin(t.Context())
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
			_, err = tx.Exec(t.Context(), lock, r.a.Member)
			require.NoError(t, err)
			done := make(chan bool, 1)
			go func() { more, _ := r.purger.Run(t.Context()); done <- more }()
			r.waitLock(t, 1)
			_, err = tx.Exec(t.Context(), "SELECT FROM organization WHERE id = $1 FOR UPDATE NOWAIT", r.a.ID)
			require.NoError(t, err)
			require.NoError(t, tx.Commit(t.Context()))
			require.False(t, <-done)
			r.requirePurged(t)
		})
	}
}

// TestPurgeQueuesForAccounts: the last step waits for a session start of a member, also in
// another organization, in the queue of the account and without a lock of any account.
func TestPurgeQueuesForAccounts(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	tx, err := r.sys.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = tx.Exec(t.Context(), "SELECT pg_advisory_xact_lock_shared(support_end_queue('00000000-0000-0000-0000-000000000000', $1))", r.a.Member)
	require.NoError(t, err)
	done := make(chan bool, 1)
	go func() { more, _ := r.purger.Run(t.Context()); done <- more }()
	r.waitLock(t, 1)
	_, err = tx.Exec(t.Context(), "SELECT FROM users WHERE id IN (SELECT user_id FROM membership WHERE org_id = $1) FOR UPDATE NOWAIT", r.a.ID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(t.Context()))
	require.False(t, <-done)
	r.requirePurged(t)
}

// TestPurgeAdminLeavesMeanwhile: A and B have an instance admin each, and that of B goes while
// a purge of A waits for the lock of the installation. The answer comes under that lock:
// nothing is deleted, and once somebody else can manage the installation the purge
// comes with its next date.
func TestPurgeAdminLeavesMeanwhile(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	r.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", r.a.Owner)
	before := r.rig.named(t, r.a.ID)
	tx, err := r.sys.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = tx.Exec(t.Context(), "SELECT FROM installation FOR UPDATE")
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), "UPDATE users SET instance_admin = false WHERE id = $1", r.b.Owner)
	require.NoError(t, err)
	done := make(chan bool, 1)
	go func() { more, _ := r.purger.Run(t.Context()); done <- more }()
	r.waitLock(t, 1)
	require.NoError(t, tx.Commit(t.Context()))
	require.False(t, <-done)
	r.requireUntouched(t, before, "no instance admin")
	assert.Equal(t, []string{blocked + "last_admin_organization"}, r.events(t))
	assert.Equal(t, 24, r.left(t))
	assert.Contains(t, r.log.String(), "the last organization of an instance admin cannot be deleted")

	r.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", r.b.Admin)
	r.later(t, day)
	others := r.others(t)
	require.False(t, r.run(t))
	r.requirePurged(t)
	assert.Equal(t, others, r.others(t))
}

// TestPurgeHoldWhileItWaits: a legal hold that is set while the last step waits for the lock
// of the installation stops it.
func TestPurgeHoldWhileItWaits(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	var held atomic.Bool
	beforeLast := 2 + len((&purgeRun{Purger: &Purger{}}).steps())
	r.holds = func(look int) ([]recordings.Window, error) {
		if held.Load() {
			return []recordings.Window{{OrgID: r.a.ID}}, nil
		}
		if look != beforeLast {
			return nil, nil
		}
		tx, err := r.sys.Begin(t.Context())
		assert.NoError(t, err)
		_, err = tx.Exec(t.Context(), "SELECT FROM installation FOR UPDATE")
		assert.NoError(t, err)
		go func() {
			r.waitLock(t, 1)
			held.Store(true)
			assert.NoError(t, tx.Commit(t.Context()))
		}()
		return nil, nil
	}
	require.False(t, r.run(t))
	require.False(t, r.gone(t))
	assert.Equal(t, []string{blocked + "legal_hold"}, r.events(t))
	assert.Equal(t, 3, r.rig.named(t, r.a.ID)["membership"])
}

// TestPurgeTellsOtherServers: they hear when the purge begins, when the key is gone and when the
// organization is, to forget what they keep of it.
func TestPurgeTellsOtherServers(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	conn, err := r.sys.Acquire(t.Context())
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(t.Context(), "LISTEN "+pgnotify.OrgStateChanged)
	require.NoError(t, err)
	require.False(t, r.run(t))
	r.requirePurged(t)
	var heard []string
	for {
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		n, err := conn.Conn().WaitForNotification(ctx)
		cancel()
		if err != nil {
			break
		}
		heard = append(heard, n.Payload)
	}
	a := r.a.ID.String()
	assert.Equal(t, []string{a, a, a}, heard)
}
