package identity

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestProvisionUnprovedAddress: an organization links the account of someone
// who is not its member only when the address is proved, or the account has
// neither a password, with which its holder could have chosen the address, nor
// a membership in another organization, whose provider could have. Such an
// account comes by an invitation. A refusal writes nothing.
func TestProvisionUnprovedAddress(t *testing.T) {
	for name, tc := range map[string]struct {
		domain, former bool // A verified the domain; bob is in no organization
	}{
		"member of another organization, verified domain": {domain: true},
		"no organization":                  {former: true},
		"no organization, verified domain": {domain: true, former: true},
	} {
		t.Run(name, func(t *testing.T) {
			svc, pool, mails := newTestService(t)
			a, b := seedOrg(t, pool, "A"), seedOrg(t, pool, "B")
			bob, carol := seedUser(t, pool, b, "bob", principal.RoleMember), seedUser(t, pool, b, "carol", principal.RoleMember)
			// an address set before a new email needed the mailed link: never proved
			_, err := pool.Exec(t.Context(), "UPDATE users SET email = 'dave@example.com', email_verified_at = NULL WHERE id = $1", bob)
			require.NoError(t, err)
			_, err = pool.Exec(t.Context(), "UPDATE users SET password_hash = '' WHERE id = $1", carol)
			require.NoError(t, err)
			if tc.domain {
				verifyDomain(t, pool, a, "example.com")
			}
			if tc.former {
				_, err = pool.Exec(t.Context(), "DELETE FROM membership")
				require.NoError(t, err)
			}

			before := accountState(t, pool)
			id, created, err := provision(t, svc, pool, a, ProvisionInput{Email: "dave@example.com"})
			require.ErrorIs(t, err, apperr.ErrAlreadyExists)
			assert.Equal(t, []any{uuid.Nil, false}, []any{id, created})
			assert.Equal(t, before, accountState(t, pool), "a refusal writes nothing")

			links := func(email string, user uuid.UUID, why string) {
				t.Helper()
				id, created, err := provision(t, svc, pool, a, ProvisionInput{Email: email})
				require.NoError(t, err, why)
				assert.Equal(t, []any{user, false}, []any{id, created}, why)
				assert.Equal(t, principal.RoleMember, memberRole(t, pool, a, user), why)
			}
			if tc.former {
				links("carol@example.com", carol, "control: no password, no other organization")
			} else {
				before = accountState(t, pool)
				_, _, err = provision(t, svc, pool, a, ProvisionInput{Email: "carol@example.com"})
				require.ErrorIs(t, err, apperr.ErrAlreadyExists, "no password, a member of B, not proved")
				assert.Equal(t, before, accountState(t, pool), "a refusal writes nothing")
				seedUser(t, pool, a, "alice", principal.RoleOwner)
				alice, _ := loginCtx(t, svc, "alice")
				raw := invite(alice, t, svc, mails, "carol@example.com", principal.RoleMember)
				carolCtx := principal.With(t.Context(), sessionOf(t, svc, sessionIn(t, svc, pool, carol, b)))
				_, err = svc.AcceptInvite(carolCtx, AcceptInput{Token: raw}, "test")
				require.NoError(t, err)
				links("carol@example.com", carol, "control: a member of A by an invitation")
			}
			require.NoError(t, svc.RequestPasswordReset(t.Context(), "dave@example.com"))
			raw := mails.Of("password_reset")[0].Data["url"][len(resetURLPrefix):]
			require.NoError(t, svc.ResetPassword(t.Context(), raw, nextPassword))
			links("dave@example.com", bob, "control: the holder of the mailbox proved it by a reset")
		})
	}

	t.Run("member", func(t *testing.T) {
		svc, pool, _ := newTestService(t)
		a := seedOrg(t, pool, "A")
		bob := seedUser(t, pool, a, "bob", principal.RoleMember)
		require.False(t, emailVerified(t, pool, bob))
		id, created, err := provision(t, svc, pool, a, ProvisionInput{Email: "bob@example.com"})
		require.NoError(t, err)
		assert.Equal(t, []any{bob, false}, []any{id, created}, "a member of A already")
	})
}
