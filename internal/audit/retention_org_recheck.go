package audit

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/sdk/recordings"
)

// errPlanLonger became true while a day was deleted.
var errPlanLonger = errors.New("the plan keeps longer now")

// deleteChecked is deleteDay up to cutoff. When it deleted rows it reads the
// cutoff again and then the holds, which stay as they are until the commit: a new hold
// of the organization, holds that cannot be read or are being changed, and a
// plan that was invalidated or keeps longer are errors, which roll the day and its
// export.gap back.
func (r *OrgRetention) deleteChecked(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, table eventTable, pass *tablePass, cutoff func(pgx.Tx) (time.Time, error), windows []recordings.Window) (int64, error) {
	before, err := cutoff(tx)
	if err != nil {
		return 0, err
	}
	n, err := deleteDay(ctx, tx, orgID, table, pass, before, ofOrg(windows, orgID))
	if err != nil || n == 0 {
		return 0, err
	}
	again, err := cutoff(tx)
	if err == nil && again.Before(before) {
		err = errPlanLonger
	}
	if err != nil {
		return 0, err
	}
	return n, r.stillFree(ctx, tx, orgID, windows)
}

// stillFree returns errNewHold when there is a hold of orgID that is not in seen. Its
// window does not count, because an event can have been written days after it happened, or
// before by the clock of a gateway that is ahead: the next run, which knows the hold,
// looks closer.
func (r *OrgRetention) stillFree(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, seen []recordings.Window) error {
	added, err := r.holds.lock(ctx, tx, seen)
	if err == nil && len(ofOrg(added, orgID)) > 0 {
		err = errNewHold
	}
	return err
}
