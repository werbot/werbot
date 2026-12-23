package identity

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// The functions of this file work in the caller's tx, which runs as
// werbot_system. The caller checks who may run them and audits who did it.

// CreateOrganization creates the organization name with default settings and
// returns its id; ownerUserID becomes its owner, uuid.Nil leaves it without
// members.
func (s *Service) CreateOrganization(ctx context.Context, tx pgx.Tx, name string, ownerUserID uuid.UUID) (uuid.UUID, error) {
	st := newStore(tx)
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
	return orgID, st.CreateMembership(ctx, dbq.CreateMembershipParams{OrgID: orgID, UserID: ownerUserID, Role: principal.RoleOwner})
}

// DeleteUser deletes the account with email in every organization and returns
// its id. An unknown email is ErrNotFound; the sole owner of an organization
// and the last instance admin are ErrFailedPrecondition. Each organization of
// the user gets a member.remove by the system: its audit log shows that the
// member is gone, not which instance admin did it.
func (s *Service) DeleteUser(ctx context.Context, tx pgx.Tx, email string) (uuid.UUID, error) {
	st := newStore(tx)
	userID, err := st.UserIDByEmail(ctx, normalizeEmail(email))
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, fmt.Errorf("user not found: %w", apperr.ErrNotFound)
	}
	if err != nil {
		return uuid.Nil, err
	}
	if err := ensureDeletable(ctx, tx, userID); err != nil {
		return uuid.Nil, err
	}
	orgs, err := deleteAccount(ctx, st, userID)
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
// reaches them.
func deleteAccount(ctx context.Context, st *dbq.Queries, userID uuid.UUID) ([]dbq.LockUserMembershipsRow, error) {
	orgs, err := st.LockUserMemberships(ctx, userID)
	if err != nil {
		return nil, err
	}
	if err := st.LockUserAgents(ctx, userID); err != nil {
		return nil, err
	}
	return orgs, st.DeleteUser(ctx, userID)
}
