package access

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/access/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk"
)

// Refusals of a new request.
var (
	errNoApprover = failed("no one can approve this request")
	// errHookFailed: a creation hook of a module failed; the request is not
	// created.
	errHookFailed = fmt.Errorf("approval hook failed: %w", apperr.ErrFailedPrecondition)
)

// hookCodes are the codes of a hook's *connect.Error that reach the client
// as it is: a module's refusal of the request (bad or missing input, a
// condition not met, its system down).
var hookCodes = []connect.Code{connect.CodeInvalidArgument, connect.CodeFailedPrecondition, connect.CodeUnavailable}

type inHook struct{}

// InHook reports whether ctx is that of a creation hook, which runs in the transaction of
// the request.
func InHook(ctx context.Context) bool { return ctx.Value(inHook{}) != nil }

// started runs the creation hooks on a, just stored as pending and audited,
// and returns whom of to to mail. A hook may decide a (then no one) or add
// approvers to its step (AddApprovers mails them; they count as
// approvers). A pending approval no one can approve is refused.
func (s *Service) started(ctx context.Context, st *dbq.Queries, tx pgx.Tx, a *Approval, to []member) ([]member, error) {
	if hooks := s.ActiveHooks(ctx, a.OrgID); len(hooks) > 0 {
		if err := runHooks(ctx, tx, hooks, *a); err != nil {
			return nil, err
		}
		if err := reload(ctx, st, a); err != nil {
			return nil, err
		}
	}
	if a.Status != StatusPending {
		return nil, nil
	}
	if len(to) == 0 && len(a.approvers) == 0 { // a new approval has approvers of its first step only
		return nil, errNoApprover
	}
	return slices.DeleteFunc(to, func(m member) bool {
		// a sponsor who was the only approver decides no more once a hook added one
		return a.addedApprover(m.UserID, a.Step) || (m.UserID == a.RequesterID && len(a.approvers) > 0)
	}), nil
}

// reload reads a again with its votes and added approvers; its plan steps
// stay.
func reload(ctx context.Context, st *dbq.Queries, a *Approval) error {
	row, err := st.GetApproval(ctx, dbq.GetApprovalParams{ID: a.ID, OrgID: a.OrgID})
	if err != nil {
		return err
	}
	stored, err := toApproval(row)
	if err != nil {
		return err
	}
	stored.Steps = a.Steps
	*a = stored
	return attachVotes(ctx, st, a.OrgID, []*Approval{a})
}

// runHooks calls hooks in order with a in its creation tx; the first error
// or panic fails the creation. A *connect.Error with a code of hookCodes is
// returned as it is; any other error is logged, never returned; a request
// context that ended is returned as it is, and so is dbx.ErrNoPlace. The context of a hook
// says that it holds a connection already (InHook).
// ponytail: a hook may call out (on-call lookup) inside the creation tx;
// call hooks before the tx if creation gets slow.
func runHooks(ctx context.Context, tx pgx.Tx, hooks []sdk.ApprovalHook, a Approval) error {
	ctx = context.WithValue(ctx, inHook{}, true)
	for _, h := range hooks {
		if _, err := contained(fmt.Sprintf("%T", h), func() (struct{}, error) { return struct{}{}, h.OnCreate(ctx, tx, a.sdk()) }); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if ce := new(connect.Error); errors.As(err, &ce) && slices.Contains(hookCodes, ce.Code()) {
				return ce
			}
			if errors.Is(err, dbx.ErrNoPlace) {
				return err
			}
			slog.ErrorContext(ctx, "approval hook failed", "hook", fmt.Sprintf("%T", h), "err", err)
			return errHookFailed
		}
	}
	return nil
}
