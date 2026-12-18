package audit_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// monthNames are the partition names of parent for the current UTC month … +3.
func monthNames(t *testing.T, pool *pgxpool.Pool, parent string) []string {
	t.Helper()
	var names []string
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT array_agg($1 || '_' || to_char((now() AT TIME ZONE 'UTC') + make_interval(months => n), 'YYYYMM') ORDER BY n)
		 FROM generate_series(0, 3) n`, parent).Scan(&names))
	return names
}

func partitions(t *testing.T, pool *pgxpool.Pool, parent string) []string {
	t.Helper()
	var names []string
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT coalesce(array_agg(c.relname::text ORDER BY c.relname), '{}')
		 FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid WHERE i.inhparent = $1::regclass`, parent).Scan(&names))
	return names
}

// dropLast drops the partitions of the month three ahead of both tables as
// their owner.
func dropLast(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	owner := dbtest.OwnerPool(t, pool)
	for _, parent := range []string{"audit_event", "query_event"} {
		_, err := owner.Exec(t.Context(), "DROP TABLE "+monthNames(t, pool, parent)[3])
		require.NoError(t, err)
	}
}

// TestEnsurePartitions: both tables get the current month … +3; a repeated call adds nothing.
func TestEnsurePartitions(t *testing.T) {
	pool, _ := dbtest.New(t)
	dropLast(t, pool)
	require.NoError(t, audit.EnsurePartitions(t.Context(), pool))
	for _, parent := range []string{"audit_event", "query_event"} {
		got := partitions(t, pool, parent)
		assert.Subset(t, got, monthNames(t, pool, parent), parent)
		require.NoError(t, audit.EnsurePartitions(t.Context(), pool))
		assert.Equal(t, got, partitions(t, pool, parent), "a repeated call adds no partition")
	}
}

// TestEnsurePartitionsConcurrent: callers on several replicas (bootstrap and
// the job) never fail with "already exists".
func TestEnsurePartitionsConcurrent(t *testing.T) {
	pool, _ := dbtest.New(t)
	for range 5 {
		dropLast(t, pool)
		var wg sync.WaitGroup
		errs := make(chan error, 4)
		for range 4 {
			wg.Go(func() { errs <- audit.EnsurePartitions(t.Context(), pool) })
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}
	}
}

// TestEnsurePartitionsLockTimeout: ATTACH copies the FK to organization and
// needs SHARE ROW EXCLUSIVE on it. A writer of organization holding its lock
// makes the short transaction time out after 5 s and retry, instead of queuing
// every organization writer behind it; once the writer ends, the retry succeeds.
func TestEnsurePartitionsLockTimeout(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	f := dbtest.Seed(t, pool)
	dropLast(t, pool)
	ctx := context.Background()
	writer, err := sys.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = writer.Rollback(ctx) }()
	_, err = writer.Exec(ctx, "UPDATE organization SET name = name WHERE id = $1", f.OrgID) // ROW EXCLUSIVE until rollback
	require.NoError(t, err)

	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- audit.EnsurePartitions(ctx, pool) }()
	select {
	case err := <-done:
		t.Fatalf("EnsurePartitions returned while organization was locked: %v", err)
	case <-time.After(6 * time.Second): // past the first lock_timeout
	}
	require.NoError(t, writer.Rollback(ctx))
	select {
	case err := <-done:
		require.NoError(t, err, "the retry after a lock timeout succeeds")
	case <-time.After(10 * time.Second):
		t.Fatal("EnsurePartitions did not finish")
	}
	assert.Greater(t, time.Since(start), 6*time.Second)
	assert.Subset(t, partitions(t, pool, "query_event"), monthNames(t, pool, "query_event"))
}
