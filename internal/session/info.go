package session

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/session/dbq"
	"github.com/werbot/werbot/sdk"
)

// sessionInfo reads session $1 of organization $2 with its resource and
// whether its query events are complete: no querylog recording, or a
// finished one without a pending querylog.ingest job of the session; then whether its
// gateway is away, whether it has a recording and whether it is a child (endUnknown). Not a
// sqlc query: river_job is not in the sqlc schema.
const sessionInfo = `SELECT s.id, s.org_id, s.resource_id, s.user_id, s.agent_run_id,
	coalesce(r.name, ''), coalesce(r.type, ''), s.kind, coalesce(s.command, ''), coalesce(s.end_reason, ''),
	coalesce(s.classes, '{}'),
	coalesce((SELECT jsonb_object_agg(l.key, l.value) FROM resource_label l
		WHERE l.org_id = s.org_id AND l.resource_id = s.resource_id), '{}'),
	s.started_at, s.ended_at, s.queries,
	NOT EXISTS (SELECT 1 FROM recording rec
		WHERE rec.session_id = s.id AND rec.org_id = s.org_id AND rec.format = 'querylog'
		  AND (rec.final_hash IS NULL OR EXISTS (SELECT 1 FROM river_job j
		       WHERE j.kind = 'querylog.ingest' AND j.args->>'session_id' = s.id::text
		         AND j.state IN ('available', 'scheduled', 'running', 'retryable', 'pending')))),
	s.lost_at IS NOT NULL AND s.gateway_instance_id IS NOT NULL,
	EXISTS (SELECT 1 FROM recording rec WHERE rec.session_id = s.id AND rec.org_id = s.org_id), s.parent_id IS NOT NULL
FROM session s
LEFT JOIN resource r ON r.id = s.resource_id AND r.org_id = s.org_id
WHERE s.id = $1 AND s.org_id = $2`

// Info returns session id of orgID (sdk.Sessions.Get); another
// organization's or an unknown session is apperr.ErrNotFound.
func (s *Service) Info(ctx context.Context, orgID, id uuid.UUID) (sdk.SessionInfo, error) {
	var info sdk.SessionInfo
	err := dbx.ReadInOrg(s.pool, orgID, uuid.Nil, func(r *dbx.Read) (err error) {
		info, err = readInfo(ctx, r, orgID, id)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return sdk.SessionInfo{}, fmt.Errorf("session not found: %w", apperr.ErrNotFound)
	}
	return info, err
}

// readInfo reads session id of orgID with one statement on q.
func readInfo(ctx context.Context, q dbq.DBTX, orgID, id uuid.UUID) (sdk.SessionInfo, error) {
	var i sdk.SessionInfo
	var resourceID, userID *uuid.UUID
	var away, stored, child bool
	err := q.QueryRow(ctx, sessionInfo, id, orgID).Scan(&i.ID, &i.OrgID, &resourceID, &userID, &i.AgentRunID,
		&i.ResourceName, &i.ResourceType, &i.Kind, &i.Command, &i.EndReason, &i.Classes, &i.ResourceLabels,
		&i.StartedAt, &i.EndedAt, &i.Queries, &i.EventsComplete, &away, &stored, &child)
	if err != nil {
		return sdk.SessionInfo{}, err
	}
	if resourceID != nil {
		i.ResourceID = *resourceID
	}
	if userID != nil {
		i.UserID = *userID
	}
	i.EndUnknown = endUnknown(i.EndReason, away, stored, child, i.ResourceType, i.Kind)
	return i, nil
}
