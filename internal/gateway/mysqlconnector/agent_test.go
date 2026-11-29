package mysqlconnector

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/require"

	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

// writeCreds releases the password pw (marker when empty) for an approved
// write, or err, and records what it was asked.
type writeCreds struct {
	mu    sync.Mutex
	pw    string
	err   error
	asked []string // "<approval id> <hex op sha>"
}

func (w *writeCreds) credential(_ context.Context, id string, sha [32]byte) (gateway.Secret, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.asked = append(w.asked, id+" "+string(sha[:]))
	return gateway.Secret{Kind: string(connector.CredentialPassword), Value: []byte(cmp.Or(w.pw, marker))}, w.err
}

func (w *writeCreds) calls() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.asked...)
}

// agentOpts is an agent session (agent_username "app", the fake's account)
// that asks for approvals of writes, approved at once; edit changes it.
type agentOpts struct {
	db     mysqltest.Options
	limits gateway.AgentLimits
	cfg    func(*mysqlv1.Config)
	mask   func([]byte) []byte
	rule   func(gateway.AccessRequest) gateway.Decision
	status string // of the approvals; "" approved
	dial   func(ctx context.Context, network, addr string) (net.Conn, error)
}

func agentGW(t *testing.T, o agentOpts) (*gw, *approver, *writeCreds) {
	t.Helper()
	lim := gateway.AgentLimits{MaxRows: 1000, MaxResultBytes: 1 << 20, StatementTimeout: 30 * time.Second, MaxQueries: 1000}
	if o.limits != (gateway.AgentLimits{}) {
		lim = o.limits
	}
	a, w := &approver{status: cmp.Or(o.status, "approved")}, &writeCreds{}
	if o.rule == nil {
		o.rule = askWrites
	}
	g := serveGW(t, gwOpts{db: o.db, dial: o.dial, cfg: func(c *mysqlv1.Config) {
		c.AgentUsername = "app"
		if o.cfg != nil {
			o.cfg(c)
		}
	}, hooks: gateway.SessionHooks{PDP: &connectortest.PDP{Rule: o.rule, TextDependent: true}, Approver: a,
		WriteCredential: w.credential, Limits: &lim, Mask: o.mask}})
	return g, a, w
}

// opSHA is the write credential's key of text in database db.
func opSHA(db, text string) string {
	sum := sha256.Sum256([]byte(dbproxy.ApprovalText(dbproxy.Op{Text: text, DB: db})))
	return "a1 " + string(sum[:])
}

const sideSetup = "SET SESSION max_execution_time = 30000, autocommit = 1"

func TestAgentApprovedWriteSideConnection(t *testing.T) {
	const text = "UPDATE t SET a = 1 WHERE id = 1"
	g, a, w := agentGW(t, agentOpts{})
	_, err := g.cli.Execute(text)
	require.NoError(t, err, "the client reads the side connection's OK")
	require.Equal(t, []string{"-- database: app\n" + text}, a.commands())
	require.Equal(t, []string{opSHA("app", text)}, w.calls(), "the credential is released for sha256(ApprovalText)")
	logins := g.db.Logins()
	require.Len(t, logins, 2)
	require.Equal(t, "app", logins[1].User)
	require.Equal(t, "app", logins[1].DB)
	require.True(t, logins[1].OK)
	require.Zero(t, logins[1].Caps&mysql.CLIENT_MULTI_STATEMENTS, "one statement only")
	q := g.db.Queries()
	i := slices.Index(q, sideSetup)
	require.NotEqual(t, -1, i, "the side connection gets the agent's timeout and autocommit, not READ ONLY")
	require.Equal(t, text, q[i+1])
	require.Equal(t, 1, count(g.db, text), "the agent's own session never gets the write")
	require.Equal(t, "allow", entryOf(t, g.entries(t), "query", text).Decision)

	// the side connection logs in as the resource's username
	g, _, _ = agentGW(t, agentOpts{cfg: func(c *mysqlv1.Config) { c.Username = "writer" }})
	_, err = g.cli.Execute(text)
	me := unwrapMy(t, err)
	require.Equal(t, uint16(mysql.ER_ACCESS_DENIED_ERROR), me.Code)
	require.True(t, strings.HasPrefix(me.Message, "werbot: connection to mysql-test failed: "), me.Message)
	require.Equal(t, "writer", g.db.Logins()[1].User)
	_, err = g.cli.Execute("SELECT 1")
	require.NoError(t, err, "the session goes on")
}

func TestAgentWriteCredentialRefused(t *testing.T) {
	g, _, w := agentGW(t, agentOpts{})
	w.err = errors.New("no")
	_, err := g.cli.Execute("DELETE FROM t")
	require.Equal(t, deniedErr("werbot: query denied: write not approved"), unwrapMy(t, err))
	require.Len(t, g.db.Logins(), 1, "no side connection")
	require.False(t, sent(g.db, "DELETE FROM t"))
}

