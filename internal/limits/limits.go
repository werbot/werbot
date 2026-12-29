package limits

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/limits/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
)

// day is the unit of the retention limits.
const day = 24 * time.Hour

// LimitError is the refusal of a creation: errors.Is finds
// sdk.ErrLimitReached and apperr.ErrFailedPrecondition.
type LimitError struct{ Limit sdk.Limit }

func (e *LimitError) Error() string {
	if e.Limit == sdk.LimitChildOrganizations {
		return fmt.Sprintf("%s: %s: this limit ends after the first payment, which can take up to a day to arrive", sdk.ErrLimitReached, e.Limit)
	}
	return fmt.Sprintf("%s: %s", sdk.ErrLimitReached, e.Limit)
}

// Unwrap returns the two sentinels.
func (e *LimitError) Unwrap() []error {
	return []error{sdk.ErrLimitReached, apperr.ErrFailedPrecondition}
}

// Service gives the limits of organizations (For). A nil Service has none.
type Service struct {
	plans   *Plans
	cloud   func() bool // whether the license has the feature cloud; nil: no
	ignored sync.Map    // ignoredKey → struct{}: the warnings given
}

type ignoredKey struct {
	org   uuid.UUID
	limit sdk.Limit
}

// New returns the limits set by plans and by org_limit.
func New(plans *Plans) *Service { return &Service{plans: plans} }

// HasSource reports whether plans come from a source, for which For can wait.
func (s *Service) HasSource() bool { return s != nil && s.plans.HasSource() }

// SetCloud gives Cloud the answer of the license, before the server serves.
func (s *Service) SetCloud(licensed func() bool) { s.cloud = licensed }

// Cloud reports whether this installation is a cloud, where anybody may sign up and every
// organization has a plan of its own: plans come from a source and the license has the
// feature cloud. A source alone is no sign of it, for every server with the module cloud has
// one. It asks no source, so it can be called in a transaction.
func (s *Service) Cloud() bool { return s.HasSource() && s.cloud != nil && s.cloud() }

// Org is an organization with the limits of its plan, as For found them. The
// zero Org has no limits, whatever org_limit says; a nil Service and an
// unknown plan give one, in a cloud with Free.
type Org struct {
	svc    *Service // nil: no limits
	id     uuid.UUID
	limits map[sdk.Limit]int64
	free   bool
	err    error // the caller of For gave up: no limit can be read

	invalidated func() bool // of ForDeletion: the plan is out of date by now
}

// Confirmed returns ErrPlanUnconfirmed once the plan of an Org of ForDeletion
// was invalidated: what was not deleted by then stays.
func (o Org) Confirmed() error {
	if o.invalidated != nil && o.invalidated() {
		return fmt.Errorf("%w: changed meanwhile", ErrPlanUnconfirmed)
	}
	return nil
}

// For asks for the plan of orgID, which can take 2 s. Call it once per
// operation and before the transaction starts: the source of plans may need
// a connection of the same pool, and creations that hold them all while they
// wait would leave the plan unknown and themselves without a limit. When ctx
// has ended, every method of the Org that needs a limit returns its error.
func (s *Service) For(ctx context.Context, orgID uuid.UUID) Org {
	if s == nil {
		return Org{}
	}
	plan, known := s.plans.Get(ctx, orgID)
	if err := ctx.Err(); err != nil {
		return Org{svc: s, err: fmt.Errorf("limits: read plan: %w", err)}
	}
	if !known {
		return Org{free: s.Cloud()}
	}
	return Org{svc: s, id: orgID, limits: plan.Limits, free: plan.State == sdk.PlanFree}
}

// Free reports whether the plan of the organization has the state free. In a cloud an
// unknown plan counts as free too: a stranger may be on it. Elsewhere it does not.
func (o Org) Free() bool { return o.free }

// Value returns the limit l: the smaller of the plan and org_limit. limited
// is false when neither sets one. A value of a counting limit is at least 0,
// one of a retention limit at least 1. As in every method of Org, tx runs in
// the same organization or as werbot_system.
func (o Org) Value(ctx context.Context, tx pgx.Tx, l sdk.Limit) (value int64, limited bool, err error) {
	if o.svc == nil || o.err != nil {
		return 0, false, o.err
	}
	values, err := dbq.New(tx).GetOrgLimit(ctx, dbq.GetOrgLimitParams{OrgID: o.id, LimitKey: string(l)})
	if err != nil {
		return 0, false, fmt.Errorf("limits: read %s: %w", l, err)
	}
	if v, ok := o.limits[l]; ok {
		values = append(values, v)
	}
	value, limited = o.smallest(ctx, l, values)
	return value, limited, nil
}

// Values is Value for every limit that the plan or org_limit names, in one
// query; a limit without a value is missing. An Org without limits gives nil.
func (o Org) Values(ctx context.Context, tx pgx.Tx) (map[sdk.Limit]int64, error) {
	if o.svc == nil || o.err != nil {
		return nil, o.err
	}
	rows, err := dbq.New(tx).ListOrgLimits(ctx, o.id)
	if err != nil {
		return nil, fmt.Errorf("limits: read: %w", err)
	}
	named := map[sdk.Limit][]int64{}
	for l, v := range o.limits {
		named[l] = []int64{v}
	}
	for _, r := range rows {
		named[sdk.Limit(r.Limit)] = append(named[sdk.Limit(r.Limit)], r.Value)
	}
	out := map[sdk.Limit]int64{}
	for l, values := range named {
		if v, limited := o.smallest(ctx, l, values); limited {
			out[l] = v
		}
	}
	return out, nil
}

// smallest is the limit l of values, those of the plan and of org_limit.
func (o Org) smallest(ctx context.Context, l sdk.Limit, values []int64) (int64, bool) {
	if l == sdk.LimitAuditRetentionDays || l == sdk.LimitRecordingRetentionDays {
		values = slices.DeleteFunc(values, func(v int64) bool { return o.svc.ignore(ctx, o.id, l, v) })
	}
	if len(values) == 0 {
		return 0, false
	}
	return max(slices.Min(values), 0), true
}

// ignore reports a retention below 1 day: a wrong value never deletes data.
// It warns once per organization and limit.
func (s *Service) ignore(ctx context.Context, orgID uuid.UUID, l sdk.Limit, days int64) bool {
	if days >= 1 {
		return false
	}
	if _, warned := s.ignored.LoadOrStore(ignoredKey{orgID, l}, struct{}{}); !warned {
		s.plans.logger.WarnContext(ctx, "plan retention ignored", "org_id", orgID, "limit", l, "value", days)
	}
	return true
}

// Retention returns the shorter of setting and the retention limit l; 0
// keeps for ever. With an error it returns setting: delete nothing then. An
// Org of ForDeletion gives the error of Confirmed.
func (o Org) Retention(ctx context.Context, tx pgx.Tx, l sdk.Limit, setting time.Duration) (time.Duration, error) {
	days, limited, err := o.Value(ctx, tx, l)
	if err == nil {
		err = o.Confirmed()
	}
	if err != nil || !limited || days > math.MaxInt64/int64(day) { // longer than a Duration holds: no limit
		return setting, err
	}
	if keep := time.Duration(days) * day; setting == 0 || keep < setting {
		return keep, nil
	}
	return setting, nil
}
