package identity

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// samlFake is a listerFake of the feature saml.
type samlFake struct{ *listerFake }

func (samlFake) Feature() sdk.Feature { return sdk.FeatureSAML }

// lostStand is an ownerStand whose owners sign in through a saml provider only, as those of B.
type lostStand struct {
	*ownerStand
	saml *listerFake
}

func newLostStand(t *testing.T) *lostStand {
	t.Helper()
	saml := &listerFake{formConnectorFake: formConnectorFake{kind: "corp"}, of: map[uuid.UUID][]sdk.IdPInfo{}}
	s := &lostStand{ownerStand: newOwnerStand(t, samlFake{saml}), saml: saml}
	s.exec(t, "UPDATE users SET password_hash = ''")
	s.exec(t, "DELETE FROM idp_oidc")
	saml.of[s.org], saml.of[s.b] = []sdk.IdPInfo{{ID: uuid.New()}}, []sdk.IdPInfo{{ID: uuid.New()}}
	return s
}

// change is what a module does whose organization org loses features: then runs after the question.
func (s *lostStand) change(org uuid.UUID, then func(tx pgx.Tx) error, lost ...sdk.Feature) error {
	return s.svc.ChangingMembers(context.Background(), org, func(ctx context.Context) error {
		return dbx.System(ctx, s.svc.pool, dbx.ReasonModule, func(tx pgx.Tx) error {
			if err := orgstate.LockInstallation(ctx, tx); err != nil { // Auth.StillInstanceAdmin
				return err
			}
			if err := s.svc.KeepsOwnerSignIn(ctx, tx, org, lost); err != nil {
				return err
			}
			return then(tx)
		})
	})
}

// TestKeepsOwnerSignIn: features go unless the last way in of the owners goes with them.
func TestKeepsOwnerSignIn(t *testing.T) {
	provider := []sdk.IdPInfo{{ID: uuid.New()}}
	for name, tc := range map[string]struct {
		set  func(t *testing.T, s *lostStand)
		lost []sdk.Feature
		want error
	}{
		"the feature of the only provider": {nil, []sdk.Feature{sdk.FeatureSAML}, ErrNoOwnerSignIn},
		"another feature":                  {nil, []sdk.Feature{sdk.FeatureSCIM}, nil},
		"no feature":                       {nil, nil, nil},
		"an owner with a password": {func(t *testing.T, s *lostStand) {
			s.exec(t, "UPDATE users SET password_hash = $2 WHERE id = $1", s.bob, testPasswordHash())
		}, []sdk.Feature{sdk.FeatureSAML}, nil},
		"a disabled owner with a password": {func(t *testing.T, s *lostStand) {
			s.exec(t, "UPDATE users SET password_hash = $2 WHERE id = $1", s.bob, testPasswordHash())
			s.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", s.bob)
		}, []sdk.Feature{sdk.FeatureSAML}, ErrNoOwnerSignIn},
		"nobody can sign in already": {func(_ *testing.T, s *lostStand) { delete(s.saml.of, s.org) },
			[]sdk.Feature{sdk.FeatureSAML}, nil},
		"a provider of a feature that stays": {func(_ *testing.T, s *lostStand) { s.conn.of[s.org] = provider },
			[]sdk.Feature{sdk.FeatureSCIM, sdk.FeatureSAML}, nil},
		"the features of both providers": {func(_ *testing.T, s *lostStand) { s.conn.of[s.org] = provider },
			[]sdk.Feature{sdk.FeatureSAML, sdk.FeatureLDAP}, ErrNoOwnerSignIn},
		"a provider of the core": {func(t *testing.T, s *lostStand) { seedProvider(t, s.pool, s.org, "corp", true) },
			[]sdk.Feature{sdk.FeatureSAML, sdk.FeatureLDAP}, nil},
		"the verified home keeps the feature": {func(t *testing.T, s *lostStand) { s.home(t) },
			[]sdk.Feature{sdk.FeatureSAML}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			s := newLostStand(t)
			if tc.set != nil {
				tc.set(t, s)
			}
			before := s.state(t)
			require.ErrorIs(t, s.change(s.org, nothing, tc.lost...), tc.want)
			assert.Equal(t, before, s.state(t), "the question changes nothing")
			require.ErrorIs(t, s.change(s.b, nothing, sdk.FeatureSAML), ErrNoOwnerSignIn, "B is asked for itself")
		})
	}
}

// TestKeepsOwnerSignInUnknown: a connector that cannot answer refuses, unless an owner has a
// password; the refusals keep the transaction usable.
func TestKeepsOwnerSignInUnknown(t *testing.T) {
	s := newLostStand(t)
	down := errors.New("no answer")
	s.saml.err = down
	require.ErrorIs(t, s.change(s.org, nothing, sdk.FeatureSAML), down)
	s.exec(t, "UPDATE users SET password_hash = $2 WHERE id = $1", s.bob, testPasswordHash())
	require.NoError(t, s.change(s.org, nothing, sdk.FeatureSAML), "control")

	s.saml.err = nil
	s.exec(t, "UPDATE users SET password_hash = '' WHERE id = $1", s.bob)
	require.NoError(t, dbx.System(t.Context(), s.svc.pool, dbx.ReasonModule, func(tx pgx.Tx) error {
		require.ErrorIs(t, s.svc.KeepsOwnerSignIn(t.Context(), tx, s.org, []sdk.Feature{sdk.FeatureSAML}), ErrNoOwnerSignIn)
		return s.svc.KeepsOwnerSignIn(t.Context(), tx, s.org, nil)
	}))
}

