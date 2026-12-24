package access

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/access/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/rate"
)

// errSupportBreakGlass refuses a break-glass request of support (bySupport).
var errSupportBreakGlass = denied("support access cannot use break-glass")

// SupportAsksPerMinute is how many access requests one person of support makes per minute,
// by hand or by an agent: each one writes to every approver, and the end of the support
// access waits for the lock of the membership that each one takes until its commit.
const SupportAsksPerMinute = 30

// limitSupport counts a request of p when p is support, before the transaction that locks
// the membership. Past SupportAsksPerMinute it is apperr.ErrResourceExhausted; a rate store
// error refuses too (fail-closed).
func (s *Service) limitSupport(ctx context.Context, p principal.Principal) error {
	if p.SupportRequestID == nil {
		return nil
	}
	ok, err := rate.Allow(ctx, s.pool, "access_request:"+p.UserID.String(), SupportAsksPerMinute, time.Minute)
	if err == nil && !ok {
		err = apperr.ErrResourceExhausted
	}
	return err
}

// errSupportAsking refuses an access request of support beside another one (supportPlace).
var errSupportAsking = fmt.Errorf("another request of yours is still being created, try again: %w", apperr.ErrResourceExhausted)

// supportPlace lets a person of support create one access request at a time where hooks run,
// by hand or by an agent and in all organizations together: a hook may wait for a vendor in
// the transaction of the request, whose connection of the pool the end of the support access
// needs too. done gives the place back. Each replica counts for itself.
func (s *Service) supportPlace(ctx context.Context, p principal.Principal) (done func(), err error) {
	if p.SupportRequestID == nil || len(s.ActiveHooks(ctx, p.OrgID)) == 0 {
		return func() {}, nil
	}
	if _, taken := s.asking.LoadOrStore(p.UserID, true); taken {
		return nil, errSupportAsking
	}
	return func() { s.asking.Delete(p.UserID) }, nil
}

// createTx runs a new access request inside the transaction: policy lookup, then an
// instant approval (auto, break-glass, auto conditions holding on attrs; never for
// support) or a pending request with mail to approvers.
func (s *Service) createTx(ctx context.Context, st *dbq.Queries, tx pgx.Tx, a *Approval, in CreateRequestInput, set Settings, attrs map[string]any) error {
	e, err := loadEvaluator(ctx, st, a.OrgID)
	if err != nil {
		return err
	}
	ts := e.targetsOf(a.ResourceID, a.Selector)
	if err := checkRequestTargets(*a, ts); err != nil {
		return err
	}
	t, err := requestTerms(e, *a)
	if err != nil {
		return err
	}
	if a.Duration, err = grantDuration(in.Duration, t, set.GrantMaxTTL, set.GrantDefaultTTL, a.BreakGlass); err != nil {
		return err
	}
	a.PolicyID = &t.PolicyID
	if e.bySupport(*a) {
		return s.createPending(ctx, st, tx, e, a, t, set)
	}
	if a.BreakGlass || t.Auto {
		return s.createApproved(ctx, st, tx, e, a, ts, nil)
	}
	ms, _ := e.matches(*a)
	if byCondition, ok := s.autoByCondition(ms, attrs); ok {
		return s.createApproved(ctx, st, tx, e, a, ts, byCondition)
	}
	return s.createPending(ctx, st, tx, e, a, t, set)
}

// checkRequestTargets refuses a request that covers no resource.
func checkRequestTargets(a Approval, ts []target) error {
	switch {
	case len(ts) == 0 && a.ResourceID != nil:
		return fmt.Errorf("resource not found: %w", apperr.ErrNotFound)
	case len(ts) == 0:
		return invalid("no resources match selector")
	}
	return nil
}

// requestTerms returns the policy terms of a, or refuses it when none apply or the reason is missing.
func requestTerms(e evaluator, a Approval) (terms, error) {
	t, ok := e.terms(a)
	switch {
	case a.BreakGlass && e.bySupport(a):
		return terms{}, errSupportBreakGlass
	case !ok && a.BreakGlass:
		return terms{}, denied("break-glass is not allowed for this resource")
	case !ok:
		return terms{}, denied("no approval policy matches this request")
	case a.Reason == "" && (t.RequireReason || a.BreakGlass):
		return terms{}, invalid("reason is required")
	}
	return t, nil
}

// createPending stores a as pending, audits it, runs the hooks, tells the
// channels and mails its approvers.
func (s *Service) createPending(ctx context.Context, st *dbq.Queries, tx pgx.Tx, e evaluator, a *Approval, t terms, set Settings) error {
	to, err := s.storePending(ctx, st, tx, e, a, e.approvers(*a, t), set.RequestPendingTTL)
	if err != nil {
		return err
	}
	s.setView(e, a)
	if err := audit(ctx, tx, a.OrgID, a.RequesterID, "access.request.create", "approval", a.ID, createData(*a, nil)); err != nil {
		return err
	}
	if to, err = s.started(ctx, st, tx, a, to); err != nil {
		return err
	}
	if err := s.pendingEvent(ctx, tx, *a, to); err != nil {
		return err
	}
	return s.mail(ctx, tx, to, "access_request", s.requestMail(e, *a, a.Duration))
}
