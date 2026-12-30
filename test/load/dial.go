//go:build load

package load

import (
	"context"
	"net"

	"github.com/jackc/pgx/v5/pgconn"
)

// DialPG opens a PostgreSQL connection as user to database app over dial,
// which reaches the server (directly or through a gateway); exported for the
// load tests of other modules on this stand (EE L7).
func DialPG(ctx context.Context, dial func(context.Context) (net.Conn, error), user, pass string) (*pgconn.PgConn, error) {
	cfg, err := pgconn.ParseConfig("postgres://" + user + "@target/app?sslmode=disable")
	if err != nil {
		return nil, err
	}
	cfg.Password = pass
	cfg.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
	cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) }
	return pgconn.ConnectConfig(ctx, cfg)
}
