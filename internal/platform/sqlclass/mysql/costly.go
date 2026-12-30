package mysql

import (
	"reflect"
	"strings"

	"github.com/pingcap/tidb/pkg/parser"
)

const (
	// maxCopied is how many bytes the parser may copy for strings side by side,
	// 'a' 'b': for each it copies all before it once more.
	maxCopied = 1 << 30
	// maxNested bounds the brackets of the optimizer hints, each times the length
	// of its hint: the parser copies the tables of LEADING at every level.
	maxNested = 2 << 20
)

// costlyForm reports a text the parser takes far more time or memory for than
// its length lets expect: many strings side by side, long hints with many
// brackets, and two statements at any length. SET CONFIG is of TiDB alone, and
// of CREATE and ALTER RESOURCE GROUP the parser knows only the options of TiDB:
// both are opaque either way. The lexer runs only when a look at the bytes does
// not rule all of them out.
func costlyForm(sql string) bool {
	most, hints, upper := maxCopied/max(1, len(sql)), strings.Contains(sql, "/*+"), strings.ToUpper(sql)
	if beside(sql) < most && !hints && !strings.Contains(upper, "CONFIG") && !strings.Contains(upper, "RESOURCE") {
		return false
	}
	c := formCount{most: most}
	lex, text := lexerWithText(parser.NewScanner(sql).Lex)
	for tok := lex(); tok != 0 && tok != tokInvalid; tok = lex() {
		if hints && tok != tokString {
			c.addHint(text())
		}
		if c.add(tok) {
			return true
		}
	}
	return false
}

// formCount counts the strings side by side, of which there may be most, and
// the brackets of the hints; first and second are the two tokens before.
type formCount struct{ most, run, nested, first, second int }

func (c *formCount) addHint(text string) {
	if strings.HasPrefix(text, "/*+") {
		c.nested += strings.Count(text, "(") * len(text)
	}
}

// add reports whether the text is costly up to tok.
func (c *formCount) add(tok int) bool {
	if c.run++; tok != tokString {
		c.run = 0
	}
	config := c.first == tokSet && c.second == tokConfig && !assigns[tok] // else a column of an UPDATE
	group := changes[c.first] && c.second == tokResource && tok == tokGroup
	c.first, c.second = c.second, tok
	return c.run > c.most || c.nested > maxNested || config || group
}

// beside counts the quotes another string may follow: a blank, a comment or a
// quote is behind them, where rows have a comma or a bracket.
func beside(sql string) (n int) {
	for i := 1; i < len(sql); i++ {
		if (sql[i-1] == '\'' || sql[i-1] == '"') && strings.IndexByte("'\"/-#* \t\n\v\f\r\x85\xa0", sql[i]) >= 0 {
			n++
		}
	}
	return n
}

// lexerWithText is lexer with the text of the last token, which has no
// exported name either.
func lexerWithText[T any](lex func(*T) int) (next func() int, text func() string) {
	v := new(T)
	return func() int { return lex(v) }, func() string { return reflect.ValueOf(v).Elem().FieldByName("ident").String() }
}

var (
	tokString, tokSet, tokConfig = token("'a'"), token("SET"), token("CONFIG")
	tokResource, tokGroup        = token("RESOURCE"), token("GROUP")
	changes                      = map[int]bool{token("CREATE"): true, token("ALTER"): true}
	assigns                      = map[int]bool{token("="): true, token(":="): true, token("."): true}
)
