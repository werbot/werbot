package dbproxy_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// With QualifyTables a table without a schema is matched against the secret
// tables as <database>.<table>: the database is the schema (MySQL), so a
// secret table is secret whether the text names its database or the session
// is in it. The tables the PDP gets stay as in the text.
func TestSecretTablesQualifiedByDB(t *testing.T) {
	e := newEnv(rules)
	for text, tables := range map[string][]string{
		"select * from salaries": {"salaries"}, "select * from app.salaries": {"app.salaries"}, "select * from user": {"user"},
	} {
		e.dialect.res[text] = result(cRead, tables, nil)
	}
	e.dialect.res["update salaries set a = 1"] = result(cWrite, nil, []string{"salaries"})
	e.secrets = []string{"app.salaries", "mysql.*"}
	plain := e.guard(t) // PostgreSQL: unqualified tables are never qualified
	e.qualify = true
	g := e.guard(t)
	in := func(db, text string) dbproxy.Op { return dbproxy.Op{Kind: "query", Text: text, DB: db} }

	for _, tc := range []struct {
		op   dbproxy.Op
		want []string
	}{
		{in("app", "select * from salaries"), []string{"read", "secrets"}},
		{in("app", "update salaries set a = 1"), []string{"secrets", "write"}},
		{in("other", "select * from salaries"), []string{"read"}},
		{in("", "select * from salaries"), []string{"read"}},
		{in("other", "select * from app.salaries"), []string{"read", "secrets"}},
		{in("mysql", "select * from user"), []string{"read", "secrets"}},
	} {
		assert.Equal(t, tc.want, check(t, g, tc.op).Classes, "%s in %q", tc.op.Text, tc.op.DB)
	}
	v := check(t, g, in("app", "select * from salaries"))
	assert.Equal(t, []string{"salaries"}, v.Tables, "the tables stay as in the text")
	assert.Equal(t, []string{"salaries"}, e.pdp.decisions()[0].Tables, "and so do the PDP's")

	assert.Equal(t, []string{"read"}, check(t, plain, in("app", "select * from salaries")).Classes)
	assert.Equal(t, []string{"read"}, check(t, plain, in("mysql", "select * from user")).Classes)

	ctx, op := t.Context(), in("other", "select * from salaries")
	assert.Zero(t, testing.AllocsPerRun(1000, func() { _, _ = g.Check(ctx, op) }), "a repeated query qualified without allocating")
}

// A repeated query qualified with names past Go's 32-byte stack buffer does
// not allocate; the qualified names stay exact.
func TestQualifiedSecretNoAlloc(t *testing.T) {
	e := newEnv(rules)
	db, table := strings.Repeat("d", 64), strings.Repeat("t", 64)
	text := "select * from " + table
	e.dialect.res[text] = result(cRead, []string{table}, nil)
	e.secrets, e.qualify = []string{"mysql.*", db + ".secret_" + table}, true
	g := e.guard(t)
	ctx, op := t.Context(), dbproxy.Op{Kind: "query", Text: text, DB: db}
	assert.Equal(t, []string{"read"}, check(t, g, op).Classes)
	assert.Zero(t, testing.AllocsPerRun(1000, func() { _, _ = g.Check(ctx, op) }), "a repeated long qualified name")

	e.secrets = []string{db + "." + table}
	assert.Equal(t, []string{"read", "secrets"}, check(t, e.guard(t), op).Classes, "the long name matches whole")
}

// Classify answers from the class cache Check uses, without the session's
// secret tables; a transient result is classified again.
func TestGuardClassifyCached(t *testing.T) {
	e := newEnv(rules)
	e.dialect.res["select * from billing.cards"] = result(cRead, []string{"billing.cards"}, nil)
	busy := sqlclass.Transient()
	e.dialect.res["select 2"] = busy
	e.secrets = []string{"billing.*"}
	g := e.guard(t)
	assert.Equal(t, []shellclass.Class{shellclass.Read}, g.Classify("select * from billing.cards").Classes)
	assert.Equal(t, []shellclass.Class{shellclass.Read}, g.Classify("select * from billing.cards").Classes)
	assert.Equal(t, []string{"read", "secrets"}, check(t, g, query("select * from billing.cards")).Classes, "Check marks the secret tables")
	assert.Equal(t, int64(1), e.dialect.calls.Load(), "one classification for all three")

	assert.True(t, g.Classify("select 2").Transient)
	g.Classify("select 2")
	assert.Equal(t, int64(3), e.dialect.calls.Load(), "a transient result is not cached")
}

// With QualifyTables a reported name is matched both as it is and as
// <database>.<name>: a table of the session database whose name holds a dot
// is reported as "a.b", like table b of database a.
func TestSecretTablesDottedNameInSessionDatabase(t *testing.T) {
	e := newEnv(rules)
	e.dialect.res["select * from `a.b`"] = result(cRead, []string{"a.b"}, nil)
	e.dialect.res["select * from x.y"] = result(cRead, []string{"x.y"}, nil)
	e.secrets, e.qualify = []string{"prod.*", "x.y"}, true
	g := e.guard(t)
	op := dbproxy.Op{Kind: "query", Text: "select * from `a.b`", DB: "prod"}
	assert.Equal(t, []string{"read", "secrets"}, check(t, g, op).Classes, "prod.a.b")
	assert.Equal(t, []string{"read", "secrets"}, check(t, g, dbproxy.Op{Kind: "query", Text: "select * from x.y", DB: "app"}).Classes, "as reported")
	other := dbproxy.Op{Kind: "query", Text: "select * from `a.b`", DB: "app"}
	assert.Equal(t, []string{"read"}, check(t, g, other).Classes)
	ctx := t.Context()
	assert.Zero(t, testing.AllocsPerRun(1000, func() { _, _ = g.Check(ctx, other) }), "a repeated dotted name qualified without allocating")
}
