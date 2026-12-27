package identity

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// watchedPlans is a source of plans that notes for which organizations it is asked, and
// whether a queue is held meanwhile. Every plan is out of date as soon as it is told, so
// whoever asks again reaches the source.
type watchedPlans struct {
	pool  *pgxpool.Pool
	plans *limits.Plans
	has   map[uuid.UUID]sdk.Plan

	mu    sync.Mutex
	asked map[uuid.UUID]bool
	held  int
}

func (w *watchedPlans) Plan(ctx context.Context, orgID uuid.UUID) (sdk.Plan, error) {
	var held int
	err := w.pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND granted
		AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&held)
	w.plans.Invalidate(orgID)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.asked[orgID], w.held = true, w.held+held
	return w.has[orgID], err
}

// watch puts the organization and B under plans that nobody has asked for yet.
func (s *lockedOutStand) watch(t *testing.T, has map[uuid.UUID]sdk.Plan) *watchedPlans {
	t.Helper()
	w := &watchedPlans{pool: s.pool, plans: limits.NewPlans(slog.New(slog.DiscardHandler)), has: has, asked: map[uuid.UUID]bool{}}
	require.NoError(t, w.plans.SetSource(w))
	s.conn.plans, s.svc.cfg.PlanLimits = w.plans, limits.New(w.plans)
	return w
}

// TestPlansBeforeTheQueue: whoever asks whether an owner can sign in knows the plans of the
// organization and of the verified home of an owner before it takes the queue, and does not
// ask for one while it holds it. Each of the two has a provider of a module, which counts
// only under a plan that has it.
func TestPlansBeforeTheQueue(t *testing.T) {
	password := func(t *testing.T, s *lockedOutStand) {
		s.exec(t, "UPDATE users SET password_hash = $2 WHERE id = $1", s.bob, testPasswordHash())
	}
	mail := func(s *lockedOutStand, template, prefix string) string {
		sent := s.mails.Of(template)
		return strings.TrimPrefix(sent[len(sent)-1].Data["url"], prefix)
	}
	var token string
	for name, tc := range map[string]struct {
		set func(t *testing.T, s *lockedOutStand)
		run func(s *lockedOutStand) error
		// what it answers when no provider counts, and when one does
		none, counts error
	}{
		"provider": {func(t *testing.T, s *lockedOutStand) {
			s.exec(t, "UPDATE idp_oidc SET enabled = true WHERE id = $1", s.idp)
		},
			func(s *lockedOutStand) error { return s.off() }, ErrNoOwnerSignIn, nil},
		"role": {password, func(s *lockedOutStand) error {
			return s.svc.UpdateMemberRole(s.as(s.alice), s.bob, principal.RoleAdmin)
		}, ErrNoOwnerSignIn, nil},
		"removal":              {password, func(s *lockedOutStand) error { return s.svc.RemoveMember(s.as(s.alice), s.bob) }, ErrNoOwnerSignIn, nil},
		"account, the request": {password, func(s *lockedOutStand) error { return s.svc.RequestAccountDeletion(s.as(s.bob)) }, ErrNoOwnerSignIn, nil},
		"account, the confirmation": {func(t *testing.T, s *lockedOutStand) {
			password(t, s)
			require.NoError(t, s.svc.RequestAccountDeletion(s.as(s.bob)))
			token = mail(s, "account_deletion", s.svc.cfg.WebURL+"/profile/delete/")
		}, func(s *lockedOutStand) error { return s.svc.ConfirmAccountDeletion(s.as(s.bob), token) }, ErrNoOwnerSignIn, nil},
		"account, by an instance admin": {password, func(s *lockedOutStand) error {
			if err := s.svc.LearnAccountPlans(context.Background(), "Bob@example.com"); err != nil {
				return err
			}
			_, err := deleteUser(context.Background(), s.svc, "bob@example.com")
			return err
		}, ErrNoOwnerSignIn, nil},
		"command": {func(*testing.T, *lockedOutStand) {}, func(s *lockedOutStand) error { _, err := s.invite("nina@example.com"); return err }, nil, errOwnerSignsIn},
		"acceptance, the plan is full": {func(t *testing.T, s *lockedOutStand) {
			s.conn.of = map[uuid.UUID][]sdk.IdPInfo{}
			_, err := s.invite("nina@example.com")
			require.NoError(t, err)
			token = mail(s, "invite", inviteURLPrefix)
		}, func(s *lockedOutStand) error {
			_, err := s.svc.AcceptInvite(context.Background(), AcceptInput{Token: token, Login: "nina", Name: "Nina", Password: testPassword}, "test")
			return err
		}, nil, sdk.ErrLimitReached},
	} {
		for grant, granted := range map[string]func(s *lockedOutStand) uuid.UUID{
			"no plan has it": func(*lockedOutStand) uuid.UUID { return uuid.Nil },
			"its own plan":   func(s *lockedOutStand) uuid.UUID { return s.org },
			"that of home":   func(s *lockedOutStand) uuid.UUID { return s.b },
		} {
			t.Run(name+", "+grant, func(t *testing.T) {
				s := newLockedOutStand(t)
				s.home(t)
				s.exec(t, "UPDATE idp_oidc SET enabled = false WHERE id = $1", s.idpB)
				s.conn.of[s.org], s.conn.of[s.b] = []sdk.IdPInfo{{ID: uuid.New()}}, []sdk.IdPInfo{{ID: uuid.New()}}
				of := s.conn.of
				tc.set(t, s)
				s.conn.of = of
				has := map[uuid.UUID]sdk.Plan{s.org: {Limits: map[sdk.Limit]int64{sdk.LimitActiveHumans: 1}}}
				org := granted(s)
				plan := has[org]
				plan.Features = []sdk.Feature{s.conn.Feature()}
				has[org] = plan
				w := s.watch(t, has)

				err := tc.run(s)
				if want := map[bool]error{true: tc.none, false: tc.counts}[org == uuid.Nil]; want != nil {
					require.ErrorIs(t, err, want)
				} else {
					require.NoError(t, err)
				}
				assert.Zero(t, w.held, "queues held while the source is asked")
				assert.Equal(t, map[uuid.UUID]bool{s.org: true, s.b: true}, w.asked)
			})
		}
	}
}

// TestPlansOfOwnersOnly: a change of a member who is no owner asks for no plan.
func TestPlansOfOwnersOnly(t *testing.T) {
	s := newLockedOutStand(t)
	s.home(t)
	w := s.watch(t, nil)
	require.NoError(t, s.svc.UpdateMemberRole(s.as(s.alice), s.joe, principal.RoleAdmin))
	require.NoError(t, s.svc.RemoveMember(s.as(s.alice), s.joe))
	assert.Empty(t, w.asked)
	require.NoError(t, s.svc.WithdrawProvider(s.as(s.alice), s.org, s.idp, func(pgx.Tx) error { return nil }), "control")
	assert.Equal(t, map[uuid.UUID]bool{s.org: true, s.b: true}, w.asked)
}
