package identity

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// Reactivate enables userID's disabled membership in orgID in the caller's
// tx and audits member.reactivate by the system. Role and teams stay as
// they were; no session is restored, and what is left of an earlier access ends first
// (endRest). An enabled member is left as is, and one whose removal is not finished is
// refused (ErrRemoving). An
// organization that is not active refuses (orgstate.RequireActive), and one
// without a place left in the plan with a limits.LimitError; as to the plan, see
// Provision. A temporary member is errSupportMember.
func (s *Service) Reactivate(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID, source string) error {
	if err := checkSource(source); err != nil {
		return err
	}
	lock := func(st *dbq.Queries) error {
		m, err := lockMember(ctx, st, orgID, userID)
		if err == nil && m.support {
			err = errSupportMember
		}
		return err
	}
	return s.enableMember(ctx, tx, s.cfg.PlanLimits.For(ctx, orgID), orgID, userID, lock, func() error {
		return systemMemberAudit(ctx, tx, "member.reactivate", orgID, userID, map[string]any{"source": source})
	})
}

// ReactivateMember is Reactivate by p, an owner or admin of the organization;
// only an owner reactivates an owner.
func (s *Service) ReactivateMember(ctx context.Context, p principal.Principal, userID uuid.UUID) error {
	if !p.Manager() {
		return fmt.Errorf("owner or admin only: %w", apperr.ErrPermissionDenied)
	}
	org := s.cfg.PlanLimits.For(ctx, p.OrgID)
	return s.changeMembers(ctx, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		lock := func(st *dbq.Queries) error {
			_, err := lockTarget(ctx, st, p, userID)
			return err
		}
		return s.enableMember(ctx, tx, org, p.OrgID, userID, lock, func() error {
			return writeMemberAudit(ctx, tx, "member.reactivate", p.OrgID, p.UserID, userID, map[string]any{"source": "ui"})
		})
	})
}

// enableMember enables userID's disabled membership in orgID, which lock
// locks, and then runs audit; an enabled member is left as is and not audited.
// The place in the plan and the state of the organization are checked first
// because of the lock order (limit, organization, owners, member), but a refusal
// counts only once lock let the caller in and the member is disabled, that of the
// state before that of the plan. A savepoint undoes a refused look at the state:
// the organization is not locked while lock waits, and tx stays usable. An access request that
// is open since before the disabling is waited for (lockAlone): what it leaves behind ends too.
func (s *Service) enableMember(ctx context.Context, tx pgx.Tx, org limits.Org, orgID, userID uuid.UUID, lock func(*dbq.Queries) error, audit func() error) error {
	full := org.CheckSubject(ctx, tx, sdk.LimitActiveHumans, userID)
	if full != nil && !errors.Is(full, sdk.ErrLimitReached) {
		return full
	}
	inactive := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error { //nolint:forbidigo // savepoint on the caller's tx, not a pool
		return orgstate.RequireActive(ctx, sp, orgID)
	})
	st := newStore(tx)
	if err := lock(st); err != nil {
		return err
	}
	m, err := st.GetMemberRole(ctx, dbq.GetMemberRoleParams{OrgID: orgID, UserID: userID})
	if err != nil || !m.Disabled {
		return err
	}
	if refused := cmp.Or(removing(m), inactive, full); refused != nil {
		return refused
	}
	if err := lockAlone(ctx, st, orgID, userID); err != nil {
		return err
	}
	if err := s.endRest(ctx, tx, orgID, userID); err != nil {
		return err
	}
	if _, err := st.EnableMembership(ctx, dbq.EnableMembershipParams{OrgID: orgID, UserID: userID}); err != nil {
		return err
	}
	return audit()
}

// removing is ErrRemoving for a member between the two steps of a removal, else nil.
func removing(m dbq.GetMemberRoleRow) error {
	if m.Removed {
		return ErrRemoving
	}
	return nil
}
