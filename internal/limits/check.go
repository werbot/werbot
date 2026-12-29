package limits

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/werbot/werbot/internal/limits/dbq"
	"github.com/werbot/werbot/sdk"
)

// WindowDays is how many UTC days, today included, somebody active or new
// takes a place.
const WindowDays = 30

// Check is CheckSubject for something that is not known yet.
func (o Org) Check(ctx context.Context, tx pgx.Tx, l sdk.Limit) error {
	return o.CheckSubject(ctx, tx, l, uuid.Nil)
}

// CheckSubject returns a *LimitError when no place is left under l for one
// more; subjectID passes if it was active in the last 30 days. After any
// other error the creation must not go on either. A limit that counts
// nothing is nil, but for own_storage: it is reached at 0 and passes above,
// whatever exists, and needs no lock.
//
// The creation belongs in tx after the check: a lock on the organization and
// the limit holds back other checks until tx ends. Two rules keep creations
// from waiting for each other for ever: check before the insert and before
// any other lock another creation may hold (LockOrgPools), and check one
// limit per transaction. tx is READ COMMITTED, as dbx opens it: the count
// sees what the holder of the lock before committed. For child_organizations tx runs as
// werbot_system: an organization does not see its children.
func (o Org) CheckSubject(ctx context.Context, tx pgx.Tx, l sdk.Limit, subjectID uuid.UUID) error {
	return o.check(ctx, tx, time.Now(), l, subjectID)
}

func (o Org) check(ctx context.Context, tx pgx.Tx, now time.Time, l sdk.Limit, subjectID uuid.UUID) error {
	count := counters[l]
	if count == nil && l != sdk.LimitOwnStorage {
		return nil
	}
	limit, limited, err := o.Value(ctx, tx, l)
	switch {
	case err != nil || !limited, l == sdk.LimitOwnStorage && limit > 0:
		return err
	case l == sdk.LimitOwnStorage:
		return &LimitError{l}
	}
	return o.checkCount(ctx, tx, now, l, limit, subjectID, count)
}

// checkCount returns a *LimitError when count finds limit places taken.
func (o Org) checkCount(ctx context.Context, tx pgx.Tx, now time.Time, l sdk.Limit, limit int64, subjectID uuid.UUID, count counter) error {
	q := dbq.New(tx)
	if err := q.LockLimit(ctx, fmt.Sprintf("werbot_limit:%s:%s", o.id, l)); err != nil {
		return fmt.Errorf("limits: lock %s: %w", l, err)
	}
	used, known, err := count(ctx, q, now, o.id, subjectID)
	if err != nil {
		return fmt.Errorf("limits: count %s: %w", l, err)
	}
	if known || used < limit {
		return nil
	}
	return &LimitError{l}
}

// counter counts the places taken in orgID; known means that subjectID is
// active and holds one of them.
type counter func(ctx context.Context, q *dbq.Queries, now time.Time, orgID, subjectID uuid.UUID) (used int64, known bool, err error)

// counters are the limits a creation is checked against.
var counters = map[sdk.Limit]counter{
	sdk.LimitActiveHumans: func(ctx context.Context, q *dbq.Queries, now time.Time, orgID, subjectID uuid.UUID) (int64, bool, error) {
		firstDay, since := window(now)
		row, err := q.CountHumans(ctx, dbq.CountHumansParams{OrgID: orgID, Subject: subjectID, FirstDay: firstDay, Since: since})
		return row.Used, row.Known, err
	},
	sdk.LimitActiveAgents: func(ctx context.Context, q *dbq.Queries, now time.Time, orgID, subjectID uuid.UUID) (int64, bool, error) {
		firstDay, since := window(now)
		row, err := q.CountAgents(ctx, dbq.CountAgentsParams{OrgID: orgID, Subject: subjectID, FirstDay: firstDay, Since: since})
		return row.Used, row.Known, err
	},
	sdk.LimitGatewayPools: func(ctx context.Context, q *dbq.Queries, _ time.Time, orgID, _ uuid.UUID) (int64, bool, error) {
		used, err := q.CountPools(ctx, orgID)
		return used, false, err
	},
	sdk.LimitRelayConnections: func(ctx context.Context, q *dbq.Queries, _ time.Time, orgID, _ uuid.UUID) (int64, bool, error) {
		used, err := q.CountRelaySessions(ctx, orgID)
		return used, false, err
	},
	sdk.LimitChildOrganizations: func(ctx context.Context, q *dbq.Queries, _ time.Time, orgID, _ uuid.UUID) (int64, bool, error) {
		used, err := q.CountChildren(ctx, orgID)
		return used, false, err
	},
}

// window returns the first UTC day of the window that ends on the day of now
// and the time since when somebody is new.
func window(now time.Time) (firstDay pgtype.Date, since time.Time) {
	return pgtype.Date{Time: now.UTC().AddDate(0, 0, 1-WindowDays), Valid: true}, now.Add(-WindowDays * day)
}
