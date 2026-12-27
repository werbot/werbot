package identity

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestJITLoginLimit: the first login of a new person through a provider,
// by redirect and by form, needs a place; members sign in without one.
func TestJITLoginLimit(t *testing.T) {
	s := newLimitStand(t)
	verifyDomain(t, s.pool, s.a, "example.com")
	verifyDomain(t, s.pool, s.b, "b.example.test")
	seedUser(t, s.pool, s.a, "bob", principal.RoleMember)
	idpA, idpB := seedProvider(t, s.pool, s.a, "corp", true), seedProvider(t, s.pool, s.b, "corp", true)
	refA, refB := signupRef(s.pool, s.a, idpA), signupRef(s.pool, s.b, idpB)
	login := func(ref IdPRef, name string) error {
		_, err := extLogin(t, s.svc, ref, externalIn("sub-"+name, name+"@example.com"))
		return err
	}
	dir := directory(s.a, idpA)
	check := dir.password
	dir.password = func(login, password string) (IdPRef, ExternalIdentity, error) {
		ref, id, err := check(login, password)
		ref.AllowSignup = true
		return ref, id, err
	}
	require.NoError(t, s.svc.cfg.Connectors.Add(dir))
	client := newAuthClient(t, s.svc)
	form := func(password string) error {
		_, err := loginExternal(client, idpA, "nobody", password)
		return err
	}

	s.room(1)
	require.NoError(t, login(refA, "carol"), "positive control: a place is left")
	s.refused("by redirect", func() error { return login(refA, "dave") })
	before := s.state()
	err := form(testPassword)
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "by form")
	assert.ErrorContains(t, err, "plan limit reached: active_humans")
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(form("wrong")), "a wrong password hears nothing of the plan")
	assert.Equal(t, before, s.state())
	_, err = extLogin(t, s.svc, refB, externalIn("sub-dave", "dave@b.example.test"))
	require.NoError(t, err, "B has no limit")

	asked := s.timesAsked()
	require.NoError(t, login(refA, "bob"), "a member by the email")
	s.plans.Invalidate(s.a)
	require.NoError(t, login(refA, "bob"), "a member by the subject")
	require.NoError(t, login(refA, "carol"), "who joined by a login")
	assert.Equal(t, asked, s.timesAsked(), "a linked subject does not wait for the plan")
	s.room(1)
	require.NoError(t, form(testPassword), "positive control: the form signs up")
}

// TestJITLoginLimitStranger: at the limit, whoever would get no account
// anyway hears what they hear with places left, nothing about the plan.
func TestJITLoginLimitStranger(t *testing.T) {
	s := newLimitStand(t)
	verifyDomain(t, s.pool, s.a, "example.com")
	verifyDomain(t, s.pool, s.b, "b.example.test")
	ref := signupRef(s.pool, s.a, seedProvider(t, s.pool, s.a, "corp", true))
	closed, unverified := ref, externalIn("sub-2", "new@example.com")
	closed.AllowSignup, unverified.EmailVerified = false, false
	for _, places := range []int{1, 0} {
		s.room(places)
		for desc, tt := range map[string]struct {
			ref  IdPRef
			id   ExternalIdentity
			want error
		}{
			"sign-up off":                    {closed, externalIn("sub-1", "new@example.com"), ErrNoAccount},
			"unverified email":               {ref, unverified, ErrNoAccount},
			"account elsewhere":              {ref, externalIn("sub-3", "olga@example.com"), ErrNoAccount},
			"domain of another organization": {ref, externalIn("sub-4", "new@b.example.test"), ErrDomainNotVerified},
		} {
			_, err := extLogin(t, s.svc, tt.ref, tt.id)
			assert.Equal(t, tt.want, err, "%s, %d places", desc, places)
		}
	}
	_, err := extLogin(t, s.svc, ref, externalIn("sub-1", "new@example.com"))
	assertLimit(t, err, "positive control: somebody who would get an account")
}

