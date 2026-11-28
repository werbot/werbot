package dbproxy_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

func noNotice(string, string, time.Duration) error { return nil }

// A Parse to a non-empty name the Guard keeps never replaces it: the
// database refuses it (42P05) and keeps the first statement. The unnamed
// statement is replaced, as the database does.
func TestReparseNeverReplacesNamedStatement(t *testing.T) {
	_, g := writeEnv(t)
	write := dbproxy.Op{Kind: "parse", Text: "update t set a = $1", Statement: "s1", DB: "app"}
	_, err := approve(t, g, write, noNotice)
	require.NoError(t, err)
	assert.True(t, check(t, g, dbproxy.Op{Kind: "parse", Text: "select 1", Statement: "s1", DB: "app"}).Allow)
	exec := dbproxy.Op{Kind: "execute", Text: write.Text, Statement: "s1", DB: "app", Params: []string{"9"}}
	assert.Equal(t, []string{"approval"}, check(t, g, exec).Obligations, "s1 is still the write")

	check(t, g, dbproxy.Op{Kind: "parse", Text: write.Text, DB: "app"})
	check(t, g, dbproxy.Op{Kind: "parse", Text: "select 1", DB: "app"})
	assert.Equal(t, []string{"read"}, check(t, g, dbproxy.Op{Kind: "execute", Text: "select 1", DB: "app"}).Classes, "the unnamed statement is replaced")
}

// A forgotten statement is unknown: its execute is opaque and never approved,
// and the name is free for the next Parse.
func TestForgottenStatementUnknown(t *testing.T) {
	e, g := writeEnv(t)
	e.pdp.set(denyClasses("ask", "approval", "write", "opaque"))
	check(t, g, dbproxy.Op{Kind: "parse", Text: "select 1", Statement: "s1", DB: "app"})
	check(t, g, dbproxy.Op{Kind: "parse", Text: "", Statement: "s2", DB: "app"})
	g.Forget("s1")
	for _, op := range []dbproxy.Op{
		{Kind: "execute", Statement: "s1", DB: "app", Opaque: true},
		{Kind: "execute", Statement: "s2", DB: "app", Opaque: true}, // known, but the connector cannot tell which text runs
	} {
		v := check(t, g, op)
		assert.Equal(t, []string{"opaque"}, v.Classes)
		v, err := g.Approve(t.Context(), op, v, noNotice)
		require.NoError(t, err)
		assert.False(t, v.Allow, "an execute without its text is never approved")
	}
	assert.Empty(t, e.approved, "no approval request")

	check(t, g, dbproxy.Op{Kind: "parse", Text: "update t set a = $1", Statement: "s1", DB: "app"})
	assert.Equal(t, []string{"write"}, check(t, g, dbproxy.Op{Kind: "execute", Text: "update t set a = $1", Statement: "s1", DB: "app"}).Classes,
		"a forgotten name takes the next Parse")
}

// A protocol that numbers a statement only in the reply to its Parse (MySQL)
// checks the Parse unnamed and names it: its executes are checked by the
// parsed text. A failed Parse, forgotten, names nothing; an unknown name is
// opaque.
func TestGuardNameStatement(t *testing.T) {
	e := newEnv(rules)
	e.dialect.res["update t set a = ?"] = result(cWrite, []string{"t"}, []string{"t"})
	g := e.guard(t)
	check(t, g, dbproxy.Op{Kind: "parse", Text: "update t set a = ?", DB: "app"})
	g.Name("7")
	assert.Equal(t, []string{"write"}, check(t, g, dbproxy.Op{Kind: "execute", Text: "update t set a = ?", Statement: "7", DB: "app"}).Classes)
	assert.Equal(t, []string{"opaque"}, check(t, g, dbproxy.Op{Kind: "execute", Text: "update t set a = ?", DB: "app"}).Classes,
		"the unnamed statement took the name")

	check(t, g, dbproxy.Op{Kind: "parse", Text: "select 1", DB: "app"})
	g.Forget("") // the database refused the prepare
	g.Name("8")
	for _, id := range []string{"8", "4294967295"} {
		assert.Equal(t, []string{"opaque"}, check(t, g, dbproxy.Op{Kind: "execute", Text: "select 1", Statement: id, DB: "app"}).Classes, id)
	}
	assert.Equal(t, []string{"write"}, check(t, g, dbproxy.Op{Kind: "execute", Text: "update t set a = ?", Statement: "7", DB: "app"}).Classes,
		"naming nothing keeps the named statements")
}

