package dbquery

import (
	"context"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const retryText = "werbot: approval required a1: https://w/requests?id=a1; rerun after approval"

func TestMySQLQueryOK(t *testing.T) {
	g := newFakeGateway(func(int, string) (*mysql.Result, error) {
		return rows([]string{"id", "name"}, []any{int64(1), "a"}, []any{int64(2), nil}), nil
	})
	res, err := myQuery(t, mysqlPool(t, g), "SELECT id, name FROM t", 0)
	require.NoError(t, err)
	assert.Equal(t, Result{Status: StatusOK, Columns: []string{"id", "name"}, Rows: [][]any{{"1", "a"}, {"2", nil}}, RowCount: 2}, res)
	assert.Equal(t, []string{"SELECT id, name FROM t"}, g.sent(), "the text goes as one COM_QUERY")
	g.mu.Lock()
	defer g.mu.Unlock()
	assert.Equal(t, "werbot", g.user)
	assert.Zero(t, g.caps&(mysql.CLIENT_MULTI_STATEMENTS|mysql.CLIENT_LOCAL_FILES), "one statement per query, no client files")
}

func TestMySQLQueryDenied(t *testing.T) {
	g := newFakeGateway(func(int, string) (*mysql.Result, error) {
		return nil, myErr(mysql.ER_SPECIFIC_ACCESS_DENIED_ERROR, "42000", "werbot: query denied: x")
	})
	p := mysqlPool(t, g)
	for range 2 {
		res, err := myQuery(t, p, "DROP TABLE t", 0)
		require.NoError(t, err, "a denial is a result, not an error")
		assert.Equal(t, Result{Status: StatusDenied, Message: "werbot: query denied: x"}, res)
	}
	assert.Equal(t, 1, g.count(), "a denial keeps the warm stream")
}

// The gateway refuses a query that needs an approval at once; the same text
// runs again every approvalPoll and passes once it is approved.
func TestMySQLQueryPendingThenApproved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newFakeGateway(func(n int, q string) (*mysql.Result, error) {
			if n == 0 {
				return nil, myErr(mysql.ER_SPECIFIC_ACCESS_DENIED_ERROR, "42000", retryText)
			}
			return one(n, q)
		})
		start := time.Now()
		res, err := myQuery(t, mysqlPool(t, g), "UPDATE t SET a = 1", 0)
		require.NoError(t, err)
		assert.Equal(t, Result{Status: StatusOK, Columns: []string{"a"}, Rows: [][]any{{"1"}}, RowCount: 1}, res)
		assert.Equal(t, approvalPoll, time.Since(start))
		assert.Equal(t, []string{"UPDATE t SET a = 1", "UPDATE t SET a = 1"}, g.sent())
	})
}

func TestMySQLQueryPendingTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newFakeGateway(func(int, string) (*mysql.Result, error) {
			return nil, myErr(mysql.ER_SPECIFIC_ACCESS_DENIED_ERROR, "42000", retryText)
		})
		start := time.Now()
		res, err := myQuery(t, mysqlPool(t, g), "UPDATE t SET a = 1", 0)
		require.NoError(t, err)
		assert.Equal(t, Result{Status: StatusPending, ApprovalID: "a1", ApprovalURL: "https://w/requests?id=a1", Message: pendingMessage}, res)
		assert.Equal(t, pendingAfter, time.Since(start))
		assert.Len(t, g.sent(), 11)
	})
}

func TestMySQLQueryTruncated(t *testing.T) {
	g := newFakeGateway(func(n int, q string) (*mysql.Result, error) {
		if n == 0 {
			return cut(myErr(mysql.ER_QUERY_INTERRUPTED, "70100", "werbot: result truncated at 2 rows"), []string{"a"}, []any{int64(1)}, []any{int64(2)}), nil
		}
		return one(n, q)
	})
	p := mysqlPool(t, g)
	res, err := myQuery(t, p, "SELECT a FROM t", 0)
	require.NoError(t, err)
	assert.Equal(t, Result{Status: StatusOK, Columns: []string{"a"}, Rows: [][]any{{"1"}, {"2"}}, RowCount: 2, Truncated: true}, res)

	res, err = myQuery(t, p, "SELECT 1", 0)
	require.NoError(t, err)
	assert.Equal(t, 1, res.RowCount)
	assert.Equal(t, 1, g.count(), "the cut reply ended in step: the stream stays warm")
}

