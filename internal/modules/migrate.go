package modules

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/sdk"
)

// Migrate applies the migrations/ directory of every module with Migrations,
// by Name, with the version table goose_db_version_ee_<Name>. Run it after
// the core migrations. werbot_app may only read the version tables.
func Migrate(ctx context.Context, sqlDB *sql.DB, mods []sdk.Module) error {
	for _, m := range byName(mods) {
		if m.Migrations == nil {
			continue
		}
		table := versionTable(m)
		sub, err := fs.Sub(m.Migrations, "migrations")
		if err == nil {
			err = db.MigrateTable(ctx, sqlDB, sub, table)
		}
		if err == nil {
			// werbot_app only reads the version history, as 00761 leaves the
			// core goose_db_version; werbot_system keeps the writes.
			_, err = sqlDB.ExecContext(ctx, "REVOKE INSERT, UPDATE, DELETE, TRUNCATE ON "+pgx.Identifier{table}.Sanitize()+" FROM werbot_app")
		}
		if err != nil {
			return fmt.Errorf("module %q: migrate: %w", m.Name, err)
		}
	}
	return nil
}

// Pending returns the versions that Migrate would apply, by "ee_<Name>",
// ascending, without the modules that have none. It only reads.
func Pending(ctx context.Context, pool *pgxpool.Pool, mods []sdk.Module) (map[string][]int64, error) {
	pending := map[string][]int64{}
	for _, m := range mods {
		if m.Migrations == nil {
			continue
		}
		sub, err := fs.Sub(m.Migrations, "migrations")
		if err != nil {
			return nil, fmt.Errorf("module %q: %w", m.Name, err)
		}
		versions, err := db.Pending(ctx, pool, sub, versionTable(m))
		if err != nil {
			return nil, fmt.Errorf("module %q: %w", m.Name, err)
		}
		if len(versions) > 0 {
			pending["ee_"+m.Name] = versions
		}
	}
	return pending, nil
}

func versionTable(m sdk.Module) string { return db.VersionTable + "_ee_" + m.Name }
