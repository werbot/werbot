package mysql

import (
	"strings"

	"github.com/pingcap/tidb/pkg/parser"
)

// For each JOIN the parser walks through the tables joined so far behind it.
// A server takes 61 tables in one join.
const (
	maxJoins = 1000    // JOIN in one statement
	maxSteps = 8 << 20 // the walks of one text, well under a second
)

// dearJoins reports a text with a statement of more than maxJoins JOIN, or
// whose joins may take the parser more than maxSteps. Words and commas are
// counted first, wherever they stand; only past a bound the parser's own lexer
// tells which of them are in strings, names and comments.
func dearJoins(sql string) bool {
	if len(sql) < maxJoins*len("JOIN") {
		return false
	}
	words := strings.Count(strings.ToUpper(sql), "JOIN")
	if words <= maxJoins && words*(words+strings.Count(sql, ",")) <= maxSteps {
		return false
	}
	var c joinCount
	lex := lexer(parser.NewScanner(sql).Lex)
	for tok := lex(); tok != 0 && tok != tokInvalid && !c.dear(); tok = lex() {
		c.add(tok)
	}
	return c.dear()
}

// joinCount counts the JOIN and the tables of the statement a lexer is in, and
// the steps of the statements before it.
type joinCount struct{ joins, tables, steps, last int }

func (c *joinCount) dear() bool { return c.joins > maxJoins || c.steps+c.joins*c.tables > maxSteps }

func (c *joinCount) add(tok int) {
	switch {
	case tok == ';':
		c.steps += c.joins * c.tables
		c.joins, c.tables = 0, 0
	case tok == tokJoin:
		c.joins++
		c.tables++
	case tok == tokStraightJoin, c.last == ',' && !values[tok]:
		c.tables++
	}
	c.last = tok
}

// The parser's codes of its tokens, which it does not export.
var (
	tokJoin, tokStraightJoin = token("JOIN"), token("STRAIGHT_JOIN")
	tokValues, tokSelect     = token("VALUES"), token("SELECT")
	tokAlter, tokCreate      = token("ALTER"), token("CREATE")
	tokStorage               = token("STORAGE")
	// tokInvalid ends the count as it ends the parse: the lexer stays at a byte
	// no token begins with, and makes an error of every ( nested too deep.
	tokInvalid = token("\x00")
	// values are tokens no table begins with: a long IN list is no join.
	values = map[int]bool{token("1"): true, token("1.5"): true, token("'a'"): true, token("?"): true}
)

func token(sql string) int { return lexer(parser.NewScanner(sql).Lex)() }

// lexer calls lex with one value of its type, which has no exported name.
func lexer[T any](lex func(*T) int) func() int {
	v := new(T)
	return func() int { return lex(v) }
}
