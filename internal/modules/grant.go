package modules

import (
	"context"
	"slices"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk"
)

// Grant is what orgID may use of f: what the license grants and the plan of
// orgID has. A frozen plan takes Configure away; so does an unknown one,
// which leaves protections running but opens no settings and is marked
// PlanUnknown. No organization, no grant. Without a source of plans it is the
// license alone. A plan that is not cached takes up to 2 s, also when ctx
// ends. A cached one costs no query and no allocation.
func (h *Host) Grant(ctx context.Context, orgID uuid.UUID, f sdk.Feature) sdk.Grant {
	enforce, configure := h.cfg.Grant(string(f))
	if !enforce || orgID == uuid.Nil {
		return sdk.Grant{}
	}
	if !h.cfg.Plans.HasSource() { // The plan without a source lacks a deprecated Module.Feature outside sdk.Features
		return sdk.Grant{Enforce: true, Configure: configure}
	}
	plan, known := h.cfg.Plans.Get(ctx, orgID)
	if ctx.Err() != nil { // Get may have stopped waiting: what it knew by then must not widen the grant
		plan, known = h.cfg.Plans.Get(context.WithoutCancel(ctx), orgID)
	}
	switch {
	case !known:
		return sdk.Grant{Enforce: true, PlanUnknown: true}
	case !slices.Contains(plan.Features, f):
		return sdk.Grant{}
	}
	return sdk.Grant{Enforce: true, Configure: configure && plan.State != sdk.PlanFrozen}
}

// Grants are the enforced grants of orgID by feature: those of sdk.Features
// and of the modules.
func (h *Host) Grants(ctx context.Context, orgID uuid.UUID) map[sdk.Feature]sdk.Grant {
	features := sdk.Features()
	for _, m := range h.mods {
		features = append(features, featuresOf(m.m)...)
	}
	out := map[sdk.Feature]sdk.Grant{}
	for _, f := range features {
		if g := h.Grant(ctx, orgID, f); g.Enforce {
			out[f] = g
		}
	}
	return out
}

func (m *module) Grant(ctx context.Context, orgID uuid.UUID, f sdk.Feature) sdk.Grant {
	return m.host.Grant(ctx, orgID, f)
}

// orgGrant is the module grant of orgID: the OR of the grants of the
// module's features.
func (m *module) orgGrant(ctx context.Context, orgID uuid.UUID) sdk.Grant {
	return grantOf(m.m, func(f sdk.Feature) sdk.Grant { return m.host.Grant(ctx, orgID, f) })
}

// AddOrgPlans makes p the source of plans, unless the server started with one
// (app.Options.OrgPlans, only in tests), which stays. p is asked whatever the grant of
// its module: a module that lost its license must not hand every organization
// all the features of the license.
func (m *module) AddOrgPlans(p sdk.OrgPlans) {
	m.mustInit("AddOrgPlans")
	if p == nil {
		panic("sdk: nil org plans")
	}
	if m.host.cfg.Plans.AddSource(p) != nil {
		panic("sdk: OrgPlans already registered")
	}
}
