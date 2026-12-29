package identity

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// inactive are the states nobody joins in, with their refusals.
var inactive = map[string]error{orgstate.Suspended: orgstate.ErrSuspended, orgstate.Blocked: orgstate.ErrBlocked, orgstate.PendingDeletion: orgstate.ErrPendingDeletion}

const (
	setState = "UPDATE organization SET state = $2, purge_after = CASE $2 WHEN 'pending_deletion' THEN now() + interval '30 days' END WHERE id = $1"
	enabled  = "SELECT count(*) FROM membership WHERE org_id = $1 AND disabled_at IS NULL"
)

func (s *limitStand) setState(org uuid.UUID, state string) {
	s.t.Helper()
	_, err := s.pool.Exec(s.t.Context(), setState, org, state)
	require.NoError(s.t, err)
}

// wayIn is a way into an organization; login names who takes it.
type wayIn func(login string) error

// joins are the ways into org for people who are there after prepare: every
// writer of a new or an enabled membership but the setup and a new organization.
func (s *limitStand) joins(org uuid.UUID, idp uuid.UUID, logins ...string) map[string]wayIn {
	s.t.Helper()
	admin := s.alice
	if org == s.b {
		admin = s.olga
	}
	domain := org.String() + ".example.test"
	verifyDomain(s.t, s.pool, org, domain)
	invited, disabled := map[string]string{}, map[string]uuid.UUID{}
	for _, login := range logins {
		invited[login] = invite(admin, s.t, s.svc, s.mails, "invited-"+login+"@example.com", principal.RoleMember)
		for _, way := range []string{"module", "admin"} {
			disabled[way+login] = disabledUser(s.t, s.pool, org, way+"-"+login, principal.RoleMember)
		}
	}
	owner, err := principal.Require(admin)
	require.NoError(s.t, err)
	return map[string]wayIn{
		"invitation": func(login string) error { return s.accept(invited[login], "invited-"+login) },
		"provider login": func(login string) error {
			_, err := extLogin(s.t, s.svc, signupRef(s.pool, org, idp), externalIn("sub-"+login, "ext-"+login+"@"+domain))
			return err
		},
		"provisioning": func(login string) error {
			_, _, err := provision(s.t, s.svc, s.pool, org, ProvisionInput{Email: "scim-" + login + "@" + domain})
			return err
		},
		"reactivation by a module": func(login string) error {
			return dbx.InOrg(s.t.Context(), s.svc.pool, org, uuid.Nil, func(tx pgx.Tx) error {
				return s.svc.Reactivate(s.t.Context(), tx, org, disabled["module"+login], "ssf:x")
			})
		},
		"reactivation by an administrator": func(login string) error {
			return s.svc.ReactivateMember(s.t.Context(), owner, disabled["admin"+login])
		},
	}
}

// TestNoJoinInactiveOrg: nobody gets a new or an enabled membership in a
// suspended or blocked organization or one that is to be deleted, by any way; nothing is
// written, and the same person gets in once the organization is active again. B
// takes people all the time.
func TestNoJoinInactiveOrg(t *testing.T) {
	s := newLimitStand(t)
	inA := s.joins(s.a, seedProvider(t, s.pool, s.a, "corp", true), "control", orgstate.Suspended, orgstate.Blocked, orgstate.PendingDeletion)
	inB := s.joins(s.b, seedProvider(t, s.pool, s.b, "corp-b", true), "b-"+orgstate.Suspended, "b-"+orgstate.Blocked, "b-"+orgstate.PendingDeletion)
	for way, enter := range inA {
		before := count(t, s.pool, enabled, s.a)
		require.NoError(t, enter("control"), way)
		assert.Equal(t, before+1, count(t, s.pool, enabled, s.a), way)
	}
	for state, want := range inactive {
		s.setState(s.a, state)
		for way, enter := range inA {
			before, mails := s.state(), len(s.mails.Sent())
			require.ErrorIs(t, enter(state), want, "%s, %s", way, state)
			assert.Equal(t, before, s.state(), "%s, %s", way, state)
			assert.Len(t, s.mails.Sent(), mails, "%s, %s", way, state)
			require.NoError(t, inB[way]("b-"+state), "B, %s", way)
		}
		s.setState(s.a, orgstate.Active)
		for way, enter := range inA {
			require.NoError(t, enter(state), "%s, active again after %s", way, state)
		}
	}
}

