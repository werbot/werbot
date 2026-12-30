package credential

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/werbot/werbot/internal/credential/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk/secrets"
)

// SecretStore is an external secret store as the API shows it: never its
// auth secret.
type SecretStore struct {
	secrets.Store
	PoolIDs       []uuid.UUID
	HasAuthSecret bool
	CreatedAt     time.Time
}

// SecretStoreInput is a store to create or update. Kind "" is vault; an
// update never changes the kind. AuthSecret is the secret of a method whose
// material is secrets.MaterialSecret (a vault secret_id or token, a key).
type SecretStoreInput struct {
	Kind, Name, Address, Namespace, CAPEM, AuthMethod, AuthSecret string
	KVMounts                                                      map[string]int
	AuthConfig                                                    map[string]string
	PoolIDs                                                       []uuid.UUID
}

// LogValue leaves out the auth secret.
func (in SecretStoreInput) LogValue() slog.Value {
	return slog.GroupValue(slog.String("kind", in.Kind), slog.String("name", in.Name), slog.String("address", in.Address),
		slog.String("auth_method", in.AuthMethod))
}

// Refusals of refs and of the secret store API.
var (
	ErrStoreNotFound   = fmt.Errorf("secret store not found: %w", apperr.ErrFailedPrecondition)
	ErrStoreInUse      = fmt.Errorf("secret store is in use: %w", apperr.ErrFailedPrecondition)
	ErrStoreNotForPool = fmt.Errorf("secret store is not available for the resource pool: %w", apperr.ErrFailedPrecondition)

	errNoStore = fmt.Errorf("secret store not found: %w", apperr.ErrNotFound)
)

// ListSecretStores returns the stores of the organization of p by name.
func (s *Service) ListSecretStores(ctx context.Context, p principal.Principal) ([]SecretStore, error) {
	var out []SecretStore
	err := s.tx(ctx, p.OrgID, func(st *dbq.Queries, _ pgx.Tx) (err error) {
		out, err = listStores(ctx, st, p.OrgID, nil)
		return err
	})
	return out, err
}

// CreateSecretStore stores in as a new store of the organization of p, as
// its kind normalized it; the auth secret is sealed (secret_store.create).
func (s *Service) CreateSecretStore(ctx context.Context, p principal.Principal, in SecretStoreInput) (SecretStore, error) {
	if !secrets.ValidStoreName(in.Name) {
		return SecretStore{}, invalid("secret store name must match ^[a-z0-9-]{1,63}$")
	}
	kind := cmp.Or(in.Kind, vaultKind)
	enc, err := s.encode(ctx, p.OrgID, s.grants(ctx, p.OrgID, kind), kind, in)
	if err != nil {
		return SecretStore{}, err
	}
	if enc.material == secrets.MaterialSecret && enc.ciphertext == nil {
		return SecretStore{}, invalid("auth secret is required")
	}
	var out SecretStore
	err = s.tx(ctx, p.OrgID, func(st *dbq.Queries, tx pgx.Tx) error {
		if err := checkPools(ctx, st, p.OrgID, in.PoolIDs); err != nil {
			return err
		}
		id, err := st.CreateSecretStore(ctx, dbq.CreateSecretStoreParams{OrgID: p.OrgID, Name: in.Name, Kind: enc.store.Kind,
			Address: enc.store.Address, Namespace: enc.store.Namespace, CaPem: enc.store.CAPEM, KvMounts: enc.kvMounts,
			AuthMethod: enc.store.AuthMethod, AuthConfig: enc.authConfig,
			AuthSecretCiphertext: enc.ciphertext, KeyID: enc.keyID, PoolIds: in.PoolIDs, CreatedBy: &p.UserID})
		if err != nil {
			return err
		}
		if out, err = getStore(ctx, st, p.OrgID, id); err != nil {
			return err
		}
		return storeAudit(ctx, tx, p, "secret_store.create", out.Store)
	})
	return out, storeErr(err)
}

// UpdateSecretStore replaces store id of the organization of p with in by
// the rules of the store's kind; the name and the kind never change and an
// empty AuthSecret keeps the stored one (keepSecret) (secret_store.update).
func (s *Service) UpdateSecretStore(ctx context.Context, p principal.Principal, id uuid.UUID, in SecretStoreInput) (SecretStore, error) {
	g := s.grants(ctx, p.OrgID)
	var out SecretStore
	err := s.tx(ctx, p.OrgID, func(st *dbq.Queries, tx pgx.Tx) error {
		cur, err := st.LockSecretStore(ctx, dbq.LockSecretStoreParams{ID: id, OrgID: p.OrgID})
		if err != nil {
			return err
		}
		enc, err := s.encode(ctx, p.OrgID, g, cur.Kind, in)
		if err != nil {
			return err
		}
		if err := keepSecret(cur, &enc); err != nil {
			return err
		}
		if err := checkPools(ctx, st, p.OrgID, in.PoolIDs); err != nil {
			return err
		}
		if err := st.UpdateSecretStore(ctx, dbq.UpdateSecretStoreParams{ID: id, OrgID: p.OrgID, Address: enc.store.Address,
			Namespace: enc.store.Namespace, CaPem: enc.store.CAPEM, KvMounts: enc.kvMounts, AuthMethod: enc.store.AuthMethod,
			AuthConfig:           enc.authConfig,
			AuthSecretCiphertext: enc.ciphertext, KeyID: enc.keyID, PoolIds: in.PoolIDs}); err != nil {
			return err
		}
		if out, err = getStore(ctx, st, p.OrgID, id); err != nil {
			return err
		}
		return storeAudit(ctx, tx, p, "secret_store.update", out.Store)
	})
	return out, storeErr(err)
}

