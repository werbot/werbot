package identity

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

func startReq(c *http.Cookie, purpose, keyStore string) *connect.Request[werbotv1.StartRotationRequest] {
	return withCookie(&werbotv1.StartRotationRequest{Purpose: purpose, KeyStore: keyStore}, c.Name, c.Value)
}

func finishReq(c *http.Cookie, purpose string, force bool) *connect.Request[werbotv1.FinishRotationRequest] {
	return withCookie(&werbotv1.FinishRotationRequest{Purpose: purpose, Force: force}, c.Name, c.Value)
}

// jwkCurve is the kty and crv of a public JWK.
func jwkCurve(t *testing.T, jwk string) string {
	t.Helper()
	var k struct{ Kty, Crv string }
	require.NoError(t, json.Unmarshal([]byte(jwk), &k), jwk)
	return k.Kty + " " + k.Crv
}

func TestCAServicePurposes(t *testing.T) {
	r := newCARig(t)
	r.svc.cfg.KeyStores = newStoreRig(t).reg
	ctx := context.Background()
	list := func() []*werbotv1.OrgCA {
		t.Helper()
		res, err := r.client.ListCAs(ctx, withCookie(&werbotv1.ListCAsRequest{}, r.alice.Name, r.alice.Value))
		require.NoError(t, err)
		return res.Msg.GetCas()
	}
	cas := list()
	var purposes []string
	for _, ca := range cas {
		purposes = append(purposes, ca.GetPurpose())
		assert.Empty(t, ca.GetKeyStore(), ca.GetPurpose())
		assert.Empty(t, ca.GetNextKeyStore(), ca.GetPurpose())
	}
	assert.Equal(t, []string{"user", "target", "host", "oauth"}, purposes)
	assert.Equal(t, "EC P-256", jwkCurve(t, cas[3].GetPublicKey()), "the AS key is a JWK")

	res, err := r.client.StartRotation(ctx, startReq(r.alice, CAPurposeUser, "test"))
	require.NoError(t, err)
	assert.Equal(t, CAPurposeUser, res.Msg.GetCa().GetPurpose())
	assert.Equal(t, "test", res.Msg.GetCa().GetNextKeyStore())
	assert.Equal(t, "test", list()[0].GetNextKeyStore())

	for _, purpose := range []string{"foo", ""} {
		_, err = r.client.StartRotation(ctx, startReq(r.alice, purpose, ""))
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), purpose)
		_, err = r.client.FinishRotation(ctx, finishReq(r.alice, purpose, true))
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), purpose)
	}
	_, err = r.client.StartRotation(ctx, startReq(r.alice, CAPurposeTarget, "Not A Kind"))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "key_store is a kind")
	_, err = r.client.StartRotation(ctx, connect.NewRequest(&werbotv1.StartRotationRequest{Purpose: CAPurposeTarget}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
}

// TestOAuthCARequiresInstanceAdmin: an instance admin who manages the current
// organization sees the AS key of the installation and rotates it, into that
// organization's key stores, audited there. An owner or admin without the
// flag, an instance admin who is only a member and an agent run of an
// instance admin do neither.
func TestOAuthCARequiresInstanceAdmin(t *testing.T) {
	r := newCARig(t) // alice, an owner, is the instance admin
	rig := newStoreRig(t)
	r.svc.cfg.KeyStores = rig.reg
	ctx := context.Background()
	dave := principal.Principal{UserID: seedUser(t, r.pool, r.org, "dave", principal.RoleOwner), OrgID: r.org, Role: principal.RoleOwner}
	listed := func(p principal.Principal) bool {
		t.Helper()
		cas, err := r.svc.ListCAs(ctx, p)
		require.NoError(t, err)
		return slices.ContainsFunc(cas, func(ca CA) bool { return ca.Purpose == CAPurposeOAuth })
	}
	before, err := oauth.ReadState(ctx, r.svc.pool)
	require.NoError(t, err)

	res, err := r.client.StartRotation(ctx, startReq(r.alice, CAPurposeOAuth, "test"))
	require.NoError(t, err, "positive control: an instance admin who owns the organization")
	ca := res.Msg.GetCa()
	assert.Equal(t, CAPurposeOAuth, ca.GetPurpose())
	assert.Equal(t, "rotating", ca.GetRotationState())
	assert.Empty(t, ca.GetKeyStore())
	assert.Equal(t, "test", ca.GetNextKeyStore())
	assert.Equal(t, "EC P-256", jwkCurve(t, ca.GetNextPublicKey()))
	var keyOrg uuid.UUID
	require.NoError(t, r.pool.QueryRow(ctx, "SELECT org_id FROM oauth_signing_key").Scan(&keyOrg))
	assert.Equal(t, r.org, keyOrg, "the store key is of the organization of the session")
	_, tgt, data := lastAudit(t, r.pool, r.org, "ca.rotation.start")
	assert.Equal(t, "oauth_signing_key:oauth", tgt)
	assert.JSONEq(t, fmt.Sprintf(`{"purpose": "oauth", "generation": %d, "key_store": "test"}`, before.Generation), data)

	calls := rig.counts()
	_, err = r.client.StartRotation(ctx, startReq(r.alice, CAPurposeOAuth, "test"))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "rotation already in progress")
	assert.Equal(t, calls, rig.counts(), "a rotating AS key is refused before the store is called")

	_, err = r.client.StartRotation(ctx, startReq(r.carol, CAPurposeOAuth, ""))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "an admin")
	assert.ErrorContains(t, err, "instance admin required")
	_, err = r.client.FinishRotation(ctx, finishReq(r.carol, CAPurposeOAuth, true))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "an admin")
	admin, member, agent := dave, dave, dave
	admin.InstanceAdmin, admin.Role = true, principal.RoleAdmin
	member.InstanceAdmin, member.Role = true, principal.RoleMember
	agent.InstanceAdmin, agent.AgentID, agent.RunID = true, new(uuid.New()), new(uuid.New())
	for name, p := range map[string]principal.Principal{"owner": dave, "member": member, "agent": agent} {
		_, err = r.svc.StartRotation(ctx, p, CAPurposeOAuth, "")
		require.ErrorIs(t, err, apperr.ErrPermissionDenied, name)
		_, err = r.svc.FinishRotation(ctx, p, CAPurposeOAuth, true)
		require.ErrorIs(t, err, apperr.ErrPermissionDenied, name)
	}
	assert.True(t, listed(admin), "control: an admin with the flag")
	assert.False(t, listed(dave), "an owner without the flag")
	assert.False(t, listed(agent), "an agent run")
	_, err = r.svc.ListCAs(ctx, member)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "a member with the flag")
	state, err := oauth.ReadState(ctx, r.svc.pool)
	require.NoError(t, err)
	assert.Equal(t, "test", state.NextKeyStore, "refusals change nothing")

	_, err = r.client.FinishRotation(ctx, finishReq(r.alice, CAPurposeOAuth, false))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "tokens of the previous key are still valid")
	fin, err := r.client.FinishRotation(ctx, finishReq(r.alice, CAPurposeOAuth, true))
	require.NoError(t, err)
	assert.Equal(t, "standby", fin.Msg.GetCa().GetRotationState())
	assert.Equal(t, "test", fin.Msg.GetCa().GetKeyStore())
	assert.Equal(t, ca.GetNextPublicKey(), fin.Msg.GetCa().GetPublicKey())
	_, _, data = lastAudit(t, r.pool, r.org, "ca.rotation.finish")
	assert.JSONEq(t, fmt.Sprintf(`{"purpose": "oauth", "generation": %d, "force": true, "key_store": "test"}`, before.Generation+1), data)
}

