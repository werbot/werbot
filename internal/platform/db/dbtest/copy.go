package dbtest

import (
	"net/url"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Copy creates a database from the one of pool, made by New, with CREATE DATABASE
// ... TEMPLATE and returns a pool like that of New and its URL. No server may run on
// the database: PostgreSQL copies only one that nobody else is connected to.
func Copy(t testing.TB, pool *pgxpool.Pool) (*pgxpool.Pool, string) {
	t.Helper()
	u, err := url.Parse(pool.Config().ConnString())
	if err != nil {
		t.Fatalf("dbtest: copy: %v", err)
	}
	from := pool.Config().ConnConfig.Database
	to := from + "c" // still a name of pgtestdb: "_inst_" and hexadecimal digits
	pool.Reset()
	SystemPool(t, pool).Reset()
	name := pgx.Identifier{to}.Sanitize()
	Exec(t, "CREATE DATABASE "+name+" TEMPLATE "+pgx.Identifier{from}.Sanitize()+" OWNER "+testRole.Username)
	t.Cleanup(func() { Exec(t, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") })
	u.Path = "/" + to
	p, err := open(u.String())
	if err != nil {
		t.Fatalf("dbtest: open %s: %v", to, err)
	}
	owners.Store(p, t)
	t.Cleanup(func() { owners.Delete(p) })
	t.Cleanup(p.Close)
	return p, u.String()
}
