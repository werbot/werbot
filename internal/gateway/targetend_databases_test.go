package gateway_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/redcon"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/mongoconnector/mongotest"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

// servePostgres lets every client in, tells ran each query of a session, and answers endless with rows
// without end and every other query with no row.
func servePostgres(ran func(query string)) func(net.Conn) {
	return func(c net.Conn) { postgresBackend(pgproto3.NewBackend(c, c), ran) }
}

// admitPostgres sends the answer to a login without flushing it.
func admitPostgres(b *pgproto3.Backend) error {
	if _, err := b.ReceiveStartupMessage(); err != nil {
		return err
	}
	b.Send(&pgproto3.AuthenticationOk{})
	b.Send(&pgproto3.ParameterStatus{Name: "server_version", Value: "18.0 (fake)"})
	b.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	b.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	b.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{1, 2, 3, 4}})
	b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	return nil
}

func postgresBackend(b *pgproto3.Backend, ran func(query string)) {
	if admitPostgres(b) != nil {
		return
	}
	for b.Flush() == nil {
		m, err := b.Receive()
		q, ok := m.(*pgproto3.Query)
		if err != nil || !ok {
			return
		}
		if q.String != "-- ping" { // pgx sends it after a slow write of the login
			ran(q.String)
		}
		b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("x"), DataTypeOID: 25, DataTypeSize: -1, TypeModifier: -1}}})
		row := &pgproto3.DataRow{Values: [][]byte{bytes.Repeat([]byte("x"), 1000)}}
		for q.String == endless && b.Flush() == nil {
			b.Send(row)
		}
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
		b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	}
}

const endless = "select x from endless"

var endlessQuery, _ = (&pgproto3.Query{String: endless}).Encode(nil)

// postgresSession is a session after the start of the client.
func postgresSession(s *gateway.Session, host string, port uint32) {
	resource(s, "postgres", map[string]any{"host": host, "port": port, "database": "main", "username": "app", "sslmode": "disable"})
	s.PreSession = postgresStart
}

var postgresStart = &pgproto3.StartupMessage{ProtocolVersion: pgproto3.ProtocolVersion30,
	Parameters: map[string]string{"user": "nobody", "database": "main"}}

func postgresTarget(t *testing.T) endTarget {
	return endTarget{addr: serveTCP(t, servePostgres(func(string) {})), session: postgresSession, greet: postgresLogin,
		request: endlessQuery}
}

func postgresLogin(t *testing.T, f *front) {
	t.Helper()
	start, err := postgresStart.Encode(nil)
	require.NoError(t, err)
	send(t, f, start)
	cl := pgproto3.NewFrontend(f.user, f.user)
	for {
		m, err := cl.Receive()
		require.NoError(t, err)
		if _, ready := m.(*pgproto3.ReadyForQuery); ready {
			return
		}
	}
}

func mysqlTarget(t *testing.T) endTarget {
	db := mysqltest.Start(t, mysqltest.Options{User: "app", Password: endPassword, Rows: 2000, RowWidth: 1000})
	return endTarget{addr: db.Addr, request: mysqlQuery, session: mysqlSession, greet: mysqlLogin}
}

var mysqlQuery = append([]byte{9, 0, 0, 0, 3}, "SELECT c"...) // COM_QUERY

func mysqlSession(s *gateway.Session, host string, port uint32) {
	resource(s, "mysql", map[string]any{"host": host, "port": port, "tlsMode": "disable", "username": "app"})
}

func mysqlLogin(t *testing.T, f *front) {
	t.Helper()
	_, err := client.ConnectWithDialer(t.Context(), "tcp", "gateway", "anyone", "", "",
		func(context.Context, string, string) (net.Conn, error) { return f.user, nil })
	require.NoError(t, err)
}

