package inventory_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// otherOrg returns the owner of a second organization.
func (e hostEnv) otherOrg(t *testing.T) principal.Principal {
	t.Helper()
	org := dbtest.Org(t, e.pool)
	return principal.Principal{UserID: dbtest.User(t, e.pool, org, "owner"), OrgID: org, Role: "owner"}
}

func (e hostEnv) member(t *testing.T) principal.Principal {
	t.Helper()
	return principal.Principal{UserID: dbtest.User(t, e.pool, e.org, "member"), OrgID: e.org, Role: "member"}
}

func TestRevokeHost(t *testing.T) {
	e := setupHosts(t)
	inventory.SetHostSerials(e.hosts, 900, 5)
	a, _ := e.enrolledHost(t, "web-1")
	b, _ := e.enrolledHost(t, "web-2")

	assert.ErrorIs(t, e.hosts.Revoke(e.ctx, e.member(t), a), apperr.ErrPermissionDenied, "member")
	assert.ErrorIs(t, e.hosts.Revoke(e.ctx, e.otherOrg(t), a), apperr.ErrNotFound, "another organization")
	assert.ErrorIs(t, e.hosts.Revoke(e.ctx, e.ownerP(), uuid.New()), apperr.ErrNotFound, "unknown host")
	serials, err := e.hosts.RevokedSerials(context.Background(), e.org)
	require.NoError(t, err)
	assert.Empty(t, serials)

	require.NoError(t, e.hosts.Revoke(e.ctx, e.ownerP(), a))
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM ssh_host WHERE id = $1 AND revoked_at IS NOT NULL", a))
	require.NoError(t, e.hosts.Revoke(e.ctx, e.ownerP(), a), "revoking twice is a no-op")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'host.revoke' AND target_id = $1", a.String()),
		"audited once")
	var raw []byte
	require.NoError(t, e.pool.QueryRow(context.Background(),
		"SELECT data FROM audit_event WHERE action = 'host.revoke' AND target_type = 'ssh_host' AND target_id = $1 AND actor_user_id = $2",
		a.String(), e.owner).Scan(&raw), "audited by the user")
	var data map[string]any
	require.NoError(t, json.Unmarshal(raw, &data))
	assert.Equal(t, map[string]any{"host_id": a.String(), "serial": "900"}, data)

	serials, err = e.hosts.RevokedSerials(context.Background(), e.org)
	require.NoError(t, err)
	assert.Equal(t, []uint64{900}, serials)
	require.NoError(t, e.hosts.Revoke(e.ctx, e.ownerP(), b))
	serials, err = e.hosts.RevokedSerials(context.Background(), e.org)
	require.NoError(t, err)
	assert.Equal(t, []uint64{5, 900}, serials, "ascending")
	e.exec(t, "UPDATE ssh_host SET cert_expires_at = now() - interval '1 second' WHERE id = $1", b)
	serials, err = e.hosts.RevokedSerials(context.Background(), e.org)
	require.NoError(t, err)
	assert.Equal(t, []uint64{900}, serials, "an expired certificate needs no revocation")
	serials, err = e.hosts.RevokedSerials(context.Background(), dbtest.Org(t, e.pool))
	require.NoError(t, err)
	assert.Empty(t, serials, "another organization")
}

func TestListHosts(t *testing.T) {
	e := setupHosts(t)
	id, s := e.enrolledHost(t, "127.0.0.1", "web-1")
	revoked, _ := e.enrolledHost(t, "web-2")
	require.NoError(t, e.hosts.Revoke(e.ctx, e.ownerP(), revoked))
	other := e.otherOrg(t)
	_, raw, err := e.hosts.CreateJoinToken(e.ctx, other, "ci", nil, 0, 0)
	require.NoError(t, err)
	_, err = e.enroll(t, enrollIn(raw, hostKey(t), "web-1"))
	require.NoError(t, err)

	_, err = e.hosts.List(e.ctx, e.member(t))
	assert.ErrorIs(t, err, apperr.ErrPermissionDenied, "member")
	list := func() []inventory.Host {
		t.Helper()
		hs, err := e.hosts.List(e.ctx, e.ownerP())
		require.NoError(t, err)
		require.Len(t, hs, 2, "only this organization")
		return hs
	}
	hs := list()
	h := hs[0]
	row := e.host(t, id)
	assert.Equal(t, id, h.ID)
	assert.Equal(t, "web-1.example", h.Hostname)
	assert.Equal(t, []string{"127.0.0.1", "web-1"}, h.Principals)
	assert.Equal(t, ssh.FingerprintSHA256(s.PublicKey()), h.HostKeyFingerprint)
	assert.EqualValues(t, row.serial, h.CertSerial)
	assert.WithinDuration(t, time.Now().Add(30*24*time.Hour), h.CertExpiresAt, time.Minute)
	assert.Equal(t, 1, h.CAGeneration)
	assert.Nil(t, h.ResourceID)
	assert.Nil(t, h.RevokedAt)
	assert.False(t, h.RenewPending, "no rotation")
	assert.Equal(t, revoked, hs[1].ID)
	assert.NotNil(t, hs[1].RevokedAt)

	e.exec(t, "UPDATE ssh_host SET last_renewed_at = now() - interval '1 hour' WHERE org_id = $1", e.org)
	e.ca.startRotation(t, e.org, "target")
	hs = list()
	assert.True(t, hs[0].RenewPending, "not renewed since the rotation started")
	assert.False(t, hs[1].RenewPending, "a revoked host is not pending")

	_, err = renew(t, e.hosts, id, s)
	require.NoError(t, err)
	assert.False(t, list()[0].RenewPending, "renewed since the rotation started")
}

// TestListHostsUserCARotation: hosts hold no user CA key, so a user CA
// rotation leaves them not pending; a host CA rotation does not.
func TestListHostsUserCARotation(t *testing.T) {
	e := setupHosts(t)
	e.enrolledHost(t, "web-1")
	e.exec(t, "UPDATE ssh_host SET last_renewed_at = now() - interval '1 hour' WHERE org_id = $1", e.org)
	e.exec(t, `INSERT INTO org_ca (org_id, purpose, ciphertext, key_id, public_key, next_ciphertext, next_key_id, next_public_key,
		rotation_state, rotation_started_at) VALUES ($1, 'user', '\x00', 'fake', 'ssh-ed25519 user', '\x00', 'fake-next', 'ssh-ed25519 next',
		'rotating', now())`, e.org)
	assert.False(t, e.pending(t), "a user CA rotation")
	e.ca.startRotation(t, e.org, "host")
	assert.True(t, e.pending(t), "a host CA rotation")
}
