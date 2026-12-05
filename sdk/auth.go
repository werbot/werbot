package sdk

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// Principal is the authenticated caller of a request. AgentID is set for an
// agent run token; MFAAt is when the session last passed a second factor.
type Principal struct {
	UserID, OrgID uuid.UUID
	Role          string
	AgentID       *uuid.UUID
	MFAAt         *time.Time
}

// Auth checks the caller of a request. Its errors are Connect errors a
// handler returns as they are.
type Auth interface {
	// Principal returns the caller; none is CodeUnauthenticated.
	Principal(ctx context.Context) (Principal, error)
	// RequireRole is Principal plus a role check: CodePermissionDenied when
	// the caller's role is not in roles.
	RequireRole(ctx context.Context, roles ...string) (Principal, error)
	// RequireFreshMFA applies the core rule of procedures that need a recent
	// second factor: CodePermissionDenied "mfa required" when it fails.
	RequireFreshMFA(ctx context.Context) error
}
