package mysqlconnector

import (
	"bytes"
	"errors"
	"io"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

// testPAN is a published card-network test number (Ruling C29).
const testPAN = "4111111111111111"

// panFilter is a session filter that writes testPAN as "[pan]" and records
// every value it sees as "<column>=<value>".
type panFilter struct {
	mu   sync.Mutex
	seen []string
}

func (*panFilter) Stream(io.Writer) io.WriteCloser { panic("not a stream") }

// JSON records a document as "<json>=<v>".
func (f *panFilter) JSON(v []byte) ([]byte, error) { return f.Cell("<json>", v), nil }

func (f *panFilter) Cell(column string, v []byte) []byte {
	f.mu.Lock()
	f.seen = append(f.seen, column+"="+string(v))
	f.mu.Unlock()
	if !bytes.Contains(v, []byte(testPAN)) {
		return v
	}
	return bytes.ReplaceAll(v, []byte(testPAN), []byte("[pan]"))
}

// jsonFailFilter is a session filter that cannot read any JSON document.
type jsonFailFilter struct{ panFilter }

func (*jsonFailFilter) JSON([]byte) ([]byte, error) { return nil, errors.New("not json") }

func (f *panFilter) values() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.seen...)
}

// panicFilter is a session filter whose every cell fails.
type panicFilter struct{ panFilter }

func (*panicFilter) Cell(string, []byte) []byte { panic("filter failed") }

// filtered are the hooks of a session filtered by sf.
func filtered(sf *panFilter) gateway.SessionHooks {
	return gateway.SessionHooks{Filter: gateway.NewFilter(sf)}
}

// relayHooked relays src as a session of h does: through its limiter's row
// hook and reply texts.
func relayHooked(src []byte, binary bool, h gateway.SessionHooks) ([]byte, respInfo, error) {
	l := newLimiter(h, func() {})
	got, info, _, err := relayBytes(src, respResult, binary, l.reply(), l.textFn())
	return got, info, err
}

// reply is a result set of the column definitions defs and rows.
func reply(defs [][]byte, rows ...[]byte) []byte {
	seq := byte(1)
	next := func(p []byte) []byte { seq++; return pkt(seq-1, p) }
	ps := [][]byte{next(mysql.PutLengthEncodedInt(uint64(len(defs))))}
	for _, d := range defs {
		ps = append(ps, next(d))
	}
	ps = append(ps, next(eofPacket(autocommit)))
	for _, r := range rows {
		ps = append(ps, next(r))
	}
	return join(append(ps, next(eofPacket(autocommit)))...)
}

// unsigned is the column definition def with UNSIGNED_FLAG.
func unsigned(def []byte) []byte {
	def[len(def)-5] |= mysql.UNSIGNED_FLAG
	return def
}

// A text row: each non-NULL value passes the filter under its column's
// name; a text value comes back changed with its length re-encoded, a
// changed number is NULL, NULL and unchanged values stay.
func TestMySQLRowsFilteredText(t *testing.T) {
	defs := [][]byte{colDef("name", mysql.MYSQL_TYPE_VAR_STRING), colDef("card", mysql.MYSQL_TYPE_VAR_STRING),
		colDef("note", mysql.MYSQL_TYPE_BLOB), colDef("num", mysql.MYSQL_TYPE_LONGLONG), colDef("small", mysql.MYSQL_TYPE_LONGLONG)}
	row := textRow([]byte("bob"), []byte(testPAN), nil, []byte(testPAN), []byte("42"))
	src := reply(defs, row)
	plain, _, err := relayHooked(src, false, gateway.SessionHooks{})
	require.NoError(t, err)
	require.Equal(t, src, plain, "positive control: an unfiltered session reads the row as sent")

	sf := &panFilter{}
	got, info, err := relayHooked(src, false, filtered(sf))
	require.NoError(t, err)
	want := textRow([]byte("bob"), []byte("[pan]"), nil, nil, []byte("42"))
	require.Equal(t, reply(defs, want), got)
	require.Equal(t, []string{"name=bob", "card=" + testPAN, "num=" + testPAN, "small=42"}, sf.values())
	require.Equal(t, int64(len(want)), info.Bytes)
}

