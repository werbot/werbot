package credential_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

const appRef = "vault://main/secret/app#password"

func TestSetRef(t *testing.T) {
	e := storeSetup(t)
	_, err := e.svc.CreateSecretStore(e.ctx, e.p, e.approle())
	require.NoError(t, err)
	res := e.f.ResourceID
	require.NoError(t, e.svc.SetRef(e.ctx, e.f.OrgID, res, credential.SlotPrimary, connector.CredentialPassword, appRef))

	got, err := e.svc.Reveal(e.ctx, e.f.OrgID, res, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Equal(t, credential.Secret{Kind: connector.CredentialPassword, Ref: appRef, Version: got.Version}, got)
	refs, err := e.svc.Refs(e.ctx, e.f.OrgID, []uuid.UUID{res, uuid.New()})
	require.NoError(t, err)
	assert.Equal(t, map[uuid.UUID]map[string]string{res: {credential.SlotPrimary: appRef}}, refs)

	require.NoError(t, e.svc.Set(e.ctx, e.f.OrgID, res, credential.SlotPrimary, connector.CredentialPassword, []byte("pw")))
	got, err = e.svc.Reveal(e.ctx, e.f.OrgID, res, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Empty(t, got.Ref, "a value replaces the ref")
	assert.Equal(t, "pw", string(got.Value))
	refs, err = e.svc.Refs(e.ctx, e.f.OrgID, []uuid.UUID{res})
	require.NoError(t, err)
	assert.Empty(t, refs)

	require.NoError(t, e.svc.SetRef(e.ctx, e.f.OrgID, res, credential.SlotPrimary, connector.CredentialPassword, appRef+"?version=3"))
	var ciphertext []byte
	var keyID *string
	require.NoError(t, e.pool.QueryRow(context.Background(),
		"SELECT ciphertext, key_id FROM credential WHERE resource_id = $1 AND slot = 'primary'", res).Scan(&ciphertext, &keyID))
	assert.Nil(t, ciphertext, "a ref replaces the value")
	assert.Nil(t, keyID)

	otherPool := dbtest.Resource(t, e.pool, e.f.OrgID, "db", nil)
	_, err = e.pool.Exec(context.Background(), "UPDATE resource SET gateway_id = $1 WHERE id = $2", e.f.OtherGatewayID, otherPool)
	require.NoError(t, err)
	noPool := dbtest.Resource(t, e.pool, e.f.OrgID, "nopool", nil)
	kv1 := e.jwt("kv1")
	kv1.KVMounts = map[string]int{"kv": 1}
	_, err = e.svc.CreateSecretStore(e.ctx, e.p, kv1)
	require.NoError(t, err)
	orgB := dbtest.Org(t, e.pool)
	dbtest.SecretStore(t, e.pool, orgB, "only-b", e.f.GatewayID)

	for name, c := range map[string]struct {
		org, res uuid.UUID
		kind     connector.CredentialKind
		ref      string
		want     error
	}{
		"unknown store":      {e.f.OrgID, res, connector.CredentialPassword, "vault://nope/secret/app#k", credential.ErrStoreNotFound},
		"store of other org": {e.f.OrgID, res, connector.CredentialPassword, "vault://only-b/secret/app#k", credential.ErrStoreNotFound},
		"pool not offered":   {e.f.OrgID, otherPool, connector.CredentialPassword, appRef, credential.ErrStoreNotForPool},
		"resource no pool":   {e.f.OrgID, noPool, connector.CredentialPassword, appRef, credential.ErrStoreNotForPool},
		"version on kv v1":   {e.f.OrgID, res, connector.CredentialPassword, "vault://kv1/kv/a#k?version=2", apperr.ErrInvalidArgument},
		"ssh_ca":             {e.f.OrgID, res, connector.CredentialSSHCA, appRef, apperr.ErrInvalidArgument},
		"unknown kind":       {e.f.OrgID, res, "magic", appRef, apperr.ErrInvalidArgument},
		"bad ref":            {e.f.OrgID, res, connector.CredentialPassword, "vault://main/secret#k", apperr.ErrInvalidArgument},
		"not a ref":          {e.f.OrgID, res, connector.CredentialPassword, "s3cr3t", apperr.ErrInvalidArgument},
		"resource other org": {orgB, res, connector.CredentialPassword, appRef, apperr.ErrNotFound},
		"resource unknown":   {e.f.OrgID, uuid.New(), connector.CredentialPassword, appRef, apperr.ErrNotFound},
	} {
		err := e.svc.SetRef(e.ctx, c.org, c.res, credential.SlotPrimary, c.kind, c.ref)
		assert.ErrorIs(t, err, c.want, name)
	}
	require.NoError(t, e.svc.SetRef(e.ctx, e.f.OrgID, res, credential.SlotPrimary, connector.CredentialPassword, "vault://kv1/kv/a#k"),
		"kv v1 without a version")
	assert.ErrorIs(t, e.svc.SetRef(e.ctx, e.f.OrgID, res, "other", connector.CredentialPassword, appRef), apperr.ErrInvalidArgument)
	got, err = e.svc.Reveal(e.ctx, e.f.OrgID, res, credential.SlotPrimary)
	require.NoError(t, err)
	assert.Equal(t, "vault://kv1/kv/a#k", got.Ref, "refused refs change nothing")
}

// TestSetRefRefusesServerSideKinds: kinds the server reveals itself never
// take a reference (Ruling G5).
func TestSetRefRefusesServerSideKinds(t *testing.T) {
	e := storeSetup(t)
	_, err := e.svc.CreateSecretStore(e.ctx, e.p, e.approle())
	require.NoError(t, err)
	for _, kind := range []connector.CredentialKind{connector.CredentialSSHCA, connector.CredentialOAuthClientSecret} {
		err := e.svc.SetRef(e.ctx, e.f.OrgID, e.f.ResourceID, credential.SlotPrimary, kind, appRef)
		assert.ErrorIs(t, err, apperr.ErrInvalidArgument, kind)
		assert.ErrorContains(t, err, `credential kind "`+string(kind)+`" cannot be a reference`)
	}
	for _, kind := range []connector.CredentialKind{connector.CredentialPassword, connector.CredentialPrivateKey,
		connector.CredentialClientCert, connector.CredentialAPIKey, connector.CredentialHeaders} {
		assert.NoError(t, e.svc.SetRef(e.ctx, e.f.OrgID, e.f.ResourceID, credential.SlotPrimary, kind, appRef), kind)
	}
}

// TestSetRefAgentSlot: a ref in the agent_readonly slot marks the check
// pending and audits credential.set with the ref (Ruling G6).
func TestSetRefAgentSlot(t *testing.T) {
	e := storeSetup(t)
	_, err := e.svc.CreateSecretStore(e.ctx, e.p, e.approle())
	require.NoError(t, err)
	ctx := context.Background()
	_, err = e.pool.Exec(ctx, "UPDATE resource SET agent_readonly_status = 'has_write', agent_readonly_detail = 'old' WHERE id = $1", e.f.ResourceID)
	require.NoError(t, err)

	require.NoError(t, e.svc.SetRef(e.ctx, e.f.OrgID, e.f.ResourceID, credential.SlotAgentReadonly, connector.CredentialPassword, appRef))
	var status, detail string
	require.NoError(t, e.pool.QueryRow(ctx, "SELECT agent_readonly_status, agent_readonly_detail FROM resource WHERE id = $1",
		e.f.ResourceID).Scan(&status, &detail))
	assert.Equal(t, "pending", status)
	assert.Empty(t, detail)

	var data map[string]any
	require.NoError(t, e.pool.QueryRow(ctx, "SELECT data FROM audit_event WHERE action = 'credential.set' AND target_id = $1",
		e.f.ResourceID.String()).Scan(&data))
	assert.Equal(t, map[string]any{"resource_id": e.f.ResourceID.String(), "slot": credential.SlotAgentReadonly,
		"kind": "password", "ref": appRef}, data)

	got, err := e.svc.Reveal(e.ctx, e.f.OrgID, e.f.ResourceID, credential.SlotAgentReadonly)
	require.NoError(t, err)
	assert.Equal(t, appRef, got.Ref)
	_, err = e.svc.Reveal(e.ctx, e.f.OrgID, e.f.ResourceID, credential.SlotPrimary)
	assert.ErrorIs(t, err, apperr.ErrNotFound, "slots stay independent")
}

// TestRefsOrgFilter: Refs never returns rows of another organization, even
// for its resource ids.
func TestRefsOrgFilter(t *testing.T) {
	e := storeSetup(t)
	_, err := e.svc.CreateSecretStore(e.ctx, e.p, e.approle())
	require.NoError(t, err)
	require.NoError(t, e.svc.SetRef(e.ctx, e.f.OrgID, e.f.ResourceID, credential.SlotPrimary, connector.CredentialPassword, appRef))
	require.NoError(t, e.svc.SetRef(e.ctx, e.f.OrgID, e.f.ResourceID, credential.SlotAgentReadonly, connector.CredentialPassword, appRef+"?version=1"))
	plain := dbtest.Resource(t, e.pool, e.f.OrgID, "plain", nil)
	require.NoError(t, e.svc.Set(e.ctx, e.f.OrgID, plain, credential.SlotPrimary, connector.CredentialPassword, []byte("pw")))

	refs, err := e.svc.Refs(e.ctx, e.f.OrgID, []uuid.UUID{e.f.ResourceID, plain})
	require.NoError(t, err)
	assert.Equal(t, map[uuid.UUID]map[string]string{e.f.ResourceID: {
		credential.SlotPrimary: appRef, credential.SlotAgentReadonly: appRef + "?version=1"}}, refs)

	orgB := dbtest.Org(t, e.pool)
	refs, err = e.svc.Refs(e.ctx, orgB, []uuid.UUID{e.f.ResourceID, plain})
	require.NoError(t, err)
	assert.Empty(t, refs)
}

// TestRevealNoValue: a credential holding neither a value nor a ref (an
// ssh_ca row) reveals as not found (Ruling C7).
func TestRevealNoValue(t *testing.T) {
	e := storeSetup(t)
	_, err := e.pool.Exec(context.Background(),
		"INSERT INTO credential (org_id, resource_id, kind, slot) VALUES ($1, $2, 'ssh_ca', 'primary')", e.f.OrgID, e.f.ResourceID)
	require.NoError(t, err)
	_, err = e.svc.Reveal(e.ctx, e.f.OrgID, e.f.ResourceID, credential.SlotPrimary)
	assert.ErrorIs(t, err, apperr.ErrNotFound)
}