// DeleteSecretStore removes store id of the organization of p unless a
// credential of the organization refers to it (secret_store.delete). It
// needs no license and works for a kind missing from this binary.
func (s *Service) DeleteSecretStore(ctx context.Context, p principal.Principal, id uuid.UUID) error {
	return storeErr(s.tx(ctx, p.OrgID, func(st *dbq.Queries, tx pgx.Tx) error {
		cur, err := st.LockSecretStore(ctx, dbq.LockSecretStoreParams{ID: id, OrgID: p.OrgID})
		if err != nil {
			return err
		}
		inUse, err := st.SecretStoreInUse(ctx, dbq.SecretStoreInUseParams{OrgID: p.OrgID, Name: cur.Name})
		if err != nil {
			return err
		}
		if inUse {
			return ErrStoreInUse
		}
		if err := st.DeleteSecretStore(ctx, dbq.DeleteSecretStoreParams{ID: id, OrgID: p.OrgID}); err != nil {
			return err
		}
		return storeAudit(ctx, tx, p, "secret_store.delete",
			secrets.Store{ID: id, Name: cur.Name, Kind: cur.Kind, Address: cur.Address, AuthMethod: cur.AuthMethod})
	}))
}

func listStores(ctx context.Context, st *dbq.Queries, org uuid.UUID, id *uuid.UUID) ([]SecretStore, error) {
	rows, err := st.ListSecretStores(ctx, dbq.ListSecretStoresParams{OrgID: org, ID: id})
	if err != nil {
		return nil, err
	}
	out := make([]SecretStore, len(rows))
	for i, r := range rows {
		store, err := withMaps(secrets.Store{ID: r.ID, Name: r.Name, Kind: r.Kind, Address: r.Address, Namespace: r.Namespace,
			CAPEM: r.CaPem, AuthMethod: r.AuthMethod}, r.KvMounts, r.AuthConfig)
		if err != nil {
			return nil, err
		}
		out[i] = SecretStore{Store: store, PoolIDs: r.PoolIds, HasAuthSecret: r.HasAuthSecret, CreatedAt: r.CreatedAt}
	}
	return out, nil
}

func getStore(ctx context.Context, st *dbq.Queries, org, id uuid.UUID) (SecretStore, error) {
	ss, err := listStores(ctx, st, org, &id)
	if err == nil && len(ss) == 0 {
		err = pgx.ErrNoRows
	}
	if err != nil {
		return SecretStore{}, err
	}
	return ss[0], nil
}

// withMaps sets the kv_mounts and auth_config columns on store.
func withMaps(store secrets.Store, kvMounts, authConfig []byte) (secrets.Store, error) {
	var err error
	if store.KVMounts, err = decodeObject[int](kvMounts); err != nil {
		return secrets.Store{}, err
	}
	if store.AuthConfig, err = decodeObject[string](authConfig); err != nil {
		return secrets.Store{}, err
	}
	return store, nil
}

// decodeObject decodes a jsonb object column (never null: a table check).
func decodeObject[V any](raw []byte) (map[string]V, error) {
	var m map[string]V
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("credential: secret store column: %w", err)
	}
	return m, nil
}

// storeAudit writes action on store; data never holds the auth secret.
func storeAudit(ctx context.Context, tx pgx.Tx, p principal.Principal, action string, store secrets.Store) error {
	return auditlog.Write(ctx, tx, auditlog.Event{OrgID: &p.OrgID, ActorUserID: &p.UserID, ActorKind: "user", Action: action,
		TargetType: "secret_store", TargetID: store.ID.String(), IP: clientip.From(ctx),
		Data: map[string]any{"name": store.Name, "kind": store.Kind, "address": store.Address, "auth_method": store.AuthMethod}})
}

// storeErr maps a missing row to NotFound and a taken name to AlreadyExists.
func storeErr(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return errNoStore
	}
	if pe, ok := errors.AsType[*pgconn.PgError](err); ok && pe.Code == "23505" {
		return fmt.Errorf("a secret store with this name exists: %w", apperr.ErrAlreadyExists)
	}
	return err
}
