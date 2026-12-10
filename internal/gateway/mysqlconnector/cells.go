package mysqlconnector

import (
	"bytes"
	"encoding/binary"
	"math"
	"strconv"

	"github.com/go-mysql-org/go-mysql/mysql"
)

// cells is the cellFunc of the rows of columns cols in the text or the
// binary protocol: each value masked as in stage 19 (every text value,
// every length-encoded binary one), then passed through the session's
// filter (Ruling C12): the resource secret never reaches a filter.
func (l *limiter) cells(cols []field, binary bool) cellFunc {
	return func(i int, v []byte) ([]byte, bool, error) {
		var c field // an unknown column: not text, NULL when changed
		if i < len(cols) {
			c = cols[i]
		}
		if l.mask != nil && (!binary || lenencType(c.typ)) {
			v = l.mask(v)
		}
		if l.filter == nil {
			return v, false, nil
		}
		return l.filterCell(c, binary, v)
	}
}

// filterCell passes the value v of column c through the filter: a JSON
// value as a document, a text value as a cell, each coming back as the
// filter returns it; a binary number as its decimal text, any other value
// as its bytes, and either is NULL when the filter changed it (Rulings C12,
// T3-b).
func (l *limiter) filterCell(c field, binary bool, v []byte) ([]byte, bool, error) {
	switch {
	case c.typ == mysql.MYSQL_TYPE_JSON:
		out, err := l.filter.JSON(v)
		return out, false, err
	case textType(c.typ):
		out, err := l.filter.Cell(c.name, v)
		return out, false, err
	}
	in := v
	if binary {
		in = numberText(c, v)
	}
	out, err := l.filter.Cell(c.name, in)
	return v, !bytes.Equal(out, in), err
}

// texts passes a reply text (the database's ERR message) through the mask,
// then the filter (column "").
func (l *limiter) texts(b []byte) ([]byte, error) {
	if l.mask != nil {
		b = l.mask(b)
	}
	if l.filter == nil {
		return b, nil
	}
	return l.filter.Cell("", b)
}

// textFn is texts when the session masks or filters; nil otherwise.
func (l *limiter) textFn() func([]byte) ([]byte, error) {
	if l == nil || (l.mask == nil && l.filter == nil) {
		return nil
	}
	return l.texts
}

// textType reports whether values of type t are text: strings, BLOBs, JSON,
// ENUM and SET.
func textType(t byte) bool {
	switch t {
	case mysql.MYSQL_TYPE_VARCHAR, mysql.MYSQL_TYPE_VAR_STRING, mysql.MYSQL_TYPE_STRING, mysql.MYSQL_TYPE_TINY_BLOB,
		mysql.MYSQL_TYPE_MEDIUM_BLOB, mysql.MYSQL_TYPE_LONG_BLOB, mysql.MYSQL_TYPE_BLOB, mysql.MYSQL_TYPE_JSON,
		mysql.MYSQL_TYPE_ENUM, mysql.MYSQL_TYPE_SET:
		return true
	}
	return false
}

// numberText is the decimal text of the binary integer or float v of
// column c (its width checked by binaryValue); any other value as it is.
func numberText(c field, v []byte) []byte {
	le := binary.LittleEndian
	switch c.typ {
	case mysql.MYSQL_TYPE_FLOAT:
		return strconv.AppendFloat(nil, float64(math.Float32frombits(le.Uint32(v))), 'f', -1, 32)
	case mysql.MYSQL_TYPE_DOUBLE:
		return strconv.AppendFloat(nil, math.Float64frombits(le.Uint64(v)), 'f', -1, 64)
	case mysql.MYSQL_TYPE_TINY, mysql.MYSQL_TYPE_SHORT, mysql.MYSQL_TYPE_YEAR, mysql.MYSQL_TYPE_INT24,
		mysql.MYSQL_TYPE_LONG, mysql.MYSQL_TYPE_LONGLONG:
		return intText(v, c.unsigned)
	}
	return v
}

// intText is the decimal text of the little-endian integer v of 1, 2, 4 or
// 8 bytes, signed or not.
func intText(v []byte, unsigned bool) []byte {
	var u uint64
	for i := len(v) - 1; i >= 0; i-- {
		u = u<<8 | uint64(v[i])
	}
	if unsigned {
		return strconv.AppendUint(nil, u, 10)
	}
	shift := 64 - 8*len(v)
	return strconv.AppendInt(nil, int64(u<<shift)>>shift, 10) //nolint:gosec // sign extension of a wire integer
}
