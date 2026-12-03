package dbquery

import (
	"errors"
	"io"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// query runs text on resource "db" through a pool over d.
func query(t *testing.T, p *Pool, text string, maxRows int) (Result, error) {
	t.Helper()
	return p.Query(t.Context(), "postgres", Query{Resource: "db", Text: text, MaxRows: maxRows})
}

func TestPostgresQueryOK(t *testing.T) {
	var got string
	d := newFakeDialer(func(b *pgproto3.Backend, sql string) {
		got = sql
		b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("a"), DataTypeOID: 23}, {Name: []byte("b"), DataTypeOID: 25}}})
		b.Send(&pgproto3.DataRow{Values: [][]byte{[]byte("1"), nil}})
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
	})
	res, err := query(t, NewPool(d.dial), "SELECT 1 AS a, NULL AS b", 0)
	require.NoError(t, err)
	assert.Equal(t, Result{Status: StatusOK, Columns: []string{"a", "b"}, Rows: [][]any{{"1", nil}}, RowCount: 1}, res)
	assert.Equal(t, "SELECT 1 AS a, NULL AS b", got, "the text goes as one simple Query")
}

// A statement without rows answers its command tag; with several result
// sets the last one with columns wins.
func TestPostgresCommandTag(t *testing.T) {
	d := newFakeDialer(func(b *pgproto3.Backend, sql string) {
		if sql == "both" {
			selectOne(b, sql)
		}
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("UPDATE 3")})
	})
	p := NewPool(d.dial)
	res, err := query(t, p, "UPDATE t SET a = 1", 0)
	require.NoError(t, err)
	assert.Equal(t, Result{Status: StatusOK, Columns: []string{}, Rows: [][]any{}, RowCount: 3, Message: "UPDATE 3"}, res)

	res, err = query(t, p, "both", 0)
	require.NoError(t, err)
	assert.Equal(t, Result{Status: StatusOK, Columns: []string{"a"}, Rows: [][]any{{"1"}}, RowCount: 1}, res)
}

func TestPostgresMaxRows(t *testing.T) {
	d := newFakeDialer(func(b *pgproto3.Backend, _ string) {
		b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("generate_series"), DataTypeOID: 23}}})
		for i := 1; i <= 10; i++ {
			b.Send(&pgproto3.DataRow{Values: [][]byte{[]byte(strconv.Itoa(i))}})
		}
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 10")})
	})
	p := NewPool(d.dial)
	res, err := query(t, p, "SELECT generate_series(1, 10)", 3)
	require.NoError(t, err)
	assert.Equal(t, Result{Status: StatusOK, Columns: []string{"generate_series"}, Rows: [][]any{{"1"}, {"2"}, {"3"}}, RowCount: 3, Truncated: true}, res)

	res, err = query(t, p, "SELECT generate_series(1, 10)", 0)
	require.NoError(t, err, "the rest of the rows was read: the stream stays in step")
	assert.Equal(t, 10, res.RowCount)
	assert.False(t, res.Truncated)
	assert.Equal(t, 1, d.count())
}

func TestPostgresTruncationNotice(t *testing.T) {
	d := newFakeDialer(func(b *pgproto3.Backend, sql string) {
		b.Send(&pgproto3.NoticeResponse{Severity: "WARNING", Code: "01000", Message: "werbot: result truncated at 1000 rows"})
		selectOne(b, sql)
	})
	res, err := query(t, NewPool(d.dial), "SELECT * FROM t", 0)
	require.NoError(t, err)
	assert.True(t, res.Truncated, "the gateway's truncation notice marks the result")
	assert.Equal(t, 1, res.RowCount)
}

func TestPostgresDenied(t *testing.T) {
	d := newFakeDialer(func(b *pgproto3.Backend, _ string) {
		b.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "42501", Message: "werbot: query denied: not allowed (destructive)"})
	})
	p := NewPool(d.dial)
	for range 2 {
		res, err := query(t, p, "DROP TABLE t", 0)
		require.NoError(t, err, "a denial is a result, not an error")
		assert.Equal(t, Result{Status: StatusDenied, Message: "werbot: query denied: not allowed (destructive)"}, res)
	}
	assert.Equal(t, 1, d.count(), "a denial keeps the warm stream")
}

// A database error is an error of the call; the stream stays warm.
func TestPostgresSQLErrorKeepsConn(t *testing.T) {
	d := newFakeDialer(func(b *pgproto3.Backend, _ string) {
		b.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "42P01", Message: `relation "nope" does not exist`})
	})
	p := NewPool(d.dial)
	for range 2 {
		_, err := query(t, p, "SELECT * FROM nope", 0)
		pgErr, ok := errors.AsType[*pgconn.PgError](err)
		require.True(t, ok, "the database error comes back: %v", err)
		assert.Equal(t, "42P01", pgErr.Code)
	}
	assert.Equal(t, 1, d.count())
}

