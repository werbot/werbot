package identity

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestBoundSessionCannotSwitch: a session bound to its organization lists that
// one alone, as does a CLI token it approved, and opens no other, with one
// answer for a membership, a foreign organization and an unknown one. Once the
// organization has verified the domain, a new sign-in does both.
func TestBoundSessionCannotSwitch(t *testing.T) {
	s := newOrgStand(t, principal.RoleMember)
	foreign := seedOrg(t, s.pool, "Foreign")
	_, err := s.pool.Exec(t.Context(), "UPDATE installation SET org_creation = 'users'")
	require.NoError(t, err)
	list := func(p principal.Principal) (names []string, mine MyOrganizations) {
		t.Helper()
		mine, err := s.svc.ListMyOrganizations(principal.With(t.Context(), p))
		require.NoError(t, err)
		for _, o := range mine.Organizations {
			names = append(names, o.Name)
		}
		return names, mine
	}

	token := boundSession(t, s.svc, s.pool, s.acme, "alice@example.com")
	p := sessionOf(t, s.svc, token)
	require.True(t, p.IdPBound)
	cli, ok := whoami(t, s.srv, bearerHeader(s.cliLoginAs(t, p).AccessToken))
	require.True(t, ok)
	admin := p
	admin.InstanceAdmin = true // never read together; the list does not rely on it
	for how, p := range map[string]principal.Principal{"browser": p, "CLI": cli, "instance admin": admin} {
		names, mine := list(p)
		assert.Equal(t, []string{"Acme"}, names, how)
		assert.True(t, mine.Restricted, how)
		assert.False(t, mine.CanCreate, how)
	}
	before := sessionsOf(t, s.pool, s.alice)
	for name, org := range map[string]uuid.UUID{"membership": s.other, "foreign": foreign, "unknown": uuid.New()} {
		_, err := switchTo(t, s.svc, token, org)
		require.ErrorIs(t, err, ErrSwitchRestricted, name)
		require.ErrorIs(t, err, apperr.ErrFailedPrecondition, name)
		require.ErrorContains(t, err, "sign in again to open another organization", name)
	}
	same, err := switchTo(t, s.svc, token, s.acme)
	require.NoError(t, err)
	assert.Empty(t, same)
	assert.True(t, liveSession(t, s.svc, token))
	assert.Equal(t, before, sessionsOf(t, s.pool, s.alice))

	verifyDomain(t, s.pool, s.acme, "example.com")
	_, err = switchTo(t, s.svc, token, s.other)
	require.ErrorIs(t, err, ErrSwitchRestricted, "a session keeps what it was opened with")
	token = boundSession(t, s.svc, s.pool, s.acme, "alice@example.com")
	names, mine := list(sessionOf(t, s.svc, token))
	assert.Equal(t, []string{"Acme", "Other"}, names)
	assert.False(t, mine.Restricted)
	assert.True(t, mine.CanCreate)
	token, err = switchTo(t, s.svc, token, s.other)
	require.NoError(t, err)
	assert.False(t, sessionOf(t, s.svc, token).IdPBound, "Other may be opened and left again")
}

// TestSSHKeySharedAcrossOrgs: a key added in one organization is the same key
// after a switch and signs in to both.
func TestSSHKeySharedAcrossOrgs(t *testing.T) {
	s := newOrgStand(t, principal.RoleMember)
	line, _ := newEd25519(t, "")
	key, err := s.svc.AddSSHKey(principal.With(t.Context(), sessionOf(t, s.svc, s.token)), "laptop", line)
	require.NoError(t, err)
	token, err := switchTo(t, s.svc, s.token, s.other)
	require.NoError(t, err)

	keys, err := s.svc.ListSSHKeys(principal.With(t.Context(), sessionOf(t, s.svc, token)))
	require.NoError(t, err)
	assert.Equal(t, []SSHKey{key}, keys)
	for _, org := range []uuid.UUID{s.acme, s.other} {
		ref, err := s.svc.LookupSSHKey(t.Context(), org, key.FingerprintSHA256)
		require.NoError(t, err)
		assert.Equal(t, s.alice, ref.UserID)
	}
}

// TestSwitchToAcceptedInvitation: a signed-in user who accepts an invitation
// keeps the session and then opens the organization with the invited role.
func TestSwitchToAcceptedInvitation(t *testing.T) {
	s := newOrgStand(t, principal.RoleMember)
	third := seedOrg(t, s.pool, "Third")
	seedUser(t, s.pool, third, "olga", principal.RoleOwner)
	olga, _ := loginCtx(t, s.svc, "olga")
	raw := invite(olga, t, s.svc, s.q, "alice@example.com", principal.RoleAdmin)
	_, err := switchTo(t, s.svc, s.token, third)
	require.ErrorIs(t, err, apperr.ErrNotFound, "not a member yet")

	none, err := s.svc.AcceptInvite(principal.With(t.Context(), sessionOf(t, s.svc, s.token)), AcceptInput{Token: raw}, "test")
	require.NoError(t, err)
	require.Empty(t, none)
	token, err := switchTo(t, s.svc, s.token, third)
	require.NoError(t, err)
	p := sessionOf(t, s.svc, token)
	assert.Equal(t, [2]any{third, principal.RoleAdmin}, [2]any{p.OrgID, p.Role})
}
