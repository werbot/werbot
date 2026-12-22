package inventory

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/inventory/dbq"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// What a caller learns of a host key that cannot be used; the log says which
// one and why.
var (
	errHostKey       = fmt.Errorf("the key of a gateway cannot be read: %w", apperr.ErrFailedPrecondition)
	errOrgKey        = fmt.Errorf("the encryption key of the organization cannot be read; ask the operator: %w", apperr.ErrFailedPrecondition)
	errHostKeyUnread = fmt.Errorf("the key of a gateway cannot be read now: %w", apperr.ErrUnavailable)
)

// hostKeyUnread logs that the database did not give the data key of orgID for
// pool, and answers errHostKeyUnread; a caller that left keeps its own error.
func hostKeyUnread(ctx context.Context, orgID uuid.UUID, pool string, err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	slog.WarnContext(ctx, "gateway host key not read in time", "org_id", orgID, "gateway", pool, "err", err)
	return errHostKeyUnread
}

// logBroken logs, once an hour for each pool, that the host key of pool id of
// orgID cannot be opened.
func (g *Gateways) logBroken(ctx context.Context, orgID, id uuid.UUID, err error) {
	if g.broken.due(id, time.Now()) {
		slog.ErrorContext(ctx, "gateway host key cannot be opened", "org_id", orgID, "gateway_id", id, "err", err)
	}
}

// enrollHostKey opens the host key of the pool a join token enrolls into. It
// does so before the token is spent: a wait for the data key then holds no
// connection and no lock on the token. Enroll checks the token again.
func (g *Gateways) enrollHostKey(ctx context.Context, tokenHash []byte) ([]byte, error) {
	var row dbq.GetJoinTokenHostKeyRow
	err := dbx.System(ctx, g.pool, dbx.ReasonEnroll, func(tx pgx.Tx) (err error) {
		row, err = newStore(tx).GetJoinTokenHostKey(ctx, tokenHash)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrInvalidJoinToken
	}
	if err != nil {
		return nil, err
	}
	plain, err := g.keys.Open(ctx, row.OrgID, row.HostKeyCiphertext, row.HostKeyKeyID)
	if orgkey.Unavailable(err) {
		return nil, hostKeyUnread(ctx, row.OrgID, row.GatewayID.String(), err)
	}
	if err != nil {
		g.logBroken(ctx, row.OrgID, row.GatewayID, err)
		return nil, errHostKey
	}
	return plain, nil
}

// hourly is true once an hour for each id.
//
// ponytail: it keeps every id, one per pool whose key was ever broken.
type hourly struct{ last sync.Map } // time.Time by uuid.UUID

func (h *hourly) due(id uuid.UUID, now time.Time) bool {
	last, seen := h.last.LoadOrStore(id, now)
	return !seen || now.Sub(last.(time.Time)) >= time.Hour && h.last.CompareAndSwap(id, last, now)
}
