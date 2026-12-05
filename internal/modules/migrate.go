package modules

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/sdk"
)

// Migrate applies the migrations/ directory of every module with Migrations,
// by Name, with the version table goose_db_version_ee_<Name>. Run it after
// the core migrations.
func Migrate(ctx context.Context, sqlDB *sql.DB, mods []sdk.Module) error {
	sorted := slices.SortedFunc(slices.Values(mods), func(a, b sdk.Module) int { return strings.Compare(a.Name, b.Name) })
	for _, m := range sorted {
		if m.Migrations == nil {
			continue
		}
		sub, err := fs.Sub(m.Migrations, "migrations")
		if err == nil {
			err = db.MigrateTable(ctx, sqlDB, sub, "goose_db_version_ee_"+m.Name)
		}
		if err != nil {
			return fmt.Errorf("module %q: migrate: %w", m.Name, err)
		}
	}
	return nil
}
