package app

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/keystore"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk"
)

// TestStorageHooksFollowOrgPlan: the storage hooks of the modules follow the
// plan of the organization that owns the sink, store, key or recording. A and B
// start with every feature; then the plan of B loses them.
func TestStorageHooksFollowOrgPlan(t *testing.T) {
	r := newStorageRig(t)
	ctx, a, b := t.Context(), r.a.Principal(r.a.AdminID), r.b.Principal(r.b.AdminID)
	r.work(t)
	allowed := func(t *testing.T, org uuid.UUID, ok bool) {
		t.Helper()
		if ok {
			r.plan(org, storageFeatures...)
		} else {
			r.plan(org)
		}
	}

	t.Run("audit_sink", func(t *testing.T) {
		in := audit.Sink{Name: "siem", Kind: "plan_siem", Format: "native", Categories: []string{"audit"}, ConfigJSON: json.RawMessage(`{}`), Enabled: true}
		sinkA, _, err := r.d.Sinks.Create(ctx, a, in, "")
		require.NoError(t, err)
		sinkB, _, err := r.d.Sinks.Create(ctx, b, in, "")
		require.NoError(t, err, "positive control: B has siem")
		cursor := func() (at [2]string) {
			require.NoError(t, r.sys.QueryRow(ctx, "SELECT cursor_xid::text, cursor_id::text FROM audit_sink WHERE id = $1", sinkB.ID).Scan(&at[0], &at[1]))
			return at
		}
		before := cursor()

		allowed(t, r.b.OrgID, false)
		in.Name = "more"
		_, _, err = r.d.Sinks.Create(ctx, b, in, "")
		require.ErrorIs(t, err, apperr.ErrPermissionDenied)
		insert := func(org, sink uuid.UUID) {
			_, err := r.d.Jobs.Insert(ctx, export.ExportArgs{Org: org, SinkID: sink}, nil)
			require.NoError(t, err)
		}
		insert(r.a.OrgID, sinkA.ID)
		insert(r.b.OrgID, sinkB.ID)
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			var text *string
			require.NoError(c, r.sys.QueryRow(ctx, "SELECT last_error FROM audit_sink WHERE id = $1", sinkB.ID).Scan(&text))
			require.NotNil(c, text)
			assert.Equal(c, "feature not licensed", *text)
			assert.Positive(c, r.mod.count(r.mod.delivered, sinkA.ID), "A delivers")
		}, 20*time.Second, 50*time.Millisecond)
		assert.Zero(t, r.mod.count(r.mod.delivered, sinkB.ID))
		assert.Equal(t, before, cursor(), "the sink of B keeps its position")
		allowed(t, r.b.OrgID, true)
	})

	t.Run("secret_store", func(t *testing.T) {
		create := func(p principal.Principal, f dbtest.Fixture, name string) (credential.SecretStore, error) {
			return r.d.Credential.CreateSecretStore(principal.With(ctx, p), p, credential.SecretStoreInput{Kind: "fake_sm", Name: name,
				Address: "https://fake.example", AuthMethod: "cert", PoolIDs: []uuid.UUID{f.GatewayID}})
		}
		stored, err := create(b, r.b, "main")
		require.NoError(t, err, "positive control: B has cloud_secrets")
		allowed(t, r.b.OrgID, false)
		_, err = create(b, r.b, "more")
		require.ErrorIs(t, err, credential.ErrNotLicensed)
		_, err = create(a, r.a, "main")
		require.NoError(t, err, "A")
		require.NoError(t, r.d.Credential.DeleteSecretStore(principal.With(ctx, b), b, stored.ID), "B may delete")
		allowed(t, r.b.OrgID, true)
	})

	t.Run("key_store", func(t *testing.T) {
		pub, err := ssh.NewPublicKey(testLicensePub)
		require.NoError(t, err)
		sign := func(org uuid.UUID) error {
			_, _, err := r.d.Identity.SignHostCert(ctx, org, pub, []string{"db1"}, 1)
			return err
		}
		for _, f := range []dbtest.Fixture{r.a, r.b} {
			_, err := r.d.Identity.StartRotation(ctx, f.Principal(f.OwnerID), identity.CAPurposeHost, "test")
			require.NoError(t, err)
			require.NoError(t, sign(f.OrgID), "positive control: the plan has kms")
		}
		allowed(t, r.b.OrgID, false)
		calls := [2]int64{r.mod.keys.Resolves.Load(), r.mod.keys.Signs.Load()}
		err = sign(r.b.OrgID)
		require.ErrorIs(t, err, apperr.ErrUnavailable)
		require.EqualError(t, err, "key store unavailable: unavailable")
		assert.Equal(t, calls, [2]int64{r.mod.keys.Resolves.Load(), r.mod.keys.Signs.Load()}, "no store call")
		require.NoError(t, sign(r.a.OrgID), "A")
		allowed(t, r.b.OrgID, true)
	})

	t.Run("recording_lock", func(t *testing.T) {
		lock := func(f dbtest.Fixture, id uuid.UUID) {
			r.job(t, session.RecordingLockArgs{OrgID: f.OrgID, SessionID: id})
		}
		until := func(id uuid.UUID) (at *time.Time) {
			require.NoError(t, r.sys.QueryRow(ctx, "SELECT retain_until FROM recording WHERE session_id = $1", id).Scan(&at))
			return at
		}
		locked := r.recording(t, r.b)
		lock(r.b, locked)
		require.NotNil(t, until(locked), "positive control: B has worm")

		allowed(t, r.b.OrgID, false)
		inA, held, free := r.recording(t, r.a), r.recording(t, r.b), r.recording(t, r.b)
		lock(r.a, inA)
		lock(r.b, held)
		assert.Equal(t, 1, r.mod.count(r.mod.finished, inA))
		require.NotNil(t, until(inA), "A")
		assert.Zero(t, r.mod.count(r.mod.finished, held), "OnFinish is not called for B")
		assert.Nil(t, until(held))

		r.mod.mu.Lock()
		r.mod.held[held] = true
		r.mod.mu.Unlock()
		_, err := r.sys.Exec(ctx, "UPDATE org_setting SET recording_retention = '1 day' WHERE org_id = $1", r.b.OrgID)
		require.NoError(t, err)
		r.job(t, session.RecordingRetentionArgs{})
		left := map[uuid.UUID]bool{}
		for _, id := range []uuid.UUID{locked, held, free} {
			var ok bool
			require.NoError(t, r.sys.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM recording WHERE session_id = $1)", id).Scan(&ok))
			left[id] = ok
		}
		assert.Equal(t, map[uuid.UUID]bool{locked: true, held: true, free: false}, left, "a lock and a hold of B outlive its plan")
		assert.Positive(t, r.mod.count(r.mod.asked, held), "the hold of B is asked")
	})
}