// TestKeepsOwnerSignInPlans: the source of plans is not asked under the locks. A provider of
// a verified home whose plan the server does not know counts, as it does at a sign-in, so
// LearnOwnerPlans asks for it before, and for one that has changed since.
func TestKeepsOwnerSignInPlans(t *testing.T) {
	s := &lockedOutStand{ownerStand: newOwnerStand(t)}
	s.exec(t, "UPDATE users SET password_hash = '' WHERE id = $1", s.bob)
	s.exec(t, "UPDATE idp_oidc SET enabled = false")
	s.home(t)
	s.conn.of[s.org], s.conn.of[s.b] = []sdk.IdPInfo{{ID: uuid.New()}}, []sdk.IdPInfo{{ID: uuid.New()}}
	w := s.watch(t, map[uuid.UUID]sdk.Plan{s.org: {Features: []sdk.Feature{sdk.FeatureLDAP}}})
	keeps := func() error {
		return dbx.System(t.Context(), s.svc.pool, dbx.ReasonModule, func(tx pgx.Tx) error {
			return s.svc.KeepsOwnerSignIn(t.Context(), tx, s.org, []sdk.Feature{sdk.FeatureLDAP})
		})
	}
	require.NoError(t, keeps(), "no plan is known")
	assert.Empty(t, w.asked)
	require.NoError(t, s.svc.LearnOwnerPlans(t.Context(), s.org))
	assert.Equal(t, map[uuid.UUID]bool{s.org: true, s.b: true}, w.asked)
	require.ErrorIs(t, keeps(), ErrNoOwnerSignIn, "the plan of B lacks the feature")
	w.has[s.b] = w.has[s.org]
	require.ErrorIs(t, keeps(), ErrNoOwnerSignIn, "the last known plan of B")
	require.NoError(t, s.svc.LearnOwnerPlans(t.Context(), s.org))
	require.NoError(t, keeps(), "the plan of B has the feature now")
}

// TestKeepsOwnerSignInWaitsForOwners: the question waits for a change of the owners that has
// not ended, and sees it.
func TestKeepsOwnerSignInWaitsForOwners(t *testing.T) {
	s := newLostStand(t)
	s.exec(t, "UPDATE users SET password_hash = $2 WHERE id = $1", s.bob, testPasswordHash())
	err := lockedDuring(t, s.pool, func() error { return s.change(s.org, nothing, sdk.FeatureSAML) }, "",
		func(tx pgx.Tx) error {
			if _, err := lockOwners(t.Context(), newStore(tx), s.org, s.bob); err != nil {
				return err
			}
			_, err := tx.Exec(t.Context(), "UPDATE membership SET role = 'admin' WHERE org_id = $1 AND user_id = $2", s.org, s.bob)
			return err
		}, nothing)
	require.ErrorIs(t, err, ErrNoOwnerSignIn)
}

// TestKeepsOwnerSignInHoldsOwners: until the change of the module ends, the last owner with a
// password neither goes nor loses the role; then the way in that the change took is gone.
func TestKeepsOwnerSignInHoldsOwners(t *testing.T) {
	for name, take := range map[string]func(s *lostStand) error{
		"role":    func(s *lostStand) error { return s.svc.UpdateMemberRole(s.as(s.alice), s.bob, principal.RoleAdmin) },
		"removal": func(s *lostStand) error { return s.svc.RemoveMember(s.as(s.alice), s.bob) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newLostStand(t)
			s.exec(t, "UPDATE users SET password_hash = $2 WHERE id = $1", s.bob, testPasswordHash())
			err := lockedDuring(t, s.pool, func() error { return take(s) }, "",
				func(tx pgx.Tx) error {
					return s.svc.KeepsOwnerSignIn(t.Context(), tx, s.org, []sdk.Feature{sdk.FeatureSAML})
				},
				func(pgx.Tx) error { delete(s.saml.of, s.org); return nil })
			require.ErrorIs(t, err, ErrNoOwnerSignIn)
		})
	}
}

// TestKeepsOwnerSignInQueue: the question stands alone in the queues of the owners and of the
// changes of the organization, so no session start of theirs passes a change that waits.
func TestKeepsOwnerSignInQueue(t *testing.T) {
	s := newLostStand(t)
	free := func(org, user uuid.UUID) (ok bool) {
		require.NoError(t, s.pool.QueryRow(t.Context(), "SELECT pg_try_advisory_xact_lock_shared(support_end_queue($1, $2))", org, user).Scan(&ok))
		return ok
	}
	require.NoError(t, s.change(s.org, func(pgx.Tx) error {
		for name, user := range map[string]uuid.UUID{"alice": s.alice, "bob": s.bob, "the changes": uuid.Nil} {
			assert.False(t, free(s.org, user), name)
		}
		assert.True(t, free(s.org, s.joe), "no owner")
		assert.True(t, free(s.b, uuid.Nil), "B")
		return nil
	}))
	assert.True(t, free(s.org, s.alice), "control: the change has ended")
}
