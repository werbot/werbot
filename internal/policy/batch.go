package policy

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/apperr"
)

// AuthorizeBatch decides reqs on one snapshot of orgID, compiled once, in
// order: each request gets the teams of its user, the country of its ip and
// the blocklist check, an agent's request passes twice (Authorize). Every
// request must come from the ip of the first (else ErrInvalidArgument). A
// snapshot that fails to compile denies them all.
func (s *Service) AuthorizeBatch(ctx context.Context, orgID uuid.UUID, reqs []Request) ([]Decision, error) {
	if len(reqs) == 0 {
		return nil, nil
	}
	ip := reqs[0].IP
	for _, r := range reqs {
		if r.IP != ip {
			return nil, fmt.Errorf("batch requests come from more than one ip: %w", apperr.ErrInvalidArgument)
		}
	}
	snap, blocked, err := s.load(ctx, orgID, ip)
	if err != nil {
		return nil, err
	}
	teams := map[uuid.UUID][]uuid.UUID{}
	for _, r := range reqs {
		if _, ok := teams[r.UserID]; !ok {
			if teams[r.UserID], err = s.deps.Teams.UserTeams(ctx, orgID, r.UserID); err != nil {
				return nil, err
			}
		}
	}
	ps, _, err := Compile(snap)
	if err != nil {
		s.deps.Logger.ErrorContext(ctx, "policy: compile snapshot", "org_id", orgID, "err", err)
	}
	country := s.Country(ip)
	out := make([]Decision, len(reqs))
	for i, r := range reqs {
		r.TeamIDs, r.Country, r.IPBlocked = teams[r.UserID], country, blocked
		out[i] = ps.Authorize(r) // nil ps: error:compile
	}
	return out, nil
}
