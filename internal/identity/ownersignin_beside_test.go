package identity

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// moduleRow writes a row of a module that refers to org, as a change of the plan does.
func moduleRow(org uuid.UUID) func(pgx.Tx) error {
	return lock(`INSERT INTO org_limit (org_id, "limit", value, set_by) VALUES ($1, 'active_humans', 100, 'test')
		ON CONFLICT (org_id, "limit") DO UPDATE SET updated_at = now()`, org)
}

// signInOf returns a sign-in of the owner login through a provider of the organization with a
// mapping: it has the account before it stands in the queue of the organization.
func (s *lostStand) signInOf(t *testing.T) func(login string) error {
	t.Helper()
	ref := linkRef(s.pool, s.org, seedProvider(t, s.pool, s.org, "mapped", true), ClaimMapping{Claim: "groups", Regex: "admins", Role: principal.RoleAdmin})
	return func(login string) error {
		res, err := s.svc.ExternalLogin(context.Background(), ref, externalIn("sub-"+login, login+"@example.com"), "test")
		return opened(res.Token, err)
	}
}

// TestKeepsOwnerSignInAndSignIn: a sign-in of an owner and the change of a module wait for
// each other in one direction only, whichever comes first.
func TestKeepsOwnerSignInAndSignIn(t *testing.T) {
	s := newLostStand(t)
	signIn := s.signInOf(t)
	require.NoError(t, lockedDuring(t, s.pool, func() error { return signIn("alice") }, "the sign-in has the account and waits",
		func(tx pgx.Tx) error {
			if err := orgstate.LockInstallation(t.Context(), tx); err != nil {
				return err
			}
			return s.svc.KeepsOwnerSignIn(t.Context(), tx, s.org, []sdk.Feature{sdk.FeatureSAML})
		}, moduleRow(s.org)))
	require.NoError(t, lockedDuring(t, s.pool, func() error { return s.change(s.org, moduleRow(s.org), sdk.FeatureSAML) }, "the change has no account",
		func(tx pgx.Tx) error { return newStore(tx).LockUser(t.Context(), s.alice) },
		func(tx pgx.Tx) error {
			return queueForMapping(t.Context(), newStore(tx), IdPRef{OrgID: s.org, Mapping: []ClaimMapping{{}}}, s.alice)
		}))
	assert.Equal(t, 1, sessionsOf(t, s.pool, s.alice), "control: the sign-in came through")
	assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM org_limit WHERE org_id = $1", s.org), "control: the change too")
}

// TestKeepsOwnerSignInBeside: sign-ins, role changes and removals of owners and deletions of
// their accounts go on beside the changes of a module in both organizations; none ends as a
// deadlock.
func TestKeepsOwnerSignInBeside(t *testing.T) {
	s := newLostStand(t)
	s.exec(t, "UPDATE users SET password_hash = $1", testPasswordHash())
	carl := seedUser(t, s.pool, s.org, "carl", principal.RoleOwner)
	owner := func(org, user uuid.UUID) {
		s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'owner')", org, user)
	}
	owner(s.b, carl)
	signIn := s.signInOf(t)
	var wg sync.WaitGroup
	loop := func(name string, run func(i int) error) {
		wg.Go(func() {
			for i := range 20 {
				assert.NoError(t, run(i), "%s, round %d", name, i)
			}
		})
	}
	loop("plan of A", func(int) error { return s.change(s.org, moduleRow(s.org), sdk.FeatureSAML) })
	loop("plan of B", func(int) error { return s.change(s.b, moduleRow(s.b), sdk.FeatureSAML) })
	for _, login := range []string{"alice", "bob"} {
		loop("sign-in of "+login, func(int) error { return signIn(login) })
	}
	loop("role", func(i int) error {
		return s.svc.UpdateMemberRole(s.as(s.alice), s.bob, []string{principal.RoleAdmin, principal.RoleOwner}[i%2])
	})
	loop("removal", func(int) error {
		owner(s.b, s.joe)
		return s.svc.RemoveMember(principal.With(context.Background(), principal.Principal{UserID: carl, OrgID: s.b, Role: principal.RoleOwner}), s.joe)
	})
	loop("account", func(i int) error {
		login := fmt.Sprintf("dave%d", i)
		owner(s.b, seedUser(t, s.pool, s.org, login, principal.RoleOwner))
		_, err := deleteUser(context.Background(), s.svc, login+"@example.com")
		return err
	})
	wg.Wait()
	assert.Equal(t, 2, count(t, s.pool, "SELECT count(*) FROM org_limit"), "control: both changes came through")
}
