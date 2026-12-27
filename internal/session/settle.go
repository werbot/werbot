package session

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/session/dbq"
)

// listDelay is how old the list of a heartbeat may be when it decides about sessions: one
// that started within it can be missing because the gateway wrote the list before.
// A list waits for the heartbeat before it and for the database, up to 45 s each
// (tunnel.HeartbeatTimeout). Only a longer series of slow heartbeats exceeds it.
const listDelay = 2 * time.Minute

// Settle brings the sessions of instanceID in line with active, the ones its heartbeat
// says it runs. One among them that the server ended without a real end (EndLost, EndMissing)
// is open again, with a session.found event; any other lost one is over. Open sessions that active leaves out end as
// EndMissing. It returns the sessions that somebody asked to end and whose end the
// gateway has not reported: they are asked again. A heartbeat that changes nothing
// writes nothing.
func (s *Service) Settle(ctx context.Context, orgID, instanceID uuid.UUID, active []uuid.UUID) (asked []uuid.UUID, err error) {
	var row dbq.InstanceSessionsRow
	err = dbx.ReadInOrg(s.pool, orgID, uuid.Nil, func(r *dbx.Read) (err error) {
		row, err = newStore(r).InstanceSessions(ctx, dbq.InstanceSessionsParams{OrgID: orgID, InstanceID: instanceID, Active: active, ListDelaySecs: listDelay.Seconds()})
		return err
	})
	if err != nil {
		return nil, err
	}
	if row.Lost {
		if err := s.findLost(ctx, orgID, instanceID, active); err != nil {
			return row.Asked, err
		}
	}
	if row.Missing {
		_, err = s.EndMissing(ctx, orgID, instanceID, active, reasonGatewayLost)
	}
	return row.Asked, err
}

// findLost opens the sessions of instanceID without a real end that are in active again and
// forgets that the others were lost.
func (s *Service) findLost(ctx context.Context, orgID, instanceID uuid.UUID, active []uuid.UUID) error {
	return dbx.InOrg(ctx, s.pool, orgID, uuid.Nil, func(tx pgx.Tx) error {
		st := newStore(tx)
		found, err := st.FindLostSessions(ctx, dbq.FindLostSessionsParams{OrgID: orgID, InstanceID: instanceID, Active: active})
		if err != nil {
			return err
		}
		if err := st.ForgetLostSessions(ctx, dbq.ForgetLostSessionsParams{OrgID: orgID, InstanceID: instanceID, Active: active, ListDelaySecs: listDelay.Seconds()}); err != nil || len(found) == 0 {
			return err
		}
		return auditlog.WriteSessions(ctx, tx, auditlog.Event{OrgID: &orgID, ActorKind: "gateway", Action: "session.found"}, found)
	})
}

// ForgetLost is Settle for a gateway that the server turns away: a lost session of
// instanceID that is not in active is over. One that it still runs stays lost.
func (s *Service) ForgetLost(ctx context.Context, orgID, instanceID uuid.UUID, active []uuid.UUID) error {
	return dbx.InOrg(ctx, s.pool, orgID, uuid.Nil, func(tx pgx.Tx) error {
		return newStore(tx).ForgetLostSessions(ctx, dbq.ForgetLostSessionsParams{OrgID: orgID, InstanceID: instanceID, Active: active, ListDelaySecs: listDelay.Seconds()})
	})
}
