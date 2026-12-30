//go:build !windows

package main

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk"
)

// compat45 uses the plans of stage 45: a source of organization plans, the
// grant of an organization, its active people and agents and its limits.
func init() {
	sdk.Register(sdk.Module{Name: "compat45", Init: initServer45})
}

// plans45 is a plan source of the module.
type plans45 struct{}

func (plans45) Plan(context.Context, uuid.UUID) (sdk.Plan, error) {
	return sdk.Plan{Name: "free", Features: []sdk.Feature{sdk.FeatureSAML}, State: sdk.PlanFree,
		Limits: map[sdk.Limit]int64{sdk.LimitActiveHumans: 5}}, nil
}

func initServer45(ctx context.Context, h sdk.Host) error {
	h.AddOrgPlans(plans45{})
	org := uuid.New()
	if g := h.Grant(ctx, org, sdk.FeatureSAML); g.Configure && (!g.Enforce || g.PlanUnknown) {
		return errors.New("a grant to configure what does not run or nobody confirmed")
	}
	now := time.Now()
	c, err := h.Usage().Active(ctx, org, now.AddDate(0, 0, -29), now)
	if err != nil {
		return err
	}
	_ = c.Humans + c.Agents
	if err := h.Limits().Check(ctx, org, sdk.LimitActiveHumans); !errors.Is(err, sdk.ErrLimitReached) {
		return err
	}
	return nil
}