// A binary row: a string is filtered in place, a number passes as its
// decimal text and a changed one is NULL in the bitmap (offset 2) without
// its bytes, as is a changed DECIMAL; unchanged numbers and temporal values
// pass byte for byte.
func TestMySQLRowsFilteredBinary(t *testing.T) {
	dt := []byte{7, 0xea, 0x07, 11, 14, 10, 0, 0}
	defs := [][]byte{colDef("card", mysql.MYSQL_TYPE_VARCHAR), colDef("big", mysql.MYSQL_TYPE_LONGLONG),
		colDef("small", mysql.MYSQL_TYPE_LONGLONG), unsigned(colDef("u", mysql.MYSQL_TYPE_LONGLONG)),
		colDef("neg", mysql.MYSQL_TYPE_TINY), colDef("dbl", mysql.MYSQL_TYPE_DOUBLE),
		colDef("dec", mysql.MYSQL_TYPE_NEWDECIMAL), colDef("at", mysql.MYSQL_TYPE_DATETIME), colDef("gone", mysql.MYSQL_TYPE_BLOB)}
	row := join([]byte{0x00, 0x00, 0x04}, lenStr([]byte(testPAN)), le64(4111111111111111), le64(42), le64(math.MaxUint64),
		[]byte{0xff}, le64(math.Float64bits(4111111111111111)), lenStr([]byte(testPAN)), dt) // gone (column 8) is NULL: bit 10
	src := reply(defs, row)
	plain, _, err := relayHooked(src, true, gateway.SessionHooks{})
	require.NoError(t, err)
	require.Equal(t, src, plain, "positive control: an unfiltered session reads the row as sent")

	sf := &panFilter{}
	got, _, err := relayHooked(src, true, filtered(sf))
	require.NoError(t, err)
	// big (bit 3), dbl (bit 7) and dec (bit 8) NULL
	want := join([]byte{0x00, 0x88, 0x05}, lenStr([]byte("[pan]")), le64(42), le64(math.MaxUint64), []byte{0xff}, dt)
	require.Equal(t, reply(defs, want), got)
	require.Equal(t, []string{"card=" + testPAN, "big=" + testPAN, "small=42", "u=18446744073709551615", "neg=-1",
		"dbl=" + testPAN, "dec=" + testPAN, "at=" + string(dt)}, sf.values())
}

// A JSON value passes the filter as a document (Ruling T3-b), text and
// binary; a document the filter cannot read fails it: the row is not sent.
func TestMySQLJSONFiltered(t *testing.T) {
	doc := []byte(`{"card":"` + testPAN + `"}`)
	defs := [][]byte{colDef("doc", mysql.MYSQL_TYPE_JSON)}
	for _, binary := range []bool{false, true} {
		row := textRow(doc)
		if binary {
			row = append([]byte{0, 0}, row...)
		}
		sf := &panFilter{}
		got, _, err := relayHooked(reply(defs, row), binary, filtered(sf))
		require.NoError(t, err)
		require.NotContains(t, string(got), testPAN)
		require.Contains(t, string(got), `{"card":"[pan]"}`)
		require.Equal(t, []string{"<json>=" + string(doc)}, sf.values(), "a document, not a cell")

		got, _, err = relayHooked(reply(defs, row), binary, gateway.SessionHooks{Filter: gateway.NewFilter(&jsonFailFilter{})})
		require.ErrorIs(t, err, gateway.ErrFilterFailed)
		require.NotContains(t, string(got), testPAN)
	}
}

// The rows of a cursor (COM_STMT_FETCH, no definitions) pass the filter
// with the columns of their statement.
func TestMySQLCursorRowsFiltered(t *testing.T) {
	sf := &panFilter{}
	l := newLimiter(filtered(sf), func() {})
	l.cols = []field{{name: "card", typ: mysql.MYSQL_TYPE_VAR_STRING}}
	src := join(pkt(1, append([]byte{0, 0}, lenStr([]byte(testPAN))...)), pkt(2, eofPacket(mysql.SERVER_STATUS_LAST_ROW_SEND)))
	got, _, _, err := relayBytes(src, respRows, true, l.reply(), l.textFn())
	require.NoError(t, err)
	require.Equal(t, join(pkt(1, append([]byte{0, 0}, lenStr([]byte("[pan]"))...)), pkt(2, eofPacket(mysql.SERVER_STATUS_LAST_ROW_SEND))), got)
	require.Equal(t, []string{"card=" + testPAN}, sf.values())
}

// A filtered row longer than one packet is never sent: the reply is cut
// with ERR 1317 at the bytes sent, the filter never sees it (Ruling C14).
func TestMySQLLargeRowFiltered(t *testing.T) {
	small := textRow([]byte("ok"))
	cell := append(make([]byte, maxPayload), testPAN...)
	large := append(append([]byte{0xfe}, mysql.Uint64ToBytes(uint64(len(cell)))...), cell...)
	head := join(pkt(1, []byte{1}), pkt(2, colDef("a", mysql.MYSQL_TYPE_LONG_BLOB)), pkt(3, eofPacket(autocommit)), pkt(4, small))
	src := join(head, pkt(5, large[:maxPayload]), pkt(6, large[maxPayload:]), pkt(7, small), pkt(8, eofPacket(autocommit)))
	sf := &panFilter{}
	got, info, err := relayHooked(src, false, filtered(sf))
	require.NoError(t, err)
	require.True(t, info.Truncated)
	require.Equal(t, join(head, pkt(5, errPacket(1317, "70100", "werbot: result truncated at 3 bytes"))), got)
	require.NotContains(t, string(got), testPAN)
	require.Equal(t, []string{"a=ok"}, sf.values())
}

