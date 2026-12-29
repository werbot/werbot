// Package shellclass sorts a shell command line into risk classes (read,
// write, destructive, privilege, secrets, egress, opaque, admin). It parses the
// command with mvdan.cc/sh and walks the syntax tree; anything it cannot
// parse or does not recognise is opaque (fail-closed).
package shellclass

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// Class is a risk class of a shell command.
type Class string

// The eight classes. Only query dialects yield Admin: the shell table never
// does, though a class rule may name it.
const (
	Read        Class = "read"
	Write       Class = "write"
	Destructive Class = "destructive"
	Privilege   Class = "privilege"
	Secrets     Class = "secrets"
	Egress      Class = "egress"
	Opaque      Class = "opaque"
	Admin       Class = "admin"
)

const (
	maxCommand = 64 << 10 // longer commands are opaque without parsing
	maxDepth   = 8        // deeper wrapper or "-c" nesting is opaque

	// maxRuleWork bounds the comparisons of one command with the overrides, 0.15
	// to 0.4 s: each pattern field takes up to its bytes times those of the word.
	// A command that needs more has the classes of all overrides besides its own
	// and is opaque, so it is never of fewer classes than with all comparisons.
	maxRuleWork = 70_000_000
)

// classOrder lists the classes in ascending order; bit i of a set stands for classOrder[i].
var classOrder = [...]Class{Admin, Destructive, Egress, Opaque, Privilege, Read, Secrets, Write}

// set is a bit set of classes.
type set uint8

func of(cs ...Class) set {
	var s set
	for _, c := range cs {
		s |= 1 << slices.Index(classOrder[:], c)
	}
	return s
}

func (s set) list() []Class {
	out := make([]Class, 0, len(classOrder))
	for i, c := range classOrder {
		if s&(1<<i) != 0 {
			out = append(out, c)
		}
	}
	return out
}

// Classes lists the eight classes in ascending order.
func Classes() []Class { return slices.Clone(classOrder[:]) }

// Valid reports whether c is one of the eight classes.
func Valid(c Class) bool { return slices.Contains(classOrder[:], c) }

// Override assigns classes to commands whose normalized argv0 (and, after a
// space, leading arguments) match the glob Pattern field by field.
type Override struct {
	Pattern string
	Classes []Class
}

type override struct {
	pattern string
	fields  []string
	classes set
}

// Classifier classifies commands with the built-in table and the overrides.
// It is safe for concurrent use.
type Classifier struct {
	overrides []override // more fields first, then by pattern
	patterns  int        // bytes of all patterns
	left      int        // of maxRuleWork, in the copy for one command (counted)
}

// PatternBytes are the bytes of the patterns a command is compared with.
func (c *Classifier) PatternBytes() int { return c.patterns }

// counted returns the copy of c that analyzes one command.
func (c *Classifier) counted() *Classifier {
	one := *c
	one.left = maxRuleWork
	return &one
}

// New checks and orders the overrides. A blank or malformed pattern, or an
// empty or unknown class, is an error.
func New(overrides []Override) (*Classifier, error) {
	c := &Classifier{}
	for _, o := range overrides {
		r, err := compileOverride(o)
		if err != nil {
			return nil, err
		}
		c.overrides = append(c.overrides, r)
		c.patterns += len(o.Pattern)
	}
	slices.SortFunc(c.overrides, func(a, b override) int {
		if n := len(b.fields) - len(a.fields); n != 0 {
			return n
		}
		return strings.Compare(a.pattern, b.pattern)
	})
	return c, nil
}

func compileOverride(o Override) (override, error) {
	fields := strings.Fields(o.Pattern)
	if len(fields) == 0 {
		return override{}, errors.New("shellclass: empty pattern")
	}
	for _, f := range fields {
		if _, err := path.Match(f, ""); err != nil {
			return override{}, fmt.Errorf("shellclass: pattern %q: %w", o.Pattern, err)
		}
	}
	if len(o.Classes) == 0 {
		return override{}, fmt.Errorf("shellclass: pattern %q has no classes", o.Pattern)
	}
	for _, cl := range o.Classes {
		if !Valid(cl) {
			return override{}, fmt.Errorf("shellclass: pattern %q: unknown class %q", o.Pattern, cl)
		}
	}
	return override{pattern: o.Pattern, fields: fields, classes: of(o.Classes...)}, nil
}

// match returns the classes of the first override that matches the command;
// once c.left is below zero nothing matches, and analyze adds what may be missing.
func (c *Classifier) match(name string, args []word) (set, bool) {
	for _, o := range c.overrides {
		if o.matches(name, args, &c.left) {
			return o.classes, true
		}
	}
	return 0, false
}

