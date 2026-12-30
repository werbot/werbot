package identity

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/principal"
)

// TestPrincipalOrgState: the principal of a browser and of a CLI request has the
// state of its organization as it is when the request comes; that of the same
// person in another organization has its own.
func TestPrincipalOrgState(t *testing.T) {
	s := newOrgStand(t, principal.RoleMember)
	cli, cliOther := s.cliLogin(t, s.acme, s.alice), s.cliLogin(t, s.other, s.alice)
	inOther := sessionIn(t, s.svc, s.pool, s.alice, s.other)
	states := func(browser, token string) [2]string {
		t.Helper()
		p, err := s.svc.AuthenticateSession(t.Context(), browser)
		require.NoError(t, err)
		b, ok := whoami(t, s.srv, bearerHeader(token))
		require.True(t, ok)
		return [2]string{p.OrgState, b.OrgState}
	}
	for _, c := range []struct{ set, want string }{
		{"state = 'active'", "active"},
		{"state = 'suspended'", "suspended"},
		{"state = 'pending_deletion', purge_after = now()", "pending_deletion"},
		{"purge_started_at = now()", principal.OrgPurging},
		{"state = 'active', purge_after = NULL, purge_started_at = NULL", "active"},
	} {
		_, err := s.pool.Exec(t.Context(), "UPDATE organization SET "+c.set+" WHERE id = $1", s.acme)
		require.NoError(t, err)
		assert.Equal(t, [2]string{c.want, c.want}, states(s.token, cli.AccessToken), c.set)
		assert.Equal(t, [2]string{"active", "active"}, states(inOther, cliOther.AccessToken), c.set)
	}
}
