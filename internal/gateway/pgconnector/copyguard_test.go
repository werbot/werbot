package pgconnector

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

const copyRefusal = "werbot: COPY is not allowed in this session"

// restricted runs the sessions of a proxy with RestrictAll, as a gated
// session does.
func restricted(p *proxy) {
	p.prepare = func(_ context.Context, s *gateway.Session) error {
		s.Restrictions = gateway.RestrictAll
		return nil
	}
}

// copySession is a pgconn session through a new proxy (with opts) to a
// fresh database with table t holding the row 1.
func copySession(t *testing.T, opts ...func(*proxy)) (*pgconn.PgConn, *proxy, string) {
	t.Helper()
	cfg, secret := realPG(t)
	p := serveProxy(t.Context(), t, testResource(t, cfg), secret, opts...)
	conn, err := pgconn.Connect(t.Context(), p.connectURL(cfg.GetDatabase()))
	require.NoError(t, err)
	_, err = conn.Exec(t.Context(), "create table t (n int); insert into t values (1)").ReadAll()
	require.NoError(t, err, "positive control: the session runs")
	return conn, p, cfg.GetDatabase()
}

func rowsOfT(t *testing.T, conn *pgconn.PgConn) string {
	t.Helper()
	res, err := conn.Exec(t.Context(), "select string_agg(n::text, ',' order by n) from t").ReadAll()
	require.NoError(t, err)
	return string(res[0].Rows[0][0])
}

// copyLine is the querylog line of the operation whose text starts with prefix.
func copyLine(t *testing.T, es []dbproxy.Entry, prefix string) dbproxy.Entry {
	t.Helper()
	for _, e := range es {
		if strings.HasPrefix(e.Text, prefix) {
			return e
		}
	}
	t.Fatalf("no line of %q in %+v", prefix, es)
	return dbproxy.Entry{}
}

// rawCopy sends msgs from a raw client of p and returns the types of the
// copy replies up to ReadyForQuery and the SQLSTATE and text of the error.
func rawCopy(t *testing.T, p *proxy, db string, msgs ...pgproto3.FrontendMessage) (seen map[string]int, code, msg string) {
	t.Helper()
	conn, f := rawLogin(t, p, db)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
	send(t, f, msgs...)
	seen = map[string]int{}
	for {
		m, err := f.Receive()
		require.NoError(t, err)
		switch m := m.(type) {
		case *pgproto3.CopyInResponse:
			seen["CopyInResponse"]++
		case *pgproto3.CopyOutResponse:
			seen["CopyOutResponse"]++
		case *pgproto3.CopyData:
			seen["CopyData"]++
		case *pgproto3.ErrorResponse:
			code, msg = m.Code, m.Message
		case *pgproto3.ReadyForQuery:
			terminate(t, f)
			return seen, code, msg
		}
	}
}

// TestCopyOutNeverReachesClient: with NoBulkCopy a COPY TO STDOUT reaches
// the client as ERROR 42501 and not one CopyData; its query is canceled at
// the database (cancel line), the session goes on, and the querylog line of
// the COPY is denied with the same text.
func TestCopyOutNeverReachesClient(t *testing.T) {
	conn, p, db := copySession(t, restricted)
	const query = "copy (select generate_series(1, 20000000)) to stdout"
	var out bytes.Buffer
	_, err := conn.CopyTo(t.Context(), &out, query)
	pe := pgErr(t, err)
	assert.Equal(t, [3]string{"ERROR", "42501", copyRefusal}, [3]string{pe.Severity, pe.Code, pe.Message})
	assert.Zero(t, out.Len(), "no COPY data reached the client")
	assert.Equal(t, "1", rowsOfT(t, conn), "the session goes on")
	require.NoError(t, conn.Close(t.Context()))
	es := p.entries(t)
	line := copyLine(t, es, "copy (select")
	assert.Equal(t, [2]string{"deny", "42501: " + copyRefusal}, [2]string{line.Decision, line.Error})
	assert.True(t, strings.Contains(fmtKinds(es), "cancel"), "the database got a cancel request: %s", fmtKinds(es))

	seen, code, msg := rawCopy(t, p, db, &pgproto3.Query{String: "copy t to stdout"})
	assert.Equal(t, map[string]int{}, seen, "no CopyOutResponse, no CopyData")
	assert.Equal(t, [2]string{"42501", copyRefusal}, [2]string{code, msg})
}

// TestCopyInRefused: with NoBulkCopy a COPY FROM STDIN fails with 42501 and
// copies nothing, also from a client that sends its data without waiting
// for CopyInResponse (pgconn); a client that waits never gets one, through
// a query or an execute.
func TestCopyInRefused(t *testing.T) {
	conn, p, db := copySession(t, restricted)
	_, err := conn.CopyFrom(t.Context(), strings.NewReader("2\n3\n"), "copy t from stdin")
	pe := pgErr(t, err)
	assert.Equal(t, [2]string{"42501", copyRefusal}, [2]string{pe.Code, pe.Message})
	assert.Equal(t, "1", rowsOfT(t, conn), "no row copied")
	require.NoError(t, conn.Close(t.Context()))
	es := p.entries(t)
	line := copyLine(t, es, "copy t from")
	assert.Equal(t, [2]string{"deny", "42501: " + copyRefusal}, [2]string{line.Decision, line.Error})
	assert.Equal(t, int64(1), copyLine(t, es, "select string_agg").Rows, "the next query's line")

	for name, msgs := range map[string][]pgproto3.FrontendMessage{
		"query":   {&pgproto3.Query{String: "copy t from stdin"}},
		"execute": {&pgproto3.Parse{Query: "copy t from stdin"}, &pgproto3.Bind{}, &pgproto3.Execute{}, &pgproto3.Sync{}},
	} {
		seen, code, msg := rawCopy(t, p, db, msgs...)
		assert.Equal(t, map[string]int{}, seen, "%s: no CopyInResponse", name)
		assert.Equal(t, [2]string{"42501", copyRefusal}, [2]string{code, msg}, name)
	}
}

// TestCopyAllowedWithoutRestriction: without NoBulkCopy COPY runs both
// ways as in stage 17.
func TestCopyAllowedWithoutRestriction(t *testing.T) {
	conn, p, _ := copySession(t)
	tag, err := conn.CopyFrom(t.Context(), strings.NewReader("2\n3\n"), "copy t from stdin")
	require.NoError(t, err)
	assert.Equal(t, int64(2), tag.RowsAffected())
	var out bytes.Buffer
	_, err = conn.CopyTo(t.Context(), &out, "copy t to stdout")
	require.NoError(t, err)
	assert.Equal(t, "1\n2\n3\n", out.String())
	require.NoError(t, conn.Close(t.Context()))
	assert.Equal(t, "allow", copyLine(t, p.entries(t), "copy t to").Decision)
}

// fmtKinds lists the kinds of es.
func fmtKinds(es []dbproxy.Entry) string {
	kinds := make([]string, 0, len(es))
	for _, e := range es {
		kinds = append(kinds, e.Kind)
	}
	return strings.Join(kinds, ",")
}
