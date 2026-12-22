package identity

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/keystore"
	"github.com/werbot/werbot/internal/platform/keystore/keystoretest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// storeRig is the in-memory key store "test" in a registry, licensed while
// enforce is set and configurable until expired is set.
type storeRig struct {
	reg              *keystore.Registry
	st               *keystoretest.Store
	enforce, expired atomic.Bool
	lost             uuid.UUID // an organization whose plan lacks the store
}

func newStoreRig(t testing.TB) *storeRig {
	t.Helper()
	r := &storeRig{reg: keystore.NewRegistry(metrics.NewRegistry()), st: keystoretest.New("test")}
	r.enforce.Store(true)
	license := func() (bool, bool) { return r.enforce.Load(), !r.expired.Load() }
	require.NoError(t, r.reg.Add(r.st, keystore.Grants{License: license, Org: func(_ context.Context, org uuid.UUID) (bool, bool) {
		enforce, configure := license()
		return enforce && org != r.lost, configure && org != r.lost
	}}))
	return r
}

// key creates a key of org in the store; it returns its ref and public key
// in authorized_keys format.
func (r *storeRig) key(t testing.TB, org uuid.UUID) (ref, pub string) {
	t.Helper()
	ref, key, err := r.reg.Create(context.Background(), "test", org, keystore.Name("target", time.Now()))
	require.NoError(t, err)
	sshPub, err := ssh.NewPublicKey(key)
	require.NoError(t, err)
	return ref, sshca.AuthorizedKey(sshPub)
}

// counts is the store's resolves and signatures so far.
func (r *storeRig) counts() [2]int64 { return [2]int64{r.st.Resolves.Load(), r.st.Signs.Load()} }

// storeCurrent makes the current CA key of purpose the store key ref, pub.
func storeCurrent(t testing.TB, pool *pgxpool.Pool, org uuid.UUID, purpose, ref, pub string) {
	t.Helper()
	_, err := pool.Exec(context.Background(), `UPDATE org_ca SET ciphertext = NULL, key_id = NULL, key_store = 'test', key_ref = $3,
		public_key = $4 WHERE org_id = $1 AND purpose = $2`, org, purpose, ref, pub)
	require.NoError(t, err)
}

// storeNext puts the CA of purpose into rotation towards the store key ref,
// pub, started settled ago.
func storeNext(t testing.TB, pool *pgxpool.Pool, org uuid.UUID, purpose, ref, pub, settled string) {
	t.Helper()
	_, err := pool.Exec(context.Background(), `UPDATE org_ca SET next_key_store = 'test', next_key_ref = $3, next_public_key = $4,
		rotation_state = 'rotating', rotation_started_at = now() - $5::interval WHERE org_id = $1 AND purpose = $2`,
		org, purpose, ref, pub, settled)
	require.NoError(t, err)
}

// checkCert verifies the signature of cert, issued to alice, and returns
// the key that signed it.
func checkCert(t testing.TB, cert *ssh.Certificate) string {
	t.Helper()
	require.NoError(t, (&ssh.CertChecker{}).CheckCert("alice", cert))
	return sshca.AuthorizedKey(cert.SignatureKey)
}

func TestTargetCAIntoKeyStore(t *testing.T) {
	s := newTargetStand(t, `{"host": "10.0.0.1", "login": "alice"}`)
	rig := newStoreRig(t)
	s.svc.cfg.KeyStores = rig.reg
	ctx := context.Background()
	pub := newHostKey(t)
	cert, err := s.sign("alice", pub)
	require.NoError(t, err, "positive control: the built-in CA")
	builtin := checkCert(t, cert)
	assert.Equal(t, ssh.KeyAlgoED25519, cert.SignatureKey.Type())

	ref, storePub := rig.key(t, s.f.OrgID)
	storeNext(t, s.pool, s.f.OrgID, CAPurposeTarget, ref, storePub, "2 minutes")
	before := rig.counts()
	cert, err = s.sign("alice", pub)
	require.NoError(t, err)
	assert.Equal(t, builtin, checkCert(t, cert), "a rotating target CA signs with its current key (P3)")
	assert.Equal(t, before, rig.counts(), "no store call")

	s.exec(t, `UPDATE org_ca SET next_key_store = NULL, next_key_ref = NULL, next_public_key = NULL, rotation_state = 'standby',
		rotation_started_at = NULL WHERE org_id = $1 AND purpose = 'target'`, s.f.OrgID)
	storeCurrent(t, s.pool, s.f.OrgID, CAPurposeTarget, ref, storePub)
	for i := range 2 {
		cert, err = s.sign("alice", pub)
		require.NoError(t, err)
		assert.Equal(t, storePub, checkCert(t, cert))
		assert.Equal(t, ssh.KeyAlgoECDSA256, cert.SignatureKey.Type())
		assert.Equal(t, before[1]+int64(i)+1, rig.st.Signs.Load(), "one store signature per certificate")
	}
	target, _, err := s.svc.CAKeys(ctx, s.f.OrgID)
	require.NoError(t, err)
	assert.Equal(t, []string{storePub}, target)

	t.Run("host CA rotating into the store", func(t *testing.T) {
		_, _, err := s.svc.CAKeys(ctx, s.f.OrgID) // creates the host CA
		require.NoError(t, err)
		ref, hostPub := rig.key(t, s.f.OrgID)
		storeNext(t, s.pool, s.f.OrgID, CAPurposeHost, ref, hostPub, "0 seconds")
		hc, gen, err := s.svc.SignHostCert(ctx, s.f.OrgID, newHostKey(t), []string{"db1"}, 7)
		require.NoError(t, err)
		assert.Equal(t, 2, gen, "the next key signs while rotating (P3)")
		assert.Equal(t, hostPub, sshca.AuthorizedKey(hc.SignatureKey))
	})
}

