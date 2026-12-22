package session

import (
	"context"
	"errors"
	"fmt"
	"net/netip"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/session/dbq"
)

// OpenSession is an open session as a gateway instance serves it: the
// member (an agent's sponsor), the resource, the client's address, for
// an agent its run, and for an https session its app session.
type OpenSession struct {
	UserID, ResourceID uuid.UUID
	ClientIP           netip.Addr
	AgentRunID         *uuid.UUID // nil for a person
	AppSessionID       *uuid.UUID // nil but for an https session
}

// OpenSession returns open session id of orgID served by instanceID. A
// session of another instance is ErrPermissionDenied, an ended one
// ErrFailedPrecondition, none (or one without its user or resource, or a child)
// ErrNotFound.
func (s *Service) OpenSession(ctx context.Context, orgID, instanceID, id uuid.UUID) (OpenSession, error) {
	var row dbq.OpenSessionRow
	err := dbx.ReadInOrg(s.pool, orgID, uuid.Nil, func(r *dbx.Read) (err error) {
		row, err = newStore(r).OpenSession(ctx, dbq.OpenSessionParams{ID: id, OrgID: orgID, InstanceID: instanceID})
		return err
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return OpenSession{}, fmt.Errorf("session not found: %w", apperr.ErrNotFound)
	case err != nil:
		return OpenSession{}, err
	case !row.OwnInstance:
		return OpenSession{}, fmt.Errorf("session of another gateway instance: %w", apperr.ErrPermissionDenied)
	case row.Ended:
		return OpenSession{}, fmt.Errorf("session ended: %w", apperr.ErrFailedPrecondition)
	}
	return OpenSession{UserID: row.UserID, ResourceID: row.ResourceID, ClientIP: row.ClientIp, AgentRunID: row.AgentRunID,
		AppSessionID: row.AppSessionID}, nil
}
