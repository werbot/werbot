package identity

import (
	"context"
	"fmt"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

var errSharedAccount = fmt.Errorf("this sign-in cannot change an account shared with another organization: %w", apperr.ErrFailedPrecondition)

// accountProcedures change the caller's own account, which every organization
// of the user shares: the profile, the password, the SSH keys, the second
// factors. All are unary.
var accountProcedures = map[string]bool{
	werbotv1connect.ProfileServiceUpdateProfileProcedure:          true,
	werbotv1connect.ProfileServiceCancelEmailChangeProcedure:      true,
	werbotv1connect.ProfileServiceChangePasswordProcedure:         true,
	werbotv1connect.ProfileServiceRequestAccountDeletionProcedure: true,
	werbotv1connect.ProfileServiceConfirmAccountDeletionProcedure: true,

	werbotv1connect.SSHKeyServiceAddSSHKeyProcedure:    true,
	werbotv1connect.SSHKeyServiceUpdateSSHKeyProcedure: true,
	werbotv1connect.SSHKeyServiceDeleteSSHKeyProcedure: true,

	werbotv1connect.MFAServiceEnrollTOTPProcedure:                 true,
	werbotv1connect.MFAServiceConfirmTOTPProcedure:                true,
	werbotv1connect.MFAServiceGenerateRecoveryCodesProcedure:      true,
	werbotv1connect.MFAServiceDeleteFactorProcedure:               true,
	werbotv1connect.MFAServiceBeginWebAuthnRegistrationProcedure:  true,
	werbotv1connect.MFAServiceFinishWebAuthnRegistrationProcedure: true,
}

// GuardSharedAccount refuses accountProcedures to a session bound to its
// organization (Principal.IdPBound) while the user is a member of another one
// or an instance admin, whose account the whole installation shares (the
// principal of a bound session does not say so): FailedPrecondition "this
// sign-in cannot change an account shared with another organization", in both
// cases. Other sessions and procedures cost no query. A
// membership that appears after the check finds the account as if the call had
// come just before it; an SSH key added then still signs in to the
// organization of the session only (AddSSHKey).
func GuardSharedAccount(s *Service) connect.Interceptor {
	return connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if p, ok := principal.From(ctx); ok && p.IdPBound && accountProcedures[req.Spec().Procedure] {
				if err := s.refuseShared(ctx, p); err != nil {
					return nil, apperr.ToConnect(err)
				}
			}
			return next(ctx, req)
		}
	})
}

// refuseShared is errSharedAccount when the account of p is not its
// organization's alone.
func (s *Service) refuseShared(ctx context.Context, p principal.Principal) error {
	var shared bool
	err := dbx.System(ctx, s.pool, dbx.ReasonSession, func(tx pgx.Tx) (err error) {
		shared, err = newStore(tx).IsSharedAccount(ctx, dbq.IsSharedAccountParams{UserID: p.UserID, OrgID: p.OrgID})
		return err
	})
	if err == nil && shared {
		return errSharedAccount
	}
	return err
}