func TestSignBuiltinNoRegistryCall(t *testing.T) {
	s := newCLIStand(t)
	rig := newStoreRig(t)
	s.svc.cfg.KeyStores = rig.reg
	ctx := context.Background()
	org := seedOrg(t, s.pool, "Acme")
	alice := seedUser(t, s.pool, org, "alice", "member")
	before := rig.counts()

	p := s.asBearer(t, s.cliLogin(t, org, alice).AccessToken, "member")
	_, pub := newEd25519(t, "")
	_, err := s.svc.IssueUserCert(ctx, p, pub)
	require.NoError(t, err)
	_, _, err = s.svc.SignHostCert(ctx, org, pub, []string{"db1"}, 1)
	require.NoError(t, err)
	rotateCA(t, s.svc, s.pool, org, CAPurposeHost)
	_, _, err = s.svc.SignHostCert(ctx, org, pub, []string{"db1"}, 2)
	require.NoError(t, err)

	ts := newTargetStand(t, `{"host": "10.0.0.1", "login": "alice"}`)
	ts.svc.cfg.KeyStores = rig.reg
	_, err = ts.sign("alice", newHostKey(t))
	require.NoError(t, err)
	assert.Equal(t, before, rig.counts(), "built-in CAs never reach the key store")
}

// TestSignWithKeyStoreUnavailable: a CA in a store that fails, is not
// licensed or is not registered refuses to sign with Unavailable "key store
// unavailable" and no store detail; nothing falls back to a built-in key.
func TestSignWithKeyStoreUnavailable(t *testing.T) {
	s := newCLIStand(t)
	rig := newStoreRig(t)
	s.svc.cfg.KeyStores = rig.reg
	ctx := context.Background()
	org, other := seedOrg(t, s.pool, "Acme"), seedOrg(t, s.pool, "Other")
	alice := seedUser(t, s.pool, org, "alice", "member")
	p := s.asBearer(t, s.cliLogin(t, org, alice).AccessToken, "member")
	_, pub := newEd25519(t, "")
	_, err := s.svc.UserCA(ctx, org)
	require.NoError(t, err)
	ref, userPub := rig.key(t, org)
	storeCurrent(t, s.pool, org, CAPurposeUser, ref, userPub)
	cert, err := s.svc.IssueUserCert(ctx, p, pub)
	require.NoError(t, err, "positive control: the store signs")
	assert.Equal(t, userPub, checkCert(t, cert))
	_, _, err = s.svc.CAKeys(ctx, org)
	require.NoError(t, err)
	href, hostPub := rig.key(t, org)
	storeCurrent(t, s.pool, org, CAPurposeHost, href, hostPub)
	hc, _, err := s.svc.SignHostCert(ctx, org, pub, []string{"db1"}, 1)
	require.NoError(t, err, "positive control: the store signs")
	assert.Equal(t, hostPub, sshca.AuthorizedKey(hc.SignatureKey))

	ts := newTargetStand(t, `{"host": "10.0.0.1", "login": "alice"}`)
	ts.svc.cfg.KeyStores = rig.reg
	_, err = ts.sign("alice", pub)
	require.NoError(t, err)
	tref, targetPub := rig.key(t, ts.f.OrgID)
	storeCurrent(t, ts.pool, ts.f.OrgID, CAPurposeTarget, tref, targetPub)
	_, err = ts.sign("alice", pub)
	require.NoError(t, err, "positive control: the store signs")

	unavailable := func(t *testing.T, why string) {
		t.Helper()
		_, err := s.svc.IssueUserCert(ctx, p, pub)
		requireKeyStoreUnavailable(t, err, why)
		_, err = ts.sign("alice", pub)
		requireKeyStoreUnavailable(t, err, why)
		_, _, err = s.svc.SignHostCert(ctx, org, pub, []string{"db1"}, 1)
		requireKeyStoreUnavailable(t, err, why)
		_, _, err = s.svc.SignHostCert(ctx, other, pub, []string{"db1"}, 1)
		require.NoError(t, err, "a built-in CA of another organization still signs")
	}
	rig.st.Err = errStoreDetail
	unavailable(t, "store error")
	rig.st.Err = nil
	rig.enforce.Store(false)
	unavailable(t, "not licensed")
	rig.enforce.Store(true)
	s.svc.cfg.KeyStores, ts.svc.cfg.KeyStores = nil, nil
	s.svc.cas.Clear()
	ts.svc.cas.Clear()
	unavailable(t, "no registry")
	s.svc.cfg.KeyStores, ts.svc.cfg.KeyStores = keystore.NewRegistry(metrics.NewRegistry()), keystore.NewRegistry(metrics.NewRegistry())
	unavailable(t, "kind not registered")
}

// errStoreDetail is a store error whose text must not reach callers.
var errStoreDetail = errors.New("store detail 5ecret")

func requireKeyStoreUnavailable(t *testing.T, err error, why string) {
	t.Helper()
	require.ErrorIs(t, err, apperr.ErrUnavailable, why)
	assert.Contains(t, err.Error(), "key store unavailable", why)
	assert.NotContains(t, err.Error(), "5ecret", why)
	assert.NotContains(t, err.Error(), "test", why)
}
