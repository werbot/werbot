package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/cli"
	hostmodules "github.com/werbot/werbot/internal/modules"
	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/migrations"
	"github.com/werbot/werbot/sdk"
)

// exitPending is the exit code of migrate --check when migrations are pending.
const exitPending = 3

// checkSchema is migrate --check: whether bootstrap steps (1)-(2) have a
// migration to apply. It writes nothing, waits for no bootstrap and exits
// with exitPending and the list on stderr when there is one.
func checkSchema(ctx context.Context, env cli.Env, url string, mods []sdk.Module) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	pool, err := db.OpenReadOnly(ctx, url)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.CheckRoles(ctx, pool); err != nil {
		return err
	}
	list, err := pendingMigrations(ctx, pool, mods)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		_, err = fmt.Fprintln(env.Stdout, "schema up to date")
		return err
	}
	text := "pending migrations: " + strings.Join(list, ", ")
	if _, err := fmt.Fprintln(env.Stderr, text); err != nil {
		return err
	}
	return exitWith{exitPending, errors.New(text)}
}

// pendingMigrations lists what is pending as "<component> <version>": the
// core, the modules by name, then River.
func pendingMigrations(ctx context.Context, pool *pgxpool.Pool, mods []sdk.Module) ([]string, error) {
	var list []string
	add := func(component string, versions []int64) {
		for _, v := range versions {
			list = append(list, fmt.Sprintf("%s %05d", component, v))
		}
	}
	core, err := db.Pending(ctx, pool, migrations.FS, db.VersionTable)
	if err != nil {
		return nil, err
	}
	add("core", core)
	ofModules, err := hostmodules.Pending(ctx, pool, mods)
	if err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(ofModules)) {
		add(name, ofModules[name])
	}
	river, err := jobs.Pending(ctx, pool)
	if err != nil {
		return nil, err
	}
	add("river", river)
	return list, nil
}
