package session

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session/dbq"
)

// errAskSupport ends a try of Start before it commits: p.Support decides first.
var errAskSupport = errors.New("session of support is not decided")

// startSupport asks p.Support and then starts the session p of support. Only the insert of
// the first try tells that it is one: the start of a regular member has no query for it.
// p.Support reads much, so it runs while no connection is held.
func (s *Service) startSupport(ctx context.Context, p Start) (uuid.UUID, error) {
	if err := p.Support(ctx); err != nil {
		return uuid.Nil, err
	}
	p.Support = nil
	return s.record(ctx, p)
}

// SessionSupport returns the support access request that session id of instanceID on
// resourceID was started by, nil for one of a regular member. Any other session,
// also one of another instance or organization, is ErrNotFound.
func (s *Service) SessionSupport(ctx context.Context, orgID, instanceID, resourceID, id uuid.UUID) (request *uuid.UUID, err error) {
	err = dbx.ReadInOrg(s.pool, orgID, uuid.Nil, func(r *dbx.Read) (err error) {
		request, err = newStore(r).SessionSupportRequest(ctx, dbq.SessionSupportRequestParams{ID: id, OrgID: orgID, InstanceID: instanceID, ResourceID: resourceID})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("session not found: %w", apperr.ErrNotFound)
	}
	return request, err
}

// SupportLeft is how long the support access of p still lasts by the database clock:
// zero once it has ended or was revoked, and for a regular member.
func (s *Service) SupportLeft(ctx context.Context, p principal.Principal) (time.Duration, error) {
	if p.SupportRequestID == nil {
		return 0, nil
	}
	var seconds float64
	err := dbx.ReadInOrg(s.pool, p.OrgID, p.UserID, func(r *dbx.Read) (err error) {
		seconds, err = newStore(r).SupportAccessLeft(ctx, dbq.SupportAccessLeftParams{OrgID: p.OrgID, UserID: p.UserID, SupportRequestID: *p.SupportRequestID})
		return err
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("session: support access: %w", err)
	}
	return time.Duration(seconds * float64(time.Second)), nil
}
