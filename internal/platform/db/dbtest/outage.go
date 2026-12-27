package dbtest

import (
	"context"
	"net"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Outage breaks the connections of its pool (WithOutage).
type Outage struct {
	mu     sync.Mutex
	at     string // the statement that meets the outage, "" for none
	commit bool   // not the statement but the COMMIT after it
	silent bool   // no answer and no broken connection
	stay   bool
	gone   bool
}

// WithOutage returns a pool like pool, with a lock_timeout of 200 ms, and its Outage.
func WithOutage(t testing.TB, pool *pgxpool.Pool) (*pgxpool.Pool, *Outage) {
	t.Helper()
	o := &Outage{}
	cfg := pool.Config()
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = "200ms"
	dial := cfg.ConnConfig.DialFunc
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if o.isGone() {
			return nil, syscall.ECONNREFUSED
		}
		c, err := dial(ctx, network, addr)
		return &breakable{Conn: c}, err
	}
	cfg.ConnConfig.Tracer = o
	own, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("dbtest: pool: %v", err)
	}
	t.Cleanup(own.Close)
	return own, o
}

// Lose breaks the connection that sends the next statement with sql in it, before the server
// gets it. With stay the database cannot be reached from then on, until Back.
func (o *Outage) Lose(sql string, stay bool) { o.arm(sql, false, false, stay) }

// LoseCommit is Lose for the answer to the COMMIT of the transaction of that statement:
// the server has committed, and the caller cannot know it.
func (o *Outage) LoseCommit(sql string, stay bool) { o.arm(sql, true, false, stay) }

// Mute is Lose without a sign of it: the statement runs and no answer ever comes.
func (o *Outage) Mute(sql string) { o.arm(sql, false, true, false) }

// MuteCommit is Mute for the COMMIT of the transaction of that statement.
func (o *Outage) MuteCommit(sql string) { o.arm(sql, true, true, false) }

// Back ends the outage.
func (o *Outage) Back() { o.mu.Lock(); defer o.mu.Unlock(); o.at, o.gone = "", false }

func (o *Outage) arm(sql string, commit, silent, stay bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.at, o.commit, o.silent, o.stay = sql, commit, silent, stay
}

func (o *Outage) isGone() bool { o.mu.Lock(); defer o.mu.Unlock(); return o.gone }

// TraceQueryStart implements pgx.QueryTracer.
func (o *Outage) TraceQueryStart(ctx context.Context, conn *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	o.meet(conn, q.SQL)
	return ctx
}

// TraceQueryEnd implements pgx.QueryTracer.
func (*Outage) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TraceBatchStart implements pgx.BatchTracer.
func (o *Outage) TraceBatchStart(ctx context.Context, conn *pgx.Conn, b pgx.TraceBatchStartData) context.Context {
	for _, q := range b.Batch.QueuedQueries {
		o.meet(conn, q.SQL)
	}
	return ctx
}

// TraceBatchQuery implements pgx.BatchTracer.
func (*Outage) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}

// TraceBatchEnd implements pgx.BatchTracer.
func (*Outage) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

func (o *Outage) meet(conn *pgx.Conn, sql string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	c := conn.PgConn().Conn().(*breakable)
	hit := o.at != "" && strings.Contains(sql, o.at)
	switch {
	case o.gone:
		_ = c.Close()
	case hit && o.commit:
		o.at, c.last = "", true
	case hit && !o.silent:
		o.at, o.gone = "", o.stay
		_ = c.Close()
	case hit, c.last && sql == "commit":
		o.at, o.gone = "", o.stay
		c.deaf, c.silent = true, o.silent
	}
}

// breakable is a connection; deaf: it breaks when the server answers, silent: it goes on
// without the answer. last: the transaction that runs on it is to end so.
type breakable struct {
	net.Conn
	last, deaf, silent bool
}

func (c *breakable) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	for c.silent && err == nil {
		n, err = c.Conn.Read(b)
	}
	if c.deaf && err == nil {
		_ = c.Close()
		return 0, net.ErrClosed
	}
	return n, err
}

// Away ends all connections to the database of pool and lets nobody in until back, which the
// end of the test calls too: a server that runs on it loses its database.
func Away(t testing.TB, pool *pgxpool.Pool) (back func()) {
	t.Helper()
	ctx := context.Background()
	conn, err := LoginPool(t, pool).Acquire(ctx)
	if err != nil {
		t.Fatalf("dbtest: connection: %v", err)
	}
	limit := func(n string) {
		if _, err := conn.Exec(ctx, "ALTER DATABASE "+pgx.Identifier{pool.Config().ConnConfig.Database}.Sanitize()+" CONNECTION LIMIT "+n); err != nil {
			t.Errorf("dbtest: connection limit: %v", err)
		}
	}
	back = sync.OnceFunc(func() { limit("-1"); conn.Release() })
	t.Cleanup(back)
	limit("0")
	if _, err := conn.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity
		WHERE datname = current_database() AND pid <> pg_backend_pid()`); err != nil {
		t.Fatalf("dbtest: end connections: %v", err)
	}
	return back
}
