package session

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// Parallel first calls all get the one key that is stored.
func TestSAMLKeyCreatedOnce(t *testing.T) {
	e := newAppEnv(t)
	idp := samlProvider(t, e.svc)
	certs, errs := make([]string, 4), make([]error, 4)
	var wg sync.WaitGroup
	for i := range certs {
		wg.Go(func() {
			k, err := idp.Key(t.Context(), e.f.OrgID)
			if errs[i] = err; err == nil {
				certs[i] = string(k.Cert.Raw)
			}
		})
	}
	wg.Wait()
	info, err := idp.Info(t.Context(), e.f.Principal(e.f.OwnerID))
	require.NoError(t, err)
	stored := string(parseCert(t, info.CertPEM).Raw)
	for i := range certs {
		require.NoError(t, errs[i])
		assert.True(t, certs[i] == stored, "call %d got a key that is not the stored one", i)
	}
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM saml_idp_key"))
}

// Both private keys are stored sealed with the installation's box; a key that
// does not open, or is none, signs nothing and shows nothing in the error.
func TestSAMLKeySealed(t *testing.T) {
	e := newAppEnv(t)
	idp, owner, keys := samlProvider(t, e.svc), e.f.Principal(e.f.OwnerID), samlKeys(t, e.svc, samlBox(t, 1))
	first, err := idp.Key(t.Context(), e.f.OrgID)
	require.NoError(t, err)
	info, err := idp.RotateKey(t.Context(), owner, false, "")
	require.NoError(t, err)
	var current, next []byte
	var currentID, nextID string
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT key_ciphertext, key_id, next_key_ciphertext, next_key_id FROM saml_idp_key").
		Scan(&current, &currentID, &next, &nextID))
	_, err = idp.RotateKey(t.Context(), owner, true, info.NextCertPEM)
	require.NoError(t, err)
	second, err := idp.Key(t.Context(), e.f.OrgID)
	require.NoError(t, err)

	require.True(t, showsKey(t, first, privateDER(t, first)), "control: a key in the clear is found")
	assert.False(t, showsKey(t, first, string(current)), "the current key is stored in the clear")
	assert.False(t, showsKey(t, second, string(next)), "the next key is stored in the clear")
	assert.Equal(t, currentID, nextID)
	assert.Contains(t, nextID, orgkey.KeyIDPrefix, "sealed with the key of the organization")
	plain, err := keys.Open(t.Context(), e.f.OrgID, next, nextID)
	require.NoError(t, err)
	assert.True(t, string(plain) == privateDER(t, second), "the sealed value is not the key")

	other := NewIdP(e.svc, IdPConfig{PublicURL: idpPublicURL, Keys: samlKeys(t, e.svc, samlBox(t, 2))})
	_, err = other.Key(t.Context(), e.f.OrgID)
	require.ErrorIs(t, err, secretbox.ErrUnknownKey, "sealed with a key this server does not have")
	garbage, id, err := keys.Seal(t.Context(), e.f.OrgID, []byte("not a private key"))
	require.NoError(t, err)
	e.exec(t, "UPDATE saml_idp_key SET key_ciphertext = $1, key_id = $2", garbage, id)
	_, err = idp.Key(t.Context(), e.f.OrgID)
	assert.EqualError(t, err, "saml signing key: the stored key cannot be read")
}

