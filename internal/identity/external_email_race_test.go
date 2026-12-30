package identity

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestProviderLoginDuringNewEmail: a provider login that names the old email of
// bob while he changes it goes on as if the change had come before: it links
// and opens nothing of his. A login by the subject linked to him does not
// depend on the email.
func TestProviderLoginDuringNewEmail(t *testing.T) {
	in := externalIn("sub-bob", "bob@example.com")
	meet := func(t *testing.T, s passwordStand, ref IdPRef) error {
		t.Helper()
		first, second := dbtest.InOrder(t, s.pool, accountChanges["new email"].prepare(t, s),
			func() error { _, err := s.svc.ExternalLogin(context.Background(), ref, in, "test"); return err }, cliGate, s.cli)
		require.NoError(t, first)
		return second
	}
	links := func(t *testing.T, s passwordStand) int {
		t.Helper()
		return count(t, s.pool, "SELECT count(*) FROM user_idp_link WHERE user_id = $1", s.bob)
	}
	t.Run("member", func(t *testing.T) {
		s := newPasswordStand(t)
		require.ErrorIs(t, meet(t, s, linkRef(s.pool, s.org, seedProvider(t, s.pool, s.org, "Corp", true))), ErrNoAccount)
		assert.Zero(t, links(t, s))
		assert.Zero(t, sessionsOf(t, s.pool, s.bob), "the link of the new email ends every session")
	})
	t.Run("sign-up allowed", func(t *testing.T) {
		s := newPasswordStand(t)
		require.NoError(t, meet(t, s, signupRef(s.pool, s.org, seedProvider(t, s.pool, s.org, "Corp", true))), "a new account has the address")
		assert.Zero(t, links(t, s))
		assert.Zero(t, sessionsOf(t, s.pool, s.bob))
		assert.Equal(t, 1, count(t, s.pool, "SELECT count(*) FROM users u JOIN user_session s ON s.user_id = u.id WHERE u.email = 'bob@example.com' AND u.id <> $1", s.bob))
	})
	t.Run("linked subject", func(t *testing.T) {
		s := newPasswordStand(t)
		ref := linkRef(s.pool, s.org, seedProvider(t, s.pool, s.org, "Corp", true))
		_, err := extLogin(t, s.svc, ref, in)
		require.NoError(t, err, "control: the email finds bob before the change")
		require.Equal(t, 1, links(t, s))
		require.NoError(t, meet(t, s, ref))
		assert.Equal(t, 1, sessionsOf(t, s.pool, s.bob), "the session of the provider login")
	})
}

// TestFirstLoginsOfTwoProviders: two first logins of bob, each through another
// provider on another server, meet at his row: the second waits for the first, so both
// change the account without a deadlock and both subjects are linked.
func TestFirstLoginsOfTwoProviders(t *testing.T) {
	s := newPasswordStand(t)
	login := func(provider string) func() error {
		ref := linkRef(s.pool, s.org, seedProvider(t, s.pool, s.org, provider, true))
		svc := New(s.svc.pool, s.mails, s.svc.cfg) // on one server they pass one by one (signInExternal)
		return func() error {
			_, err := svc.ExternalLogin(context.Background(), ref, externalIn("sub-"+provider, "bob@example.com"), "test")
			return err
		}
	}
	first, second := dbtest.InOrder(t, s.pool, login("Corp"), login("Second"), "SELECT 1 FROM users WHERE id = $1 FOR UPDATE", s.bob)
	require.NoError(t, first)
	require.NoError(t, second)
	assert.Equal(t, 2, count(t, s.pool, "SELECT count(DISTINCT idp_id) FROM user_idp_link WHERE user_id = $1", s.bob))
}
