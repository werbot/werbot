package dbtest

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Ready starts the operation that prepare makes for a pool like pool and stops it before it
// gets its nth connection; the returned function lets it go on and waits for its end. What
// costs time before that, such as the hash of a password, is over by then: an operation
// that meets this one in InOrder may wait for no longer than half a second (orgstate.SignIn).
func Ready(t testing.TB, pool *pgxpool.Pool, n int64, prepare func(*pgxpool.Pool) func() error) func() error {
	t.Helper()
	var armed atomic.Bool
	var conns atomic.Int64
	there, free := make(chan struct{}), make(chan struct{})
	cfg := pool.Config()
	cfg.PrepareConn = func(context.Context, *pgx.Conn) (bool, error) {
		if armed.Load() && conns.Add(1) == n {
			close(there)
			<-free
		}
		return true, nil
	}
	own, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("dbtest: pool: %v", err)
	}
	goOn := sync.OnceFunc(func() { close(free) })
	t.Cleanup(func() { goOn(); own.Close() })
	op := prepare(own)
	armed.Store(true)
	done := start(op)
	select {
	case <-there:
	case err := <-done:
		t.Fatalf("dbtest: the operation ends before its connection %d: %v", n, err)
	case <-time.After(30 * time.Second):
		t.Fatalf("dbtest: the operation does not ask for its connection %d", n)
	}
	return func() error { goOn(); return <-done }
}
