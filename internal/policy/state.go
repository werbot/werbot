package policy

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
)

// Active reports whether orgID is active: no gateway may let anybody into the
// others, whatever their policy says. Snapshot goes on reading that policy, which
// the members of a suspended organization still see.
func (s *Service) Active(ctx context.Context, orgID uuid.UUID) (active bool, err error) {
	err = dbx.ReadInOrg(s.deps.Pool, orgID, uuid.Nil, func(rd *dbx.Read) error {
		return rd.QueryRow(ctx, "SELECT state = $2 FROM organization WHERE id = $1", orgID, orgstate.Active).Scan(&active)
	})
	if err != nil {
		return false, fmt.Errorf("policy: state of the organization: %w", err)
	}
	return active, nil
}
