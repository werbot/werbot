package identity

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// caRow is the key material of org's CA of purpose: which columns are set.
func caRow(t *testing.T, pool *pgxpool.Pool, org uuid.UUID, purpose string) string {
	t.Helper()
	var row string
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT concat_ws(' ', generation, rotation_state,
		'ciphertext=' || (ciphertext IS NOT NULL), 'key_store=' || coalesce(key_store, '-'), 'key_ref=' || (key_ref IS NOT NULL),
		'next_ciphertext=' || (next_ciphertext IS NOT NULL), 'next_key_store=' || coalesce(next_key_store, '-'),
		'next_key_ref=' || (next_key_ref IS NOT NULL), coalesce(next_public_key, '-'))
		FROM org_ca WHERE org_id = $1 AND purpose = $2`, org, purpose).Scan(&row))
	return row
}

func TestStartRotationIntoKeyStore(t *testing.T) {
	svc, pool, f := rotationStand(t)
	svc.cfg.KeyStores = newStoreRig(t).reg
	ctx := context.Background()
	owner := f.Principal(f.OwnerID)
	_, host, err := svc.CAKeys(ctx, f.OrgID)
	require.NoError(t, err)

	ca, err := svc.StartRotation(ctx, owner, CAPurposeHost, "test")
	require.NoError(t, err)
	assert.Equal(t, "rotating", ca.RotationState)
	assert.Empty(t, ca.KeyStore)
	assert.Equal(t, "test", ca.NextKeyStore)
	assert.True(t, strings.HasPrefix(ca.NextPublicKey, "ecdsa-sha2-nistp256 "), ca.NextPublicKey)
	assert.Equal(t, "1 rotating ciphertext=true key_store=- key_ref=false next_ciphertext=false next_key_store=test next_key_ref=true "+
		ca.NextPublicKey, caRow(t, pool, f.OrgID, CAPurposeHost))
	keys, err := svc.HostCAPublicKeys(ctx, f.OrgID)
	require.NoError(t, err)
	assert.Equal(t, []string{host[0], ca.NextPublicKey}, keys)

	cert, gen, err := svc.SignHostCert(ctx, f.OrgID, newHostKey(t), []string{"db1"}, 1)
	require.NoError(t, err)
	assert.Equal(t, 2, gen)
	require.NoError(t, (&ssh.CertChecker{}).CheckCert("db1", cert))
	assert.Equal(t, ca.NextPublicKey, sshca.AuthorizedKey(cert.SignatureKey), "the next key in the store signs")
	_, tgt, data := lastAudit(t, pool, f.OrgID, "ca.rotation.start")
	assert.Equal(t, "org_ca:host", tgt)
	assert.JSONEq(t, `{"purpose": "host", "generation": 1, "key_store": "test"}`, data)

	next, err := svc.StartRotation(ctx, owner, CAPurposeTarget, "test")
	require.NoError(t, err)
	done, err := svc.FinishRotation(ctx, owner, CAPurposeTarget, true)
	require.NoError(t, err)
	assert.Equal(t, CA{Purpose: CAPurposeTarget, Generation: 2, PublicKey: next.NextPublicKey, RotationState: "standby", KeyStore: "test"}, done)
	assert.Equal(t, "2 standby ciphertext=false key_store=test key_ref=true next_ciphertext=false next_key_store=- next_key_ref=false -",
		caRow(t, pool, f.OrgID, CAPurposeTarget))
	target, _, err := svc.CAKeys(ctx, f.OrgID)
	require.NoError(t, err)
	assert.Equal(t, []string{next.NextPublicKey}, target)
	_, _, data = lastAudit(t, pool, f.OrgID, "ca.rotation.finish")
	assert.JSONEq(t, `{"purpose": "target", "generation": 2, "force": true, "hosts_pending": 0, "key_store": "test"}`, data)
}

func TestRotateBackToBuiltin(t *testing.T) {
	svc, pool, f := rotationStand(t)
	svc.cfg.KeyStores = newStoreRig(t).reg
	ctx := context.Background()
	owner := f.Principal(f.OwnerID)
	_, err := svc.StartRotation(ctx, owner, CAPurposeTarget, "test")
	require.NoError(t, err)
	_, err = svc.FinishRotation(ctx, owner, CAPurposeTarget, true)
	require.NoError(t, err)

	back, err := svc.StartRotation(ctx, owner, CAPurposeTarget, "")
	require.NoError(t, err)
	assert.Equal(t, "test", back.KeyStore)
	assert.Empty(t, back.NextKeyStore)
	assert.True(t, strings.HasPrefix(back.NextPublicKey, "ssh-ed25519 "), back.NextPublicKey)
	_, _, data := lastAudit(t, pool, f.OrgID, "ca.rotation.start")
	assert.JSONEq(t, `{"purpose": "target", "generation": 2}`, data, "a built-in key names no key store")

	done, err := svc.FinishRotation(ctx, owner, CAPurposeTarget, true)
	require.NoError(t, err)
	assert.Empty(t, done.KeyStore)
	assert.Equal(t, back.NextPublicKey, done.PublicKey)
	assert.Equal(t, "3 standby ciphertext=true key_store=- key_ref=false next_ciphertext=false next_key_store=- next_key_ref=false -",
		caRow(t, pool, f.OrgID, CAPurposeTarget))
	var ct []byte
	var keyID string
	require.NoError(t, pool.QueryRow(ctx, "SELECT ciphertext, key_id FROM org_ca WHERE org_id = $1 AND purpose = 'target'", f.OrgID).Scan(&ct, &keyID))
	seed, err := svc.cfg.Keys.Open(ctx, f.OrgID, ct, keyID)
	require.NoError(t, err)
	require.Len(t, seed, ed25519.SeedSize)
	sealed, err := ssh.NewPublicKey(ed25519.NewKeyFromSeed(seed).Public())
	require.NoError(t, err)
	assert.Equal(t, done.PublicKey, sshca.AuthorizedKey(sealed), "the built-in key is the sealed ed25519 seed")
}

// TestStartRotationKeyStoreErrors: a rotation into a key store is refused
// before any state change on every error class, and a rotating CA is
// refused without a store call.
func TestStartRotationKeyStoreErrors(t *testing.T) {
	svc, pool, f := rotationStand(t)
	rig := newStoreRig(t)
	ctx := context.Background()
	owner := f.Principal(f.OwnerID)
	_, _, err := svc.CAKeys(ctx, f.OrgID)
	require.NoError(t, err)
	standby := caRow(t, pool, f.OrgID, CAPurposeHost)
	refused := func(t *testing.T, keyStore string, kind error, msg string) {
		t.Helper()
		_, err := svc.StartRotation(ctx, owner, CAPurposeHost, keyStore)
		require.ErrorIs(t, err, kind)
		assert.EqualError(t, err, msg)
		assert.Equal(t, standby, caRow(t, pool, f.OrgID, CAPurposeHost), "a refused start changes nothing")
	}

	refused(t, "test", apperr.ErrInvalidArgument, `unknown key store "test": invalid argument`) // no registry
	svc.cfg.KeyStores = rig.reg
	_, err = svc.StartRotation(ctx, owner, CAPurposeTarget, "test")
	require.NoError(t, err, "positive control: the store makes the key")
	refused(t, "nope", apperr.ErrInvalidArgument, `unknown key store "nope": invalid argument`)
	rig.enforce.Store(false)
	refused(t, "test", apperr.ErrPermissionDenied, "feature not licensed: permission denied")
	rig.enforce.Store(true)
	rig.st.Mismatch = true
	refused(t, "test", apperr.ErrInvalidArgument, "key store self-check failed: invalid argument")
	rig.st.Mismatch = false
	rig.st.Err = errStoreDetail
	refused(t, "test", apperr.ErrUnavailable, "key store unavailable: unavailable")
	rig.st.Err = nil

	rig.expired.Store(true)
	refused(t, "test", apperr.ErrFailedPrecondition, "license expired: failed precondition")
	_, err = svc.StartRotation(ctx, owner, CAPurposeHost, "")
	require.NoError(t, err, "a built-in rotation needs no grant")
	_, err = svc.FinishRotation(ctx, owner, CAPurposeTarget, true)
	require.NoError(t, err, "finishing needs no grant")
	rig.expired.Store(false)

	rotating := caRow(t, pool, f.OrgID, CAPurposeHost)
	calls := rig.counts()
	_, err = svc.StartRotation(ctx, owner, CAPurposeHost, "test")
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.EqualError(t, err, "rotation already in progress: failed precondition")
	assert.Equal(t, calls, rig.counts(), "a rotating CA is refused before the store is called")
	assert.Equal(t, rotating, caRow(t, pool, f.OrgID, CAPurposeHost))
}

// TestOrphanedKeyStoreKey: a store key made for a rotation that another
// replica started meanwhile is logged as orphaned and never used.
func TestOrphanedKeyStoreKey(t *testing.T) {
	svc, pool, f := rotationStand(t)
	rig := newStoreRig(t)
	svc.cfg.KeyStores = rig.reg
	var log bytes.Buffer
	svc.cfg.Logger = slog.New(slog.NewTextHandler(&log, nil))
	ctx := context.Background()
	owner := f.Principal(f.OwnerID)
	owner.InstanceAdmin = true // rotates the AS key too
	setInstanceAdmin(t, pool, f.OwnerID, true)
	_, host, err := svc.CAKeys(ctx, f.OrgID)
	require.NoError(t, err)
	_, err = svc.StartRotation(ctx, owner, CAPurposeTarget, "test")
	require.NoError(t, err)
	assert.NotContains(t, log.String(), "orphaned", "positive control: a rotation that commits orphans nothing")

	rig.st.Delay = 200 * time.Millisecond // the self-check signature of the new key
	// raced starts a rotation of purpose into the store and runs rival, a
	// rotation of another replica, while the store checks the new key.
	raced := func(purpose string, rival func()) error {
		resolves := rig.st.Resolves.Load()
		done := make(chan error, 1)
		go func() {
			_, err := svc.StartRotation(ctx, owner, purpose, "test")
			done <- err
		}()
		require.Eventually(t, func() bool { return rig.st.Resolves.Load() > resolves }, 5*time.Second, 5*time.Millisecond)
		rival()
		return <-done
	}
	var next string
	err = raced(CAPurposeHost, func() { next = rotateCA(t, svc, pool, f.OrgID, CAPurposeHost) })
	require.EqualError(t, err, "rotation already in progress: failed precondition")
	assert.Contains(t, log.String(), `msg="orphaned key store key" kind=test ref=`)
	keys, err := svc.HostCAPublicKeys(ctx, f.OrgID)
	require.NoError(t, err)
	assert.Equal(t, []string{host[0], next}, keys, "the orphaned key is not used")

	require.NoError(t, oauth.EnsureSigningKey(ctx, svc.pool, svc.cfg.Box))
	err = raced(CAPurposeOAuth, func() {
		_, err := svc.StartRotation(ctx, owner, CAPurposeOAuth, "") // built in: no store call
		require.NoError(t, err)
	})
	require.EqualError(t, err, "rotation already in progress: failed precondition")
	assert.Equal(t, 2, strings.Count(log.String(), `msg="orphaned key store key" kind=test ref=`), "the AS key's orphan too")
	as, err := oauth.ReadState(ctx, svc.pool)
	require.NoError(t, err)
	assert.Empty(t, as.NextKeyStore, "the orphaned AS key is not used")
}

// TestSigningKeyNeedsActiveOrg: the key store of an organization that is deleted at the
// same moment does not get the key that signs for the installation: the start of the
// rotation waits for the deletion and is refused. A built-in key belongs to no
// organization.
func TestSigningKeyNeedsActiveOrg(t *testing.T) {
	svc, pool, f := rotationStand(t)
	svc.cfg.KeyStores = newStoreRig(t).reg
	ctx := context.Background()
	owner := f.Principal(f.OwnerID)
	owner.InstanceAdmin = true
	setInstanceAdmin(t, pool, f.OwnerID, true)
	require.NoError(t, oauth.EnsureSigningKey(ctx, svc.pool, svc.cfg.Box))
	start := func(keyStore string) func() error {
		return func() error { _, err := svc.StartRotation(ctx, owner, CAPurposeOAuth, keyStore); return err }
	}
	err := lockedDuring(t, pool, start("test"), "", lock(`UPDATE organization SET state = 'pending_deletion', purge_after = now() WHERE id = $1`, f.OrgID), nothing)
	require.ErrorIs(t, err, orgstate.ErrPendingDeletion)
	assert.Zero(t, count(t, pool, "SELECT count(*) FROM oauth_signing_key WHERE org_id IS NOT NULL OR rotation_state = 'rotating'"))
	require.NoError(t, start("")())
}
