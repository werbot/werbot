package identity

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// busyStand is a service whose database gives up a wait for a lock after 300 ms, and
// bob, a member of a and of b.
type busyStand struct {
	svc       *Service
	app, sys  *pgxpool.Pool
	a, b      dbtest.Tenant
	bob       uuid.UUID
	owner, me context.Context // of a: its owner, and bob
}

func newBusyStand(t *testing.T) busyStand {
	t.Helper()
	pool, _ := dbtest.New(t)
	app := shortWaits(t, pool)
	s := busyStand{svc: New(app, nil, Config{}), app: app, sys: dbtest.SystemPool(t, pool),
		a: dbtest.NewFullTenant(t, pool, "a"), b: dbtest.NewFullTenant(t, pool, "b")}
	s.svc.SetDeprovisionDeps((&fakeDeps{}).deps())
	s.bob = s.a.Member
	_, err := s.sys.Exec(t.Context(), "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", s.b.ID, s.bob)
	require.NoError(t, err)
	as := func(user uuid.UUID, role string) context.Context {
		return principal.With(t.Context(), principal.Principal{UserID: user, OrgID: s.a.ID, Role: role})
	}
	s.owner, s.me = as(s.a.Owner, principal.RoleOwner), as(s.bob, principal.RoleMember)
	return s
}

// hold takes the membership of bob in a, for which every removal waits.
func (s busyStand) hold(t *testing.T) pgx.Tx {
	t.Helper()
	tx, err := s.sys.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	require.NoError(t, lock("SELECT FROM membership WHERE org_id = $1 AND user_id = $2 FOR UPDATE", s.a.ID, s.bob)(tx))
	return tx
}

// rows is every row that a removal may touch, of the organization org.
func (s busyStand) rows(t *testing.T, org uuid.UUID) (out string) {
	t.Helper()
	var parts []string
	for _, table := range []string{"membership", "team_member", "user_session", "cli_session", "one_time_token", "agent", "agent_run",
		"access_grant", "approval", "session", "audit_event"} {
		parts = append(parts, "SELECT '"+table+" ' || to_jsonb(t)::text AS r FROM "+table+" t WHERE org_id = $1")
	}
	require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT string_agg(r, E'\n' ORDER BY r) FROM ("+strings.Join(parts, " UNION ALL ")+")", org).Scan(&out))
	return out
}

// changed returns the rows of before that after has not, and the other way round.
func changed(before, after string) (gone, added []string) {
	old, now := strings.Split(before, "\n"), strings.Split(after, "\n")
	in := func(rows []string) func(string) bool { return func(r string) bool { return slices.Contains(rows, r) } }
	return slices.DeleteFunc(slices.Clone(old), in(now)), slices.DeleteFunc(slices.Clone(now), in(old))
}

func (s busyStand) users(t *testing.T) int {
	t.Helper()
	return count(t, s.sys, "SELECT count(*) FROM users WHERE id = $1", s.bob)
}

// removal is a way by which bob goes: its call, the event of it and what the caller
// reads when it does not get through after tries. steps is its number of transactions, and
// unfinished what the caller reads when the last one does not get through.
type removal struct {
	run                        func(s busyStand) error
	event, refusal, unfinished string
	tries, steps               int
}

func removals(t *testing.T, s busyStand) map[string]removal {
	t.Helper()
	var token string
	require.NoError(t, pgx.BeginFunc(t.Context(), s.sys, func(tx pgx.Tx) (err error) {
		token, err = issueToken(t.Context(), newStore(tx), tokenAccountDeletion, tokenClaims{UserID: &s.bob, OrgID: &s.a.ID})
		return err
	}))
	return map[string]removal{
		"an owner removes the member": {func(s busyStand) error { return s.svc.RemoveMember(s.owner, s.bob) },
			"member.remove", "the member has not been removed, try again later: unavailable",
			"the access of the member is closed, but the removal is not finished, try again: unavailable", 3, 2},
		"the member deletes the account": {func(s busyStand) error { return s.svc.ConfirmAccountDeletion(s.me, token) },
			"profile.delete", "the account has not been deleted, try again later: unavailable",
			"the account has not been deleted, try again later: unavailable", 1, 1},
	}
}

// eachRemoval runs check for every removal on a stand of its own.
func eachRemoval(t *testing.T, check func(t *testing.T, s busyStand, r removal)) {
	t.Helper()
	for _, name := range []string{"an owner removes the member", "the member deletes the account"} {
		t.Run(name, func(t *testing.T) {
			s := newBusyStand(t)
			check(t, s, removals(t, s)[name])
		})
	}
}

// TestRemovalTriesAgain: the locks are taken during the first try only. The second one
// removes the member, with one event. Without anybody in the way each step is one transaction.
func TestRemovalTriesAgain(t *testing.T) {
	s := newBusyStand(t)
	held := s.hold(t)
	before, start := s.app.Stat().AcquireCount(), time.Now()
	done := make(chan error, 1)
	go func() { done <- s.svc.RemoveMember(s.owner, s.bob) }()
	lockWaits(t, s.sys, true)
	lockWaits(t, s.sys, false)
	require.NoError(t, held.Rollback(t.Context()))
	require.NoError(t, <-done)
	assert.EqualValues(t, 3, s.app.Stat().AcquireCount()-before, "two tries of the first step, one of the second")
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.Zero(t, count(t, s.sys, "SELECT count(*) FROM membership WHERE org_id = $1 AND user_id = $2", s.a.ID, s.bob))
	assert.Equal(t, 1, count(t, s.sys, "SELECT count(*) FROM audit_event WHERE action = 'member.remove'"))
	eachRemoval(t, func(t *testing.T, s busyStand, r removal) {
		before := s.app.Stat().AcquireCount()
		require.NoError(t, r.run(s))
		assert.EqualValues(t, r.steps, s.app.Stat().AcquireCount()-before, "nobody in the way: one transaction for each step")
	})
}

