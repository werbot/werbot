package session

import (
	"bytes"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/session/dbq"
)

// Only the certificate the owner names is promoted: one that a second owner
// has replaced meanwhile is refused, and the current key goes on signing.
func TestPromoteSAMLKeyNamesCertificate(t *testing.T) {
	e := newAppEnv(t)
	idp, ctx := samlProvider(t, e.svc), t.Context()
	alice := e.f.Principal(e.f.OwnerID)
	bob := principal.Principal{UserID: dbtest.User(t, e.pool, e.f.OrgID, principal.RoleOwner), OrgID: e.f.OrgID, Role: principal.RoleOwner}
	seen, err := idp.RotateKey(ctx, alice, false, "")
	require.NoError(t, err)
	waiting, err := idp.RotateKey(ctx, bob, false, "")
	require.NoError(t, err)

	row, audited := e.samlRow(t, e.f.OrgID), e.count(t, "SELECT count(*) FROM audit_event")
	for name, cert := range map[string]string{"replaced": seen.NextCertPEM, "current": seen.CertPEM, "none": "",
		"longer": waiting.NextCertPEM + "\n"} {
		_, err = idp.RotateKey(ctx, alice, true, cert)
		require.ErrorIs(t, err, apperr.ErrFailedPrecondition, name)
		assert.EqualError(t, err, "another next key waits: failed precondition", name)
		assert.True(t, row == e.samlRow(t, e.f.OrgID), "%s: a refused promotion changed the key", name)
	}
	assert.Equal(t, audited, e.count(t, "SELECT count(*) FROM audit_event"))
	key, err := idp.Key(ctx, e.f.OrgID)
	require.NoError(t, err)
	assert.True(t, verifies(t, key, seen.CertPEM), "the current key signs")

	promoted, err := idp.RotateKey(ctx, alice, true, waiting.NextCertPEM)
	require.NoError(t, err, "positive control: the waiting certificate")
	assert.Equal(t, waiting.NextCertPEM, promoted.CertPEM)
}

// A key opens with the installation key that sealed it, also when
// WERBOT_SECRET_KEY changes between its making, a rotation and a promotion.
// The first one is still under the installation key, as the servers without
// organization keys stored it.
func TestPromoteSAMLKeyAfterSecretKeyChange(t *testing.T) {
	e := newAppEnv(t)
	ctx, owner := t.Context(), e.f.Principal(e.f.OwnerID)
	under := func(current byte, previous ...byte) *IdP {
		var old [][]byte
		for _, b := range previous {
			old = append(old, bytes.Repeat([]byte{b}, 32))
		}
		box, err := secretbox.New(bytes.Repeat([]byte{current}, 32), old)
		require.NoError(t, err)
		return NewIdP(e.svc, IdPConfig{PublicURL: idpPublicURL, Keys: samlKeys(t, e.svc, box)})
	}
	signs := func(idp *IdP, certPEM, when string) {
		t.Helper()
		key, err := idp.Key(ctx, e.f.OrgID)
		require.NoError(t, err, when)
		assert.True(t, verifies(t, key, certPEM), when)
	}

	first, err := under(1).Info(ctx, owner)
	require.NoError(t, err)
	key, err := under(1).Key(ctx, e.f.OrgID)
	require.NoError(t, err)
	old, oldID, err := samlBox(t, 1).Seal([]byte(privateDER(t, key)))
	require.NoError(t, err)
	e.exec(t, "UPDATE saml_idp_key SET key_ciphertext = $1, key_id = $2", old, oldID)
	e.exec(t, "DELETE FROM org_key")
	signs(under(1), first.CertPEM, "the first key")
	next, err := under(2, 1).RotateKey(ctx, owner, false, "")
	require.NoError(t, err)
	signs(under(2, 1), first.CertPEM, "the first key under the new secret key")
	_, err = under(3, 2, 1).RotateKey(ctx, owner, true, next.NextCertPEM)
	require.NoError(t, err)
	signs(under(3, 2, 1), next.NextCertPEM, "the promoted key")
	signs(under(2), next.NextCertPEM, "without the secret key of the old one")
	assert.Equal(t, 2, e.count(t, `SELECT count(*) FROM audit_event a JOIN saml_idp_key k USING (org_id)
		WHERE a.action = 'idp.saml_key.rotate' AND a.data->>'key_id' = k.key_id AND k.key_id LIKE 'org:%'`), "the audit names the key that sealed the rotated one")
}

// First calls beside a rotation get the one current key, and none of them
// removes the next key, however late it stores its own.
func TestSAMLKeyFirstCallsBesideRotation(t *testing.T) {
	e := newAppEnv(t)
	idp, ctx, org := samlProvider(t, e.svc), t.Context(), e.f.OrgID
	certs, errs := make([]string, 4), make([]error, 4)
	var rotatedTo IdPInfo
	var rotateErr error
	var wg sync.WaitGroup
	for i := range certs {
		wg.Go(func() {
			k, err := idp.Key(ctx, org)
			if errs[i] = err; err == nil {
				certs[i] = string(k.Cert.Raw)
			}
		})
	}
	wg.Go(func() { rotatedTo, rotateErr = idp.RotateKey(ctx, e.f.Principal(e.f.OwnerID), false, "") })
	wg.Wait()
	require.NoError(t, rotateErr)
	require.NotEmpty(t, rotatedTo.NextCertPEM)
	for i := range certs {
		require.NoError(t, errs[i])
		assert.True(t, certs[i] == string(parseCert(t, rotatedTo.CertPEM).Raw), "call %d got a key that is not the current one", i)
	}

	late, err := idp.newKey(ctx, org) // a first call that read before all of them and stores last
	require.NoError(t, err)
	require.NoError(t, dbx.InOrg(ctx, e.pool, org, uuid.Nil, func(tx pgx.Tx) error {
		return dbq.New(tx).InsertSAMLKey(ctx, dbq.InsertSAMLKeyParams{OrgID: org, CertPem: late.certPEM, KeyCiphertext: late.sealed, KeyID: late.boxKeyID})
	}))
	info, err := idp.Info(ctx, e.f.Principal(e.f.OwnerID))
	require.NoError(t, err)
	assert.Equal(t, rotatedTo, info, "the current and the next key stay")
}
