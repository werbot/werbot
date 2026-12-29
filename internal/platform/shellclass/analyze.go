package shellclass

import (
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// Analyze classifies command like Classify and lists the paths it touches,
// normalized from cwd ("~", "~/…" or absolute; any other value makes relative
// paths unresolved). A path that cannot be computed sets Unresolved and adds
// opaque to the classes. The class pass and the path pass walk the same parse.
func (c *Classifier) Analyze(command, resourceHost, cwd string) Analysis {
	return c.counted().analyze(command, resourceHost, cwd, pathWalk{})
}

// analyze is Analyze with the path walk w, on a counted c.
func (c *Classifier) analyze(command, resourceHost, cwd string, w pathWalk) Analysis {
	f, exact, ok := parse(command, 0)
	if !ok {
		return Analysis{Classes: opaque.list(), Unresolved: true}
	}
	s := c.classes(f, resourceHost, 0)
	w.unresolved = !exact
	w.file(f, scope{cwd: startCwd(cwd)})
	if c.left < 0 { // nobody knows which overrides match the rest: any may
		w.unresolved = true
		for _, o := range c.overrides {
			s |= o.classes
		}
	}
	if w.unresolved {
		s |= opaque
	}
	return Analysis{Classes: s.list(), Paths: w.refs.sorted(), Unresolved: w.unresolved}
}

// pathWalk collects the paths of a command line. The cwd is tracked through
// the statement structure (Ruling C3): a cd sets it only for the right side
// of "&&" (Ruling C4); any other change makes it unknown.
type pathWalk struct {
	refs       refSet
	unresolved bool
	hidden     func(name string, args []word) bool // reports a command that may use a file the walk does not see; nil: nobody asks
}

func (w *pathWalk) file(f *syntax.File, sc scope) {
	if setsHome(f) {
		sc.noTilde, sc.noRel = true, true
	}
	w.seq(f.Stmts, sc)
}

// seq walks a statement list and returns the cwd after its last statement;
// a statement that changes the cwd makes it unknown for the next ones.
func (w *pathWalk) seq(stmts []*syntax.Stmt, sc scope) string {
	out := sc.cwd
	for _, s := range stmts {
		out = w.stmt(s, sc)
		if out != sc.cwd {
			sc.cwd = ""
		}
	}
	return out
}

func (w *pathWalk) stmt(s *syntax.Stmt, sc scope) string {
	for _, r := range s.Redirs {
		w.redirect(r, sc)
	}
	out := w.command(s.Cmd, sc)
	if out != sc.cwd && (s.Negated || s.Background || s.Coprocess || s.Disown) {
		return ""
	}
	return out
}

func (w *pathWalk) command(cmd syntax.Command, sc scope) string {
	switch x := cmd.(type) {
	case nil:
		return sc.cwd
	case *syntax.CallExpr:
		return w.callExpr(x, sc)
	case *syntax.BinaryCmd:
		return w.binary(x, sc)
	case *syntax.Subshell:
		w.seq(x.Stmts, sc)
		return sc.cwd
	case *syntax.Block:
		return w.seq(x.Stmts, sc)
	case *syntax.TimeClause:
		if x.Stmt == nil {
			return sc.cwd
		}
		return w.stmt(x.Stmt, sc)
	}
	return w.clause(cmd, sc)
}

// binary: only "&&" carries a cwd change to its right side.
func (w *pathWalk) binary(b *syntax.BinaryCmd, sc scope) string {
	mid := w.stmt(b.X, sc)
	right := sc
	right.cwd = mid
	if b.Op == syntax.AndStmt {
		return w.stmt(b.Y, right)
	}
	if mid != sc.cwd {
		right.cwd = ""
	}
	if w.stmt(b.Y, right) != right.cwd || mid != sc.cwd {
		return ""
	}
	return sc.cwd
}

// maxClauses is the depth of clauses inside each other down to which the cwd is
// followed; below it is unknown.
const maxClauses = 16

// clause walks if, while, for and case; a cwd change in any of its lists
// makes the cwd unknown for the whole clause, which is then walked again with
// it unknown. The clauses inside it start with an unknown cwd then, or a cd in
// front of every inner clause would double the walks with each of them. A
// first walk with a known cwd goes to a separate pathWalk and is kept only when
// no list changes the cwd. So a clause is walked once with a known cwd and once
// more for every clause around it that changes the cwd; maxClauses bounds that.
// Any other command is unresolved.
func (w *pathWalk) clause(cmd syntax.Command, sc scope) string {
	lists, words, ok := clauseParts(cmd)
	if !ok {
		w.unresolved = true
		return ""
	}
	for _, x := range words {
		w.substs(x, sc)
	}
	if sc.clauses++; sc.clauses > maxClauses {
		sc.cwd = ""
	}
	if sc.cwd != "" {
		probe := pathWalk{hidden: w.hidden}
		if probe.lists(lists, sc) {
			w.merge(&probe)
			return sc.cwd
		}
		sc.cwd, sc.clauses = "", maxClauses
	}
	w.lists(lists, sc)
	return ""
}

// merge adds the refs and the unresolved mark of o.
func (w *pathWalk) merge(o *pathWalk) {
	w.unresolved = w.unresolved || o.unresolved
	for _, r := range o.refs.list {
		if !w.refs.add(r) {
			w.unresolved = true
		}
	}
}

// lists walks every statement list; it reports false when one changes the cwd.
func (w *pathWalk) lists(lists [][]*syntax.Stmt, sc scope) bool {
	same := true
	for _, l := range lists {
		same = w.seq(l, sc) == sc.cwd && same
	}
	return same
}

func clauseParts(cmd syntax.Command) (lists [][]*syntax.Stmt, words []*syntax.Word, ok bool) {
	switch x := cmd.(type) {
	case *syntax.IfClause:
		for ; x != nil; x = x.Else {
			lists = append(lists, x.Cond, x.Then)
		}
	case *syntax.WhileClause:
		lists = append(lists, x.Cond, x.Do)
	case *syntax.ForClause:
		iter, isIter := x.Loop.(*syntax.WordIter)
		if !isIter {
			return nil, nil, false
		}
		return [][]*syntax.Stmt{x.Do}, iter.Items, true
	case *syntax.CaseClause:
		words = append(words, x.Word)
		for _, item := range x.Items {
			words = append(words, item.Patterns...)
			lists = append(lists, item.Stmts)
		}
	default:
		return nil, nil, false
	}
	return lists, words, true
}

func (w *pathWalk) callExpr(x *syntax.CallExpr, sc scope) string {
	for _, a := range x.Assigns {
		w.substs(a, sc)
	}
	for _, a := range x.Args {
		w.substs(a, sc)
	}
	if len(x.Args) == 0 {
		return sc.cwd
	}
	return w.call(words(x.Args), sc)
}

// substs walks the command and process substitutions inside n as subshells.
func (w *pathWalk) substs(n syntax.Node, sc scope) {
	syntax.Walk(n, func(n syntax.Node) bool {
		switch n := n.(type) {
		case *syntax.CmdSubst:
			w.seq(n.Stmts, sc)
			return false
		case *syntax.ProcSubst:
			w.seq(n.Stmts, sc)
			return false
		}
		return true
	})
}

// redirect: ">", ">>", ">|", "&>", "&>>", "<>", ">&file" write; "<" reads;
// here-documents and descriptor duplications name no path.
func (w *pathWalk) redirect(r *syntax.Redirect, sc scope) {
	if r.Hdoc != nil {
		w.substs(r.Hdoc, sc)
	}
	if r.Word == nil {
		return
	}
	w.substs(r.Word, sc)
	x := newWord(r.Word)
	dup := r.Op == syntax.DplOut || r.Op == syntax.DplIn
	if slices.Contains(heredocs, r.Op) || (dup && fdTarget(x.text)) {
		return
	}
	a := AccessWrite
	if r.Op == syntax.RdrIn || r.Op == syntax.DplIn {
		a = AccessRead
	}
	w.path(x, a, false, sc)
}

// homeVars change what "~" and relative cd arguments mean (Ruling G3).
var homeVars = []string{"HOME", "CDPATH"}

// setsHome reports a possible assignment of HOME or CDPATH anywhere in f: a
// node that gives it a value (given), a NAME=VALUE argument, or the bare name
// as an argument (read, printf -v, unset).
func setsHome(f *syntax.File) bool {
	found := false
	syntax.Walk(f, func(n syntax.Node) bool {
		found = found || homeNode(n)
		return !found
	})
	return found
}

func homeNode(n syntax.Node) bool {
	name := given(n)
	if w, ok := n.(*syntax.Word); ok {
		name, _, _ = strings.Cut(newWord(w).text, "=")
	}
	return slices.Contains(homeVars, name)
}

// paramSets reports ${NAME=value} or ${NAME:=value}.
func paramSets(p *syntax.ParamExp) bool {
	return p.Exp != nil && (p.Exp.Op == syntax.AssignUnset || p.Exp.Op == syntax.AssignUnsetOrNull)
}