// TestProvisionLimit: a module provisions a new person, or one of another
// organization, while there is a place; a refusal writes nothing even in a
// transaction that commits; a member, a disabled one too, is no new person.
func TestProvisionLimit(t *testing.T) {
	s := newLimitStand(t)
	verifyDomain(t, s.pool, s.a, "example.com")
	verifyDomain(t, s.pool, s.b, "other.test")
	setEmailVerified(t, s.pool, seedUser(t, s.pool, s.b, "bob", principal.RoleMember))
	provide := func(orgID uuid.UUID, email string) (err error) {
		require.NoError(t, dbx.System(t.Context(), s.svc.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
			_, _, err = s.svc.Provision(t.Context(), tx, orgID, ProvisionInput{Email: email})
			return nil // the module goes on
		}))
		return err
	}
	s.room(1)
	require.NoError(t, provide(s.a, "carol@example.com"), "positive control: a place is left")
	s.refused("new person", func() error { return provide(s.a, "dave@example.com") })
	s.refused("person of B", func() error { return provide(s.a, "bob@example.com") })
	require.NoError(t, provide(s.a, "carol@example.com"), "a member again")
	disable(t, s.pool, s.a, userIDByLogin(t, s.pool, "carol"))
	s.setLimit(s.a, 0)
	require.NoError(t, provide(s.a, "carol@example.com"), "a disabled member stays as is")
	assert.False(t, s.isMember(s.a, "carol"))
	require.NoError(t, provide(s.b, "dave@other.test"), "B has no limit")
}

// TestReactivateLimit: a disabled member comes back, through a module or by an
// administrator, when there is a place or the member was active in the window.
func TestReactivateLimit(t *testing.T) {
	s := newLimitStand(t)
	p := principal.Principal{OrgID: s.a, UserID: userIDByLogin(t, s.pool, "alice"), Role: principal.RoleOwner}
	seedUser(t, s.pool, s.a, "adam", principal.RoleAdmin)
	admin := principal.Principal{OrgID: s.a, UserID: userIDByLogin(t, s.pool, "adam"), Role: principal.RoleAdmin}
	for desc, enable := range map[string]func(orgID, user uuid.UUID) error{
		"module": func(orgID, user uuid.UUID) error {
			return dbx.InOrg(t.Context(), s.svc.pool, orgID, uuid.Nil, func(tx pgx.Tx) error { return s.svc.Reactivate(t.Context(), tx, orgID, user, "scim:x") })
		},
		"administrator": func(orgID, user uuid.UUID) error {
			by := p
			if orgID == s.b {
				by = principal.Principal{OrgID: s.b, UserID: userIDByLogin(t, s.pool, "olga"), Role: principal.RoleOwner}
			}
			return s.svc.ReactivateMember(t.Context(), by, user)
		},
	} {
		t.Run(desc, func(t *testing.T) {
			user := func(orgID uuid.UUID, name string) uuid.UUID {
				return disabledUser(t, s.pool, orgID, desc+"-"+name, principal.RoleMember)
			}
			bob, carol, dora := user(s.a, "bob"), user(s.a, "carol"), user(s.b, "dora")
			s.room(1)
			require.NoError(t, enable(s.a, bob), "positive control: a place is left")
			s.refused("no place", func() error { return enable(s.a, carol) })
			assert.True(t, isDisabled(t, s.pool, carol))
			before := s.state()
			require.NoError(t, enable(s.a, bob), "an enabled member is left as is")
			require.ErrorIs(t, enable(s.a, dora), apperr.ErrNotFound, "a stranger")
			assert.Equal(t, before, s.state())

			s.active(s.a, carol)
			s.setLimit(s.a, 0)
			require.NoError(t, enable(s.a, carol), "active within the window")
			require.NoError(t, enable(s.b, dora), "B has no limit")
		})
	}
	oscar := disabledUser(t, s.pool, s.a, "oscar", principal.RoleOwner)
	require.ErrorIs(t, s.svc.ReactivateMember(t.Context(), admin, oscar), apperr.ErrPermissionDenied, "who may not reactivate hears nothing of the plan")
	assertLimit(t, s.svc.ReactivateMember(t.Context(), p, oscar), "an owner may")
}

