package shellclass

import (
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

var joinedToken = regexp.MustCompile(`[$<>]\\+\n`)

// signs are what the forms that need the syntax tree have: a text with none of them has no such form.
var signs = []string{"#", "`", "<<", "${", "$$(", "&>", "\\\n"}

// ambiguous reports a text of which a shell may read other commands than f,
// the parse of src, holds:
//   - a CR or NUL: the parser skips them or takes them for a blank;
//   - the bytes 1 and 127, which bash uses for marks of its own;
//   - a "$", "<" or ">" joined to the next line, which may go on with the same
//     token, but for the text of a here-document with a quoted stop word;
//   - a comment that ends in a backslash, which the parser joins the next line
//     to, or one that starts inside a word (startsWord);
//   - a here-document that is not plain (plainHeredocs), or one in backquotes or
//     in another here-document, or one whose text comes after the command
//     or process substitution that asks for it: some shells do not read it then;
//   - backquotes with a backquote between them: how deep it stands is a matter of
//     backslashes, which the parser and the shells count differently;
//   - "${ …}" and "${|…}", which only new shells take for a command substitution;
//   - words behind "&>" or "&>>", which are a command of their own for a POSIX shell;
//   - quotes, process substitutions and here-documents inside "${…}" (unsureParam);
//   - "$$" before a brace or parenthesis, which bash takes for "$" and "${" or "$(".
//
// What f holds is still worth its classes and paths; the rest is unknown.
func ambiguous(src string, f *syntax.File) bool {
	if strings.ContainsAny(src, "\r\x00\x01\x7f") {
		return true
	}
	if !slices.ContainsFunc(signs, func(sign string) bool { return strings.Contains(src, sign) }) {
		return false
	}
	u := unsure{src: src}
	syntax.Walk(f, u.visit)
	if u.found {
		return true
	}
	rest, ok := plainHeredocs(src, u.docs, u.long)
	return !ok || joinedToken.MatchString(rest)
}

// unsure looks for the other forms in the syntax tree of src.
type unsure struct {
	src    string
	found  bool
	param  span   // the last ${…} looked at, with all in it
	substs []span // the command and process substitutions seen, the innermost last

	docs []heredoc
	long []span // what goes on over a line end (goesOn)
}

// span is a part of the text.
type span struct{ from, to uint }

func spanOf(n syntax.Node) span { return span{n.Pos().Offset(), n.End().Offset()} }

func (s span) holds(o span) bool { return s.from <= o.from && o.to <= s.to }

func (u *unsure) visit(n syntax.Node) bool {
	u.found = u.found || u.node(n)
	if !u.found && goesOn(n) {
		u.long = append(u.long, spanOf(n))
	}
	return !u.found
}

func (u *unsure) node(n syntax.Node) bool {
	switch n := n.(type) {
	case *syntax.Comment:
		return strings.HasSuffix(n.Text, "\\\n") || !startsWord(u.src[:n.Hash.Offset()])
	case *syntax.CmdSubst, *syntax.ProcSubst:
		return u.subst(n)
	case *syntax.ParamExp:
		return opensAfterPID(u.src, n) || u.newParam(n) && unsureParam(u.src, n)
	case *syntax.Stmt:
		return wordsBehindBoth(n)
	case *syntax.Redirect:
		return isHeredoc(n) && u.heredoc(n)
	}
	return false
}

// wordsBehindBoth reports a word of the command of s behind "&>" or "&>>".
func wordsBehindBoth(s *syntax.Stmt) bool {
	return slices.ContainsFunc(s.Redirs, func(r *syntax.Redirect) bool {
		return (r.Op == syntax.RdrAll || r.Op == syntax.AppAll) && s.Cmd != nil && s.Cmd.End().After(r.OpPos)
	})
}

func isHeredoc(r *syntax.Redirect) bool { return r.Op == syntax.Hdoc || r.Op == syntax.DashHdoc }

func (u *unsure) heredoc(r *syntax.Redirect) bool {
	op := span{r.OpPos.Offset(), r.OpPos.Offset()}
	for len(u.substs) > 0 && !u.substs[len(u.substs)-1].holds(op) {
		u.substs = u.substs[:len(u.substs)-1] // it ended before r
	}
	d := heredoc{Redirect: r}
	if n := len(u.substs); n > 0 {
		d.until = u.substs[n-1].to
	}
	u.docs = append(u.docs, d)
	return r.Hdoc != nil && holdsHeredoc(r.Hdoc)
}

func (u *unsure) subst(n syntax.Node) bool {
	u.substs = append(u.substs, spanOf(n))
	c, ok := n.(*syntax.CmdSubst)
	return ok && (c.TempFile || c.ReplyVar ||
		c.Backquotes && (holdsHeredoc(c) || strings.Contains(u.src[c.Left.Offset()+1:c.Right.Offset()], "`")))
}

// opensAfterPID reports a "$$" with a brace or parenthesis right behind it.
func opensAfterPID(src string, p *syntax.ParamExp) bool {
	rest := src[p.End().Offset():]
	return p.Short && p.Param.Value == "$" && rest != "" && (rest[0] == '{' || rest[0] == '(')
}

// newParam reports that p is no part of the last ${…} looked at, and notes it.
func (u *unsure) newParam(p *syntax.ParamExp) bool {
	if u.param.holds(spanOf(p)) {
		return false
	}
	u.param = spanOf(p)
	return true
}

// startsWord reports that a new word starts after before: only there is "#" a comment.
func startsWord(before string) bool {
	n := len(before)
	return n == 0 || strings.IndexByte(" \t\n;&|(", before[n-1]) >= 0 && !strings.HasSuffix(before[:n-1], "\\")
}

func holdsHeredoc(n syntax.Node) bool {
	found := false
	syntax.Walk(n, func(n syntax.Node) bool {
		if r, ok := n.(*syntax.Redirect); ok {
			found = found || isHeredoc(r)
		}
		return !found
	})
	return found
}

// plainParam is an expansion that cannot move the end of the one around it.
var plainParam = regexp.MustCompile(`\$\{\w+\}`)

// sliceMark is a "${name:" with a character behind it that dash skips: what the
// character opens stays closed there.
var sliceMark = regexp.MustCompile("\\$\\{[^:}]*:[$'\"`\\\\]")

// unsureParam reports a ${…} with a quoted part that holds more than plain text,
// or with a process substitution or a here-document: shells disagree on whether
// they count there, and then on where the ${…} and the text around it end.
func unsureParam(src string, p *syntax.ParamExp) bool {
	text := src[p.Pos().Offset():p.End().Offset()]
	found := strings.Contains(text, "<(") || strings.Contains(text, ">(") || holdsHeredoc(p) ||
		strings.ContainsAny(text, ";&|\n") && sliceMark.MatchString(text)
	syntax.Walk(p, func(n syntax.Node) bool {
		switch n.(type) {
		case *syntax.SglQuoted, *syntax.DblQuoted:
			inner := src[n.Pos().Offset()+1 : n.End().Offset()-1]
			found = found || strings.ContainsAny(plainParam.ReplaceAllString(inner, ""), "}'\"`\\\n;&|<>(")
		}
		return !found
	})
	return found
}
