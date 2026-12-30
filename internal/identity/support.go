package identity

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// The temporary membership of support access: internal/supportaccess decides who
// gets it and until when, this package keeps it. Once expires_at has passed it
// opens nothing (the queries of the entry points ask for it), also before
// RemoveSupportMember has deleted it.

// TerminateReasonSupport is the reason of what the end of an access ends.
const TerminateReasonSupport = "support_access"

var (
	// ErrAlreadyMember refuses support access to a member of the organization,
	// also a disabled one or one whose earlier access has not been removed yet.
	ErrAlreadyMember = fmt.Errorf("already a member of the organization: %w", apperr.ErrFailedPrecondition)

	errSupportMember = fmt.Errorf("support access is ended with revoke, not here: %w", apperr.ErrFailedPrecondition)
)

// AddSupportMember makes userID a member of orgID with role until expiresAt for the
// request requestID, in the caller's tx, which runs as werbot_system. The
// membership takes no place in the plan. The caller makes the request active in the
// same tx: the database compares the person, the organization and the role with it at
// the commit, which fails (23503) otherwise. The caller audits.
func (s *Service) AddSupportMember(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, role string, expiresAt time.Time, requestID uuid.UUID) error {
	if role != principal.RoleAdmin && role != principal.RoleMember {
		return fmt.Errorf("support access gives no role %q: %w", role, apperr.ErrInvalidArgument)
	}
	n, err := newStore(tx).AddSupportMember(ctx, dbq.AddSupportMemberParams{OrgID: orgID, UserID: userID, Role: role,
		ExpiresAt: &expiresAt, SupportRequestID: &requestID})
	if err == nil && n == 0 {
		err = ErrAlreadyMember
	}
	return err
}

// RemoveSupportMember ends the membership that requestID gave userID in orgID, in
// the caller's tx, which runs as werbot_system: the sign-ins there, the live
// sessions of the gateways and then the membership, with which goes all that refers
// to it (grants, teams, bindings, agents and their runs, links). Without such a
// membership, as at a second call, it does nothing. It locks the account, the
// membership, then the agents; a caller that locks the organization has locked the
// account before it. The caller closes the request in the same tx, before or after,
// and audits.
func (s *Service) RemoveSupportMember(ctx context.Context, tx pgx.Tx, orgID, userID, requestID uuid.UUID) error {
	if !s.deprov.set() {
		return errDepsNotSet
	}
	st := newStore(tx)
	if err := st.LockUser(ctx, userID); err != nil {
		return err
	}
	_, err := st.LockSupportMember(ctx, dbq.LockSupportMemberParams{OrgID: orgID, UserID: userID, SupportRequestID: &requestID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := st.LockMemberAgents(ctx, dbq.LockMemberAgentsParams{OrgID: orgID, UserID: userID}); err != nil {
		return err
	}
	if _, err := s.revokeUserSessionsTx(ctx, tx, orgID, userID, TerminateReasonSupport); err != nil {
		return err
	}
	if _, _, err := s.deprov.TerminateSessions(ctx, tx, orgID, userID, TerminateReasonSupport); err != nil {
		return err
	}
	return st.DeleteSupportMember(ctx, dbq.DeleteSupportMemberParams{OrgID: orgID, UserID: userID, SupportRequestID: &requestID})
}

// disableSupport is disable for a temporary member. The rest, sign-ins that open nothing
// any more, grants and approvals, goes with the membership (supportaccess.Expire): there
// can be many of them, and an owner who ends the access waits for this transaction.
func (s *Service) disableSupport(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, reason string) error {
	if err := newStore(tx).DisableMembership(ctx, dbq.DisableMembershipParams{Reason: reason, OrgID: orgID, UserID: userID}); err != nil {
		return err
	}
	_, _, err := s.deprov.TerminateSessions(ctx, tx, orgID, userID, "deprovision")
	return err
}
