package sdk

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ProviderLister is an optional part of an AuthConnector: the core type-asserts it before
// it lets the last way to sign in go. ListProviders is AuthConnector.List in tx, the
// transaction of the caller, which holds locks and sees every organization: read with it
// alone. Without this part the core does not know whether the owners could sign in through
// the connector, and refuses.
type ProviderLister interface {
	ListProviders(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) ([]IdPInfo, error)
}
