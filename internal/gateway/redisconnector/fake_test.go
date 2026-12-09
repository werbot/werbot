package redisconnector

import (
	"bytes"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/tidwall/redcon"
)

// The fake's accounts: app may do anything, agent is read-only (its writes
// get NOPERM, as the stand's agent user does).
const (
	appPass   = "s3cret-app-6f1e"   //nolint:gosec // a test password; it must not leak
	agentPass = "s3cret-agent-91c2" //nolint:gosec // a test password; it must not leak
)

var fakeUsers = map[string]string{"app": appPass, "agent": agentPass}

// fakeWrites are the commands the fake refuses to agent.
var fakeWrites = map[string]bool{"SET": true, "DEL": true, "FLUSHALL": true}

// fakeDB is a Redis fake on loopback (redcon.NewServer, Ruling tests). It
// knows AUTH, HELLO 2/3, SELECT, PING, GET, SET, DEL, FLUSHALL, MULTI,
// EXEC, DISCARD, SUBSCRIBE, CLIENT INFO, QUIT and three test commands:
// PUSHPING (a RESP3 push frame, then +PONG), BIG n (a bulk of n bytes) and
// BLOCK (no reply).
type fakeDB struct {
	addr    string
	mu      sync.Mutex
	cmds    []fakeCmd
	data    map[string][]byte // "<db>/<key>"
	conns   int
	authErr string // when set, every AUTH gets this error (under mu)
}

// fakeCmd is a command the fake got: its connection, the user logged in
// then, its exact bytes and args.
type fakeCmd struct {
	conn int
	user string
	raw  string
	args []string
}

type fakeConn struct {
	id     int
	user   string
	db     string
	resp3  bool
	multi  bool
	queued [][]string
}

func startFake(t testing.TB) *fakeDB {
	t.Helper()
	f := &fakeDB{data: map[string][]byte{}}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.addr = ln.Addr().String()
	srv := redcon.NewServer("", f.handle, func(conn redcon.Conn) bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.conns++
		conn.SetContext(&fakeConn{id: f.conns, db: "0"})
		return true
	}, nil)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return f
}

func (f *fakeDB) handle(conn redcon.Conn, cmd redcon.Command) {
	c := conn.Context().(*fakeConn)
	args := make([]string, len(cmd.Args))
	for i, a := range cmd.Args {
		args[i] = string(a)
	}
	f.mu.Lock()
	f.cmds = append(f.cmds, fakeCmd{conn: c.id, user: c.user, raw: string(cmd.Raw), args: args})
	f.mu.Unlock()
	name := strings.ToUpper(args[0])
	if c.multi && name != "EXEC" && name != "DISCARD" {
		c.queued = append(c.queued, args)
		conn.WriteString("QUEUED")
		return
	}
	f.run(conn, c, name, args)
}

func (f *fakeDB) run(conn redcon.Conn, c *fakeConn, name string, args []string) {
	switch {
	case name == "AUTH":
		f.auth(conn, c, args)
	case c.user == "":
		conn.WriteError("NOAUTH Authentication required.")
	case c.user == "agent" && fakeWrites[name]:
		conn.WriteError("NOPERM User agent has no permissions to run the '" + strings.ToLower(name) + "' command")
	case name == "MULTI" || name == "EXEC" || name == "DISCARD":
		f.transaction(conn, c, name)
	default:
		f.data1(conn, c, name, args)
	}
}

func (f *fakeDB) auth(conn redcon.Conn, c *fakeConn, args []string) {
	user, pass := "default", args[len(args)-1]
	if len(args) == 3 {
		user = args[1]
	}
	f.mu.Lock()
	authErr := f.authErr
	f.mu.Unlock()
	switch p, ok := fakeUsers[user]; {
	case authErr != "":
		conn.WriteError(authErr)
	case ok && p == pass:
		c.user = user
		conn.WriteString("OK")
	default:
		conn.WriteError("WRONGPASS invalid username-password pair or user is disabled.")
	}
}

