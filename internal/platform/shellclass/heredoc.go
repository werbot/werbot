package shellclass

import (
	"cmp"
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// heredoc is a here-document; until is the end of the command or process
// substitution it stands in, 0 without one.
type heredoc struct {
	*syntax.Redirect
	until uint
}

// plainOp is a here-document operator with a stop word that is a plain word,
// quoted whole or by one backslash in front: every shell takes the same text for it.
var plainOp = regexp.MustCompile(`^<<-?[ \t]*(\\?\w[\w.-]*|'\w[\w .-]*'|"\w[\w .-]*")$`)

// goesOn reports a node that opens something and ends it on a later line. The
// nodes that only join others do not count: what they join does. To ask each node
// of a long chain for its end would take quadratic time besides.
func goesOn(n syntax.Node) bool {
	switch n.(type) {
	case nil, *syntax.File, *syntax.Stmt, *syntax.BinaryCmd, *syntax.CallExpr, *syntax.Redirect, *syntax.Word,
		*syntax.TimeClause, *syntax.CoprocClause, *syntax.FuncDecl,
		*syntax.BinaryArithm, *syntax.UnaryArithm, *syntax.BinaryTest, *syntax.UnaryTest:
		return false
	}
	return n.Pos().Line() != n.End().Line()
}

// plainHeredocs reports that every here-document of docs, which stand in the
// order of the text, can be read in one way only. The text of the first one on a
// line starts at the end of that line, so nothing that the line opens may go on
// behind it (long are the candidates), and every shell and the parser end every
// text at the same line (plainText). rest is src without the texts in which
// nothing is expanded.
func plainHeredocs(src string, docs []heredoc, long []span) (rest string, ok bool) {
	slices.SortFunc(long, func(a, b span) int { return cmp.Compare(a.from, b.from) })
	var out strings.Builder
	var line, next, copied uint // the end of the line looked at, where the next text of it starts, how much of src is in out
	for _, d := range docs {
		if op := d.OpPos.Offset(); op >= line {
			if line, ok = plainLine(src, op, long); !ok {
				return "", false
			}
			next = line + 1
		}
		text, quoted, ok := plainText(src, next, d)
		if !ok || d.until > 0 && text.to > d.until { // some shells do not read a text behind its substitution
			return "", false
		}
		if quoted {
			out.WriteString(src[copied:text.from])
			copied = text.to
		}
		next = text.to + 1
	}
	out.WriteString(src[copied:])
	return out.String(), true
}

// plainLine returns the end of the line with the here-document operator at op. It
// reports false when a span of long starts behind op on it.
func plainLine(src string, op uint, long []span) (uint, bool) {
	n := strings.IndexByte(src[op:], '\n')
	if n < 0 {
		return 0, false
	}
	line := op + uint(n)
	i, _ := slices.BinarySearchFunc(long, op, func(s span, op uint) int { return cmp.Compare(s.from, op) })
	return line, i == len(long) || long[i].from > line
}

// plainText returns the text of d with its stop word; it starts at from. quoted
// tells that nothing in it is expanded. ok is false when a shell or the parser
// may end it at another line.
func plainText(src string, from uint, d heredoc) (text span, quoted, ok bool) {
	m := plainOp.FindStringSubmatch(src[d.OpPos.Offset():d.Word.End().Offset()])
	if m == nil {
		return span{}, false, false
	}
	stop := strings.Trim(m[1], `'"\`)
	quoted = stop != m[1]
	body, end, ok := cutAtStop(src[min(from, uint(len(src))):], stop, d.Op == syntax.DashHdoc)
	text = span{from, from + uint(end)}
	return text, quoted, ok && !d.endsEarlier(body, stop, quoted) && d.parsedAs(text, body)
}

// cutAtStop returns what s holds before the first line that is stop, and where that line ends.
func cutAtStop(s, stop string, tabs bool) (body string, end int, ok bool) {
	at := 0
	for l := range strings.Lines(s) {
		line := strings.TrimSuffix(l, "\n")
		if line == stop || tabs && strings.TrimLeft(line, "\t") == stop {
			return s[:at], at + len(line), true
		}
		at += len(l)
	}
	return "", 0, false
}

// parsedAs reports that text is what the parser took for the text of d.
func (d heredoc) parsedAs(text span, body string) bool {
	if d.Hdoc == nil {
		return body == ""
	}
	return spanOf(d.Hdoc) == text
}

// joinLines joins lines as a shell does: an escaped backslash joins nothing.
var joinLines = strings.NewReplacer("\\\\", "\\\\", "\\\n", "")

// endsEarlier reports that a line of body may be the stop word for a shell once
// lines are joined at a backslash; the last one may be joined to the stop word
// itself. With quotes around the stop word only bash 4 joins them, and only in a
// substitution. There bash 4 also takes a line that begins with the stop word.
func (d heredoc) endsEarlier(body, stop string, quoted bool) bool {
	if (!quoted || d.until > 0) && strings.Contains(body, "\\\n") {
		if strings.HasSuffix(body, "\\\n") {
			return true
		}
		body += joinLines.Replace(body)
	}
	return slices.ContainsFunc(strings.Split(body, "\n"), func(line string) bool {
		if d.Op == syntax.DashHdoc {
			line = strings.TrimLeft(line, "\t")
		}
		rest, ok := strings.CutPrefix(line, stop)
		return ok && (rest == "" || d.until > 0)
	})
}