// A command has a line in the query log only while its session lasts.
func TestMySQLLogsNoCommandAfterTheEnd(t *testing.T) {
	target, commands := grantMySQL(t)
	host, port := splitAddr(t, target.addr)
	g := gateway.NewEndGateway(t, false, (&net.Dialer{}).DialContext)
	f, rec := newFront(t), &connectortest.MemRecording{}
	done := g.Run(t.Context(), t, realConnectors["mysql"], func(s *gateway.Session) {
		f.as(s, gateway.KindStream)
		target.session(s, host, port)
		s.Recording = rec
	})
	target.greet(t, f)
	go func() { _, _ = io.Copy(io.Discard, f.user) }()
	send(t, f, target.request)
	require.Eventually(t, func() bool { return len(rec.Entries()) == 1 }, 5*time.Second, time.Millisecond)
	require.Equal(t, "allow", rec.Entries()[0].Decision, "positive control")

	f.stick() // the stream of the session stays open for input
	g.Terminate()
	send(t, f, target.request)
	f.release()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not end")
	}
	require.Len(t, rec.Entries(), 1)
	require.Equal(t, 1, commands())
}

func mongoTarget(t *testing.T) endTarget {
	db := mongotest.Start(t, mongotest.Options{Users: map[string]string{"app": endPassword}})
	var find bytes.Buffer
	require.NoError(t, mongotest.Send(&find, 2, 0, bson.D{{Key: "find", Value: "c"}, {Key: "$db", Value: "main"}}))
	return endTarget{addr: db.Addr, request: find.Bytes(),
		session: func(s *gateway.Session, host string, port uint32) {
			resource(s, "mongodb", map[string]any{"host": host, "port": port, "tlsMode": "disable", "username": "app"})
		},
		greet: func(t *testing.T, f *front) {
			_, err := mongotest.Command(f.user, 1, bson.D{{Key: "hello", Value: 1}, {Key: "$db", Value: "admin"}})
			require.NoError(t, err)
		}}
}

func redisTarget(t *testing.T) endTarget {
	return endTarget{request: []byte(redisGet), addr: serveRedis(t), session: redisSession}
}

// serveRedis answers GET with a megabyte and everything else with OK.
func serveRedis(t *testing.T) (addr string) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := redcon.NewServer("", func(c redcon.Conn, cmd redcon.Command) {
		if strings.EqualFold(string(cmd.Args[0]), "GET") {
			c.WriteBulk(make([]byte, 1<<20))
			return
		}
		c.WriteString("OK")
	}, func(redcon.Conn) bool { return true }, nil)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().String()
}

func elasticTarget(t *testing.T) endTarget {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"x":"` + strings.Repeat("x", 1<<20) + `"}`))
	}))
	t.Cleanup(srv.Close)
	return endTarget{addr: strings.TrimPrefix(srv.URL, "http://"), request: []byte("GET /i/_search HTTP/1.1\r\nHost: localhost\r\n\r\n"),
		session: func(s *gateway.Session, host string, port uint32) {
			resource(s, "elasticsearch", map[string]any{"url": "http://" + net.JoinHostPort(host, strconv.Itoa(int(port))), "username": "app"})
		}}
}

func mcpTarget(t *testing.T) endTarget {
	up := mcptest.NewUpstream(t, mcptest.Options{JSONResponse: true})
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
	return endTarget{addr: strings.TrimSuffix(strings.TrimPrefix(up.URL, "https://"), "/mcp"),
		request: []byte("POST /mcp HTTP/1.1\r\nHost: 127.0.0.1:10443\r\nContent-Type: application/json\r\n" +
			"Accept: application/json, text/event-stream\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n" + body),
		session: func(s *gateway.Session, host string, port uint32) {
			resource(s, "mcp", map[string]any{"url": "https://" + net.JoinHostPort(host, strconv.Itoa(int(port))) + "/mcp", "caPem": up.CAPEM})
			s.Secret, s.Target = gateway.Secret{}, "127.0.0.1:10443"
		}}
}
