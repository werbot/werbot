package dbtest

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SystemPool is a pool on the database of pool whose connections run as
// werbot_system: raw SQL of tests (seeding, assertions) goes through it.
// It holds at most 2 connections and closes in t.Cleanup.
func SystemPool(t testing.TB, pool *pgxpool.Pool) *pgxpool.Pool {
	t.Helper()
	return rolePool(t, pool, "werbot_system")
}

// OwnerPool is SystemPool as werbot_owner, for tests that change the schema
// of werbot tables (DDL, TRUNCATE, migrations down and up).
func OwnerPool(t testing.TB, pool *pgxpool.Pool) *pgxpool.Pool {
	t.Helper()
	return rolePool(t, pool, "werbot_owner")
}

// LoginPool is SystemPool as the test login itself, with no table rights:
// pg_stat_activity shows it the query text of its other sessions (under SET
// ROLE it is hidden) and pg_terminate_backend ends them.
func LoginPool(t testing.TB, pool *pgxpool.Pool) *pgxpool.Pool {
	t.Helper()
	return rolePool(t, pool, "")
}

// rolePool copies pool with at most 2 connections running as role ("": the login).
func rolePool(t testing.TB, pool *pgxpool.Pool, role string) *pgxpool.Pool {
	t.Helper()
	cfg := pool.Config()
	cfg.MaxConns, cfg.MinConns = 2, 0
	cfg.AfterConnect = nil
	if role != "" {
		cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
			_, err := conn.Exec(ctx, "SET ROLE "+role)
			return err
		}
	}
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("dbtest: %s pool: %v", role, err)
	}
	t.Cleanup(p.Close)
	return p
}

// systemBegin starts a transaction as werbot_system, except on an OwnerPool:
// tests that migrate below 00760, where werbot_system has no rights, seed as
// the owner.
const systemBegin = "BEGIN; SELECT set_config('role', 'werbot_system', true) WHERE current_user <> 'werbot_owner'"

// asSystem runs fn in one transaction as werbot_system (see systemBegin):
// fixtures write the rows of any organization.
func asSystem(pool *pgxpool.Pool, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(context.Background(), pool, pgx.TxOptions{BeginQuery: systemBegin}, fn)
}