// A Parse checked Opaque (the session lexed texts unlike the classifier)
// keeps its statement opaque at every execute, whatever the session lexes
// at the execute: the database prepared the text under the old lexing.
func TestOpaqueParseStaysOpaque(t *testing.T) {
	e := newEnv(rules)
	e.dialect.res["select * from t"] = result(cRead, []string{"t"}, nil)
	g := e.guard(t)
	check(t, g, dbproxy.Op{Kind: "parse", Text: "select * from t", DB: "app", Opaque: true})
	g.Name("7")
	check(t, g, dbproxy.Op{Kind: "parse", Text: "select * from t", Statement: "s1", DB: "app", Opaque: true})
	for _, name := range []string{"7", "s1"} {
		exec := dbproxy.Op{Kind: "execute", Text: "select * from t", Statement: name, DB: "app"}
		for range 2 {
			assert.Equal(t, []string{"opaque"}, check(t, g, exec).Classes, name)
		}
	}
	check(t, g, dbproxy.Op{Kind: "parse", Text: "select * from t", Statement: "s2", DB: "app"})
	assert.Equal(t, []string{"read"}, check(t, g, dbproxy.Op{Kind: "execute", Text: "select * from t", Statement: "s2", DB: "app"}).Classes,
		"a Parse not Opaque is classified")
}

// An approval of a statement covers its executes for 10 minutes (the reuse
// window of the access store); then an execute needs an approval again:
// wait mode (PostgreSQL) waits for a new one.
func TestPreparedApprovalExpiresAfterReuseWindow(t *testing.T) {
	e, g := writeEnv(t)
	_, err := approve(t, g, dbproxy.Op{Kind: "parse", Text: "update t set a = $1", Statement: "s1", DB: "app"}, noNotice)
	require.NoError(t, err)
	exec := dbproxy.Op{Kind: "execute", Text: "update t set a = $1", Statement: "s1", DB: "app", Params: []string{"9"}}
	v, err := approve(t, g, exec, noNotice)
	require.NoError(t, err)
	require.True(t, v.Allow)
	dbproxy.AgeApproval(g, "s1", 9*time.Minute)
	assert.True(t, check(t, g, exec).Allow, "within the window")
	dbproxy.AgeApproval(g, "s1", time.Minute)
	v, err = approve(t, g, exec, noNotice)
	require.NoError(t, err)
	assert.True(t, v.Allow)
	assert.Len(t, e.approved, 3, "past the window the execute waits for a new approval")
	assert.True(t, check(t, g, exec).Allow, "which covers it again")
}

// Retry mode (MySQL): past the window the execute asks the Approver again
// and the client reruns it.
func TestRetryPreparedApprovalExpires(t *testing.T) {
	_, a, g := retryEnv(t, "approved")
	check(t, g, dbproxy.Op{Kind: "parse", Text: "update t set a = ?", DB: "app"})
	g.Name("1")
	exec := dbproxy.Op{Kind: "execute", Text: "update t set a = ?", Statement: "1", DB: "app", Params: []string{"5"}}
	require.True(t, retry(t, g, exec).Allow)
	dbproxy.AgeApproval(g, "1", 10*time.Minute)
	a.ticket.Status = "pending"
	v := retry(t, g, exec)
	assert.False(t, v.Allow)
	assert.Equal(t, dbproxy.RetryMessage("a1", retryURL), v.Message)
	assert.Len(t, a.asked, 2)
}
