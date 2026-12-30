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
)

// ErrParentNotFound refuses a child whose parent is not an open session of
// the same organization, instance, user and resource, was asked to end
// (TerminateSession, TerminateUserSessions) or is a child itself.
var ErrParentNotFound = fmt.Errorf("%w: parent session not found", apperr.ErrNotFound)

// childArgs refuses a child session of another kind than exec and terminal
// and one that names an app session: only its parent serves one.
func (p *Start) childArgs() error {
	if p.Kind != "exec" && p.Kind != "terminal" {
		return fmt.Errorf("child session kind must be exec or terminal: %w", apperr.ErrInvalidArgument)
	}
	if p.AppSessionID != nil {
		return fmt.Errorf("child session names an app session: %w", apperr.ErrInvalidArgument)
	}
	return nil
}

// admit runs the Guard of p, then takes the front, transport, client address
// and agent run of a child from its parent, which stays open until tx ends.
// The parent is locked after the agent run of the Guard, as the revoke paths do.
func (p *Start) admit(ctx context.Context, tx pgx.Tx) error {
	if p.Guard != nil {
		if err := p.Guard(ctx, tx); err != nil {
			return err
		}
	}
	if p.ParentID == nil {
		return nil
	}
	parent, err := openParent(ctx, tx, dbq.OpenParentSessionParams{ID: *p.ParentID, OrgID: p.OrgID, InstanceID: p.InstanceID,
		UserID: p.UserID, ResourceID: p.ResourceID})
	if err != nil {
		return err
	}
	p.Front, p.Transport, p.ClientIP, p.AgentRunID = parent.Front, parent.Transport, parent.ClientIp, parent.AgentRunID
	return nil
}

// ParentRun returns the agent run of the open session parentID that a child
// of userID on resourceID may start under, nil for a person's; else
// ErrParentNotFound. Start checks the parent again.
func (s *Service) ParentRun(ctx context.Context, orgID, instanceID, userID, resourceID, parentID uuid.UUID) (run *uuid.UUID, err error) {
	err = dbx.InOrg(ctx, s.pool, orgID, userID, func(tx pgx.Tx) error {
		parent, err := openParent(ctx, tx, dbq.OpenParentSessionParams{ID: parentID, OrgID: orgID, InstanceID: instanceID,
			UserID: userID, ResourceID: resourceID})
		run = parent.AgentRunID
		return err
	})
	return run, err
}

func openParent(ctx context.Context, tx pgx.Tx, arg dbq.OpenParentSessionParams) (dbq.OpenParentSessionRow, error) {
	row, err := dbq.New(tx).OpenParentSession(ctx, arg)
	if errors.Is(err, pgx.ErrNoRows) {
		return row, ErrParentNotFound
	}
	return row, err
}
