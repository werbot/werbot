package dbtest

import (
	"context"
	"crypto/rand"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// Role creates, as the cluster's superuser (roles are cluster-wide), a login role with a random name (r_<base32>) and password and
// the extra attributes attrs (for example "NOINHERIT"). t.Cleanup drops what
// the role owns or was granted in every database, then the role.
func Role(t testing.TB, attrs string) (name, password string) {
	t.Helper()
	name, password = "r_"+strings.ToLower(rand.Text()), rand.Text()
	Exec(t, "CREATE ROLE "+name+" LOGIN PASSWORD '"+password+"' "+attrs)
	t.Cleanup(func() { dropRole(t, name) })
	return name, password
}

// Database creates, as the superuser, an empty database owned by the login
// role owner and returns its URL for owner with password. t.Cleanup drops it
// (close its pools first: they are cleaned up earlier when opened later).
func Database(t testing.TB, owner, password string) (name, url string) {
	t.Helper()
	name = "werbot_db_" + strings.ToLower(rand.Text())
	Exec(t, "CREATE DATABASE "+name+" OWNER "+pgx.Identifier{owner}.Sanitize())
	t.Cleanup(func() { Exec(t, "DROP DATABASE IF EXISTS "+name) })
	cfg := cluster
	cfg.User, cfg.Password, cfg.Database = owner, password, name
	return name, cfg.URL()
}

// Exec runs each statement as the superuser in database postgres.
func Exec(t testing.TB, sql ...string) {
	t.Helper()
	ExecIn(t, "postgres", sql...)
}

// ExecIn runs each statement as the superuser in database db.
func ExecIn(t testing.TB, db string, sql ...string) {
	t.Helper()
	cfg, err := pgx.ParseConfig(cluster.URL())
	if err != nil {
		t.Fatalf("dbtest: admin config: %v", err)
	}
	cfg.Database = db
	ctx := context.Background()
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("dbtest: admin login to %s: %v", db, err)
	}
	defer conn.Close(ctx)
	for _, s := range sql {
		if _, err := conn.Exec(ctx, s); err != nil {
			t.Fatalf("dbtest: exec in %s: %v", db, err)
		}
	}
}

// dropRole drops role name after DROP OWNED BY in each database that holds
// one of its objects or privileges.
func dropRole(t testing.TB, name string) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, cluster.URL())
	if err != nil {
		t.Errorf("dbtest: admin login: %v", err)
		return
	}
	rows, err := conn.Query(ctx, `SELECT DISTINCT d.datname FROM pg_shdepend s JOIN pg_database d ON d.oid = s.dbid
		WHERE s.refclassid = 'pg_authid'::regclass AND s.refobjid = (SELECT oid FROM pg_roles WHERE rolname = $1)`, name)
	var dbs []string
	if err == nil {
		dbs, err = pgx.CollectRows(rows, pgx.RowTo[string])
	}
	_ = conn.Close(ctx)
	if err != nil {
		t.Errorf("dbtest: databases of role %s: %v", name, err)
		return
	}
	for _, db := range dbs {
		ExecIn(t, db, "DROP OWNED BY "+name)
	}
	Exec(t, "DROP ROLE IF EXISTS "+name)
}