// TestRemovalGivesUp: the locks are taken all the time. After three tries, of a deletion
// after one, the answer says that the person is still there; nothing has changed in a or
// in b, and the same call gets through once the locks are free.
func TestRemovalGivesUp(t *testing.T) {
	eachRemoval(t, func(t *testing.T, s busyStand, r removal) {
		a, b := s.rows(t, s.a.ID), s.rows(t, s.b.ID)
		require.Contains(t, a, "access_grant ")
		held := s.hold(t)
		before, start := s.app.Stat().AcquireCount(), time.Now()
		err := r.run(s)
		require.EqualError(t, err, r.refusal)
		assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(apperr.ToConnect(err)))
		assert.EqualValues(t, r.tries, s.app.Stat().AcquireCount()-before, "tries")
		assert.Less(t, time.Since(start), 10*time.Second)
		assert.Equal(t, a, s.rows(t, s.a.ID))
		assert.Equal(t, b, s.rows(t, s.b.ID))
		assert.Equal(t, 1, s.users(t))
		require.NoError(t, held.Rollback(t.Context()))

		require.NoError(t, r.run(s), "control: the same call later")
		assert.Equal(t, 1, count(t, s.sys, "SELECT count(*) FROM audit_event WHERE action = $1", r.event))
	})
}

// TestRemovalHoldsNothingBetweenTries: a try that waits for the member holds the owners.
// Between two tries another transaction gets them, while the member is still taken.
func TestRemovalHoldsNothingBetweenTries(t *testing.T) {
	s := newBusyStand(t)
	s.hold(t)
	other := dbtest.SystemPool(t, s.app) // the other pool holds the member
	free := func() bool {
		_, err := other.Exec(t.Context(), "SELECT FROM membership WHERE org_id = $1 AND user_id = $2 FOR UPDATE NOWAIT", s.a.ID, s.a.Owner)
		return err == nil
	}
	done := make(chan error, 1)
	go func() { done <- s.svc.RemoveMember(s.owner, s.bob) }()
	require.Eventually(t, func() bool { return !free() }, 10*time.Second, 2*time.Millisecond, "the first try holds the owners")
	require.Eventually(t, func() bool { return free() && s.app.Stat().AcquiredConns() == 0 }, 10*time.Second, 2*time.Millisecond,
		"no locks and no connection")
	require.Empty(t, done, "between two tries, not after the last one")
	assert.Error(t, <-done)
}

// TestRemovalEndsWithTheCall: the call ends while it waits. It is not tried again.
func TestRemovalEndsWithTheCall(t *testing.T) {
	s := newBusyStand(t)
	s.hold(t)
	a := s.rows(t, s.a.ID)
	ctx, cancel := context.WithCancel(s.owner)
	before := s.app.Stat().AcquireCount()
	done := make(chan error, 1)
	go func() { done <- s.svc.RemoveMember(ctx, s.bob) }()
	lockWaits(t, s.sys, true)
	cancel()
	assert.Equal(t, connect.CodeCanceled, connect.CodeOf(apperr.ToConnect(<-done)))
	assert.EqualValues(t, 1, s.app.Stat().AcquireCount()-before, "tries")
	assert.Equal(t, a, s.rows(t, s.a.ID))
}

// TestRemovalBusyAtCommit: a deferred trigger gives up its wait, so the COMMIT fails with
// 55P03 and not a statement. Once: the second try removes the member. In every try: nothing
// is deleted. The answer says that, and of a member whom an owner removes that the access is
// closed, as it is.
func TestRemovalBusyAtCommit(t *testing.T) {
	failing := func(t *testing.T, s busyStand, commits int) {
		owner := dbtest.OwnerPool(t, s.sys)
		for _, sql := range []string{"CREATE SEQUENCE commits", `CREATE FUNCTION busy_commit() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER AS $$ BEGIN
				IF nextval('public.commits') <= TG_ARGV[0]::int THEN RAISE EXCEPTION 'canceling statement due to lock timeout' USING ERRCODE = '55P03'; END IF;
				RETURN NULL; END $$`,
			"CREATE CONSTRAINT TRIGGER busy_commit AFTER DELETE ON membership DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION busy_commit(" + strconv.Itoa(commits) + ")"} {
			_, err := owner.Exec(t.Context(), sql)
			require.NoError(t, err)
		}
	}
	s := newBusyStand(t)
	failing(t, s, 1)
	require.NoError(t, s.svc.RemoveMember(s.owner, s.bob))
	assert.Equal(t, 1, count(t, s.sys, "SELECT count(*) FROM audit_event WHERE action = 'member.remove'"))
	eachRemoval(t, func(t *testing.T, s busyStand, r removal) {
		failing(t, s, r.tries)
		a, b := s.rows(t, s.a.ID), s.rows(t, s.b.ID)
		require.EqualError(t, r.run(s), r.unfinished)
		gone, added := changed(a, s.rows(t, s.a.ID))
		if r.steps == 1 {
			assert.Empty(t, append(gone, added...))
		} else {
			assert.Len(t, gone, 1, "the membership is written, nothing is deleted")
			require.Len(t, added, 2)
			assert.Regexp(t, `^audit_event .*"member.deprovision"`, added[0])
			assert.Regexp(t, `^membership .*"disabled_reason": "removed"`, added[1])
		}
		assert.Equal(t, b, s.rows(t, s.b.ID))
		require.NoError(t, r.run(s), "control: the same call later")
	})
}
