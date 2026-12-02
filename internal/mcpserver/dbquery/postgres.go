package dbquery

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func init() { Register("postgres", openPostgres) }

// pgSettings pin every connection setting the PG* environment could
// otherwise supply: plain protocol 3.0 to the gateway, no TLS, no password,
// no database (the resource's default). Quoted empty values clear a key.
const pgSettings = "host=127.0.0.1 port=5432 user=werbot dbname='' sslmode=disable sslcertmode=allow sslnegotiation=postgres " +
	"target_session_attrs=any min_protocol_version=3.0 max_protocol_version=3.0 channel_binding=prefer " +
	"require_auth='' passfile='' sslrootcert='' sslcert='' sslkey=''"

// closeTimeout bounds the Terminate of Close.
const closeTimeout = 5 * time.Second

// pgDenied is the SQLSTATE of a refused query (the gateway's werbot: query
// denied, or the database's own permission error).
const pgDenied = "42501"

var (
	// approvalNotice is the gateway's NOTICE before it holds a query; the
	// gateway drops database notices with its werbot: prefix.
	approvalNotice = regexp.MustCompile(`^werbot: Waiting for approval (\S+), timeout \S+: (\S+)$`)
	// truncatedNotice starts the gateway's WARNING when it cut a result.
	truncatedNotice = "werbot: result truncated"
)

const pendingMessage = "waiting for an approval; call db_query again with the same resource and query once it is approved"

var (
	// errHoldUnanswered ends a query the gateway held past holdLimit without
	// an answer; only the gateway's refusal is pending_approval.
	errHoldUnanswered = errors.New("postgres: no answer from the gateway after the approval wait; the write may have run, check before running it again")
	// errNoCancel refuses a second dial of a session's stream.
	errNoCancel = errors.New("postgres: the session's stream takes no cancel request")
)

// pgConn is a warm PostgreSQL session through the gateway.
type pgConn struct {
	pg   *pgconn.PgConn
	nc   net.Conn // the gateway stream
	wait *wait    // of the running query; nil between queries
}

// wait is the state the notices of one query set.
type wait struct {
	cancel    context.CancelFunc
	truncated bool
	id, url   string
	timer     *time.Timer
	fired     atomic.Bool // the hold passed holdLimit unanswered: the query was cancelled
}

// holdLimit is how long a query held for an approval waits for the
// gateway's answer after its notice: the gateway refuses it with the retry
// text by PendingAfter, or runs it once approved before then, within the
// agent's statement_timeout (30 s by default).
func holdLimit() time.Duration { return UnansweredAfter(pendingAfter) }

func openPostgres(ctx context.Context, conn net.Conn) (Conn, error) {
	cfg, err := pgconn.ParseConfig(pgSettings)
	if err != nil {
		return nil, fmt.Errorf("postgres: connection settings: %w", err)
	}
	c := &pgConn{nc: conn}
	cfg.Database, cfg.User, cfg.Password, cfg.TLSConfig, cfg.RuntimeParams = "", "werbot", "", nil, map[string]string{}
	cfg.Fallbacks, cfg.ValidateConnect, cfg.AfterConnect, cfg.AfterNetConnect, cfg.OAuthTokenProvider = nil, nil, nil, nil, nil
	var dialed atomic.Bool
	cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) { // a cancel request fails at once
		if dialed.Swap(true) {
			return nil, errNoCancel
		}
		return conn, nil
	}
	cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) { c.notice(n) }
	if c.pg, err = pgconn.ConnectConfig(ctx, cfg); err != nil {
		return nil, err
	}
	return c, nil
}

// notice reads the gateway's notices of the running query: truncation, and
// the approval hold, which starts the holdLimit timer.
func (c *pgConn) notice(n *pgconn.Notice) {
	w := c.wait
	if w == nil {
		return
	}
	if strings.HasPrefix(n.Message, truncatedNotice) {
		w.truncated = true
		return
	}
	if m := approvalNotice.FindStringSubmatch(n.Message); m != nil && w.timer == nil {
		w.id, w.url = m[1], m[2]
		w.timer = time.AfterFunc(holdLimit(), func() { w.fired.Store(true); w.cancel() })
	}
}

