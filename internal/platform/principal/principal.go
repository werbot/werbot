// Package principal carries the authenticated subject through the request context.
package principal

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/apperr"
)

// Organization roles.
const (
	RoleOwner  = "owner"
	RoleAdmin  = "admin"
	RoleMember = "member"
)

// How the principal authenticated.
const (
	AuthMethodCookie = "cookie"
	AuthMethodOAuth  = "oauth"
)

// OrgPurging is Principal.OrgState once the purge of the organization has begun.
const OrgPurging = "purging"

// Principal is the authenticated user acting within one organization.
// SessionID is the cookie session, CLISessionID the CLI session of a Bearer
// token; the other is the zero UUID. AgentID and RunID are set together, only
// for an agent run token: UserID is then the agent's sponsor. MFAAt is when
// the cookie session last passed a second factor (nil: never; always nil for
// a Bearer token). InstanceAdmin is users.instance_admin: the user manages the
// installation (RequireInstanceAdmin); never set for an agent run token nor
// with IdPBound. IdPBound: an identity provider that does not speak for the
// user's email domain opened the session, or the one that approved the CLI
// session: the caller acts in OrgID only (migration 00783). OrgState is the
// state of OrgID when the request came (organization.state, or OrgPurging);
// "" where nobody read it, which orglife.Gate refuses. SupportRequestID is the
// support access request that made the user a temporary member of OrgID; nil for
// a regular member.
type Principal struct {
	UserID, OrgID  uuid.UUID
	Role           string
	SessionID      uuid.UUID
	AuthMethod     string
	CLISessionID   uuid.UUID
	AgentID, RunID *uuid.UUID
	MFAAt          *time.Time
	InstanceAdmin  bool
	IdPBound       bool //nolint:revive // name fixed by contract
	OrgState       string

	SupportRequestID *uuid.UUID
}

// IsAgent reports whether p is an agent run token.
func (p Principal) IsAgent() bool { return p.AgentID != nil || p.RunID != nil }

// Manager reports whether p is an organization owner or admin.
func (p Principal) Manager() bool { return p.Role == RoleOwner || p.Role == RoleAdmin }

type ctxKey struct{}

// With returns ctx carrying p.
func With(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, ctxKey{}, p)
}

// Without returns ctx carrying no principal.
func Without(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctxKey{}, nil)
}

// From returns the principal stored in ctx.
func From(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(ctxKey{}).(Principal)
	return p, ok
}

// Require returns the principal or apperr.ErrUnauthenticated.
func Require(ctx context.Context) (Principal, error) {
	p, ok := From(ctx)
	if !ok {
		return Principal{}, apperr.ErrUnauthenticated
	}
	return p, nil
}

// RequireRole is Require plus a role check: apperr.ErrPermissionDenied when p.Role is not in roles.
func RequireRole(ctx context.Context, roles ...string) (Principal, error) {
	p, err := Require(ctx)
	if err != nil {
		return Principal{}, err
	}
	if !slices.Contains(roles, p.Role) {
		return Principal{}, apperr.ErrPermissionDenied
	}
	return p, nil
}

// RequireInstanceAdmin refuses a caller who does not manage the installation:
// apperr.ErrUnauthenticated without a principal, apperr.ErrPermissionDenied
// without the flag and for an agent run token. The role in the organization
// does not matter.
func RequireInstanceAdmin(ctx context.Context) error {
	p, err := Require(ctx)
	if err != nil {
		return err
	}
	if !p.InstanceAdmin || p.IsAgent() {
		return fmt.Errorf("instance admin required: %w", apperr.ErrPermissionDenied)
	}
	return nil
}
