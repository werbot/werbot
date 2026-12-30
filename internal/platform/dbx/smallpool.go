package dbx

import (
	"context"
	"maps"

	"github.com/jackc/pgx/v5/pgxpool"
)

// SmallPool returns a pool made like pool, with the same role and row-level security, for
// those who need a connection while they or their caller hold one of pool. It has at most
// n connections and opens each when it is needed. params are its runtime parameters where
// they differ. The caller closes it.
func SmallPool(ctx context.Context, pool *pgxpool.Pool, n int32, params map[string]string) (*pgxpool.Pool, error) {
	cfg := pool.Config()
	cfg.MaxConns, cfg.MinConns, cfg.MinIdleConns = n, 0, 0
	maps.Copy(cfg.ConnConfig.RuntimeParams, params)
	return pgxpool.NewWithConfig(ctx, cfg)
}
