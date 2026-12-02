package credential

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential/dbq"
	"github.com/werbot/werbot/sdk/secrets"
)

// SetRef stores a vault:// reference as the credential of a resource in slot,
// replacing a sealed value. The store must exist in orgID and be offered to
// the resource's pool; a version needs KV v2 when the mount is known as v1.
// The agent_readonly slot marks the resource pending, as Set does.
func (s *Service) SetRef(ctx context.Context, orgID, resourceID uuid.UUID, slot string, kind connector.CredentialKind, ref string) error {
	if err := checkSlot(slot); err != nil {
		return err
	}
	if err := checkRefKind(kind); err != nil {
		return err
	}
	r, err := secrets.ParseRef(ref)
	if err != nil {
		return invalid("invalid credential reference")
	}
	canonical := r.String()
	arg := dbq.UpsertCredentialParams{OrgID: orgID, ResourceID: resourceID, Kind: string(kind), Ref: &canonical, Slot: slot}
	return s.write(ctx, arg, func(st Store) error { return refStoreAllows(ctx, st, orgID, resourceID, r) })
}

// checkRefKind refuses a kind without a value check and the kinds the server
// reveals itself (ssh_ca, oauth_client_secret): no gateway resolves those.
func checkRefKind(kind connector.CredentialKind) error {
	if kind == connector.CredentialSSHCA || kind == connector.CredentialOAuthClientSecret {
		return invalid(fmt.Sprintf("credential kind %q cannot be a reference", kind))
	}
	if _, ok := checks[kind]; !ok {
		return invalid("unknown credential kind")
	}
	return nil
}

// refStoreAllows checks that the store of r exists in orgID, is offered to
// the pool of resourceID and that a version is not asked of a KV v1 mount.
func refStoreAllows(ctx context.Context, st Store, orgID, resourceID uuid.UUID, r secrets.Ref) error {
	pool, err := st.GetResourcePool(ctx, dbq.GetResourcePoolParams{ResourceID: resourceID, OrgID: orgID})
	if err != nil {
		return err // no row: notFound
	}
	store, err := st.ShareRefStore(ctx, dbq.ShareRefStoreParams{OrgID: orgID, Name: r.Store})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrStoreNotFound
	}
	if err != nil {
		return err
	}
	if pool == nil || !slices.Contains(store.PoolIds, *pool) {
		return ErrStoreNotForPool
	}
	mounts, err := decodeObject[int](store.KvMounts)
	if err != nil {
		return err
	}
	if r.Version > 0 && mounts[r.Mount] == 1 {
		return invalid("version requires kv v2")
	}
	return nil
}

// Refs returns the stored refs per resource and slot; a resource without a
// ref has no key. Only rows of orgID are read.
func (s *Service) Refs(ctx context.Context, orgID uuid.UUID, resourceIDs []uuid.UUID) (map[uuid.UUID]map[string]string, error) {
	out := map[uuid.UUID]map[string]string{}
	err := s.tx(ctx, orgID, func(st Store, _ pgx.Tx) error {
		rows, err := st.ListCredentialRefs(ctx, dbq.ListCredentialRefsParams{OrgID: orgID, ResourceIds: resourceIDs})
		for _, r := range rows {
			if out[r.ResourceID] == nil {
				out[r.ResourceID] = map[string]string{}
			}
			out[r.ResourceID][r.Slot] = r.Ref
		}
		return err
	})
	return out, err
}
