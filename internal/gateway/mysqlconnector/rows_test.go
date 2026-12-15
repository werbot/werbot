package mysqlconnector

import (
	"bytes"
	"testing"

	"github.com/go-mysql-org/go-mysql/mysql"

	"github.com/werbot/werbot/internal/gateway"
)

func maskSecret(b []byte) []byte { return bytes.ReplaceAll(b, []byte("s3cr3t"), []byte("[masked]")) }

// masking is the cellFunc of a session that masks with m.
func masking(m func([]byte) []byte) cellFunc {
	return func(_ int, v []byte) ([]byte, bool, error) { return m(v), false, nil }
}

// fields are columns of types.
func fields(types ...byte) []field {
	cols := make([]field, len(types))
	for i, t := range types {
		cols[i].typ = t
	}
	return cols
}

func TestMaskRows(t *testing.T) {
	long := bytes.Repeat([]byte("x"), 300) // a two-byte length grows past 300 + "[masked]"
	row := textRow([]byte("id-1"), []byte("pw=s3cr3t"), nil, append(long, "s3cr3t"...))
	got, err := maskTextRow(nil, row, masking(maskSecret))
	want := textRow([]byte("id-1"), []byte("pw=[masked]"), nil, append(long, "[masked]"...))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("text row:\n got % x\nwant % x", got, want)
	}
	if _, err := maskTextRow(nil, []byte{5, 'a'}, masking(maskSecret)); err == nil {
		t.Fatal("a malformed text row must not pass")
	}
	if _, err := maskTextRow(nil, nil, masking(maskSecret)); err == nil {
		t.Fatal("a malformed text row must not pass")
	}

	types := fields(mysql.MYSQL_TYPE_LONG, mysql.MYSQL_TYPE_VAR_STRING, mysql.MYSQL_TYPE_DATETIME, mysql.MYSQL_TYPE_BLOB)
	datetime := []byte{7, 0xea, 0x07, 11, 14, 10, 0, 0}
	bin := join([]byte{0x00, 0x20}, []byte{1, 0, 0, 0}, lenStr([]byte("s3cr3t")), datetime) // BLOB (column 3) is NULL: bit 3+2
	gotBin, err := maskBinaryRow(nil, bin, types, masking(maskSecret))
	wantBin := join([]byte{0x00, 0x20}, []byte{1, 0, 0, 0}, lenStr([]byte("[masked]")), datetime)
	if err != nil || !bytes.Equal(gotBin, wantBin) {
		t.Fatalf("binary row: %v\n got % x\nwant % x", err, gotBin, wantBin)
	}
	for _, bad := range [][]byte{
		join([]byte{0x00, 0x20}, []byte{1, 0, 0}),                                                   // short INT
		join([]byte{0x01, 0x20}, []byte{1, 0, 0, 0}, lenStr([]byte("a")), datetime),                 // not a row header
		join([]byte{0x00, 0x20}, []byte{1, 0, 0, 0}, lenStr([]byte("a")), datetime, []byte{0xaa}),   // trailing byte
		join([]byte{0x00, 0x20}, []byte{1, 0, 0, 0}, lenStr([]byte("a")), []byte{5, 0, 0, 0, 0, 0}), // bad DATETIME length
	} {
		if _, err := maskBinaryRow(nil, bad, types, masking(maskSecret)); err == nil {
			t.Fatalf("malformed binary row % x passed", bad)
		}
	}
	if _, err := maskBinaryRow(nil, join([]byte{0, 0}, []byte{1}), fields(0x20), masking(maskSecret)); err == nil {
		t.Fatal("an unknown column type passed")
	}
}

// TestFilteredRowsReuseMemory checks that a filtered session's rows, text
// and binary, come back right in the memory of the previous row: a stream
// of rows makes no garbage per row.
func TestFilteredRowsReuseMemory(t *testing.T) {
	l := newLimiter(identityFiltered(gateway.SessionHooks{}), func() {})
	cols := fields(mysql.MYSQL_TYPE_VAR_STRING, mysql.MYSQL_TYPE_VAR_STRING)
	rows := []struct {
		binary bool
		p      []byte
	}{
		{false, textRow([]byte("id-1"), []byte("x"))},
		{true, join([]byte{mysql.OK_HEADER, 0}, appendLenenc(nil, []byte("id-1")), appendLenenc(nil, []byte("x")))},
	}
	for _, r := range rows {
		got, stop, err := l.row(r.p, r.binary, cols)
		if err != nil || stop != "" || !bytes.Equal(got, r.p) {
			t.Fatalf("binary %v: row %q, stop %q, err %v; want %q", r.binary, got, stop, err, r.p)
		}
		if n := testing.AllocsPerRun(100, func() { _, _, _ = l.row(r.p, r.binary, cols) }); n != 0 {
			t.Fatalf("binary %v: %v allocations per row, want 0", r.binary, n)
		}
	}
}

// TestMaskedRowSequence sends rows that grow, shrink and pass bufSize
// through one masking, filtering limiter, as text rows and as a cursor's
// binary rows: each row comes back as an independent masking of it.
func TestMaskedRowSequence(t *testing.T) {
	l := newLimiter(identityFiltered(gateway.SessionHooks{Mask: maskSecret}), func() {})
	l.cols = fields(mysql.MYSQL_TYPE_VAR_STRING)
	for _, size := range []int{10, 40000, 3, 60000, 70000, 5, 65000, 1} {
		v := append([]byte("pw=s3cr3t;"), bytes.Repeat([]byte("x"), size)...)
		text := textRow(v)
		want, _ := maskTextRow(nil, text, masking(maskSecret))
		if got, _, err := l.row(text, false, l.cols); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("text row of %d bytes: %d bytes back, err %v; want %d bytes", len(v), len(got), err, len(want))
		}
		bin := join([]byte{mysql.OK_HEADER, 0}, appendLenenc(nil, v))
		want, _ = maskBinaryRow(nil, bin, l.cols, masking(maskSecret))
		if got, _, err := l.row(bin, true, nil); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("cursor row of %d bytes: %d bytes back, err %v; want %d bytes", len(v), len(got), err, len(want))
		}
	}
}
