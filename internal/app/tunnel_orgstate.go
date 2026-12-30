package app

import (
	"context"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// activeSnapshots gives the gateways of an organization that is not active an
// empty snapshot: without policies, resources, members and keys they let nobody
// in and end the sessions (access_revoked). A state that cannot be read is an error,
// after which the tunnel tries again.
type activeSnapshots struct{ tunnelSnapshots }

// Org keeps the lock mode and the masking of an inactive organization, which the
// sessions need until they end, and its grants, by which the modules end theirs.
func (t activeSnapshots) Org(ctx context.Context, orgID uuid.UUID) (*gatewayv1.Snapshot, error) {
	if active, err := t.s.Policy.Active(ctx, orgID); err != nil {
		return nil, err
	} else if active {
		return t.tunnelSnapshots.Org(ctx, orgID)
	}
	set, err := t.s.Identity.Settings(ctx, orgID)
	if err != nil {
		return nil, err
	}
	return &gatewayv1.Snapshot{LockMode: set.LockMode, MaskOutput: set.MaskOutput, License: t.s.snapshotLicense(ctx, orgID)}, nil
}

func (t activeSnapshots) Pool(ctx context.Context, org *gatewayv1.Snapshot, orgID, gatewayID uuid.UUID) (*gatewayv1.Snapshot, error) {
	active, err := t.s.Policy.Active(ctx, orgID)
	if err != nil {
		return nil, err
	}
	if !active {
		return proto.CloneOf(org), nil
	}
	return t.tunnelSnapshots.Pool(ctx, org, orgID, gatewayID)
}
