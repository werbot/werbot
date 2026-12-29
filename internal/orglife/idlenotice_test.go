package orglife

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river/rivertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk/recordings"
)

// TestIdleNeedsSentLetter: a letter that waits or that the mail server refuses is none,
// however long that lasts.
func TestIdleNeedsSentLetter(t *testing.T) {
	r := newIdleRig(t)
	r.counted(t)
	org, owner := r.org(t, IdleAfter+day)
	r.run(t)
	r.refuse = func(string) error { return errNoAnswer }
	for range 6 {
		require.ErrorIs(t, r.deliver(t, org, owner), errNoAnswer)
		r.later(t, 10*day)
		r.run(t)
		require.Equal(t, "active", r.state(t, org))
		require.Equal(t, []uuid.UUID{owner}, r.queued(t, org), "one letter, still on its way")
	}
	r.exec(t, "UPDATE river_job SET state = 'discarded', finalized_at = now() WHERE args->>'org_id' = $1::uuid::text", org)
	r.run(t)
	require.Equal(t, "active", r.state(t, org))
	require.Zero(t, r.events(t, org, "organization.idle_notice"))
	require.Len(t, r.queued(t, org), 1, "a new one once the first was given up")

	r.refuse = nil
	require.NoError(t, r.deliver(t, org, owner))
	r.later(t, IdleNotice+day)
	r.run(t)
	assert.Equal(t, "pending_deletion", r.state(t, org), "control")
}

// TestIdleNoticeCrash: the mail server takes the letter and the note of it fails. Nothing
// is deleted without the note. The next try sends a second letter and records it, and a
// further one sends nothing. While the mail server is asked no transaction holds anything.
func TestIdleNoticeCrash(t *testing.T) {
	r := newIdleRig(t)
	r.counted(t)
	org, owner := r.org(t, IdleAfter+day)
	r.run(t)
	cfg := r.pool.Config()
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = "100ms"
	short, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(short.Close)
	usual := r.life.pool
	r.life.pool = short
	blocker, err := r.sys.Begin(t.Context())
	require.NoError(t, err)
	defer blocker.Rollback(t.Context()) //nolint:errcheck // a no-op after the first one
	r.refuse = func(string) error {
		for _, sql := range []string{"SELECT FROM installation FOR UPDATE NOWAIT", "SELECT FROM organization FOR UPDATE NOWAIT"} {
			_, err := blocker.Exec(t.Context(), sql)
			assert.NoError(t, err, "no lock is held")
		}
		assert.Zero(t, short.Stat().AcquiredConns(), "no transaction is open")
		return nil
	}
	require.ErrorIs(t, r.deliver(t, org, owner), apperr.ErrUnavailable)
	require.NoError(t, blocker.Rollback(t.Context()))
	require.Len(t, r.letters[org], 1, "it left")
	require.Zero(t, r.events(t, org, "organization.idle_notice"))

	r.life.pool, r.refuse = usual, nil
	r.later(t, 40*day)
	r.run(t)
	require.Equal(t, "active", r.state(t, org), "no note, no deletion")
	require.NoError(t, r.deliver(t, org, owner))
	assert.Len(t, r.letters[org], 2)
	assert.Equal(t, 1, r.events(t, org, "organization.idle_notice"))
	worked, err := r.idle.take(rivertest.WorkContext(t.Context(), r.client), idleOrg{id: org, stage: idleUnwarned})
	require.ErrorIs(t, err, errNotIdle, "selected before the letter left")
	assert.False(t, worked)
	assert.Empty(t, r.queued(t, org))
	require.NoError(t, r.idle.notice(t.Context(), IdleNoticeArgs{Org: org, User: owner}))
	assert.Len(t, r.letters[org], 2, "River lost the end of the job: told already")
	r.later(t, IdleNotice)
	r.run(t)
	assert.Equal(t, "active", r.state(t, org), "the time counts from the second letter")
	r.later(t, day)
	r.run(t)
	assert.Equal(t, "pending_deletion", r.state(t, org))
}

// TestIdleNoticeAtTheEnd: the time of the job is over, or the server stops, just when the
// mail server has taken the letter. It is recorded all the same.
func TestIdleNoticeAtTheEnd(t *testing.T) {
	r := newIdleRig(t)
	r.counted(t)
	org, owner := r.org(t, IdleAfter+day)
	r.run(t)
	ctx, stop := context.WithCancel(t.Context())
	r.refuse = func(string) error { stop(); return nil }
	require.NoError(t, r.idle.notice(ctx, IdleNoticeArgs{Org: org, User: owner}))
	assert.Equal(t, 1, r.events(t, org, "organization.idle_notice"))
}

