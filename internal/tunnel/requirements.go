package tunnel

import (
	"context"
	"errors"
	"slices"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
)

// Requirements are the modules' requirements of sessions
// (sdk.SessionRequirement) and the modules each instance runs.
type Requirements interface {
	// Require returns the modules q requires and those that asked for the
	// admin credential of its resource, ascending.
	Require(ctx context.Context, q sdk.RequirementQuery) (required, admin []string, err error)
	// InstanceModules are the modules an instance of orgID runs, as its last
	// heartbeat sent them.
	InstanceModules(ctx context.Context, orgID, instanceID uuid.UUID) ([]string, error)
	// AdminCredential is the admin slot of a resource; none is NotFound.
	AdminCredential(ctx context.Context, orgID, resourceID uuid.UUID) (Secret, error)
}

// The refusals of a session whose module requirements fail.
var (
	errModuleCheck   = connect.NewError(connect.CodeUnavailable, errors.New("module check failed"))
	errModuleMissing = connect.NewError(connect.CodeUnavailable, errors.New("required module not available in pool"))
)

// routing is what the module requirements make of a session on its instance.
type routing struct {
	required []string // the modules the session requires
	admin    bool     // a module the instance runs asked for the admin credential
}

// route asks the module requirements of session s of g's instance, before
// anything is revealed: an error is Unavailable "module check failed", a
// required module the instance does not run Unavailable "required module not
// available in pool". The instance's modules are read only when a module
// answered.
func (h *Handler) route(ctx context.Context, g Gateway, s SessionStart) (routing, error) {
	if h.d.Requirements == nil {
		return routing{}, nil
	}
	required, admin, err := h.d.Requirements.Require(ctx, sdk.RequirementQuery{OrgID: g.OrgID, ResourceID: s.ResourceID,
		UserID: &s.UserID, Agent: s.AgentRunID != nil})
	if err != nil {
		h.log.ErrorContext(ctx, "tunnel: module check failed", "resource_id", s.ResourceID, "error", err)
		return routing{}, errModuleCheck
	}
	if len(required) == 0 && len(admin) == 0 {
		return routing{}, nil
	}
	running, err := h.d.Requirements.InstanceModules(ctx, g.OrgID, g.InstanceID)
	if err != nil {
		return routing{}, h.fail(ctx, "instance modules", err)
	}
	for _, m := range required {
		if !slices.Contains(running, m) {
			return routing{}, errModuleMissing
		}
	}
	return routing{required: required, admin: slices.ContainsFunc(admin, func(m string) bool { return slices.Contains(running, m) })}, nil
}

// adminCredential is the admin slot of the resource when r gives it to the
// instance; nil without one.
func (h *Handler) adminCredential(ctx context.Context, g Gateway, resourceID uuid.UUID, r routing) (*gatewayv1.Credential, error) {
	if !r.admin {
		return nil, nil
	}
	sec, err := h.d.Requirements.AdminCredential(ctx, g.OrgID, resourceID)
	if errors.Is(err, apperr.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, h.fail(ctx, "admin credential", err)
	}
	return credentialOf(sec), nil
}
