package identity

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// The functions of this file work in the caller's tx, which runs as
// werbot_system. The caller checks who may run them and audits who did it.

// CheckCreateOrganization is the refusal of CreateOrganization for an organization without
// members, and tx is as before: for a caller who counts something before it.
func (s *Service) CheckCreateOrganization(ctx context.Context, tx pgx.Tx, name string) error {
	try, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	_, refusal := s.CreateOrganization(ctx, try, name, uuid.Nil)
	if err := try.Rollback(ctx); err != nil {
		return err
	}
	return refusal
}

// CreateOrganization creates the organization name with default settings and
// returns its id; ownerUserID becomes its owner, uuid.Nil leaves it without
// members. ErrInvalidArgument: checkName refuses the name. ErrNotFound: the account of the
// owner is gone. ErrFailedPrecondition: it is the second organization, and nobody could
// manage the installation any more.
func (s *Service) CreateOrganization(ctx context.Context, tx pgx.Tx, name string, ownerUserID uuid.UUID) (uuid.UUID, error) {
	if err := s.checkName("organization name", name); err != nil {
		return uuid.Nil, err
	}
	managed, err := managesAlone(ctx, tx)
	if err != nil {
		return uuid.Nil, err
	}
	orgID, err := createOrganization(ctx, newStore(tx), name, ownerUserID)
	if err != nil || !managed {
		return orgID, err
	}
	remains, err := orgstate.AdminRemains(ctx, tx, uuid.Nil, uuid.Nil)
	if err == nil && !remains {
		err = errSecondOrganization
	}
	if err != nil {
		return uuid.Nil, err
	}
	return orgID, nil
}

func createOrganization(ctx context.Context, st *dbq.Queries, name string, ownerUserID uuid.UUID) (uuid.UUID, error) {
	orgID, err := st.CreateOrganization(ctx, name)
	if err != nil {
		return uuid.Nil, err
	}
	if err := st.CreateOrgSetting(ctx, orgID); err != nil {
		return uuid.Nil, err
	}
	if ownerUserID == uuid.Nil {
		return orgID, nil
	}
	err = st.CreateMembership(ctx, dbq.CreateMembershipParams{OrgID: orgID, UserID: ownerUserID, Role: principal.RoleOwner})
	if isForeignKeyViolation(err) { // the account has been deleted meanwhile
		return uuid.Nil, fmt.Errorf("user not found: %w", apperr.ErrNotFound)
	}
	return orgID, err
}

// DeleteUser deletes the account with email in every organization and returns
// its id. An unknown email is ErrNotFound; the sole owner of an organization
// and the last instance admin are ErrFailedPrecondition. Each organization of
// the user gets a member.remove by the system: its audit log shows that the
// member is gone, not which instance admin did it nor from where. LearnAccountPlans comes before tx.
func (s *Service) DeleteUser(ctx context.Context, tx pgx.Tx, email string) (uuid.UUID, error) {
	st := newStore(tx)
	userID, err := st.UserIDByEmail(ctx, normalizeEmail(email))
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, fmt.Errorf("user not found: %w", apperr.ErrNotFound)
	}
	if err != nil {
		return uuid.Nil, err
	}
	if err := s.ensureAccountMayGo(ctx, tx, userID); err != nil {
		return uuid.Nil, err
	}
	orgs, err := s.deleteAccount(clientip.Hide(ctx), tx, userID)
	if err != nil {
		return uuid.Nil, err
	}
	for _, m := range orgs {
		if err := systemMemberAudit(ctx, tx, "member.remove", m.OrgID, userID, map[string]any{"reason": "account_deleted"}); err != nil {
			return uuid.Nil, err
		}
	}
	return userID, nil
}

// deleteAccount deletes userID, whom ensureDeletable let go in the same
// transaction, and returns the organizations that lost the member. It locks
// the memberships, then the agents, of every organization before the cascade
// reaches them. The support access of the account ends after that and before the
// account (DeprovisionDeps.EndSupportAccess), so its organization is not one of them;
// what is left to do then has a limit (dbx.EndingSupport).
func (s *Service) deleteAccount(ctx context.Context, tx pgx.Tx, userID uuid.UUID) ([]dbq.LockUserMembershipsRow, error) {
	st := newStore(tx)
	orgs, err := st.LockUserMemberships(ctx, userID)
	if err != nil {
		return nil, err
	}
	if err := st.LockUserAgents(ctx, userID); err != nil {
		return nil, err
	}
	if tx, err = dbx.EndingSupport(ctx, tx, uuid.Nil, userID); err != nil {
		return nil, err
	}
	if s.deprov.EndSupportAccess != nil {
		if err := s.deprov.EndSupportAccess(ctx, tx, userID); err != nil {
			return nil, err
		}
	}
	return orgs, newStore(tx).DeleteUser(ctx, userID)
}

// DeleteOrphanedAccounts deletes the accounts of userIDs, the members of an
// organization that tx has deleted, that belong to no organization any more, and
// returns how many. An instance admin stays. The caller has the lock of the installation.
// Support access is no membership here: it ends with the account.
func (s *Service) DeleteOrphanedAccounts(ctx context.Context, tx pgx.Tx, userIDs []uuid.UUID) (deleted int, err error) {
	for _, id := range userIDs {
		gone, err := s.deleteOrphan(ctx, tx, id)
		if err != nil {
			return 0, err
		}
		if gone {
			deleted++
		}
	}
	return deleted, nil
}

// deleteOrphan is DeleteOrphanedAccounts for one account. The first look leaves out
// whoever has another organization, so that nothing of it is locked while the next account
// is; the second one counts, under the lock of the account, which every new membership
// needs: whoever joins another organization at the same moment stays.
func (s *Service) deleteOrphan(ctx context.Context, tx pgx.Tx, userID uuid.UUID) (deleted bool, err error) {
	st := newStore(tx)
	if orphaned, err := st.IsOrphaned(ctx, userID); err != nil || !orphaned {
		return false, err
	}
	switch err := ensureDeletable(ctx, tx, userID); {
	case errors.Is(err, apperr.ErrNotFound), errors.Is(err, apperr.ErrFailedPrecondition):
		return false, nil
	case err != nil:
		return false, err
	}
	if orphaned, err := st.IsOrphaned(ctx, userID); err != nil || !orphaned {
		return false, err
	}
	_, err = s.deleteAccount(ctx, tx, userID)
	return err == nil, err
}
