package credential

import (
	"context"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/credential/dbq"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// RefreshStale forces a refresh planned from the stored row as it looked
// with clientID, as when a reconnect lands between the read and the lock.
func RefreshStale(ctx context.Context, u *Upstream, orgID, userID, resourceID uuid.UUID, clientID string) (string, error) {
	key := dbq.GetUpstreamTokenParams{OrgID: orgID, UserID: userID, ResourceID: resourceID}
	var row dbq.GetUpstreamTokenRow
	err := dbx.ReadInOrg(u.s.pool, orgID, uuid.Nil, func(r *dbx.Read) (err error) {
		row, err = newStore(r).GetUpstreamToken(ctx, key)
		return err
	})
	if err != nil {
		return "", err
	}
	row.ClientID, row.Fresh = clientID, false
	out, err := u.ensure(ctx, key, row, true)
	return out.token, err
}
