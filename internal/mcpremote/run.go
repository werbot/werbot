package mcpremote

import (
	"context"
	"errors"
	"log/slog"

	"connectrpc.com/connect"

	"github.com/werbot/werbot/internal/mcpserver"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

type requestKey struct{}

// request is what the guard hands the tools: the verified token and the
// ctx of the HTTP request.
type request struct {
	token Token
	ctx   context.Context
}

var errNoToken = errors.New("unauthenticated")

// withToken is ctx (of the HTTP request) for its verified token t.
func withToken(ctx context.Context, t Token) context.Context {
	return context.WithValue(ctx, requestKey{}, request{token: t, ctx: ctx})
}

// beforeCall runs the call as the agent of the request's token, in the run
// of its client session: RunForSession finds or starts it, and its refusal
// (a paused run, a revoked session, a frozen agent) is the tool error. The
// call ends when its HTTP request does: the go-sdk propagates a client's
// disconnect only from 2026-07-28 on, and net/http cancels the request ctx
// when ServeHTTP returns, so the cancel always runs.
func beforeCall(runs Runs, logger *slog.Logger) func(context.Context, mcpserver.RunRequest) (context.Context, error) {
	return func(ctx context.Context, req mcpserver.RunRequest) (context.Context, error) {
		r, ok := ctx.Value(requestKey{}).(request)
		if !ok {
			return nil, errNoToken
		}
		t := r.token
		run, err := runs.RunForSession(ctx, t.OrgID, t.CLISessionID, mcpserver.ClientName(req))
		if err != nil {
			return nil, toolError(logger, err)
		}
		ctx, cancel := context.WithCancelCause(ctx)
		context.AfterFunc(r.ctx, func() { cancel(context.Cause(r.ctx)) })
		agent, runID := t.AgentID, run.RunID
		ctx = principal.With(ctx, principal.Principal{UserID: t.UserID, OrgID: t.OrgID, Role: run.Role,
			AuthMethod: principal.AuthMethodOAuth, CLISessionID: t.CLISessionID, AgentID: &agent, RunID: &runID})
		return mcpserver.WithRun(ctx, runID), nil
	}
}

// toolError is the text the client sees for err: its own for a known kind, "busy, try again
// later" when the database gave up a wait (logged), and "internal error" (logged) for anything
// else, as on the RPC path.
func toolError(logger *slog.Logger, err error) error {
	var ce *connect.Error
	if !errors.As(apperr.Busy(err), &ce) || ce.Code() == connect.CodeInternal {
		logger.Error("mcp: start the run of a client session", "error", err)
		return errors.New("internal error")
	}
	if apperr.IsBusy(err) {
		logger.Warn("mcp: a tool call is given up, the database is busy", "error", err)
	}
	return errors.New(ce.Message())
}
