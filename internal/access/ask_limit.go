package access

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/access/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/rate"
)

// Limits of new requests for approval: each one writes an event and tells every approver.
const (
	// AsksPerMinute is how many of them one person makes per minute in an organization, by hand
	// and by agents: access requests, commands and plans together.
	AsksPerMinute = 300
	// BreakGlassPerMinute is how many break-glass requests one person makes per minute in an
	// organization, and how many all agents of the person make together. Both have a count of
	// their own, so that nothing else uses up the emergency access of the person. Each request
	// mails every owner and admin at once.
	BreakGlassPerMinute = 30
	// SupportAsksPerMinute is how many access requests one person of support makes per minute in
	// an organization: the end of the support access waits for the lock of the membership that
	// each one takes until its commit.
	SupportAsksPerMinute = 30
)

// errTooManyAsks refuses a request past its limit. A window of the count is a minute.
var errTooManyAsks = fmt.Errorf("too many requests for approval, try again in a minute: %w", apperr.ErrResourceExhausted)

// askKey is the count of what user, in person or by an agent, asks for in org.
func askKey(org, user uuid.UUID) string { return "approval:" + org.String() + ":" + user.String() }

// limitRequest counts an access request of p, before the transaction that locks the membership.
func (s *Service) limitRequest(ctx context.Context, p principal.Principal, breakGlass bool) error {
	key := askKey(p.OrgID, p.UserID)
	switch {
	case p.SupportRequestID != nil:
		return s.limitAsks(ctx, "support_"+key, SupportAsksPerMinute)
	case breakGlass:
		if p.RunID != nil { // an agent never uses up the emergency access of its sponsor
			key = "agents_" + key
		}
		return s.limitBreakGlass(ctx, p, "break_glass_"+key)
	}
	return s.limitAsks(ctx, key, AsksPerMinute)
}

// limitBreakGlass counts a break-glass request of p under key and refuses it past
// BreakGlassPerMinute. The first refusal of a minute writes an event: no count is taken back,
// so of all servers one sees the number after the limit, and sees it once.
func (s *Service) limitBreakGlass(ctx context.Context, p principal.Principal, key string) error {
	n, err := rate.Count(ctx, s.pool, key, time.Minute)
	if err != nil || n <= BreakGlassPerMinute {
		return err
	}
	if n == BreakGlassPerMinute+1 {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second) // the event stays when the caller hangs up
		defer cancel()
		if err := s.tx(ctx, p.OrgID, p.UserID, func(_ *dbq.Queries, tx pgx.Tx) error {
			return audit(ctx, tx, p.OrgID, p.UserID, "access.request.limit", "user", p.UserID, map[string]any{"break_glass": true})
		}); err != nil {
			return err
		}
	}
	return errTooManyAsks
}

// admit counts new command a (stamped) and then asks the policy context providers about it.
// A plan is counted earlier, before its steps are evaluated.
func (s *Service) admit(ctx context.Context, a *Approval) error {
	if err := s.limitAsks(ctx, askKey(a.OrgID, a.RequesterID), AsksPerMinute); err != nil {
		return err
	}
	_, err := s.contextFor(ctx, a)
	return err
}

// limitAsks counts a request under key and refuses it past limit in a minute (errTooManyAsks);
// a rate store error refuses too (fail-closed).
func (s *Service) limitAsks(ctx context.Context, key string, limit int) error {
	ok, err := rate.Allow(ctx, s.pool, key, limit, time.Minute)
	if err == nil && !ok {
		err = errTooManyAsks
	}
	return err
}

// uncountAsk takes back the count of a command of a that another call has opened meanwhile.
func (s *Service) uncountAsk(ctx context.Context, a Approval) {
	if err := rate.Undo(ctx, s.pool, askKey(a.OrgID, a.RequesterID)); err != nil {
		slog.WarnContext(ctx, "approval: a reused request stays counted", "error", err)
	}
}
