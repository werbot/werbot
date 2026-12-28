package pg

import (
	"errors"
	"strings"

	pgq "github.com/pganalyze/pg_query_go/v6"
)

var (
	errNoRow = errors.New("the scan cannot be cut behind a row")
	errBusy  = errors.New("no result for now")
)

// rowTries is how many ends the scan tries for one part: an end inside quotes
// gives no tokens.
const rowTries = 4

// scanRows returns the tokens of the text: the fast form scans it in parts of
// about size bytes and at most the price limit, each on a turn of its own. A
// part ends behind the last comma its tokens show between two rows, and the
// next begins there: what is behind that comma may go on past the part and is
// scanned again. No token begins with a comma but the comma itself, and the
// scanner keeps nothing from one token to the next, so the tokens are those of
// the whole.
func (j job) scanRows(size, limit int) (all []*pgq.ScanToken, err error) {
	for start := 0; start < len(j.sql); {
		part, end, err := j.scanPart(j.sql[start:], size, limit)
		if err != nil {
			return nil, err
		}
		for _, t := range part {
			t.Start += int32(start)
			t.End += int32(start)
		}
		all = append(all, part...)
		start += end
	}
	return all, nil
}

// scanPart scans the first rows of sql, about size bytes and at most limit,
// and returns where they end.
func (j job) scanPart(sql string, size, limit int) (part tokens, end int, err error) {
	n := min(size, len(sql))
	for p := scanPrice(sql[:n]); p > limit; p = scanPrice(sql[:n]) {
		n = int(int64(n) * int64(limit) / int64(p))
	}
	for range rowTries {
		if n < len(sql) {
			n = maybeRow(sql[:n])
		}
		if n <= 0 {
			break
		}
		if !turns.run(j.wait, j.person, func() { part, err = j.e.tokens(sql[:n]) }) {
			return nil, 0, errBusy
		}
		if n == len(sql) || errors.Is(err, errBusy) {
			return part, n, err
		}
		if rows := lastRow(part); err == nil && rows > 0 {
			return part[:rows], part[:rows].end(), nil
		}
		n--
	}
	return nil, 0, errNoRow
}

// lastRow is how many tokens of all, up to the last comma outside of any
// bracket, are complete rows.
func lastRow(all tokens) (n int) {
	open := 0
	for i, t := range all {
		if open += bracket(t); open == 0 && t.GetToken() == pgq.Token_ASCII_44 {
			n = i + 1
		}
	}
	return n
}

// maybeRow is the place behind the last comma of sql that looks like one
// between two rows, 0 without one. It is a guess: only the tokens know.
func maybeRow(sql string) int {
	const space = " \t\r\n"
	for i := strings.LastIndexByte(sql, '('); i >= 0; i = strings.LastIndexByte(sql[:i], '(') {
		before := strings.TrimRight(sql[:i], space)
		if row, ok := strings.CutSuffix(before, ","); ok && strings.HasSuffix(strings.TrimRight(row, space), ")") {
			return len(before)
		}
	}
	return 0
}
