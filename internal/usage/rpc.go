package usage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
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
	from, err := optionalTime(req.GetFrom())
	if err != nil {
		return report{}, err
	}
	to, err := optionalTime(req.GetTo())
	if err != nil {
		return report{}, err
	}
	return s.report(ctx, p, from, to)
}

// optionalTime is nil for an absent timestamp and apperr.ErrInvalidArgument
// for an out-of-range one.
func optionalTime(ts *timestamppb.Timestamp) (*time.Time, error) {
	if ts == nil {
		return nil, nil //nolint:nilnil // left out
	}
	if err := ts.CheckValid(); err != nil {
		return nil, fmt.Errorf("invalid timestamp: %w", errors.Join(apperr.ErrInvalidArgument, err))
	}
	return new(ts.AsTime()), nil
}
