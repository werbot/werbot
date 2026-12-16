package sdk

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// MaxSnapshotPart is the largest snapshot part in bytes: a larger one fails
// like a Build error.
const MaxSnapshotPart = 4 << 20

// SnapshotPart is a module's own data in the snapshots the server sends to
// its gateways, read there with GatewayHost.SnapshotPart. Modules implement
// SnapshotPart: its method set is frozen in v1.
type SnapshotPart interface {
	// Name is the module's name.
	Name() string
	// Build returns the part for the pool poolID of orgID, read in tx (read
	// only, repeatable read); nil means the pool has no part. An error, a
	// panic or a part over MaxSnapshotPart leaves the part out and makes the
	// module unavailable on the pool's gateways until a build succeeds; the
	// rest of the snapshot is still sent.
	Build(ctx context.Context, tx pgx.Tx, orgID, poolID uuid.UUID) ([]byte, error)
}
