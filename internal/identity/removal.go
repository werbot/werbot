package identity

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// A removal has two steps, each in transactions of its own. The first one disables the
// membership with the reason "removed": it is short, and an open access request of the
// member does not hold it up. From then on the person is out, as every way in asks whether
// the membership is enabled, and nobody enables it again (ErrRemoving). The second one
// deletes the membership with all that belongs to it.

var (
	// errNotRemoved: others hold the locks of the member (dbx.Again).
	errNotRemoved = fmt.Errorf("the member has not been removed, try again later: %w", apperr.ErrUnavailable)
	// errRemovalUnfinished: the first step is done, the second one gave up. RemoveMember goes on with it.
	errRemovalUnfinished = fmt.Errorf("the access of the member is closed, but the removal is not finished, try again: %w", apperr.ErrUnavailable)
	// ErrRemoving refuses to let a member in between the two steps.
	ErrRemoving = fmt.Errorf("the removal of the member is not finished: finish it first: %w", apperr.ErrFailedPrecondition)
)

// RemoveMember removes userID from the caller's organization; the user's
// sessions and team memberships there go with it, and the email change link
// asked for there is void. Each step tries again when the database is busy (dbx.Again).
// Before the first one is done the answer to that is errNotRemoved and nothing has
// changed, after it errRemovalUnfinished: another call does the rest.
func (s *Service) RemoveMember(ctx context.Context, userID uuid.UUID) error {
	p, err := principal.RequireRole(ctx, principal.RoleOwner, principal.RoleAdmin)
	if err != nil {
		return err
	}
	if err := s.learnPlans(ctx, p.OrgID, userID); err != nil {
		return err
	}
	for _, step := range []struct {
		busy error
		run  func(context.Context, pgx.Tx, principal.Principal, uuid.UUID) error
	}{{errNotRemoved, s.beginRemoval}, {errRemovalUnfinished, s.finishRemoval}} {
		err := dbx.Again(ctx, step.busy, func(ctx context.Context, fn func(pgx.Tx) error) error {
			return s.changeMembers(ctx, p.OrgID, p.UserID, fn)
		}, func(ctx context.Context, tx pgx.Tx) error { return step.run(ctx, tx, p, userID) })
		if err != nil {
			return err
		}
	}
	return nil
}

// beginRemoval is the first step. It writes its event once: a member on the way out is left as is.
func (s *Service) beginRemoval(ctx context.Context, tx pgx.Tx, p principal.Principal, userID uuid.UUID) error {
	st := newStore(tx)
	role, err := lockTarget(ctx, st, p, userID)
	if err != nil {
		return err
	}
	if role == principal.RoleOwner {
		if err := s.ensureOwnerMayGo(ctx, tx, p.OrgID, userID); err != nil {
			return err
		}
	}
	n, err := st.BeginRemoval(ctx, dbq.BeginRemovalParams{OrgID: p.OrgID, UserID: userID})
	if err != nil || n == 0 {
		return err
	}
	return writeMemberAudit(ctx, tx, "member.deprovision", p.OrgID, p.UserID, userID, map[string]any{"reason": "removed", "source": "ui"})
}

// finishRemoval is the second step. The first one asked for the right of p, who may be the
// member and have none any more, and for the last owner. A member who is gone, or who has
// joined again since another call finished the removal, is left as is. The gateways are asked
// to end the open sessions, those of the member's agents too: with the first step alone they
// end when the next policy snapshot is there, which takes seconds on a busy server.
func (s *Service) finishRemoval(ctx context.Context, tx pgx.Tx, p principal.Principal, userID uuid.UUID) error {
	if !s.deprov.set() {
		return errDepsNotSet
	}
	st := newStore(tx)
	if _, err := lockMember(ctx, st, p.OrgID, userID); errors.Is(err, errNoMember) {
		return nil
	} else if err != nil {
		return err
	}
	m, err := st.GetMemberRole(ctx, dbq.GetMemberRoleParams{OrgID: p.OrgID, UserID: userID})
	if err != nil || !m.Removed {
		return err
	}
	if err := lockAlone(ctx, st, p.OrgID, userID); err != nil {
		return err
	}
	if err := st.VoidUserTokens(ctx, dbq.VoidUserTokensParams{UserID: userID, Kind: tokenEmailChange, OrgID: &p.OrgID}); err != nil {
		return err
	}
	if err := st.LockMemberAgents(ctx, dbq.LockMemberAgentsParams{OrgID: p.OrgID, UserID: userID}); err != nil {
		return err
	}
	if _, _, err := s.deprov.TerminateSessions(ctx, tx, p.OrgID, userID, "removed"); err != nil { // finds the agent runs that go with the membership
		return err
	}
	if err := st.DeleteMembership(ctx, dbq.DeleteMembershipParams{OrgID: p.OrgID, UserID: userID}); err != nil {
		return err
	}
	return writeMemberAudit(ctx, tx, "member.remove", p.OrgID, p.UserID, userID, nil)
}
