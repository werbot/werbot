// Package mysql classifies MySQL and MariaDB texts with the TiDB parser (pure
// Go, MySQL 8 grammar). It registers the sqlclass.MySQL parser in init.
package mysql

import (
	"errors"
	"slices"
	"sync"

	"github.com/pingcap/tidb/pkg/parser"
	"github.com/pingcap/tidb/pkg/parser/ast"
	_ "github.com/pingcap/tidb/pkg/parser/test_driver" // value driver of the standalone parser; parser.New panics without it

	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

func init() { sqlclass.Register(sqlclass.MySQL, Parser{}) }

// parsers holds idle parsers: a *parser.Parser is not safe for concurrent use.
var parsers = sync.Pool{New: func() any { return parser.New() }}

// Parser is the sqlclass parser of the MySQL dialect.
type Parser struct{}

// Classify classifies sql. A parse error is opaque plus the classes of its
// words; a statement that changes the lexing settings before another
// statement of the same text makes the whole text opaque. A text over turnText
// waits for a place. Secret table globs are not matched here:
// sqlclass.Classify marks them.
func (Parser) Classify(sql string, opt sqlclass.Options) sqlclass.Result {
	if len(sql) > turnText {
		return inPlace(sql, opt)
	}
	return classifyWhole(sql)
}

func classifyWhole(sql string) sqlclass.Result {
	r := classifyText(mariaComments(sql))
	if conditional(sql) {
		r.Classes = sqlclass.Merge(r.Classes, cOpaque)
	}
	return r
}

func classifyText(sql string) sqlclass.Result {
	p := parsers.Get().(*parser.Parser)
	stmts, panicked, err := parse(p, sql)
	// A parser that panicked is dropped, its state is unknown, and one of a long
	// text: in the pool it would keep all it made of that text.
	if !panicked && len(sql) <= dearText {
		defer parsers.Put(p) // after the walk: the parser reuses its result slice
	}
	if panicked || err != nil {
		return fallback(sql)
	}
	return classes(stmts, sql)
}

var errCostly = errors.New("mysql: too costly to parse")

// parse recovers a panic of the parser and its lexer: the value driver panics
// on some long numeric literals. The parse is a pure function of sql, so the
// fallback result is deterministic.
func parse(p *parser.Parser, sql string) (stmts []ast.StmtNode, panicked bool, err error) {
	defer func() {
		if recover() != nil {
			stmts, panicked = nil, true
		}
	}()
	if dearJoins(sql) || costlyForm(sql) {
		return nil, false, errCostly
	}
	stmts, _, err = p.Parse(sql, "", "")
	return stmts, false, err
}

// classes is the union of the statement classes of stmts with their tables.
func classes(stmts []ast.StmtNode, sql string) sqlclass.Result {
	if len(stmts) == 0 {
		return sqlclass.Result{Classes: cRead}
	}
	r := refs{src: sql}
	var out set
	for i, s := range stmts {
		if i < len(stmts)-1 && setsLexing(s) {
			return sqlclass.Opaque()
		}
		r.dry = false
		out = sqlclass.Merge(out, r.statement(s))
		s.Accept(&r)
	}
	if r.hinted() {
		out = sqlclass.Merge(out, cPrivilege)
	}
	return r.result(out, len(stmts))
}

// set is a class list as sqlclass.Result holds it.
type set = []shellclass.Class

var (
	cRead        = set{shellclass.Read}
	cWrite       = set{shellclass.Write}
	cDestructive = set{shellclass.Destructive}
	cPrivilege   = set{shellclass.Privilege}
	cSecrets     = set{shellclass.Secrets}
	cEgress      = set{shellclass.Egress}
	cOpaque      = set{shellclass.Opaque}
	cEgressWrite = set{shellclass.Egress, shellclass.Write}
)

// result sorts the collected tables; every write table is also a table.
func (r *refs) result(classes set, n int) sqlclass.Result {
	tables := sqlclass.SortedUnique(slices.Concat(r.tables, r.writes))
	return sqlclass.Result{
		Classes:     sqlclass.Merge(classes, r.classes),
		Tables:      tables,
		WriteTables: sqlclass.SortedUnique(r.writes),
		Statements:  n,
	}
}
