package mysqlconnector

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"reflect"
	"testing"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"

	"github.com/werbot/werbot/internal/gateway"
)

const autocommit = mysql.SERVER_STATUS_AUTOCOMMIT

// relayBytes relays src as kind into a buffer: what the client got, the
// reply's facts, the bytes left in src and the error.
func relayBytes(src []byte, kind respKind, binary bool, hook rowHook, mask func([]byte) ([]byte, error)) ([]byte, respInfo, int, error) {
	var out bytes.Buffer
	w := bufio.NewWriter(&out)
	r := bytes.NewReader(src)
	br := bufio.NewReader(r)
	info, err := relay(w, br, kind, binary, hook, mask)
	_ = w.Flush()
	return out.Bytes(), info, br.Buffered() + r.Len(), err
}

func join(ps ...[]byte) []byte { return bytes.Join(ps, nil) }

// resultset is a text result of two columns and rows, ending in status.
func resultset(first byte, status uint16, rows ...[]byte) []byte {
	ps := [][]byte{pkt(first, []byte{2}), pkt(first+1, colDef("a", mysql.MYSQL_TYPE_LONG)),
		pkt(first+2, colDef("b", mysql.MYSQL_TYPE_VAR_STRING)), pkt(first+3, eofPacket(autocommit))}
	seq := first + 4
	for _, r := range rows {
		ps = append(ps, pkt(seq, r))
		seq++
	}
	return join(append(ps, pkt(seq, eofPacket(status)))...)
}

func TestRelayResultset(t *testing.T) {
	rows := [][]byte{textRow([]byte("1"), []byte("x")), textRow([]byte("2"), nil), textRow([]byte("3"), []byte("zz"))}
	src := resultset(1, autocommit, rows...)
	got, info, left, err := relayBytes(src, respResult, false, nil, nil)
	if err != nil || !bytes.Equal(got, src) || left != 0 {
		t.Fatalf("relay: %v, left %d, got % x", err, left, got)
	}
	want := int64(len(rows[0]) + len(rows[1]) + len(rows[2]))
	if info.Rows != 3 || info.Bytes != want || info.Status != autocommit || info.LastSeq != 8 || info.Columns != 2 {
		t.Fatalf("info %+v", info)
	}
}

func TestRelayMultiResults(t *testing.T) {
	more := autocommit | mysql.SERVER_MORE_RESULTS_EXISTS
	src := join(pkt(1, okPacket(more)), resultset(2, more, textRow([]byte("1"), []byte("x"))),
		pkt(8, errPacket(1146, "42S02", "Table 'app.nope' doesn't exist")))
	got, info, left, err := relayBytes(append(src, pkt(0, []byte("next"))...), respResult, false, nil, nil)
	if err != nil || !bytes.Equal(got, src) || left != 8 {
		t.Fatalf("relay: %v, left %d", err, left)
	}
	if info.ErrCode != 1146 || info.ErrMsg != "Table 'app.nope' doesn't exist" || info.Rows != 1 || info.LastSeq != 8 {
		t.Fatalf("info %+v", info)
	}
}

func TestRelayLocalInfile(t *testing.T) {
	for _, src := range [][]byte{
		pkt(1, []byte("\xfb/etc/passwd")),
		join(pkt(1, okPacket(autocommit|mysql.SERVER_MORE_RESULTS_EXISTS)), pkt(2, []byte("\xfb/etc/passwd"))),
	} {
		got, info, _, err := relayBytes(src, respResult, false, nil, nil)
		if !errors.Is(err, errLocalInfile) || bytes.Contains(got, []byte("passwd")) {
			t.Fatalf("relay: %v, got % x", err, got)
		}
		if len(src) < 20 && (len(got) != 0 || info.LastSeq != 0) {
			t.Fatalf("first packet: got % x, last seq %d", got, info.LastSeq)
		}
	}
	if got, _, _, err := relayBytes(pkt(1, []byte("\xfb/etc/passwd")), respSingle, false, nil, nil); !errors.Is(err, errLocalInfile) || len(got) != 0 {
		t.Fatalf("single: %v, got % x", err, got)
	}
}

func TestRelayLargeRow(t *testing.T) {
	cell := make([]byte, maxPayload+1)
	row := append([]byte{0xfe}, mysql.Uint64ToBytes(uint64(len(cell)))...)
	row = append(row, cell...) // maxPayload + 10 bytes
	src := join(pkt(1, []byte{1}), pkt(2, colDef("a", mysql.MYSQL_TYPE_LONG_BLOB)), pkt(3, eofPacket(autocommit)),
		pkt(4, row[:maxPayload]), pkt(5, row[maxPayload:]), pkt(6, eofPacket(autocommit)))
	got, info, _, err := relayBytes(src, respResult, false, nil, nil)
	if err != nil || !bytes.Equal(got, src) {
		t.Fatalf("relay: %v, got %d of %d bytes", err, len(got), len(src))
	}
	if info.Rows != 1 || info.Bytes != int64(len(row)) || info.LastSeq != 6 {
		t.Fatalf("info %+v", info)
	}
}

