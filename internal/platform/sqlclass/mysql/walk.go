package mysql

import (
	"strings"

	"github.com/pingcap/tidb/pkg/parser/ast"

	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// systemSchema holds the accounts, grants and replication credentials.
const systemSchema = "mysql"

// maxName is the longest name of a database in bytes: 64 characters.
const maxName = 64 * 4

// refs walks whole statement trees (an ast.Visitor) for what the statement
// type alone does not show: the tables read and written, and the classes of
// function calls, row locks and file exports.
type refs struct {
	src            string          // the text, for the checks of hints and internal function names
	lower          string          // src in lower case, filled on first use
	markers        map[string]bool // of spoofable: whether src holds them, filled on first use
	tables, writes []string
	classes        set
	ctes           []string       // CTE names in scope
	inScope        map[string]int // how often a name stands in ctes
	scopes         []scope        // statements that opened a CTE scope
	dry            bool           // inside EXPLAIN without ANALYZE: no table is written
	db             string         // the database of a USE earlier in the text
}

// scope remembers the CTE names in scope before node opened its WITH.
type scope struct {
	node ast.Node
	n    int
}

// Enter implements ast.Visitor.
func (r *refs) Enter(n ast.Node) (ast.Node, bool) {
	switch n := n.(type) {
	case *ast.WithClause:
		r.with(n)
		return n, true
	case *ast.TableName:
		r.table(n)
	case *ast.FuncCallExpr:
		r.call(n)
	case *ast.AggregateFuncExpr:
		r.aggregate(n.F, n.OriginTextPosition())
	case *ast.WindowFuncExpr:
		r.aggregate(n.Name, n.OriginTextPosition())
	case *ast.SelectStmt:
		r.selectStmt(n)
	default:
		r.open(n, withOf(n))
	}
	return n, false
}

// Leave implements ast.Visitor: it closes the CTE scope node opened.
func (r *refs) Leave(n ast.Node) (ast.Node, bool) {
	if k := len(r.scopes) - 1; k >= 0 && r.scopes[k].node == n {
		r.forget(r.scopes[k].n)
		r.scopes = r.scopes[:k]
	}
	return n, true
}

// withOf returns the WITH clause of the statements other than SELECT that
// can open one.
func withOf(n ast.Node) *ast.WithClause {
	switch n := n.(type) {
	case *ast.UpdateStmt:
		return n.With
	case *ast.DeleteStmt:
		return n.With
	case *ast.SetOprStmt:
		return n.With
	case *ast.SetOprSelectList:
		return n.With
	}
	return nil
}

// open starts the CTE scope of a statement with a WITH clause.
func (r *refs) open(n ast.Node, w *ast.WithClause) {
	if w != nil {
		r.scopes = append(r.scopes, scope{n, len(r.ctes)})
	}
}

// with walks the CTE queries: a CTE sees the CTEs before it, a recursive
// WITH sees all of them; the statement body sees all of them.
func (r *refs) with(w *ast.WithClause) {
	if w.IsRecursive {
		r.declare(w.CTEs...)
	}
	for _, c := range w.CTEs {
		if c.Query != nil {
			c.Query.Accept(r)
		}
		if !w.IsRecursive {
			r.declare(c)
		}
	}
}

// declare brings the names of ctes into scope.
func (r *refs) declare(ctes ...*ast.CommonTableExpression) {
	if r.inScope == nil {
		r.inScope = map[string]int{}
	}
	for _, c := range ctes {
		r.ctes = append(r.ctes, c.Name.O)
		r.inScope[c.Name.O]++
	}
}

// forget takes the names after the first n out of scope.
func (r *refs) forget(n int) {
	for _, name := range r.ctes[n:] {
		r.inScope[name]--
	}
	r.ctes = r.ctes[:n]
}

func (r *refs) isCTE(t *ast.TableName) bool {
	return t.Schema.O == "" && r.inScope[t.Name.O] > 0
}

func (r *refs) table(t *ast.TableName) {
	if !r.isCTE(t) {
		r.tables = append(r.tables, r.name(t.Schema.O, t.Name.O))
	}
}

// write records a write target; inside EXPLAIN without ANALYZE it is only read.
func (r *refs) write(t *ast.TableName) {
	if t == nil || r.isCTE(t) {
		return
	}
	name := r.name(t.Schema.O, t.Name.O)
	if r.dry {
		r.tables = append(r.tables, name)
		return
	}
	r.writes = append(r.writes, name)
}

// writeDB records a database as the write target "<db>.*".
func (r *refs) writeDB(db string) {
	if db != "" && !r.dry {
		r.writes = append(r.writes, r.name(db, "*"))
	}
}

// name joins schema and table; a table without a schema after a USE of
// the text is in that database. A table of the system schema is secrets.
func (r *refs) name(schema, table string) string {
	if schema == "" {
		schema = r.db
	}
	if schema == "" {
		return table
	}
	if strings.EqualFold(schema, systemSchema) {
		r.classes = sqlclass.Merge(r.classes, cSecrets)
	}
	return schema + "." + table
}

// selectStmt: row locks write the tables of FROM; INTO OUTFILE and DUMPFILE
// write a server file.
func (r *refs) selectStmt(s *ast.SelectStmt) {
	r.open(s, s.With)
	if locks(s) {
		r.classes = sqlclass.Merge(r.classes, cWrite)
		if s.From != nil {
			r.joinTargets(s.From.TableRefs, namesOf(s.With))
		}
	}
	if o := s.SelectIntoOpt; o != nil && o.Tp != ast.SelectIntoVars {
		r.classes = sqlclass.Merge(r.classes, cEgress)
	}
}

func locks(s *ast.SelectStmt) bool {
	return s.LockInfo != nil && s.LockInfo.LockType != ast.SelectLockNone
}

// joinTargets records the base tables of a join tree as write targets;
// derived tables and those named in with are not targets.
func (r *refs) joinTargets(n ast.ResultSetNode, with map[string]bool) {
	switch n := n.(type) {
	case *ast.Join:
		r.joinTargets(n.Left, with)
		if n.Right != nil {
			r.joinTargets(n.Right, with)
		}
	case *ast.TableSource:
		r.joinTargets(n.Source, with)
	case *ast.TableName:
		if n.Schema.O != "" || !with[n.Name.O] {
			r.write(n)
		}
	}
}

// namesOf is the set of the names w declares.
func namesOf(w *ast.WithClause) map[string]bool {
	if w == nil {
		return nil
	}
	names := make(map[string]bool, len(w.CTEs))
	for _, c := range w.CTEs {
		names[c.Name.O] = true
	}
	return names
}

// hinted reports an optimizer hint comment naming MAX_EXECUTION_TIME or
// SET_VAR: they change protected settings for one statement. The text is
// searched, not the tree: the parser drops a hint comment it cannot parse,
// the server may still apply its hints.
func (r *refs) hinted() bool {
	return strings.Contains(r.src, "/*+") &&
		(strings.Contains(r.lowerSrc(), "set_var") || strings.Contains(r.lowerSrc(), "max_execution_time"))
}

// lowerSrc returns the text in lower case, computed once.
func (r *refs) lowerSrc() string {
	if r.lower == "" {
		r.lower = strings.ToLower(r.src)
	}
	return r.lower
}
