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

// RelayCapability is reported among the connectors of a gateway instance that
// accepts relayed SSH streams.
const RelayCapability = "ssh-relay"

// errRelayPool is the one answer for every pool p cannot reach through the
// relay, so it tells nothing about the pool.
var errRelayPool = fmt.Errorf("gateway pool not found: %w", apperr.ErrNotFound)

// CheckRelayPool reports whether p can reach the SSH input of the pool poolID
// through the server. A pool of another organization, an unknown one, one with
// the relay off and one without an online instance that reports
// RelayCapability are the same apperr.ErrNotFound.
func (s *Service) CheckRelayPool(ctx context.Context, p principal.Principal, poolID uuid.UUID) error {
	err := dbx.ReadInOrg(s.pool, p.OrgID, p.UserID, func(r *dbx.Read) error {
		_, err := relayInstance(ctx, newStore(r), p.OrgID, poolID)
		return err
	})
	return ticketErr("check relay pool", err)
}

// CreateRelayTicket issues a ticket for one SSH connection of p, who may be an
// agent run (the ticket is then its sponsor's), to a random online instance of
// the pool poolID that reports RelayCapability. A pool CheckRelayPool refuses
// gets the same error. The gateway authenticates the SSH client and decides on
// access; the ticket is not audited (session.start is).
func (s *Service) CreateRelayTicket(ctx context.Context, p principal.Principal, poolID, target uuid.UUID) (StreamTicket, error) {
	var tk StreamTicket
	err := dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		st := newStore(tx)
		instance, err := relayInstance(ctx, st, p.OrgID, poolID)
		if err != nil {
			return err
		}
		tk, err = insertTicket(ctx, st, p, dbq.InsertStreamTicketParams{Mode: "relay", GatewayInstanceID: instance, TargetServerID: target})
		return err
	})
	return tk, ticketErr("relay ticket", err)
}

// relayInstance is a random online instance of the pool that accepts relayed
// SSH streams; errRelayPool without one.
func relayInstance(ctx context.Context, st *dbq.Queries, orgID, poolID uuid.UUID) (uuid.UUID, error) {
	id, err := st.RelayInstance(ctx, dbq.RelayInstanceParams{GatewayID: poolID, OrgID: orgID, Capability: RelayCapability})
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, errRelayPool
	}
	return id, err
}
