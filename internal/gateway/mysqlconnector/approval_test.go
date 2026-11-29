package mysqlconnector

import (
	"bufio"
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/require"

	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

const approvalURL = "https://werbot.test/requests?id=a1"

// approver answers every request with a ticket of status and records the
// commands it was asked to approve.
type approver struct {
	mu     sync.Mutex
	status string
	asked  []string
}

func (a *approver) RequestApproval(_ context.Context, command string, _, _ []string) (gateway.ApprovalTicket, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asked = append(a.asked, command)
	return gateway.ApprovalTicket{ID: "a1", URL: approvalURL, Status: a.status}, nil
}

func (a *approver) commands() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.asked...)
}

// askWrites asks for an approval of every text starting with UPDATE, DELETE
// or holding FOR UPDATE, and allows it once approved; it allows the rest.
func askWrites(r gateway.AccessRequest) gateway.Decision {
	write := strings.HasPrefix(r.Command, "UPDATE") || strings.HasPrefix(r.Command, "DELETE") || strings.Contains(r.Command, "FOR UPDATE")
	if write && !r.ApprovalGranted {
		return gateway.Decision{Message: "ask", Obligations: []string{gateway.ObligationApproval}}
	}
	return gateway.Decision{Allow: true}
}

// approvalGW is a person's session that asks for approvals in retry mode.
func approvalGW(t *testing.T, status string, cfg func(*mysqlv1.Config)) (*gw, *approver) {
	t.Helper()
	a := &approver{status: status}
	return serveGW(t, gwOpts{cfg: cfg, hooks: gateway.SessionHooks{PDP: &connectortest.PDP{Rule: askWrites, TextDependent: true}, Approver: a}}), a
}

const pendingText = "werbot: approval required a1: " + approvalURL + "; rerun after approval"

func TestRerunApprovalPending(t *testing.T) {
	g, a := approvalGW(t, "pending", nil)
	_, err := g.cli.Execute("DELETE FROM t")
	require.Equal(t, deniedErr(pendingText), unwrapMy(t, err), "the retry message is sent as is")
	require.False(t, sent(g.db, "DELETE FROM t"), "the database never gets a pending text")
	require.Equal(t, []string{"-- database: app\nDELETE FROM t"}, a.commands())
	e := entryOf(t, g.entries(t), "query", "DELETE FROM t")
	require.Equal(t, "deny", e.Decision)
	require.Equal(t, "1227 (42000): "+pendingText, e.Error)
}

func TestRerunApprovalApproved(t *testing.T) {
	g, _ := approvalGW(t, "approved", nil)
	_, err := g.cli.Execute("DELETE FROM t")
	require.NoError(t, err)
	require.True(t, sent(g.db, "DELETE FROM t"), "a person runs an approved text in the session")
	require.Equal(t, "allow", entryOf(t, g.entries(t), "query", "DELETE FROM t").Decision)
}

func TestRerunApprovalDeniedAgain(t *testing.T) {
	pdp := &connectortest.PDP{Rule: func(r gateway.AccessRequest) gateway.Decision {
		switch {
		case !strings.HasPrefix(r.Command, "DELETE"):
			return gateway.Decision{Allow: true}
		case r.ApprovalGranted:
			return gateway.Decision{Message: "frozen"}
		}
		return gateway.Decision{Obligations: []string{gateway.ObligationApproval}}
	}}
	g := serveGW(t, gwOpts{hooks: gateway.SessionHooks{PDP: pdp, Approver: &approver{status: "approved"}}})
	_, err := g.cli.Execute("DELETE FROM t")
	require.Equal(t, deniedErr("werbot: query denied: frozen"), unwrapMy(t, err), "a rule present at the re-decision denies")
	require.False(t, sent(g.db, "DELETE FROM t"))
}

const update = "UPDATE t SET a = ? WHERE id = ?"

// paramsText is the approval text of update with parameters ps.
func paramsText(ps ...string) string {
	return dbproxy.ApprovalText(dbproxy.Op{Text: update, DB: "app", Params: ps})
}

func TestRerunBindsParams(t *testing.T) {
	for _, record := range []bool{true, false} {
		g, a := approvalGW(t, "pending", func(c *mysqlv1.Config) { c.RecordParams = new(record) })
		st, err := g.cli.Prepare(update)
		require.NoError(t, err)
		_, err = st.Execute("x", 5)
		require.Equal(t, deniedErr(pendingText), unwrapMy(t, err))
		_, err = st.Execute("x", 6)
		require.Equal(t, deniedErr(pendingText), unwrapMy(t, err))
		require.Equal(t, []string{paramsText("'x'", "5"), paramsText("'x'", "6")}, a.commands(),
			"the approval binds the database, the text and every parameter, whatever record_params")
		require.False(t, executed(g.db))
	}
}

func TestRerunPrepareThenExecute(t *testing.T) {
	g, a := approvalGW(t, "approved", nil)
	st, err := g.cli.Prepare(update)
	require.NoError(t, err, "a statement that needs an approval is prepared")
	require.True(t, sent(g.db, "PREPARE "+update))
	require.Empty(t, a.commands(), "the prepare asks nothing")
	_, err = st.Execute("x", 5)
	require.NoError(t, err)
	_, err = st.Execute("x", 5)
	require.NoError(t, err)
	require.Equal(t, []string{paramsText("'x'", "5")}, a.commands(), "the approval covers its parameters")
	require.Equal(t, 2, count(g.db, "EXECUTE "+update))
}

func TestApprovalLongDataRefused(t *testing.T) {
	g, a := approvalGW(t, "approved", nil)
	id := prepareRaw(t, g, update)
	for range 3 { // two parameter definitions and their EOF
		g.reply(t)
	}
	w := bufio.NewWriter(g.raw)
	require.NoError(t, writePacket(w, 0, append(append([]byte{mysql.COM_STMT_SEND_LONG_DATA}, le32(id)...), 0, 0, 'x')))
	require.NoError(t, w.Flush())
	require.Equal(t, deniedErr("werbot: query denied: approval with long data is not supported"),
		errOf(t, g.cmd(t, executeTwo(id)...)))
	require.Empty(t, a.commands())
	require.False(t, executed(g.db))
}

// executeTwo is a COM_STMT_EXECUTE of id binding two strings 'x' and 'y'.
func executeTwo(id uint32) []byte {
	p := append(executeCmd(id), 0, 1, mysql.MYSQL_TYPE_VAR_STRING, 0, mysql.MYSQL_TYPE_VAR_STRING, 0)
	return append(p, 1, 'x', 1, 'y')
}

func TestDatabaseErrorWithGatewayPrefixRewritten(t *testing.T) {
	msg := "werbot: approval required a1: " + approvalURL + "; rerun after approval"
	g := serveGW(t, gwOpts{db: mysqltest.Options{Errors: map[string]*mysql.MyError{
		"CALL p()": {Code: 1644, State: "45000", Message: msg}}}})
	_, err := g.cli.Execute("CALL p()")
	require.Equal(t, &mysql.MyError{Code: 1644, State: "45000", Message: "database: " + msg}, unwrapMy(t, err))
}
