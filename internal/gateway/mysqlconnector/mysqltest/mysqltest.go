// Package mysqltest is an in-process fake MySQL database on loopback for the
// tests and benchmarks of mysqlconnector, built on go-mysql's server. It is
// imported only by _test.go files.
package mysqltest

import (
	"cmp"
	"crypto/rand"
	"crypto/tls"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/server"
)

// Options configure a fake database.
type Options struct {
	User, Password string // the one account; any other login fails with 1045
	Version        string // server version; "" is 8.4.11
	// A SELECT (text or prepared) answers Rows rows of one column "c" of
	// RowWidth bytes.
	Rows, RowWidth int
	// SQLMode and Charset answer the gateway's lexing read ("" is
	// STRICT_TRANS_TABLES and utf8mb4); SET sql_mode = '<mode>' changes
	// the mode of its connection.
	SQLMode, Charset string
	// Caps are server capabilities added to go-mysql's own
	// (server.SetCapability: CLIENT_LOCAL_FILES and the result flags).
	Caps uint32
	// TLS, when set, offers CLIENT_SSL with this server configuration.
	TLS *tls.Config
	// LoginError, when set, ends every login after authentication with it.
	LoginError *mysql.MyError
	// Results and Errors answer an exact COM_QUERY text (SHOW GRANTS, …);
	// they win over every built-in answer.
	Results map[string]*mysql.Result
	Errors  map[string]*mysql.MyError
}

// Login is one handshake the database saw, failed ones included.
type Login struct {
	ID        uint32 // the connection (thread) id
	User, DB  string
	Caps      uint32 // the raw capability flags of the handshake response
	Collation uint8
	EmptyAuth bool // the client sent no auth data
	OK        bool
}

// DB is a running fake database.
type DB struct {
	Addr  string // 127.0.0.1:<port>
	o     Options
	srv   *server.Server
	conns atomic.Int64
	wg    sync.WaitGroup

	empty sync.Map // *server.Conn → the client sent no auth data

	mu      sync.Mutex
	logins  []Login
	queries []string
	open    map[net.Conn]struct{}
}

// Start runs a fake database until the test ends.
func Start(t testing.TB, o Options) *DB {
	t.Helper()
	o.Version = cmp.Or(o.Version, "8.4.11")
	d := &DB{o: o, open: map[net.Conn]struct{}{}}
	d.srv = server.NewServerWithAuth(o.Version, mysql.DEFAULT_COLLATION_ID, mysql.AUTH_NATIVE_PASSWORD, nil, o.TLS, &provider{d: d})
	if o.Caps != 0 {
		if err := d.srv.SetCapability(o.Caps); err != nil {
			t.Fatal(err)
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	d.Addr = ln.Addr().String()
	d.wg.Go(func() { d.accept(ln) })
	t.Cleanup(func() {
		_ = ln.Close()
		d.CloseConns(nil)
		d.wg.Wait()
	})
	return d
}

// CloseConns closes the open connections, as a server that shuts down does or
// one whose wait_timeout is over; goodbye, when not nil, goes out before.
func (d *DB) CloseConns(goodbye []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for c := range d.open {
		if goodbye != nil {
			_, _ = c.Write(goodbye)
		}
		_ = c.Close()
	}
}

// WriteOnly writes b to the open connections and leaves them open.
func (d *DB) WriteOnly(b []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for c := range d.open {
		_, _ = c.Write(b)
	}
}

// Conns is the number of connections the database accepted.
func (d *DB) Conns() int { return int(d.conns.Load()) }

// Logins are the handshakes the database saw, in order.
func (d *DB) Logins() []Login {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]Login(nil), d.logins...)
}

// Queries is the log of commands in order: a COM_QUERY as its text,
// COM_STMT_PREPARE and COM_STMT_EXECUTE as "PREPARE <text>" and
// "EXECUTE <text>", COM_INIT_DB as "INIT_DB <name>", any other command the
// handler sees as "COMMAND 0x<code>".
func (d *DB) Queries() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.queries...)
}

func (d *DB) log(q string) {
	d.mu.Lock()
	d.queries = append(d.queries, q)
	d.mu.Unlock()
}

func (d *DB) accept(ln net.Listener) {
	for {
		nc, err := ln.Accept()
		if err != nil {
			return
		}
		d.conns.Add(1)
		d.mu.Lock()
		d.open[nc] = struct{}{}
		d.mu.Unlock()
		d.wg.Go(func() { d.serve(nc) })
	}
}

func (d *DB) serve(nc net.Conn) {
	defer func() {
		_ = nc.Close()
		d.mu.Lock()
		delete(d.open, nc)
		d.mu.Unlock()
	}()
	h := &handler{d: d, mode: cmp.Or(d.o.SQLMode, "STRICT_TRANS_TABLES")}
	bc := newBufConn(nc)
	c, err := d.srv.NewCustomizedConn(bc, &auth{d: d, h: h}, h)
	if err != nil {
		_ = bc.flush() // the ERR of a failed login
		return
	}
	h.conn = c
	for !c.Closed() {
		err := c.HandleCommand()
		if bc.flush() != nil || err != nil {
			return
		}
	}
}

