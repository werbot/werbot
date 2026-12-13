package modules

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// maxAuditSearch is the largest AuditFilter.Limit.
const maxAuditSearch = 50

// SearchAudit lists the first f.Limit audit events of the caller's
// organization, newest first, as the audit service lets the caller read
// them: an owner or admin, never an agent token. A refused caller is a
// *connect.Error, a bad filter sdk.ErrInvalidArgument.
func (m *module) SearchAudit(ctx context.Context, f sdk.AuditFilter) ([]sdk.AuditRecord, error) {
	p, err := principal.Require(ctx)
	if err == nil && p.IsAgent() {
		err = fmt.Errorf("audit search is not for agent tokens: %w", apperr.ErrPermissionDenied)
	}
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	if f.Limit < 1 || f.Limit > maxAuditSearch {
		return nil, fmt.Errorf("%w: limit must be 1-%d", sdk.ErrInvalidArgument, maxAuditSearch)
	}
	events, _, err := m.host.cfg.Audit.ListEvents(ctx, p, audit.Filter{Action: f.Action, Actor: f.Actor, TargetType: f.TargetType,
		TargetID: f.TargetID, From: timeOrNil(f.From), To: timeOrNil(f.To), PageSize: f.Limit})
	if err != nil {
		return nil, authErr(err)
	}
	out := make([]sdk.AuditRecord, len(events))
	for i, e := range events {
		out[i] = sdk.AuditRecord{ID: e.ID, ActorUserID: e.ActorUserID, Action: e.Action, ActorKind: e.ActorKind,
			ActorLogin: e.ActorLogin, TargetType: e.TargetType, TargetID: e.TargetID, CreatedAt: e.CreatedAt}
	}
	return out, nil
}

// timeOrNil is t, nil when zero: an open bound.
func timeOrNil(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// authErr is err of a call made as the caller: a refused caller as a
// *connect.Error (as sdk.Auth answers), other errors as sdkErr.
func authErr(err error) error {
	if errors.Is(err, apperr.ErrPermissionDenied) || errors.Is(err, apperr.ErrUnauthenticated) {
		return apperr.ToConnect(err)
	}
	return sdkErr(err)
}