// A rotation publishes the next key beside the current one, which signs until
// the promotion: what signs was always published before.
func TestRotateSAMLKey(t *testing.T) {
	e := newAppEnv(t)
	idp, owner, ctx := samlProvider(t, e.svc), e.f.Principal(e.f.OwnerID), t.Context()
	signedBy := func(certPEM string) bool {
		t.Helper()
		k, err := idp.Key(ctx, e.f.OrgID)
		require.NoError(t, err)
		return verifies(t, k, certPEM)
	}

	_, err := idp.RotateKey(ctx, owner, true, "")
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.EqualError(t, err, "no next key: failed precondition")
	assert.Zero(t, e.count(t, "SELECT count(*) FROM saml_idp_key"), "and makes no key")

	before, err := idp.Info(ctx, owner)
	require.NoError(t, err)
	assert.Empty(t, before.NextCertPEM)
	assert.True(t, signedBy(before.CertPEM), "positive control")
	_, err = idp.RotateKey(ctx, owner, true, before.CertPEM)
	require.EqualError(t, err, "no next key: failed precondition", "a key without a next one")

	replaced, err := idp.RotateKey(ctx, owner, false, "")
	require.NoError(t, err)
	next, err := idp.RotateKey(ctx, owner, false, "")
	require.NoError(t, err)
	assert.Equal(t, before.CertPEM, next.CertPEM, "the current key stays")
	require.NotEmpty(t, next.NextCertPEM)
	assert.NotEqual(t, replaced.NextCertPEM, next.NextCertPEM, "a new next key takes the place of the waiting one")
	assert.True(t, signedBy(next.CertPEM), "the current key signs")
	assert.False(t, signedBy(next.NextCertPEM), "the next key does not sign yet")
	assert.Zero(t, e.count(t, "SELECT count(*) FROM saml_idp_key WHERE rotated_at IS NOT NULL"))

	promoted, err := idp.RotateKey(ctx, owner, true, next.NextCertPEM)
	require.NoError(t, err)
	assert.Equal(t, next.NextCertPEM, promoted.CertPEM, "the published next key is the current one")
	assert.Empty(t, promoted.NextCertPEM)
	assert.True(t, signedBy(next.NextCertPEM))
	assert.False(t, signedBy(before.CertPEM), "the old key is gone")
	read, err := idp.Info(ctx, owner)
	require.NoError(t, err)
	assert.Equal(t, promoted, read, "the answer is what is stored")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM saml_idp_key WHERE rotated_at IS NOT NULL"))

	_, err = idp.RotateKey(ctx, owner, true, next.NextCertPEM)
	require.EqualError(t, err, "no next key: failed precondition", "nothing is left to promote")
	assert.True(t, signedBy(promoted.CertPEM), "the key stays")
	assert.Equal(t, []rotation{rotated(t, "next", replaced.NextCertPEM), rotated(t, "next", next.NextCertPEM),
		rotated(t, "promote", next.NextCertPEM)}, e.rotations(t))
}

// rotation is an audited rotation: its stage and the SHA-256 of the
// certificate it made or promoted.
type rotation struct{ stage, cert string }

func rotated(t *testing.T, stage, certPEM string) rotation {
	t.Helper()
	sum := sha256.Sum256(parseCert(t, certPEM).Raw)
	return rotation{stage, hex.EncodeToString(sum[:])}
}

// rotations are the audited rotations of the owner in order. Their data has
// the id of the sealing key besides and nothing more.
func (e appEnv) rotations(t *testing.T) (all []rotation) {
	t.Helper()
	rows, err := e.sys.Query(t.Context(), `SELECT data::text, data->>'stage', coalesce(data->>'cert_sha256', ''),
		coalesce(data->>'key_id', '') FROM audit_event WHERE action = 'idp.saml_key.rotate'
		AND org_id = $1 AND actor_user_id = $2 AND target_id = $1::text ORDER BY id`, e.f.OrgID, e.f.OwnerID)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var data, keyID string
		var r rotation
		require.NoError(t, rows.Scan(&data, &r.stage, &r.cert, &keyID))
		assert.True(t, strings.HasPrefix(keyID, "org:"), "the key of the organization: %s", keyID)
		want, err := json.Marshal(map[string]string{"stage": r.stage, "cert_sha256": r.cert, "key_id": keyID})
		require.NoError(t, err)
		assert.JSONEq(t, string(want), data)
		all = append(all, r)
	}
	require.NoError(t, rows.Err())
	return all
}

// Of parallel promotions one wins, the others find no next key; the promoted
// key stays published.
func TestPromoteSAMLKeyOnce(t *testing.T) {
	e := newAppEnv(t)
	idp, owner := samlProvider(t, e.svc), e.f.Principal(e.f.OwnerID)
	next, err := idp.RotateKey(t.Context(), owner, false, "")
	require.NoError(t, err)
	var won, refused atomic.Int32
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			switch _, err := idp.RotateKey(t.Context(), owner, true, next.NextCertPEM); {
			case err == nil:
				won.Add(1)
			case assert.ErrorIs(t, err, apperr.ErrFailedPrecondition):
				refused.Add(1)
			}
		})
	}
	wg.Wait()
	assert.Equal(t, []int32{1, 3}, []int32{won.Load(), refused.Load()})
	info, err := idp.Info(t.Context(), owner)
	require.NoError(t, err)
	assert.Equal(t, next.NextCertPEM, info.CertPEM)
	assert.Equal(t, []rotation{rotated(t, "next", next.NextCertPEM), rotated(t, "promote", next.NextCertPEM)}, e.rotations(t))
}

