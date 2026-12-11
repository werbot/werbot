package werbottest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	postgresv1 "github.com/werbot/werbot/gen/werbot/connector/postgres/v1"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// testPG is a postgres resource on a fresh werbot-testdb database, its
// password and the database name.
func testPG(t *testing.T) (sdkgw.Resource, sdkgw.Secret, string) {
	t.Helper()
	_, url := dbtest.New(t)
	pc, err := pgconn.ParseConfig(url)
	require.NoError(t, err)
	raw, err := protojson.Marshal(&postgresv1.Config{Host: pc.Host, Port: uint32(pc.Port), Database: pc.Database, Username: pc.User, Sslmode: "disable"})
	require.NoError(t, err)
	return sdkgw.Resource{ID: uuid.New(), Name: "pg", Type: "postgres", Config: raw}, sdkgw.Secret{Kind: "password", Value: []byte(pc.Password)}, pc.Database
}

// connectPG logs in to the database db through conn.
func connectPG(t *testing.T, conn net.Conn, db string) *pgconn.PgConn {
	t.Helper()
	cfg, err := pgconn.ParseConfig("postgres://nobody@127.0.0.1/" + db + "?sslmode=disable")
	require.NoError(t, err)
	cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) { return conn, nil }
	pc, err := pgconn.ConnectConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pc.Close(context.Background()) })
	return pc
}

// selectX runs SELECT 'x' on the database db through conn and returns its
// one value.
func selectX(t *testing.T, conn net.Conn, db string) string {
	t.Helper()
	res, err := connectPG(t, conn, db).Exec(t.Context(), "SELECT 'x'").ReadAll()
	require.NoError(t, err)
	require.Len(t, res, 1)
	require.Len(t, res[0].Rows, 1)
	return string(res[0].Rows[0][0])
}

func TestServeConnectorPostgres(t *testing.T) {
	r, sec, db := testPG(t)
	assert.Equal(t, "x", selectX(t, ServeConnector(t, "postgres", r, sec, nil), db))
}

// cellFilter is a SessionFilter whose Cell is cell; JSON and streams pass.
type cellFilter func([]byte) []byte

func (f cellFilter) Cell(_ string, v []byte) []byte    { return f(v) }
func (cellFilter) JSON(v []byte) ([]byte, error)       { return v, nil }
func (cellFilter) Stream(dst io.Writer) io.WriteCloser { return nopCloser{dst} }

type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }

func TestServeConnectorFilter(t *testing.T) {
	r, sec, db := testPG(t)
	for name, tc := range map[string]struct {
		f    sdk.SessionFilter
		want string
	}{
		"identity": {cellFilter(func(v []byte) []byte { return v }), "x"}, // positive control
		"star":     {cellFilter(func(v []byte) []byte { return bytes.Repeat([]byte("*"), len(v)) }), "*"},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, selectX(t, ServeConnector(t, "postgres", r, sec, tc.f), db))
		})
	}
	copyOut := func(f sdk.SessionFilter) error {
		_, err := connectPG(t, ServeConnector(t, "postgres", r, sec, f), db).Exec(t.Context(), "COPY (SELECT 1) TO STDOUT").ReadAll()
		return err
	}
	require.NoError(t, copyOut(nil), "positive control: COPY without a filter")
	assert.ErrorContains(t, copyOut(cellFilter(func(v []byte) []byte { return v })), "COPY is not allowed in this session", "a filtered session is restricted")
}

// fatalTB records the message of Fatalf and ends the goroutine, as
// testing.T does.
type fatalTB struct {
	testing.TB
	msg string
}

func (*fatalTB) Helper() {}
func (f *fatalTB) Fatalf(format string, args ...any) {
	f.msg = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

// fatalOf is the Fatalf message of serve run with a fatalTB; "" when it
// did not fail.
func fatalOf(t *testing.T, serve func(testing.TB)) string {
	tb := &fatalTB{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		serve(tb)
	}()
	<-done
	return tb.msg
}

func TestServeConnectorUnknownType(t *testing.T) {
	assert.Equal(t, `werbottest: no connector of type "nosuchtype" is registered`, fatalOf(t, func(tb testing.TB) {
		ServeConnector(tb, "nosuchtype", sdkgw.Resource{Type: "nosuchtype"}, sdkgw.Secret{}, nil)
	}))
}

func TestServeConnectorUnfilterable(t *testing.T) {
	identity := cellFilter(func(v []byte) []byte { return v })
	assert.Empty(t, fatalOf(t, func(tb testing.TB) {
		ServeConnector(tb, "redis", sdkgw.Resource{Type: "redis"}, sdkgw.Secret{}, nil)
	}), "positive control: no filter")
	assert.Equal(t, `werbottest: connector of type "redis" cannot filter its output`, fatalOf(t, func(tb testing.TB) {
		ServeConnector(tb, "redis", sdkgw.Resource{Type: "redis"}, sdkgw.Secret{}, identity)
	}))
}

// TestServeConnectorPreSession: PreSession answers an SSLRequest with 'N'
// before Serve runs.
func TestServeConnectorPreSession(t *testing.T) {
	r, sec, _ := testPG(t)
	conn := ServeConnector(t, "postgres", r, sec, nil)
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	_, err := conn.Write([]byte{0, 0, 0, 8, 0x04, 0xd2, 0x16, 0x2f}) // SSLRequest
	require.NoError(t, err)
	b := make([]byte, 1)
	_, err = io.ReadFull(conn, b)
	require.NoError(t, err)
	assert.Equal(t, "N", string(b))
}
