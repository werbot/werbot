package supportaccess

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/supportaccess/dbq"
)

// notAdmin is why an access and a request are over whose person is no instance admin any
// more, as support_access_over says it.
const notAdmin = "requester_not_admin"

// AdminRemoved lets the requests of userID that wait expire, for whoever takes the right
// of an instance admin away in tx, which runs as werbot_system and has the lock of the
// account: an approval of the same moment is over, or waits and finds no request. An
// access that goes on is not closed here: it ends at the commit (support_access_over),
// and Expire closes it.
func (s *Service) AdminRemoved(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error {
	rows, err := dbq.New(tx).OpenRequests(ctx, dbq.OpenRequestsParams{RequestedBy: &userID})
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.Status != statusPending {
			continue
		}
		if _, err := s.close(ctx, tx, fromRow(row), deleted(row.Status, notAdmin)); err != nil {
			return err
		}
	}
	return nil
}
