package system

import (
	"context"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/license"
	"github.com/werbot/werbot/internal/platform/principal"
)

// Editions GetFeatures answers.
const (
	editionCommunity  = "community"
	editionEnterprise = "enterprise"
)

// GetFeatures returns the edition, the license state and usage, and whether
// the caller's organization has an LLM; any member, not agent tokens.
func (s *Service) GetFeatures(ctx context.Context, _ *connect.Request[werbotv1.GetFeaturesRequest]) (*connect.Response[werbotv1.GetFeaturesResponse], error) {
	p, err := principal.Require(ctx)
	if err == nil && p.IsAgent() {
		err = apperr.ErrPermissionDenied
	}
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	out, err := s.features(ctx, p.OrgID)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(out), nil
}

func (s *Service) features(ctx context.Context, orgID uuid.UUID) (*werbotv1.GetFeaturesResponse, error) {
	out := &werbotv1.GetFeaturesResponse{Edition: editionCommunity, Status: string(license.StatusNone)}
	if s.cfg.Enterprise {
		out.Edition = editionEnterprise
	}
	if l := s.cfg.Licenses; l != nil {
		st := l.Current()
		out.Status = string(st.Status)
		if st.Status != license.StatusNone {
			out.ExpiresAt, out.Features = timestamppb.New(st.Payload.ExpiresAt), st.Payload.Features
			out.Limits = limitsToProto(st.Payload.Limits)
		}
		u, err := l.activeUsage(ctx)
		if err != nil {
			return nil, err
		}
		out.Usage = &werbotv1.LicenseUsage{ActiveUsers: u.ActiveUsers, ActiveAgents: u.ActiveAgents}
		if u.UsageAt != nil {
			out.Usage.ComputedAt = timestamppb.New(*u.UsageAt)
		}
	}
	if s.cfg.LLMConfigured != nil {
		ok, err := s.cfg.LLMConfigured(ctx, orgID)
		if err != nil {
			return nil, err
		}
		out.LlmConfigured = ok
	}
	return out, nil
}
