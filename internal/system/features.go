package system

import (
	"context"
	"slices"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/license"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// Editions GetFeatures answers.
const (
	editionCommunity  = "community"
	editionEnterprise = "enterprise"
)

// GetFeatures returns the edition, the license state, and the features, plan
// and LLM of the caller's organization; any member, not agent tokens. Only
// instance admins get the expiry, the limits and the usage of the license,
// only owners and admins the limits and the usage of the organization, unless it is
// blocked; outbound says who gets what about a held server.
func (s *Service) GetFeatures(ctx context.Context, _ *connect.Request[werbotv1.GetFeaturesRequest]) (*connect.Response[werbotv1.GetFeaturesResponse], error) {
	p, err := principal.Require(ctx)
	if err == nil && p.IsAgent() {
		err = apperr.ErrPermissionDenied
	}
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	out, err := s.features(ctx, p)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(out), nil
}

func (s *Service) features(ctx context.Context, p principal.Principal) (*werbotv1.GetFeaturesResponse, error) {
	out := &werbotv1.GetFeaturesResponse{Edition: editionCommunity, Status: string(license.StatusNone)}
	if s.cfg.Enterprise {
		out.Edition = editionEnterprise
	}
	if l := s.cfg.Licenses; l != nil {
		st := l.Current()
		out.Status, out.Features = string(st.Status), st.Payload.Features
		if p.InstanceAdmin {
			if err := l.details(ctx, st, out); err != nil {
				return nil, err
			}
		}
	}
	if s.cfg.LLMConfigured != nil {
		ok, err := s.cfg.LLMConfigured(ctx, p.OrgID)
		if err != nil {
			return nil, err
		}
		out.LlmConfigured = ok
	}
	var err error
	if out.Outbound, err = s.outbound(ctx, p); err != nil {
		return nil, err
	}
	return out, s.orgPlan(ctx, p, out)
}

// orgPlan keeps in out the features the caller's organization may use and
// adds its plan.
func (s *Service) orgPlan(ctx context.Context, p principal.Principal, out *werbotv1.GetFeaturesResponse) error {
	if s.cfg.OrgPlan == nil {
		return nil
	}
	plan, err := s.cfg.OrgPlan(ctx, p.OrgID, p.Manager() && p.OrgState != orgstate.Blocked)
	if err != nil {
		return err
	}
	if plan.Granted != nil { // a clone: out.Features is the slice of the license state
		out.Features = slices.DeleteFunc(slices.Clone(out.Features), func(f string) bool { return !plan.Granted[f] })
	}
	out.Plan, out.PlanState, out.PlanLimits, out.UsagePeriod = plan.Name, plan.State, plan.Limits, plan.Usage
	return nil
}

// details adds the expiry and the limits of the license state st and the
// last usage count to out.
func (l *Licenses) details(ctx context.Context, st license.State, out *werbotv1.GetFeaturesResponse) error {
	if st.Status != license.StatusNone {
		out.ExpiresAt, out.Limits = timestamppb.New(st.Payload.ExpiresAt), limitsToProto(st.Payload.Limits)
	}
	u, err := l.activeUsage(ctx)
	if err != nil {
		return err
	}
	out.Usage = &werbotv1.LicenseUsage{ActiveUsers: u.ActiveUsers, ActiveAgents: u.ActiveAgents}
	if u.UsageAt != nil {
		out.Usage.ComputedAt = timestamppb.New(*u.UsageAt)
	}
	return nil
}
