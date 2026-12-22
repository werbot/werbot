package credential_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// TestCredentialSealedWithOrgKey: a credential is sealed with the key of its
// organization, one of the installation key still opens, and what cannot be
// opened is an error, never an empty credential.
func TestCredentialSealedWithOrgKey(t *testing.T) {
	e := setup(t)
	b := dbtest.Org(t, e.pool)
	res := map[uuid.UUID]uuid.UUID{e.org: e.res, b: dbtest.Resource(t, e.pool, b, "web-1", nil)}
	sealedTable{pool: e.pool, sys: e.sys, box: box(t, key(1)), a: e.org, b: b, table: "credential", cts: []string{"ciphertext"},
		write: func(svc *credential.Service, org uuid.UUID) error {
			return svc.Set(context.Background(), org, res[org], credential.SlotPrimary, connector.CredentialPassword, []byte("pw of "+org.String()))
		},
		read: func(svc *credential.Service, org uuid.UUID) (string, error) {
			sec, err := svc.Reveal(context.Background(), org, res[org], credential.SlotPrimary)
			if err != nil {
				assert.Zero(t, sec)
			}
			return string(sec.Value), err
		}}.check(t)
}

// ownerOf is a new owner of org.
func ownerOf(t *testing.T, pool *pgxpool.Pool, org uuid.UUID) principal.Principal {
	t.Helper()
	return principal.Principal{UserID: dbtest.User(t, pool, org, principal.RoleOwner), OrgID: org, Role: principal.RoleOwner}
}

// TestSecretStoreSealedWithOrgKey: the same for the auth secret of a store; an
// update without a secret keeps the stored value, whichever key sealed it.
func TestSecretStoreSealedWithOrgKey(t *testing.T) {
	e := storeSetup(t)
	pB := ownerOf(t, e.pool, dbtest.Org(t, e.pool))
	who := map[uuid.UUID]principal.Principal{e.f.OrgID: e.p, pB.OrgID: pB}
	pools := map[uuid.UUID]uuid.UUID{e.f.OrgID: e.f.GatewayID, pB.OrgID: dbtest.Gateway(t, e.pool, pB.OrgID, "gw")}
	ids := map[uuid.UUID]uuid.UUID{}
	input := func(org uuid.UUID) credential.SecretStoreInput {
		in := e.approle()
		in.PoolIDs = []uuid.UUID{pools[org]}
		return in
	}
	c := sealedTable{pool: e.pool, sys: e.sys, box: e.box, a: e.f.OrgID, b: pB.OrgID, table: "secret_store", cts: []string{"auth_secret_ciphertext"},
		write: func(svc *credential.Service, org uuid.UUID) error { // a store is made once, then updated
			if id, ok := ids[org]; ok {
				_, err := svc.UpdateSecretStore(context.Background(), who[org], id, input(org))
				return err
			}
			s, err := svc.CreateSecretStore(context.Background(), who[org], input(org))
			ids[org] = s.ID
			return err
		},
		read: func(svc *credential.Service, org uuid.UUID) (string, error) {
			return svc.StoreAuthSecret(context.Background(), org, pools[org], ids[org])
		}}
	c.check(t)

	c.legacy(t, c.a)
	old, oldID := c.stored(t, c.a)
	in := input(c.a)
	in.AuthSecret, in.Namespace = "", "team"
	_, err := newService(t, e.pool, e.box).UpdateSecretStore(e.ctx, e.p, ids[c.a], in)
	require.NoError(t, err)
	kept, keptID := c.stored(t, c.a)
	assert.Equal(t, old, kept, "whatever key sealed it, a kept secret is not touched")
	assert.Equal(t, oldID, keptID)
	c.reads(t, newService(t, e.pool, e.box), c.a)
}