// matches takes the work it does from left. The end of a word counts as a byte:
// an empty word costs the reading of the pattern too.
func (o override) matches(name string, args []word, left *int) bool {
	if len(args) < len(o.fields) {
		return false
	}
	for i, f := range o.fields {
		text := name
		if i > 0 {
			text = args[i].text
		}
		if *left -= len(f) * (len(text) + 1); *left < 0 {
			return false
		}
		if ok, _ := path.Match(f, text); !ok || !args[i].lit {
			return false
		}
	}
	return true
}

// Classify returns the classes of command, sorted and never empty.
// resourceHost is the host of the target resource: network clients that only
// reach it or the loopback are read, not egress.
func (c *Classifier) Classify(command, resourceHost string) []Class {
	return c.Analyze(command, resourceHost, "~").Classes
}

// script classifies a whole command line at the given nesting depth.
func (c *Classifier) script(src, host string, depth int) set {
	f, exact, ok := parse(src, depth)
	if !ok {
		return of(Opaque)
	}
	s := c.classes(f, host, depth)
	if !exact {
		s |= of(Opaque)
	}
	return s
}

// classes classifies a parsed command line.
func (c *Classifier) classes(f *syntax.File, host string, depth int) set {
	var out set
	calls := 0
	for n := range syntax.Preorder(f) {
		if call, ok := n.(*syntax.CallExpr); ok && len(call.Args) > 0 {
			calls++
			out |= c.call(words(call.Args), host, depth)
			continue
		}
		out |= nodeClasses(n, host)
	}
	if calls == 0 {
		return of(Opaque)
	}
	return out
}

// parse returns the syntax tree of a command line. exact is false when a shell
// may read more commands in src than the tree holds (ambiguous), or run what
// stands in a value (evaluates).
func parse(src string, depth int) (f *syntax.File, exact, ok bool) {
	if depth > maxDepth || len(src) > maxCommand || strings.TrimSpace(src) == "" {
		return nil, false, false
	}
	f, err := parseBounded(src)
	if err != nil {
		return nil, false, false
	}
	return f, !ambiguous(src, f) && !evaluates(src, f), true
}

// hijackVars change how later commands are found or loaded.
var hijackVars = []string{"PATH", "LD_PRELOAD", "LD_AUDIT", "LD_LIBRARY_PATH", "BASH_ENV", "ENV", "IFS", "BASH_CMDS", "BASH_ALIASES"}

func hijack(name string) set {
	if slices.Contains(hijackVars, name) {
		return of(Opaque)
	}
	return 0
}

// nodeClasses adds the classes of a syntax node other than a command call.
// Nodes outside the allowlist are opaque; their children are still walked.
func nodeClasses(n syntax.Node, host string) set {
	s := hijack(given(n))
	switch n := n.(type) {
	case *syntax.Redirect:
		return s | redirect(n, host)
	case *syntax.SglQuoted:
		if n.Dollar {
			return of(Opaque)
		}
		return 0
	case *syntax.Assign, *syntax.ParamExp,
		*syntax.File, *syntax.Stmt, *syntax.CallExpr, *syntax.Word, *syntax.Lit, *syntax.DblQuoted,
		*syntax.CmdSubst, *syntax.ProcSubst, *syntax.BinaryCmd, *syntax.Subshell, *syntax.Block,
		*syntax.IfClause, *syntax.WhileClause, *syntax.ForClause, *syntax.WordIter, *syntax.CaseClause,
		*syntax.CaseItem, *syntax.TimeClause, *syntax.Comment, nil:
		return s
	}
	return of(Opaque)
}

// quietTargets are output redirection targets that write no file.
var quietTargets = []string{"/dev/null", "/dev/stdout", "/dev/stderr", "/dev/fd/1", "/dev/fd/2"}

var heredocs = []syntax.RedirOperator{syntax.Hdoc, syntax.DashHdoc, syntax.WordHdoc}

func redirect(r *syntax.Redirect, host string) set {
	if slices.Contains(heredocs, r.Op) {
		return 0
	}
	w := newWord(r.Word)
	if h, ok := netDevice(w.text); ok {
		return pathClasses(w.text) | hostClass([]string{h}, host)
	}
	return pathClasses(w.text) | target(r.Op, w)
}

// target returns the classes of writing to a redirection target.
func target(op syntax.RedirOperator, w word) set {
	switch {
	case (op == syntax.DplOut || op == syntax.DplIn) && fdTarget(w.text):
		return 0
	case op == syntax.RdrIn || op == syntax.DplIn:
		return 0
	case w.lit && slices.Contains(quietTargets, w.text):
		return 0
	}
	return of(Write) | sudoers(w.text)
}

// fdTarget reports a file descriptor duplication or close (">&2", ">&-").
func fdTarget(s string) bool {
	return s == "-" || (s != "" && strings.Trim(s, "0123456789") == "")
}
