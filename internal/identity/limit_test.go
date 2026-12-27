package identity

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// limitLock takes the lock of active_humans of an organization, for
// dbtest.InOrder.
const limitLock = "SELECT pg_advisory_xact_lock(hashtextextended('werbot_limit:' || $1::uuid || ':active_humans', 0))"

// limitStand is a Service under plans: a allows as many people as the test
// says, b any number. Alice owns a, olga b.
type limitStand struct {
	t           *testing.T
	svc         *Service
	pool        *pgxpool.Pool
	mails       *dbtest.Mails
	plans       *limits.Plans
	a, b        uuid.UUID
	alice, olga context.Context

	mu     sync.Mutex
	allow  map[uuid.UUID]int64
	states map[uuid.UUID]sdk.PlanState
	asked  int
	onPlan func(ctx context.Context) error // runs while the source is asked
}

var _ sdk.OrgPlans = (*limitStand)(nil)

// Plan implements sdk.OrgPlans; the limit of uuid.Nil is that of every
// organization without one of its own.
func (s *limitStand) Plan(ctx context.Context, orgID uuid.UUID) (sdk.Plan, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked++
	if s.onPlan != nil {
		if err := s.onPlan(ctx); err != nil {
			return sdk.Plan{}, err
		}
	}
	for _, id := range []uuid.UUID{orgID, uuid.Nil} {
		if n, ok := s.allow[id]; ok {
			return sdk.Plan{Limits: map[sdk.Limit]int64{sdk.LimitActiveHumans: n}, State: s.states[orgID]}, nil
		}
	}
	return sdk.Plan{State: s.states[orgID]}, nil
}

// newPlannedService is newTestService under plans, without an organization.
func newPlannedService(t *testing.T) *limitStand {
	t.Helper()
	svc, pool, mails := newTestService(t)
	s := &limitStand{t: t, svc: svc, pool: pool, mails: mails, allow: map[uuid.UUID]int64{}, states: map[uuid.UUID]sdk.PlanState{}}
	s.forgetPlans()
	return s
}

// forgetPlans starts with an empty cache, as a new server does.
func (s *limitStand) forgetPlans() {
	s.t.Helper()
	s.plans = limits.NewPlans(slog.New(slog.DiscardHandler))
	require.NoError(s.t, s.plans.SetSource(s))
	s.svc.cfg.PlanLimits = limits.New(s.plans)
	s.svc.cfg.PlanLimits.SetCloud(func() bool { return true })
}

func newLimitStand(t *testing.T) *limitStand {
	t.Helper()
	s := newPlannedService(t)
	s.a, s.b = seedOrg(t, s.pool, "acme"), seedOrg(t, s.pool, "other")
	seedUser(t, s.pool, s.a, "alice", principal.RoleOwner)
	seedUser(t, s.pool, s.b, "olga", principal.RoleOwner)
	s.alice, _ = loginCtx(t, s.svc, "alice")
	s.olga, _ = loginCtx(t, s.svc, "olga")
	return s
}

// timesAsked is how often the source was asked.
func (s *limitStand) timesAsked() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.asked
}

// people is how many people take a place in orgID.
func (s *limitStand) people(orgID uuid.UUID) int {
	s.t.Helper()
	return count(s.t, s.pool, `SELECT count(*) FROM (SELECT user_id FROM membership WHERE org_id = $1 AND disabled_at IS NULL
		UNION SELECT subject_id FROM usage_daily WHERE org_id = $1 AND kind = 'human') p`, orgID)
}

// room leaves n places in a.
func (s *limitStand) room(n int) {
	s.t.Helper()
	s.setLimit(s.a, int64(s.people(s.a)+n))
}

func (s *limitStand) setLimit(orgID uuid.UUID, n int64) {
	s.mu.Lock()
	s.allow[orgID] = n
	s.mu.Unlock()
	s.plans.Invalidate(orgID)
}

