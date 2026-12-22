package credential

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/credential/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk/secrets"
)

// WorkloadJWTTTL is the lifetime of a workload JWT.
const WorkloadJWTTTL = 5 * time.Minute

// defaultAudience is the aud of a workload JWT without auth_config.audience.
const defaultAudience = "vault"

var (
	errNoAuthSecret  = fmt.Errorf("secret store has no auth secret: %w", apperr.ErrFailedPrecondition)
	errWrongMaterial = fmt.Errorf("secret store does not log in with this material: %w", apperr.ErrFailedPrecondition)
)

// SnapshotStore is a store offered to a pool, with the resources of that
// pool holding a ref to it, ascending. It carries no secret.
type SnapshotStore struct {
	secrets.Store
	ResourceIDs []uuid.UUID
}

// SnapshotStores returns the stores of orgID offered to poolID, by name; a
// store without pools is offered to none.
func (s *Service) SnapshotStores(ctx context.Context, orgID, poolID uuid.UUID) ([]SnapshotStore, error) {
	var rows []dbq.ListPoolSecretStoresRow
	err := s.tx(ctx, orgID, func(st *dbq.Queries, _ pgx.Tx) (err error) {
		rows, err = st.ListPoolSecretStores(ctx, dbq.ListPoolSecretStoresParams{OrgID: orgID, PoolID: poolID})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]SnapshotStore, len(rows))
	for i, r := range rows {
		store, err := withMaps(secrets.Store{ID: r.ID, Name: r.Name, Kind: r.Kind, Address: r.Address, Namespace: r.Namespace,
			CAPEM: r.CaPem, AuthMethod: r.AuthMethod}, r.KvMounts, r.AuthConfig)
		if err != nil {
			return nil, err
		}
		out[i] = SnapshotStore{Store: store, ResourceIDs: r.ResourceIds}
	}
	return out, nil
}

// StoreAuthSecret opens the auth secret of a store of orgID offered to
// poolID whose method logs in with a secret, for a gateway of that pool
// only. Another pool's or organization's store is NotFound; another
// material FailedPrecondition.
func (s *Service) StoreAuthSecret(ctx context.Context, orgID, poolID, storeID uuid.UUID) (string, error) {
	row, err := s.poolStore(ctx, orgID, poolID, storeID, secrets.MaterialSecret)
	if err != nil {
		return "", err
	}
	if row.KeyID == nil {
		return "", errNoAuthSecret
	}
	plain, err := s.box.Open(row.AuthSecretCiphertext, *row.KeyID)
	if err != nil {
		return "", fmt.Errorf("credential: open: %w", err)
	}
	return string(plain), nil
}

// WorkloadStore is store storeID of orgID offered to poolID when its method
// logs in with material m (a workload JWT or certificate). A vault jwt store
// without auth_config.audience gets the vault default. The errors are those
// of StoreAuthSecret.
func (s *Service) WorkloadStore(ctx context.Context, orgID, poolID, storeID uuid.UUID, m secrets.Material) (secrets.Store, error) {
	row, err := s.poolStore(ctx, orgID, poolID, storeID, m)
	if err != nil {
		return secrets.Store{}, err
	}
	store, err := withMaps(secrets.Store{ID: storeID, Name: row.Name, Kind: row.Kind, Address: row.Address,
		Namespace: row.Namespace, CAPEM: row.CaPem, AuthMethod: row.AuthMethod}, row.KvMounts, row.AuthConfig)
	if err != nil {
		return secrets.Store{}, err
	}
	if store.Kind == vaultKind && m == secrets.MaterialJWT {
		store.AuthConfig["audience"] = cmp.Or(store.AuthConfig["audience"], defaultAudience)
	}
	return store, nil
}

// WorkloadClaims are the claims of the workload JWT of a gateway instance;
// times are unix seconds and exp is iat + WorkloadJWTTTL.
func WorkloadClaims(issuer string, orgID, poolID, instanceID uuid.UUID, audience string, now time.Time) map[string]any {
	iat := now.Unix()
	return map[string]any{
		"iss": issuer, "sub": "gateway:" + poolID.String() + "/" + instanceID.String(), "aud": audience,
		"werbot_pool": poolID.String(), "werbot_org": orgID.String(),
		"iat": iat, "exp": iat + int64(WorkloadJWTTTL/time.Second), "jti": uuid.Must(uuid.NewV7()).String(),
	}
}

// PoolClaims are the claims of the workload JWT of a gateway instance for
// a store of a kind other than vault: the subject is the pool, the instance
// a claim of its own; times are unix seconds and exp is iat + WorkloadJWTTTL.
func PoolClaims(issuer string, orgID, poolID, instanceID uuid.UUID, audience string, now time.Time) map[string]any {
	iat := now.Unix()
	return map[string]any{
		"iss": issuer, "sub": "gateway:" + poolID.String(), "aud": audience,
		"werbot_pool": poolID.String(), "werbot_org": orgID.String(), "werbot_instance": instanceID.String(),
		"iat": iat, "exp": iat + int64(WorkloadJWTTTL/time.Second), "jti": uuid.Must(uuid.NewV7()).String(),
	}
}

// poolStore reads store storeID of orgID when it is offered to poolID and
// its method logs in with material m; a kind missing from this binary has
// no material. A licensed kind needs its feature enforced (ErrNotLicensed);
// an expired license keeps working.
func (s *Service) poolStore(ctx context.Context, orgID, poolID, storeID uuid.UUID, m secrets.Material) (dbq.GetPoolSecretStoreRow, error) {
	var row dbq.GetPoolSecretStoreRow
	err := dbx.ReadInOrg(s.pool, orgID, uuid.Nil, func(r *dbx.Read) (err error) {
		row, err = newStore(r).GetPoolSecretStore(ctx, dbq.GetPoolSecretStoreParams{ID: storeID, OrgID: orgID, PoolID: poolID})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return row, errNoStore
	}
	if err != nil {
		return row, err
	}
	d, err := describe(row.Kind)
	if err != nil || d.AuthMethods()[row.AuthMethod] != m {
		return row, errWrongMaterial
	}
	return row, s.grants(ctx, orgID, row.Kind).enforced(d)
}