func TestAgentApprovedWriteInTransaction(t *testing.T) {
	g, a, w := agentGW(t, agentOpts{db: mysqltest.Options{Results: map[string]*mysql.Result{
		"BEGIN": {Status: mysql.SERVER_STATUS_IN_TRANS}}}})
	_, err := g.cli.Execute("BEGIN")
	require.NoError(t, err)
	_, err = g.cli.Execute("DELETE FROM t")
	require.Equal(t, deniedErr("werbot: query denied: approved writes run outside a transaction"), unwrapMy(t, err))
	require.Empty(t, a.commands())
	require.Empty(t, w.calls())
	require.False(t, sent(g.db, "DELETE FROM t"))
}

func TestAgentApprovedPreparedRejected(t *testing.T) {
	g, a, w := agentGW(t, agentOpts{})
	st, err := g.cli.Prepare(update)
	require.NoError(t, err)
	_, err = st.Execute("x", 5)
	require.Equal(t, deniedErr("werbot: query denied: approved writes require a text query"), unwrapMy(t, err))
	require.Empty(t, a.commands())
	require.Empty(t, w.calls())
	require.False(t, executed(g.db))
}

func TestAgentApprovedFieldListRejected(t *testing.T) {
	g, a, w := agentGW(t, agentOpts{rule: func(r gateway.AccessRequest) gateway.Decision {
		if strings.HasPrefix(r.Command, "SHOW COLUMNS") && !r.ApprovalGranted {
			return gateway.Decision{Obligations: []string{gateway.ObligationApproval}}
		}
		return gateway.Decision{Allow: true}
	}})
	require.Equal(t, deniedErr("werbot: query denied: approved writes require a text query"),
		errOf(t, g.cmd(t, append([]byte{mysql.COM_FIELD_LIST}, 't', 0)...)))
	require.Empty(t, a.commands(), "no ticket for an op that can never run as an approved write")
	require.Empty(t, w.calls())
}

func TestAgentResetConnectionDenied(t *testing.T) {
	g, _, _ := agentGW(t, agentOpts{})
	require.Equal(t, deniedErr("werbot: command COM_RESET_CONNECTION is not allowed"), errOf(t, g.cmd(t, mysql.COM_RESET_CONNECTION)))
	require.Empty(t, commandsSent(g))
	require.Equal(t, 1, count(g.db, "SET SESSION TRANSACTION READ ONLY"), "the read-only session stays")
}

func TestAgentHintTimeoutDenied(t *testing.T) {
	pdp := &connectortest.PDP{Rule: noWrites}
	g := serveGW(t, gwOpts{cfg: func(c *mysqlv1.Config) { c.AgentUsername = "app" }, hooks: gateway.SessionHooks{PDP: pdp,
		Limits: &gateway.AgentLimits{MaxRows: 10, MaxResultBytes: 1 << 20, MaxQueries: 10, StatementTimeout: time.Second}}})
	const text = "SELECT /*+ MAX_EXECUTION_TIME(0) */ 1"
	_, err := g.cli.Execute(text)
	require.Equal(t, deniedErr("werbot: query denied: no writes"), unwrapMy(t, err))
	require.Contains(t, pdp.Last(t).Classes, "privilege", "a hint that lifts the timeout is privilege")
	require.False(t, sent(g.db, text))
}

// threadOf is the id of the database thread of login i.
func threadOf(t *testing.T, db *mysqltest.DB, i int) string {
	t.Helper()
	l := db.Logins()
	require.Greater(t, len(l), i)
	return strconv.FormatUint(uint64(l[i].ID), 10)
}

func TestAgentRowLimit(t *testing.T) {
	g, _, _ := agentGW(t, agentOpts{db: mysqltest.Options{Rows: 5, RowWidth: 3},
		limits: gateway.AgentLimits{MaxRows: 2, MaxResultBytes: 1 << 20, StatementTimeout: 30 * time.Second, MaxQueries: 100}})
	_, err := g.cli.Execute("SELECT c FROM t")
	require.Equal(t, &mysql.MyError{Code: 1317, State: "70100", Message: "werbot: result truncated at 2 rows"}, unwrapMy(t, err))
	_, err = g.cli.Execute("DO 1")
	require.NoError(t, err, "the session goes on")
	kill := "KILL QUERY " + threadOf(t, g.db, 0)
	require.True(t, sent(g.db, kill), "the cut query is killed on a second connection")
	require.Equal(t, "app", g.db.Logins()[1].User)
	require.Equal(t, int64(2), entryOf(t, g.entries(t), "query", "SELECT c FROM t").Rows)
}

