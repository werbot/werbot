package identity

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// oneConnection gives the service and the source of plans one pool with a
// single connection: a source asked inside a transaction gets none, and the
// plan stays unknown.
func (s *limitStand) oneConnection() {
	s.t.Helper()
	cfg := s.svc.pool.Config()
	cfg.MaxConns = 1
	small, err := pgxpool.NewWithConfig(s.t.Context(), cfg)
	require.NoError(s.t, err)
	s.t.Cleanup(small.Close)
	s.svc.pool, s.onPlan = small, small.Ping
}

// TestLimitPlanBeforeTransaction: every way of the core reads a plan nobody
// asked for yet before its transaction opens.
func TestLimitPlanBeforeTransaction(t *testing.T) {
	for desc, prepare := range map[string]func(s *limitStand) func() error{
		"invitation": func(s *limitStand) func() error {
			return func() error { return s.svc.InviteMember(s.alice, "bob@example.com", principal.RoleMember) }
		},
		"acceptance": func(s *limitStand) func() error {
			raw := invite(s.alice, s.t, s.svc, s.mails, "bob@example.com", principal.RoleMember)
			return func() error { return s.accept(raw, "bob") }
		},
		"first login": func(s *limitStand) func() error {
			verifyDomain(s.t, s.pool, s.a, "example.com")
			ref := signupRef(s.pool, s.a, seedProvider(s.t, s.pool, s.a, "corp", true))
			return func() error {
				_, err := extLogin(s.t, s.svc, ref, externalIn("sub-bob", "bob@example.com"))
				return err
			}
		},
		"reactivation": func(s *limitStand) func() error {
			bob := disabledUser(s.t, s.pool, s.a, "bob", principal.RoleMember)
			p, err := principal.Require(s.alice)
			require.NoError(s.t, err)
			return func() error { return s.svc.ReactivateMember(s.t.Context(), p, bob) }
		},
	} {
		t.Run(desc, func(t *testing.T) {
			s := newLimitStand(t)
			op := prepare(s)
			s.forgetPlans()
			s.room(0)
			s.oneConnection()
			assertLimit(t, op(), desc)
		})
	}
}

// TestProvisionLimitPlanCached: a module that asked for the grant of the
// organization before its transaction gets the check from that plan: the
// source is not asked while the transaction holds the connection. A plan that
// changes in between is asked for, for at most 2 s, and the last known one
// applies.
func TestProvisionLimitPlanCached(t *testing.T) {
	s := newLimitStand(t)
	verifyDomain(t, s.pool, s.a, "example.com")
	s.room(0)
	s.oneConnection()
	_, known := s.plans.Get(t.Context(), s.a) // as Host.Grant does
	require.True(t, known, "positive control: the source answers while the connection is free")
	bob := disabledUser(t, s.pool, s.a, "bob", principal.RoleMember)
	for desc, way := range map[string]func(tx pgx.Tx) error{
		"provision": func(tx pgx.Tx) error {
			_, _, err := s.svc.Provision(t.Context(), tx, s.a, ProvisionInput{Email: "carol@example.com"})
			return err
		},
		"reactivate": func(tx pgx.Tx) error { return s.svc.Reactivate(t.Context(), tx, s.a, bob, "scim:x") },
	} {
		asked := s.timesAsked()
		assertLimit(t, dbx.System(t.Context(), s.svc.pool, dbx.ReasonLogin, way), desc+": the cached plan")
		assert.Equal(t, asked, s.timesAsked(), desc)
		assertLimit(t, dbx.System(t.Context(), s.svc.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
			s.plans.Invalidate(s.a)
			return way(tx)
		}), desc+": the last known plan")
		s.plans.Invalidate(s.a)
		_, _ = s.plans.Get(t.Context(), s.a)
	}
}
