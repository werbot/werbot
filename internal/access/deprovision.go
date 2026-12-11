package access

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/access/dbq"
	"github.com/werbot/werbot/sdk"
)

// RevokeMemberAccess revokes, in tx, every live grant of userID in orgID and
// cancels every pending request of the user there, each audited by the
// system with reason "deprovision" (access.grant.revoke,
// access.request.cancel), and tells the channels of each canceled request
// in tx. A second call finds nothing and writes nothing.
func (s *Service) RevokeMemberAccess(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID) error {
	q := dbq.New(tx)
	grants, err := q.RevokeMemberGrants(ctx, dbq.RevokeMemberGrantsParams{OrgID: orgID, UserID: userID})
	if err != nil {
		return err
	}
	for _, g := range grants {
		data := map[string]any{"user_id": userID, "resource_id": g.ResourceID, "reason": "deprovision"}
		if err := auditAs(ctx, tx, orgID, "system", nil, "access.grant.revoke", "access_grant", g.ID, data); err != nil {
			return err
		}
	}
	requests, err := q.CancelMemberRequests(ctx, dbq.CancelMemberRequestsParams{OrgID: orgID, UserID: userID})
	if err != nil {
		return err
	}
	for _, id := range requests {
		if err := auditAs(ctx, tx, orgID, "system", nil, "access.request.cancel", "approval", id, map[string]any{"reason": "deprovision"}); err != nil {
			return err
		}
		if err := s.channelEvent(ctx, tx, sdk.NotifyApproval, Approval{ID: id, OrgID: orgID}, nil); err != nil {
			return err
		}
	}
	return nil
}
