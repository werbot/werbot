package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/policy"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk"
)

var (
	// errConsoleMFA has the text of identity.RequireFreshMFA: the UI answers it
	// with the step-up dialog and calls again.
	errConsoleMFA    = connect.NewError(connect.CodePermissionDenied, errors.New("mfa required"))
	errConsoleModule = fmt.Errorf("a required module cannot apply to a console: %w", apperr.ErrFailedPrecondition)
)

// consoleAccess is session.ConsoleAccess over the policy and the module
// requirements. No gateway session follows a console, so what a gateway would
// ask for later refuses here: an MFA rule that the browser session does not
// meet, and any module that a session of the resource requires.
type consoleAccess struct{ s *services }

func (a consoleAccess) CheckConsole(ctx context.Context, p principal.Principal, resourceID uuid.UUID, ip netip.Addr) error {
	// The record of the web terminal and of applications, not p.MFAAt: a sign-in
	// with a recovery code sets that one too, and it meets no rule.
	age, method, _, err := a.s.Identity.MFAAge(ctx, p.OrgID, p.UserID, "web:"+p.SessionID.String())
	if err != nil {
		return err
	}
	d, err := a.s.Policy.CheckAccessMFA(ctx, p.OrgID, p.UserID, resourceID, ip, age, method) // no factor: no method
	switch {
	case err != nil:
		return err
	case d.Allow:
		return a.checkModules(ctx, p, resourceID)
	case policy.Reachable(d):
		return errConsoleMFA
	}
	return fmt.Errorf("resource not found: %w", apperr.ErrNotFound)
}

// checkModules refuses a console that a module is required for, also when the
// requirement cannot be read.
func (a consoleAccess) checkModules(ctx context.Context, p principal.Principal, resourceID uuid.UUID) error {
	required, _, err := a.s.modules.Require(ctx, sdk.RequirementQuery{OrgID: p.OrgID, ResourceID: resourceID, UserID: &p.UserID})
	if err != nil {
		cmp.Or(a.s.Logger, slog.Default()).ErrorContext(ctx, "console: module check failed", "resource_id", resourceID, "error", err)
	}
	if err != nil || len(required) > 0 {
		return errConsoleModule
	}
	return nil
}

// consoleUsers is session.ConsoleUsers over the profile and teams of a member.
type consoleUsers struct{ ids *identity.Service }

func (u consoleUsers) ConsoleUser(ctx context.Context, orgID, userID uuid.UUID) (session.ConsoleUser, error) {
	c, err := u.ids.UserClaims(ctx, orgID, userID)
	return session.ConsoleUser{Email: c.Email, Name: c.Name, EmailVerified: c.EmailVerified, Groups: c.Groups}, err
}