func TestMySQLQueryMaxRows(t *testing.T) {
	g := newFakeGateway(func(int, string) (*mysql.Result, error) {
		return rows([]string{"n"}, []any{int64(1)}, []any{int64(2)}, []any{int64(3)}, []any{int64(4)}, []any{int64(5)}), nil
	})
	p := mysqlPool(t, g)
	res, err := myQuery(t, p, "SELECT n FROM t", 2)
	require.NoError(t, err)
	assert.Equal(t, Result{Status: StatusOK, Columns: []string{"n"}, Rows: [][]any{{"1"}, {"2"}}, RowCount: 2, Truncated: true}, res)

	res, err = myQuery(t, p, "SELECT n FROM t", 0)
	require.NoError(t, err, "the rest of the rows was read: the stream stays in step")
	assert.Equal(t, 5, res.RowCount)
	assert.False(t, res.Truncated)
	assert.Equal(t, 1, g.count())
}

func TestMySQLQueryWrite(t *testing.T) {
	g := newFakeGateway(func(int, string) (*mysql.Result, error) {
		return &mysql.Result{AffectedRows: 3}, nil
	})
	res, err := myQuery(t, mysqlPool(t, g), "INSERT INTO t VALUES (1), (2), (3)", 0)
	require.NoError(t, err)
	assert.Equal(t, Result{Status: StatusOK, Columns: []string{}, Rows: [][]any{}, RowCount: 3}, res)
}

// A database error is an error of the call; the stream stays warm.
func TestMySQLQueryDBError(t *testing.T) {
	g := newFakeGateway(func(int, string) (*mysql.Result, error) {
		return nil, myErr(mysql.ER_NO_SUCH_TABLE, "42S02", "Table 'app.nope' doesn't exist")
	})
	p := mysqlPool(t, g)
	for range 2 {
		_, err := myQuery(t, p, "SELECT * FROM nope", 0)
		require.EqualError(t, err, "mysql error 1146 (42S02): Table 'app.nope' doesn't exist")
	}
	assert.Equal(t, 1, g.count())
}

// Only the gateway's exact retry text is an approval to wait for, and only
// its truncation text marks a cut result; anything else is a denial or a
// database error.
func TestMySQLQueryPrefixFromDatabaseIgnored(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want Result
		fail string
	}{
		{"database prefix", myErr(1227, "42000", "database: "+retryText), Result{Status: StatusDenied, Message: "database: " + retryText}, ""},
		{"trailing text", myErr(1227, "42000", retryText+"; x"), Result{Status: StatusDenied, Message: retryText + "; x"}, ""},
		{"database own 1227", myErr(1227, "42000", "Access denied; you need the SUPER privilege"), Result{Status: StatusDenied, Message: "Access denied; you need the SUPER privilege"}, ""},
		{"other code", myErr(1644, "45000", retryText), Result{}, "mysql error 1644 (45000): " + retryText},
		{"database interrupt", myErr(1317, "70100", "Query execution was interrupted"), Result{}, "mysql error 1317 (70100): Query execution was interrupted"},
		{"truncation prefix", myErr(1317, "70100", "database: werbot: result truncated at 2 rows"), Result{}, "mysql error 1317 (70100): database: werbot: result truncated at 2 rows"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newFakeGateway(func(int, string) (*mysql.Result, error) { return nil, tc.err })
				res, err := myQuery(t, mysqlPool(t, g), "SELECT f()", 0)
				if tc.fail != "" {
					require.EqualError(t, err, tc.fail)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, tc.want, res)
				assert.Len(t, g.sent(), 1, "no approval wait")
			})
		})
	}
}

// A query on a stream that ended while idle never reached the gateway: it
// runs on a new stream.
func TestMySQLStreamEndedWhileIdle(t *testing.T) {
	g := newFakeGateway(one)
	p := mysqlPool(t, g)
	_, err := myQuery(t, p, "SELECT 1", 0)
	require.NoError(t, err)
	g.mu.Lock()
	end := g.ends[0]
	g.mu.Unlock()
	_ = end.Close()
	<-g.closed
	res, err := myQuery(t, p, "SELECT 1", 0)
	require.NoError(t, err)
	assert.Equal(t, 1, res.RowCount)
	assert.Equal(t, 2, g.count())
}

// A call that ends while the gateway answers ends the query and its stream.
func TestMySQLQueryContextDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := make(chan struct{})
		g := newFakeGateway(func(n int, q string) (*mysql.Result, error) {
			if q == "SELECT SLEEP(60)" {
				<-hold
			}
			return one(n, q)
		})
		p := mysqlPool(t, g)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		_, err := p.Query(ctx, "mysql", Query{Resource: "db", Text: "SELECT SLEEP(60)"})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		close(hold)

		res, err := myQuery(t, p, "SELECT 1", 0)
		require.NoError(t, err)
		assert.Equal(t, 1, res.RowCount)
		assert.Equal(t, 2, g.count(), "the cut stream was closed")
	})
}

// A gateway that never answers the handshake fails the open at the end of
// the call.
func TestMySQLOpenContextDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		client, end := net.Pipe()
		defer func() { _ = end.Close() }()
		_, err := openMySQL(ctx, client)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}
