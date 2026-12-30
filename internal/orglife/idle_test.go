package orglife

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river/rivertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestIdleFirstRunCounts: the first run writes the number of idle organizations into the
// journal of the installation and does nothing else, and so does each run of the next 24
// hours, as after a restart. One that breaks off is repeated. When the event has left the
// journal the job counts once more.
func TestIdleFirstRunCounts(t *testing.T) {
	r := newIdleRig(t)
	org, owner := r.org(t, IdleAfter+day)
	paid, _ := r.org(t, IdleAfter+day)
	r.plans[paid] = idlePlan{paid: true}
	const data = "SELECT data::text FROM audit_event WHERE org_id IS NULL AND action = 'instance.idle_count' ORDER BY id DESC LIMIT 1"

	stopped, stop := context.WithCancel(rivertest.WorkContext(t.Context(), r.client))
	free := r.idle.deps.Plan
	r.idle.deps.Plan = func(ctx context.Context, org uuid.UUID) (IdlePlan, error) { stop(); return free(ctx, org) }
	require.ErrorIs(t, r.idle.Run(stopped), context.Canceled)
	r.idle.deps.Plan = free
	require.Zero(t, r.events(t, uuid.Nil, "instance.idle_count"), "the server stopped in the middle")

	r.run(t)
	assert.JSONEq(t, `{"organizations": 1, "not_checked": 0}`, one[string](t, r.rig, data))
	assert.Contains(t, r.log.String(), "organizations=1")
	r.run(t)
	r.later(t, day-time.Minute)
	r.run(t)
	assert.Equal(t, 1, r.events(t, uuid.Nil, "instance.idle_count"))
	assert.Empty(t, r.queued(t, org))

	r.later(t, time.Minute)
	r.run(t)
	assert.Equal(t, []uuid.UUID{owner}, r.queued(t, org), "the second day")
	assert.Empty(t, r.queued(t, paid))

	require.NoError(t, r.deliver(t, org, owner))
	r.later(t, IdleNotice+day)
	r.exec(t, "DELETE FROM audit_event WHERE action = 'instance.idle_count'")
	r.run(t)
	assert.Equal(t, "active", r.state(t, org), "due, but counted once more")
	assert.Equal(t, 1, r.events(t, uuid.Nil, "instance.idle_count"))
	r.later(t, day)
	r.run(t)
	assert.Equal(t, "pending_deletion", r.state(t, org))
}

// TestIdleNoticeThenDeletion: both enabled owners get one letter each, nobody else does.
// After the day that it names the organization waits 30 days for its purge, by the system,
// and the owners hear of it. One that was idle for 89 days waits for the 90th.
func TestIdleNoticeThenDeletion(t *testing.T) {
	r := newIdleRig(t)
	r.counted(t)
	org, first := r.org(t, IdleAfter-day)
	second := dbtest.User(t, r.pool, org, principal.RoleOwner)
	dbtest.User(t, r.pool, org, principal.RoleAdmin)
	r.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'admin' WHERE org_id = $1 AND user_id = $2", org, dbtest.User(t, r.pool, org, principal.RoleOwner))
	ofB := dbtest.Rows(t, r.sys, r.b.ID)
	r.run(t)
	require.Empty(t, r.queued(t, org), "89 days")
	r.later(t, day+time.Minute)
	r.run(t)
	require.ElementsMatch(t, []uuid.UUID{first, second}, r.queued(t, org))
	r.run(t)
	require.Len(t, r.queued(t, org), 2, "no second one while the first one waits")

	until := time.Now().UTC().Add(IdleNotice).Format(letterDay)
	for _, owner := range []uuid.UUID{first, second} {
		require.NoError(t, r.deliver(t, org, owner))
	}
	mail := func(user uuid.UUID) string {
		return one[string](t, r.rig, "SELECT email FROM users WHERE id = $1", user)
	}
	assert.Equal(t, []letter{{mail(first), until}, {mail(second), until}}, r.letters[org])
	assert.Equal(t, 2, r.events(t, org, "organization.idle_notice"))
	for range 14 {
		r.run(t)
		require.Equal(t, "active", r.state(t, org))
		require.Empty(t, r.queued(t, org), "sent already")
		r.later(t, day)
	}
	r.run(t)
	require.Equal(t, "active", r.state(t, org), "the day that the letter names is not over")

	r.later(t, day)
	both := []string{"werbot_org_changed " + org.String(), "werbot_org_state_changed " + org.String()}
	assert.Equal(t, both, r.notified(t, func() { r.run(t) }))
	assert.Equal(t, "pending_deletion", r.state(t, org))
	assert.Equal(t, `system organization `+org.String()+` {"by": "idle"} t`, r.event(t, "organization.delete"))
	purge := one[time.Time](t, r.rig, "SELECT purge_after FROM organization WHERE id = $1 AND deleted_by IS NULL", org)
	assert.WithinDuration(t, time.Now().Add(PendingDeletion), purge, time.Minute)
	want := map[string]string{"org": org.String(), "before": purge.UTC().Format(letterDay), "url": "https://werbot.example.test"}
	require.Len(t, r.mails.Of("org_idle_deleted"), 2)
	assert.ElementsMatch(t, []string{mail(first), mail(second)}, r.mails.To("org_idle_deleted"))
	assert.Equal(t, want, r.mails.Of("org_idle_deleted")[0].Data)
	assert.Len(t, r.letters[org], 2)
	assert.Equal(t, ofB, dbtest.Rows(t, r.sys, r.b.ID))
	assert.Equal(t, "active", r.state(t, r.a.ID))
}

