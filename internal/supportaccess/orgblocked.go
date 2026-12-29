package supportaccess

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/supportaccess/dbq"
)

// blockWait is how long a block takes from the first entry that it ends to its last
// statement: an owner of a child who ends one waits behind it, as with a deletion. It is
// much longer than that of a deletion, because nothing else ends the entries: a parent with
// very many of them could not be blocked. 1,000 with a live session each took 3 to more than
// 5 seconds on a busy server of 8 cores, 2,500 took 10.
const blockWait = 30 * time.Second

// LockEntrants locks the accounts of everybody whom the organization parentID has in its
// children, or who waits to get in, in the order of their ids. A block of parentID does it
// before it locks the organization, for OrgBlocked.
func (s *Service) LockEntrants(ctx context.Context, tx pgx.Tx, parentID uuid.UUID) error {
	q := dbq.New(tx)
	rows, err := q.OpenEntries(ctx, &parentID)
	if err != nil {
		return err
	}
	ids := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		ids[i] = *r.RequestedBy // there is one while the request is open
	}
	return q.LockAccounts(ctx, ids)
}

// OrgBlocked ends every entry of the organization parentID, which is being blocked in tx,
// into its children, and lets the requests that wait expire: no owner of a child approves
// one any more. The audit logs of the child and of the installation get an event for each.
// Support of the installation in the children goes on. Nothing brings the entries back.
//
// It returns tx to go on with, which has a limit when an entry was ended (blockWait). tx has
// the locks of LockEntrants and then that of parentID, under which no entry comes
// (parentOpen). One that came between the two is as in OrgDeleted.
func (s *Service) OrgBlocked(ctx context.Context, tx pgx.Tx, parentID uuid.UUID) (pgx.Tx, error) {
	q := dbq.New(tx)
	locked, err := q.LockEntrantsNow(ctx, &parentID)
	if err != nil {
		return nil, err
	}
	rows, err := q.OpenEntries(ctx, &parentID)
	if err != nil || len(rows) == 0 {
		return tx, err
	}
	tx = dbx.Within(tx, blockWait)
	for _, row := range rows {
		if !slices.Contains(locked, *row.RequestedBy) {
			return nil, errRequesterBusy
		}
		c := deleted(row.Status, "msp_blocked")
		c.both = true
		if _, err := s.close(ctx, tx, fromRow(row), c); err != nil {
			return nil, fmt.Errorf("supportaccess: end %s: %w", row.ID, err)
		}
	}
	return tx, nil
}

// parentOpen refuses an entry of the organization parent when it is blocked, and keeps a
// block waiting until tx ends: it then sees the entry and ends it. The gate has refused the
// person before, but the request can have waited since. No other state of parent is a
// refusal.
func parentOpen(ctx context.Context, tx pgx.Tx, parent uuid.UUID) error {
	err := orgstate.RequireActive(ctx, tx, parent)
	if errors.Is(err, orgstate.ErrBlocked) || !errors.Is(err, apperr.ErrFailedPrecondition) {
		return err
	}
	return nil
}