// Query runs q.Text as one simple-protocol Query. A query held for an
// approval longer than holdLimit is cancelled, which ends the session.
func (c *pgConn) Query(ctx context.Context, q Query) (Result, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w := &wait{cancel: cancel}
	c.wait = w
	defer func() {
		c.wait = nil
		if w.timer != nil {
			w.timer.Stop()
		}
	}()
	res, err := readResults(c.pg.Exec(ctx, q.Text), q.MaxRows)
	res.Truncated = res.Truncated || w.truncated
	return c.outcome(res, err, w)
}

// outcome sorts the end of a query: held past holdLimit, refused (pending
// or denied), a database error on a usable session, a stream that ended
// while idle.
func (c *pgConn) outcome(res Result, err error, w *wait) (Result, error) {
	if err == nil {
		return res, nil
	}
	pgErr, isPg := errors.AsType[*pgconn.PgError](err)
	switch {
	case w.fired.Load():
		return Result{}, errHoldUnanswered
	case isPg && pgErr.Code == pgDenied:
		return w.refused(pgErr.Message), nil
	case isPg && !c.pg.IsClosed():
		return Result{}, sqlError{err}
	case pgconn.SafeToRetry(err):
		return Result{}, fmt.Errorf("%w: %w", errUnsent, err)
	}
	return Result{}, err
}

// refused is the Result of a refusal msg: pending_approval only for the
// retry text of the approval the gateway's own notice named (a database can
// raise that text, never the notice), else denied.
func (w *wait) refused(msg string) Result {
	res := refused(msg)
	if res.Status == StatusPending && (res.ApprovalID != w.id || res.ApprovalURL != w.url) {
		return Result{Status: StatusDenied, Message: msg}
	}
	return res
}

// readResults reads every result of mrr: the last set with columns, or the
// last command tag; past maxRows (above 0) rows are read and dropped.
func readResults(mrr *pgconn.MultiResultReader, maxRows int) (Result, error) {
	res := Result{Status: StatusOK, Columns: []string{}, Rows: [][]any{}}
	sets := false
	for mrr.NextResult() {
		rr := mrr.ResultReader()
		if fields := rr.FieldDescriptions(); fields != nil {
			res, sets = readSet(rr, fields, maxRows), true
			continue
		}
		tag, err := rr.Close()
		if err == nil && !sets {
			res.RowCount, res.Message = int(tag.RowsAffected()), tag.String()
		}
	}
	return res, mrr.Close()
}

// readSet reads one result set, keeping up to maxRows rows when above 0.
func readSet(rr *pgconn.ResultReader, fields []pgconn.FieldDescription, maxRows int) Result {
	res := Result{Status: StatusOK, Columns: make([]string, len(fields)), Rows: [][]any{}}
	for i, f := range fields {
		res.Columns[i] = f.Name
	}
	for rr.NextRow() {
		if maxRows > 0 && len(res.Rows) == maxRows {
			res.Truncated = true
			continue
		}
		vals := rr.Values()
		row := make([]any, len(vals))
		for i, v := range vals {
			if v != nil {
				row[i] = string(v)
			}
		}
		res.Rows = append(res.Rows, row)
	}
	_, _ = rr.Close() // its error is the MultiResultReader's
	res.RowCount = len(res.Rows)
	return res
}

// Close ends the session with a Terminate, then closes the stream: at once
// too after a cancelled query, whose session pgconn closed already (it would
// keep the stream up to 15 s).
func (c *pgConn) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	err := c.pg.Close(ctx)
	_ = c.nc.Close() // closed already after a Terminate
	return err
}
