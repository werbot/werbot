package modules

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"

	"github.com/jackc/pgx/v5"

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
		table := "goose_db_version_ee_" + m.Name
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