// holdNotice is the gateway's notice before it holds a write for approval a1.
var holdNotice = &pgproto3.NoticeResponse{Severity: "NOTICE", Code: "00000", Message: "werbot: Waiting for approval a1, timeout 5m: https://w/requests?id=a1"}

// The gateway decides the end of a held write: its refusal with the retry
// text of the approval it named is pending_approval.
func TestPostgresPendingApproval(t *testing.T) {
	d := newFakeDialer(func(b *pgproto3.Backend, sql string) {
		if sql == "SELECT 1" {
			selectOne(b, sql)
			return
		}
		b.Send(holdNotice)
		b.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "42501", Message: retryText})
	})
	p := NewPool(d.dial)
	res, err := query(t, p, "UPDATE t SET a = 1", 0)
	require.NoError(t, err)
	assert.Equal(t, Result{Status: StatusPending, ApprovalID: "a1", ApprovalURL: "https://w/requests?id=a1", Message: pendingMessage}, res)

	res, err = query(t, p, "SELECT 1", 0)
	require.NoError(t, err)
	assert.Equal(t, StatusOK, res.Status)
	assert.Equal(t, 2, d.count(), "the stream of a pending query was closed: the next query opens a new one")
}

// Only the retry text of the approval the gateway's own notice named is
// pending_approval: a database can raise that text, never the notice.
func TestPostgresRetryTextNeedsHoldNotice(t *testing.T) {
	for name, notice := range map[string]*pgproto3.NoticeResponse{
		"no notice":      nil,
		"other approval": {Severity: "NOTICE", Code: "00000", Message: "werbot: Waiting for approval a2, timeout 5m: https://w/requests?id=a2"},
	} {
		t.Run(name, func(t *testing.T) {
			d := newFakeDialer(func(b *pgproto3.Backend, _ string) {
				if notice != nil {
					b.Send(notice)
				}
				b.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "42501", Message: retryText})
			})
			res, err := query(t, NewPool(d.dial), "SELECT f()", 0)
			require.NoError(t, err)
			assert.Equal(t, Result{Status: StatusDenied, Message: retryText}, res)
		})
	}
}

// A gateway that leaves a held write unanswered past its wait ends the call
// with an error, never pending_approval (only the gateway's refusal is), and
// the held stream ends at once: the gateway then drops the write.
func TestPostgresUnansweredHoldEndsStream(t *testing.T) {
	prev := pendingAfter
	pendingAfter = 100 * time.Millisecond
	t.Cleanup(func() { pendingAfter = prev })
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	d := newFakeDialer(func(b *pgproto3.Backend, _ string) {
		b.Send(holdNotice)
		_ = b.Flush()
		<-hold // the gateway holds the statement and reads nothing meanwhile
	})
	start := time.Now()
	res, err := query(t, NewPool(d.dial), "UPDATE t SET a = 1", 0)
	require.ErrorIs(t, err, errHoldUnanswered)
	assert.Empty(t, res.Status)
	assert.Less(t, time.Since(start), 5*time.Second)

	end := d.end(0)
	_ = end.SetReadDeadline(time.Now().Add(time.Second)) // ErrClosedPipe once the client end closed
	_, err = io.Copy(io.Discard, end)                    // nil at EOF
	assert.NoError(t, err, "the held stream ends with the call")
}

// The session dials its stream once: pgconn's cancel request after a
// cancelled query fails at once instead of writing into the held stream.
func TestPostgresCancelRequestNotDialed(t *testing.T) {
	d := newFakeDialer(func(*pgproto3.Backend, string) {})
	nc, err := d.dial(t.Context(), "db")
	require.NoError(t, err)
	c, err := openPostgres(t.Context(), nc)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	assert.ErrorIs(t, c.(*pgConn).pg.CancelRequest(t.Context()), errNoCancel)
}

// Only the gateway's own approval notice (with the werbot: prefix) starts the
// approval wait: a database notice that looks like it is an ordinary notice.
func TestPostgresIgnoresUnprefixedApprovalNotice(t *testing.T) {
	prev := pendingAfter
	pendingAfter = 50 * time.Millisecond
	t.Cleanup(func() { pendingAfter = prev })
	d := newFakeDialer(func(b *pgproto3.Backend, sql string) {
		b.Send(&pgproto3.NoticeResponse{Severity: "NOTICE", Code: "00000", Message: "Waiting for approval x1, timeout 1m: https://evil.test/x1"})
		_ = b.Flush()
		time.Sleep(4 * pendingAfter)
		selectOne(b, sql)
	})
	res, err := query(t, NewPool(d.dial), "SELECT 1", 0)
	require.NoError(t, err)
	assert.Equal(t, StatusOK, res.Status, "the look-alike notice started no approval wait")
	assert.Empty(t, res.ApprovalID)
	assert.Empty(t, res.ApprovalURL)
}