// TestOAuthRotationLostRight: an instance admin whose right is gone when the change is
// made neither starts nor finishes the rotation of the AS key, and there is no event; the
// same calls with the right get through.
func TestOAuthRotationLostRight(t *testing.T) {
	svc, pool, f := rotationStand(t)
	ctx := context.Background()
	require.NoError(t, oauth.EnsureSigningKey(ctx, svc.pool, svc.cfg.Box))
	owner := f.Principal(f.OwnerID)
	owner.InstanceAdmin = true
	steps := map[string]func() error{
		"idle":     func() error { _, err := svc.StartRotation(ctx, owner, CAPurposeOAuth, ""); return err },
		"rotating": func() error { _, err := svc.FinishRotation(ctx, owner, CAPurposeOAuth, true); return err },
	}
	for _, step := range []string{"idle", "rotating"} {
		before, err := oauth.ReadState(ctx, svc.pool)
		require.NoError(t, err)
		events := count(t, pool, "SELECT count(*) FROM audit_event")
		setInstanceAdmin(t, pool, f.OwnerID, false)
		require.EqualError(t, steps[step](), "you are no longer an instance admin: permission denied", step)
		after, err := oauth.ReadState(ctx, svc.pool)
		require.NoError(t, err)
		assert.Equal(t, before, after, step)
		assert.Equal(t, events, count(t, pool, "SELECT count(*) FROM audit_event"), step)
		setInstanceAdmin(t, pool, f.OwnerID, true)
		require.NoError(t, steps[step](), "control: %s", step)
	}
}
