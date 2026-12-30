package dbtest

import (
	"context"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// systemPools keeps the SystemPool of each app pool while its test runs;
// owners maps an app pool made by New to the test that made it.
var systemPools, owners sync.Map // *pgxpool.Pool -> *pgxpool.Pool, testing.TB

// SystemPool is a pool on the database of pool whose connections run as
// werbot_system: raw SQL of tests (seeding, assertions) goes through it.
// It holds at most 2 connections. Calls with the same pool share one system
// pool, so helpers polled by Eventually open no pool per call. It closes
// with the test that made pool (New), else with the first caller.
func SystemPool(t testing.TB, pool *pgxpool.Pool) *pgxpool.Pool {
	t.Helper()
	if p, ok := systemPools.Load(pool); ok {
		return p.(*pgxpool.Pool)
	}
	p := rolePool(t, pool, "werbot_system")
	if prev, loaded := systemPools.LoadOrStore(pool, p); loaded {
		p.Close()
		return prev.(*pgxpool.Pool)
	}
	owner := t
	if o, ok := owners.Load(pool); ok {
		owner = o.(testing.TB)
	}
	owner.Cleanup(p.Close)
	owner.Cleanup(func() { systemPools.Delete(pool) }) // runs before p.Close
	return p
}

// OwnerPool is SystemPool as werbot_owner, for tests that change the schema
// of werbot tables (DDL, TRUNCATE, migrations down and up).
func OwnerPool(t testing.TB, pool *pgxpool.Pool) *pgxpool.Pool {
	t.Helper()
	p := rolePool(t, pool, "werbot_owner")
	t.Cleanup(p.Close)
	return p
}

// LoginPool is SystemPool as the test login itself, with no table rights:
// pg_stat_activity shows it the query text of its other sessions (under SET
// ROLE it is hidden) and pg_terminate_backend ends them.
func LoginPool(t testing.TB, pool *pgxpool.Pool) *pgxpool.Pool {
	t.Helper()
	p := rolePool(t, pool, "")
	t.Cleanup(p.Close)
	return p
}

// rolePool copies pool with at most 2 connections running as role ("": the
// login); the caller closes it.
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
	return p
}

// systemBegin starts a transaction as werbot_system, also on an OwnerPool
// once werbot_system has rights (00760): row-level security binds the owner
// too. Tests that migrate below 00760 seed on an OwnerPool as the owner.
const systemBegin = "BEGIN; SELECT set_config('role', 'werbot_system', true) WHERE current_user <> 'werbot_owner'" +
	" OR has_table_privilege('werbot_system', 'organization', 'INSERT')"

// asSystem runs fn in one transaction as werbot_system (see systemBegin):
// fixtures write the rows of any organization.
func asSystem(pool *pgxpool.Pool, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(context.Background(), pool, pgx.TxOptions{BeginQuery: systemBegin}, fn)
}
