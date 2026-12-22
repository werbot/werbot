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

// SetRef stores a reference as the credential of a resource in slot,
// replacing a sealed value. The store must exist in orgID, be offered to the
// resource's pool, match the reference scheme and allow the reference by the
// rules and license of its kind (refAllowed). The agent_readonly slot marks
// the resource pending, as Set does; the admin slot needs SetAdmin.
func (s *Service) SetRef(ctx context.Context, orgID, resourceID uuid.UUID, slot string, kind connector.CredentialKind, ref string) error {
	if err := checkUnnamedSlot(slot); err != nil {
		return err
	}
	return s.setRef(ctx, dbq.UpsertCredentialParams{OrgID: orgID, ResourceID: resourceID, Kind: string(kind), Slot: slot}, ref)
}

// setRef checks ref against arg.Kind and its store, and writes it into arg.
func (s *Service) setRef(ctx context.Context, arg dbq.UpsertCredentialParams, ref string) error {
	if err := checkRefKind(connector.CredentialKind(arg.Kind)); err != nil {
		return err
	}
	r, err := secrets.ParseRef(ref)
	if err != nil {
		return invalid("invalid credential reference")
	}
	canonical := r.String()
	arg.Ref = &canonical
	g := s.grants(ctx, arg.OrgID)
	return s.write(ctx, arg, func(st *dbq.Queries) error { return g.refStoreAllows(ctx, st, arg.OrgID, arg.ResourceID, r) })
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
// the pool of resourceID and allows r (refAllowed).
func (g grants) refStoreAllows(ctx context.Context, st *dbq.Queries, orgID, resourceID uuid.UUID, r secrets.Ref) error {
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
	return g.refAllowed(store, r)
}

// refAllowed checks r against its store's kind: the kind is known, its
// scheme is r's, the license allows a new reference (a change: an expired
// license refuses it, C17) and the kind's ValidateRef passes.
func (g grants) refAllowed(row dbq.ShareRefStoreRow, r secrets.Ref) error {
	d, err := describe(row.Kind)
	if err != nil {
		return err
	}
	if d.Scheme() != refScheme(r) {
		return ErrSchemeMismatch
	}
	if err := g.licensed(d); err != nil {
		return err
	}
	store, err := withMaps(secrets.Store{Name: r.Store, Kind: row.Kind, AuthMethod: row.AuthMethod}, row.KvMounts, row.AuthConfig)
	if err != nil {
		return err
	}
	if err := d.ValidateRef(store, r); err != nil {
		return invalid(err.Error())
	}
	return nil
}

// Refs returns the stored refs per resource and slot; a resource without a
// ref has no key. Only rows of orgID are read.
func (s *Service) Refs(ctx context.Context, orgID uuid.UUID, resourceIDs []uuid.UUID) (map[uuid.UUID]map[string]string, error) {
	out := map[uuid.UUID]map[string]string{}
	err := s.tx(ctx, orgID, func(st *dbq.Queries, _ pgx.Tx) error {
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
