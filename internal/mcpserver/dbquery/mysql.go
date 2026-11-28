package dbquery

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"
	"time"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/go-mysql-org/go-mysql/mysql"
)

func init() { Register("mysql", openMySQL) }

var (
	// retryRefusal is the gateway's ERR 1227 for a query that needs an
	// approval; the gateway rewrites database errors with its werbot: prefix.
	retryRefusal = regexp.MustCompile(`^werbot: approval required (\S+): (\S+); rerun after approval$`)
	// truncatedRefusal starts the gateway's ERR 1317 when it cut a result.
	truncatedRefusal = "werbot: result truncated at "
)

// mysqlSession is a warm MySQL session through the gateway.
type mysqlSession struct {
	c  *client.Conn
	nc *sentConn
}

// sentConn notes whether a query wrote any byte to the stream.
type sentConn struct {
	net.Conn
	sent bool
}

func (s *sentConn) Write(b []byte) (int, error) {
	n, err := s.Conn.Write(b)
	s.sent = s.sent || n > 0
	return n, err
}

// openMySQL logs in to the gateway as werbot without a password and with the
// client's default capabilities: no multiple statements, no client files.
// The gateway logs in to the database.
func openMySQL(ctx context.Context, conn net.Conn) (Conn, error) {
	nc := &sentConn{Conn: conn}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	c, err := client.ConnectWithDialer(ctx, "tcp", "127.0.0.1:3306", "werbot", "", "",
		func(context.Context, string, string) (net.Conn, error) { return nc, nil })
	if !stop() {
		if err == nil {
			_ = c.Close()
		}
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	return &mysqlSession{c: c, nc: nc}, nil
}

// Query runs q.Text as one COM_QUERY; a query that waits for an approval
// runs again until it passes or pendingAfter ends.
func (m *mysqlSession) Query(ctx context.Context, q Query) (Result, error) {
	return pollApproval(ctx, func(ctx context.Context) (Result, error) { return m.run(ctx, q) })
}

// run runs q.Text once. A call that ends while it runs cuts the stream.
func (m *mysqlSession) run(ctx context.Context, q Query) (Result, error) {
	r := &rowReader{maxRows: q.MaxRows, res: Result{Status: StatusOK, Columns: []string{}, Rows: [][]any{}}}
	var done mysql.Result
	m.nc.sent = false
	stop := context.AfterFunc(ctx, func() { _ = m.nc.SetDeadline(time.Now()) })
	err := m.c.ExecuteSelectStreaming(q.Text, &done, r.row, r.columns)
	if !stop() && err != nil {
		return Result{}, ctx.Err()
	}
	r.res.RowCount = len(r.res.Rows)
	if !r.set {
		r.res.RowCount = int(done.AffectedRows) //nolint:gosec // a count of rows fits in an int
	}
	if err != nil {
		return m.outcome(r.res, err)
	}
	return r.res, nil
}

// outcome sorts the error of a query: the gateway's retry refusal, its other
// refusals, a cut result, a database error on a usable session, a stream
// that ended while idle.
func (m *mysqlSession) outcome(res Result, err error) (Result, error) {
	myErr, ok := errors.AsType[*mysql.MyError](err)
	switch {
	case !ok && !m.nc.sent:
		return Result{}, fmt.Errorf("%w: %w", errUnsent, err)
	case !ok:
		return Result{}, err
	case myErr.Code == mysql.ER_SPECIFIC_ACCESS_DENIED_ERROR:
		if r := retryRefusal.FindStringSubmatch(myErr.Message); r != nil {
			return Result{Status: StatusPending, ApprovalID: r[1], ApprovalURL: r[2], Message: pendingMessage}, nil
		}
		return Result{Status: StatusDenied, Message: myErr.Message}, nil
	case myErr.Code == mysql.ER_QUERY_INTERRUPTED && strings.HasPrefix(myErr.Message, truncatedRefusal):
		res.Truncated = true
		return res, nil
	}
	return Result{}, sqlError{fmt.Errorf("mysql error %d (%s): %s", myErr.Code, myErr.State, myErr.Message)}
}

// rowReader keeps the result set of one query, up to maxRows rows when
// above 0; the rest is read and dropped.
type rowReader struct {
	res     Result
	maxRows int
	set     bool // the query answered a result set, not an OK
}

// columns takes the column names. The text protocol sends every value as
// text: each column is read as a string to keep the value as sent.
func (r *rowReader) columns(rs *mysql.Result) error {
	r.set = true
	r.res.Columns = make([]string, len(rs.Fields))
	for i, f := range rs.Fields {
		r.res.Columns[i] = string(f.Name)
		f.Type = mysql.MYSQL_TYPE_VAR_STRING
	}
	return nil
}

func (r *rowReader) row(vals []mysql.FieldValue) error {
	if r.maxRows > 0 && len(r.res.Rows) == r.maxRows {
		r.res.Truncated = true
		return nil
	}
	row := make([]any, len(vals))
	for i := range vals {
		if vals[i].Type != mysql.FieldValueTypeNull {
			row[i] = string(vals[i].AsString())
		}
	}
	r.res.Rows = append(r.res.Rows, row)
	return nil
}

// Close sends COM_QUIT, then closes the stream.
func (m *mysqlSession) Close() error {
	_ = m.nc.SetDeadline(time.Now().Add(closeTimeout))
	if err := m.c.Quit(); err != nil {
		return m.c.Close()
	}
	return nil
}
