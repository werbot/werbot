// Package dbtest gives tests a fresh, migrated Postgres database.
package dbtest

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib" // also registers the "pgx" database/sql driver for pgtestdb
	"github.com/peterldowns/pgtestdb"

	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/migrations"
)

// cluster is the superuser login to the test cluster that New and Role use.
// Test databases belong to testRole, which pgtestdb creates once.
var cluster = pgtestdb.Config{
	DriverName: "pgx",
	Host:       "localhost",
	Port:       cmp.Or(os.Getenv("TESTDB_PORT"), "27432"), // werbot-test (make dev-db); unusual port so other projects cannot hold it
	User:       "postgres",
	Password:   "password",
	Options:    "sslmode=disable",
	TestRole:   &testRole,
}

// testRole is the login of every test database: no superuser and no
// CREATEROLE, a member of the werbot roles like a production login.
var testRole = pgtestdb.Role{
	Username:     "werbot_test",
	Password:     "werbot_test",
	Capabilities: "NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS",
}

// rolesLock serializes RolesSQL across test processes: roles are
// cluster-wide. "WERBOT" + 4 (db.BootstrapLock is + 1).
const rolesLock int64 = 0x574552424f540004

// newConns is the size of a pool of New: what pgxpool takes on the 4 CPUs of CI.
// By default it grows with the CPUs, as does the number of tests side by side,
// and the cluster has max_connections.
const newConns = 4

// New creates a database from a pgtestdb template with migrations.FS applied
// and returns a db.Open pool (statement_timeout 30s, as in production) of
// newConns connections and its URL.
func New(t testing.TB) (pool *pgxpool.Pool, url string) {
	t.Helper()
	conf := pgtestdb.Custom(dropTB{t}, cluster, migrator{})
	url = conf.URL()
	pool, err := open(url)
	if err != nil {
		t.Fatalf("dbtest: open %s: %v", conf.Database, err)
	}
	owners.Store(pool, t)
	t.Cleanup(func() { owners.Delete(pool) })
	t.Cleanup(pool.Close)
	return pool, url
}

// open is db.Open with newConns connections. The size is not a parameter of the
// URL: Config().ConnString() of the pool goes to servers and to pgx.Connect.
func open(url string) (*pgxpool.Pool, error) {
	opened, err := db.Open(context.Background(), url)
	if err != nil {
		return nil, err
	}
	defer opened.Close()
	cfg := opened.Config()
	cfg.MaxConns = newConns
	return pgxpool.NewWithConfig(context.Background(), cfg)
}

// dropTB hides a failed test from pgtestdb, which keeps the database of one:
// mutation runs fail on purpose and fill the test server. TESTDB_KEEP (any
// value) keeps it for a look inside.
type dropTB struct{ testing.TB }

func (t dropTB) Failed() bool { return os.Getenv("TESTDB_KEEP") != "" && t.TB.Failed() }

type migrator struct{}

// Hash covers names and contents of every migration, the roles SQL, the
// River schema version and the UTC month, so any change rebuilds the
// template and a new month brings the partitions of now … +3 months.
func (migrator) Hash() (string, error) {
	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, e := range entries {
		data, err := fs.ReadFile(migrations.FS, e.Name())
		if err != nil {
			return "", err
		}
		_, _ = fmt.Fprintf(h, "%s\x00%d\x00", e.Name(), len(data))
		_, _ = h.Write(data)
	}
	_, _ = fmt.Fprintf(h, "%s\x00river:%d\x00%s", db.RolesSQL(testRole.Username), jobs.SchemaVersion(), time.Now().UTC().Format("2006-01"))
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Migrate prepares the template as bootstrap does, without db.WithLock
// (pgtestdb serializes template creation): the superuser runs RolesSQL for
// testRole in the template, then db.EnsureRoles, and the migrations run as
// werbot_owner on a db.OpenBootstrap pool.
func (migrator) Migrate(ctx context.Context, _ *sql.DB, cfg pgtestdb.Config) error {
	if err := clusterRoles(ctx, cfg.Database, testRole.Username); err != nil {
		return err
	}
	pool, err := db.OpenBootstrap(ctx, cfg.URL())
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.EnsureRoles(ctx, pool); err != nil {
		return err
	}
	pool.Reset()
	sqlDB := stdlib.OpenDBFromPool(pool)
	err = db.Migrate(ctx, sqlDB, migrations.FS)
	if cerr := sqlDB.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return jobs.Migrate(ctx, pool)
}

// RolesIn runs db.RolesSQL(login) as the superuser in database dbName under
// the lock of the template migrator: the roles are cluster-wide, so two test
// processes never create them at once.
func RolesIn(t testing.TB, dbName, login string) {
	t.Helper()
	if err := clusterRoles(context.Background(), dbName, login); err != nil {
		t.Fatal(err)
	}
}

// clusterRoles runs db.RolesSQL(login) as the superuser in database dbName,
// under rolesLock held in database postgres (advisory locks are per database).
func clusterRoles(ctx context.Context, dbName, login string) error {
	lock, err := pgx.Connect(ctx, cluster.URL())
	if err != nil {
		return fmt.Errorf("dbtest: admin login: %w", err)
	}
	defer func() { _ = lock.Close(context.WithoutCancel(ctx)) }()
	if _, err := lock.Exec(ctx, "SELECT pg_advisory_lock($1)", rolesLock); err != nil {
		return fmt.Errorf("dbtest: roles lock: %w", err)
	}
	cfg, err := pgx.ParseConfig(cluster.URL())
	if err != nil {
		return err
	}
	cfg.Database = dbName
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return fmt.Errorf("dbtest: admin login to %s: %w", dbName, err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	if _, err := conn.Exec(ctx, db.RolesSQL(login)); err != nil {
		return fmt.Errorf("dbtest: roles: %w", err)
	}
	return nil
}
