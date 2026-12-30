package credential_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

func key(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func box(t testing.TB, cur []byte, prev ...[]byte) *secretbox.Box {
	t.Helper()
	b, err := secretbox.New(cur, prev)
	require.NoError(t, err)
	return b
}

// orgKeys are the organization keys of a server on pool, none cached.
func orgKeys(t testing.TB, pool *pgxpool.Pool, b *secretbox.Box) *orgkey.Keys {
	t.Helper()
	k, err := orgkey.New(t.Context(), pool, b)
	require.NoError(t, err)
	t.Cleanup(k.Close)
	return k
}

// newService is the service of a server on pool with the installation keys b.
func newService(t testing.TB, pool *pgxpool.Pool, b *secretbox.Box) *credential.Service {
	t.Helper()
	return credential.New(pool, b, orgKeys(t, pool, b))
}

type env struct {
	pool *pgxpool.Pool
	sys  *pgxpool.Pool // werbot_system: test SQL
	ctx  context.Context
	org  uuid.UUID
	res  uuid.UUID
}

func setup(t *testing.T) env {
	t.Helper()
	pool, _ := dbtest.New(t)
	org := dbtest.Org(t, pool)
	owner := dbtest.User(t, pool, org, "owner")
	ctx := principal.With(context.Background(), principal.Principal{UserID: owner, OrgID: org, Role: "owner"})
	return env{pool, dbtest.SystemPool(t, pool), ctx, org, dbtest.Resource(t, pool, org, "web-1", nil)}
}

func (e env) keyID(t *testing.T) (id string, ciphertext []byte) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(context.Background(),
		"SELECT key_id, ciphertext FROM credential WHERE resource_id = $1", e.res).Scan(&id, &ciphertext))
	return id, ciphertext
}