// TestOAuthKeyFollowsLicense: the key of the authorization server is in the
// key store of B. It is made, rotated and signs by the license, whatever the
// plan of B; without kms in the license it does not sign.
func TestOAuthKeyFollowsLicense(t *testing.T) {
	r := newStorageRig(t)
	ctx := t.Context()
	require.NoError(t, oauth.EnsureSigningKey(ctx, r.pool, r.d.Box))
	admin := r.b.Principal(r.b.OwnerID)
	admin.InstanceAdmin = true
	_, err := r.sys.Exec(ctx, "UPDATE users SET instance_admin = true WHERE id = $1", admin.UserID)
	require.NoError(t, err)
	r.plan(r.b.OrgID)
	_, err = r.d.Identity.StartRotation(ctx, admin, identity.CAPurposeTarget, "test")
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "control: B itself has no key store")
	for range 2 { // into the store, then to another key there
		_, err = r.d.Identity.StartRotation(ctx, admin, identity.CAPurposeOAuth, "test")
		require.NoError(t, err)
		_, err = r.d.Identity.FinishRotation(ctx, admin, identity.CAPurposeOAuth, true)
		require.NoError(t, err)
	}
	keys, err := oauth.LoadKeys(ctx, r.pool, r.d.Box, r.d.registries.KeyStores)
	require.NoError(t, err)
	signs := r.mod.keys.Signs.Load()
	_, err = keys.SignJWT(map[string]any{"sub": "s"})
	require.NoError(t, err)
	assert.Equal(t, signs+1, r.mod.keys.Signs.Load(), "the store signs")

	r.license(t, sdk.FeatureSIEM)
	r.plan(r.b.OrgID, storageFeatures...)
	_, err = keys.SignJWT(map[string]any{"sub": "s"})
	require.ErrorIs(t, err, keystore.ErrUnavailable)
	assert.Equal(t, signs+1, r.mod.keys.Signs.Load(), "no store call")
	_, err = r.d.Identity.StartRotation(ctx, admin, identity.CAPurposeOAuth, "test")
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
}
