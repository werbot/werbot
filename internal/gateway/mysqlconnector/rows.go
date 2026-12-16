package mysqlconnector

import "github.com/go-mysql-org/go-mysql/mysql"

// cellFunc is the value v of column i of a row as the client gets it, or
// null: the client gets NULL. v is a length-encoded value's bytes, or the
// raw bytes of a binary number or temporal value (whose out is ignored: it
// passes as it is unless null).
type cellFunc func(i int, v []byte) (out []byte, null bool, err error)

// maskTextRow is the text-protocol row p with every non-NULL cell passed
// through m and its length re-encoded, in dst's memory (dst[:0] grown);
// errMalformed when p is not a text row, an error of m is the error.
func maskTextRow(dst, p []byte, m cellFunc) ([]byte, error) {
	if len(p) == 0 {
		return nil, errMalformed
	}
	out := dst[:0]
	for i := 0; len(p) > 0; i++ {
		if p[0] == 0xfb { // NULL
			out, p = append(out, p[0]), p[1:]
			continue
		}
		cell, rest, ok := lenencBytes(p)
		if !ok {
			return nil, errMalformed
		}
		v, null, err := m(i, cell)
		switch {
		case err != nil:
			return nil, err
		case null:
			out = append(out, 0xfb)
		default:
			out = appendLenenc(out, v)
		}
		p = rest
	}
	return out, nil
}

// maskBinaryRow is the binary-protocol row p of columns cols with every
// non-NULL value passed through m: a length-encoded value (strings, BLOBs,
// DECIMAL, JSON, …) as m returns it, a number or temporal value as it is;
// a value m makes null is set in the NULL bitmap and dropped. The row is
// in dst's memory (dst[:0] grown).
func maskBinaryRow(dst, p []byte, cols []field, m cellFunc) ([]byte, error) {
	nb := (len(cols) + 7 + 2) / 8 // the NULL bitmap of a row starts at bit 2
	if len(p) < 1+nb || p[0] != mysql.OK_HEADER {
		return nil, errMalformed
	}
	out := dst[:0]
	out = append(out, p[:1+nb]...)
	nulls, rest := p[1:1+nb], p[1+nb:]
	for i, c := range cols {
		byt, bit := (i+2)/8, byte(1)<<((i+2)%8)
		if nulls[byt]&bit != 0 {
			continue
		}
		n, w, err := binaryValue(c.typ, rest)
		if err != nil {
			return nil, err
		}
		v, null, err := m(i, rest[w:n])
		switch {
		case err != nil:
			return nil, err
		case null:
			out[1+byt] |= bit
		case w == 0:
			out = append(out, rest[:n]...)
		default:
			out = appendLenenc(out, v)
		}
		rest = rest[n:]
	}
	if len(rest) != 0 {
		return nil, errMalformed
	}
	return out, nil
}

func appendLenenc(b, s []byte) []byte {
	return append(mysql.AppendLengthEncodedInteger(b, uint64(len(s))), s...)
}

// binaryValue is the length of the binary-protocol value of type t at the
// start of b and, for a length-encoded value, the width of its length (0
// for numbers and temporal values). Types the protocol does not send
// (binlog-only ones, unknown ones) are errMalformed.
func binaryValue(t byte, b []byte) (n, w int, err error) {
	switch {
	case t == mysql.MYSQL_TYPE_DATE, t == mysql.MYSQL_TYPE_DATETIME, t == mysql.MYSQL_TYPE_TIMESTAMP, t == mysql.MYSQL_TYPE_TIME:
		n, err = temporalLen(t, b)
	case lenencType(t):
		v, w, ok := lenenc(b)
		if !ok || v > uint64(len(b[w:])) {
			return 0, 0, errMalformed
		}
		return w + len(b[w:][:v]), w, nil
	default:
		n, err = fixedLen(t)
	}
	if err == nil && n > len(b) {
		err = errMalformed
	}
	return n, 0, err
}

// lenencType reports whether a binary-protocol value of type t is
// length-encoded.
func lenencType(t byte) bool {
	switch t {
	case mysql.MYSQL_TYPE_DECIMAL, mysql.MYSQL_TYPE_NEWDECIMAL, mysql.MYSQL_TYPE_BIT, mysql.MYSQL_TYPE_GEOMETRY,
		mysql.MYSQL_TYPE_VECTOR:
		return true
	}
	return textType(t)
}

// fixedLen is the width of a number of type t.
func fixedLen(t byte) (int, error) {
	switch t {
	case mysql.MYSQL_TYPE_NULL:
		return 0, nil
	case mysql.MYSQL_TYPE_TINY:
		return 1, nil
	case mysql.MYSQL_TYPE_SHORT, mysql.MYSQL_TYPE_YEAR:
		return 2, nil
	case mysql.MYSQL_TYPE_LONG, mysql.MYSQL_TYPE_INT24, mysql.MYSQL_TYPE_FLOAT:
		return 4, nil
	case mysql.MYSQL_TYPE_LONGLONG, mysql.MYSQL_TYPE_DOUBLE:
		return 8, nil
	}
	return 0, errMalformed
}

// temporalLen is the length of a temporal value: one length byte, then 0,
// 4, 7 or 11 bytes of a date (0, 8 or 12 of a TIME).
func temporalLen(t byte, b []byte) (int, error) {
	if len(b) == 0 {
		return 0, errMalformed
	}
	l := b[0]
	ok := l == 0 || l == 4 || l == 7 || l == 11
	if t == mysql.MYSQL_TYPE_TIME {
		ok = l == 0 || l == 8 || l == 12
	}
	if !ok {
		return 0, errMalformed
	}
	return 1 + int(l), nil
}
