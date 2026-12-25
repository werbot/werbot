package sitequery

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/werbot/werbot/internal/connector/site/presets"
	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// MaxText is the longest operation text that is not opaque.
const MaxText = sqlclass.MaxText

// Classifier classifies operation texts by the path rules of one preset. It
// is safe for concurrent use.
type Classifier struct{ rules []rule }

// rule is a compiled presets.Rule.
type rule struct {
	methods []string // empty is any
	path    *regexp.Regexp
	field   string
	values  []string
	result  sqlclass.Result
}

func (r rule) matches(method, path string) bool {
	return (len(r.methods) == 0 || slices.Contains(r.methods, method)) && r.path.MatchString(path)
}

// New compiles the rules; they apply in their order.
func New(rules []presets.Rule) (*Classifier, error) {
	c := &Classifier{rules: make([]rule, len(rules))}
	for i, r := range rules {
		re, err := compileGlob(r.Glob, shellclass.Class(r.Class) == shellclass.Read)
		if err != nil || !shellclass.Valid(shellclass.Class(r.Class)) {
			return nil, fmt.Errorf("sitequery: invalid rule %d: %q %q", i, r.Glob, r.Class)
		}
		c.rules[i] = rule{
			methods: r.Methods, path: re, field: r.JSONField, values: r.Values,
			result: results[shellclass.Class(r.Class)],
		}
	}
	return c, nil
}

// results are shared by all classifications, so Classify does not allocate;
// callers of sqlclass.Result do not modify its slices.
var results = func() map[shellclass.Class]sqlclass.Result {
	m := map[shellclass.Class]sqlclass.Result{}
	for _, c := range shellclass.Classes() {
		m[c] = sqlclass.Result{Classes: []shellclass.Class{c}, Statements: 1}
	}
	return m
}()

// Classify is the class of an operation text: that of the first rule that
// matches, else read for GET, HEAD and OPTIONS and write for the rest and for
// a WebSocket. The options are not used: the rules are those of New.
func (c *Classifier) Classify(text string, _ sqlclass.Options) sqlclass.Result {
	op, ok := parse(text)
	// Some applications drop what follows ";" in a path, so the rules cannot
	// tell which page such a path is.
	if !ok || len(c.rules) > 0 && strings.Contains(op.path, ";") {
		return results[shellclass.Opaque]
	}
	for _, r := range c.rules {
		if !r.matches(op.method, op.path) {
			continue
		}
		switch {
		case r.field == "":
			return r.result
		case op.field != r.field || !op.parsed:
			return results[shellclass.Opaque]
		case slices.ContainsFunc(r.values, func(v string) bool { return strings.EqualFold(v, op.value) }):
			return r.result
		}
	}
	return results[op.unmatched()]
}

// unmatched is the class of an operation no rule matches.
func (op operation) unmatched() shellclass.Class {
	switch {
	case op.websocket:
		return shellclass.Write
	case op.method == "GET" || op.method == "HEAD" || op.method == "OPTIONS":
		return shellclass.Read
	}
	return shellclass.Write
}

// BodyField is the body field the text of a request needs: that of the first
// rule with a field that matches method and the canonical path; "" is none.
func (c *Classifier) BodyField(method, path string) string {
	for _, r := range c.rules {
		if r.field != "" && r.matches(method, path) {
			return r.field
		}
	}
	return ""
}

// operation is a parsed operation text.
type operation struct {
	method, path string
	websocket    bool
	field, value string // the body token
	parsed       bool   // the body token has a value
}

// parse reads an operation text; false for one it cannot read. It does not
// check that the text is in the one form Text writes (the order of the query
// keys and of the tokens, a repeated "websocket"): the gateway classifies what
// Text built. A method in lower case is not understood: the rules name methods
// in upper case and an application may not tell them apart.
func parse(text string) (op operation, ok bool) {
	if len(text) > MaxText || strings.ContainsAny(text, "\r\n") {
		return op, false
	}
	method, rest, _ := strings.Cut(text, " ")
	rest, tokens, more := strings.Cut(rest, " ")
	path, query, _ := strings.Cut(rest, "?")
	path, err := url.PathUnescape(path)
	if err != nil || !upper(method) || !strings.HasPrefix(path, "/") || !readable(query) {
		return op, false
	}
	op.method, op.path = method, path
	if more {
		for token := range strings.SplitSeq(tokens, " ") {
			if !op.add(token) {
				return op, false
			}
		}
	}
	return op, true
}

// upper reports a method that is there and in upper case.
func upper(method string) bool { return method != "" && method == strings.ToUpper(method) }

// readable reports whether a query parses; it allocates only for an escaped one.
func readable(query string) bool {
	_, err := url.QueryUnescape(query)
	return err == nil && !strings.Contains(query, ";")
}

// add reads one token after the path; false for an unknown one, "query!<raw>"
// included, and for a second body token.
func (op *operation) add(token string) bool {
	if token == "websocket" {
		op.websocket = true
		return true
	}
	body, ok := strings.CutPrefix(token, "body:")
	if !ok || op.field != "" {
		return false
	}
	field, value, parsed := strings.Cut(body, "=")
	if !parsed {
		field, ok = strings.CutSuffix(body, "!")
		op.field = field
		return ok && field != ""
	}
	value, err := url.QueryUnescape(value)
	op.field, op.value, op.parsed = field, value, true
	return err == nil && field != ""
}
