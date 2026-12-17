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
)

// ErrMembershipDisabled refuses a member whose membership is disabled
// (membership.disabled_at): no login, session, lookup or token renewal.
var ErrMembershipDisabled = fmt.Errorf("membership disabled: %w", apperr.ErrPermissionDenied)

// DisabledMembers returns the users of orgID whose membership is disabled,
// in ascending id order. It implements policy.MemberSource.
func (s *Service) DisabledMembers(ctx context.Context, orgID uuid.UUID) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	err := dbx.ReadInOrg(s.pool, orgID, uuid.Nil, func(rd *dbx.Read) (err error) {
		ids, err = newStore(rd).DisabledMembers(ctx, orgID)
		return err
	})
	return ids, err
}

// checkEnabled refuses userID when its membership of orgID is disabled; no
// membership is not refused here.
func checkEnabled(ctx context.Context, st *dbq.Queries, orgID, userID uuid.UUID) error {
	r, err := st.GetMemberRole(ctx, dbq.GetMemberRoleParams{OrgID: orgID, UserID: userID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	case err != nil:
		return err
	case r.Disabled:
		return ErrMembershipDisabled
	}
	return nil
}
