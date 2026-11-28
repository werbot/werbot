package mysqlconnector

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-mysql-org/go-mysql/mysql"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// paramCap is the most of one value a display copies: a longer value is past
// dbproxy.MaxLogParams on its own, so LogParams cuts it anyway.
const paramCap = dbproxy.MaxLogParams + 1

// executeOp is the op of a COM_STMT_EXECUTE of statement id (text, in
// database db) whose parameter part, past stmt_id, flags and iteration
// count, is p, with n parameters (decodeParams). A parameter the gateway
// cannot decode makes the op opaque and leaves it without parameters, so it
// is never approved. It returns the parameter types to keep for the next
// execute.
func executeOp(id uint32, text, db string, p []byte, n int, prev []byte, long []bool) (dbproxy.Op, []byte) {
	op := dbproxy.Op{Kind: "execute", Text: text, Statement: strconv.FormatUint(uint64(id), 10), DB: db}
	vals, types, err := decodeParams(p, n, prev, long)
	if err != nil {
		op.Opaque = true
		return op, prev
	}
	op.Params = vals
	return op, types
}

// decodeParams displays the n parameters of a COM_STMT_EXECUTE body p (past
// stmt_id, flags and iteration count): NULL bitmap, new_params_bound_flag,
// the types (type byte and a flag byte, 0x80 unsigned; without the flag the
// prev types of the statement), the values. Integers are decimal, floats
// the shortest form, strings 'quoted' with ' doubled, non-UTF-8 bytes and
// VECTOR 0x<hex>, temporal values '2006-01-02 15:04:05.000000' or
// '[-]D 15:04:05.000000', NULL NULL, a parameter sent as long data (long[i])
// <long data>. The display is cut by dbproxy.LogParams. An unknown type,
// a short or trailing value is errMalformed.
func decodeParams(p []byte, n int, prev []byte, long []bool) (vals []string, types []byte, err error) {
	if n == 0 {
		return nil, prev, nil
	}
	nb := (n + 7) / 8
	if len(p) <= nb {
		return nil, prev, errMalformed
	}
	nulls := p[:nb]
	if types, p, err = paramTypes(p[nb:], n, prev); err != nil {
		return nil, prev, err
	}
	vals = make([]string, n)
	for i := range vals {
		var used int
		if vals[i], used, err = param(nulls, i, types[2*i:2*i+2], p, long); err != nil {
			return nil, prev, err
		}
		p = p[used:]
	}
	if len(p) != 0 {
		return nil, prev, errMalformed
	}
	return dbproxy.LogParams(vals), types, nil
}

// paramTypes reads new_params_bound_flag and the types it announces from
// p; without the flag the types are prev. It returns the rest of p.
func paramTypes(p []byte, n int, prev []byte) (types, rest []byte, err error) {
	switch {
	case p[0] == 0:
		types, rest = prev, p[1:]
	case p[0] != 1 || len(p) < 1+2*n:
		return nil, nil, errMalformed
	case bytes.Equal(prev, p[1:1+2*n]):
		types, rest = prev, p[1+2*n:]
	default:
		types, rest = bytes.Clone(p[1:1+2*n]), p[1+2*n:]
	}
	if len(types) != 2*n {
		return nil, nil, errMalformed
	}
	return types, rest, nil
}

// param displays parameter i of type typ (type, flags) at the start of p and
// the bytes it takes.
func param(nulls []byte, i int, typ, p []byte, long []bool) (string, int, error) {
	switch {
	case nulls[i/8]&(1<<(i%8)) != 0:
		return "NULL", 0, nil
	case i < len(long) && long[i]:
		return "<long data>", 0, nil
	}
	t := typ[0]
	n, w, err := binaryValue(t, p)
	if err != nil {
		return "", 0, err
	}
	v := p[:n]
	switch {
	case w > 0:
		return stringParam(t, v[w:]), n, nil
	case t == mysql.MYSQL_TYPE_TIME:
		return timeParam(v[1:]), n, nil
	case t == mysql.MYSQL_TYPE_DATE || t == mysql.MYSQL_TYPE_DATETIME || t == mysql.MYSQL_TYPE_TIMESTAMP:
		return dateParam(v[1:]), n, nil
	}
	return numberParam(t, typ[1]&mysql.PARAM_UNSIGNED != 0, v), n, nil
}

func stringParam(t byte, v []byte) string {
	c := v[:min(len(v), paramCap)]
	if t == mysql.MYSQL_TYPE_VECTOR || !utf8.Valid(c) {
		return "0x" + hex.EncodeToString(v[:min(len(v), paramCap/2)])
	}
	return "'" + strings.ReplaceAll(string(c), "'", "''") + "'"
}

// numberParam displays the integer or float v of type t.
func numberParam(t byte, unsigned bool, v []byte) string {
	switch t {
	case mysql.MYSQL_TYPE_NULL:
		return "NULL"
	case mysql.MYSQL_TYPE_FLOAT:
		return strconv.FormatFloat(float64(math.Float32frombits(binary.LittleEndian.Uint32(v))), 'g', -1, 32)
	case mysql.MYSQL_TYPE_DOUBLE:
		return strconv.FormatFloat(math.Float64frombits(binary.LittleEndian.Uint64(v)), 'g', -1, 64)
	}
	u := mysql.FixedLengthInt(v)
	if unsigned {
		return strconv.FormatUint(u, 10)
	}
	shift := 64 - 8*len(v)                               // sign-extends the value
	return strconv.FormatInt(int64(u<<shift)>>shift, 10) //nolint:gosec // two's complement of a value of len(v) bytes
}

// dateParam displays a DATE, DATETIME or TIMESTAMP of 0, 4, 7 or 11 bytes.
func dateParam(d []byte) string {
	var y uint16
	var mo, day, h, mi, s byte
	var us uint32
	if len(d) >= 4 {
		y, mo, day = binary.LittleEndian.Uint16(d), d[2], d[3]
	}
	if len(d) >= 7 {
		h, mi, s = d[4], d[5], d[6]
	}
	if len(d) == 11 {
		us = binary.LittleEndian.Uint32(d[7:])
	}
	return fmt.Sprintf("'%04d-%02d-%02d %02d:%02d:%02d.%06d'", y, mo, day, h, mi, s, us)
}

// timeParam displays a TIME of 0, 8 or 12 bytes.
func timeParam(d []byte) string {
	sign, days, h, mi, s, us := "", uint32(0), byte(0), byte(0), byte(0), uint32(0)
	if len(d) >= 8 {
		days, h, mi, s = binary.LittleEndian.Uint32(d[1:5]), d[5], d[6], d[7]
		if d[0] == 1 {
			sign = "-"
		}
	}
	if len(d) == 12 {
		us = binary.LittleEndian.Uint32(d[8:])
	}
	return fmt.Sprintf("'%s%d %02d:%02d:%02d.%06d'", sign, days, h, mi, s, us)
}
