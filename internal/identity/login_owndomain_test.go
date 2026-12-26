package identity

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/principal"
)

// company makes an organization with a provider that verified example.com and requires SSO.
func company(t *testing.T, pool *pgxpool.Pool) uuid.UUID {
	t.Helper()
	org := seedOrg(t, pool, "Company")
	seedProvider(t, pool, org, "corp", true)
	_, err := pool.Exec(t.Context(), "INSERT INTO org_domain (org_id, domain, token, verified_at) VALUES ($1, 'example.com', repeat('x', 43), now())", org)
	require.NoError(t, err)
	enforceSSO(t, pool, org, true)
	return org
}

// signsInTo checks that email gets only the provider of the company from StartLogin, and with
// the password a session in org with role all the same: the link of the login page.
func signsInTo(t *testing.T, svc *Service, email, password string, org uuid.UUID, role string) principal.Principal {
	t.Helper()
	methods, err := svc.StartLogin(t.Context(), email)
	require.NoError(t, err)
	require.Len(t, methods, 1)
	assert.Equal(t, "corp", methods[0].Name)
	res, err := svc.Login(t.Context(), email, password, "test")
	require.NoError(t, err)
	p, err := svc.AuthenticateSession(t.Context(), res.Token)
	require.NoError(t, err)
	assert.Equal(t, [2]any{org, role}, [2]any{p.OrgID, p.Role})
	return p
}

// TestCompanyDomainLeavesOwnOrganization: a company that verifies the domain of a person and
// requires SSO later takes the password away in its own organization only.
func TestCompanyDomainLeavesOwnOrganization(t *testing.T) {
	for _, role := range []string{principal.RoleOwner, principal.RoleAdmin, principal.RoleMember} {
		for _, inCompany := range []string{"no member", "member", "disabled member"} {
			t.Run(role+", "+inCompany, func(t *testing.T) {
				svc, pool, _ := newTestService(t)
				own := seedOrg(t, pool, "Own")
				bob := seedUser(t, pool, own, "bob", role)
				org := company(t, pool)
				seedUser(t, pool, org, "carol", principal.RoleMember)
				if inCompany != "no member" {
					_, err := pool.Exec(t.Context(), `INSERT INTO membership (org_id, user_id, role, created_at, disabled_at, disabled_reason)
						SELECT $1, $2, 'member', now() - interval '1 year', CASE WHEN $3 THEN now() END, CASE WHEN $3 THEN 'scim' END`, org, bob, inCompany == "disabled member")
					require.NoError(t, err)
				}
				signsInTo(t, svc, "bob@example.com", testPassword, own, role)
				_, err := svc.Login(t.Context(), "carol@example.com", testPassword, "test")
				require.ErrorIs(t, err, errInvalidCredentials, "a member of the company only")
			})
		}
	}
}
