package orglife

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Support is the support access that ends when an organization is deleted, blocked or
// detached from its parent, and does not come back with it (*supportaccess.Service). All
// work in the transaction of that change.
type Support interface {
	// LockRequesters locks the accounts that OrgDeleted and OrgDetached need, before the organization.
	LockRequesters(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error
	// OrgDeleted ends the accesses and closes the requests that wait.
	OrgDeleted(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error
	// OrgDetached does that for those of the parent organization only.
	OrgDetached(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) error

	// LockEntrants locks the accounts that OrgBlocked needs, before the organization.
	LockEntrants(ctx context.Context, tx pgx.Tx, parentID uuid.UUID) error
	// OrgBlocked ends the entries of parentID into its children and closes the requests
	// that wait. It returns tx to go on with.
	OrgBlocked(ctx context.Context, tx pgx.Tx, parentID uuid.UUID) (pgx.Tx, error)
}
