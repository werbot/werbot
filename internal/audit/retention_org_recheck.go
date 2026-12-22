package audit

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/sdk/recordings"
)

// What became true while a day was deleted.
var (
	errPlanLonger = errors.New("the plan keeps longer now")
	errHeld       = errors.New("a legal hold was set meanwhile")
)

// holdsAgainTimeout bounds the second read of the hold windows, which needs
// a second connection while the transaction of the day has the first one.
const holdsAgainTimeout = 5 * time.Second

// deletedDay is what deleteDay deleted: rows written before to, of events not
// before event; a zero event is not known.
type deletedDay struct {
	rows      int64
	event, to time.Time
}

// deleteChecked is deleteDay up to cutoff. When it deleted rows it reads the
// hold windows and the cutoff again, as close to the commit as it can: a hold
// that protects the day by now, windows that cannot be read, and a plan that
// was invalidated or keeps longer are errors, which roll the day and its
// export.gap back. A hold that is set after that read, milliseconds before
// the commit, does not save the day.
func (r *OrgRetention) deleteChecked(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, table eventTable, pass *tablePass, cutoff func(pgx.Tx) (time.Time, error), windows []recordings.Window) (int64, error) {
	before, err := cutoff(tx)
	if err != nil {
		return 0, err
	}
	d, err := deleteDay(ctx, tx, orgID, table, pass, before, windows)
	if err != nil || d.rows == 0 {
		return 0, err
	}
	if err := r.stillFree(ctx, orgID, d); err != nil {
		return 0, err
	}
	again, err := cutoff(tx)
	if err == nil && again.Before(before) {
		err = errPlanLonger
	}
	return d.rows, err
}

// stillFree returns errHeld when a hold window protects a part of d by now. A
// day deleted without holds has no known event: then a window that ended
// before the day counts too, because a query in it can have been written
// later, and the next run, which knows the window, looks closer.
func (r *OrgRetention) stillFree(ctx context.Context, orgID uuid.UUID, d deletedDay) error {
	ctx, cancel := context.WithTimeout(ctx, holdsAgainTimeout)
	defer cancel()
	windows, err := r.windows(ctx)
	if err == nil && beforeHolds(windows, orgID, d.event, d.to).Before(d.to) {
		err = errHeld
	}
	return err
}

// windows reads the hold windows of every organization.
func (r *OrgRetention) windows(ctx context.Context) ([]recordings.Window, error) {
	if r.holds == nil {
		return nil, nil
	}
	windows, err := r.holds(ctx)
	if err != nil {
		return nil, fmt.Errorf("hold windows: %w", err)
	}
	return windows, nil
}
