package dbx

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// errOneQueryRow is any call on a Read but its one QueryRow.
var errOneQueryRow = errors.New("dbx: a Read runs exactly one QueryRow")

// setContext is the organization context of InOrg as one statement.
const setContext = "SELECT set_config('werbot.org_id', $1, true), set_config('werbot.user_id', $2, true)"

// asyncCommit lets a batch's COMMIT return before its WAL is flushed: a
// database crash (not an application crash) may lose the transactions of
// its last moments (about 3 × wal_writer_delay); none is ever half applied.
const asyncCommit = "SET LOCAL synchronous_commit TO off"

// ReadInOrg runs the one statement of fn like InOrg, in one round trip: BEGIN,
// the role, the organization context, the statement and COMMIT go as one pipelined
// batch, under the context of the QueryRow call. fn makes exactly one QueryRow
// call on r (a sqlc DBTX) and scans it; the statement's errors, pgx.ErrNoRows
// included, come from Scan as in a Tx. A failed statement rolls back. Use it
// only for a read of one statement.
func ReadInOrg(pool *pgxpool.Pool, org, user uuid.UUID, fn func(r *Read) error) error {
	if org == uuid.Nil {
		return ErrNoOrg
	}
	return oneStatement(pool, fn, orgContext(org, user)...)
}

// WriteInOrgAsync runs the one write statement of fn like ReadInOrg, with an
// asynchronous commit (asyncCommit). Use it only for a write whose loss in a
// database crash harms nothing.
func WriteInOrgAsync(pool *pgxpool.Pool, org, user uuid.UUID, fn func(r *Read) error) error {
	if org == uuid.Nil {
		return ErrNoOrg
	}
	return oneStatement(pool, fn, append(orgContext(org, user), stmt{sql: asyncCommit})...)
}

// SystemAsync runs the one write statement of fn like WriteInOrgAsync, as
// werbot_system without organization context; it is logged and counted like
// System.
func SystemAsync(pool *pgxpool.Pool, reason Reason, fn func(r *Read) error) error {
	if err := systemTx(reason); err != nil {
		return err
	}
	return oneStatement(pool, fn, stmt{sql: "SET LOCAL ROLE werbot_system"}, stmt{sql: asyncCommit})
}

// stmt is a statement a Read queues after BEGIN, before its own.
type stmt struct {
	sql  string
	args []any
}

// orgContext is the role and the context of InOrg as two statements.
func orgContext(org, user uuid.UUID) []stmt {
	return []stmt{{sql: "SET LOCAL ROLE werbot_app"}, {sql: setContext, args: []any{org.String(), userID(user)}}}
}

// oneStatement runs fn on a Read whose batch queues pre before the statement.
func oneStatement(pool *pgxpool.Pool, fn func(r *Read) error, pre ...stmt) (err error) {
	r := &Read{pool: pool, pre: pre}
	defer func() { // also when fn panics: the connection goes back to the pool
		if ferr := r.finish(); err == nil {
			err = ferr
		}
	}()
	return fn(r)
}

// Read is the statement of a ReadInOrg, WriteInOrgAsync or SystemAsync; only
// QueryRow works, once.
type Read struct {
	pool *pgxpool.Pool
	pre  []stmt
	ctx  context.Context // of the one QueryRow, also for its ROLLBACK
	conn *pgxpool.Conn   // set while the batch is open
	br   pgx.BatchResults
	sent bool
}

// QueryRow sends the batch with sql as its statement.
func (r *Read) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if r.sent {
		return errRow{errOneQueryRow}
	}
	r.sent = true
	conn, err := r.pool.Acquire(ctx)
	if err != nil {
		return errRow{err}
	}
	if limit := limitLockWait(ctx); limit != "" {
		r.pre = append(r.pre, stmt{sql: limit})
	}
	b := &pgx.Batch{}
	b.Queue("BEGIN")
	for _, p := range r.pre {
		b.Queue(p.sql, p.args...)
	}
	b.Queue(sql, args...)
	b.Queue("COMMIT")
	r.ctx, r.conn, r.br = ctx, conn, conn.SendBatch(ctx, b)
	return row{r}
}

// Exec is not supported: a Read runs one QueryRow.
func (*Read) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errOneQueryRow
}

// Query is not supported: a Read runs one QueryRow.
func (*Read) Query(context.Context, string, ...any) (pgx.Rows, error) { return nil, errOneQueryRow }

// CopyFrom is not supported: a Read runs one QueryRow.
func (*Read) CopyFrom(context.Context, pgx.Identifier, []string, pgx.CopyFromSource) (int64, error) {
	return 0, errOneQueryRow
}

// finish reads what is left of the batch (COMMIT), rolls back a transaction a
// failed statement left open and returns the connection. It runs once.
func (r *Read) finish() error {
	if r.conn == nil {
		return nil
	}
	conn := r.conn
	r.conn = nil
	defer conn.Release()
	err := r.br.Close()
	if conn.Conn().PgConn().TxStatus() != 'I' && !conn.Conn().IsClosed() {
		// a failed statement skips COMMIT; Release would close a connection in a transaction
		if _, rerr := conn.Exec(r.ctx, "ROLLBACK"); err == nil {
			err = rerr
		}
	}
	return err
}

// row scans the statement's result: BEGIN and the queued statements come first.
type row struct{ r *Read }

func (w row) Scan(dest ...any) error {
	r := w.r
	if r.conn == nil {
		return errOneQueryRow
	}
	var err error
	for range 1 + len(r.pre) {
		if _, err = r.br.Exec(); err != nil {
			break
		}
	}
	if err == nil {
		err = r.br.QueryRow().Scan(dest...)
	}
	if ferr := r.finish(); err == nil {
		err = ferr
	}
	return err
}

type errRow struct{ err error }

func (e errRow) Scan(...any) error { return e.err }