// planState gives the plan of orgID a state.
func (s *limitStand) planState(orgID uuid.UUID, state sdk.PlanState) {
	s.mu.Lock()
	s.states[orgID] = state
	s.mu.Unlock()
	s.plans.Invalidate(orgID)
}

// active marks userID active in orgID today.
func (s *limitStand) active(orgID, userID uuid.UUID) {
	s.t.Helper()
	_, err := s.pool.Exec(s.t.Context(), "INSERT INTO usage_daily (org_id, day, kind, subject_id) VALUES ($1, (now() AT TIME ZONE 'UTC')::date, 'human', $2) ON CONFLICT DO NOTHING",
		orgID, userID)
	require.NoError(s.t, err)
}

// state is every row a way into an organization writes.
func (s *limitStand) state() []string {
	s.t.Helper()
	out := accountState(s.t, s.pool)
	for _, table := range []string{"usage_daily", "one_time_token", "user_session"} {
		var rows []string
		require.NoError(s.t, s.pool.QueryRow(s.t.Context(), "SELECT array_agg(x::text ORDER BY x::text) FROM "+table+" x").Scan(&rows))
		out = append(out, rows...)
	}
	return out
}

// refused expects op to hit the limit of a and to write and mail nothing.
func (s *limitStand) refused(msg string, op func() error) {
	s.t.Helper()
	before, mails := s.state(), len(s.mails.Sent())
	assertLimit(s.t, op(), msg)
	assert.Equal(s.t, before, s.state(), msg)
	assert.Len(s.t, s.mails.Sent(), mails, msg)
}

func assertLimit(t *testing.T, err error, msg string) {
	t.Helper()
	require.ErrorIs(t, err, sdk.ErrLimitReached, msg)
	require.EqualError(t, err, "plan limit reached: active_humans", msg)
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(apperr.ToConnect(err)), msg)
}

// accept is AcceptInvite of raw by a visitor who names login for a new user.
func (s *limitStand) accept(raw, login string) error {
	_, err := s.svc.AcceptInvite(s.t.Context(), AcceptInput{Token: raw, Login: login, Name: login, Password: testPassword}, "test")
	return err
}

func (s *limitStand) isMember(orgID uuid.UUID, login string) bool {
	s.t.Helper()
	return count(s.t, s.pool, `SELECT count(*) FROM membership m JOIN users u ON u.id = m.user_id
		WHERE m.org_id = $1 AND u.login = $2 AND m.disabled_at IS NULL`, orgID, login) == 1
}

// TestInviteLimit: with a place left A invites, with none it does not; B,
// with as many people, does.
func TestInviteLimit(t *testing.T) {
	s := newLimitStand(t)
	s.room(1)
	require.NoError(t, s.svc.InviteMember(s.alice, "bob@example.com", principal.RoleMember), "positive control: a place is left")
	seedUser(t, s.pool, s.a, "carol", principal.RoleMember)
	seedUser(t, s.pool, s.b, "dora", principal.RoleMember)

	s.refused("no place", func() error { return s.svc.InviteMember(s.alice, "erin@example.com", principal.RoleMember) })
	require.NoError(t, s.svc.InviteMember(s.olga, "erin@example.com", principal.RoleMember), "B has no limit")
}

// TestAcceptInviteLimit: the place went to somebody else after the
// invitation: whoever accepts is refused in each of the three ways and can use
// the same link once there is a place.
func TestAcceptInviteLimit(t *testing.T) {
	s := newLimitStand(t)
	for _, login := range []string{"bob", "carol"} {
		seedUser(t, s.pool, s.b, login, principal.RoleMember)
	}
	carol, _ := loginCtx(t, s.svc, "carol")
	for desc, tt := range map[string]struct {
		login string
		ctx   context.Context
	}{"new user": {"ann", t.Context()}, "existing user": {"bob", t.Context()}, "signed-in user": {"carol", carol}} {
		t.Run(desc, func(t *testing.T) {
			s.room(1)
			raw := invite(s.alice, t, s.svc, s.mails, tt.login+"@example.com", principal.RoleMember)
			accept := func() error {
				_, err := s.svc.AcceptInvite(tt.ctx, AcceptInput{Token: raw, Login: tt.login, Name: tt.login, Password: testPassword}, "test")
				return err
			}
			s.room(0)
			s.refused("no place", accept)
			s.room(1)
			require.NoError(t, accept(), "the link still works")
			assert.True(t, s.isMember(s.a, tt.login))
			require.ErrorIs(t, accept(), errInvalidToken, "and is spent now")
		})
	}
}

