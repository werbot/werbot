package dbproxy_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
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

// Past the bound of the match work an operation reads secrets unmatched; the
// name of the session database counts where names are qualified with it.
func TestSecretTablesWorkBound(t *testing.T) {
	e := newEnv(rules)
	e.secrets = slices.Repeat([]string{"*" + strings.Repeat("a", 249)}, 64) // 16 000 bytes: 2000 bytes of names are the most
	short, long := strings.Repeat("b", 900), strings.Repeat("b", 2001)
	e.dialect.res["short"] = result(cRead, []string{short}, nil)
	e.dialect.res["long"] = result(cRead, []string{long}, nil)
	e.dialect.res["both"] = result(cWrite, []string{long[:1000]}, []string{long[:1001]})
	plain := e.guard(t)
	e.qualify = true
	g := e.guard(t)
	in := func(db, text string) dbproxy.Op { return dbproxy.Op{Kind: "query", Text: text, DB: db} }

	assert.Equal(t, []string{"read"}, check(t, plain, in("app", "short")).Classes)
	assert.Equal(t, []string{"read", "secrets"}, check(t, plain, in("app", "long")).Classes)
	assert.Equal(t, []string{"secrets", "write"}, check(t, plain, in("app", "both")).Classes, "both lists count together")
	assert.Equal(t, []string{"read"}, check(t, g, in("app", "short")).Classes)
	assert.Equal(t, []string{"read", "secrets"}, check(t, g, in(strings.Repeat("d", 200), "short")).Classes, "900 + 200 + 1 + 900 bytes")
}

// The querylog writer classifies fast-path command lines too, by Full when
// the connector set it (a text cut for the journal would not parse): the
// line keeps Text and never carries Full (C20).
func TestLogClassesCommand(t *testing.T) {
	e := newEnv(gateway.QueryProfile{})
	full := `{"find": "users", "filter": {"a": 1}}`
	e.dialect.res[full] = result(cWrite, []string{"app.users"}, nil)
	e.dialect.res[`{"find": "u…`] = sqlclass.Opaque()
	e.dialect.res["FLUSHALL"] = result([]shellclass.Class{shellclass.Destructive}, nil, nil)
	g := e.guard(t)
	g.Log(dbproxy.Entry{Kind: "command", Text: `{"find": "u…`, Full: full, Decision: "allow"})
	g.Log(dbproxy.Entry{Kind: "command", Text: "FLUSHALL", Decision: "allow"})
	g.Log(dbproxy.Entry{Kind: "command", Text: "SET k v", Classes: []string{"write"}, Full: "GET k"})
	g.Close()
	require.Len(t, e.sink.entries, 3)
	first := e.sink.entries[0]
	assert.Equal(t, []string{"write"}, first.Classes, "classified by Full")
	assert.Equal(t, []string{"app.users"}, first.Tables)
	assert.Equal(t, `{"find": "u…`, first.Text, "the written text stays Text")
	assert.NotContains(t, marshal(t, first), `"filter"`, "Full is never written")
	assert.Equal(t, []string{"destructive"}, e.sink.entries[1].Classes, "classified by Text without Full")
	assert.Equal(t, []string{"write"}, e.sink.entries[2].Classes, "classes set by Check stay")
}