// TestInactiveOrgKeepsMembers: in an inactive organization a member signs in, a
// provider links and finds them, a repeated creation or activation of who is
// there already changes nothing, and access is taken away as ever.
func TestInactiveOrgKeepsMembers(t *testing.T) {
	for state := range inactive {
		t.Run(state, func(t *testing.T) {
			s := newDeprovStand(t)
			idp := seedProvider(t, s.pool, s.org, "corp", true)
			_, err := s.pool.Exec(t.Context(), setState, s.org, state)
			require.NoError(t, err)

			_, err = s.svc.Login(t.Context(), "alice@example.com", testPassword, "test")
			require.NoError(t, err, "a password")
			_, err = extLogin(t, s.svc, signupRef(s.pool, s.org, idp), externalIn("sub-alice", "alice@example.com"))
			require.NoError(t, err, "a provider")
			id, created, err := provision(t, s.svc, s.pool, s.org, ProvisionInput{Email: "bob@example.com"})
			require.NoError(t, err, "a member is created again")
			assert.Equal(t, []any{s.bob, false}, []any{id, created})
			require.NoError(t, s.inTx(func(tx pgx.Tx) error { return s.svc.Reactivate(t.Context(), tx, s.org, s.bob, "scim:x") }), "an enabled member")

			require.NoError(t, s.inTx(func(tx pgx.Tx) error { return s.svc.RevokeSessions(t.Context(), tx, s.org, s.bob, ReasonIdP) }))
			require.NoError(t, s.deprovision(s.bob, ReasonSCIM, "scim:x"))
			assert.Equal(t, 1, count(t, s.pool, enabled, s.org), "alice")
			assert.Equal(t, 1, count(t, s.pool, enabled, s.other), "bob in the other organization")
			require.ErrorIs(t, s.inTx(func(tx pgx.Tx) error { return s.svc.Reactivate(t.Context(), tx, s.org, s.bob, "scim:x") }), inactive[state])
		})
	}
}

// TestJoinDuringSuspension: a suspension and a way in meet. Who comes first
// ends first: a join that began before is there when the suspension commits, one
// that began after it is refused. An invitation asks for the state last, so the
// suspension may overtake it: then it is refused and leaves nothing, too. For the same
// reason the suspension has the organization already when the second way in begins: of two
// that wait for one gate, an invitation can ask for the state before the suspension has it.
func TestJoinDuringSuspension(t *testing.T) {
	s := newLimitStand(t)
	idp := seedProvider(t, s.pool, s.a, "corp", true)
	ways := s.joins(s.a, idp, "before", "after")
	const lastGate = "SELECT pg_advisory_xact_lock(49)"
	suspendAnd := func(last string) error {
		return dbx.System(t.Context(), s.svc.pool, dbx.ReasonInstance, func(tx pgx.Tx) error {
			if _, err := tx.Exec(t.Context(), setState, s.a, orgstate.Suspended); err != nil {
				return err
			}
			if err := s.svc.RevokeOrgSessions(t.Context(), tx, s.a); err != nil {
				return err
			}
			_, err := tx.Exec(t.Context(), last)
			return err
		})
	}
	for way, enter := range ways {
		before := count(t, s.pool, enabled, s.a)
		joined, suspended := dbtest.InOrder(t, s.pool, func() error { return enter("before") }, func() error { return suspendAnd("SELECT 1") }, orgGate, "acme")
		require.NoError(t, suspended, way)
		there := before + 1
		if way == "invitation" && joined != nil {
			require.ErrorIs(t, joined, orgstate.ErrSuspended)
			there = before
		} else {
			require.NoError(t, joined, way)
		}
		assert.Equal(t, there, count(t, s.pool, enabled, s.a), way)
		s.setState(s.a, orgstate.Active)

		suspended, joined = dbtest.InOrder(t, s.pool, func() error { return suspendAnd(lastGate) }, func() error { return enter("after") }, lastGate)
		require.NoError(t, suspended, way)
		require.ErrorIs(t, joined, orgstate.ErrSuspended, way)
		assert.Equal(t, there, count(t, s.pool, enabled, s.a), way)
		s.setState(s.a, orgstate.Active)
	}
}

// TestLoginPrefersActiveOrg: a person of several organizations signs in to the
// oldest membership of an active one; without an active one to the oldest, and
// a disabled membership comes after every enabled one.
func TestLoginPrefersActiveOrg(t *testing.T) {
	svc, pool, _ := newTestService(t)
	first, second, third := seedOrg(t, pool, "first"), seedOrg(t, pool, "second"), seedOrg(t, pool, "third")
	bob := seedUser(t, pool, first, "bob", principal.RoleMember)
	for i, org := range []uuid.UUID{second, third} {
		_, err := pool.Exec(t.Context(), "INSERT INTO membership (org_id, user_id, role, created_at) VALUES ($1, $2, 'member', now() + $3 * interval '1 second')", org, bob, i+1)
		require.NoError(t, err)
	}
	signedIn := func() uuid.UUID {
		t.Helper()
		ctx, _ := loginCtx(t, svc, "bob")
		p, err := principal.Require(ctx)
		require.NoError(t, err)
		return p.OrgID
	}
	set := func(org uuid.UUID, state string) {
		t.Helper()
		_, err := pool.Exec(t.Context(), setState, org, state)
		require.NoError(t, err)
	}
	assert.Equal(t, first, signedIn(), "all active")
	for state := range inactive {
		set(first, state)
		assert.Equal(t, second, signedIn(), state)
	}
	set(second, orgstate.Suspended)
	assert.Equal(t, third, signedIn())
	set(third, orgstate.Suspended)
	assert.Equal(t, first, signedIn(), "none is active")
	set(second, orgstate.Active)
	_, err := pool.Exec(t.Context(), "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE org_id = $1", second)
	require.NoError(t, err)
	assert.Equal(t, first, signedIn(), "an enabled membership before a disabled one")
}
