package mysqlconnector

import (
	"bytes"
	"testing"

	"github.com/go-mysql-org/go-mysql/mysql"
)

func maskSecret(b []byte) []byte { return bytes.ReplaceAll(b, []byte("s3cr3t"), []byte("[masked]")) }

func TestMaskRows(t *testing.T) {
	long := bytes.Repeat([]byte("x"), 300) // a two-byte length grows past 300 + "[masked]"
	row := textRow([]byte("id-1"), []byte("pw=s3cr3t"), nil, append(long, "s3cr3t"...))
	got := maskTextRow(row, maskSecret)
	want := textRow([]byte("id-1"), []byte("pw=[masked]"), nil, append(long, "[masked]"...))
	if !bytes.Equal(got, want) {
		t.Fatalf("text row:\n got % x\nwant % x", got, want)
	}
	if maskTextRow([]byte{5, 'a'}, maskSecret) != nil || maskTextRow(nil, maskSecret) != nil {
		t.Fatal("a malformed text row must not pass")
	}

	types := []byte{mysql.MYSQL_TYPE_LONG, mysql.MYSQL_TYPE_VAR_STRING, mysql.MYSQL_TYPE_DATETIME, mysql.MYSQL_TYPE_BLOB}
	datetime := []byte{7, 0xea, 0x07, 11, 14, 10, 0, 0}
	bin := join([]byte{0x00, 0x20}, []byte{1, 0, 0, 0}, lenStr([]byte("s3cr3t")), datetime) // BLOB (column 3) is NULL: bit 3+2
	gotBin, err := maskBinaryRow(bin, types, maskSecret)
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
		if _, err := maskBinaryRow(bad, types, maskSecret); err == nil {
			t.Fatalf("malformed binary row % x passed", bad)
		}
	}
	if _, err := maskBinaryRow(join([]byte{0, 0}, []byte{1}), []byte{0x20}, maskSecret); err == nil {
		t.Fatal("an unknown column type passed")
	}
}