// TestIdleLetterForgotten: a letter that is older than 28 days, or that the retention of
// the plan took, deletes nothing: a new one goes out.
func TestIdleLetterForgotten(t *testing.T) {
	r := newIdleRig(t)
	r.counted(t)
	old, ownerOfOld := r.org(t, IdleAfter+day)
	lost, ownerOfLost := r.org(t, IdleAfter+day)
	r.run(t)
	require.NoError(t, r.deliver(t, old, ownerOfOld))
	require.NoError(t, r.deliver(t, lost, ownerOfLost))
	r.later(t, IdleNotice+day)
	r.exec(t, "UPDATE audit_event SET created_at = created_at - interval '14 days' WHERE org_id = $1 AND action = 'organization.idle_notice'", old)
	r.exec(t, "DELETE FROM audit_event WHERE org_id = $1", lost)
	r.run(t)
	for org, owner := range map[uuid.UUID]uuid.UUID{old: ownerOfOld, lost: ownerOfLost} {
		assert.Equal(t, "active", r.state(t, org))
		assert.Equal(t, []uuid.UUID{owner}, r.queued(t, org))
		require.NoError(t, r.deliver(t, org, owner))
		assert.Len(t, r.letters[org], 2)
	}
}

// TestIdleOneFailureDoesNotStop: an organization that cannot be deleted is logged and
// leaves the others their turn, a run takes no more than its number, and one without the
// time for a whole turn begins none.
func TestIdleOneFailureDoesNotStop(t *testing.T) {
	r := newIdleRig(t)
	r.counted(t)
	unknown, _ := r.org(t, IdleAfter+day)
	r.plans[unknown] = idlePlan{unknown: errNoAnswer}
	var orgs []uuid.UUID
	for range 5 {
		org, _ := r.org(t, IdleAfter+day)
		orgs = append(orgs, org)
	}
	warned := func() (n int) {
		for _, org := range orgs {
			n += len(r.queued(t, org))
		}
		return n
	}
	short, cancel := context.WithTimeout(rivertest.WorkContext(t.Context(), r.client), idleTurn-time.Second)
	defer cancel()
	require.NoError(t, r.idle.Run(short))
	assert.Zero(t, warned())
	assert.Contains(t, r.log.String(), "left_for_the_next_run=6")

	r.idle.perRun = 2
	r.run(t)
	assert.Equal(t, 2, warned())
	r.idle.perRun = idlePerRun
	r.run(t)
	assert.Equal(t, 5, warned())
	assert.Empty(t, r.queued(t, unknown))
	assert.Contains(t, r.log.String(), unknown.String()+` err="no answer"`)
}

// TestIdleOnlyInCloud: outside a cloud the job asks nothing, not even the database, and
// without a mail server it says that nobody can be warned.
func TestIdleOnlyInCloud(t *testing.T) {
	r := newIdleRig(t)
	r.counted(t)
	org, owner := r.org(t, IdleAfter+day)
	r.warned(t, org, owner)
	asked := r.asked
	send, pool := r.idle.deps.Send, r.life.pool

	r.life.pool = nil // a query would panic
	r.cloud = false
	r.run(t)
	require.NoError(t, r.idle.notice(t.Context(), IdleNoticeArgs{Org: org, User: owner}))
	r.cloud, r.idle.deps.Send = true, nil
	r.run(t)
	require.NoError(t, r.idle.notice(t.Context(), IdleNoticeArgs{Org: org, User: owner}))
	assert.Contains(t, r.log.String(), "without a mail server nobody can be warned")
	assert.Equal(t, asked, r.asked)

	r.life.pool, r.idle.deps.Send = pool, send
	r.run(t)
	assert.Equal(t, "pending_deletion", r.state(t, org), "control")
}
