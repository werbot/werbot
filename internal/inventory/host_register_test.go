package inventory_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

func registerIn(token, name string, principals ...string) inventory.EnrollInput {
	return inventory.EnrollInput{Token: token, Hostname: name + ".example", Principals: principals, IP: clientIP,
		Register: &inventory.RegisterInput{Name: name, Login: "alice", Labels: map[string]string{"env": "dev"}}}
}

func TestEnrollRegister(t *testing.T) {
	e := setupHosts(t)
	pool := dbtest.Gateway(t, e.pool, e.org, "edge")
	_, raw := e.joinToken(t, map[string]string{"env": "prod", "team": "ops"}, 0)
	in := registerIn(raw, "web-1", "127.0.0.1", "web-1")
	in.HostKey = hostKey(t)
	en, err := e.enroll(t, in)
	require.NoError(t, err)
	require.NotNil(t, en.ResourceID)
	rid := *en.ResourceID

	res, err := e.svc.Get(e.ctx, e.org, rid)
	require.NoError(t, err)
	assert.Equal(t, "web-1", res.Name)
	assert.True(t, proto.Equal(&sshv1.Config{Host: "127.0.0.1", Port: 22, Login: "alice", HostCertRequired: true}, res.Config), "%v", res.Config)
	assert.Equal(t, &pool, res.GatewayID, "the only pool")
	assert.Equal(t, map[string]string{"env": "prod", "team": "ops"}, res.Labels, "token labels win")
	slot := credKey{rid, "primary"}
	assert.Equal(t, connector.CredentialSSHCA, e.creds.m[slot])
	assert.Equal(t, &rid, e.host(t, en.HostID).resourceID)
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'resource.create' AND target_id = $1 AND actor_kind = 'system'",
		rid.String()))

	again, err := e.enroll(t, in)
	require.NoError(t, err)
	assert.Equal(t, &rid, again.ResourceID)
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM resource"))

	delete(e.creds.m, slot)
	_, err = e.enroll(t, in)
	require.NoError(t, err)
	assert.Equal(t, connector.CredentialSSHCA, e.creds.m[slot], "enroll again restores ssh_ca")

	taken := registerIn(raw, "web-1", "10.0.0.9")
	taken.HostKey = hostKey(t)
	_, err = e.enroll(t, taken)
	require.ErrorIs(t, err, apperr.ErrAlreadyExists)
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM ssh_host"), "rolled back")

	foreign := registerIn(raw, "web-2", "10.0.0.2")
	foreign.HostKey = hostKey(t)
	foreignPool := dbtest.Gateway(t, e.pool, dbtest.Org(t, e.pool), "edge")
	foreign.Register.PoolID = &foreignPool
	_, err = e.enroll(t, foreign)
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)
	assert.ErrorContains(t, err, "gateway not found")

	dbtest.Gateway(t, e.pool, e.org, "edge2")
	two := registerIn(raw, "web-2", "10.0.0.2")
	two.HostKey = hostKey(t)
	_, err = e.enroll(t, two)
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)
	assert.ErrorContains(t, err, "gateway_id is required")
	two.Register.PoolID = &pool
	en, err = e.enroll(t, two)
	require.NoError(t, err)
	res, err = e.svc.Get(e.ctx, e.org, *en.ResourceID)
	require.NoError(t, err)
	assert.Equal(t, &pool, res.GatewayID)
}

// TestEnrollRegisterNoPool: an organization without pools registers the
// resource without one, as Create does (C14).
func TestEnrollRegisterNoPool(t *testing.T) {
	e := setupHosts(t)
	_, raw := e.joinToken(t, nil, 0)
	in := registerIn(raw, "web-1", "127.0.0.1")
	in.HostKey = hostKey(t)
	en, err := e.enroll(t, in)
	require.NoError(t, err)
	res, err := e.svc.Get(e.ctx, e.org, *en.ResourceID)
	require.NoError(t, err)
	assert.Nil(t, res.GatewayID)
	assert.Equal(t, map[string]string{"env": "dev"}, res.Labels)
}
