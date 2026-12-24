package supportaccess

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/supportaccess/dbq"
)

// errRequesterBusy: a request came while the deletion waited for the organization, and
// somebody else has the account of the requester.
var errRequesterBusy = fmt.Errorf("the account of a support requester is in use, try again later: %w", apperr.ErrUnavailable)

// LockRequesters locks the accounts of everybody with an open request to orgID, in the
// order of their ids. The deletion of the organization does it before it locks the
// organization, for OrgDeleted.
func (s *Service) LockRequesters(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error {
	rows, err := dbq.New(tx).OpenRequests(ctx, dbq.OpenRequestsParams{OrgID: &orgID})
	if err != nil {
		return err
	}
	ids := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		ids[i] = *r.RequestedBy // there is one while the request is open
	}
	return dbq.New(tx).LockAccounts(ctx, ids)
}

// OrgDeleted ends every active access to orgID, which is being deleted in tx, and lets
// the requests that wait expire. Both audit logs, of the organization and of the
// installation, get an event for each. Nothing brings them back when the organization is
// restored: that takes a new request.
//
// tx has the locks of LockRequesters and then that of the organization, under which no
// request comes and none starts. The account of one that came between the two is locked
// here without waiting, because it goes before the organization in the order of the
// locks: when somebody else has it, OrgDeleted refuses, and tx changes nothing.
func (s *Service) OrgDeleted(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error {
	q := dbq.New(tx)
	locked, err := q.LockRequestersNow(ctx, orgID)
	if err != nil {
		return err
	}
	rows, err := q.OpenRequests(ctx, dbq.OpenRequestsParams{OrgID: &orgID})
	if err != nil {
		return err
	}
	for _, row := range rows {
		if !slices.Contains(locked, *row.RequestedBy) {
			return errRequesterBusy
		}
		c := deleted(row.Status, "organization_deleted")
		r, err := s.close(ctx, tx, fromRow(row), c)
		if err == nil {
			err = auditInstance(ctx, tx, r, c.by, c.verb, c.data())
		}
		if err != nil {
			return fmt.Errorf("supportaccess: end %s: %w", row.ID, err)
		}
	}
	return nil
}
