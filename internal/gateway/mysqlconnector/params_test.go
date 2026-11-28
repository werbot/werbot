package mysqlconnector

import (
	"bytes"
	"encoding/binary"
	"math"
	"reflect"
	"slices"
	"testing"

	"github.com/go-mysql-org/go-mysql/mysql"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

func le64(v uint64) []byte { return binary.LittleEndian.AppendUint64(nil, v) }

func TestDecodeParams(t *testing.T) {
	types := []byte{
		mysql.MYSQL_TYPE_TINY, 0, mysql.MYSQL_TYPE_TINY, mysql.PARAM_UNSIGNED, mysql.MYSQL_TYPE_LONGLONG, 0,
		mysql.MYSQL_TYPE_DOUBLE, 0, mysql.MYSQL_TYPE_VAR_STRING, 0, mysql.MYSQL_TYPE_NULL, 0,
		mysql.MYSQL_TYPE_DATETIME, 0, mysql.MYSQL_TYPE_BLOB, 0, mysql.MYSQL_TYPE_TIME, 0,
		mysql.MYSQL_TYPE_FLOAT, 0, mysql.MYSQL_TYPE_SHORT, mysql.PARAM_UNSIGNED, mysql.MYSQL_TYPE_LONG, 0,
	}
	values := join([]byte{0xff}, []byte{0xff}, le64(uint64(math.MaxUint64-41)), le64(math.Float64bits(1.5)),
		lenStr([]byte("it's")), []byte{11, 0xea, 0x07, 11, 14, 10, 0, 0, 0, 0, 0, 0}, lenStr([]byte{0xff, 0xfe}),
		[]byte{12, 1, 2, 0, 0, 0, 3, 4, 5, 6, 0, 0, 0}, binary.LittleEndian.AppendUint32(nil, math.Float32bits(0.25)),
		[]byte{0xff, 0xff}, []byte{0xfe, 0xff, 0xff, 0xff})
	nulls := []byte{0x20, 0x00} // parameter 5
	want := []string{"-1", "255", "-42", "1.5", "'it''s'", "NULL", "'2026-11-14 10:00:00.000000'", "0xfffe",
		"'-2 03:04:05.000006'", "0.25", "65535", "-2"}
	vals, got, err := decodeParams(join(nulls, []byte{1}, types, values), 12, nil, nil)
	if err != nil || !slices.Equal(vals, want) || !bytes.Equal(got, types) {
		t.Fatalf("decode: %v\n got %q\nwant %q", err, vals, want)
	}
	vals, again, err := decodeParams(join(nulls, []byte{0}, values), 12, got, nil)
	if err != nil || !slices.Equal(vals, want) || !bytes.Equal(again, types) {
		t.Fatalf("types from the last execute: %v %q", err, vals)
	}
	if _, _, err = decodeParams([]byte{0, 1, 0x20, 0, 1}, 1, nil, nil); err == nil {
		t.Fatal("type 0x20 decoded")
	}
	if vals, _, err = decodeParams(nil, 0, nil, nil); err != nil || vals != nil {
		t.Fatalf("no parameters: %v %q", err, vals)
	}
}

func TestDecodeParamsMalformed(t *testing.T) {
	for _, bad := range [][]byte{
		{0, 0, 1},                              // no types, none before
		{0, 1, mysql.MYSQL_TYPE_LONG, 0, 1, 0}, // short INT
		{0, 1, mysql.MYSQL_TYPE_LONG, 0, 1, 0, 0, 0, 9}, // trailing byte
		{0, 1, mysql.MYSQL_TYPE_DATE, 0, 3, 1, 2, 3},    // DATE length 3
		{0, 2, mysql.MYSQL_TYPE_LONG, 0, 1, 0, 0, 0},    // bound flag 2
		{0, 1, mysql.MYSQL_TYPE_VAR_STRING, 0, 5, 'a'},  // short string
	} {
		if _, _, err := decodeParams(bad, 1, nil, nil); err == nil {
			t.Fatalf("malformed % x decoded", bad)
		}
	}
}

func TestDecodeParamsVector(t *testing.T) {
	p := join([]byte{0, 1, mysql.MYSQL_TYPE_VECTOR, 0}, lenStr([]byte("abcd")))
	vals, _, err := decodeParams(p, 1, nil, nil)
	if err != nil || !slices.Equal(vals, []string{"0x61626364"}) {
		t.Fatalf("vector: %v %q", err, vals)
	}
}

func TestDecodeParamsLongData(t *testing.T) {
	p := join([]byte{0, 1, mysql.MYSQL_TYPE_LONG, 0, mysql.MYSQL_TYPE_BLOB, 0}, []byte{7, 0, 0, 0})
	vals, _, err := decodeParams(p, 2, nil, []bool{false, true})
	if err != nil || !slices.Equal(vals, []string{"7", "<long data>"}) {
		t.Fatalf("long data: %v %q", err, vals)
	}
}

func TestDecodeParamsCut(t *testing.T) {
	big := bytes.Repeat([]byte("a"), dbproxy.MaxLogParams)
	p := join([]byte{0, 1, mysql.MYSQL_TYPE_BLOB, 0, mysql.MYSQL_TYPE_LONG, 0}, lenStr(big), []byte{1, 0, 0, 0})
	vals, _, err := decodeParams(p, 2, nil, nil)
	if err != nil || !slices.Equal(vals, []string{dbproxy.Truncated}) {
		t.Fatalf("cut: %v, %d values", err, len(vals))
	}
}

// A parameter the gateway cannot decode makes the execute opaque, without
// parameters, so it can never be approved; the types stay those it knew.
func TestDecodeParamsUnknownTypeOpaque(t *testing.T) {
	prev := []byte{mysql.MYSQL_TYPE_LONG, 0}
	for _, p := range [][]byte{
		{0, 1, 0x20, 0, 1},                       // unknown type
		{0, 1, mysql.MYSQL_TYPE_DATETIME2, 0, 0}, // a binlog-only type
		{0, 1, mysql.MYSQL_TYPE_LONG, 0, 1},      // short value
	} {
		op, types := executeOp(7, "SELECT ?", "app", p, 1, prev, nil)
		if want := (dbproxy.Op{Kind: "execute", Text: "SELECT ?", Statement: "7", DB: "app", Opaque: true}); !reflect.DeepEqual(op, want) {
			t.Fatalf("% x: op %+v", p, op)
		}
		if !bytes.Equal(types, prev) {
			t.Fatalf("% x: types % x", p, types)
		}
	}
	op, types := executeOp(7, "SELECT ?", "app", []byte{0, 1, mysql.MYSQL_TYPE_LONG, 0, 1, 0, 0, 0}, 1, nil, nil)
	if op.Opaque || !slices.Equal(op.Params, []string{"1"}) || !bytes.Equal(types, prev) {
		t.Fatalf("decodable: %+v", op)
	}
}