// TestFirstOwnerNotLimited: a plan without places still lets the first owner
// of an organization in, and nobody else.
func TestFirstOwnerNotLimited(t *testing.T) {
	s := newLimitStand(t)
	alice := userIDByLogin(t, s.pool, "alice")
	setInstanceAdmin(t, s.pool, alice, true)
	inviteTo := func(orgID uuid.UUID, login, role string) string {
		t.Helper()
		var raw string
		require.NoError(t, asInstance(s.alice, s.svc, func(tx pgx.Tx) (err error) {
			if role == principal.RoleOwner {
				require.NoError(t, s.svc.InviteOwner(s.alice, tx, orgID, login+"@example.com"), "an owner invitation is not limited")
			}
			raw, err = issueToken(t.Context(), newStore(tx), tokenInvite, tokenClaims{OrgID: &orgID, Email: login + "@example.com", Role: role})
			return err
		}))
		return raw
	}
	org := createOrg(t, s.svc, "New", uuid.Nil)
	s.setLimit(org, 0)
	member, bob, carol := inviteTo(org, "mia", principal.RoleMember), inviteTo(org, "bob", principal.RoleOwner), inviteTo(org, "carol", principal.RoleOwner)
	s.refused("a member before the first owner", func() error { return s.accept(member, "mia") })
	require.NoError(t, s.accept(bob, "bob"), "the first owner")
	assert.Equal(t, principal.RoleOwner, memberRole(t, s.pool, org, userIDByLogin(t, s.pool, "bob")))
	s.refused("the second owner", func() error { return s.accept(carol, "carol") })

	created := createOrg(t, s.svc, "Own", alice)
	assert.Equal(t, 1, s.people(created), "who creates an organization owns it")
}

// TestSetupNotLimited: the first person of an installation needs no place.
func TestSetupNotLimited(t *testing.T) {
	s := newPlannedService(t)
	s.setLimit(uuid.Nil, 0)
	_, err := s.svc.Setup(t.Context(), setupInput("owner@example.com", "owner"), "test")
	require.NoError(t, err)
	assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM membership"))
}

// TestLimitLockOrder: ways into an organization that meet on more rows than
// the limit end without a deadlock.
func TestLimitLockOrder(t *testing.T) {
	t.Run("invitation and provisioning of one person", func(t *testing.T) {
		s := newLimitStand(t)
		verifyDomain(t, s.pool, s.a, "example.com")
		setEmailVerified(t, s.pool, seedUser(t, s.pool, s.b, "bob", principal.RoleMember))
		bob, _ := loginCtx(t, s.svc, "bob")
		raw := invite(s.alice, t, s.svc, s.mails, "bob@example.com", principal.RoleMember)
		s.room(1)
		first, second := dbtest.InOrder(t, s.pool,
			func() error { _, err := s.svc.AcceptInvite(bob, AcceptInput{Token: raw}, "test"); return err },
			func() error {
				_, _, err := provision(t, s.svc, s.svc.pool, s.a, ProvisionInput{Email: "bob@example.com"})
				return err
			},
			limitLock, s.a)
		require.NoError(t, first)
		require.NoError(t, second)
		assert.True(t, s.isMember(s.a, "bob"))
	})
	t.Run("reactivation and a new member of a module", func(t *testing.T) {
		s := newLimitStand(t)
		verifyDomain(t, s.pool, s.a, "example.com")
		bob := disabledUser(t, s.pool, s.a, "bob", principal.RoleMember)
		s.room(2)
		p := principal.Principal{OrgID: s.a, UserID: userIDByLogin(t, s.pool, "alice"), Role: principal.RoleOwner}
		create := func() error { // as SCIM creates a user
			return dbx.System(t.Context(), s.svc.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
				id, _, err := s.svc.Provision(t.Context(), tx, s.a, ProvisionInput{Email: "carol@example.com"})
				if err != nil {
					return err
				}
				return s.svc.Reactivate(t.Context(), tx, s.a, id, "scim:x")
			})
		}
		first, second := dbtest.InOrder(t, s.pool, func() error { return s.svc.ReactivateMember(t.Context(), p, bob) }, create,
			"SELECT 1 FROM membership WHERE user_id = $1 FOR UPDATE", bob)
		require.NoError(t, first)
		require.NoError(t, second)
		assert.True(t, s.isMember(s.a, "carol"))
	})
}
