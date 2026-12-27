package identity

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// opens reports whether a sign-in opened a session in the organization, or one that switches
// to it.
func (s *ownerStand) opens(t *testing.T, token string, err error) bool {
	t.Helper()
	if err != nil || token == "" {
		return false
	}
	p, err := s.svc.AuthenticateSession(t.Context(), token)
	require.NoError(t, err)
	if p.OrgID == s.org {
		return true
	}
	_, err = s.svc.SwitchOrganization(principal.With(t.Context(), p), s.org, "test")
	return err == nil
}

// signsIn is ownerSignsIn as things are.
func (s *ownerStand) signsIn(t *testing.T) (ok bool) {
	t.Helper()
	require.NoError(t, dbx.System(t.Context(), s.pool, dbx.ReasonSession, func(tx pgx.Tx) (err error) {
		ok, err = s.svc.ownerSignsIn(t.Context(), tx, s.org, lostSignIn{})
		return err
	}))
	return ok
}

// TestOwnerSignsInAsSignIn holds the condition of orgstate.OwnerSignsIn and the sign-in
// together: an owner counts exactly when the password, the provider of the organization or
// that of another one, with a switch, opens a session in the organization.
func TestOwnerSignsInAsSignIn(t *testing.T) {
	const mail = "carl@bücher.example"
	var counted int
	for i := range 1 << 6 {
		on := func(bit int) bool { return i&(1<<bit) != 0 }
		disabled, enforced, password, provider, home, verified := on(0), on(1), on(2), on(3), on(4), on(5)
		t.Run(fmt.Sprintf("disabled=%t enforced=%t password=%t provider=%t home=%t verified=%t", disabled, enforced, password, provider, home, verified), func(t *testing.T) {
			s := newOwnerStand(t)
			s.exec(t, "DELETE FROM users WHERE id IN ($1, $2)", s.alice, s.bob)
			carl := seedUser(t, s.pool, s.org, "carl", principal.RoleOwner)
			s.exec(t, "UPDATE users SET email = $2 WHERE id = $1", carl, mail)
			s.exec(t, "UPDATE org_setting SET sso_enforced = $2 WHERE org_id = $1", s.org, enforced)
			s.exec(t, "UPDATE idp_oidc SET enabled = $2 WHERE id = $1", s.idp, provider)
			// B is the home organization of carl; its provider is enabled in every case with home
			s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", s.b, carl)
			s.exec(t, "UPDATE idp_oidc SET enabled = $2 WHERE id = $1", s.idpB, home)
			s.exec(t, "INSERT INTO org_domain (org_id, domain, token, verified_at) VALUES ($1, 'xn--bcher-kva.example', repeat('x', 43), CASE WHEN $2 THEN now() END)", s.b, verified)
			if !password {
				s.exec(t, "UPDATE users SET password_hash = '' WHERE id = $1", carl)
			}
			if disabled {
				s.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE org_id = $1 AND user_id = $2", s.org, carl)
			}

			res, err := s.svc.Login(t.Context(), mail, testPassword, "test")
			want := s.opens(t, res.Token, err)
			for _, x := range []struct {
				on       bool
				org, idp uuid.UUID
			}{{provider, s.org, s.idp}, {home, s.b, s.idpB}} {
				if x.on {
					token, err := extLogin(t, s.svc, linkRef(s.pool, x.org, x.idp), externalIn("sub", mail))
					want = s.opens(t, token, err) || want
				}
			}

			got := s.signsIn(t)
			assert.Equal(t, want, got)
			if got {
				counted++
			}
		})
	}
	assert.Equal(t, 26, counted, "of 32 with an enabled owner; not: no password, no provider, and no verified home with a provider")
}
