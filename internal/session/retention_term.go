package session

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/dbx"
)

// errPlanChanged means that the plan by which a recording is due was invalidated.
var errPlanChanged = errors.New("plan changed")

// PlanKeep asks for the plan of an organization, before a transaction starts
// (Ruling T3-c). keep gives, inside a transaction, how long the organization
// keeps its recordings: the shorter of setting and its plan, 0 for ever.
// confirmed returns an error once that plan is out of date. After an error of
// any of them nothing is deleted by the plan.
type PlanKeep func(ctx context.Context, orgID uuid.UUID) (keep func(ctx context.Context, tx pgx.Tx, setting time.Duration) (time.Duration, error), confirmed func() error, err error)

// planTerm is how long the plan of an organization keeps its recordings.
type planTerm struct {
	keep      time.Duration // 0: the plan sets none
	confirmed func() error  // nil: keep is 0, no plan has a say
}

// check returns an error when the plan was invalidated since the term was read.
func (t planTerm) check() error {
	if t.confirmed == nil {
		return nil
	}
	return t.confirmed()
}

// term reads the term of the plan of o. After an error the plan is left out
// for the rest of the pass and not asked for again.
func (p *retentionPass) term(ctx context.Context, o *orgRecordings) (planTerm, error) {
	if p.keep == nil || o.unplanned {
		return planTerm{}, nil
	}
	var d time.Duration
	keep, confirmed, err := p.keep(ctx, o.id)
	if err == nil {
		err = dbx.System(ctx, p.pool, dbx.ReasonRetention, func(tx pgx.Tx) (err error) {
			d, err = keep(ctx, tx, 0)
			return err
		})
	}
	if err != nil {
		o.unplanned = true
		return planTerm{}, err
	}
	if d == 0 {
		return planTerm{}, nil
	}
	return planTerm{keep: d, confirmed: confirmed}, nil
}