// TestIdleOwnersApart: the letters of two owners leave 10 days apart. No letter names a day
// on which the organization is deleted already, the deletion waits for the second one, and it
// waits while that is on its way.
func TestIdleOwnersApart(t *testing.T) {
	r := newIdleRig(t)
	r.counted(t)
	org, first := r.org(t, IdleAfter+day)
	second := dbtest.User(t, r.pool, org, principal.RoleOwner)
	stuck, owner := r.org(t, IdleAfter+day)
	never := dbtest.User(t, r.pool, stuck, principal.RoleOwner)
	r.run(t)
	require.NoError(t, r.deliver(t, org, first))
	require.NoError(t, r.deliver(t, stuck, owner))
	r.later(t, 10*day)
	require.NoError(t, r.deliver(t, org, second))
	assert.Equal(t, time.Now().UTC().Add(IdleNotice).Format(letterDay), r.letters[org][1].until)
	for range 14 {
		r.later(t, day)
		r.run(t)
		require.Equal(t, "active", r.state(t, org))
		require.Equal(t, "active", r.state(t, stuck), "the second letter is still on its way")
	}
	r.later(t, day)
	r.exec(t, "UPDATE river_job SET state = 'discarded', finalized_at = now() WHERE args->>'user_id' = $1::uuid::text", never)
	r.run(t)
	assert.Equal(t, "pending_deletion", r.state(t, org))
	assert.Equal(t, "pending_deletion", r.state(t, stuck), "given up: the first letter counts")
}

// TestIdleLetterToFormerOwner: the only letter that left went to an owner who is gone since.
// It does not count: the one who is left gets a letter of their own, and the time for it.
func TestIdleLetterToFormerOwner(t *testing.T) {
	r := newIdleRig(t)
	r.counted(t)
	org, gone := r.org(t, IdleAfter+day)
	left := dbtest.User(t, r.pool, org, principal.RoleOwner)
	r.run(t)
	require.NoError(t, r.deliver(t, org, gone))
	r.exec(t, "UPDATE river_job SET state = 'discarded', finalized_at = now() WHERE args->>'user_id' = $1::uuid::text", left)
	r.later(t, IdleNotice+day)
	r.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'admin' WHERE org_id = $1 AND user_id = $2", org, gone)
	r.run(t)
	require.Equal(t, "active", r.state(t, org))
	require.Equal(t, []uuid.UUID{left}, r.queued(t, org))
	require.NoError(t, r.deliver(t, org, left))
	r.later(t, IdleNotice+day)
	r.run(t)
	assert.Equal(t, "pending_deletion", r.state(t, org), "control")
}

// TestIdleOwnerRestores: an owner takes the deletion back, and everything is there. The
// next runs leave the organization alone, the purge does not come, and the time begins
// anew: a new letter goes out after 90 days. The same when an instance admin does it. A
// deletion by an instance admin after that is not for the owner to take back.
func TestIdleOwnerRestores(t *testing.T) {
	r := newIdleRig(t)
	r.counted(t)
	purger := NewPurger(r.pool, r.stores, PurgeDeps{Holds: func(context.Context) ([]recordings.Window, error) { return nil, nil }}, r.idle.logger)
	for name, back := range map[string]func(org, owner uuid.UUID) error{
		"owner": func(org, owner uuid.UUID) error {
			return r.life.Restore(t.Context(), principal.Principal{OrgID: org, UserID: owner, Role: principal.RoleOwner})
		},
		"instance admin": func(org, _ uuid.UUID) error { return r.life.Resume(t.Context(), r.admin, org) },
	} {
		org, owner := r.org(t, IdleAfter+day)
		r.warned(t, org, owner)
		rows := dbtest.Rows(t, r.sys, org)
		r.run(t)
		require.Equal(t, "pending_deletion", r.state(t, org), name)
		r.later(t, PendingDeletion-day)
		require.NoError(t, back(org, owner), name)
		assert.Equal(t, "active", r.state(t, org), name)
		after := dbtest.Rows(t, r.sys, org)
		for _, table := range []string{"audit_event", "usage_daily"} {
			delete(rows, table)
			delete(after, table)
		}
		assert.Equal(t, rows, after, "%s: all rows", name)

		for range 8 { // 80 days
			r.later(t, 10*day)
			r.run(t)
			due, err := purger.due(t.Context())
			require.NoError(t, err)
			require.NotContains(t, due, org, name)
			require.Equal(t, "active", r.state(t, org), name)
			require.Empty(t, r.queued(t, org), "%s: no letter", name)
		}
		r.later(t, 11*day)
		r.run(t)
		require.Equal(t, "active", r.state(t, org), "%s: the letter from before does not count", name)
		require.Len(t, r.queued(t, org), 1, "%s: the time is over again", name)

		_, err := r.life.DeleteByAdmin(t.Context(), r.admin, org)
		require.NoError(t, err)
		require.ErrorIs(t, r.life.Restore(t.Context(), principal.Principal{OrgID: org, UserID: owner, Role: principal.RoleOwner}), errAdminRestores, name)
		require.NoError(t, r.life.Resume(t.Context(), r.admin, org))
		r.exec(t, "DELETE FROM river_job")
	}
}
