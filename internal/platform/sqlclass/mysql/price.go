package mysql

import (
	"strings"

	"github.com/pingcap/tidb/pkg/parser"
)

const (
	// maxPrice is the most a text may cost to be light: the slowest one found
	// takes the parser 55 ms and 30 MiB. 1 MiB of ordinary rows costs about
	// 150,000. 1 MiB of commas takes half a second and 320 MiB, with joins a
	// second.
	maxPrice = 180_000
	// mostPrice is the most a text may cost to be parsed at all: up to it no text
	// found takes over 173 MiB, past it up to 370. Rows of one digit up to 1 MiB
	// stay under it.
	mostPrice = 1_100_000
	// stepPrice is how many steps of the joins of a text cost as much as a
	// value in a row.
	stepPrice = 6
	// sidePrice is the price of a string beside another one: the parser copies
	// all strings before it.
	sidePrice = 2000
	// hintPrice is the price of a byte of an optimizer hint: the lexer makes
	// one token of the whole, which a parser of its own reads.
	hintPrice = 2
	// commentPrice is the price of a mark of a comment, for the stack.
	commentPrice = 4
	// optionPrice is the price of a word or value of an option of a table: the
	// parser keeps a warning of 2 to 5 KiB for each one it ignores.
	optionPrice = 20
)

// within reports a text of a price of at most most.
func within(sql string, most int) (ok bool) {
	defer func() { // the lexer panics as in parse
		if recover() != nil {
			ok = false
		}
	}()
	p := price{tokens: hintPrice*hintBytes(sql) + commentPrice*comments(sql)}
	lex := lexer(parser.NewScanner(sql).Lex)
	for p.total() <= most { // before the lexer goes through the first comments
		tok := lex()
		if tok == 0 || tok == tokInvalid {
			return true
		}
		p.add(tok)
	}
	return false
}

// price is what the tokens of a text cost the parser in time and memory.
type price struct {
	joinCount
	tokens int
	sides  int  // values beside another one: they take time, no memory
	depth  int  // open brackets
	define bool // in a CREATE or ALTER: what is outside of brackets there are options
	rows   bool // behind VALUES: the parser makes less of a value there than of a column
}

// total counts values side by side up to maxPrice only: costlyForm bounds them.
func (p *price) total() int {
	return p.tokens + min(p.sides*sidePrice, maxPrice) + (p.steps+p.joins*p.tables)/stepPrice
}

func (p *price) add(tok int) {
	switch {
	case tok == '(':
		p.tokens++
		p.depth++
	case tok == ')':
		p.tokens++
		p.depth--
	case tok == ',':
		p.tokens++
	case values[tok] && values[p.last]:
		p.sides++
	case p.define && p.depth == 0, tok == tokStorage: // STORAGE is also an option of a column
		p.tokens += optionPrice
	case !values[tok]:
		p.tokens += 3
	case p.rows:
		p.tokens++
	default:
		p.tokens += 2
	}
	p.define = tok == tokAlter || tok == tokCreate || p.define && tok != ';'
	p.rows = tok == tokValues && !p.define || p.rows && tok != tokSelect
	p.joinCount.add(tok)
}

// hintBytes is the length of the comments in sql that may be optimizer hints.
func hintBytes(sql string) (n int) {
	for {
		_, rest, ok := strings.Cut(sql, "/*+")
		if !ok {
			return n
		}
		var hint string
		hint, sql, _ = strings.Cut(rest, "*/")
		n += len("/*+*/") + len(hint)
	}
}

// comments counts the marks the lexer calls itself for, also those in strings.
// A comment that begins with # or -- goes to the end of its line.
func comments(sql string) int {
	lines := min(strings.Count(sql, "#")+strings.Count(sql, "--"), strings.Count(sql, "\n")+1)
	return strings.Count(sql, "/*") + strings.Count(sql, "*/") + lines
}
