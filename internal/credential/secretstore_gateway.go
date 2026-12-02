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
	errNoAuthSecret = fmt.Errorf("secret store has no auth secret: %w", apperr.ErrFailedPrecondition)
	errNotJWT       = fmt.Errorf("secret store does not log in with jwt: %w", apperr.ErrFailedPrecondition)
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
	err := s.tx(ctx, orgID, func(st Store, _ pgx.Tx) (err error) {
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

// StoreAuthSecret opens the auth secret of an approle or token store of
// orgID offered to poolID, for a gateway of that pool only. Another pool's
// or organization's store is NotFound; another method FailedPrecondition.
func (s *Service) StoreAuthSecret(ctx context.Context, orgID, poolID, storeID uuid.UUID) (string, error) {
	row, err := s.poolStore(ctx, orgID, poolID, storeID)
	if err != nil {
		return "", err
	}
	if row.KeyID == nil { // a table check: only approle and token hold one
		return "", errNoAuthSecret
	}
	plain, err := s.box.Open(row.AuthSecretCiphertext, *row.KeyID)
	if err != nil {
		return "", fmt.Errorf("credential: open: %w", err)
	}
	return string(plain), nil
}

// WorkloadAudience is the aud of the workload JWT for a jwt store of orgID
// offered to poolID: auth_config.audience, else vault. The errors are those
// of StoreAuthSecret.
func (s *Service) WorkloadAudience(ctx context.Context, orgID, poolID, storeID uuid.UUID) (string, error) {
	row, err := s.poolStore(ctx, orgID, poolID, storeID)
	if err != nil {
		return "", err
	}
	if row.AuthMethod != "jwt" {
		return "", errNotJWT
	}
	cfg, err := decodeObject[string](row.AuthConfig)
	if err != nil {
		return "", err
	}
	return cmp.Or(cfg["audience"], defaultAudience), nil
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

// poolStore reads store storeID of orgID when it is offered to poolID.
func (s *Service) poolStore(ctx context.Context, orgID, poolID, storeID uuid.UUID) (dbq.GetPoolSecretStoreRow, error) {
	var row dbq.GetPoolSecretStoreRow
	err := dbx.ReadInOrg(s.pool, orgID, uuid.Nil, func(r *dbx.Read) (err error) {
		row, err = newStore(r).GetPoolSecretStore(ctx, dbq.GetPoolSecretStoreParams{ID: storeID, OrgID: orgID, PoolID: poolID})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return row, errNoStore
	}
	return row, err
}
