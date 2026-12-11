package identity

import (
	"context"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// KeyStoreInUse reports whether a CA key or the AS key of orgID, current or
// next, is in the key store kind: such a store may not go away.
func (s *Service) KeyStoreInUse(ctx context.Context, orgID uuid.UUID, kind string) (bool, error) {
	var used bool
	err := dbx.ReadInOrg(s.pool, orgID, uuid.Nil, func(rd *dbx.Read) (err error) {
		used, err = newStore(rd).KeyStoreInUse(ctx, dbq.KeyStoreInUseParams{OrgID: orgID, Kind: kind})
		return err
	})
	return used, err
}
