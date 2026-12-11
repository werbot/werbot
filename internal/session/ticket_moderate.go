package session

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session/dbq"
)

// modeModerate is the ticket mode of a moderator joining a live session.
const modeModerate = "moderate"

// CreateModerateTicket issues a moderate ticket of p for the live terminal or
// stream session sessionID of another user, addressed to the session's
// gateway instance and to the server replica target. Whether p may moderate
// it is the caller's check; the ticket is not audited (the module audits the
// join). A session that is not live, not a terminal or stream, of another
// organization or p's own is apperr.ErrNotFound; an agent principal is
// apperr.ErrPermissionDenied.
func (s *Service) CreateModerateTicket(ctx context.Context, p principal.Principal, sessionID, target uuid.UUID) (StreamTicket, error) {
	if p.IsAgent() {
		return StreamTicket{}, errAgentTicket
	}
	var tk StreamTicket
	err := dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		st := newStore(tx)
		instance, err := st.ModeratableSession(ctx, dbq.ModeratableSessionParams{ID: sessionID, OrgID: p.OrgID, UserID: p.UserID})
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("live session not found: %w", apperr.ErrNotFound)
		}
		if err != nil {
			return err
		}
		tk, err = insertTicket(ctx, st, p, dbq.InsertStreamTicketParams{
			Mode: modeModerate, SessionID: &sessionID, GatewayInstanceID: instance, TargetServerID: target})
		return err
	})
	return tk, ticketErr("moderate ticket", err)
}

// ClaimModerateTicket readdresses the unspent, unexpired moderate ticket
// ticketID of p for sessionID to the server replica target holding p's
// WebSocket; only the cookie session that got the ticket claims it. Any
// other ticket is apperr.ErrNotFound and an agent principal
// apperr.ErrPermissionDenied.
func (s *Service) ClaimModerateTicket(ctx context.Context, p principal.Principal, sessionID, ticketID, target uuid.UUID) (StreamTicket, error) {
	if p.IsAgent() {
		return StreamTicket{}, errAgentTicket
	}
	arg := dbq.ClaimModerateTicketParams{Target: target, ID: ticketID, OrgID: p.OrgID, UserID: p.UserID, SessionID: &sessionID}
	if p.SessionID != uuid.Nil {
		arg.UserSessionID = &p.SessionID
	}
	var row dbq.StreamTicket
	err := dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) (err error) {
		row, err = newStore(tx).ClaimModerateTicket(ctx, arg)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return StreamTicket{}, errTicketNotFound
	}
	if err != nil {
		return StreamTicket{}, fmt.Errorf("session: claim moderate ticket: %w", err)
	}
	return ticketOf(row), nil
}