func TestRelayCursor(t *testing.T) {
	src := join(pkt(1, []byte{1}), pkt(2, colDef("a", mysql.MYSQL_TYPE_LONG)),
		pkt(3, eofPacket(autocommit|mysql.SERVER_STATUS_CURSOR_EXISTS)))
	got, info, left, err := relayBytes(append(src, pkt(0, []byte("later"))...), respResult, true, nil, nil)
	if err != nil || !bytes.Equal(got, src) || left != 9 || info.Rows != 0 {
		t.Fatalf("relay: %v, left %d, info %+v", err, left, info)
	}
	// A text reply has no cursor: its rows follow whatever the flag says.
	text := join(src, pkt(4, textRow([]byte("1"))), pkt(5, eofPacket(autocommit)))
	if got, info, left, err = relayBytes(text, respResult, false, nil, nil); err != nil || !bytes.Equal(got, text) || left != 0 || info.Rows != 1 {
		t.Fatalf("text: %v, left %d, info %+v", err, left, info)
	}
}

func TestRelayPrepare(t *testing.T) {
	prepareOK := []byte{0, 7, 0, 0, 0, 1, 0, 2, 0, 0, 0, 0}
	src := join(pkt(1, prepareOK), pkt(2, colDef("?", mysql.MYSQL_TYPE_VAR_STRING)), pkt(3, colDef("?", mysql.MYSQL_TYPE_VAR_STRING)),
		pkt(4, eofPacket(autocommit)), pkt(5, colDef("a", mysql.MYSQL_TYPE_LONG)), pkt(6, eofPacket(autocommit)))
	got, info, left, err := relayBytes(src, respPrepare, false, nil, nil)
	if err != nil || !bytes.Equal(got, src) || left != 0 {
		t.Fatalf("relay: %v, left %d", err, left)
	}
	if info.StmtID != 7 || info.Params != 2 || info.Columns != 1 || info.LastSeq != 6 {
		t.Fatalf("info %+v", info)
	}
	if _, info, _, err = relayBytes(pkt(1, errPacket(1064, "42000", "syntax")), respPrepare, false, nil, nil); err != nil || info.ErrCode != 1064 {
		t.Fatalf("prepare error: %v %+v", err, info)
	}
}

func TestRelayTruncate(t *testing.T) {
	rows := [][]byte{textRow([]byte("1"), []byte("a")), textRow([]byte("2"), []byte("b")), textRow([]byte("3"), []byte("c"))}
	src := resultset(1, autocommit, rows...)
	calls := 0
	hook := func(p []byte, _ bool, _ []field) ([]byte, string, error) {
		if calls++; calls == 2 {
			return nil, "werbot: result truncated at 1 rows", nil
		}
		return p, "", nil
	}
	got, info, left, err := relayBytes(src, respResult, false, hook, nil)
	want := respInfo{Rows: 1, Bytes: int64(len(rows[0])), Status: autocommit, Columns: 2, LastSeq: 6, Truncated: true, Whole: true,
		Cols: []field{{name: "a", typ: mysql.MYSQL_TYPE_LONG}, {name: "b", typ: mysql.MYSQL_TYPE_VAR_STRING}}}
	if err != nil || left != 0 || calls != 2 || !reflect.DeepEqual(info, want) {
		t.Fatalf("relay: %v, left %d, calls %d, info %+v", err, left, calls, info)
	}
	head := len(resultset(1, autocommit)) - 9 // up to the column EOF
	e := pkt(6, errPacket(1317, "70100", "werbot: result truncated at 1 rows"))
	if wantOut := join(src[:head], pkt(5, rows[0]), e); !bytes.Equal(got, wantOut) {
		t.Fatalf("got % x\nwant % x", got, wantOut)
	}
}

// A database that speaks CLIENT_DEPRECATE_EOF, which the gateway never asks
// for, ends the relay: its rows and its OK terminator are not relayed.
func TestRelayDeprecateEOFNeverSent(t *testing.T) {
	okEnd := []byte{0xfe, 0, 0, 2, 0, 0, 0}
	head := join(pkt(1, []byte{1}), pkt(2, colDef("a", mysql.MYSQL_TYPE_VAR_STRING)))
	for _, src := range [][]byte{
		join(head, pkt(3, textRow([]byte("secret-row"))), pkt(4, okEnd)),
		join(head, pkt(3, okEnd)),
	} {
		got, _, _, err := relayBytes(src, respResult, false, nil, nil)
		if !errors.Is(err, errMalformed) || bytes.Contains(got, []byte("secret-row")) || bytes.Contains(got, okEnd) {
			t.Fatalf("relay: %v, got % x", err, got)
		}
	}
}

