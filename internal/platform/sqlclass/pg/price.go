package pg

import (
	"strings"

	pgq "github.com/pganalyze/pg_query_go/v6"
)

// The highest prices, in nanoseconds of an idle server, of a text the fast
// form of the parser gets: of its scan, and of scan and parse together. The
// whole process may have to wait for the fast form. A price only errs
// upwards: too high it costs the text time in the other form, no more.
const (
	maxScanPrice = 15_000_000
	maxPrice     = 35_000_000
)

// piecePrice is the highest price of a part of an INSERT, in the scan and in the
// parse. Many of them follow each other, so each is shorter than a text alone.
const piecePrice = 12_000_000

// What the parts of a text cost at most, measured, in nanoseconds.
const (
	priceByte   = 40     // a byte: the scan reads it twice, the parse once
	priceRescan = 14     // a byte of an operator run the scanner reads again
	priceLex    = 400    // a token in the scan
	priceNest   = 0.7    // a byte of the text for every level it may be nested
	priceConst  = 3500   // a constant, comma, bracket, dot or semicolon in the tree
	priceName   = 13_000 // a name, or a keyword that may be one
	priceType   = 24_500 // a keyword of a type or a function: up to eight nodes
	priceWord   = 8500   // a reserved keyword or an operator
)

// scanPrice bounds the price of the scan of sql: its bytes, the places where
// a token may start, and the runs of operator characters, which the scanner
// reads again from every comment opening and sign in them. It does not follow
// quotes and comments: what stands in them costs as if it stood outside.
func scanPrice(sql string) int {
	price := len(sql) * priceByte
	for i := 0; i < len(sql); {
		start := i
		switch c := sql[i]; {
		case spaceByte(c):
			i++
			continue
		case operatorByte(c):
			i = runEnd(sql, i, operatorByte)
			run := sql[start:i]
			again := strings.Count(run, "/*") + strings.Count(run, "+") + strings.Count(run, "-")
			price += len(run) * (priceLex + again*priceRescan)
			continue
		case wordByte(c):
			i = runEnd(sql, i, wordByte)
		default:
			i++
		}
		price += priceLex
	}
	return price
}

// runEnd is the end of the run of bytes of a kind that starts at i.
func runEnd(sql string, i int, kind func(byte) bool) int {
	for i < len(sql) && kind(sql[i]) {
		i++
	}
	return i
}

func spaceByte(c byte) bool { return c == ' ' || '\t' <= c && c <= '\r' }

func operatorByte(c byte) bool { return strings.IndexByte("+-*/<>=~!@#%^&|`?", c) >= 0 }

func wordByte(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '_' || c >= 0x80
}

// treePrice bounds the price of the parse of a text of size bytes.
func treePrice(tokens []*pgq.ScanToken, size int) int {
	var m meter
	m.add(tokens)
	return m.price(size)
}

// meter sums up what the price of a parse depends on: every token by its
// kind, and how deep the text may be nested (operators, brackets, dots of a
// name).
type meter struct {
	sum, operators, open, deepest, dots, longest int
	last                                         pgq.Token
}

func (m *meter) add(tokens []*pgq.ScanToken) {
	for _, t := range tokens {
		m.open += bracket(t)
		m.deepest = max(m.deepest, m.open)
		switch t.GetToken() {
		case pgq.Token_ASCII_46: // .
			m.dots++
			m.longest = max(m.longest, m.dots)
		case pgq.Token_ASCII_44, pgq.Token_ASCII_59: // , ;
			m.dots = 0
		}
		m.sum += tokenPrice(t, m.last)
		if counted(t) || t.GetToken() == pgq.Token_AT {
			m.operators++
		}
		m.last = t.GetToken()
	}
}

// price is the price of the parse of a text of size bytes with the tokens of
// m: the parser copies what is inside a level again for it.
func (m *meter) price(size int) int {
	return m.sum + int(float64((m.operators+m.deepest+m.longest)*size)*priceNest)
}

// bracket is 1 for a token that opens a bracket, -1 for one that closes it.
func bracket(t *pgq.ScanToken) int {
	switch t.GetToken() {
	case pgq.Token_ASCII_40, pgq.Token_ASCII_91: // ( [
		return 1
	case pgq.Token_ASCII_41, pgq.Token_ASCII_93: // ) ]
		return -1
	}
	return 0
}

// tokenPrice is the price of t after a token last.
func tokenPrice(t *pgq.ScanToken, last pgq.Token) int {
	if last == pgq.Token_ASCII_46 {
		return priceConst // the next part of a name adds only a string
	}
	switch t.GetKeywordKind() {
	case pgq.KeywordKind_COL_NAME_KEYWORD:
		return priceType
	case pgq.KeywordKind_UNRESERVED_KEYWORD, pgq.KeywordKind_TYPE_FUNC_NAME_KEYWORD:
		return priceName
	case pgq.KeywordKind_RESERVED_KEYWORD:
		return priceWord
	}
	switch {
	case t.GetToken() == pgq.Token_IDENT || t.GetToken() == pgq.Token_UIDENT,
		constant[t.GetToken()] && constant[last]: // an option without a comma, as in DO '' ''
		return priceName
	case uncounted[t.GetToken()]:
		return priceConst
	}
	return priceWord
}

var constant = map[pgq.Token]bool{
	pgq.Token_ICONST: true, pgq.Token_FCONST: true, pgq.Token_SCONST: true, pgq.Token_USCONST: true,
	pgq.Token_BCONST: true, pgq.Token_XCONST: true, pgq.Token_PARAM: true,
}
