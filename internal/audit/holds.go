package audit

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/sdk/recordings"
)

// Holds are the legal holds that keep events; a nil *Holds has none.
type Holds struct {
	// Windows returns the ranges of the active holds of every organization, those of
	// Lock among them. It is asked outside of a transaction.
	Windows func(context.Context) ([]recordings.Window, error)
	// Lock reads the ranges that the database has in tx. Nobody can set or change one
	// there before tx ends. It does not wait for a hold that is being set: that is an
	// error with the code of a lock timeout.
	Lock func(context.Context, pgx.Tx) ([]recordings.Window, error)
}

func (h *Holds) windows(ctx context.Context) ([]recordings.Window, error) {
	if h == nil {
		return nil, nil
	}
	windows, err := h.Windows(ctx)
	if err != nil {
		return nil, fmt.Errorf("hold windows: %w", err)
	}
	return windows, nil
}

var (
	errHeld      = errors.New("a legal hold covers it")
	errNewHold   = errors.New("a legal hold was set meanwhile")
	errHoldsBusy = errors.New("a legal hold is being set or changed")
)

// lock is Lock without the windows in seen; errHoldsBusy when it would have to wait.
func (h *Holds) lock(ctx context.Context, tx pgx.Tx, seen []recordings.Window) ([]recordings.Window, error) {
	if h == nil {
		return nil, nil
	}
	windows, err := h.Lock(ctx, tx)
	if isLockTimeout(err) {
		return nil, errHoldsBusy
	}
	if err != nil {
		return nil, fmt.Errorf("hold windows: %w", err)
	}
	return without(windows, seen), nil
}

// without returns windows but those in seen.
func without(windows, seen []recordings.Window) (added []recordings.Window) {
	for _, w := range windows {
		if !slices.ContainsFunc(seen, func(s recordings.Window) bool {
			return s.OrgID == w.OrgID && s.From.Equal(w.From) && s.To.Equal(w.To)
		}) {
			added = append(added, w)
		}
	}
	return added
}

// ofOrg returns the windows that hold events of orgID. A window without an
// organization holds every one.
func ofOrg(windows []recordings.Window, orgID uuid.UUID) (own []recordings.Window) {
	for _, w := range windows {
		if w.OrgID == orgID || w.OrgID == uuid.Nil {
			own = append(own, recordings.Window{OrgID: orgID, From: w.From, To: w.To})
		}
	}
	return own
}

// Which rows e happened within w, for events that are written later than they happen, or
// earlier by the clock of a gateway that is ahead.
const (
	heldQuery = "e.t BETWEEN w.since AND w.until"
	// "at" is the time of the gateway, of a refusal (session.Deny) or a check of
	// agent_readonly (inventory.ReportHealth), in the format of both. A
	// secret.fetch is written when its session closes and has no time: it can have been at
	// any time of the session, and at any time at all without the session.
	heldAudit = `((e.data->>'at') COLLATE "C" BETWEEN to_char(w.since AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
			AND to_char(w.until AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
		OR e.action = 'secret.fetch' AND e.created_at >= w.since AND NOT EXISTS (SELECT 1 FROM session s
			WHERE s.org_id = e.org_id AND s.id = (e.data->>'session_id')::uuid AND s.started_at > w.until))`
)

// openEnd stands for the end of a window that has none.
var openEnd = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)

// heldRow reports whether table has a row that happened within a window of its
// organization, of the rows that only selects with args from $4 on ("": all). When the
// row was written does not count.
func heldRow(ctx context.Context, tx pgx.Tx, table eventTable, windows []recordings.Window, only string, args ...any) (held bool, err error) {
	if len(windows) == 0 {
		return false, nil
	}
	orgs, since, until := make([]uuid.UUID, len(windows)), make([]time.Time, len(windows)), make([]time.Time, len(windows))
	for i, w := range windows {
		orgs[i], since[i], until[i] = w.OrgID, w.From, w.To
		if w.To.IsZero() {
			until[i] = openEnd
		}
	}
	// LIMIT keeps the planner from a join that reads the whole table: each window asks
	// the index of its organization.
	err = tx.QueryRow(ctx, `WITH given AS (SELECT * FROM unnest($1::uuid[], $2::timestamptz[], $3::timestamptz[]) AS g(org_id, since, until)),
		w AS (SELECT * FROM given WHERE org_id <> '00000000-0000-0000-0000-000000000000'
			UNION SELECT o.id, g.since, g.until FROM given g CROSS JOIN organization o WHERE g.org_id = '00000000-0000-0000-0000-000000000000')
		SELECT EXISTS (SELECT 1 FROM w CROSS JOIN LATERAL (
			SELECT 1 FROM `+pgx.Identifier{table.name}.Sanitize()+` e WHERE e.org_id = w.org_id AND `+table.held+only+` LIMIT 1) r)`,
		append([]any{orgs, since, until}, args...)...).Scan(&held)
	return held, err
}