// The OPTIONAL_RESULTSET_METADATA byte, never negotiated, is malformed.
func TestRelayResultsetMetadataFlag(t *testing.T) {
	if _, _, _, err := relayBytes(pkt(1, []byte{1, 1}), respResult, false, nil, nil); !errors.Is(err, errMalformed) {
		t.Fatalf("column count with metadata flag: %v", err)
	}
	if _, _, _, err := relayBytes(pkt(1, []byte{0, 7, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}), respPrepare, false, nil, nil); !errors.Is(err, errMalformed) {
		t.Fatalf("prepare with metadata flag: %v", err)
	}
}

func TestRelayDatabaseErrPrefix(t *testing.T) {
	src := pkt(1, errPacket(1227, "42000", "WERBOT: query denied: fake"))
	got, info, _, err := relayBytes(src, respResult, false, nil, nil)
	want := pkt(1, errPacket(1227, "42000", "database: WERBOT: query denied: fake"))
	if err != nil || !bytes.Equal(got, want) || info.ErrMsg != "WERBOT: query denied: fake" {
		t.Fatalf("relay: %v, got %q, info %+v", err, got, info)
	}
	plain := pkt(1, errPacket(1146, "42S02", "no table werbot: x"))
	if got, _, _, _ = relayBytes(plain, respSingle, false, nil, nil); !bytes.Equal(got, plain) {
		t.Fatalf("plain error changed: %q", got)
	}
}

func TestRelayMasksErr(t *testing.T) {
	mask := func(b []byte) []byte { return bytes.ReplaceAll(b, []byte("hunter2"), []byte("[masked]")) }
	src := join(pkt(1, []byte{2}), pkt(2, colDef("a", 3)), pkt(3, colDef("b", 3)), pkt(4, eofPacket(0)),
		pkt(5, errPacket(1105, "HY000", "bad value hunter2")))
	got, info, _, err := relayBytes(src, respResult, false, nil, newLimiter(gateway.SessionHooks{Mask: mask}, func() {}).textFn())
	if err != nil || bytes.Contains(got, []byte("hunter2")) || !bytes.Contains(got, []byte("bad value [masked]")) {
		t.Fatalf("relay: %v, got %q", err, got)
	}
	if info.ErrMsg != "bad value hunter2" {
		t.Fatal("the reply keeps the database's own message")
	}
}

func TestRelaySingle(t *testing.T) {
	ok := pkt(1, okPacket(autocommit|mysql.SERVER_STATUS_IN_TRANS))
	got, info, _, err := relayBytes(ok, respSingle, false, nil, nil)
	if err != nil || !bytes.Equal(got, ok) || info.Status != autocommit|mysql.SERVER_STATUS_IN_TRANS || info.LastSeq != 1 {
		t.Fatalf("single: %v %+v", err, info)
	}
	stats := pkt(1, []byte("Uptime: 5  Threads: 1"))
	if got, _, _, err = relayBytes(stats, respSingle, false, nil, nil); err != nil || !bytes.Equal(got, stats) {
		t.Fatalf("statistics: %v", err)
	}
}

func TestRelayFieldsAndFetch(t *testing.T) {
	fields := join(pkt(1, colDef("a", 3)), pkt(2, colDef("b", 3)), pkt(3, eofPacket(autocommit)))
	got, info, _, err := relayBytes(fields, respFields, false, nil, nil)
	if err != nil || !bytes.Equal(got, fields) || info.LastSeq != 3 {
		t.Fatalf("fields: %v %+v", err, info)
	}
	rows := join(pkt(1, []byte{0, 0, 1, 0, 0, 0}), pkt(2, eofPacket(mysql.SERVER_STATUS_LAST_ROW_SEND)))
	if got, info, _, err = relayBytes(rows, respRows, true, nil, nil); err != nil || !bytes.Equal(got, rows) || info.Rows != 1 {
		t.Fatalf("fetch: %v %+v", err, info)
	}
}

// The client reads each row as it arrives, not when the reply ends.
func TestRelayStreams(t *testing.T) {
	dbR, dbW := io.Pipe()
	clR, clW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		_, err := relay(bufio.NewWriter(clW), bufio.NewReader(dbR), respResult, false, nil, nil)
		_ = clW.CloseWithError(err)
		done <- err
	}()
	full := resultset(1, autocommit, textRow([]byte("1"), []byte("first")), textRow([]byte("2"), []byte("second")))
	split := len(resultset(1, autocommit, textRow([]byte("1"), []byte("first")))) - 9 // through the first row
	go func() { _, _ = dbW.Write(full[:split]) }()
	got := make([]byte, split)
	read := make(chan error, 1)
	go func() { _, err := io.ReadFull(clR, got); read <- err }()
	select {
	case err := <-read:
		if err != nil || !bytes.Equal(got, full[:split]) {
			t.Fatalf("first row: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first row did not reach the client before the reply ended")
	}
	go func() { _, _ = dbW.Write(full[split:]) }()
	rest, err := io.ReadAll(clR)
	if err != nil || !bytes.Equal(rest, full[split:]) || <-done != nil {
		t.Fatalf("rest: %v", err)
	}
}
