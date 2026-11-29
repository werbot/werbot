package session

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session/dbq"
)

// Internal ticket modes and bounds.
const (
	modeExec        = "exec"   // run Command on the resource
	modeStream      = "stream" // open Target on the resource
	maxTicketCmd    = 65536    // bytes of an exec command
	maxTicketTarget = 255      // bytes of a stream target
)

var errInternalTicket = fmt.Errorf("internal tickets are for running agent runs only: %w", apperr.ErrPermissionDenied)

// InternalTicket is what an agent run opens through the internal entry: mode
// "exec" runs Command on Resource, mode "stream" opens Target on it (""
// is the resource's own endpoint). ToolCallID is the run's tool call, if any.
type InternalTicket struct {
	Mode, Resource, Command, Target string
	ToolCallID                      *uuid.UUID
}

// CreateInternalTicket issues an exec or stream ticket for the agent run of
// p on resource, addressed to a random online instance of the resource's
// pool that serves its type and to the server replica target. Only an agent
// principal whose run of its agent and sponsor is running and unexpired gets
// one (else apperr.ErrPermissionDenied); a bad mode, command or target is
// apperr.ErrInvalidArgument, an unknown resource apperr.ErrNotFound, one
// without an online instance apperr.ErrUnavailable. Access to the resource is
// the gateway's decision; the ticket is not audited (session.start is).
func (s *Service) CreateInternalTicket(ctx context.Context, p principal.Principal, in InternalTicket, target uuid.UUID) (StreamTicket, error) {
	if p.AgentID == nil || p.RunID == nil {
		return StreamTicket{}, errInternalTicket
	}
	arg, err := internalParams(in)
	if err != nil {
		return StreamTicket{}, err
	}
	arg.TargetServerID, arg.AgentRunID = target, p.RunID
	var tk StreamTicket
	err = dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		st := newStore(tx)
		live, err := st.LiveAgentRun(ctx, dbq.LiveAgentRunParams{ID: *p.RunID, OrgID: p.OrgID, AgentID: *p.AgentID, UserID: p.UserID})
		if err != nil {
			return err
		}
		if !live {
			return errInternalTicket
		}
		if err := resourceTarget(ctx, st, p.OrgID, in.Resource, &arg); err != nil {
			return err
		}
		tk, err = insertTicket(ctx, st, p, arg)
		return err
	})
	return tk, ticketErr("internal ticket", err)
}

// internalParams checks in and returns its insert: an exec ticket carries a
// command of 1-65536 bytes and no target, a stream ticket a target of at
// most 255 bytes (none: NULL) and no command.
func internalParams(in InternalTicket) (dbq.InsertStreamTicketParams, error) {
	arg := dbq.InsertStreamTicketParams{Mode: in.Mode, ToolCallID: in.ToolCallID}
	if !plainText(in.Command, in.Target) {
		return arg, fmt.Errorf("command and target must be UTF-8 without NUL: %w", apperr.ErrInvalidArgument)
	}
	switch {
	case in.Mode == modeExec && in.Command != "" && len(in.Command) <= maxTicketCmd && in.Target == "":
		arg.Command = &in.Command
	case in.Mode == modeStream && in.Command == "" && len(in.Target) <= maxTicketTarget:
		if in.Target != "" {
			arg.Target = &in.Target
		}
	default:
		return arg, fmt.Errorf("an exec ticket needs a command of 1-%d bytes and no target, a stream ticket a target of at most %d bytes and no command: %w",
			maxTicketCmd, maxTicketTarget, apperr.ErrInvalidArgument)
	}
	return arg, nil
}

// plainText reports whether every s is valid UTF-8 without a NUL byte, which
// a text column refuses.
func plainText(ss ...string) bool {
	for _, s := range ss {
		if !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0 {
			return false
		}
	}
	return true
}
