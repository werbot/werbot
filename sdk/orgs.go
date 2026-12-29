package sdk

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// OrgInfo is one child of a parent organization.
type OrgInfo struct {
	ID   uuid.UUID
	Name string
	// State is active, suspended, blocked, pending_deletion, or purging once the
	// purge of the child has begun.
	State     string
	CreatedAt time.Time
	// Limits holds the quotas set for the child, also those that the
	// installation set; a missing key means no quota. The plan of the child can
	// have a lower limit.
	Limits map[Limit]int64
	// Owned: an owner has accepted the invitation.
	Owned bool
	// MSPAccess is what the owner of the child decided about Orgs.Enter:
	// "approval" (each entry waits for an owner) or "standing" (it starts at
	// once, except within a day after an owner refused or ended one).
	MSPAccess string
}

// Orgs manages the children of a parent organization, which is always the
// organization of the principal of ctx. Every method needs a person who is
// an owner or admin of it by an ordinary membership: agent tokens and
// support access are refused. A child id that is unknown or belongs to
// another parent is NotFound "organization not found".
//
// Orgs does not ask the license or the plan. The RPC of the module does: the
// core checks its feature before the handler, and the method options mutating
// and without_feature (Host.Handle) decide what works without it.
//
// The caller asks Auth.RequireFreshMFA before a change. Errors are
// *connect.Error: return them as they are. Call the methods outside a
// transaction: each one has its own. They write the audit events, in the child
// and in the parent. Only the core implements Orgs: a minor release may add
// methods to it.
type Orgs interface {
	// Create makes a child of parentID, which must be the organization of the
	// principal, and mails ownerEmail the invitation to own it. The caller
	// gets no membership in it. A parent that is a child itself is refused,
	// and so is one with more than 20 children made within an hour, or with as
	// many children as LimitChildOrganizations of its plan allows (ErrLimitReached).
	Create(ctx context.Context, parentID uuid.UUID, name, ownerEmail string) (uuid.UUID, error)
	// Children lists the children of parentID by name. parentID must be the
	// organization of the principal.
	Children(ctx context.Context, parentID uuid.UUID) ([]OrgInfo, error)
	// InviteOwner invites another owner while nobody is a member of the child
	// yet. The links of earlier invitations stop working.
	InviteOwner(ctx context.Context, childID uuid.UUID, email string) error
	// SetLimit sets a quota of the child, or removes it with a value below 0.
	// It takes LimitActiveHumans, LimitActiveAgents, LimitGatewayPools and
	// LimitRelayConnections. A quota only lowers the limit of the child's plan.
	// It works in a suspended child too.
	SetLimit(ctx context.Context, childID uuid.UUID, limit Limit, value int64) error
	// Enter asks for temporary support access to the child for d (15 minutes to
	// 4 hours) with a reason of 10 to 1000 characters that the owners of the
	// child read. active: the access has started already, else an owner has to
	// approve the request requestID first.
	Enter(ctx context.Context, childID uuid.UUID, reason string, d time.Duration) (requestID uuid.UUID, active bool, err error)
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
}
