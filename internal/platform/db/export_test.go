package db

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

// CheckRolesFor is CheckRoles for the roles names (owner, app, system), so
// tests check the rules on their own stand-in roles, never on the shared ones.
func CheckRolesFor(ctx context.Context, pool *pgxpool.Pool, names []string) error {
	return checkRoles(pool.QueryRow(ctx, checkRolesSQL, names))
}

// CheckVersion is checkVersion.
var CheckVersion = checkVersion
