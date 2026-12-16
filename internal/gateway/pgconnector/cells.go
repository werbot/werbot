package pgconnector

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"math"
	"strconv"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/werbot/werbot/internal/gateway"
)

// Type OIDs the output filter decodes (pg_type).
const (
	oidBytea   = 17
	oidName    = 19
	oidInt8    = 20
	oidInt2    = 21
	oidInt4    = 23
	oidText    = 25
	oidJSON    = 114
	oidXML     = 142
	oidFloat4  = 700
	oidFloat8  = 701
	oidUnknown = 705
	oidBpchar  = 1042
	oidVarchar = 1043
	oidNumeric = 1700
	oidJSONB   = 3802
)

// formatUnknown is the format of a column whose Bind the gateway did not read.
const formatUnknown int16 = -1

// rowDesc describes the rows of a result: the names and type OIDs of its
// columns (nil: the database did not describe them) and their result
// format codes as Bind gives them (none: all text, one: for all, else per
// column; formatsKnown false: unknown).
type rowDesc struct {
	names        []string
	oids         []uint32
	formats      []int16
	formatsKnown bool
}

// column is the name, type OID (0: unknown) and format of column i of a
// row of n values.
func (d *rowDesc) column(i, n int) (string, uint32, int16) {
	name, oid := "", uint32(0)
	if len(d.oids) == n {
		name, oid = d.names[i], d.oids[i]
	}
	switch {
	case !d.formatsKnown:
		return name, oid, formatUnknown
	case len(d.formats) == 0:
		return name, oid, 0
	case len(d.formats) == 1:
		return name, oid, d.formats[0]
	case len(d.formats) == n:
		return name, oid, d.formats[i]
	}
	return name, oid, formatUnknown
}

// filterRow passes the non-NULL values of a DataRow described by d through
// f in place (pgCell); a value pgCell turns NULL becomes nil.
func filterRow(vals [][]byte, d *rowDesc, f *gateway.Filter) error {
	for i, v := range vals {
		if v == nil {
			continue
		}
		name, oid, format := d.column(i, len(vals))
		out, null, err := pgCell(oid, format, v, cellFilter{f: f, name: name})
		if err != nil {
			return err
		}
		if null {
			out = nil
		}
		vals[i] = out
	}
	return nil
}

// cellFilter is the session's filter for the values of one column.
type cellFilter struct {
	f    *gateway.Filter
	name string
}

func (c cellFilter) cell(v []byte) ([]byte, error) { return c.f.Cell(c.name, v) }

// pgCell passes the value v of type oid in format (0 text, 1 binary,
// formatUnknown) through c. A json value, and a jsonb one (binary: after
// its version byte), goes through Filter.JSON and a text-like value as it
// is, both coming back changed. A bytea's \x<hex> goes as its bytes and
// comes back re-encoded. Any other text value goes as its text, a binary
// number as its decimal text, any other binary value as its raw bytes, and
// these become NULL when changed. A binary value of an unknown type and a
// value of an unknown format that is not text-like are NULL (Ruling C12):
// no value passes unchecked.
func pgCell(oid uint32, format int16, v []byte, c cellFilter) (out []byte, null bool, err error) {
	switch {
	case oid == oidJSON || (oid == oidJSONB && format == 0):
		out, err = c.f.JSON(v)
		return out, false, err
	case textLike(oid):
		out, err = c.cell(v)
		return out, false, err
	case format == 0:
		return textCell(oid, v, c)
	case format == 1 && oid != 0:
		return binaryCell(oid, v, c)
	}
	return nil, true, nil
}

// textCell is pgCell of a text value of a type that is not text-like.
func textCell(oid uint32, v []byte, c cellFilter) ([]byte, bool, error) {
	if oid == oidBytea && bytes.HasPrefix(v, []byte(`\x`)) {
		return byteaText(v, c)
	}
	out, err := c.cell(v)
	return v, !bytes.Equal(out, v), err
}

// binaryCell is pgCell of a binary value of a known type that is not
// text-like.
func binaryCell(oid uint32, v []byte, c cellFilter) ([]byte, bool, error) {
	if oid == oidJSONB {
		if len(v) == 0 || v[0] != 1 { // a jsonb version it cannot read
			return nil, true, nil
		}
		out, err := c.f.JSON(v[1:])
		if err != nil || bytes.Equal(out, v[1:]) {
			return v, false, err
		}
		return append([]byte{1}, out...), false, nil
	}
	in := binaryText(oid, v)
	out, err := c.cell(in)
	return v, !bytes.Equal(out, in), err
}

// textLike reports whether values of oid are text in both formats.
func textLike(oid uint32) bool {
	switch oid {
	case oidText, oidVarchar, oidBpchar, oidName, oidXML, oidUnknown:
		return true
	}
	return false
}

// byteaText passes a bytea in its text form \x<hex> through c as its bytes;
// a changed value comes back as \x<hex>, one that is not hex is NULL when
// changed.
func byteaText(v []byte, c cellFilter) ([]byte, bool, error) {
	raw, err := hex.DecodeString(string(v[2:]))
	if err != nil {
		out, err := c.cell(v)
		return v, !bytes.Equal(out, v), err
	}
	out, err := c.cell(raw)
	if err != nil || bytes.Equal(out, raw) {
		return v, false, err
	}
	return hex.AppendEncode([]byte(`\x`), out), false, nil
}

// binaryText is the decimal text of a binary int2, int4, int8, float4,
// float8 or numeric; the raw bytes of any other value (or a malformed one).
func binaryText(oid uint32, v []byte) []byte {
	t, ok := intText(oid, v)
	if !ok {
		t, ok = floatText(oid, v)
	}
	if !ok && oid == oidNumeric {
		t, ok = numericText(v)
	}
	if !ok {
		return v
	}
	return t
}

// intText is the decimal text of a binary int2, int4 or int8.
func intText(oid uint32, v []byte) ([]byte, bool) {
	be := binary.BigEndian
	switch {
	case oid == oidInt2 && len(v) == 2:
		return strconv.AppendInt(nil, int64(int16(be.Uint16(v))), 10), true //nolint:gosec // a wire int2
	case oid == oidInt4 && len(v) == 4:
		return strconv.AppendInt(nil, int64(int32(be.Uint32(v))), 10), true //nolint:gosec // a wire int4
	case oid == oidInt8 && len(v) == 8:
		return strconv.AppendInt(nil, int64(be.Uint64(v)), 10), true //nolint:gosec // a wire int8
	}
	return nil, false
}

// floatText is the decimal text of a binary float4 or float8.
func floatText(oid uint32, v []byte) ([]byte, bool) {
	be := binary.BigEndian
	switch {
	case oid == oidFloat4 && len(v) == 4:
		return strconv.AppendFloat(nil, float64(math.Float32frombits(be.Uint32(v))), 'f', -1, 32), true
	case oid == oidFloat8 && len(v) == 8:
		return strconv.AppendFloat(nil, math.Float64frombits(be.Uint64(v)), 'f', -1, 64), true
	}
	return nil, false
}

// numericText is the text of a binary numeric as pgtype writes it (that of
// numeric_out); false when v is malformed.
func numericText(v []byte) ([]byte, bool) {
	var t pgtype.Text
	if (pgtype.NumericCodec{}).PlanScan(nil, oidNumeric, pgtype.BinaryFormatCode, &t).Scan(v, &t) != nil {
		return nil, false
	}
	return []byte(t.String), true
}
