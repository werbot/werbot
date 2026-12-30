package agentic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/agentic/dbq"
	"github.com/werbot/werbot/internal/connector/mcp"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// Tool call bounds.
const (
	MaxToolArguments   = 16 << 10 // bytes of the JSON arguments of one call
	MaxToolCallsPerRun = 1000
)

var (
	traceparentRe = regexp.MustCompile(`^[0-9a-f]{2}-[0-9a-f]{32}-[0-9a-f]{16}-[0-9a-f]{2}$`)
	toolStatuses  = []string{"ok", "error", "pending_approval", "denied"}
	toolSources   = []string{"client", "server"}
)

var (
	errNoRun            = fmt.Errorf("not an agent run token: %w", apperr.ErrPermissionDenied)
	errToolCallNotFound = fmt.Errorf("tool call not found: %w", apperr.ErrNotFound)
)

// ToolCallInput is one MCP tool call of a run. The client masks Arguments
// before it sends them.
type ToolCallInput struct {
	Tool        string
	Arguments   map[string]any
	Traceparent string // W3C trace context; anything else is stored empty
	// Source is "client" (reported by a client; "" means client) or "server"
	// (recorded in process by the remote MCP endpoint). RPC never sets it.
	Source string
}

// RecordToolCall stores a running tool call of p's run; p must be an agent
// run principal (else ErrPermissionDenied). The run must be running and not
// expired (else ErrRunNotActive) and below MaxToolCallsPerRun calls (else
// ErrLimitExceeded). Tool calls are not audited: the table is the transcript.
func (s *Service) RecordToolCall(ctx context.Context, p principal.Principal, in ToolCallInput) (uuid.UUID, error) {
	if p.RunID == nil {
		return uuid.Nil, errNoRun
	}
	args, err := toolArguments(in)
	if err != nil {
		return uuid.Nil, err
	}
	if in.Source == "" {
		in.Source = "client"
	}
	if !slices.Contains(toolSources, in.Source) {
		return uuid.Nil, fmt.Errorf("tool call source must be one of %v: %w", toolSources, apperr.ErrInvalidArgument)
	}
	if !traceparentRe.MatchString(in.Traceparent) {
		in.Traceparent = ""
	}
	var id uuid.UUID
	err = s.tx(ctx, p.OrgID, p.UserID, func(st *dbq.Queries, _ pgx.Tx) error {
		if err := toolCallGate(ctx, st, p.OrgID, *p.RunID); err != nil {
			return err
		}
		id, err = st.InsertToolCall(ctx, dbq.InsertToolCallParams{OrgID: p.OrgID, RunID: *p.RunID, Tool: in.Tool,
			Arguments: args, Traceparent: in.Traceparent, Source: in.Source, MaxCalls: MaxToolCallsPerRun})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrLimitExceeded
		}
		return err
	})
	return id, err
}

// toolArguments checks the tool name and returns the arguments as JSON.
func toolArguments(in ToolCallInput) ([]byte, error) {
	if !mcp.ValidToolName(in.Tool) {
		return nil, fmt.Errorf("tool must be 1-128 of [A-Za-z0-9_.-]: %w", apperr.ErrInvalidArgument)
	}
	if in.Arguments == nil {
		return []byte("{}"), nil
	}
	raw, err := json.Marshal(in.Arguments)
	if err != nil || len(raw) > MaxToolArguments {
		return nil, fmt.Errorf("tool arguments must be JSON of at most %d bytes: %w", MaxToolArguments, apperr.ErrInvalidArgument)
	}
	return raw, nil
}

// toolCallGate locks the run and refuses a call of an inactive run; the
// insert after it refuses one over MaxToolCallsPerRun.
func toolCallGate(ctx context.Context, st *dbq.Queries, orgID, runID uuid.UUID) error {
	active, err := st.ToolCallGate(ctx, dbq.ToolCallGateParams{OrgID: orgID, ID: runID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return errRunNotFound
	case err != nil:
		return err
	case !active:
		return ErrRunNotActive
	}
	return nil
}

// FinishToolCall ends a running tool call of p's run with status ("ok",
// "error", "pending_approval" or "denied"). A call of another run is
// ErrNotFound, a finished call ErrFailedPrecondition. The outcome commits
// asynchronously (dbx.WriteInOrgAsync): a database crash may leave the call
// running, as a server crash during the call does; nothing authorizes on it.
func (s *Service) FinishToolCall(ctx context.Context, p principal.Principal, id uuid.UUID, status string) error {
	if p.RunID == nil {
		return errNoRun
	}
	if !slices.Contains(toolStatuses, status) {
		return fmt.Errorf("tool call status must be one of %v: %w", toolStatuses, apperr.ErrInvalidArgument)
	}
	err := dbx.WriteInOrgAsync(s.pool, p.OrgID, p.UserID, func(w *dbx.Read) error {
		_, err := newStore(w).FinishToolCall(ctx, dbq.FinishToolCallParams{OrgID: p.OrgID, RunID: *p.RunID, ID: id, Status: status})
		return err
	})
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return s.unfinished(ctx, p, id)
}

// unfinished tells why FinishToolCall changed no row: the call is not the
// run's (ErrNotFound) or already finished (ErrFailedPrecondition).
func (s *Service) unfinished(ctx context.Context, p principal.Principal, id uuid.UUID) error {
	err := dbx.ReadInOrg(s.pool, p.OrgID, p.UserID, func(rd *dbx.Read) error {
		_, err := newStore(rd).ToolCallStatus(ctx, dbq.ToolCallStatusParams{OrgID: p.OrgID, RunID: *p.RunID, ID: id})
		return err
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return errToolCallNotFound
	case err != nil:
		return err
	}
	return fmt.Errorf("tool call already finished: %w", apperr.ErrFailedPrecondition)
}
