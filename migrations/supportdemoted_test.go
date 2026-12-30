package migrations_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

const setRole = "UPDATE membership SET role = $3 WHERE org_id = $1 AND user_id = $2 AND support_request_id IS NULL"

// supporterAs is supporter whose role at home is role.
func (s overStand) supporterAs(t *testing.T, role string, tn dbtest.Tenant) (user, request uuid.UUID) {
	t.Helper()
	user, request = s.supporter(t, tn)
	s.exec(t, setRole, s.home, user, role)
	require.Equal(t, "open", s.access(t, request), "control: %s", role)
	return user, request
}

// TestSupportAccessOverDemoted: who is no longer an owner or admin of an organization
// loses every running access at the commit, whoever changes the role. Another role
// that may do the same ends nothing, nor does a role that never gave the right or that
// a disabled member loses. Nobody else loses an access.
func TestSupportAccessOverDemoted(t *testing.T) {
	s := newOverStand(t)
	other, ofOther := s.supporterAs(t, "admin", s.a)
	for name, c := range map[string]struct{ from, to, want string }{
		"admin to member": {"admin", "member", "requester_not_admin"},
		"owner to member": {"owner", "member", "requester_not_admin"},
		"owner to admin":  {"owner", "admin", "open"},
		"admin to owner":  {"admin", "owner", "open"},
		"member to admin": {"member", "admin", "open"},
		"no change":       {"admin", "admin", "open"},
		"still a member":  {"member", "member", "open"},
	} {
		t.Run(name, func(t *testing.T) {
			user, inA := s.supporterAs(t, c.from, s.a)
			inB, state := insertSupport(t, s.sys, s.b.ID, user, nil)
			require.Empty(t, state)
			dbtest.GrantSupport(t, s.login, inB)
			n, err := s.inOrg(t, s.home, other, setRole, s.home, user, c.to)
			require.NoError(t, err)
			require.EqualValues(t, 1, n)
			assert.Equal(t, []string{c.want, c.want}, []string{s.access(t, inA), s.access(t, inB)})
			assert.Equal(t, "open", s.access(t, ofOther))
		})
	}
	t.Run("disabled in the same statement", func(t *testing.T) {
		user, inA := s.supporterAs(t, "admin", s.a)
		s.exec(t, "UPDATE membership SET role = 'member', disabled_at = now(), disabled_reason = 'scim' WHERE org_id = $1 AND user_id = $2", s.home, user)
		assert.Equal(t, "requester_disabled", s.access(t, inA))
	})
	t.Run("the role of the access itself", func(t *testing.T) {
		_, inA := s.supporterAs(t, "admin", s.a)
		_, err := s.sys.Exec(t.Context(), "UPDATE membership SET role = 'member' WHERE support_request_id = $1", inA)
		assert.Equal(t, "23503", sqlState(err), "it follows the request")
		assert.Equal(t, "open", s.access(t, inA))
	})
}

// TestSupportAccessOverDemotedElsewhere: the right to an access can come from the
// parent, but the end does not ask where from: a person who is demoted in any
// organization loses every access, also with the role of an admin in the parent.
func TestSupportAccessOverDemotedElsewhere(t *testing.T) {
	s := newOverStand(t)
	child := dbtest.NewChildTenant(t, s.login, s.a.ID, "of-a")
	ofB := dbtest.NewChildTenant(t, s.login, s.b.ID, "of-b")
	_, other := s.supporterAs(t, "admin", ofB)
	elsewhere := dbtest.Org(t, s.login)
	s.home = s.a.ID
	user, inChild := s.supporterAs(t, "admin", child)
	s.member(t, elsewhere, user)
	s.exec(t, setRole, elsewhere, user, "admin")
	require.Equal(t, "open", s.access(t, inChild), "control")

	s.exec(t, setRole, elsewhere, user, "member")
	assert.Equal(t, "requester_not_admin", s.access(t, inChild))
	assert.Equal(t, "admin", one[string](t, s.sys, "SELECT role FROM membership WHERE org_id = $1 AND user_id = $2", s.a.ID, user))
	assert.Equal(t, "open", s.access(t, other), "an access to the child of B")
}
