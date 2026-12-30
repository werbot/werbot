package inventory

import (
	"context"
	"errors"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/inventory/dbq"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// kindlessTypes are the names of the registered types without kinds: their
// resources have no gateway session, so they never get a pool.
func kindlessTypes() []string {
	names := []string{} // not nil: a NULL array would match no resource in AssignUnpooledResources
	for _, t := range connector.Types() {
		if len(t.Kinds) == 0 {
			names = append(names, t.Name)
		}
	}
	return names
}

// pickGateway is the pool of a resource of type typ. A type without kinds has
// none, and an explicit one is ErrInvalidArgument. Any other type keeps an
// explicit pool; without one: no pools → NULL, the only pool → it, several →
// ErrInvalidArgument. The shared lock makes a concurrent first pool wait for
// this transaction, then take its resource.
func pickGateway(ctx context.Context, st *dbq.Queries, orgID uuid.UUID, typ string, id *uuid.UUID) (*uuid.UUID, error) {
	kindless := slices.Contains(kindlessTypes(), typ)
	switch {
	case kindless && id != nil:
		return nil, invalid("resource type %s does not use a gateway", typ)
	case kindless || id != nil:
		return id, nil
	}
	if err := st.LockOrgPoolsShared(ctx, orgID); err != nil {
		return nil, err
	}
	ids, err := st.OrgGatewayIDs(ctx, orgID)
	switch {
	case err != nil || len(ids) == 0:
		return nil, err
	case len(ids) == 1:
		return &ids[0], nil
	}
	return nil, invalid("gateway_id is required")
}

// ResourcesForGateway returns the resources served by gatewayID.
func (s *Service) ResourcesForGateway(ctx context.Context, orgID, gatewayID uuid.UUID) ([]Resource, error) {
	return s.list(ctx, orgID, &gatewayID, nil)
}

// OwnedBy reports whether resourceID is served by the pool gatewayID and, if
// it is, the resource type from its row.
func (s *Service) OwnedBy(ctx context.Context, orgID, gatewayID, resourceID uuid.UUID) (typ string, ok bool, err error) {
	p, _ := principal.From(ctx)
	err = dbx.ReadInOrg(s.pool, orgID, p.UserID, func(r *dbx.Read) (err error) {
		typ, err = newStore(r).ResourceTypeOwnedBy(ctx, dbq.ResourceTypeOwnedByParams{ID: resourceID, OrgID: orgID, GatewayID: &gatewayID})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return typ, err == nil, err
}
