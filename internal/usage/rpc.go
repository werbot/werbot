package usage

import (
	"context"
	"time"

	"connectrpc.com/connect"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/rpcid"
)

// GetUsage returns the people and agents active in the caller's organization.
func (s *Service) GetUsage(ctx context.Context, req *connect.Request[werbotv1.GetUsageRequest]) (*connect.Response[werbotv1.GetUsageResponse], error) {
	r, err := s.read(ctx, req.Msg)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	out := &werbotv1.GetUsageResponse{Humans: r.Humans, Agents: r.Agents, Subjects: make([]*werbotv1.UsageSubject, len(r.Subjects))}
	for i, sub := range r.Subjects {
		out.Subjects[i] = &werbotv1.UsageSubject{Kind: string(sub.Kind), Id: sub.ID.String(), Name: sub.Name,
			LastDay: sub.LastDay.Format(time.DateOnly)}
	}
	return connect.NewResponse(out), nil
}

// read checks the caller, then the request, and reports on its period.
func (s *Service) read(ctx context.Context, req *werbotv1.GetUsageRequest) (report, error) {
	p, err := reader(ctx)
	if err != nil {
		return report{}, err
	}
	from, err := rpcid.OptionalTime(req.GetFrom())
	if err != nil {
		return report{}, err
	}
	to, err := rpcid.OptionalTime(req.GetTo())
	if err != nil {
		return report{}, err
	}
	return s.report(ctx, p, from, to)
}