// A rotation that cannot be audited does not happen.
func TestRotateSAMLKeyNeedsAudit(t *testing.T) {
	e := newAppEnv(t)
	idp, owner := samlProvider(t, e.svc), e.f.Principal(e.f.OwnerID)
	next, err := idp.RotateKey(t.Context(), owner, false, "")
	require.NoError(t, err, "positive control")
	before := e.samlRow(t, e.f.OrgID)
	e.ddl(t, "ALTER TABLE audit_event ADD CONSTRAINT refuse CHECK (action <> 'idp.saml_key.rotate') NOT VALID")
	for _, promote := range []bool{false, true} {
		_, err = idp.RotateKey(t.Context(), owner, promote, next.NextCertPEM)
		require.ErrorContains(t, err, "refuse", "promote %v", promote)
		assert.True(t, before == e.samlRow(t, e.f.OrgID), "promote %v changed the key", promote)
	}
}

// Every organization has its own key, and a rotation touches no other one.
func TestSAMLKeyCrossOrg(t *testing.T) {
	e := newAppEnv(t)
	other := dbtest.Seed(t, e.pool)
	idp := samlProvider(t, e.svc)
	a, err := idp.Info(t.Context(), e.f.Principal(e.f.OwnerID))
	require.NoError(t, err)
	b, err := idp.Info(t.Context(), other.Principal(other.OwnerID))
	require.NoError(t, err)
	assert.NotEqual(t, a.EntityID, b.EntityID)
	assert.NotEqual(t, a.CertPEM, b.CertPEM)
	key, err := idp.Key(t.Context(), other.OrgID)
	require.NoError(t, err)
	assert.True(t, verifies(t, key, b.CertPEM), "positive control")
	assert.False(t, verifies(t, key, a.CertPEM), "the key of one organization signs for another")

	b, err = idp.RotateKey(t.Context(), other.Principal(other.OwnerID), false, "")
	require.NoError(t, err, "a next key waits in the other organization too")
	audited := e.count(t, "SELECT count(*) FROM audit_event WHERE org_id = $1", other.OrgID)
	rowA, rowB := e.samlRow(t, e.f.OrgID), e.samlRow(t, other.OrgID)
	_, err = idp.RotateKey(t.Context(), e.f.Principal(e.f.OwnerID), true, b.NextCertPEM)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition, "the certificate of another organization")
	assert.True(t, rowA == e.samlRow(t, e.f.OrgID) && rowB == e.samlRow(t, other.OrgID), "a refused promotion changed a key")
	for _, promote := range []bool{false, true} {
		a, err = idp.RotateKey(t.Context(), e.f.Principal(e.f.OwnerID), promote, a.NextCertPEM)
		require.NoError(t, err)
		assert.False(t, rowA == e.samlRow(t, e.f.OrgID), "promote %v: positive control", promote)
		assert.True(t, rowB == e.samlRow(t, other.OrgID), "promote %v changed the key of another organization", promote)
		rowA = e.samlRow(t, e.f.OrgID)
	}
	assert.Equal(t, audited, e.count(t, "SELECT count(*) FROM audit_event WHERE org_id = $1", other.OrgID))
}

// No private key reaches the log, the audit, an answer or an error, also when
// the database refuses the write.
func TestSAMLKeyNotLogged(t *testing.T) {
	logs := captureLogs(t)
	e := newAppEnv(t)
	idp, owner := samlProvider(t, e.svc), e.f.Principal(e.f.OwnerID)
	first, err := idp.Key(t.Context(), e.f.OrgID)
	require.NoError(t, err)
	next, err := idp.RotateKey(t.Context(), owner, false, "")
	require.NoError(t, err)
	promoted, err := idp.RotateKey(t.Context(), owner, true, next.NextCertPEM)
	require.NoError(t, err)
	second, err := idp.Key(t.Context(), e.f.OrgID)
	require.NoError(t, err)
	e.ddl(t, "ALTER TABLE saml_idp_key ADD CONSTRAINT refuse CHECK (next_cert_pem IS NULL)")
	_, refused := idp.RotateKey(t.Context(), owner, false, "")
	require.ErrorContains(t, refused, "refuse")
	answers, err := json.Marshal([]IdPInfo{next, promoted})
	require.NoError(t, err)

	slog.Info("log control")
	require.Contains(t, logs.String(), "log control")
	var audit string
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT string_agg(a::text, ' ') FROM audit_event a").Scan(&audit))
	require.Contains(t, audit, "idp.saml_key.rotate")
	for name, text := range map[string]string{"log": logs.String(), "audit": audit, "answer": string(answers), "error": errorChain(refused)} {
		assert.False(t, showsKey(t, first, text) || showsKey(t, second, text), "%s shows a private key", name)
	}
}