func TestAgentByteLimit(t *testing.T) {
	g, _, _ := agentGW(t, agentOpts{db: mysqltest.Options{Rows: 5, RowWidth: 60},
		limits: gateway.AgentLimits{MaxRows: 1000, MaxResultBytes: 100, StatementTimeout: 30 * time.Second, MaxQueries: 100}})
	_, err := g.cli.Execute("SELECT c FROM t")
	require.Equal(t, &mysql.MyError{Code: 1317, State: "70100", Message: "werbot: result truncated at 100 bytes"}, unwrapMy(t, err))
	require.Equal(t, int64(1), entryOf(t, g.entries(t), "query", "SELECT c FROM t").Rows)
}

// maskX masks the fake database's row values.
func maskX(b []byte) []byte { return bytes.ReplaceAll(b, []byte("xxx"), []byte("[masked]")) }

func TestAgentMasking(t *testing.T) {
	g, _, _ := agentGW(t, agentOpts{db: mysqltest.Options{Rows: 1, RowWidth: 3}, mask: maskX})
	r, err := g.cli.Execute("SELECT c FROM t")
	require.NoError(t, err)
	v, err := r.GetString(0, 0)
	require.NoError(t, err)
	require.Equal(t, "[masked]", v)
	st, err := g.cli.Prepare("SELECT c FROM t WHERE id = ?")
	require.NoError(t, err)
	r, err = st.Execute(1)
	require.NoError(t, err)
	v, err = r.GetString(0, 0)
	require.NoError(t, err)
	require.Equal(t, "[masked]", v, "binary rows are masked too")
	require.Equal(t, int64(len("[masked]")+1), entryOf(t, g.entries(t), "query", "SELECT c FROM t").Bytes,
		"the bytes the client got")
}

func TestAgentErrorMessageMasked(t *testing.T) {
	g, _, _ := agentGW(t, agentOpts{mask: maskX, db: mysqltest.Options{Errors: map[string]*mysql.MyError{
		"SELECT boom": {Code: 1054, State: "42S22", Message: "Unknown column 'xxx'"}}}})
	_, err := g.cli.Execute("SELECT boom")
	require.Equal(t, &mysql.MyError{Code: 1054, State: "42S22", Message: "Unknown column '[masked]'"}, unwrapMy(t, err))
	require.Equal(t, "1054 (42S22): Unknown column 'xxx'", entryOf(t, g.entries(t), "query", "SELECT boom").Error,
		"the querylog keeps the original")
}

func TestPersonOutputMasked(t *testing.T) {
	g := serveGW(t, gwOpts{db: mysqltest.Options{Rows: 3, RowWidth: 3, Errors: map[string]*mysql.MyError{
		"SELECT boom": {Code: 1054, State: "42S22", Message: "Unknown column 'xxx'"}}}, hooks: gateway.SessionHooks{Mask: maskX}})
	r, err := g.cli.Execute("SELECT c FROM t")
	require.NoError(t, err)
	require.Equal(t, 3, r.RowNumber(), "a person's rows are not limited")
	v, err := r.GetString(2, 0)
	require.NoError(t, err)
	require.Equal(t, "[masked]", v)
	_, err = g.cli.Execute("SELECT boom")
	require.Equal(t, "Unknown column '[masked]'", unwrapMy(t, err).Message)
}

func TestApprovedWriteUsesSessionDatabaseAndLimits(t *testing.T) {
	const text = "SELECT c FROM t FOR UPDATE"
	g, _, w := agentGW(t, agentOpts{db: mysqltest.Options{Rows: 5, RowWidth: 3}, mask: maskX,
		limits: gateway.AgentLimits{MaxRows: 2, MaxResultBytes: 1 << 20, StatementTimeout: 30 * time.Second, MaxQueries: 100}})
	require.NoError(t, g.cli.UseDB("app2"))
	_, err := g.cli.Execute(text)
	require.Equal(t, &mysql.MyError{Code: 1317, State: "70100", Message: "werbot: result truncated at 2 rows"}, unwrapMy(t, err))
	require.Equal(t, []string{opSHA("app2", text)}, w.calls())
	logins := g.db.Logins()
	require.Equal(t, "app2", logins[1].DB, "the write runs in the session's database")
	_, err = g.cli.Execute("DO 1")
	require.NoError(t, err)
	require.True(t, sent(g.db, "KILL QUERY "+threadOf(t, g.db, 1)), "the cut write is killed")
	require.Equal(t, int64(2), entryOf(t, g.entries(t), "query", text).Rows)
}

func TestSideLoginPanicRecovered(t *testing.T) {
	c := &session{s: testSession(), cfg: &mysqlv1.Config{Host: "db", TlsMode: "disable"},
		h: gateway.SessionHooks{Limits: &gateway.AgentLimits{}}}
	c.s.Dial = func(context.Context, string, string) (net.Conn, error) { panic("malformed") }
	_, err := c.writeSide(t.Context(), dbLogin{User: "app"})
	require.ErrorIs(t, err, errLoginPanic)
	require.ErrorIs(t, killQuery(t.Context(), c.s.Dial, c.cfg, dbLogin{User: "app"}, 1), errLoginPanic)
}
