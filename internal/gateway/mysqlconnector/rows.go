package mysqlconnector

import "github.com/go-mysql-org/go-mysql/mysql"

// maskTextRow is the text-protocol row p with every non-NULL cell passed
// through m and its length re-encoded; nil when p is not a text row.
func maskTextRow(p []byte, m func([]byte) []byte) []byte {
	if len(p) == 0 {
		return nil
	}
	out := make([]byte, 0, len(p)+16)
	for len(p) > 0 {
		if p[0] == 0xfb { // NULL
			out, p = append(out, p[0]), p[1:]
			continue
		}
		cell, rest, ok := lenencBytes(p)
		if !ok {
			return nil
		}
		out = appendLenenc(out, m(cell))
		p = rest
	}
	return out
}

// maskBinaryRow is the binary-protocol row p of columns of types with every
// non-NULL length-encoded value (strings, BLOBs, DECIMAL, JSON, …) passed
// through m; numbers and temporal values pass as they are.
func maskBinaryRow(p []byte, types []byte, m func([]byte) []byte) ([]byte, error) {
	nb := (len(types) + 7 + 2) / 8 // the NULL bitmap of a row starts at bit 2
	if len(p) < 1+nb || p[0] != mysql.OK_HEADER {
		return nil, errMalformed
	}
	out := append(make([]byte, 0, len(p)+16), p[:1+nb]...)
	nulls, rest := p[1:1+nb], p[1+nb:]
	for i, t := range types {
		if nulls[(i+2)/8]&(1<<((i+2)%8)) != 0 {
			continue
		}
		n, w, err := binaryValue(t, rest)
		if err != nil {
			return nil, err
		}
		if w == 0 {
			out = append(out, rest[:n]...)
		} else {
			out = appendLenenc(out, m(rest[w:n]))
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
	switch t {
	case mysql.MYSQL_TYPE_DATE, mysql.MYSQL_TYPE_DATETIME, mysql.MYSQL_TYPE_TIMESTAMP, mysql.MYSQL_TYPE_TIME:
		n, err = temporalLen(t, b)
	case mysql.MYSQL_TYPE_DECIMAL, mysql.MYSQL_TYPE_NEWDECIMAL, mysql.MYSQL_TYPE_VARCHAR, mysql.MYSQL_TYPE_BIT,
		mysql.MYSQL_TYPE_JSON, mysql.MYSQL_TYPE_ENUM, mysql.MYSQL_TYPE_SET, mysql.MYSQL_TYPE_TINY_BLOB,
		mysql.MYSQL_TYPE_MEDIUM_BLOB, mysql.MYSQL_TYPE_LONG_BLOB, mysql.MYSQL_TYPE_BLOB, mysql.MYSQL_TYPE_VAR_STRING,
		mysql.MYSQL_TYPE_STRING, mysql.MYSQL_TYPE_GEOMETRY, mysql.MYSQL_TYPE_VECTOR:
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
