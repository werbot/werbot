package instance_test

import (
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCreateOwnOrganization: with org_creation admins only the instance
// admin creates an organization; with users everybody does. The caller owns
// it, and nothing changes in the organization the call was made from.
func TestCreateOwnOrganization(t *testing.T) {
	s := newStand(t)
	a := s.NewOrg(t, "a")
	member := s.ClientAs(t, a, a.Member)
	owned := func(user uuid.UUID, hc *http.Client, name string) {
		t.Helper()
		o, err := s.create(t, hc, name)
		require.NoError(t, err)
		assert.Equal(t, name, o.GetName())
		id, err := uuid.Parse(o.GetId())
		require.NoError(t, err)
		assert.Equal(t, 1, s.count(t, "organization WHERE id = $1 AND name = $2", id, name))
		assert.Equal(t, 1, s.count(t, "org_setting WHERE org_id = $1", id))
		assert.Equal(t, 1, s.count(t, "membership WHERE org_id = $1", id))
		assert.Equal(t, 1, s.count(t, "membership WHERE org_id = $1 AND user_id = $2 AND role = 'owner'", id, user))
		assert.Equal(t, []event{by(user, "organization.create", "organization", id.String(), map[string]any{"name": name})}, s.events(t, &id))
		inst := s.events(t, nil)
		require.NotEmpty(t, inst)
		assert.Equal(t, by(user, "instance.org.create", "organization", id.String(),
			map[string]any{"org_id": id.String(), "name": name}), inst[len(inst)-1])
	}

	owned(s.OwnerID, s.Client, "Second")
	for who, user := range map[string]uuid.UUID{"owner": a.Owner, "member": a.Member} {
		_, err := s.create(t, s.ClientAs(t, a, user), "Mine")
		assertCode(t, connect.CodePermissionDenied, "organization creation is restricted to instance admins", err, who)
	}
	assert.Zero(t, s.count(t, "organization WHERE name = 'Mine'"))
	assert.Zero(t, s.count(t, "rate_limit WHERE key LIKE 'org_create:%'"), "a refused call and the admin's count for nothing")

	s.letUsersCreate(t)
	owned(a.Member, member, "Mine")
	assert.Equal(t, 1, s.count(t, "membership WHERE org_id = $1 AND user_id = $2 AND role = 'member'", a.ID, a.Member))
	assert.Zero(t, s.count(t, "users WHERE id = $1 AND instance_admin", a.Member), "no instance admin by creating one")

	_, err := s.create(t, http.DefaultClient, "Nobody's")
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	_, err = s.create(t, s.BearerAs(t, a, a.Member, a.AgentRun), "The agent's")
	assertCode(t, connect.CodePermissionDenied, "not allowed for agent tokens", err, "an agent run token")
}

// TestCreateOwnOrganizationRateLimited: the sixth organization of a user in
// an hour is refused and leaves no rows; other users and instance admins go on.
func TestCreateOwnOrganizationRateLimited(t *testing.T) {
	s := newStand(t)
	a := s.NewOrg(t, "a")
	s.letUsersCreate(t)
	// Four calls in this and the next hour: the test may cross into it.
	s.exec(t, `INSERT INTO rate_limit (key, window_start, count)
		SELECT 'org_create:' || u, to_timestamp(floor(extract(epoch FROM now()) / 3600) * 3600) + w * interval '1 hour', 4
		FROM generate_series(0, 1) AS w, unnest($1::uuid[]) AS u`, []uuid.UUID{a.Member, s.OwnerID})
	member := s.ClientAs(t, a, a.Member)
	_, err := s.create(t, member, "Fifth")
	require.NoError(t, err, "control: the fifth")
	events := len(s.events(t, nil))

	_, err = s.create(t, member, "Sixth")
	assertCode(t, connect.CodeResourceExhausted, "too many organizations created, try again later", err, "the sixth")
	assert.Zero(t, s.count(t, "organization WHERE name = 'Sixth'"))
	assert.Len(t, s.events(t, nil), events)

	_, err = s.create(t, s.ClientAs(t, a, a.Owner), "Other")
	assert.NoError(t, err, "another user")
	for range 2 {
		_, err = s.create(t, s.Client, "Admin's")
		assert.NoError(t, err, "an instance admin has no limit")
	}
}
