package session

import (
	"context"
	"strings"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/principal"
)

// samlUsers are the callers of the role tests by name.
func (e appEnv) samlUsers() map[string]principal.Principal {
	owner, admin := e.f.Principal(e.f.OwnerID), e.f.Principal(e.f.AdminID)
	return map[string]principal.Principal{"owner": owner, "admin": admin, "member": e.f.Principal(e.f.MemberID), "agent": agentOf(owner)}
}

// Owners and admins read the addresses and the certificate of the identity
// provider; the first read makes the key, a refused one does not.
func TestSAMLIdPInfo(t *testing.T) {
	e := newAppEnv(t)
	c := appClient(t, e, &fakeAccess{}, e.samlUsers())
	get := func(user string) (*werbotv1.GetSAMLIdPResponse, connect.Code) {
		req := connect.NewRequest(&werbotv1.GetSAMLIdPRequest{})
		req.Header().Set("X-User", user)
		res, err := c.GetSAMLIdP(context.Background(), req)
		if err != nil {
			return nil, connect.CodeOf(err)
		}
		return res.Msg, 0
	}
	refused := func() {
		t.Helper()
		for user, want := range map[string]connect.Code{"member": connect.CodePermissionDenied, "agent": connect.CodePermissionDenied, "none": connect.CodeUnauthenticated} {
			_, code := get(user)
			assert.Equal(t, want, code, user)
		}
	}
	refused()
	assert.Zero(t, e.count(t, "SELECT count(*) FROM saml_idp_key"), "a refused read makes no key")

	info, code := get("owner")
	require.Zero(t, code)
	base := idpPublicURL + "/saml/" + e.f.OrgID.String()
	assert.Equal(t, base+"/metadata", info.GetEntityId())
	assert.Equal(t, base+"/sso", info.GetSsoUrl())
	assert.Equal(t, base+"/metadata", info.GetMetadataUrl())
	assert.Empty(t, info.GetNextCertPem())
	cert := parseCert(t, info.GetCertPem())
	assert.Equal(t, "CN=Werbot SAML IdP "+e.f.OrgID.String(), cert.Subject.String())
	assert.True(t, cert.NotAfter.Equal(info.GetCertNotAfter().AsTime()))
	assert.WithinDuration(t, time.Now().AddDate(10, 0, 0), info.GetCertNotAfter().AsTime(), time.Hour)

	again, code := get("admin")
	require.Zero(t, code)
	assert.Equal(t, info.GetCertPem(), again.GetCertPem(), "the key is made once")
	refused()
	assert.Zero(t, e.count(t, "SELECT count(*) FROM audit_event WHERE action LIKE 'idp.%'"), "a read is not audited")
}

// Only an owner rotates the key; a refused call changes and audits nothing.
func TestRotateSAMLKeyOwnerOnly(t *testing.T) {
	e := newAppEnv(t)
	c := appClient(t, e, &fakeAccess{}, e.samlUsers())
	rotate := func(user, promote string) (*werbotv1.RotateSAMLKeyResponse, connect.Code) {
		req := connect.NewRequest(&werbotv1.RotateSAMLKeyRequest{Promote: promote != "", NextCertPem: promote})
		req.Header().Set("X-User", user)
		res, err := c.RotateSAMLKey(context.Background(), req)
		if err != nil {
			return nil, connect.CodeOf(err)
		}
		return res.Msg, 0
	}
	refused := func(why, next string) {
		t.Helper()
		row := e.samlRow(t, e.f.OrgID)
		audited := e.count(t, "SELECT count(*) FROM audit_event")
		for user, want := range map[string]connect.Code{"admin": connect.CodePermissionDenied, "member": connect.CodePermissionDenied,
			"agent": connect.CodePermissionDenied, "none": connect.CodeUnauthenticated} {
			for _, promote := range []string{"", next} {
				_, code := rotate(user, promote)
				assert.Equal(t, want, code, "%s: %s, promote %v", why, user, promote != "")
			}
		}
		assert.True(t, row == e.samlRow(t, e.f.OrgID), "%s: a refused call changed the key", why)
		assert.Equal(t, audited, e.count(t, "SELECT count(*) FROM audit_event"), why)
	}

	refused("no key yet", "some certificate")
	_, code := rotate("owner", "some certificate")
	assert.Equal(t, connect.CodeFailedPrecondition, code, "no next key")
	next, code := rotate("owner", "")
	require.Zero(t, code, "positive control")
	refused("a next key waits", next.GetNextCertPem())
	promoted, code := rotate("owner", next.GetNextCertPem())
	require.Zero(t, code, "positive control")

	base := idpPublicURL + "/saml/" + e.f.OrgID.String()
	for _, res := range []*werbotv1.RotateSAMLKeyResponse{next, promoted} {
		assert.Equal(t, []string{base + "/metadata", base + "/sso", base + "/metadata"}, []string{res.GetEntityId(), res.GetSsoUrl(), res.GetMetadataUrl()})
		assert.True(t, parseCert(t, res.GetCertPem()).NotAfter.Equal(res.GetCertNotAfter().AsTime()))
	}
	assert.Equal(t, next.GetNextCertPem(), promoted.GetCertPem())
	assert.Empty(t, promoted.GetNextCertPem())
	assert.Equal(t, 2, e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'idp.saml_key.rotate' AND ip = '127.0.0.1'"),
		"both rotations are audited with the address of the client")
}

// A promotion names the certificate, and only a promotion does.
func TestRotateSAMLKeyRequestRules(t *testing.T) {
	assert.NoError(t, protovalidate.Validate(&werbotv1.RotateSAMLKeyRequest{}))
	assert.NoError(t, protovalidate.Validate(&werbotv1.RotateSAMLKeyRequest{Promote: true, NextCertPem: strings.Repeat("a", 4096)}))
	assert.Error(t, protovalidate.Validate(&werbotv1.RotateSAMLKeyRequest{Promote: true}))
	assert.Error(t, protovalidate.Validate(&werbotv1.RotateSAMLKeyRequest{NextCertPem: "a"}))
	assert.Error(t, protovalidate.Validate(&werbotv1.RotateSAMLKeyRequest{Promote: true, NextCertPem: strings.Repeat("a", 4097)}))
}
