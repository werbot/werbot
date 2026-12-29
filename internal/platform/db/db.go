// Package db opens Postgres pools, applies migrations and serializes
// one-off work across replicas with advisory locks.
package db

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

// BootstrapLock is the advisory lock key held while bootstrap runs.
// "WERBOT" + 1; other project advisory keys share the prefix with the next number.
const BootstrapLock int64 = 0x574552424f540001

// VersionTable is the version table of the core migrations.
const VersionTable = "goose_db_version"

// Open connects a pool and pings it. Every connection runs as werbot_app
// with no organization context: work goes through dbx.InOrg or dbx.System,
// which set the role and the context per transaction. statement_timeout
// defaults to 30s and jit to off unless the URL sets them; pool size comes
// from pool_max_conns in the URL.
func Open(ctx context.Context, url string) (*pgxpool.Pool, error) {
	return open(ctx, url, func(cfg *pgxpool.Config) {
		cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
			_, err := conn.Exec(ctx, "SET ROLE werbot_app")
			return err
		}
		if _, ok := cfg.ConnConfig.RuntimeParams["statement_timeout"]; !ok {
			cfg.ConnConfig.RuntimeParams["statement_timeout"] = "30s"
		}
		// OLTP queries: JIT compile cost exceeds the query time (e.g.
		// ListResources 0.9 s compile vs 20 ms run).
		if _, ok := cfg.ConnConfig.RuntimeParams["jit"]; !ok {
			cfg.ConnConfig.RuntimeParams["jit"] = "off"
		}
	})
}

// OpenBootstrap is Open for bootstrap only: statement_timeout is always 0
// and MaxConns is always 2, overriding the URL. Each connection runs as
// werbot_owner once the role exists and the login may SET ROLE to it, else
// as the login (EnsureRoles has not run yet); bootstrap calls Reset after
// EnsureRoles. Close it after bootstrap.
func OpenBootstrap(ctx context.Context, url string) (*pgxpool.Pool, error) {
	return open(ctx, url, asOwner)
}

// OpenReadOnly is OpenBootstrap on which PostgreSQL refuses every write, for
// a look at the schema that must change nothing. While the login still owns
// the version table (a release before the roles, EnsureRoles has not run on it),
// the connections stay the login: werbot_owner may not read the table then.
func OpenReadOnly(ctx context.Context, url string) (*pgxpool.Pool, error) {
	return open(ctx, url, func(cfg *pgxpool.Config) {
		asOwner(cfg)
		cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
		owner := cfg.AfterConnect
		cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
			if err := owner(ctx, conn); err != nil {
				return err
			}
			_, err := conn.Exec(ctx, loginRoleSQL)
			return err
		}
	})
}

func asOwner(cfg *pgxpool.Config) {
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "0"
	cfg.MaxConns = 2
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, ownerRoleSQL)
		return err
	}
}

// ownerRoleSQL switches the session to werbot_owner when it exists and the
// login may SET ROLE to it; otherwise it changes nothing.
const ownerRoleSQL = `SELECT set_config('role', rolname, false) FROM pg_roles
	WHERE rolname = 'werbot_owner' AND pg_has_role(oid, 'SET')`

// loginRoleSQL goes back to the login when it owns the version table itself.
const loginRoleSQL = `SELECT set_config('role', 'none', false) FROM pg_class
	WHERE oid = to_regclass('` + VersionTable + `') AND pg_get_userbyid(relowner) = session_user`

func open(ctx context.Context, url string, tune func(*pgxpool.Config)) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	cfg.ConnConfig.DialFunc = dialer(cfg.ConnConfig.ConnectTimeout).DialContext
	tune(cfg)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return pool, nil
}

// Migrate applies all pending goose migrations from fsys (table goose_db_version).
// A migration numbered below the applied maximum (merged from another branch)
// still applies.
func Migrate(ctx context.Context, sqlDB *sql.DB, fsys fs.FS) error {
	return MigrateTable(ctx, sqlDB, fsys, VersionTable)
}

// MigrateTable applies all pending goose migrations from fsys and records
// them in the version table table.
func MigrateTable(ctx context.Context, sqlDB *sql.DB, fsys fs.FS, table string) error {
	p, err := provider(sqlDB, fsys, table)
	if err != nil {
		return err
	}
	if _, err := p.Up(ctx); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	return nil
}

func provider(sqlDB *sql.DB, fsys fs.FS, table string) (*goose.Provider, error) {
	p, err := goose.NewProvider(goose.DialectPostgres, sqlDB, fsys, goose.WithTableName(table), goose.WithAllowOutofOrder(true))
	if err != nil {
		return nil, fmt.Errorf("goose provider: %w", err)
	}
	return p, nil
}

// Pending returns the versions of fsys that MigrateTable would apply,
// ascending: all of them without the version table. It only reads. goose
// itself would create the table, so it only lists the files here.
func Pending(ctx context.Context, pool *pgxpool.Pool, fsys fs.FS, table string) ([]int64, error) {
	sqlDB := stdlib.OpenDBFromPool(pool)
	defer sqlDB.Close()
	p, err := provider(sqlDB, fsys, table)
	if err != nil {
		return nil, err
	}
	name := pgx.Identifier{table}.Sanitize()
	var exists bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", name).Scan(&exists); err != nil {
		return nil, fmt.Errorf("version table: %w", err)
	}
	var applied []int64
	if exists {
		rows, _ := pool.Query(ctx, "SELECT version_id FROM "+name+" WHERE is_applied") // CollectRows returns its error
		if applied, err = pgx.CollectRows(rows, pgx.RowTo[int64]); err != nil {
			return nil, fmt.Errorf("version table: %w", err)
		}
	}
	var pending []int64
	for _, src := range p.ListSources() {
		if !slices.Contains(applied, src.Version) {
			pending = append(pending, src.Version)
		}
	}
	return pending, nil
}

// WithLock runs fn while holding the session advisory lock key on one pooled
// connection and returns fn's error. Waiting for the connection and the lock
// is bounded only by ctx when the pool has no statement_timeout (use
// OpenBootstrap); on an Open pool the server aborts the lock wait after
// statement_timeout with SQLSTATE 57014. The lock is always released: unlock
// runs with context.WithoutCancel(ctx), and if locking or unlocking fails the
// connection is closed before Release, so the lock dies with the session.
func WithLock(ctx context.Context, pool *pgxpool.Pool, key int64, fn func(context.Context) error) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire connection: %w", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", key); err != nil {
		_ = conn.Conn().Close(context.WithoutCancel(ctx))
		return fmt.Errorf("advisory lock: %w", err)
	}
	defer func() {
		uctx := context.WithoutCancel(ctx)
		if _, err := conn.Exec(uctx, "SELECT pg_advisory_unlock($1)", key); err != nil {
			_ = conn.Conn().Close(uctx)
		}
	}()
	return fn(ctx)
}
