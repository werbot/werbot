package dbtest

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// InOrder runs two operations that meet, in a fixed commit order: first stops
// inside its transaction at the rows that gate locks (a SELECT ... FOR UPDATE
// with args), second starts while that transaction is open, and the gate opens
// once second has ended or waits on a lock too.
func InOrder(t testing.TB, pool *pgxpool.Pool, first, second func() error, gate string, args ...any) (firstErr, secondErr error) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("dbtest: gate: %v", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a no-op after Commit
	if tag, err := tx.Exec(ctx, gate, args...); err != nil || tag.RowsAffected() == 0 {
		t.Fatalf("dbtest: gate locks nothing: %v", err)
	}
	login := LoginPool(t, pool) // sees the wait events of the other connections
	waiting := func() (n int) {
		if err := login.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n); err != nil {
			t.Fatalf("dbtest: waiting transactions: %v", err)
		}
		return n
	}
	one := start(first)
	eventually(t, func() bool { return len(one) > 0 || waiting() == 1 })
	if len(one) > 0 {
		t.Fatalf("dbtest: the first operation ends before the gate: %v", <-one)
	}
	two := start(second)
	eventually(t, func() bool { return len(two) > 0 || waiting() == 2 })
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("dbtest: gate: %v", err)
	}
	eventually(t, func() bool { return len(one)+len(two) == 2 })
	return <-one, <-two
}

// start runs op in a goroutine; the channel gets its result.
func start(op func() error) chan error {
	done := make(chan error, 1)
	go func() { done <- op() }()
	return done
}

// eventually waits until ok, at most 30 s.
func eventually(t testing.TB, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("dbtest: an operation neither ends nor waits for a lock")
		}
	}
}
