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
// An expired temporary membership is refused as a missing one everywhere.
var ErrMembershipDisabled = fmt.Errorf("membership disabled: %w", apperr.ErrPermissionDenied)

// DisabledMembers returns the users of orgID whose membership is disabled or
// expired and those of people who have none, in ascending id order. It implements
// policy.MemberSource.
func (s *Service) DisabledMembers(ctx context.Context, orgID uuid.UUID, people []uuid.UUID) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	err := dbx.ReadInOrg(s.pool, orgID, uuid.Nil, func(rd *dbx.Read) (err error) {
		ids, err = newStore(rd).DisabledMembers(ctx, dbq.DisabledMembersParams{OrgID: orgID, People: people})
		return err
	})
	return ids, err
}

// lockLoginMember returns the member userID of orgID for a session about to open
// there; a disabled, expired or missing membership is ErrMembershipDisabled. It
// holds the user and the membership until the transaction ends. Every sign-in
// locks in this order: lockLoginMember, ssoRequired, the second factor,
// createSession. One that a password opens calls recheckPassword too. The lock
// is shared: to change the user later in the transaction, take LockUser first.
//
// replaced is the session that the new one takes the place of (uuid.Nil: none). It is
// locked here only before a temporary membership: whoever disables the person at home has
// ended it and then waits for the access (support_access_over), and who waits for it
// must not keep others from ending the access. For a regular membership it stays the
// last lock (switchSession).
func lockLoginMember(ctx context.Context, st *dbq.Queries, orgID, userID, replaced uuid.UUID) (dbq.LockLoginMemberRow, error) {
	r, err := st.LockLoginMember(ctx, dbq.LockLoginMemberParams{OrgID: orgID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) { // support, or no member
		if err := st.ShareUser(ctx, userID); err != nil {
			return dbq.LockLoginMemberRow{}, err
		}
		if err := st.LockReplacedSession(ctx, replaced); err != nil {
			return dbq.LockLoginMemberRow{}, err
		}
		if err := st.QueueForSwitch(ctx, dbq.QueueForSwitchParams{OrgID: orgID, UserID: userID}); err != nil {
			return dbq.LockLoginMemberRow{}, err
		}
		r, err = st.LockLoginMember(ctx, dbq.LockLoginMemberParams{OrgID: orgID, UserID: userID, Support: true})
	}
	switch {
	case errors.Is(err, pgx.ErrNoRows) || err == nil && r.Disabled:
		return dbq.LockLoginMemberRow{}, ErrMembershipDisabled
	case err != nil:
		return dbq.LockLoginMemberRow{}, err
	}
	return r, nil
}
