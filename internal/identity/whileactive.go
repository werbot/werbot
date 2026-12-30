package identity

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/orgstate"
)

// whileActive runs change, which gives access in orgID, and undoes it with the
// refusal of an organization that is not active. A change that changes nothing
// passes in every state, so a provider may repeat what it sent.
func whileActive(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, change func(tx pgx.Tx) (bool, error)) (changed bool, err error) {
	err = pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) (err error) { //nolint:forbidigo // savepoint on the caller's tx, not a pool
		if changed, err = change(sp); err != nil || !changed {
			return err
		}
		return orgstate.RequireActive(ctx, sp, orgID)
	})
	return changed && err == nil, err
}
