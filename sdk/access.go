package sdk

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// The kinds of access items.
const (
	ItemBinding          = "binding"           // an access binding: a user or team on resources
	ItemTeamMember       = "team_member"       // a user in a team, with the team's bindings
	ItemGrant            = "grant"             // a live time-limited grant of a user
	ItemAgentSponsorship = "agent_sponsorship" // an active agent of its sponsor
)

// ResourceSelector picks resources: those of ResourceIDs, or those that
// have every pair of Labels; at most one of the two is set. Empty picks
// every resource.
type ResourceSelector struct {
	ResourceIDs []uuid.UUID
	Labels      map[string]string
}

// AccessScope bounds Access.Items. Empty Kinds is every kind; empty Teams
// is the whole organization.
type AccessScope struct {
	Kinds     []string
	Resources ResourceSelector
	Teams     []uuid.UUID
}

// AccessItem is one right of an organization. SubjectType is "user" or
// "team". TargetID is the binding, the team, the grant or the agent of
// Kind; ResourceIDs are the resources it reaches within the scope (none
// for an agent sponsorship); ExpiresAt is set for grants.
type AccessItem struct {
	Kind, SubjectType       string
	SubjectID, TargetID     uuid.UUID
	SubjectName, TargetName string
	ResourceIDs             []uuid.UUID
	ExpiresAt               *time.Time
}

// Access lists and revokes the access rights of an organization. Only the
// core implements Access: a minor release may add methods to it.
type Access interface {
	// Items returns the rights of orgID within scope, ordered by Kind,
	// SubjectName and TargetName, read as one consistent snapshot. A
	// binding or team membership that reaches no resource of a non-empty
	// resource selector is left out. An unknown kind or a selector with
	// both ResourceIDs and Labels is ErrInvalidArgument.
	Items(ctx context.Context, orgID uuid.UUID, scope AccessScope) ([]AccessItem, error)
	// Revoke removes the right (kind, subjectID, targetID) of orgID in tx,
	// the module's transaction, and audits it as the core does
	// (access.binding.delete, access.grant.revoke, team.member_remove,
	// agent.update with status frozen, which also revokes the agent's
	// profiles) with data.reason (1-1024 characters): by actorUserID, or
	// by the system when it is nil. A right that is gone, already revoked
	// or outside orgID is ErrNotFound; an unknown kind or a bad reason is
	// ErrInvalidArgument. Freezing a frozen agent is nil. These refusals
	// keep tx usable. The snapshots follow when tx commits.
	Revoke(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, kind string, subjectID, targetID uuid.UUID, actorUserID *uuid.UUID, reason string) error
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
}