func (f *fakeDB) transaction(conn redcon.Conn, c *fakeConn, name string) {
	switch {
	case name == "MULTI":
		c.multi = true
		conn.WriteString("OK")
	case !c.multi:
		conn.WriteError("ERR " + name + " without MULTI")
	case name == "DISCARD":
		c.multi, c.queued = false, nil
		conn.WriteString("OK")
	default:
		q := c.queued
		c.multi, c.queued = false, nil
		conn.WriteArray(len(q))
		for _, args := range q {
			f.run(conn, c, strings.ToUpper(args[0]), args)
		}
	}
}

func (f *fakeDB) data1(conn redcon.Conn, c *fakeConn, name string, args []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch name {
	case "PING":
		conn.WriteString("PONG")
	case "SELECT":
		n, err := strconv.Atoi(args[1])
		if err != nil || n < 0 || n > 15 {
			conn.WriteError("ERR DB index is out of range")
			return
		}
		c.db = args[1]
		conn.WriteString("OK")
	case "HELLO":
		hello(conn, c, args)
	case "GET":
		if v, ok := f.data[c.db+"/"+args[1]]; ok {
			conn.WriteBulk(v)
		} else {
			conn.WriteNull()
		}
	case "SET":
		f.data[c.db+"/"+args[1]] = []byte(args[2])
		conn.WriteString("OK")
	default:
		f.more(conn, c, name, args)
	}
}

func (f *fakeDB) more(conn redcon.Conn, c *fakeConn, name string, args []string) {
	switch name {
	case "FLUSHALL":
		clear(f.data)
		conn.WriteString("OK")
	case "SUBSCRIBE":
		for i, ch := range args[1:] {
			if c.resp3 {
				conn.WriteRaw([]byte(">3\r\n"))
			} else {
				conn.WriteArray(3)
			}
			conn.WriteBulkString("subscribe")
			conn.WriteBulkString(ch)
			conn.WriteInt(i + 1)
		}
	case "PUSHPING":
		conn.WriteRaw([]byte(">2\r\n$4\r\npush\r\n$1\r\nx\r\n"))
		conn.WriteString("PONG")
	case "BIG":
		n, _ := strconv.Atoi(args[1])
		conn.WriteBulk(bytes.Repeat([]byte("b"), n))
	case "CLIENT":
		conn.WriteBulkString("id=" + strconv.Itoa(c.id) + " user=" + c.user + " db=" + c.db)
	case "QUIT":
		conn.WriteString("OK")
		_ = conn.Close()
	case "BLOCK": // never answers, like BLPOP on an empty list

	default:
		conn.WriteError("ERR unknown command '" + args[0] + "'")
	}
}

// hello answers HELLO [2|3 [AUTH u p] [SETNAME n]].
func hello(conn redcon.Conn, c *fakeConn, args []string) {
	switch {
	case len(args) > 1 && args[1] == "3":
		c.resp3 = true
		conn.WriteRaw([]byte("%1\r\n$5\r\nproto\r\n:3\r\n"))
	case len(args) == 1 || args[1] == "2":
		c.resp3 = false
		conn.WriteRaw([]byte("*2\r\n$5\r\nproto\r\n:2\r\n"))
	default:
		conn.WriteError("NOPROTO unsupported protocol version")
	}
}

// commands are what the fake got, in order.
func (f *fakeDB) commands() []fakeCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.cmds)
}

// texts are the commands the fake got as space-joined args.
func (f *fakeDB) texts() []string {
	var out []string
	for _, c := range f.commands() {
		out = append(out, strings.Join(c.args, " "))
	}
	return out
}

// saw reports whether any command the fake got holds s in its bytes.
func (f *fakeDB) saw(s string) bool {
	return slices.ContainsFunc(f.commands(), func(c fakeCmd) bool { return strings.Contains(c.raw, s) })
}

// set stores v under key in database 0.
func (f *fakeDB) set(key string, v []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.data["0/"+key] = v
}
