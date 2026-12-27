package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/sshca"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/tunnel"
)

// agentOf is the agent run of an agent certificate of sponsor: the run must
// be able to act (agentic.CheckRun) and be the certificate's own agent and
// sponsor's, else the certificate is ErrUnauthenticated.
func agentOf(ctx context.Context, agents *agentic.Service, orgID, sponsor uuid.UUID, id sshca.Identity) (*tunnel.AgentRef, error) {
	run, err := agents.CheckRun(ctx, orgID, *id.RunID)
	if err != nil {
		return nil, err
	}
	if run.AgentID != *id.AgentID || run.SponsorID != sponsor {
		return nil, fmt.Errorf("agent certificate of another run: %w", apperr.ErrUnauthenticated)
	}
	return agentRef(run), nil
}

// agentRef is run as the tunnel names it: its agent, id and database limits.
func agentRef(run agentic.Run) *tunnel.AgentRef {
	return &tunnel.AgentRef{AgentID: run.AgentID, RunID: run.ID, Limits: tunnel.AgentLimits{MaxRows: run.MaxRows,
		MaxResultBytes: run.MaxResultBytes, StatementTimeout: run.StatementTimeout, MaxQueries: run.MaxQueries}}
}

// actionGuard counts an action of the agent run of st in its start
// transaction; nil for a person's session. A session with a command passed the
// policy with it; connector.SFTPCommand only names an SFTP session.
func actionGuard(agents *agentic.Service, st tunnel.SessionStart) func(context.Context, pgx.Tx) error {
	if st.AgentRunID == nil {
		return nil
	}
	in := agentic.ActionInput{OrgID: st.OrgID, RunID: *st.AgentRunID, UserID: st.UserID,
		Command: st.Command != "" && st.Command != connector.SFTPCommand}
	return func(ctx context.Context, tx pgx.Tx) error { return agents.CountAction(ctx, tx, in) }
}

// openWait is how long the start of an agent's session waits for a slot of
// max_concurrent, openRetry the pause before each try: a session counts until
// its gateway has reported the end, which comes after the agent has the result.
// Together well below the 10 s a gateway gives the call. maxWaiting is how many
// starts wait at once on this replica: each try takes a database connection.
const (
	openWait   = 2 * time.Second
	openRetry  = 50 * time.Millisecond
	maxWaiting = 64
)

// startAgent starts the session of an agent run. One with too many open
// sessions may wait for a slot (waitOpen), unless maxWaiting others wait or
// the gateway would not decide the session again afterwards (Rechecks).
func (s tunnelSessions) startAgent(ctx context.Context, start session.Start) (uuid.UUID, error) {
	if err := s.CheckMember(ctx, start); err != nil {
		return uuid.Nil, actionError(err)
	}
	id, err := s.startPlaced(ctx, ctx, start)
	if !errors.Is(err, agentic.ErrTooManyOpen) {
		return id, actionError(err)
	}
	select {
	case s.waiting <- struct{}{}:
		defer func() { <-s.waiting }()
	default:
		return id, actionError(err)
	}
	if ok, _ := s.Rechecks(ctx, start.OrgID, start.InstanceID); !ok { // also after a failed read
		return id, actionError(err)
	}
	id, err = waitOpen(ctx, s.openWait, func(wait context.Context) (uuid.UUID, error) { return s.startPlaced(ctx, wait, start) })
	return id, actionError(err)
}

// waitOpen runs start again while the run has too many open sessions, for at
// most wait or until ctx ends; any other outcome is the answer at once. Each
// try is a transaction of its own that checks and counts anew: between two
// nothing is locked and a refused one leaves nothing. What a try waits for before
// its transaction ends with the context of start, also as ErrTooManyOpen.
func waitOpen(ctx context.Context, wait time.Duration, start func(context.Context) (uuid.UUID, error)) (uuid.UUID, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, wait, agentic.ErrTooManyOpen)
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			return uuid.Nil, agentic.ErrTooManyOpen
		case <-time.After(openRetry):
		}
		id, err := start(ctx)
		if !errors.Is(err, agentic.ErrTooManyOpen) {
			return id, err
		}
	}
}

// actionError is the tunnel error of a refused start of an agent: the gateway
// tells a run limit and an inactive run from a policy denial by these texts.
// A frozen or locked agent, another user's run and a missing run or member
// are the run's state too, so they read as an inactive run, never as a denial
// that counts toward the pause. A parent that is over is that of a child: the gateway
// knows it by its own text.
func actionError(err error) error {
	switch {
	case errors.Is(err, session.ErrParentNotFound):
		return err
	case errors.Is(err, agentic.ErrLimitExceeded):
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("agent limit exceeded"))
	case errors.Is(err, agentic.ErrRunNotActive), errors.Is(err, apperr.ErrPermissionDenied), errors.Is(err, apperr.ErrNotFound):
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("agent run is not active"))
	}
	return err
}

// tunnelAgents records the policy denials of agent runs for the tunnel.
type tunnelAgents struct{ agents *agentic.Service }

func (a tunnelAgents) RecordDenial(ctx context.Context, orgID uuid.UUID, d tunnel.AgentDenial) (bool, error) {
	return a.agents.RecordDenial(ctx, orgID, d.RunID, agentic.Denial{Resource: d.Resource, Command: d.Command,
		Classes: d.Classes, Reasons: d.Reasons})
}