// auth knows the one account of Options; other users get a password no
// client knows.
type auth struct {
	d *DB
	h *handler
}

func (a *auth) GetCredential(user string) (server.Credential, bool, error) {
	pw := a.d.o.Password
	if user != a.d.o.User {
		pw = rand.Text()
	}
	return server.Credential{Passwords: []string{pw}, AuthPluginName: mysql.AUTH_NATIVE_PASSWORD}, true, nil
}

func (a *auth) OnAuthSuccess(c *server.Conn) error {
	a.record(c, a.d.o.LoginError == nil)
	if a.d.o.LoginError != nil {
		return a.d.o.LoginError
	}
	return nil
}

func (a *auth) OnAuthFailure(c *server.Conn, _ error) { a.record(c, false) }

func (a *auth) record(c *server.Conn, ok bool) {
	v, _ := a.d.empty.LoadAndDelete(c)
	empty, _ := v.(bool)
	a.d.mu.Lock()
	defer a.d.mu.Unlock()
	a.d.logins = append(a.d.logins, Login{ID: c.ConnectionID(), User: c.GetUser(), DB: a.h.db,
		Caps: c.Capability(), Collation: c.Charset(), EmptyAuth: empty, OK: ok})
}

// provider is go-mysql's default check that remembers an empty scramble.
type provider struct {
	server.DefaultAuthenticationProvider
	d *DB
}

func (p *provider) Authenticate(c *server.Conn, plugin string, data []byte) error {
	p.d.empty.Store(c, len(data) == 0)
	return p.DefaultAuthenticationProvider.Authenticate(c, plugin, data)
}

// handler answers the commands of one connection.
type handler struct {
	d    *DB
	conn *server.Conn
	db   string
	mode string // the sql_mode of the lexing read
}

func (h *handler) UseDB(db string) error {
	if h.conn != nil {
		h.d.log("INIT_DB " + db)
	}
	h.db = db
	return nil
}

func (h *handler) HandleQuery(q string) (*mysql.Result, error) {
	h.d.log(q)
	if e, ok := h.d.o.Errors[q]; ok {
		return nil, e
	}
	if r, ok := h.d.o.Results[q]; ok {
		return r, nil
	}
	upper := strings.ToUpper(strings.TrimSpace(q))
	switch {
	case strings.Contains(upper, "@@SESSION.SQL_MODE"):
		return result([]string{"@@SESSION.sql_mode", "@@SESSION.character_set_client", "DATABASE()"},
			[]any{h.mode, cmp.Or(h.d.o.Charset, "utf8mb4"), h.database()}), nil
	case upper == "SELECT DATABASE()":
		return result([]string{"DATABASE()"}, []any{h.database()}), nil
	case strings.HasPrefix(upper, "SET SQL_MODE"):
		_, v, _ := strings.Cut(q, "'")
		h.mode = strings.TrimSuffix(v, "'")
	case strings.HasPrefix(upper, "USE "):
		h.db = strings.Trim(strings.TrimSpace(q[4:]), "`")
	case strings.HasPrefix(upper, "LOAD DATA"):
		// a LOAD DATA LOCAL request (0xFB) for any LOAD DATA, as a hostile server may send it
		_ = h.conn.WritePacket(append([]byte{0, 0, 0, 0, mysql.LocalInFile_HEADER}, "/etc/passwd"...))
	case strings.HasPrefix(upper, "SELECT"):
		return h.rows(false), nil
	}
	return nil, nil
}

// database is the connection's database, nil (NULL) without one.
func (h *handler) database() any {
	if h.db == "" {
		return nil
	}
	return h.db
}

// rows is the SELECT answer of Options.
func (h *handler) rows(binary bool) *mysql.Result {
	values := make([][]any, h.d.o.Rows)
	for i := range values {
		values[i] = []any{strings.Repeat("x", h.d.o.RowWidth)}
	}
	return build([]string{"c"}, values, binary)
}

func (h *handler) HandleFieldList(string, string) ([]*mysql.Field, error) {
	return []*mysql.Field{{Name: []byte("c"), Type: mysql.MYSQL_TYPE_VAR_STRING, Charset: 33}}, nil
}

func (h *handler) HandleStmtPrepare(q string) (params, columns int, _ any, _ error) {
	h.d.log("PREPARE " + q)
	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(q)), "SELECT") {
		columns = 1
	}
	return strings.Count(q, "?"), columns, nil, nil
}

func (h *handler) HandleStmtExecute(_ any, q string, _ []any) (*mysql.Result, error) {
	h.d.log("EXECUTE " + q)
	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(q)), "SELECT") {
		return h.rows(true), nil
	}
	return nil, nil
}

func (h *handler) HandleStmtClose(any) error { return nil }

func (h *handler) HandleOtherCommand(cmd byte, _ []byte) error {
	h.d.log(fmt.Sprintf("COMMAND 0x%02x", cmd))
	return nil
}

func result(names []string, row []any) *mysql.Result { return build(names, [][]any{row}, false) }
