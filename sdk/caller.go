package sdk

import (
	"context"
	"net/netip"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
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
	// RequireInstanceAdmin refuses a caller who does not manage the installation:
	// CodeUnauthenticated without one, else CodePermissionDenied, also for an
	// agent run token of an instance admin. The role in the organization does not
	// matter.
	RequireInstanceAdmin(ctx context.Context) error
	// StillInstanceAdmin is RequireInstanceAdmin with the right read again in tx,
	// a transaction of Host.System, for a change of the installation: the caller
	// can have lost it since the call began. It locks the installation, so nobody
	// takes the right away before tx ends and other changes of the installation
	// wait for tx: call it first in a short tx. Any error refuses the change.
	StillInstanceAdmin(ctx context.Context, tx pgx.Tx) error
	// ClientIP is the address of the client of the request, behind the proxies the
	// server trusts; the zero Addr when it is not known, as outside a request.
	ClientIP(ctx context.Context) netip.Addr
	// werbotImplemented seals the interface: embed Implemented.
	werbotImplemented()
}
