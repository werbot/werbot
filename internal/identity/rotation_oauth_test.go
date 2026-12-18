package identity

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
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

// TestOAuthRotationOwnerOnly: the AS key of the installation rotates only for
// owners of the first organization, into that organization's key stores,
// audited there.
func TestOAuthRotationOwnerOnly(t *testing.T) {
	r := newCARig(t) // r.org is the first organization
	rig := newStoreRig(t)
	r.svc.cfg.KeyStores = rig.reg
	ctx := context.Background()
	second := seedOrg(t, r.pool, "Second")
	dave := principal.Principal{UserID: seedUser(t, r.pool, second, "dave", principal.RoleOwner), OrgID: second, Role: principal.RoleOwner}
	before, err := oauth.ReadState(ctx, r.svc.pool)
	require.NoError(t, err)

	res, err := r.client.StartRotation(ctx, startReq(r.alice, CAPurposeOAuth, "test"))
	require.NoError(t, err, "positive control: an owner of the first organization")
	ca := res.Msg.GetCa()
	assert.Equal(t, CAPurposeOAuth, ca.GetPurpose())
	assert.Equal(t, "rotating", ca.GetRotationState())
	assert.Empty(t, ca.GetKeyStore())
	assert.Equal(t, "test", ca.GetNextKeyStore())
	assert.Equal(t, "EC P-256", jwkCurve(t, ca.GetNextPublicKey()))
	var keyOrg uuid.UUID
	require.NoError(t, r.pool.QueryRow(ctx, "SELECT org_id FROM oauth_signing_key").Scan(&keyOrg))
	assert.Equal(t, r.org, keyOrg, "the store key is the first organization's")
	_, tgt, data := lastAudit(t, r.pool, r.org, "ca.rotation.start")
	assert.Equal(t, "oauth_signing_key:oauth", tgt)
	assert.JSONEq(t, fmt.Sprintf(`{"purpose": "oauth", "generation": %d, "key_store": "test"}`, before.Generation), data)

	calls := rig.counts()
	_, err = r.client.StartRotation(ctx, startReq(r.alice, CAPurposeOAuth, "test"))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "rotation already in progress")
	assert.Equal(t, calls, rig.counts(), "a rotating AS key is refused before the store is called")

	_, err = r.client.StartRotation(ctx, startReq(r.carol, CAPurposeOAuth, ""))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "an admin")
	_, err = r.client.FinishRotation(ctx, finishReq(r.carol, CAPurposeOAuth, true))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "an admin")
	_, err = r.svc.StartRotation(ctx, dave, CAPurposeOAuth, "")
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "an owner of another organization")
	_, err = r.svc.FinishRotation(ctx, dave, CAPurposeOAuth, true)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "an owner of another organization")
	cas, err := r.svc.ListCAs(ctx, dave)
	require.NoError(t, err)
	assert.Len(t, cas, 3, "the AS key is listed only to owners of the first organization")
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

// TestRequireFirstOrgOwner: only an owner of the first organization manages
// the installation; an owner of a later organization and an admin of the
// first one are refused.
func TestRequireFirstOrgOwner(t *testing.T) {
	svc, pool, _ := newTestService(t)
	first, second := seedOrg(t, pool, "First"), seedOrg(t, pool, "Second")
	as := func(org uuid.UUID, login, role string) principal.Principal {
		return principal.Principal{UserID: seedUser(t, pool, org, login, role), OrgID: org, Role: role}
	}
	ctx := context.Background()

	require.NoError(t, svc.RequireFirstOrgOwner(ctx, as(first, "alice", principal.RoleOwner)), "positive control: an owner of the first organization")
	assert.ErrorIs(t, svc.RequireFirstOrgOwner(ctx, as(second, "dave", principal.RoleOwner)), apperr.ErrPermissionDenied, "an owner of another organization")
	assert.ErrorIs(t, svc.RequireFirstOrgOwner(ctx, as(first, "carol", principal.RoleAdmin)), apperr.ErrPermissionDenied, "an admin")
}