// TestWorkloadCASealedWithOrgKey: the same for the key of the workload CA.
func TestWorkloadCASealedWithOrgKey(t *testing.T) {
	e := storeSetup(t)
	pB := ownerOf(t, e.pool, dbtest.Org(t, e.pool))
	who := map[uuid.UUID]principal.Principal{e.f.OrgID: e.p, pB.OrgID: pB}
	pools := map[uuid.UUID]uuid.UUID{e.f.OrgID: e.f.GatewayID, pB.OrgID: dbtest.Gateway(t, e.pool, pB.OrgID, "gw")}
	stores := map[uuid.UUID]uuid.UUID{}
	e.svc.License = grant(true, true)
	for org, p := range who {
		in := e.fake("cert", "cert") // no auth secret: only the CA is sealed
		in.PoolIDs = []uuid.UUID{pools[org]}
		s, err := e.svc.CreateSecretStore(context.Background(), p, in)
		require.NoError(t, err)
		stores[org] = s.ID
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	req := csr(t, k)
	sealedTable{pool: e.pool, sys: e.sys, box: e.box, a: e.f.OrgID, b: pB.OrgID, table: "workload_ca", cts: []string{"ciphertext"}, once: true,
		write: func(svc *credential.Service, org uuid.UUID) error {
			_, err := svc.WorkloadCA(context.Background(), who[org])
			return err
		},
		read: func(svc *credential.Service, org uuid.UUID) (string, error) {
			svc.License = grant(true, true)
			certPEM, _, err := svc.IssueWorkloadCert(context.Background(), org, pools[org], uuid.New(), stores[org], req, time.Now())
			if err != nil {
				return string(certPEM), err
			}
			ca, err := svc.WorkloadCA(context.Background(), who[org])
			require.NoError(t, err)
			require.NoError(t, parseCert(t, certPEM).CheckSignatureFrom(parseCert(t, ca)))
			return "", nil
		}}.check(t)
}

// TestWorkloadCAWithoutKey: a CA is not made when its key cannot be sealed.
func TestWorkloadCAWithoutKey(t *testing.T) {
	e := storeSetup(t)
	_, _, err := orgKeys(t, e.pool, e.box).Seal(t.Context(), e.f.OrgID, nil)
	require.NoError(t, err)
	got, err := newService(t, e.pool, box(t, key(200))).WorkloadCA(e.ctx, e.p)
	refused(t, string(got), err, secretbox.ErrUnknownKey)
	assert.Zero(t, e.count(t, "SELECT count(*) FROM workload_ca"))
	assert.Zero(t, e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'workload_ca.create'"))
	_, err = e.svc.WorkloadCA(e.ctx, e.p)
	require.NoError(t, err, "control: with the key it is")
}

// TestReplaceSealsWithOrgKey: Replace seals in the transaction of the module
// without a second connection of its pool, also when it makes the first key of
// the organization; the key stays when the module rolls back, the value does not.
func TestReplaceSealsWithOrgKey(t *testing.T) {
	e, _, gw := poolEnv(t)
	c := sealedTable{pool: e.pool, sys: e.sys, box: box(t, key(1)), a: e.org, table: "credential", cts: []string{"ciphertext"}}
	c.legacy(t, e.org)
	c.takeKey(t, e.org) // an organization of v1.2.0 has none
	b := dbtest.Org(t, e.pool)
	cfg := e.pool.Config()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(one.Close)
	svc := newService(t, one, c.box)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	replace := func(svc *credential.Service, end error) error {
		info, err := svc.Info(ctx, e.org, gw, e.res, credential.SlotPrimary)
		require.NoError(t, err)
		return dbx.InOrg(ctx, one, e.org, uuid.Nil, func(tx pgx.Tx) error {
			if err := svc.Replace(ctx, tx, e.org, gw, e.res, credential.SlotPrimary, []byte("new-pw"), info.Version); err != nil {
				return err
			}
			return end
		})
	}
	value := func() string {
		sec, err := svc.Reveal(ctx, e.org, e.res, credential.SlotPrimary)
		require.NoError(t, err)
		return string(sec.Value)
	}

	before := c.row(t, "credential", e.org)
	require.ErrorIs(t, replace(svc, context.Canceled), context.Canceled)
	assert.Equal(t, before, c.row(t, "credential", e.org))
	assert.Equal(t, "old-pw", value())
	made := c.row(t, "org_key", e.org)
	assert.NotEmpty(t, made)

	refused(t, "", replace(newService(t, one, box(t, key(200))), nil), secretbox.ErrUnknownKey)
	assert.Equal(t, before, c.row(t, "credential", e.org))

	require.NoError(t, replace(svc, nil))
	assert.Equal(t, "new-pw", value())
	_, keyID := c.stored(t, e.org)
	assert.Contains(t, keyID, "org:")
	assert.Equal(t, made, c.row(t, "org_key", e.org))
	assert.Empty(t, c.row(t, "org_key", b))
}

// TestCredentialDatabaseStalls: while the database does not give the key, a
// credential is unavailable, not refused, and nothing is stored; a server with
// the key cached goes on.
func TestCredentialDatabaseStalls(t *testing.T) {
	e := setup(t)
	cached := newService(t, e.pool, box(t, key(1)))
	set := func(svc *credential.Service) error {
		return svc.Set(e.ctx, e.org, e.res, credential.SlotPrimary, connector.CredentialPassword, []byte("pw"))
	}
	require.NoError(t, set(cached))
	_, before := e.keyID(t)
	unlock := lockKeys(t, e.sys)

	cold := newService(t, e.pool, box(t, key(1)))
	sec, err := cold.Reveal(e.ctx, e.org, e.res, credential.SlotPrimary)
	require.ErrorIs(t, err, apperr.ErrUnavailable)
	require.NotErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.Zero(t, sec)
	require.ErrorIs(t, set(cold), apperr.ErrUnavailable)
	_, after := e.keyID(t)
	assert.Equal(t, before, after)
	_, err = cached.Reveal(e.ctx, e.org, e.res, credential.SlotPrimary)
	require.NoError(t, err)

	unlock()
	_, err = cold.Reveal(e.ctx, e.org, e.res, credential.SlotPrimary)
	require.NoError(t, err)
}