// TestAcceptInviteLimitExceptions: at the limit somebody who was active in the
// organization comes back, a member hears of the membership, and B takes
// whoever it invited.
func TestAcceptInviteLimitExceptions(t *testing.T) {
	s := newLimitStand(t)
	bob := seedUser(t, s.pool, s.b, "bob", principal.RoleMember)
	seedUser(t, s.pool, s.b, "carol", principal.RoleMember)
	back := invite(s.alice, t, s.svc, s.mails, "bob@example.com", principal.RoleMember)
	other := invite(s.alice, t, s.svc, s.mails, "carol@example.com", principal.RoleMember)
	member := invite(s.alice, t, s.svc, s.mails, "dave@example.com", principal.RoleMember)
	inB := invite(s.olga, t, s.svc, s.mails, "erin@example.com", principal.RoleMember)
	seedUser(t, s.pool, s.a, "dave", principal.RoleMember)
	s.active(s.a, bob)
	s.active(s.b, userIDByLogin(t, s.pool, "carol"))
	s.room(0)

	s.refused("active only in B", func() error { return s.accept(other, "carol") })
	require.NoError(t, s.accept(back, "bob"), "active in A within the window")
	require.ErrorIs(t, s.accept(member, "dave"), apperr.ErrAlreadyExists, "a member")
	require.NoError(t, s.accept(inB, "erin"), "B has no limit")
}

// TestAcceptInviteOrgChanged: the limits read before the transaction are
// those of the organization joined in it, else nobody joins.
func TestAcceptInviteOrgChanged(t *testing.T) {
	s := newLimitStand(t)
	raw := invite(s.olga, t, s.svc, s.mails, "bob@example.com", principal.RoleMember)
	s.plans.Invalidate(s.b)
	s.onPlan = func(ctx context.Context) error {
		_, err := s.pool.Exec(ctx, "UPDATE one_time_token SET org_id = $1 WHERE kind = 'invite'", s.a)
		return err
	}
	require.ErrorIs(t, s.accept(raw, "bob"), errInvalidToken)
	assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM users WHERE login = 'bob'"))
	s.onPlan = nil
	s.setLimit(s.a, 9)
	require.NoError(t, s.accept(raw, "bob"), "positive control: the link itself is fine")
}

// TestInviteLimitConcurrent: two people accept at once with one place left:
// one joins, the other is refused and is not created.
func TestInviteLimitConcurrent(t *testing.T) {
	s := newLimitStand(t)
	bob := invite(s.alice, t, s.svc, s.mails, "bob@example.com", principal.RoleMember)
	carol := invite(s.alice, t, s.svc, s.mails, "carol@example.com", principal.RoleMember)
	s.room(1)
	first, second := dbtest.InOrder(t, s.pool, func() error { return s.accept(bob, "bob") },
		func() error { return s.accept(carol, "carol") }, limitLock, s.a)
	errs := slices.DeleteFunc([]error{first, second}, func(err error) bool { return err == nil })
	require.Len(t, errs, 1)
	assertLimit(t, errs[0], "the second")
	assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM users WHERE login IN ('bob', 'carol')"))
	assert.Equal(t, 2, count(t, s.pool, "SELECT count(*) FROM membership WHERE org_id = $1", s.a))
}