func TestSetReveal(t *testing.T) {
	e := setup(t)
	b := box(t, key(1))
	svc := newService(t, e.pool, b)
	require.NoError(t, svc.Set(e.ctx, e.org, e.res, credential.SlotPrimary, connector.CredentialPassword, []byte("s3cr3t")))

	got, err := svc.Reveal(e.ctx, e.org, e.res, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Equal(t, credential.Secret{Kind: connector.CredentialPassword, Value: []byte("s3cr3t"), Version: got.Version}, got)

	id, ct := e.keyID(t)
	assert.True(t, strings.HasPrefix(id, orgkey.KeyIDPrefix), "sealed with the key of the organization, not %q", id)
	assert.NotContains(t, string(ct), "s3cr3t")

	kinds, err := svc.Kinds(e.ctx, e.org, []uuid.UUID{e.res, uuid.New()}, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Equal(t, map[uuid.UUID]connector.CredentialKind{e.res: connector.CredentialPassword}, kinds)

	require.NoError(t, svc.Clear(e.ctx, e.org, e.res, credential.SlotPrimary))
	require.NoError(t, svc.Clear(e.ctx, e.org, e.res, credential.SlotPrimary), "clear without record is nil")
	_, err = svc.Reveal(e.ctx, e.org, e.res, credential.SlotPrimary)
	assert.ErrorIs(t, err, apperr.ErrNotFound)
}

func TestRotationReseal(t *testing.T) {
	e := setup(t)
	require.NoError(t, newService(t, e.pool, box(t, key(1))).Set(e.ctx, e.org, e.res, credential.SlotPrimary, connector.CredentialPassword, []byte("pw")))
	svc := newService(t, e.pool, box(t, key(2), key(1)))
	got, err := svc.Reveal(e.ctx, e.org, e.res, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Equal(t, "pw", string(got.Value))

	before, _ := e.keyID(t)
	require.NoError(t, svc.Set(e.ctx, e.org, e.res, credential.SlotPrimary, connector.CredentialPassword, []byte("pw2")))
	id, _ := e.keyID(t)
	assert.Equal(t, before, id, "a new installation key does not change the key of the organization")
	got, err = svc.Reveal(e.ctx, e.org, e.res, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Equal(t, "pw2", string(got.Value))
}

func TestRevealWithRemovedKeyFails(t *testing.T) {
	e := setup(t)
	require.NoError(t, newService(t, e.pool, box(t, key(1))).Set(e.ctx, e.org, e.res, credential.SlotPrimary, connector.CredentialPassword, []byte("pw")))
	_, err := newService(t, e.pool, box(t, key(2))).Reveal(e.ctx, e.org, e.res, credential.SlotPrimary)
	assert.ErrorIs(t, err, secretbox.ErrUnknownKey)
}

func TestSetRejects(t *testing.T) {
	e := setup(t)
	svc := newService(t, e.pool, box(t, key(1)))
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	blk, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte("pass"))
	require.NoError(t, err)
	for name, c := range map[string]struct {
		kind connector.CredentialKind
		val  []byte
	}{
		"empty":            {connector.CredentialPassword, nil},
		"unknown kind":     {"token", []byte("x")},
		"long password":    {connector.CredentialPassword, bytes.Repeat([]byte("a"), 1025)},
		"bad private key":  {connector.CredentialPrivateKey, []byte("not a key")},
		"encrypted key":    {connector.CredentialPrivateKey, pem.EncodeToMemory(blk)},
		"long private key": {connector.CredentialPrivateKey, bytes.Repeat([]byte("a"), 16385)},
	} {
		err := svc.Set(e.ctx, e.org, e.res, credential.SlotPrimary, c.kind, c.val)
		assert.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
		assert.NotContains(t, err.Error(), "invalid argument: invalid argument", name)
	}
}

func TestSetPrivateKey(t *testing.T) {
	e := setup(t)
	svc := newService(t, e.pool, box(t, key(1)))
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	blk, err := ssh.MarshalPrivateKey(priv, "")
	require.NoError(t, err)
	pemKey := pem.EncodeToMemory(blk)
	require.NoError(t, svc.Set(e.ctx, e.org, e.res, credential.SlotPrimary, connector.CredentialPrivateKey, pemKey))
	got, err := svc.Reveal(e.ctx, e.org, e.res, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Equal(t, pemKey, got.Value)
}

func TestCrossOrg(t *testing.T) {
	e := setup(t)
	svc := newService(t, e.pool, box(t, key(1)))
	require.NoError(t, svc.Set(e.ctx, e.org, e.res, credential.SlotPrimary, connector.CredentialPassword, []byte("pw")))
	orgB := dbtest.Org(t, e.pool)

	assert.ErrorIs(t, svc.Set(e.ctx, orgB, e.res, credential.SlotPrimary, connector.CredentialPassword, []byte("evil")), apperr.ErrNotFound)
	_, err := svc.Reveal(e.ctx, orgB, e.res, credential.SlotPrimary)
	assert.ErrorIs(t, err, apperr.ErrNotFound)
	kinds, err := svc.Kinds(e.ctx, orgB, []uuid.UUID{e.res}, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Empty(t, kinds)
	require.NoError(t, svc.Clear(e.ctx, orgB, e.res, credential.SlotPrimary))

	got, err := svc.Reveal(e.ctx, e.org, e.res, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Equal(t, "pw", string(got.Value), "org A secret untouched")
}

func TestAuditHasNoSecret(t *testing.T) {
	e := setup(t)
	svc := newService(t, e.pool, box(t, key(1)))
	require.NoError(t, svc.Set(e.ctx, e.org, e.res, credential.SlotPrimary, connector.CredentialPassword, []byte("s3cr3t")))
	require.NoError(t, svc.Clear(e.ctx, e.org, e.res, credential.SlotPrimary))
	var n int
	var data string
	require.NoError(t, e.sys.QueryRow(context.Background(),
		"SELECT count(*), coalesce(string_agg(data::text, ' '), '') FROM audit_event WHERE action IN ('credential.set', 'credential.clear') AND data->>'resource_id' = $1 AND data->>'kind' = 'password'",
		e.res.String()).Scan(&n, &data))
	assert.Equal(t, 2, n)
	assert.NotContains(t, data, "s3cr3t")
}

// certKey returns a self-signed ECDSA P-256 certificate and its key in one PEM.
func certKey(t *testing.T) []byte {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "t"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	require.NoError(t, err)
	kd, err := x509.MarshalECPrivateKey(k)
	require.NoError(t, err)
	return append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd})...)
}

func TestSetClientCert(t *testing.T) {
	e := setup(t)
	svc := newService(t, e.pool, box(t, key(1)))
	good := certKey(t)
	require.NoError(t, svc.Set(e.ctx, e.org, e.res, credential.SlotPrimary, connector.CredentialClientCert, good))
	got, err := svc.Reveal(e.ctx, e.org, e.res, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Equal(t, credential.Secret{Kind: connector.CredentialClientCert, Value: good, Version: got.Version}, got)
	kinds, err := svc.Kinds(e.ctx, e.org, []uuid.UUID{e.res}, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Equal(t, connector.CredentialClientCert, kinds[e.res])

	certOnly := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: mustCertDER(t, good)})
	for name, v := range map[string][]byte{"garbage": []byte("nope"), "cert only": certOnly, "too long": make([]byte, credential.MaxClientCert+1)} {
		err := svc.Set(e.ctx, e.org, e.res, credential.SlotPrimary, connector.CredentialClientCert, v)
		assert.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
	}
}

func mustCertDER(t *testing.T, p []byte) []byte {
	t.Helper()
	b, _ := pem.Decode(p)
	require.NotNil(t, b)
	return b.Bytes
}

func TestCredentialPrimarySlot(t *testing.T) {
	e := setup(t)
	svc := newService(t, e.pool, box(t, key(1)))
	require.NoError(t, svc.Set(e.ctx, e.org, e.res, credential.SlotPrimary, connector.CredentialPassword, []byte("one")))
	_, err := e.sys.Exec(context.Background(), `INSERT INTO credential (org_id, resource_id, kind, ciphertext, key_id, slot)
		VALUES ($1, $2, 'password', '\x00', 'k', 'agent_readonly')`, e.org, e.res)
	require.NoError(t, err)

	got, err := svc.Reveal(e.ctx, e.org, e.res, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Equal(t, []byte("one"), got.Value, "Reveal reads the primary slot")
	kinds, err := svc.Kinds(e.ctx, e.org, []uuid.UUID{e.res}, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Len(t, kinds, 1)

	require.NoError(t, svc.Set(e.ctx, e.org, e.res, credential.SlotPrimary, connector.CredentialPassword, []byte("two")))
	var n int
	require.NoError(t, e.sys.QueryRow(context.Background(), "SELECT count(*) FROM credential WHERE slot = 'primary'").Scan(&n))
	assert.Equal(t, 1, n, "Set updates the primary row")

	require.NoError(t, svc.Clear(e.ctx, e.org, e.res, credential.SlotPrimary))
	require.NoError(t, e.sys.QueryRow(context.Background(), "SELECT count(*) FROM credential").Scan(&n))
	assert.Equal(t, 1, n, "Clear removes only the primary slot")
}

func TestCredentialAPIKey(t *testing.T) {
	e := setup(t)
	svc := newService(t, e.pool, box(t, key(1)))
	good := bytes.Repeat([]byte("k"), 60)
	require.NoError(t, svc.Set(e.ctx, e.org, e.res, credential.SlotPrimary, connector.CredentialAPIKey, good))
	got, err := svc.Reveal(e.ctx, e.org, e.res, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Equal(t, connector.CredentialAPIKey, got.Kind)
	assert.True(t, bytes.Equal(good, got.Value), "the stored key round-trips")
	kinds, err := svc.Kinds(e.ctx, e.org, []uuid.UUID{e.res}, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Equal(t, connector.CredentialAPIKey, kinds[e.res])

	for name, v := range map[string][]byte{
		"too long": bytes.Repeat([]byte("k"), 4097), "space": []byte("a b"), "control": []byte("a\x01b"),
		"non-ascii": []byte("a\xc3\xa9"), "del": []byte("a\x7f"),
	} {
		err := svc.Set(e.ctx, e.org, e.res, credential.SlotPrimary, connector.CredentialAPIKey, v)
		require.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
		assert.Contains(t, err.Error(), "api key must be 1 to 4096 printable characters without spaces", name)
	}
	require.NoError(t, svc.Set(e.ctx, e.org, e.res, credential.SlotPrimary, connector.CredentialAPIKey, bytes.Repeat([]byte("k"), 4096)))
	require.ErrorIs(t, svc.Set(e.ctx, e.org, e.res, credential.SlotPrimary, connector.CredentialAPIKey, nil), apperr.ErrInvalidArgument)
}
