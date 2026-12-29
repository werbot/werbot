package orglife

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Support is the support access to an organization that is being deleted, which ends
// with the deletion and does not come back with a restore (*supportaccess.Service). Both
// work in the transaction of the deletion.
type Support interface {
	// LockRequesters locks the accounts that OrgDeleted needs, before the organization.
	LockRequesters(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error
	// OrgDeleted ends the accesses and closes the requests that wait.
	OrgDeleted(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error
}
