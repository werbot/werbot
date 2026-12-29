package limits

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk"
)

// ErrPlanUnconfirmed means that the source did not give the plan of an
// organization now, whatever is known from before.
var ErrPlanUnconfirmed = errors.New("limits: org plan not confirmed")

// ForDeletion is For for work that deletes data: it asks the source again,
// for a change may not have reached this server, and trusts neither a cached
// nor a last known plan. Without an answer within 2 s, or when the plan was
// invalidated meanwhile, it returns ErrPlanUnconfirmed: delete nothing then.
// An invalidation after the answer ends the Org (Confirmed). The cache stays
// as it is. A nil Service has no limits.
func (s *Service) ForDeletion(ctx context.Context, orgID uuid.UUID) (Org, error) {
	if s == nil {
		return Org{}, nil
	}
	plan, invalidated, err := s.plans.confirm(ctx, orgID)
	if err != nil {
		return Org{}, err
	}
	org := Org{svc: s, id: orgID, limits: plan.Limits, free: plan.State == sdk.PlanFree, invalidated: invalidated}
	if err := org.Confirmed(); err != nil {
		return Org{}, err
	}
	return org, nil
}

// confirm asks the source for the plan of orgID, past the cache; defaultPlan
// without a source. invalidated reports an invalidation since the question.
// The error names only the kind of a failure: the text of the source may hold
// secrets.
func (p *Plans) confirm(ctx context.Context, orgID uuid.UUID) (plan sdk.Plan, invalidated func() bool, err error) {
	p.mu.RLock()
	src := p.source
	p.mu.RUnlock()
	if src == nil {
		return p.open, nil, nil
	}
	e, gen := p.entry(orgID) // counts the invalidations from here on
	ctx, cancel := context.WithTimeout(ctx, sourceTimeout)
	defer cancel()
	var answer sdk.Plan
	answered := make(chan error, 1)
	go func() {
		given, err := ask(ctx, src, orgID)
		answer = given
		answered <- err
	}()
	select {
	case err = <-answered:
	case <-ctx.Done(): // a source that ignores its context is left behind
		err = ctx.Err()
	}
	if err != nil {
		return sdk.Plan{}, nil, fmt.Errorf("%w: %s", ErrPlanUnconfirmed, cause(err))
	}
	return answer, func() bool {
		p.mu.RLock()
		defer p.mu.RUnlock()
		return e.gen != gen
	}, nil
}
