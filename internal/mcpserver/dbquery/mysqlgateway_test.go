package dbquery

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"net"
	"sync"
	"testing"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/server"
)

// gatewayServer is the server side of the fake gateway, as the real one:
// caching_sha2_password with an RSA key, no TLS.
var gatewayServer = sync.OnceValue(func() *server.Server {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return server.NewServerWithAuth("8.4.0", mysql.DEFAULT_COLLATION_ID, mysql.AUTH_CACHING_SHA2_PASSWORD, key, nil, &server.DefaultAuthenticationProvider{})
})

// fakeGateway is a Dialer whose every stream is a fake MySQL gateway: user
// werbot logs in without a password and answer gets the n-th COM_QUERY of
// all streams. It records the dials, the queries and the client's handshake.
type fakeGateway struct {
	answer func(n int, query string) (*mysql.Result, error)

	mu      sync.Mutex
	queries []string
	user    string
	caps    uint32
	ends    []net.Conn
	closed  chan struct{} // one value per served stream that ended
}

func newFakeGateway(answer func(n int, query string) (*mysql.Result, error)) *fakeGateway {
	return &fakeGateway{answer: answer, closed: make(chan struct{}, 16)}
}

func (g *fakeGateway) dial(context.Context, string) (net.Conn, error) {
	client, end := net.Pipe()
	g.mu.Lock()
	g.ends = append(g.ends, end)
	g.mu.Unlock()
	go func() {
		g.serve(end)
		_ = end.Close()
		g.closed <- struct{}{}
	}()
	return client, nil
}

func (g *fakeGateway) serve(end net.Conn) {
	auth := server.NewInMemoryAuthenticationHandler(mysql.AUTH_CACHING_SHA2_PASSWORD)
	if err := auth.AddUser("werbot", ""); err != nil {
		return
	}
	c, err := gatewayServer().NewCustomizedConn(end, auth, gatewayHandler{g: g})
	if err != nil {
		return
	}
	g.mu.Lock()
	g.user, g.caps = c.GetUser(), c.Capability()
	g.mu.Unlock()
	for err == nil {
		err = c.HandleCommand()
	}
}

func (g *fakeGateway) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.ends)
}

func (g *fakeGateway) sent() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.queries...)
}

// gatewayHandler answers each COM_QUERY with the gateway's answer.
type gatewayHandler struct {
	server.EmptyHandler
	g *fakeGateway
}

func (h gatewayHandler) HandleQuery(query string) (*mysql.Result, error) {
	h.g.mu.Lock()
	n := len(h.g.queries)
	h.g.queries = append(h.g.queries, query)
	h.g.mu.Unlock()
	return h.g.answer(n, query)
}

// rows is a text result set.
func rows(names []string, values ...[]any) *mysql.Result {
	rs, err := mysql.BuildSimpleTextResultset(names, values)
	if err != nil {
		panic(err)
	}
	return &mysql.Result{Resultset: rs}
}

// cut is a result set whose rows end with the ERR e, as the gateway cuts a
// reply.
func cut(e error, names []string, values ...[]any) *mysql.Result {
	sr := mysql.NewStreamResult(rows(names, values...).Fields, len(values), false)
	for _, v := range values {
		sr.WriteRow(context.Background(), v)
	}
	sr.SetError(e)
	sr.Close()
	return sr.AsResult()
}

func myErr(code uint16, state, msg string) error {
	return &mysql.MyError{Code: code, State: state, Message: msg}
}

func one(int, string) (*mysql.Result, error) { return rows([]string{"a"}, []any{int64(1)}), nil }

// mysqlPool is a pool over g, closed when the test ends.
func mysqlPool(t *testing.T, g *fakeGateway) *Pool {
	t.Helper()
	p := NewPool(g.dial)
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func myQuery(t *testing.T, p *Pool, text string, maxRows int) (Result, error) {
	t.Helper()
	return p.Query(t.Context(), "mysql", Query{Resource: "db", Text: text, MaxRows: maxRows})
}
