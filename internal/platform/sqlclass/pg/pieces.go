package pg

import (
	"slices"
	"sort"

	pgq "github.com/pganalyze/pg_query_go/v6"

	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// maxCopied bounds the pieces of one text together: each has its own copy of
// the head and the tail, and both may be long.
const maxCopied = 4 << 20

// tokens is a part of the tokens of a text, without the comments between them.
type tokens []*pgq.ScanToken

func (t tokens) start() int { return int(t[0].GetStart()) }
func (t tokens) end() int   { return int(t[len(t)-1].GetEnd()) }

// pieces splits sql, one INSERT with several rows, between its rows: every
// piece is the head of sql, some of its rows and its tail, and has at most
// the price limit. A list of rows is a repetition in the grammar, so sql is
// valid when every piece is, and its tree has the nodes of theirs, no others.
// Another text, a row that is over limit alone, or a head too long to copy for
// every piece gives none.
func pieces(sql string, all []*pgq.ScanToken, limit int) []string {
	rows := valueRows(all)
	if len(rows) < 2 {
		return nil
	}
	from, to := rows[0].start(), rows[len(rows)-1].end()
	head, foot := sql[:from], sql[to:]
	var frame meter
	frame.add(between(all, 0, from))
	frame.add(between(all, to, len(sql)))
	lex := scanPrice(head) + scanPrice(foot)

	var out []string
	var m meter // of the rows of the piece, with all that stands between them
	price, first, copied := lex, 0, 0
	for i := 0; i < len(rows); {
		start, begin, end := rows[first].start(), rows[i].start(), rows[i].end()
		if i > first {
			begin = rows[i-1].end()
		}
		next := m
		next.add(between(all, begin, end))
		p, size := price+scanPrice(sql[begin:end]), len(head)+end-start+len(foot)
		switch {
		case p+frame.price(size)+next.price(size) <= limit:
			m, price = next, p
			i++
		case i == first:
			return nil
		default:
			out = append(out, head+sql[start:begin]+foot)
			if copied += len(out[len(out)-1]); copied > maxCopied {
				return nil
			}
			m, price, first = meter{}, lex, i
		}
	}
	return append(out, head+sql[rows[first].start():to]+foot)
}

// between are the tokens of all that begin at from or later, before to.
func between(all tokens, from, to int) tokens {
	i := sort.Search(len(all), func(i int) bool { return int(all[i].GetStart()) >= from })
	n := sort.Search(len(all)-i, func(n int) bool { return int(all[i+n].GetStart()) >= to })
	return all[i : i+n]
}

// valueRows are the rows of the INSERT that all is. A text that is more or
// other than one "INSERT INTO … VALUES (…), (…)" with an ON CONFLICT or a
// RETURNING has none.
func valueRows(all tokens) (rows []tokens) {
	all = slices.DeleteFunc(slices.Clone(all), isComment)
	i := listStart(all)
	if i < 0 {
		return nil
	}
	for i < len(all) && all[i].GetToken() == pgq.Token_ASCII_40 {
		n := closing(all[i:])
		if n < 0 {
			return nil
		}
		rows = append(rows, all[i:i+n])
		if i += n; i == len(all) || all[i].GetToken() != pgq.Token_ASCII_44 {
			break
		}
		i++
	}
	if !insertTail(all[i:]) {
		return nil
	}
	return rows
}

func isComment(t *pgq.ScanToken) bool {
	return t.GetToken() == pgq.Token_SQL_COMMENT || t.GetToken() == pgq.Token_C_COMMENT
}

// listStart is the place behind the VALUES of the INSERT that all begins
// with, -1 when its rows come from something else.
func listStart(all tokens) int {
	if len(all) == 0 || all[0].GetToken() != pgq.Token_INSERT {
		return -1
	}
	i := slices.IndexFunc(all, func(t *pgq.ScanToken) bool {
		return slices.Contains([]pgq.Token{pgq.Token_VALUES, pgq.Token_SELECT, pgq.Token_TABLE, pgq.Token_WITH}, t.GetToken())
	})
	if i < 0 || all[i].GetToken() != pgq.Token_VALUES {
		return -1
	}
	return i + 1
}

// closing is the length of the bracket all begins with, -1 when it stays open.
func closing(all tokens) int {
	open := 0
	for i, t := range all {
		if open += bracket(t); open == 0 {
			return i + 1
		}
	}
	return -1
}

// insertTail reports whether tail can follow the rows of one INSERT: nothing,
// ON CONFLICT or RETURNING, and no further statement.
func insertTail(tail tokens) bool {
	if i := slices.IndexFunc(tail, func(t *pgq.ScanToken) bool { return t.GetToken() == pgq.Token_ASCII_59 }); i >= 0 && i != len(tail)-1 {
		return false
	}
	return len(tail) == 0 || slices.Contains([]pgq.Token{pgq.Token_ON, pgq.Token_RETURNING, pgq.Token_ASCII_59}, tail[0].GetToken())
}

// union is the classification of an INSERT whose pieces are classified as rs.
func union(rs []sqlclass.Result) sqlclass.Result {
	out := sqlclass.Result{Statements: 1}
	for _, r := range rs {
		out.Classes = append(out.Classes, r.Classes...)
		out.Tables = append(out.Tables, r.Tables...)
		out.WriteTables = append(out.WriteTables, r.WriteTables...)
	}
	out.Classes = sqlclass.Merge(out.Classes, nil)
	out.Tables, out.WriteTables = sqlclass.SortedUnique(out.Tables), sqlclass.SortedUnique(out.WriteTables)
	return out
}
