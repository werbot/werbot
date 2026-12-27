package mysqlconnector

import (
	"bytes"
	"errors"
	"reflect"
	"testing"

	"github.com/go-mysql-org/go-mysql/mysql"
)

// maskingHook masks text rows as a masked session does.
func maskingHook(p []byte, _ bool, _ []field) ([]byte, string, error) {
	out, err := maskTextRow(nil, p, masking(maskSecret))
	return out, "", err
}

// A row longer than one packet never passes a hook: the reply is cut at the
// bytes sent, the row dropped, the rest of the reply read (Ruling T4-I1).
func TestRelayLargeRowHooked(t *testing.T) {
	small := textRow([]byte("ok"))
	cell := append(make([]byte, maxPayload), "s3cr3t"...)
	large := append(append([]byte{0xfe}, mysql.Uint64ToBytes(uint64(len(cell)))...), cell...)
	head := join(pkt(1, []byte{1}), pkt(2, colDef("a", mysql.MYSQL_TYPE_LONG_BLOB)), pkt(3, eofPacket(autocommit)), pkt(4, small))
	src := join(head, pkt(5, large[:maxPayload]), pkt(6, large[maxPayload:]), pkt(7, small), pkt(8, eofPacket(autocommit)))
	cuts := 0
	hook := func(p []byte, b bool, ts []field) ([]byte, string, error) {
		if p == nil {
			cuts++
			return nil, "", nil
		}
		if bytes.Contains(p, []byte("s3cr3t")) {
			t.Error("the hook got a row it cannot see")
		}
		return maskingHook(p, b, ts)
	}
	got, info, left, err := relayBytes(src, respResult, false, hook, nil)
	if cuts != 1 {
		t.Fatalf("the hook learned of %d cuts, want 1", cuts)
	}
	want := respInfo{Rows: 1, Bytes: int64(len(small)), Status: autocommit, Columns: 1, LastSeq: 5, Truncated: true, Whole: true,
		Cols: []field{{name: "a", typ: mysql.MYSQL_TYPE_LONG_BLOB}}}
	if err != nil || left != 0 || !reflect.DeepEqual(info, want) {
		t.Fatalf("relay: %v, left %d, info %+v", err, left, info)
	}
	cut := pkt(5, errPacket(1317, "70100", "werbot: result truncated at 3 bytes"))
	if !bytes.Equal(got, join(head, cut)) {
		t.Fatalf("got %d bytes, want the head and ERR 1317", len(got))
	}
}

// A masked row longer than the reader's buffer is read whole and masked.
func TestRelayHookedRowLargerThanBuffer(t *testing.T) {
	long := append(bytes.Repeat([]byte("x"), 10<<10), "s3cr3t"...) // the test reader holds 4 KiB
	row := textRow([]byte("1"), long)
	src := resultset(1, autocommit, row)
	got, info, left, err := relayBytes(src, respResult, false, maskingHook, nil)
	masked, _ := maskTextRow(nil, row, masking(maskSecret))
	if err != nil || left != 0 || bytes.Contains(got, []byte("s3cr3t")) {
		t.Fatalf("relay: %v, left %d", err, left)
	}
	if want := resultset(1, autocommit, masked); !bytes.Equal(got, want) || info.Rows != 1 || info.Bytes != int64(len(masked)) {
		t.Fatalf("info %+v, got %d bytes, want %d", info, len(got), len(want))
	}
}

// A hook that cannot rewrite a row (nil without stop) ends the relay; the
// row is not sent.
func TestRelayHookMalformedRow(t *testing.T) {
	for _, row := range [][]byte{textRow([]byte("s3cr3t")), textRow(bytes.Repeat([]byte("s3cr3t"), 2<<10))} {
		got, _, _, err := relayBytes(resultset(1, autocommit, row), respResult, false,
			func([]byte, bool, []field) ([]byte, string, error) { return nil, "", nil }, nil)
		if !errors.Is(err, errMalformed) || bytes.Contains(got, []byte("s3cr3t")) {
			t.Fatalf("relay: %v", err)
		}
	}
}