// The database's ERR text passes the filter (column "") after the
// session's mask (the resource secret never reaches a filter); respInfo
// keeps the original.
func TestMySQLErrFiltered(t *testing.T) {
	msg := "bad s3cr3t " + testPAN
	src := pkt(1, errPacket(1105, "HY000", msg))
	plain, _, err := relayHooked(src, false, gateway.SessionHooks{})
	require.NoError(t, err)
	require.Equal(t, src, plain, "positive control: an unfiltered session reads the ERR as sent")

	sf := &panFilter{}
	h := filtered(sf)
	h.Mask = maskSecret
	got, info, err := relayHooked(src, false, h)
	require.NoError(t, err)
	require.Equal(t, pkt(1, errPacket(1105, "HY000", "bad [masked] [pan]")), got)
	require.Equal(t, []string{"=bad [masked] " + testPAN}, sf.values())
	require.Equal(t, msg, info.ErrMsg)
}

// Without a filter, a mask or limits there is no limiter: text and binary
// replies reach the client byte for byte (stage 19).
func TestMySQLNoFilterPassthrough(t *testing.T) {
	l := newLimiter(gateway.SessionHooks{}, func() {})
	require.Nil(t, l)
	require.Nil(t, l.textFn())
	for _, c := range []struct {
		src    []byte
		binary bool
	}{
		{reply([][]byte{colDef("card", mysql.MYSQL_TYPE_VAR_STRING)}, textRow([]byte(testPAN))), false},
		{reply([][]byte{colDef("n", mysql.MYSQL_TYPE_LONGLONG)}, join([]byte{0, 0}, le64(4111111111111111))), true},
		{pkt(1, errPacket(1105, "HY000", testPAN)), false},
	} {
		got, _, left, err := relayBytes(c.src, respResult, c.binary, l.reply(), l.textFn())
		require.NoError(t, err)
		require.Equal(t, 0, left)
		require.Equal(t, c.src, got)
	}
}

// In a masked and filtered session every value is masked first, then
// filtered (Ruling T3-b): the client reads "[pan] [masked]" in text and
// binary rows, and the filter never gets the resource secret.
func TestMySQLFilterOrderWithAgentMask(t *testing.T) {
	v := []byte(testPAN + " s3cr3t")
	defs := [][]byte{colDef("card", mysql.MYSQL_TYPE_VARCHAR)}
	sf := &panFilter{}
	h := filtered(sf)
	h.Mask = maskSecret
	for _, binary := range []bool{false, true} {
		row := textRow(v)
		if binary {
			row = append([]byte{0, 0}, row...)
		}
		got, _, err := relayHooked(reply(defs, row), binary, h)
		require.NoError(t, err)
		require.Contains(t, string(got), "[pan] [masked]")
	}
	g := serveGW(t, gwOpts{db: mysqltest.Options{Results: map[string]*mysql.Result{"SELECT card": mysqltest.Column("card", string(v))}},
		hooks: h})
	r, err := g.cli.Execute("SELECT card")
	require.NoError(t, err)
	got, err := r.GetString(0, 0)
	require.NoError(t, err)
	require.Equal(t, "[pan] [masked]", got)
	for _, seen := range sf.values() {
		require.NotContains(t, seen, "s3cr3t", "the filter never gets the secret")
	}
	require.Contains(t, sf.values(), "card="+testPAN+" [masked]")
}

// A served session under a filter: text and prepared (binary) rows reach
// the client filtered.
func TestMySQLSessionFiltered(t *testing.T) {
	sf := &panFilter{}
	g := serveGW(t, gwOpts{db: mysqltest.Options{Rows: 1, RowWidth: 3,
		Results: map[string]*mysql.Result{"SELECT card": mysqltest.Column("card", testPAN)}}, hooks: filtered(sf)})
	r, err := g.cli.Execute("SELECT card")
	require.NoError(t, err)
	v, err := r.GetString(0, 0)
	require.NoError(t, err)
	require.Equal(t, "[pan]", v)
	st, err := g.cli.Prepare("SELECT c FROM t WHERE id = ?")
	require.NoError(t, err)
	r, err = st.Execute(1)
	require.NoError(t, err)
	v, err = r.GetString(0, 0)
	require.NoError(t, err)
	require.Equal(t, "xxx", v)
	cells := slices.DeleteFunc(sf.values(), func(v string) bool { return strings.HasPrefix(v, "<json>=") }) // querylog lines
	require.Equal(t, []string{"card=" + testPAN, "c=xxx"}, cells)
}

// A filter that fails on a row ends the session pii_filter_failed: the
// client gets none of the row.
func TestMySQLFilterFailureEndsSession(t *testing.T) {
	g := serveGW(t, gwOpts{db: mysqltest.Options{Results: map[string]*mysql.Result{"SELECT card": mysqltest.Column("card", testPAN)}},
		hooks: gateway.SessionHooks{Filter: gateway.NewFilter(&panicFilter{})}})
	_, err := g.cli.Execute("SELECT card")
	require.Error(t, err)
	require.NotContains(t, err.Error(), testPAN)
	require.True(t, errors.Is(g.ended(t), gateway.ErrFilterFailed))
}
