package app

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// waiting waits until a transaction of the database waits for a lock of another one.
func (r *purgeStand) waiting(t *testing.T) {
	t.Helper()
	login := dbtest.LoginPool(t, r.pool)
	require.Eventually(t, func() bool {
		var n int
		err := login.QueryRow(t.Context(), "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'").Scan(&n)
		return err == nil && n > 0
	}, 20*time.Second, 10*time.Millisecond)
}

// TestPurgeMeetsDeletionOfAccount: a member of A is deleted while the last step of the purge
// of A runs. Both queue for the accounts first, so one waits for the other and none of them ends
// with a deadlock, whichever comes first, also for a member who belongs to B too.
func TestPurgeMeetsDeletionOfAccount(t *testing.T) {
	t.Parallel()
	for name, inB := range map[string]bool{"member of A": false, "member of both": true} {
		stand := func(t *testing.T) (r *purgeStand, email string) {
			t.Helper()
			r = newPurgeStand(t)
			if inB {
				r.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", r.b.ID, r.a.Member)
			}
			require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT email FROM users WHERE id = $1", r.a.Member).Scan(&email))
			return r, email
		}
		ended := func(t *testing.T, r *purgeStand) {
			t.Helper()
			require.Eventually(t, func() bool { return r.count(t, "SELECT count(*) FROM organization WHERE id = $1", r.a.ID) == 0 }, 20*time.Second, 20*time.Millisecond)
			assert.Equal(t, []string{"organization.purged"}, r.journal(t), "nothing stood in its way")
			assert.Zero(t, r.count(t, "SELECT count(*) FROM users WHERE id IN ($1, $2, $3)", r.a.Owner, r.a.Admin, r.a.Member))
			assert.Equal(t, 3, r.count(t, "SELECT count(*) FROM users WHERE id IN ($1, $2, $3)", r.b.Owner, r.b.Admin, r.b.Member))
			assert.Equal(t, 3, r.count(t, "SELECT count(*) FROM membership WHERE org_id = $1", r.b.ID))
		}
		t.Run(name+", the account first", func(t *testing.T) {
			t.Parallel()
			r, email := stand(t)
			tx, err := r.sys.Begin(t.Context())
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
			for _, lock := range []string{"SELECT pg_advisory_xact_lock(support_end_queue('00000000-0000-0000-0000-000000000000', $1))", "SELECT FROM users WHERE id = $1 FOR UPDATE"} {
				_, err = tx.Exec(t.Context(), lock, r.a.Member) // as DeleteUser begins
				require.NoError(t, err)
			}
			_, err = r.d.Jobs.Insert(t.Context(), orglife.PurgeArgs{}, nil)
			require.NoError(t, err)
			r.waiting(t)
			_, err = r.d.Identity.DeleteUser(t.Context(), tx, email)
			require.NoError(t, err)
			require.NoError(t, tx.Commit(t.Context()))
			ended(t, r)
		})
		t.Run(name+", the purge first", func(t *testing.T) {
			t.Parallel()
			r, email := stand(t)
			answer := make(chan error, 1)
			var once sync.Once
			r.hold.onWindows = func() {
				if !r.lastLook(t) {
					return
				}
				once.Do(func() {
					go func() {
						answer <- pgx.BeginFunc(t.Context(), r.sys, func(tx pgx.Tx) error {
							_, err := r.d.Identity.DeleteUser(t.Context(), tx, email)
							return err
						})
					}()
					r.waiting(t)
				})
			}
			_, err := r.d.Jobs.Insert(t.Context(), orglife.PurgeArgs{}, nil)
			require.NoError(t, err)
			if err := <-answer; inB {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, apperr.ErrNotFound, "the purge deleted it")
			}
			ended(t, r)
		})
	}
}

// TestPurgeMeetsDeprovisioning: a member of A is disabled by a provider while the last step of
// the purge of A runs. Both lock the owners, then the other members, then the organization,
// so the deprovisioning ends and the purge after it, also when the member has a lower id than
// the owner.
func TestPurgeMeetsDeprovisioning(t *testing.T) {
	t.Parallel()
	r := newPurgeStand(t)
	r.exec(t, "UPDATE membership SET role = CASE WHEN user_id = $2 THEN 'owner' ELSE 'member' END WHERE org_id = $1", r.a.ID, r.a.Member)
	require.Negative(t, bytes.Compare(r.a.Owner[:], r.a.Member[:]), "control")
	tx, err := r.sys.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = tx.Exec(t.Context(), "SELECT FROM membership WHERE org_id = $1 AND role = 'owner' FOR UPDATE", r.a.ID) // as Deprovision begins
	require.NoError(t, err)
	_, err = r.d.Jobs.Insert(t.Context(), orglife.PurgeArgs{}, nil)
	require.NoError(t, err)
	r.waiting(t)
	require.NoError(t, r.d.Identity.Deprovision(t.Context(), tx, r.a.ID, r.a.Owner, "scim", "scim:test"))
	require.NoError(t, tx.Commit(t.Context()))
	require.Eventually(t, func() bool { return r.count(t, "SELECT count(*) FROM organization WHERE id = $1", r.a.ID) == 0 }, 20*time.Second, 20*time.Millisecond)
	assert.Equal(t, []string{"organization.purged"}, r.journal(t))
}

// lastLook reports whether the legal holds are asked in the last transaction of the purge of
// A: the key is gone and somebody has the row of A.
func (r *purgeStand) lastLook(t *testing.T) bool {
	if r.count(t, "SELECT count(*) FROM org_key WHERE org_id = $1", r.a.ID) > 0 {
		return false
	}
	var id uuid.UUID
	err := r.sys.QueryRow(t.Context(), "SELECT id FROM organization WHERE id = $1 FOR KEY SHARE SKIP LOCKED", r.a.ID).Scan(&id)
	return err != nil
}
